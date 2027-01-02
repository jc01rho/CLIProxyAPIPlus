#!/usr/bin/env python3
"""Repeatable baseline for the CLIProxyAPIPlus hot paths.

Measures the top of the ranked hot-path list on this host and writes one JSON
report that before/after runs compare on:

  1. build wall/CPU/RSS (isolated fresh GOCACHE per run) and binary size
  2. process startup (min of N) and Go package init cost (GODEBUG=inittrace)
  3. idle RSS and latency of the probe, model list, and config read
  4. Go micro-benchmarks of request translation, payload finalization, stream
     decoding, auth selection/session affinity, and response compression

Usage:
    python3 scripts/mass-ulw/baseline.py [--out PATH] [--runs N]

Only the Python standard library and the Go toolchain are required. The server
runs from a throwaway directory with a minimal environment, bound to 127.0.0.1
on an ephemeral port, with no upstream credentials.
"""

from __future__ import annotations

import argparse
import json
import os
import platform
import re
import shutil
import signal
import socket
import statistics
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from typing import Any

BENCHMARKS: dict[str, list[str]] = {
    "./internal/translator": [
        "BenchmarkRequestTranslationLargeHistory",
        "BenchmarkResponseTranslationLargePayload",
    ],
    "./internal/runtime/executor/helps": [
        "BenchmarkPayloadReplace",
        "BenchmarkNewPayloadFinalizerWithoutRules",
        "BenchmarkDecodeResponseBodyZstd",
        "BenchmarkStreamUsageBufferObserveOpenAIStream100Chunks",
    ],
    "./sdk/cliproxy/auth": [
        "BenchmarkManagerPickNext1000",
        "BenchmarkManagerPickNextMixed500",
        "BenchmarkSessionAffinitySelectorPickLCP",
        "BenchmarkSessionCacheConcurrentHighQPS",
    ],
    "./internal/api": [
        "BenchmarkResponseCompressionSSE",
    ],
}

BENCH_RUNS = 3
DEFAULT_BENCHTIME = "200ms"

_opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def repo_root() -> str:
    out = subprocess.run(
        ["git", "rev-parse", "--show-toplevel"],
        cwd=os.path.dirname(os.path.abspath(__file__)),
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()
    return out


def git_state(root: str) -> dict[str, Any]:
    sha = subprocess.run(
        ["git", "rev-parse", "HEAD"], cwd=root, check=True, capture_output=True, text=True
    ).stdout.strip()
    status = subprocess.run(
        ["git", "status", "--porcelain"], cwd=root, check=True, capture_output=True, text=True
    ).stdout
    return {"commit": sha, "dirty": bool(status.strip())}


def host_info() -> dict[str, Any]:
    cpu_model = ""
    try:
        with open("/proc/cpuinfo", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("model name"):
                    cpu_model = line.split(":", 1)[1].strip()
                    break
    except OSError:
        pass
    go_version = subprocess.run(
        ["go", "version"], check=True, capture_output=True, text=True
    ).stdout.strip()
    return {
        "hostname": socket.gethostname().split(".")[0],
        "platform": sys.platform,
        "cpu_model": cpu_model,
        "cpu_count": os.cpu_count(),
        "go_version": go_version,
        "python_version": platform.python_version(),
    }


def parse_time_v(stderr: str) -> dict[str, Any]:
    def grab(pattern: str) -> float | None:
        m = re.search(pattern, stderr)
        if not m:
            return None
        return float(m.group(1))

    wall = re.search(r"Elapsed \(wall clock\) time \(h:mm:ss or m:ss\): (\S+)", stderr)
    wall_s: float | None = None
    if wall:
        parts = [float(p) for p in wall.group(1).split(":")]
        wall_s = 0.0
        for p in parts:
            wall_s = wall_s * 60 + p
    return {
        "wall_s": wall_s,
        "user_s": grab(r"User time \(seconds\): ([\d.]+)"),
        "sys_s": grab(r"System time \(seconds\): ([\d.]+)"),
        "max_rss_kb": grab(r"Maximum resident set size \(kbytes\): (\d+)"),
    }


def measure_build(root: str, workdir: str, runs: int) -> dict[str, Any]:
    binary = os.path.join(workdir, "cpa-baseline-bin")
    time_bin = shutil.which("time") or ("/usr/bin/time" if os.path.exists("/usr/bin/time") else None)
    samples: list[dict[str, Any]] = []
    for index in range(runs):
        gocache = os.path.join(workdir, f"gocache-{index}")
        os.makedirs(gocache, exist_ok=True)
        env = os.environ.copy()
        env["GOCACHE"] = gocache
        start = time.perf_counter()
        if time_bin:
            proc = subprocess.run(
                [time_bin, "-v", "go", "build", "-o", binary, "./cmd/server"],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
            )
            proc.check_returncode()
            sample = parse_time_v(proc.stderr)
            if sample["wall_s"] is None:
                sample["wall_s"] = time.perf_counter() - start
        else:
            proc = subprocess.run(
                ["go", "build", "-o", binary, "./cmd/server"],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
            )
            proc.check_returncode()
            sample = {
                "wall_s": time.perf_counter() - start,
                "user_s": None,
                "sys_s": None,
                "max_rss_kb": None,
            }
        samples.append(sample)

    def minimum(key: str) -> float | None:
        values = [s[key] for s in samples if s.get(key) is not None]
        return min(values) if values else None

    return {
        "binary": binary,
        "build": {
            "ok": True,
            "condition": "isolated fresh GOCACHE per run",
            "runs": runs,
            "wall_s_min": minimum("wall_s"),
            "user_s_min": minimum("user_s"),
            "sys_s_min": minimum("sys_s"),
            "max_rss_kb_min": minimum("max_rss_kb"),
            "samples": samples,
            "binary_bytes": os.path.getsize(binary),
        },
    }


def free_port() -> int:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def write_config(workdir: str, port: int) -> str:
    home = os.path.join(workdir, "home")
    auth_dir = os.path.join(home, ".cli-proxy-api")
    os.makedirs(auth_dir, exist_ok=True)
    cfg_path = os.path.join(workdir, "config.yaml")
    cfg = f"""config-version: 8
server:
  host: "127.0.0.1"
  port: {port}
management:
  allow-remote: false
  secret-key: "baseline-management-key"
  disable-control-panel: true
  disable-auto-update-panel: true
access:
  api-keys:
    - "baseline-api-key"
oauth:
  auth-dir: "{auth_dir}"
observability:
  logs:
    debug: false
    logging-to-file: false
  pprof:
    enable: false
    addr: "127.0.0.1:18316"
"""
    with open(cfg_path, "w", encoding="utf-8") as fh:
        fh.write(cfg)
    return cfg_path


def wait_ready(port: int, proc: subprocess.Popen[bytes], started_at: float, deadline_s: float) -> float | None:
    while time.perf_counter() - started_at < deadline_s:
        if proc.poll() is not None:
            return None
        try:
            with _opener.open(f"http://127.0.0.1:{port}/healthz", timeout=0.5) as resp:
                if resp.status == 200:
                    return time.perf_counter() - started_at
        except (urllib.error.URLError, OSError):
            pass
        time.sleep(0.001)
    return None


def read_proc(pid: int) -> dict[str, float]:
    rss_kb = 0.0
    with open(f"/proc/{pid}/status", encoding="utf-8") as fh:
        for line in fh:
            if line.startswith("VmRSS:"):
                rss_kb = float(line.split()[1])
                break
    with open(f"/proc/{pid}/stat", encoding="utf-8") as fh:
        fields = fh.read().rsplit(")", 1)[1].split()
    ticks = os.sysconf("SC_CLK_TCK")
    utime = float(fields[11]) / ticks
    stime = float(fields[12]) / ticks
    return {"rss_kb": rss_kb, "cpu_user_s": utime, "cpu_sys_s": stime}


def stop_proc(proc: subprocess.Popen[bytes], log_path: str) -> str:
    if proc.poll() is None:
        proc.send_signal(signal.SIGTERM)
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
    try:
        with open(log_path, encoding="utf-8", errors="replace") as fh:
            return fh.read()
    except OSError:
        return ""


def start_server(
    binary: str, cfg: str, port: int, workdir: str, env_extra: dict[str, str] | None = None
) -> tuple[subprocess.Popen[bytes], float | None, float, str]:
    env = {
        "PATH": os.environ.get("PATH", "/usr/local/bin:/usr/bin:/bin"),
        "HOME": os.path.join(workdir, "home"),
        "TMPDIR": workdir,
        "LANG": os.environ.get("LANG", "C.UTF-8"),
        "TZ": os.environ.get("TZ", "UTC"),
    }
    if env_extra:
        env.update(env_extra)
    log_path = os.path.join(workdir, "server.log")
    log_file = open(log_path, "wb")
    started_at = time.perf_counter()
    try:
        proc = subprocess.Popen(
            [binary, "-config", cfg, "-local-model"],
            cwd=workdir,
            stdout=log_file,
            stderr=subprocess.STDOUT,
            env=env,
        )
    finally:
        log_file.close()
    ready = wait_ready(port, proc, started_at, 30.0)
    return proc, ready, started_at, log_path


def measure_startup(binary: str, workdir: str, runs: int) -> dict[str, Any]:
    samples: list[float] = []
    rss: list[float] = []
    cpu: list[float] = []
    failures: list[str] = []
    port = free_port()
    cfg = write_config(workdir, port)
    for _ in range(runs):
        proc, ready, _, log_path = start_server(binary, cfg, port, workdir)
        try:
            if ready is None:
                failures.append(stop_proc(proc, log_path)[-1500:])
                continue
            stats = read_proc(proc.pid)
            samples.append(ready * 1000.0)
            rss.append(stats["rss_kb"])
            cpu.append(stats["cpu_user_s"] + stats["cpu_sys_s"])
        finally:
            stop_proc(proc, log_path)
    result: dict[str, Any] = {
        "ok": len(samples) == runs and runs > 0,
        "runs": runs,
        "completed_runs": len(samples),
        "failures": failures,
    }
    if samples:
        result.update(
            {
                "startup_ms_min": min(samples),
                "startup_ms_median": statistics.median(samples),
                "startup_ms_samples": samples,
                "idle_rss_kb_min": min(rss),
                "startup_cpu_s_min": min(cpu),
            }
        )
    return result


def measure_init_trace(binary: str, workdir: str, runs: int) -> dict[str, Any]:
    port = free_port()
    cfg = write_config(workdir, port)
    best: dict[str, Any] | None = None
    for _ in range(runs):
        proc, _, _, log_path = start_server(binary, cfg, port, workdir, {"GODEBUG": "inittrace=1"})
        log = stop_proc(proc, log_path)
        entries: list[tuple[float, str]] = []
        for line in log.splitlines():
            m = re.match(r"init\s+(\S+)\s+@[\d.]+ ms,\s+([\d.]+) ms clock", line)
            if m:
                entries.append((float(m.group(2)), m.group(1)))
        if not entries:
            continue
        total = sum(e[0] for e in entries)
        if best is None or total < best["init_ms_total_min"]:
            top = sorted(entries, reverse=True)[:10]
            best = {
                "packages_inited": len(entries),
                "init_ms_total_min": total,
                "top": [{"ms": ms, "package": pkg} for ms, pkg in top],
            }
    if best is None:
        return {"ok": False, "runs": runs}
    return {"ok": True, "runs": runs, **best}


def http_latency(url: str, headers: dict[str, str], n: int) -> dict[str, float]:
    samples: list[float] = []
    for _ in range(n):
        req = urllib.request.Request(url, headers=headers)
        start = time.perf_counter()
        with _opener.open(req, timeout=5) as resp:
            resp.read()
            if resp.status >= 400:
                raise RuntimeError(f"HTTP {resp.status} for {url}")
        samples.append((time.perf_counter() - start) * 1000.0)
    return {
        "n": n,
        "min_ms": min(samples),
        "median_ms": statistics.median(samples),
    }


def measure_requests(binary: str, workdir: str) -> dict[str, Any]:
    port = free_port()
    cfg = write_config(workdir, port)
    proc, ready, _, log_path = start_server(binary, cfg, port, workdir)
    if ready is None:
        return {"ok": False, "log_tail": stop_proc(proc, log_path)[-2000:]}
    base = f"http://127.0.0.1:{port}"
    result: dict[str, Any] = {"ok": True}
    try:
        result["healthz"] = http_latency(f"{base}/healthz", {}, 100)
        result["models"] = http_latency(
            f"{base}/v1/models", {"Authorization": "Bearer baseline-api-key"}, 30
        )
        result["management_config_read"] = http_latency(
            f"{base}/v8/management/config.yaml?raw=true",
            {"Authorization": "Bearer baseline-management-key"},
            20,
        )
        stats = read_proc(proc.pid)
        result["post_load_rss_kb"] = stats["rss_kb"]
    except Exception as exc:  # recorded in the report, not swallowed
        result["ok"] = False
        result["error"] = repr(exc)
    finally:
        stop_proc(proc, log_path)
    return result


def parse_bench_line(line: str) -> dict[str, Any] | None:
    match = re.match(r"^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+(.*)$", line.strip())
    if not match:
        return None
    rest = match.group(2)

    def metric(pattern: str) -> float | None:
        found = re.search(pattern, rest)
        return float(found.group(1)) if found else None

    ns_op = metric(r"([\d.]+) ns/op")
    b_op = metric(r"([\d.]+) B/op")
    allocs_op = metric(r"([\d.]+) allocs/op")
    if ns_op is None or b_op is None or allocs_op is None:
        return None
    return {"name": match.group(1), "ns_op": ns_op, "b_op": b_op, "allocs_op": allocs_op}


def self_test() -> list[str]:
    errors: list[str] = []
    plain = parse_bench_line("BenchmarkManagerPickNext1000-24  3000  457527 ns/op  2416 B/op  5 allocs/op")
    if plain != {"name": "BenchmarkManagerPickNext1000", "ns_op": 457527.0, "b_op": 2416.0, "allocs_op": 5.0}:
        errors.append(f"plain line parsed as {plain}")
    with_throughput = parse_bench_line(
        "BenchmarkResponseTranslationLargePayload/gemini_to_openai-24  30  9272161 ns/op  904.72 MB/s  50374623 B/op  25 allocs/op"
    )
    if with_throughput != {
        "name": "BenchmarkResponseTranslationLargePayload/gemini_to_openai",
        "ns_op": 9272161.0,
        "b_op": 50374623.0,
        "allocs_op": 25.0,
    }:
        errors.append(f"throughput line parsed as {with_throughput}")
    if parse_bench_line("BenchmarkMissingMem-24  100  5.0 ns/op") is not None:
        errors.append("line without B/op and allocs/op must not parse")
    if parse_bench_line("PASS") is not None:
        errors.append("non-benchmark line must not parse")
    return errors


def measure_benchmarks(root: str, benchtime: str) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for pkg, names in BENCHMARKS.items():
        pattern = "^(" + "|".join(names) + ")$"
        cmd = [
            "go",
            "test",
            "-run",
            "^$",
            "-bench",
            pattern,
            "-benchmem",
            f"-benchtime={benchtime}",
            f"-count={BENCH_RUNS}",
            pkg,
        ]
        proc = subprocess.run(cmd, cwd=root, capture_output=True, text=True)
        if proc.returncode != 0:
            out[pkg] = {"ok": False, "error": (proc.stdout + proc.stderr)[-1500:]}
            continue
        samples: dict[str, list[dict[str, float]]] = {}
        for line in proc.stdout.splitlines():
            parsed = parse_bench_line(line)
            if parsed is None:
                continue
            samples.setdefault(parsed["name"], []).append(
                {
                    "ns_op": parsed["ns_op"],
                    "b_op": parsed["b_op"],
                    "allocs_op": parsed["allocs_op"],
                }
            )
        missing = [n for n in names if not any(s == n or s.startswith(n + "/") for s in samples)]
        if missing:
            out[pkg] = {"ok": False, "missing": missing}
            continue
        pkg_out: dict[str, Any] = {"ok": True, "benchmarks": {}}
        for name, runs in samples.items():
            pkg_out["benchmarks"][name] = {
                "runs": len(runs),
                "ns_op_min": min(r["ns_op"] for r in runs),
                "ns_op_samples": [r["ns_op"] for r in runs],
                "b_op_min": min(r["b_op"] for r in runs),
                "allocs_op_min": min(r["allocs_op"] for r in runs),
            }
        out[pkg] = pkg_out
    return out


def print_summary(report: dict[str, Any]) -> None:
    print(f"commit: {report['git']['commit']} dirty={report['git']['dirty']}")
    print(f"host: {report['host']['hostname']} {report['host']['platform']} cpu={report['host']['cpu_model']}")
    b = report["results"]["build"]
    print(
        f"build: runs={b['runs']} wall_min={b['wall_s_min']}s user_min={b['user_s_min']}s "
        f"sys_min={b['sys_s_min']}s rss_min={b['max_rss_kb_min']}KB binary={b['binary_bytes']}B"
    )
    st = report["results"]["startup"]
    if st.get("ok"):
        print(
            f"startup: min={st['startup_ms_min']:.1f}ms median={st['startup_ms_median']:.1f}ms "
            f"rss={st['idle_rss_kb_min']:.0f}KB"
        )
    else:
        print(f"startup: FAILED completed={st.get('completed_runs')}/{st.get('runs')}")
    it = report["results"]["init_trace"]
    if it.get("ok"):
        print(
            f"init: packages={it['packages_inited']} total_min={it['init_ms_total_min']:.2f}ms "
            f"runs={it['runs']}"
        )
    else:
        print("init: FAILED")
    rq = report["results"]["requests"]
    if rq.get("ok"):
        for k in ("healthz", "models", "management_config_read"):
            v = rq[k]
            print(f"{k}: min={v['min_ms']:.3f}ms median={v['median_ms']:.3f}ms")
        print(f"post-load rss: {rq['post_load_rss_kb']:.0f}KB")
    else:
        print(f"requests: FAILED {rq.get('error', '')}")
    for pkg, pv in report["results"]["benchmarks"].items():
        if not pv.get("ok"):
            print(f"bench {pkg}: FAILED {pv.get('missing') or ''}")
            continue
        for name, bv in pv["benchmarks"].items():
            print(
                f"bench {name}: {bv['ns_op_min']:.1f} ns/op {bv['b_op_min']} B/op "
                f"{bv['allocs_op_min']} allocs/op"
            )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", default="", help="write the JSON report to this path")
    parser.add_argument("--runs", type=int, default=5, help="startup and init timing runs (min-of-N)")
    parser.add_argument("--build-runs", type=int, default=2, help="isolated-cache build runs (min-of-N)")
    parser.add_argument(
        "--benchtime", default=DEFAULT_BENCHTIME, help="go test -benchtime value for the micro-benchmarks"
    )
    parser.add_argument("--skip-bench", action="store_true", help="skip the Go micro-benchmarks")
    parser.add_argument("--self-test", action="store_true", help="check the benchmark line parser and exit")
    args = parser.parse_args()

    if args.self_test:
        errors = self_test()
        for err in errors:
            print(f"self-test: {err}")
        return 0 if not errors else 1

    root = repo_root()
    workdir = tempfile.mkdtemp(prefix="cpa-baseline-")
    try:
        info = host_info()
        git = git_state(root)
        built = measure_build(root, workdir, args.build_runs)
        binary = built["binary"]
        results: dict[str, Any] = {
            "build": built["build"],
            "startup": measure_startup(binary, workdir, args.runs),
            "init_trace": measure_init_trace(binary, workdir, args.runs),
            "requests": measure_requests(binary, workdir),
            "benchmarks": {}
            if args.skip_bench
            else measure_benchmarks(root, args.benchtime),
        }
        failures = [
            name
            for name, section in results.items()
            if name != "benchmarks" and not section.get("ok")
        ]
        if not args.skip_bench:
            failures.extend(
                f"benchmarks.{pkg}"
                for pkg, section in results["benchmarks"].items()
                if not section.get("ok")
            )
        report = {
            "schema": 2,
            "timestamp": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
            "host": info,
            "git": git,
            "benchtime": None if args.skip_bench else args.benchtime,
            "ok": not failures,
            "failures": failures,
            "results": results,
        }
        print_summary(report)
        if args.out:
            with open(args.out, "w", encoding="utf-8") as fh:
                json.dump(report, fh, indent=2, sort_keys=True)
                fh.write("\n")
            print(f"report: {args.out}")
        return 0 if not failures else 1
    finally:
        shutil.rmtree(workdir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
