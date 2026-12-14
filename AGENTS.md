# PROJECT KNOWLEDGE BASE

CLI Proxy monorepo: Go proxy (CLIProxyAPIPlus), React 관리 UI (Cli-Proxy-API-Management-Center), usage keeper (cpa-usage-keeper). The root tracks nested projects as gitlinks without .gitmodules. The dashboard was intentionally removed.

## WHERE TO LOOK

| Task | Location |
|---|---|
| 서버 부팅 / proxy flags | CLIProxyAPIPlus/cmd/server/main.go |
| Provider auth/execution | CLIProxyAPIPlus/internal/auth/, CLIProxyAPIPlus/internal/runtime/executor/ (auth와 executor 분리 유지) |
| Protocol conversion | CLIProxyAPIPlus/internal/translator/ (순수 변환만, HTTP 호출·credential 선택·상류 실행 금지) |
| Management API backend | CLIProxyAPIPlus/internal/api/handlers/management/ (프론트 계약은 Center src/services/api/) |
| Management UI routes | Cli-Proxy-API-Management-Center/src/router/MainRoutes.tsx, src/pages/ (management.html#/*) |
| Management UI HTTP | Cli-Proxy-API-Management-Center/src/services/api/ (컴포넌트 직접 호출 금지) |
| Thinking pipeline | CLIProxyAPIPlus/internal/thinking/apply.go ApplyThinking() → canonical ThinkingConfig (types.go) → validate/convert → ProviderApplier (아키텍처 유지) |
| Model registry | CLIProxyAPIPlus/internal/registry/ (--local-model이면 원격 갱신 끔) |
| Usage tracking | cpa-usage-keeper/internal/poller/, cpa-usage-keeper/internal/service/ |

## CODE MAP

main (CLIProxyAPIPlus/cmd/server/main.go) · Service (CLIProxyAPIPlus/sdk/cliproxy/service.go) · AiProvidersPage (Cli-Proxy-API-Management-Center/src/pages/AiProvidersPage.tsx) · MainRoutes (Cli-Proxy-API-Management-Center/src/router/MainRoutes.tsx)

## CROSS-PROJECT CONVENTIONS / ANTI-PATTERNS

- 로그에 토큰·쿠키·API 키·인증 헤더를 남기지 않는다. 마스킹 유틸을 먼저 쓴다.
- Mimocode는 명시적 비어 있지 않은 API 키와 models 화이트리스트가 필요하다. 지역 엔드포인트는 base-url로 선택하는 별도 mimocode-api-key 항목이다.
- 관리 UI 상태는 Zustand 액션으로만 바꾸고, HTTP는 src/services/api/를 거친다. management.html을 바꾸면 Center를 빌드해 단일 번들을 CLIProxyAPIPlus/management.html에 복사한다.
- Trae 전용 흐름을 다시 넣지 않는다. 비공개 엔드포인트를 사용자 화면·픽스처·번들·git 히스토리에 두지 않는다. `as any`·@ts-ignore·빈 catch·테스트 삭제 금지. 중첩 저장소 커밋을 먼저 하고 루트 gitlink를 커밋한다.

## COMMANDS

```bash
cd CLIProxyAPIPlus && go build ./cmd/server && go test ./...
cd Cli-Proxy-API-Management-Center && npm run type-check && npm run build
cd cpa-usage-keeper && go build ./cmd/server && go test ./...
```

## ACTIVE SUB-DOCUMENTS

CLIProxyAPIPlus/AGENTS.md · CLIProxyAPIPlus/internal/AGENTS.md · CLIProxyAPIPlus/internal/api/AGENTS.md · CLIProxyAPIPlus/internal/api/handlers/management/AGENTS.md · CLIProxyAPIPlus/internal/auth/kiro/AGENTS.md · CLIProxyAPIPlus/internal/config/AGENTS.md · CLIProxyAPIPlus/internal/registry/AGENTS.md · CLIProxyAPIPlus/internal/runtime/executor/AGENTS.md · CLIProxyAPIPlus/internal/translator/AGENTS.md · CLIProxyAPIPlus/internal/util/AGENTS.md · CLIProxyAPIPlus/sdk/AGENTS.md · CLIProxyAPIPlus/sdk/cliproxy/AGENTS.md · CLIProxyAPIPlus/sdk/cliproxy/auth/AGENTS.md · Cli-Proxy-API-Management-Center/AGENTS.md · Cli-Proxy-API-Management-Center/src/components/providers/AGENTS.md · Cli-Proxy-API-Management-Center/src/components/ui/AGENTS.md · Cli-Proxy-API-Management-Center/src/pages/AGENTS.md · Cli-Proxy-API-Management-Center/src/services/api/AGENTS.md · Cli-Proxy-API-Management-Center/src/stores/AGENTS.md · cpa-usage-keeper/AGENTS.md

## NOTES

- 루트 `git status`가 중첩 프로젝트 포인터의 기준이다(`.gitmodules` 없음). 검색 도구가 루트에서 gitlink를 놓칠 수 있으니 하위 저장소를 수정할 때는 그 안에서 파일 탐색을 다시 한다. 루트에 릴리스 태그를 만들지 않고 해당 하위 저장소에서만 만든다.
- **Tag versioning workflow**: 1) `git fetch --tags upstream` 2) `git ls-remote --tags upstream | grep -E 'refs/tags/v[0-9]' | sed 's|.*refs/tags/||' | sort -V | tail -10`으로 최신 upstream 베이스 확인 3) `v<upstream_base>-<sequence>` (새 베이스는 seq 1부터, 후속은 증가). Only propose a new base tag when the user explicitly wants a new release line or that repository's recent tag history clearly starts a new base series. 나머지 규칙은 같다. 태그 전 항상 upstream 최신 태그를 재확인한다(AGENTS의 Latest tags는 낡을 수 있다). **Every push requires a version bump**: 하위 저장소 코드 변경을 push할 때마다 태그 접미사를 올리고 새 태그를 만든다. 어떤 코드도 origin에 태그 없이 남기지 않는다.
- **Post-merge README.md cleanup (MANDATORY)**: `git merge upstream/main` 후 README.md·README_CN.md·README_JA.md에서 upstream의 `## Sponsor` 블록(PackyCode, AICodeMirror, BmoPlus, VisionCoder, APIKEY.FUN, RunAPI)을 제거하고 `## Overview` 등 나머지 내용만 남긴다. `grep -n "## Sponsor" README.md README_CN.md README_JA.md`가 비어야 한다. 머지 뒤 `server.go`의 중복 라우트 등록도 확인한다.
- **Fork-only feature preservation is not limited to the conductor (MANDATORY)**: upstream 병합은 핸들러·executor 코드가 컴파일되더라도 배선 한 줄을 떨어뜨릴 수 있다(v8에서 `v1.POST("/systemone")`이 빠져 production 404, `homeModelEntry.maxInputTokens` 손실로 `internal/api` 테스트가 빌드 불가가 된 사례). 매 머지 후: (1) `go vet ./...`와 `go test ./internal/api/ ./sdk/...`가 최소한 BUILD되어야 한다. (2) 직전 포크 태그와 라우트 테이블을 비교한다: `for r in <prev_tag> HEAD; do git show $r:internal/api/server_routes.go $r:internal/api/server.go | grep -oE '[a-zA-Z0-9]+\.(GET|POST|PUT|PATCH|DELETE|Any)\("[^"]+"' | sort -u > /tmp/routes-$r; done; comm -23 /tmp/routes-<prev_tag> /tmp/routes-HEAD`는 의도적 제거 외에는 비어야 한다. (3) 이전 릴리스 이후 포크 커밋마다 추가 식별자가 살아 있는지 확인한다: `git log --author=jc01rho --no-merges <prev_tag>..` → `git show <sha> | grep '^+'` 키워드 → `git grep`. 모든 포크 전용 공개 라우트는 `internal/api/server_fork_routes_test.go`에 등재하고 새 라우트를 추가하며, 통과를 위해 항목을 지우지 않는다.
- **Post-merge local-feature check (MANDATORY)**: `sdk/cliproxy/auth/conductor.go` 분할 뒤에는 provider failover budget, threshold routing/billing class, alias-pool session pinning, route fallback, failure logging, quota-backoff constants, OAuth alias bypass, cooldown, Antigravity runtime handoff, weighted-robin global-cycle path가 반복적으로 빠졌다. `go test ./sdk/cliproxy/auth/`를 반드시 돌리되 테스트에 없는 로컬 기능(Antigravity handoff, weighted-robin conductor path, OAuth alias resolution, `effectiveProviderKey`, `seedModelStateKey`, `authDecisionLabel`)은 테스트가 녹색이어도 빠질 수 있다. `git show 4ccff390:sdk/cliproxy/auth/conductor.go` 함수명과 현재 함수명을 `comm -23`으로 대조하고 실제 누락된 로컬 전용 함수는 known-good commit `4ccff390`에서 복원한다. 테스트를 편집·삭제하지 않는다. 전체 기능 목록·diff 명령·머지 절차는 상위 `~/git/cli-proxy/AGENTS.md`의 "CLIProxyAPIPlus local-only 기능 보존"에 있다.
- **Antigravity: upstream verbatim except four fork scheduler features (2026-12-10 owner decision)**: Antigravity의 모든 파일(executor, translator, `internal/auth/antigravity`, thinking provider, 테스트)은 upstream을 따른다. 포크가 남기는 것은 scheduler 계층 4가지뿐이다: primary/standby handoff(`{PrimaryInfo, isAntigravityHandoffError, promoteNextAntigravityPrimary, shouldExcludeAntigravityNonPrimary, reconcileSoleAntigravityPrimaryLocked}`, `primary-handoff`), Claude/GPT account-move block(`{antigravityClaudeOrGPTRoute}`), quota-429 whole-account block(`{antigravityQuota429AccountBlock}`, `quota-account-block`), fork credits gate(`{shouldAttemptAntigravityCreditsFallbackForRoute}`). 반대 기본값을 단언하는 upstream Antigravity 테스트는 삭제하지 말고 `SetAntigravityClaudeCreditsFallback(true)`, `quota-account-block: false`로 upstream 동작을 명시적으로 켠다. Gemini excess-response alignment는 제거된 채로 둔다.
- **Provider-auth access-log guard (MANDATORY)**: conductor 머지·분할 뒤 비스트림·count-token·스트림·Home·Antigravity credits fallback 경로에서 `SetProviderAuthInContext`가 인증 선택 뒤 소비되는지 확인한다. `go test ./sdk/cliproxy/auth/ -run 'TestManagerSetsProviderAuthContextForMixedExecutionPaths|TestGinLoggerEndToEndIncludesSelectedProviderAuth'`가 통과해야 한다. 아니면 요청이 성공해도 접근 로그의 upstream provider/auth 라벨이 조용히 사라진다.
- Re-tagging: 먼저 GitHub release asset을 삭제한 뒤 goreleaser를 다시 실행한다(그렇지 않으면 `422 already_exists`).
- Latest tags: `CLIProxyAPIPlus: v7.1.28-1`, `Cli-Proxy-API-Management-Center: v1.14.0-9`, `cpa-usage-keeper: v1.8.6-1`. 태그 전 재확인한다.

## RECENT CHANGES

- CLIProxyAPIPlus v7.1.28-1: token usage logging, gpt-5.5 restore for codex free tier. v7.1.27-1: Mistral base_url /v1 suffix stripping fix. v7.1.25-2: Mistral standalone provider, management API key CRUD, TTFT tracking, service tier usage, cache token reporting. v7.1.23-8: CommandCode null content block fix (400 BAD_REQUEST on tool-heavy conversations). Management Center v1.14.0-9, cpa-usage-keeper v1.8.6-1.

## Code Conventions

- Keep changes small and simple (KISS). Comments in English only; if editing code that already has non-English comments, translate them to English. For user-visible strings, keep the existing language. New Markdown docs should be in English unless the file is explicitly language-specific.
- As a rule, do not make standalone changes to `internal/translator/`. You may modify it only as part of broader changes elsewhere. If a task requires changing only `internal/translator/`, run `gh repo view --json viewerPermission -q .viewerPermission` to confirm `WRITE`, `MAINTAIN`, or `ADMIN`. If you have it, proceed; otherwise file a GitHub issue with the goal, rationale, and intended implementation code, then stop.
- `internal/runtime/executor/` should contain executors and their unit tests only. Put helper/supporting files under `internal/runtime/executor/helps/`.
- Do not use `github.com/tidwall/gjson`, `github.com/tidwall/sjson`, Go's standard `encoding/json`, Go's standard `encoding/base64`, or Go's standard `regexp`. Always use `github.com/MoeForge/moego/json`, `github.com/MoeForge/moego/ojson`, `github.com/MoeForge/moego/base64`, and `github.com/MoeForge/moego/regexp`. All JSON writes (`Set`, `SetRaw`, `Delete`, etc.) MUST be on `*ojson.Doc`, pass `*ojson.Doc` across mutation stages, and serialize once at the final exit (`doc.Bytes()` / `doc.String()`).
- Payload configuration MUST be the final semantic barrier before sending requests in every executor, including streaming, WebSocket, continuation, retry/fallback, image, and token-count paths where applicable. Complete all built-in payload translation, normalization, injection, and cleanup first, then evaluate and apply user payload rules exactly once to the final business payload. No subsequent logic may overwrite configured values or restore filtered fields. Only necessary transport framing, serialization, signature calculation, and read-only validation may follow without changing business payload semantics. Add regression tests when introducing or changing request-building paths to enforce this ordering.
- Follow `gofmt`; keep imports goimports-style; wrap errors with context where helpful. Do not use `log.Fatal`/`log.Fatalf` (terminates the process); prefer returning errors and logging via logrus. Shadowed variables: use method suffix (`errStart := server.Start()`). Wrap defer errors: `defer func() { if err := f.Close(); err != nil { log.Errorf(...) } }()`. Use logrus structured logging; avoid leaking secrets/tokens in logs. Avoid panics in HTTP handlers; prefer logged errors and meaningful HTTP status codes.
- Timeouts are allowed only during credential acquisition; after an upstream connection is established, do not set timeouts for any subsequent network behavior. Intentional exceptions that must remain allowed are the Codex websocket liveness deadlines in `internal/runtime/executor/codex_websockets_executor.go`, the wsrelay session deadlines in `internal/wsrelay/session.go`, the management APICall timeout in `internal/api/handlers/management/api_tools.go`, the `cmd/fetch_antigravity_models` utility timeouts, and the per-attempt remote model catalog fetch timeout in `internal/registry/catalog_sources.go`
- Avoid wall-clock `time.Sleep` in TTL, expiration, ordering, or cache-eviction unit tests due to platform timer granularity (e.g. Windows default timer resolution of ~15.6ms) and CI jitter under load; prefer controllable clocks (`nowFunc` / mock clock), explicit timestamp manipulation, or deterministic synchronization primitives.

## Push / PR 규칙

- forked upstream에는 절대 Pull Request를 생성하지 않는다. 모든 push는 `origin`(jc01rho) 브랜치에만 수행한다. upstream remote는 fetch/merge 전용이다.

## 커밋 신원

- 모든 커밋은 **`jc01rho <rkjnice@gmail.com>`** 으로 작성한다. repo-local config(`{user.name`, `user.email`})가 이 값으로 고정되어 있으며, 옛 신원 `whrho <whrho@sparrow.im>` 과 그 변형 `노우현 <whrho@sparrow.im>`, `whrho <jc01rho@gmail.com>`, `jc01rho <jc01rho@local>`, `Woohyun Rho <whrho@sparrowfasoo.com>`은 사용하지 않는다.
- 2026-09-14 에 이 저장소 이력이 이 신원으로 재작성되었다(upstream 계보는 해시까지 불변). 원격 반영에는 force-push 가 필요하고, 이 경우에도 위 태깅 규칙이 적용된다.

## 기타

- Note: if modifying features that involve CLIProxyAPIHome, check if corresponding updates are needed in the CLIProxyAPIHome repository.
- Endpoints under the `/v0/management` base URL are deprecated and no longer maintained. For any feature changes, do not modify endpoints under `/v0/management` unless necessary to fix compilation errors.

