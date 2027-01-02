#!/usr/bin/env python3
"""Repeatable baseline for the CLIProxyAPIPlus hot paths.

The mass-ulw loop ranks work by how often a path is hit in a normal session
times what one hit costs. This script measures the top of that ranking on the
current host, with a minimum-of-N for every timing, and writes one JSON report
that before/after runs can be compared on:

  1. build wall/CPU/RSS and the server binary size
  2. process startup (min of N) and Go package init cost (GODEBUG=inittrace)
  3. idle process memory and latency of the probe, model list, and config read
  4. Go micro-benchmarks of request translation, payload finalization, stream
     decoding, auth selection/session affinity, and response compression

Usage:
    python3 scripts/mass-ulw/baseline.py [--out PATH] [--runs N]

Only the Python standard library and the Go toolchain are required. The server
is started with a throwaway config under a temporary directory and no network
credentials, bound to 127.0.0.1 on an ephemeral port.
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
BENCHTIME = "100ms"


def repo_root() -> str:
    out = subprocess.run(
        ["git", "rev-parse", "--show-toplevel"],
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
        "hostname": socket.gethostname(),
        "platform": platform.platform(),
        "kernel": platform.release(),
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


def measure_build(root: str, workdir: str) -> dict[str, Any]:
    binary = os.path.join(workdir, "cpa-baseline-bin")
    time_bin = shutil.which("time") or "/usr/bin/time"
    cmd = [time_bin, "-v", "go", "build", "-o", binary, "./cmd/server"]
    proc = subprocess.run(cmd, cwd=root, capture_output=True, text=True)
    if proc.returncode != 0:
        # Some hosts have no /usr/bin/time; fall back to a plain build.
        start = time.perf_counter()
        proc = subprocess.run(
            ["go", "build", "-o", binary, "./cmd/server"],
            cwd=root,
            capture_output=True,
            text=True,
        )
        proc.check_returncode()
        wall = time.perf_counter() - start
        res: dict[str, Any] = {"wall_s": wall, "user_s": None, "sys_s": None, "max_rss_kb": None}
    else:
        res = parse_time_v(proc.stderr)
    res["binary_bytes"] = os.path.getsize(binary)
    return {"binary": binary, "build": res}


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


def wait_ready(pid: int, port: int, proc: subprocess.Popen[bytes], deadline_s: float) -> float | None:
    start = time.perf_counter()
    while time.perf_counter() - start < deadline_s:
        if proc.poll() is not None:
            return None
        try:
            with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=0.5) as resp:
                if resp.status == 200:
                    return time.perf_counter() - start
        except (urllib.error.URLError, OSError):
            pass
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


def stop_proc(proc: subprocess.Popen[bytes]) -> str:
    if proc.poll() is None:
        proc.send_signal(signal.SIGTERM)
        try:
            out, _ = proc.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            out, _ = proc.communicate(timeout=5)
    else:
        out = proc.stdout.read() if proc.stdout else b""
    return out.decode("utf-8", "replace")


def start_server(binary: str, cfg: str, port: int, env_extra: dict[str, str] | None = None) -> tuple[subprocess.Popen[bytes], float | None, float]:
    env = os.environ.copy()
    env["HOME"] = os.path.join(os.path.dirname(cfg), "home")
    if env_extra:
        env.update(env_extra)
    proc = subprocess.Popen(
        [binary, "-config", cfg, "-local-model"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        env=env,
    )
    ready = wait_ready(proc.pid, port, proc, 30.0)
    return proc, ready, time.perf_counter()


def measure_startup(binary: str, workdir: str, runs: int) -> dict[str, Any]:
    samples: list[float] = []
    rss: list[float] = []
    cpu: list[float] = []
    last_log = ""
    port = free_port()
    cfg = write_config(workdir, port)
    for _ in range(runs):
        proc, ready, _ = start_server(binary, cfg, port)
        if ready is None:
            last_log = stop_proc(proc)
            continue
        stats = read_proc(proc.pid)
        samples.append(ready * 1000.0)
        rss.append(stats["rss_kb"])
        cpu.append(stats["cpu_user_s"] + stats["cpu_sys_s"])
        stop_proc(proc)
    if not samples:
        return {"ok": False, "log_tail": last_log[-2000:]}
    return {
        "ok": True,
        "runs": len(samples),
        "startup_ms_min": min(samples),
        "startup_ms_median": statistics.median(samples),
        "startup_ms_samples": samples,
        "idle_rss_kb_min": min(rss),
        "startup_cpu_s_min": min(cpu),
    }


def measure_init_trace(binary: str, workdir: str) -> dict[str, Any]:
    port = free_port()
    cfg = write_config(workdir, port)
    proc, ready, _ = start_server(binary, cfg, port, {"GODEBUG": "inittrace=1"})
    log = stop_proc(proc)
    entries: list[tuple[float, str]] = []
    for line in log.splitlines():
        m = re.match(r"init\s+(\S+)\s+@[\d.]+ ms,\s+([\d.]+) ms clock", line)
        if m:
            entries.append((float(m.group(2)), m.group(1)))
    if not entries:
        return {"ok": False, "ready": ready is not None}
    total = sum(e[0] for e in entries)
    top = sorted(entries, reverse=True)[:10]
    return {
        "ok": True,
        "packages_inited": len(entries),
        "init_ms_total": total,
        "top": [{"ms": ms, "package": pkg} for ms, pkg in top],
    }


def http_latency(url: str, headers: dict[str, str], n: int) -> dict[str, float]:
    samples: list[float] = []
    for _ in range(n):
        req = urllib.request.Request(url, headers=headers)
        start = time.perf_counter()
        with urllib.request.urlopen(req, timeout=5) as resp:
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
    proc, ready, _ = start_server(binary, cfg, port)
    if ready is None:
        return {"ok": False, "log_tail": stop_proc(proc)[-2000:]}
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
        result["idle_rss_kb"] = stats["rss_kb"]
    except Exception as exc:  # noqa: BLE001 - recorded in the report, not swallowed
        result["ok"] = False
        result["error"] = repr(exc)
    finally:
        stop_proc(proc)
    return result


def measure_benchmarks(root: str) -> dict[str, Any]:
    out: dict[str, Any] = {}
    bench_line = re.compile(
        r"^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+([\d.]+) ns/op(?:\s+([\d.]+) B/op)?(?:\s+([\d.]+) allocs/op)?"
    )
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
            f"-benchtime={BENCHTIME}",
            f"-count={BENCH_RUNS}",
            pkg,
        ]
        proc = subprocess.run(cmd, cwd=root, capture_output=True, text=True)
        if proc.returncode != 0:
            out[pkg] = {"ok": False, "error": (proc.stdout + proc.stderr)[-1500:]}
            continue
        samples: dict[str, list[dict[str, float | None]]] = {}
        for line in proc.stdout.splitlines():
            m = bench_line.match(line.strip())
            if not m:
                continue
            name = m.group(1)
            samples.setdefault(name, []).append(
                {
                    "ns_op": float(m.group(2)),
                    "b_op": float(m.group(3)) if m.group(3) else None,
                    "allocs_op": float(m.group(4)) if m.group(4) else None,
                }
            )
        pkg_out: dict[str, Any] = {"ok": True, "benchmarks": {}}
        for name, runs in samples.items():
            pkg_out["benchmarks"][name] = {
                "runs": len(runs),
                "ns_op_min": min(r["ns_op"] for r in runs if r["ns_op"] is not None),
                "ns_op_samples": [r["ns_op"] for r in runs],
                "b_op_min": min((r["b_op"] for r in runs if r["b_op"] is not None), default=None),
                "allocs_op_min": min(
                    (r["allocs_op"] for r in runs if r["allocs_op"] is not None), default=None
                ),
            }
        out[pkg] = pkg_out
    return out


def print_summary(report: dict[str, Any]) -> None:
    print(f"commit: {report['git']['commit']} dirty={report['git']['dirty']}")
    print(f"host: {report['host']['hostname']} {report['host']['platform']}")
    b = report["results"]["build"]
    print(f"build: wall={b['wall_s']}s user={b['user_s']}s sys={b['sys_s']}s rss={b['max_rss_kb']}KB binary={b['binary_bytes']}B")
    st = report["results"]["startup"]
    if st.get("ok"):
        print(f"startup: min={st['startup_ms_min']:.1f}ms median={st['startup_ms_median']:.1f}ms rss={st['idle_rss_kb_min']:.0f}KB")
    it = report["results"]["init_trace"]
    if it.get("ok"):
        print(f"init: packages={it['packages_inited']} total={it['init_ms_total']:.2f}ms")
    rq = report["results"]["requests"]
    if rq.get("ok"):
        for k in ("healthz", "models", "management_config_read"):
            v = rq[k]
            print(f"{k}: min={v['min_ms']:.3f}ms median={v['median_ms']:.3f}ms")
        print(f"idle rss: {rq['idle_rss_kb']:.0f}KB")
    for pkg, pv in report["results"]["benchmarks"].items():
        if not pv.get("ok"):
            print(f"bench {pkg}: FAILED")
            continue
        for name, bv in pv["benchmarks"].items():
            print(f"bench {name}: {bv['ns_op_min']:.1f} ns/op {bv['b_op_min']} B/op {bv['allocs_op_min']} allocs/op")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", default="", help="write the JSON report to this path")
    parser.add_argument("--runs", type=int, default=5, help="startup timing runs (min-of-N)")
    parser.add_argument(
        "--skip-bench", action="store_true", help="skip the Go micro-benchmarks"
    )
    args = parser.parse_args()

    root = repo_root()
    workdir = tempfile.mkdtemp(prefix="cpa-baseline-")
    try:
        info = host_info()
        git = git_state(root)
        built = measure_build(root, workdir)
        binary = built["binary"]
        results: dict[str, Any] = {
            "build": built["build"],
            "startup": measure_startup(binary, workdir, args.runs),
            "init_trace": measure_init_trace(binary, workdir),
            "requests": measure_requests(binary, workdir),
            "benchmarks": {} if args.skip_bench else measure_benchmarks(root),
        }
        report = {
            "schema": 1,
            "timestamp": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
            "host": info,
            "git": git,
            "results": results,
        }
        print_summary(report)
        if args.out:
            with open(args.out, "w", encoding="utf-8") as fh:
                json.dump(report, fh, indent=2, sort_keys=True)
                fh.write("\n")
            print(f"report: {args.out}")
        return 0
    finally:
        shutil.rmtree(workdir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
