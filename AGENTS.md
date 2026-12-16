# PROJECT KNOWLEDGE BASE

CLI Proxy monorepo: Go proxy (CLIProxyAPIPlus), React Management Center (Cli-Proxy-API-Management-Center), and usage keeper (cpa-usage-keeper). Root tracks nested projects as gitlinks without .gitmodules. The dashboard was intentionally removed.

## WHERE TO LOOK

| Task | Location |
|---|---|
| Server boot / proxy flags | CLIProxyAPIPlus/cmd/server/main.go |
| Provider auth/execution | CLIProxyAPIPlus/internal/auth/, CLIProxyAPIPlus/internal/runtime/executor/ (keep auth and executor separate) |
| Protocol conversion | CLIProxyAPIPlus/internal/translator/ (format conversion only; no HTTP calls, credential selection, or upstream execution) |
| Management API backend | CLIProxyAPIPlus/internal/api/handlers/management/ (frontend contract in Center src/services/api/) |
| Management UI routes | Cli-Proxy-API-Management-Center/src/router/MainRoutes.tsx, src/pages/ (management.html#/*) |
| Management UI HTTP | Cli-Proxy-API-Management-Center/src/services/api/ (no component-level direct calls) |
| Thinking pipeline | CLIProxyAPIPlus/internal/thinking/apply.go ApplyThinking() -> canonical ThinkingConfig (types.go) -> validate/convert -> ProviderApplier (keep this architecture) |
| Model registry | CLIProxyAPIPlus/internal/registry/ (--local-model disables the remote updater) |
| Usage tracking | cpa-usage-keeper/internal/poller/, cpa-usage-keeper/internal/service/ |

## CODE MAP

main (CLIProxyAPIPlus/cmd/server/main.go) · Service (CLIProxyAPIPlus/sdk/cliproxy/service.go) · AiProvidersPage (Cli-Proxy-API-Management-Center/src/pages/AiProvidersPage.tsx) · MainRoutes (Cli-Proxy-API-Management-Center/src/router/MainRoutes.tsx)

## CROSS-PROJECT CONVENTIONS / ANTI-PATTERNS

- Backend logs must mask tokens, cookies, API keys, and auth headers; use existing masking utilities first.
- Mimocode credentials require an explicit non-empty API key and a models exposure whitelist. Regional endpoints are separate mimocode-api-key entries selected with base-url.
- Management UI state changes go through Zustand actions; components must not mutate store state directly. Management UI HTTP calls go through src/services/api/. management.html changes require rebuilding Center and copying the single-file bundle into CLIProxyAPIPlus/management.html when embedding locally.
- Do not reintroduce Trae-specific provider flows; Trae support is intentionally removed. Do not put private endpoints in user-visible placeholders, fixtures, bundles, or reachable git history. Do not use `as any`, `@ts-ignore`, empty catch blocks, or test deletion to hide failures. Do not commit root gitlinks before committing nested repo changes they point to.

## COMMANDS

```bash
cd CLIProxyAPIPlus && go build ./cmd/server && go test ./...
cd Cli-Proxy-API-Management-Center && npm run type-check && npm run build
cd cpa-usage-keeper && go build ./cmd/server && go test ./...
```

## ACTIVE SUB-DOCUMENTS

CLIProxyAPIPlus/AGENTS.md · CLIProxyAPIPlus/internal/AGENTS.md · CLIProxyAPIPlus/internal/api/AGENTS.md · CLIProxyAPIPlus/internal/api/handlers/management/AGENTS.md · CLIProxyAPIPlus/internal/auth/kiro/AGENTS.md · CLIProxyAPIPlus/internal/config/AGENTS.md · CLIProxyAPIPlus/internal/registry/AGENTS.md · CLIProxyAPIPlus/internal/runtime/executor/AGENTS.md · CLIProxyAPIPlus/internal/translator/AGENTS.md · CLIProxyAPIPlus/internal/util/AGENTS.md · CLIProxyAPIPlus/sdk/AGENTS.md · CLIProxyAPIPlus/sdk/cliproxy/AGENTS.md · CLIProxyAPIPlus/sdk/cliproxy/auth/AGENTS.md · Cli-Proxy-API-Management-Center/AGENTS.md · Cli-Proxy-API-Management-Center/src/components/providers/AGENTS.md · Cli-Proxy-API-Management-Center/src/components/ui/AGENTS.md · Cli-Proxy-API-Management-Center/src/pages/AGENTS.md · Cli-Proxy-API-Management-Center/src/services/api/AGENTS.md · Cli-Proxy-API-Management-Center/src/stores/AGENTS.md · cpa-usage-keeper/AGENTS.md

## NOTES

- Root `git status` is the source of truth for nested project pointers; `.gitmodules` is absent. Search tools may miss nested gitlink files from root. Re-run file discovery inside nested repos when editing subproject AGENTS.md. Do not create release tags from the repository root. Create tags only inside the relevant subdirectory repository.
- **Tag versioning workflow**: 1) `git fetch --tags upstream` to fetch upstream latest tags. 2) `git ls-remote --tags upstream | grep -E 'refs/tags/v[0-9]' | sed 's|.*refs/tags/||' | sort -V | tail -10` to identify the latest upstream base version. 3) Use that base version with a sequence suffix: `v<upstream_base>-<sequence>`. Sequence starts at 1 for each new base. For follow-up releases on the same base version, increment the suffix (e.g., `v7.1.22-1` -> `v7.1.22-2`). When upstream releases a new base version (e.g., `v7.1.22`), create a new tag starting at suffix `-1` (e.g., `v7.1.22-1`) even if the previous base had higher suffixes. Only propose a new base tag when the user explicitly wants a new release line or that repository's recent tag history clearly starts a new base series. **Always verify upstream latest tags before tagging.** The repo AGENTS.md `Latest tags` line may be stale; run the fetch command above to get the actual latest. **Every push requires a version bump.** When pushing code changes to any subdirectory repository, increment the tag suffix and create a new tag. No code should remain untagged on origin.
- **Post-merge README.md cleanup (MANDATORY)**: After every `git merge upstream/main`, remove the upstream Sponsor section from README.md, README_CN.md, and README_JA.md. The upstream's `## Sponsor` block (PackyCode, AICodeMirror, BmoPlus, VisionCoder, APIKEY.FUN, RunAPI) must NOT appear in the fork. Keep only the `## Overview` and other content. Verify with: `grep -n "## Sponsor" README.md README_CN.md README_JA.md` should return nothing. Also check `server.go` for duplicate route registration after merging.
- **Fork-only feature preservation is not limited to the conductor (MANDATORY)**: an upstream merge can drop the one line that wires a fork feature while its handler/executor code survives and compiles (the v8 merge dropped `v1.POST("/systemone")`, causing a production 404, and dropped `homeModelEntry.maxInputTokens` from the models.dev limits feature, leaving `internal/api` tests unbuildable). After every merge: (1) `go vet ./...` and `go test ./internal/api/ ./sdk/...` must at least BUILD; a test package that fails to compile hides every fork guard in it. (2) Diff the route table against the previous fork tag: `for r in <prev_tag> HEAD; do git show $r:internal/api/server_routes.go $r:internal/api/server.go | grep -oE '[a-zA-Z0-9]+\.(GET|POST|PUT|PATCH|DELETE|Any)\("[^"]+"' | sort -u > /tmp/routes-$r; done; comm -23 /tmp/routes-<prev_tag> /tmp/routes-HEAD` must be empty unless the removal is intentional. (3) For every fork commit since the previous release (`git log --author=jc01rho --no-merges <prev_tag>..`), confirm its added identifiers still exist (`git show <sha> | grep '^+'` keywords -> `git grep`). Every fork-only public route must be listed in `internal/api/server_fork_routes_test.go`; add new fork routes there and never delete an entry to make a merge pass.
- **Post-merge local-feature check (MANDATORY)**: upstream merges restructure `sdk/cliproxy/auth/conductor.go` (split into `conductor_execution.go`/`conductor_models.go`/etc.) and repeatedly drop local-only features (provider failover budget, threshold routing/billing class, alias-pool session pinning, route fallback, failure logging, quota-backoff constants, OAuth alias bypass, cooldown symbols, Antigravity runtime handoff, weighted-robin global-cycle path). Run `go test ./sdk/cliproxy/auth/` after every merge, but remember that it only encodes TESTED behaviors; untested local-only features (Antigravity handoff, weighted-robin conductor path, OAuth alias resolution, `effectiveProviderKey`, `seedModelStateKey`, `authDecisionLabel`) can be dropped while tests stay green. Also run a symbol-level diff (`comm -23` of `git show 4ccff390:sdk/cliproxy/auth/conductor.go` func-names vs current func-names) and restore any genuinely-missing local-only function from known-good commit `4ccff390`; do NOT edit or delete the tests. The full feature list, the diff command, and the merge procedure live in the umbrella `~/git/cli-proxy/AGENTS.md` ("CLIProxyAPIPlus local-only 기능 보존").
- **Antigravity: upstream verbatim except four fork scheduler features (2026-12-10 owner decision)**: every Antigravity file (executor, translator, `internal/auth/antigravity`, thinking provider, tests) follows upstream. The fork keeps exactly four scheduler-layer Antigravity features and they must survive every merge: primary/standby handoff (`PrimaryInfo`, `isAntigravityHandoffError`/`promoteNextAntigravityPrimary`/`shouldExcludeAntigravityNonPrimary`/`reconcileSoleAntigravityPrimaryLocked`, `primary-handoff`), the Claude/GPT account-move block (`antigravityClaudeOrGPTRoute`), the quota-429 whole-account block (`antigravityQuota429AccountBlock`, `quota-account-block`), and the fork credits gate (`shouldAttemptAntigravityCreditsFallbackForRoute`). Upstream Antigravity tests that assert the opposite default opt into upstream behavior (`SetAntigravityClaudeCreditsFallback(true)`, `quota-account-block: false`) instead of being deleted. The Gemini excess-response alignment was removed and stays removed.
- **Provider-auth access-log guard (MANDATORY)**: after every conductor merge/split, verify `SetProviderAuthInContext` is consumed after auth selection in non-stream, count-token, stream, Home, and Antigravity credits fallback execution paths. `go test ./sdk/cliproxy/auth/ -run 'TestManagerSetsProviderAuthContextForMixedExecutionPaths|TestGinLoggerEndToEndIncludesSelectedProviderAuth'` must pass; otherwise access logs silently lose the upstream provider/auth label while requests still succeed.
- Re-tagging: delete GitHub release assets first, then re-run goreleaser (otherwise `422 already_exists`).
- Latest tags: `CLIProxyAPIPlus: v7.1.28-1`, `Cli-Proxy-API-Management-Center: v1.14.0-9`, `cpa-usage-keeper: v1.8.6-1`. Re-check before tagging.

## RECENT CHANGES

- **CLIProxyAPIPlus v7.1.28-1**: Token usage logging, gpt-5.5 restore for codex free tier. **v7.1.27-1**: Mistral base_url /v1 suffix stripping fix. **v7.1.25-2**: Mistral standalone provider, management API key CRUD, TTFT tracking, service tier usage, cache token reporting. **v7.1.23-8**: CommandCode null content block fix (400 BAD_REQUEST on tool-heavy conversations). **Management Center v1.14.0-9**, **cpa-usage-keeper v1.8.6-1**.

## Shared Credential Logic
- Implement shared credential rules once in CLIProxyAPI and expose them through its public SDK. CLIProxyAPIHome must call the SDK directly and keep only project-specific logic, such as persistence and cluster scheduling.
- Verify that CLIProxyAPIHome inherits compatible rule changes for existing providers by updating only the CLIProxyAPI dependency in `go.mod`.

## Code Conventions

- Keep changes small and simple (KISS). Comments in English only; if editing code that already has non-English comments, translate them to English. For user-visible strings, keep the existing language. New Markdown docs should be in English unless the file is explicitly language-specific.
- As a rule, do not make standalone changes to `internal/translator/`. You may modify it only as part of broader changes elsewhere. If a task requires changing only `internal/translator/`, run `gh repo view --json viewerPermission -q .viewerPermission` to confirm `WRITE`, `MAINTAIN`, or `ADMIN`. If you have it, proceed; otherwise file a GitHub issue with the goal, rationale, and intended implementation code, then stop.
- `internal/runtime/executor/` should contain executors and their unit tests only. Put helper/supporting files under `internal/runtime/executor/helps/`.
- Do not use `github.com/tidwall/gjson`, `github.com/tidwall/sjson`, Go's standard `encoding/json`, Go's standard `encoding/base64`, or Go's standard `regexp`. Always use `github.com/MoeForge/moego/json`, `github.com/MoeForge/moego/ojson`, `github.com/MoeForge/moego/base64`, and `github.com/MoeForge/moego/regexp`. All JSON writes (`Set`, `SetRaw`, `Delete`, etc.) MUST be on `*ojson.Doc`, pass `*ojson.Doc` across mutation stages, and serialize once at the final exit (`doc.Bytes()` / `doc.String()`).
- Payload configuration MUST be the final semantic barrier before sending requests in every executor, including streaming, WebSocket, continuation, retry/fallback, image, and token-count paths where applicable. Complete all built-in payload translation, normalization, injection, and cleanup first, then evaluate and apply user payload rules exactly once to the final business payload. No subsequent logic may overwrite configured values or restore filtered fields. Only necessary transport framing, serialization, signature calculation, and read-only validation may follow without changing business payload semantics. Add regression tests when introducing or changing request-building paths to enforce this ordering.
- Follow `gofmt`; keep imports goimports-style; wrap errors with context where helpful. Do not use `log.Fatal`/`log.Fatalf` (terminates the process); prefer returning errors and logging via logrus. Shadowed variables: use method suffix (`errStart := server.Start()`). Wrap defer errors: `defer func() { if err := f.Close(); err != nil { log.Errorf(...) } }()`. Use logrus structured logging; avoid leaking secrets/tokens in logs. Avoid panics in HTTP handlers; prefer logged errors and meaningful HTTP status codes.
- Timeouts are allowed only during credential acquisition; after an upstream connection is established, do not set timeouts for any subsequent network behavior. Intentional exceptions that must remain allowed are the Codex websocket liveness deadlines in `internal/runtime/executor/codex_websockets_executor.go`, the wsrelay session deadlines in `internal/wsrelay/session.go`, the management APICall timeout in `internal/api/handlers/management/api_tools.go`, the `cmd/fetch_antigravity_models` utility timeouts, and the per-attempt remote model catalog fetch timeout in `internal/registry/catalog_sources.go`
- Avoid wall-clock `time.Sleep` in TTL, expiration, ordering, or cache-eviction unit tests due to platform timer granularity (e.g. Windows default timer resolution of ~15.6ms) and CI jitter under load; prefer controllable clocks (`nowFunc` / mock clock), explicit timestamp manipulation, or deterministic synchronization primitives.

## Push / PR rules

- Never open a Pull Request against the forked upstream. All pushes go to `origin` (jc01rho) branches only. The upstream remote is fetch/merge only.

## Commit identity

- Every commit must be authored as **`jc01rho <rkjnice@gmail.com>`**. The repo-local config (`user.name`/`user.email`) is fixed to that value. Do not use the old identity `whrho <whrho@sparrow.im>` or its variants (`노우현 <whrho@sparrow.im>`, `whrho <jc01rho@gmail.com>`, `jc01rho <jc01rho@local>`, `Woohyun Rho <whrho@sparrowfasoo.com>`).
- On 2026-09-14 this repository history was rewritten to that identity (the upstream lineage stays hash-identical). Reflecting it on the remote requires a force-push, and the tagging rules above apply in that case too.

## Other

- Note: if modifying features that involve CLIProxyAPIHome, check if corresponding updates are needed in the CLIProxyAPIHome repository.
- Endpoints under the `/v0/management` base URL are deprecated and no longer maintained. For any feature changes, do not modify endpoints under `/v0/management` unless necessary to fix compilation errors.

