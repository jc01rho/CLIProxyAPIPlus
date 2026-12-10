# PROJECT KNOWLEDGE BASE

**Generated:** 2026-05-29
**Commit:** daf31abc
**Branch:** main

## OVERVIEW

CLI Proxy monorepo: Go proxy server (`CLIProxyAPIPlus`), React Management Center (`Cli-Proxy-API-Management-Center`), and usage keeper (`cpa-usage-keeper`). Root tracks nested projects as gitlinks without `.gitmodules`. Dashboard (`CLIProxyAPI-Dashboard`) was intentionally removed from this hierarchy.

## STRUCTURE

```text
cli-proxy/
├── CLIProxyAPIPlus/                  # Go proxy, OAuth/auth, executors, translators, SDK
├── Cli-Proxy-API-Management-Center/  # React 19 + Vite management UI; builds management.html
└── cpa-usage-keeper/                 # Go usage tracking service
```

## WHERE TO LOOK

| Task | Location | Notes |
|------|----------|-------|
| Proxy boot flags / server mode | `CLIProxyAPIPlus/cmd/server/main.go` | Single binary entry point. |
| Provider auth/execution | `CLIProxyAPIPlus/internal/auth/`, `CLIProxyAPIPlus/internal/runtime/executor/` | Auth and executor responsibilities stay separate. |
| Protocol conversion | `CLIProxyAPIPlus/internal/translator/` | Transform only; no network calls. |
| Management API backend | `CLIProxyAPIPlus/internal/api/handlers/management/` | Frontend contract lives in Center `src/services/api/`. |
| Management UI routes | `Cli-Proxy-API-Management-Center/src/router/MainRoutes.tsx`, `src/pages/` | HashRouter paths under `management.html#/*`. |
| Management UI API calls | `Cli-Proxy-API-Management-Center/src/services/api/` | Browser components do not call endpoints directly. |
| Usage tracking | `cpa-usage-keeper/internal/poller/`, `cpa-usage-keeper/internal/service/` | Redis queue polling + SQLite persistence. |

### CLIProxyAPIPlus internal architecture (upstream detail)
- `cmd/server/` — Server entrypoint
- `internal/api/` — Gin HTTP API (routes, middleware, modules)
- `internal/api/modules/amp/` — Amp integration (Amp-style routes + reverse proxy)
- `internal/thinking/` — Main thinking/reasoning pipeline. `ApplyThinking()` (apply.go) parses suffixes (`suffix.go`, suffix overrides body), normalizes config to canonical `ThinkingConfig` (`types.go`), normalizes and validates centrally (`validate.go`/`convert.go`), then applies provider-specific output via `ProviderApplier`. Do not break this "canonical representation → per-provider translation" architecture.
- `internal/runtime/executor/` — Per-provider runtime executors (incl. Codex WebSocket)
- `internal/translator/` — Provider protocol translators (and shared `common`)
- `internal/registry/` — Model registry + remote updater (`StartModelsUpdater`); `--local-model` disables remote updates
- `internal/store/` — Storage implementations and secret resolution
- `internal/managementasset/` — Config snapshots and management assets
- `internal/cache/` — Request signature caching
- `internal/watcher/` — Config hot-reload and watchers
- `internal/wsrelay/` — WebSocket relay sessions
- `internal/usage/` — Usage and token accounting
- `internal/home/` — CLIProxyAPIHome control plane integration (bootstrap, RESP communication, dispatch coordination)
- `internal/tui/` — Bubbletea terminal UI (`--tui`, `--standalone`)
- `sdk/cliproxy/` — Embeddable SDK entry (service/builder/watchers/pipeline)
- `test/` — Cross-module integration tests

## CODE MAP

| Symbol / Entry | Type | Location | Role |
|----------------|------|----------|------|
| `main` | Go entry | `CLIProxyAPIPlus/cmd/server/main.go` | CLI flags, login flows, proxy service boot. |
| `Service` | Go struct | `CLIProxyAPIPlus/sdk/cliproxy/service.go` | Runtime wiring: auth updates, executors, registry, server lifecycle. |
| `AiProvidersPage` | React page | `Cli-Proxy-API-Management-Center/src/pages/AiProvidersPage.tsx` | Provider list and enable/delete orchestration. |
| `MainRoutes` | React router | `Cli-Proxy-API-Management-Center/src/router/MainRoutes.tsx` | All management hash routes. |

## CROSS-PROJECT CONVENTIONS

- Backend logs must mask tokens, cookies, API keys, and auth headers; use existing masking utilities first.
- Mimocode credentials require an explicit non-empty API key and `models` exposure whitelist. Regional endpoints are separate `mimocode-api-key` entries selected with `base-url`.
- Translators are pure format conversion. Do not add HTTP calls, credential selection, or upstream execution there.
- Management UI state changes go through Zustand actions; components must not mutate store state directly.
- Management UI HTTP calls go through `src/services/api/`; no raw component-level `/v0/management/*` calls.
- `management.html` changes require rebuilding Center and copying the single-file bundle into `CLIProxyAPIPlus/management.html` when embedding locally.

## ANTI-PATTERNS

- Do not reintroduce Trae-specific provider flows; Trae support is intentionally removed.
- Do not put private endpoints in user-visible placeholders, fixtures, bundles, or reachable git history.
- Do not use `as any`, `@ts-ignore`, empty catch blocks, or test deletion to hide failures.
- Do not commit root gitlinks before committing nested repo changes they point to.

## COMMANDS

```bash
# CLIProxyAPIPlus
cd CLIProxyAPIPlus
go build ./cmd/server
go test ./...

# Management Center
cd Cli-Proxy-API-Management-Center
npm run type-check
npm run build

# Usage Keeper
cd cpa-usage-keeper
go build ./cmd/server
go test ./...
```

## ACTIVE SUB-DOCUMENTS

```text
CLIProxyAPIPlus/AGENTS.md
CLIProxyAPIPlus/internal/AGENTS.md
CLIProxyAPIPlus/internal/api/AGENTS.md
CLIProxyAPIPlus/internal/api/handlers/management/AGENTS.md
CLIProxyAPIPlus/internal/auth/kiro/AGENTS.md
CLIProxyAPIPlus/internal/config/AGENTS.md
CLIProxyAPIPlus/internal/registry/AGENTS.md
CLIProxyAPIPlus/internal/runtime/executor/AGENTS.md
CLIProxyAPIPlus/internal/translator/AGENTS.md
CLIProxyAPIPlus/internal/util/AGENTS.md
CLIProxyAPIPlus/sdk/AGENTS.md
CLIProxyAPIPlus/sdk/cliproxy/AGENTS.md
CLIProxyAPIPlus/sdk/cliproxy/auth/AGENTS.md
Cli-Proxy-API-Management-Center/AGENTS.md
Cli-Proxy-API-Management-Center/src/components/providers/AGENTS.md
Cli-Proxy-API-Management-Center/src/components/ui/AGENTS.md
Cli-Proxy-API-Management-Center/src/pages/AGENTS.md
Cli-Proxy-API-Management-Center/src/services/api/AGENTS.md
Cli-Proxy-API-Management-Center/src/stores/AGENTS.md
cpa-usage-keeper/AGENTS.md
```

## NOTES

- Root `git status` is the source of truth for nested project pointers; `.gitmodules` is absent.
- Search tools may miss nested gitlink files from root. Re-run file discovery inside nested repos when editing subproject AGENTS.md.
- Do not create release tags from the repository root. Create tags only inside the relevant subdirectory repository.
- **Tag versioning workflow**: 1) `git fetch --tags upstream` to fetch upstream latest tags. 2) `git ls-remote --tags upstream | grep -E 'refs/tags/v[0-9]' | sed 's|.*refs/tags/||' | sort -V | tail -10` to identify the latest upstream base version. 3) Use that base version with a sequence suffix: `v<upstream_base>-<sequence>`. Sequence starts at 1 for each new base.
- **Post-merge README.md cleanup (MANDATORY)**: After every `git merge upstream/main`, remove the upstream Sponsor section from `README.md`, `README_CN.md`, and `README_JA.md`. The upstream's `## Sponsor` block (PackyCode, AICodeMirror, BmoPlus, VisionCoder, APIKEY.FUN, RunAPI) must NOT appear in the fork. Keep only the `## Overview` and other content. Verify with: `grep -n "## Sponsor" README.md README_CN.md README_JA.md` should return nothing.
- For follow-up releases on the same base version, increment the suffix (e.g., `v7.1.22-1` → `v7.1.22-2`).
- When upstream releases a new base version (e.g., `v7.1.22`), create a new tag starting at suffix `-1` (e.g., `v7.1.22-1`) even if the previous base had higher suffixes.
- Only propose a new base tag when the user explicitly wants a new release line or that repository's recent tag history clearly starts a new base series.
- **Always verify upstream latest tags before tagging.** The repo AGENTS.md `Latest tags` line may be stale; run the fetch command above to get the actual latest.
- Upstream merges: always check `server.go` for duplicate route registration after merging.
- **Fork-only feature preservation is not limited to the conductor (MANDATORY)**: an upstream merge can drop the one line that wires a fork feature while its handler/executor code survives and compiles (v8 merge dropped `v1.POST("/systemone")` -> production 404; it also dropped `homeModelEntry.maxInputTokens` from the models.dev limits feature, which left `internal/api` tests unbuildable). After every merge: (1) `go vet ./...` and `go test ./internal/api/ ./sdk/...` must at least BUILD - a test package that fails to compile hides every fork guard in it; (2) diff the route table against the previous fork tag: `for r in <prev_tag> HEAD; do git show $r:internal/api/server_routes.go $r:internal/api/server.go | grep -oE '[a-zA-Z0-9]+\.(GET|POST|PUT|PATCH|DELETE|Any)\("[^"]+"' | sort -u > /tmp/routes-$r; done; comm -23 /tmp/routes-<prev_tag> /tmp/routes-HEAD` must be empty unless the removal is intentional; (3) for every fork commit since the previous release (`git log --author=jc01rho --no-merges <prev_tag>..`), confirm its added identifiers still exist (`git show <sha> | grep '^+' ` keywords -> `git grep`). Every fork-only public route must be listed in `internal/api/server_fork_routes_test.go`; add new fork routes there and never delete an entry to make a merge pass.
- **Post-merge local-feature check (MANDATORY)**: upstream merges restructure `sdk/cliproxy/auth/conductor.go` (split into `conductor_execution.go`/`conductor_models.go`/etc.) and repeatedly drop local-only features (provider failover budget, threshold routing/billing class, alias-pool session pinning, route fallback, failure logging, quota-backoff constants, OAuth alias bypass, cooldown symbols, Antigravity runtime handoff, weighted-robin global-cycle path). After every `git merge upstream/main`, run `go test ./sdk/cliproxy/auth/` — these tests encode the documented fork behavior (`README.md` ~lines 6-7). **BUT go test is necessary, not sufficient**: it only encodes TESTED behaviors, so untested local-only features (Antigravity handoff, weighted-robin conductor path, OAuth alias resolution, `effectiveProviderKey`, `seedModelStateKey`, `authDecisionLabel`) are dropped while tests stay green. Also run a symbol-level diff (`comm -23` of `git show 4ccff390:sdk/cliproxy/auth/conductor.go` func-names vs current func-names) and restore any genuinely-missing local-only function from known-good commit `4ccff390`; do NOT edit or delete the tests. Full feature list, the diff command, and the merge procedure live in the umbrella `~/git/cli-proxy/AGENTS.md` ("CLIProxyAPIPlus local-only 기능 보존").
- **Antigravity: upstream verbatim except four fork scheduler features (2026-12-10 owner decision)**: every Antigravity file (executor, translator, `internal/auth/antigravity`, thinking provider, tests) follows upstream. The fork keeps exactly four scheduler-layer Antigravity features and they must survive every merge: primary/standby handoff (`PrimaryInfo`, `isAntigravityHandoffError`/`promoteNextAntigravityPrimary`/`shouldExcludeAntigravityNonPrimary`/`reconcileSoleAntigravityPrimaryLocked`, `primary-handoff`), the Claude/GPT account-move block (`antigravityClaudeOrGPTRoute`), the quota-429 whole-account block (`antigravityQuota429AccountBlock`, `quota-account-block`), and the fork credits gate (`shouldAttemptAntigravityCreditsFallbackForRoute`). Upstream Antigravity tests that assert the opposite default opt into upstream behavior (`SetAntigravityClaudeCreditsFallback(true)`, `quota-account-block: false`) instead of being deleted. The Gemini excess-response alignment was removed and stays removed.
- **Provider-auth access-log guard (MANDATORY)**: after every conductor merge/split, verify `SetProviderAuthInContext` is consumed after auth selection in non-stream, count-token, stream, Home, and Antigravity credits fallback execution paths. `go test ./sdk/cliproxy/auth/ -run 'TestManagerSetsProviderAuthContextForMixedExecutionPaths|TestGinLoggerEndToEndIncludesSelectedProviderAuth'` must pass; otherwise access logs silently lose the upstream provider/auth label while requests still succeed.
- Re-tagging: delete GitHub release assets first, then re-run goreleaser (otherwise `422 already_exists`).
- **Every push requires a version bump.** When pushing code changes to any subdirectory repository, increment the tag suffix and create a new tag. No code should remain untagged on origin.
- Latest tags: `CLIProxyAPIPlus: v7.1.28-1`, `Cli-Proxy-API-Management-Center: v1.14.0-9`, `cpa-usage-keeper: v1.8.6-1`. Re-check before tagging.

## RECENT CHANGES

- **CLIProxyAPIPlus v7.1.28-1**: Token usage logging, gpt-5.5 restore for codex free tier.
- **CLIProxyAPIPlus v7.1.27-1**: Mistral base_url /v1 suffix stripping fix.
- **CLIProxyAPIPlus v7.1.25-2**: Mistral standalone provider, management API key CRUD, TTFT tracking, service tier usage, cache token reporting.
- **CLIProxyAPIPlus v7.1.23-8**: CommandCode null content block fix (400 BAD_REQUEST on tool-heavy conversations).
- **Management Center v1.14.0-9**: UI updates through v1.14.0-4 (priority column, CommandCode provider integration).
- **cpa-usage-keeper v1.8.6-1**: Usage keeper updates.
- Previous: CommandCode synthesizer/diff/SDK/watcher integration, upstream merges (v7.1.24 TTFT, helps migration, claudeCredsForAuthLookup restoration), CommandCode management API handler, config API key, model registration. See git log for full history.
## Code Conventions
- Keep changes small and simple (KISS)
- Comments in English only
- If editing code that already contains non-English comments, translate them to English (don’t add new non-English comments)
- For user-visible strings, keep the existing language used in that file/area
- New Markdown docs should be in English unless the file is explicitly language-specific (e.g. `README_CN.md`)
- As a rule, do not make standalone changes to `internal/translator/`. You may modify it only as part of broader changes elsewhere.
- If a task requires changing only `internal/translator/`, run `gh repo view --json viewerPermission -q .viewerPermission` to confirm you have `WRITE`, `MAINTAIN`, or `ADMIN`. If you do, you may proceed; otherwise, file a GitHub issue including the goal, rationale, and the intended implementation code, then stop further work.
- `internal/runtime/executor/` should contain executors and their unit tests only. Place any helper/supporting files under `internal/runtime/executor/helps/`.
- Do not use `github.com/tidwall/gjson`, `github.com/tidwall/sjson`, Go's standard `encoding/json`, Go's standard `encoding/base64`, or Go's standard `regexp`. Always use `github.com/MoeForge/moego/json`, `github.com/MoeForge/moego/ojson`, `github.com/MoeForge/moego/base64`, and `github.com/MoeForge/moego/regexp` for all JSON, Base64, and regular expression operations. All JSON write operations (`Set`, `SetRaw`, `Delete`, etc.) MUST be performed on `*ojson.Doc` (`ojson.NewDoc` / `ojson.NewDocString`), passing `*ojson.Doc` across mutation stages and serializing only once at the final exit (`doc.Bytes()` / `doc.String()`), rather than mutating raw `[]byte` or `string` payloads directly.
- Payload configuration MUST be the final semantic barrier before sending requests in every executor, including streaming, WebSocket, continuation, retry/fallback, image, and token-count paths where applicable. Complete all built-in payload translation, normalization, injection, and cleanup first, then evaluate and apply user payload rules exactly once to the final business payload. No subsequent logic may overwrite configured values or restore filtered fields. Only necessary transport framing, serialization, signature calculation, and read-only validation may follow without changing business payload semantics. Add regression tests when introducing or changing request-building paths to enforce this ordering.
- Follow `gofmt`; keep imports goimports-style; wrap errors with context where helpful
- Do not use `log.Fatal`/`log.Fatalf` (terminates the process); prefer returning errors and logging via logrus
- Shadowed variables: use method suffix (`errStart := server.Start()`)
- Wrap defer errors: `defer func() { if err := f.Close(); err != nil { log.Errorf(...) } }()`
- Use logrus structured logging; avoid leaking secrets/tokens in logs
- Avoid panics in HTTP handlers; prefer logged errors and meaningful HTTP status codes
- Timeouts are allowed only during credential acquisition; after an upstream connection is established, do not set timeouts for any subsequent network behavior. Intentional exceptions that must remain allowed are the Codex websocket liveness deadlines in `internal/runtime/executor/codex_websockets_executor.go`, the wsrelay session deadlines in `internal/wsrelay/session.go`, the management APICall timeout in `internal/api/handlers/management/api_tools.go`, the `cmd/fetch_antigravity_models` utility timeouts, and the per-attempt remote model catalog fetch timeout in `internal/registry/catalog_sources.go`
- Avoid wall-clock `time.Sleep` in TTL, expiration, ordering, or cache-eviction unit tests due to platform timer granularity (e.g. Windows default timer resolution of ~15.6ms) and CI jitter under load; prefer controllable clocks (`nowFunc` / mock clock), explicit timestamp manipulation, or deterministic synchronization primitives.

## Push / PR 규칙

- forked upstream에는 절대 Pull Request를 생성하지 않는다. 모든 push는 `origin`(jc01rho) 브랜치에만 수행한다. upstream remote는 fetch/merge 전용이다.

## 커밋 신원

- 모든 커밋은 **`jc01rho <rkjnice@gmail.com>`** 으로 작성한다. repo-local config(`user.name`/`user.email`)가 이 값으로 고정되어 있으며, 옛 신원 `whrho <whrho@sparrow.im>` 과 그 변형(`노우현 <whrho@sparrow.im>`, `whrho <jc01rho@gmail.com>`, `jc01rho <jc01rho@local>`, `Woohyun Rho <whrho@sparrowfasoo.com>`)은 사용하지 않는다.
- 2026-09-14 에 이 저장소 이력이 이 신원으로 재작성되었다(upstream 계보는 해시까지 불변). 원격 반영에는 force-push 가 필요하고, 이 경우에도 위 태깅 규칙이 적용된다.
- Note: if modifying features that involve CLIProxyAPIHome, check if corresponding updates are needed in the CLIProxyAPIHome repository.
- Endpoints under the `/v0/management` base URL are deprecated and no longer maintained. For any feature changes, do not modify endpoints under `/v0/management` unless necessary to fix compilation errors.
