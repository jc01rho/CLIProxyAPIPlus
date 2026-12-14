# PROJECT KNOWLEDGE BASE

cli-proxy/: Go proxy (CLIProxyAPIPlus), React 관리 UI (Cli-Proxy-API-Management-Center), usage keeper (cpa-usage-keeper). 루트는 gitlink만으로 추적하고 .gitmodules는 없다. 대시보드는 제거됨.

## WHERE TO LOOK

| 작업 | 위치 |
|---|---|
| 서버 부팅 | CLIProxyAPIPlus/cmd/server/main.go |
| provider auth/execution | internal/auth/, internal/runtime/executor/ (auth와 executor 분리 유지) |
| 프로토콜 변환 | internal/translator/ (순수 변환만, 네트워크 호출 금지) |
| 관리 API 백엔드 | internal/api/handlers/management/ (프론트 계약은 Center src/services/api/) |
| 관리 UI 라우트 | Cli-Proxy-API-Management-Center/src/router/MainRoutes.tsx, src/pages/ (management.html#/*) |
| 관리 UI HTTP | Cli-Proxy-API-Management-Center/src/services/api/ (컴포넌트에서 직접 호출 금지) |
| Thinking 파이프라인 | internal/thinking/ApplyThinking → canonical ThinkingConfig → ProviderApplier (깨지 말 것) |
| 모델 레지스트리 | internal/registry/ (원격 업데이트; --local-model로 끔) |
| Usage | cpa-usage-keeper/internal/poller/, internal/service/ |

## CODE MAP

main (cmd/server/main.go) · Service (sdk/cliproxy/service.go) · AiProvidersPage (Center AiProvidersPage.tsx) · MainRoutes (Center router)

## CONVENTIONS / ANTI-PATTERNS

- 로그에 토큰·쿠키·API 키·인증 헤더를 남기지 않는다. 마스킹 유틸을 먼저 쓴다.
- Mimocode는 명시적 API 키와 models 화이트리스트가 필요하다. 지역 엔드포인트는 base-url로 별도 항목.
- 관리 UI 상태는 Zustand 액션으로만 바꾸고, HTTP는 src/services/api/를 거친다. management.html을 바꾸면 Center를 빌드해 CLIProxyAPIPlus/management.html에 복사한다.
- Trae 전용 흐름을 다시 넣지 않는다. 비공개 엔드포인트를 사용자 화면·픽스처·히스토리에 넣지 않는다. `as any`·@ts-ignore·빈 catch·테스트 삭제 금지. 중첩 저장소 커밋 후 루트 gitlink를 커밋한다.
- 번역기는 순수 변환만: HTTP 호출·credential 선택·상류 실행을 넣지 않는다.

## COMMANDS

```bash
cd CLIProxyAPIPlus && go build ./cmd/server && go test ./...
cd Cli-Proxy-API-Management-Center && npm run type-check && npm run build
cd cpa-usage-keeper && go build ./cmd/server && go test ./...
```

## NOTES (핵심만)

- 루트 `git status`가 중첩 포인터의 기준이다. 파일 탐색이 루트에서 안 보이면 중첩 저장소 안에서 다시 찾는다.
- 루트에 릴리스 태그를 만들지 않는다. 태그는 해당 하위 저장소에서만 만든다. **태그 규칙**: 1) `git fetch --tags upstream` 2) `git ls-remote --tags upstream | grep -E 'refs/tags/v[0-9]' | sed 's|.*refs/tags/||' | sort -V | tail -10`으로 최신 베이스 확인 3) 베이스 `v<upstream>-<seq>` (새 베이스는 seq 1부터). 후속 릴리스는 seq 증가. 태그 전 반드시 upstream 최신 태그를 재확인한다. **모든 push는 버전 범프+태그가 필요하다.** 최신 태그는 사용 전에 항상 재확인한다.
- `git merge upstream/main` 뒤 README.md/README_CN.md/README_JA.md에서 Sponsor 섹션을 제거한다(`grep -n "## Sponsor"`가 비어야 한다). 머지 뒤 `server.go` 라우트 중복을 확인한다.
- **Fork 보존(MANDATORY)**: 머지 후 (1) `go vet ./... && go test ./internal/api/ ./sdk/...`가 최소 빌드돼야 하고 (2) 직전 포크 태그와 라우트 테이블을 `comm -23`으로 대조해 의도치 않은 제거가 없어야 하며 (3) 포크 커밋의 신규 식별자가 살아 있는지 확인한다. 모든 포크 전용 공개 라우트는 internal/api/server_fork_routes_test.go에 등재한다. `sdk/cliproxy/auth/conductor_*` 분할 뒤에는 `go test ./sdk/cliproxy/auth/`와 심볼 diff를 모두 돌린다(테스트에 없는 로컬 기능인 Antigravity handoff, weighted-robin, OAuth alias, effectiveProviderKey, seedModelStateKey, authDecisionLabel 등). 삭제·수정된 테스트로 통과시키지 않는다.
- **Antigravity(fork)**: upstream verbatim이 기본이고, 포크가 남기는 것은 scheduler 4가지뿐이다(primary/standby handoff, Claude/GPT account-move block, quota-429 whole-account block, credits gate). upstream 테스트가 반대 기본값을 말하면 테스트 쪽에서 upstream 동작을 명시적으로 켠다(삭제 금지). Gemini excess-response alignment는 제거된 채로 둔다.
- **Provider-auth access-log guard(MANDATORY)**: conductor 머지·분할 뒤 비스트림·count-token·스트림·Home·크레딧 폴백에서 SetProviderAuthInContext가 인증 선택 뒤 소비되는지 확인한다. `TestManagerSetsProviderAuthContextForMixedExecutionPaths|TestGinLoggerEndToEndIncludesSelectedProviderAuth`가 통과해야 한다.
- 재태깅 시 GitHub 릴리스 자산을 먼저 지운다(422 already_exists 방지).
- Latest tags: `CLIProxyAPIPlus: v7.1.28-1`, `Cli-Proxy-API-Management-Center: v1.14.0-9`, `cpa-usage-keeper: v1.8.6-1` (태그 전 재확인).

## RECENT CHANGES

- v7.1.28-1: 토큰 사용량 로깅, gpt-5.5 복원. v7.1.27-1: Mistral base_url `/v1` 접미사 fix. v7.1.25-2: Mistral 독립 provider, key CRUD, TTFT, service tier, cache token. v7.1.23-8: CommandCode null 블록 fix(400). Center v1.14.0-9, keeper v1.8.6-1.
## Code Conventions

- 변경은 작게, 단순하게(KISS). 주석은 영어로만(비영어 주석이 있으면 영어로 번역). 사용자 노출 문자열은 기존 파일 언어를 유지한다. 새 마크다운은 영어(언어 전용 파일 제외).
- `internal/translator/` 단독 변경 금지. 더 넓은 변경의 일부로만 수정한다. 단독으로만 필요하면 `gh repo view --json viewerPermission -q .viewerPermission`으로 WRITE 이상을 확인한 뒤에만 진행하고, 아니면 이슈를 등록하고 멈춘다.
- `internal/runtime/executor/`에는 executor와 그 단위 테스트만 둔다. 헬퍼는 `helps/` 아래에 둔다.
- `tidwall/gjson·sjson`, 표준 `encoding/json`, 표준 `encoding/base64`, 표준 `regexp` 금지. 항상 `MoeForge/moego/json`, `ojson`, `base64`, `regexp`를 쓴다. JSON 쓰기는 `ojson.Doc`에서만 수행하고 마지막에 한 번만 직렬화한다.
- Payload 설정은 모든 executor에서 요청 전 마지막 장벽으로, 정확히 한 번 적용한다. 그 뒤 설정값을 덮거나 필터를 복원하지 않는다.
- `gofmt`·goimports 스타일을 따르고 에러는 맥락을 붙여 감싼다. log.Fatal 금지(에러 반환·logrus). 그림자 변수는 접미사(`errStart`). defer 에러를 감싼다. 비밀을 로그에 남기지 않는다. HTTP 핸들러에서 panic을 피한다.
- 타임아웃은 자격증명 획득 중에만 허용한다. 상류 연결 뒤에는 설정하지 않는다(예외: Codex websocket, wsrelay, management APICall, fetch_antigravity_models, catalog fetch).
- TTL·만료·순서·캐시 테스트에서 wall-clock `time.Sleep`을 피한다. 제어 가능한 clock이나 명시적 타임스탬프·동기화를 쓴다.

## Push / PR 규칙

- forked upstream에는 절대 PR을 만들지 않는다. 모든 push는 `origin`(jc01rho) 브랜치에만 한다. upstream은 fetch/merge 전용이다.

## 커밋 신원

- 모든 커밋은 **`jc01rho <rkjnice@gmail.com>`** 으로 한다. 옛 신원(`whrho <whrho@sparrow.im>` 등)은 쓰지 않는다. CLIProxyAPIHome 관련 기능은 해당 저장소 업데이트 필요 여부도 확인한다. `/v0/management` 엔드포인트는 deprecated이며 컴파일 에러 수정 외에는 건드리지 않는다.
