package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	minimaxTestRawKey    = "sk-minimax-abcdef123456"
	minimaxTestNestedKey = "sk-nested-uvwxyz987654"
)

func minimaxFollowupRequest(method, body string) (*httptest.ResponseRecorder, *gin.Context) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(method, "/v0/management/minimax-api-key", strings.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	return recorder, ctx
}

// failingSavePath points at a directory that does not exist, so persisting fails.
func failingSavePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "missing", "config.yaml")
}

func TestGetMinimaxKeysMasksStoredKeys(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: minimaxTestRawKey, BaseURL: "https://api.minimaxi.com/anthropic"},
		{BaseURL: "https://api.minimax.io/anthropic", APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: minimaxTestNestedKey}}},
	}}, configFilePath: writeTestConfigFile(t)}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/minimax-api-key", nil)

	h.GetMinimaxKeys(ctx)

	body := recorder.Body.String()
	if strings.Contains(body, minimaxTestRawKey) || strings.Contains(body, minimaxTestNestedKey) {
		t.Fatalf("GET leaked a stored key: %s", body)
	}
	for _, want := range []string{util.HideAPIKey(minimaxTestRawKey), util.HideAPIKey(minimaxTestNestedKey)} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET body missing masked key %q: %s", want, body)
		}
	}
	if h.cfg.MinimaxKey[0].APIKey != minimaxTestRawKey || h.cfg.MinimaxKey[1].APIKeyEntries[0].APIKey != minimaxTestNestedKey {
		t.Fatalf("masking must not change the live config: %+v", h.cfg.MinimaxKey)
	}
}

func TestMinimaxNestedKeyWithConnectionPoolKeepsAuthIndex(t *testing.T) {
	enabled := true
	cfg := &config.Config{MinimaxKey: []config.MinimaxKey{{
		BaseURL: "https://api.minimaxi.com/anthropic",
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{
			{APIKey: minimaxTestNestedKey, ConnectionPool: &config.ProxyConnectionPoolConfig{Enabled: &enabled, IdleConnTimeout: "120s"}},
		},
	}}}
	auths, errSynthesize := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
		Config: cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if errSynthesize != nil || len(auths) != 1 {
		t.Fatalf("Synthesize() = %d auths, err %v", len(auths), errSynthesize)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), auths[0]); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	wantIndex := auths[0].EnsureIndex()
	h := &Handler{cfg: cfg, configFilePath: writeTestConfigFile(t), authManager: manager}

	got := h.minimaxKeysWithAuthIndex()

	if len(got) != 1 || len(got[0].APIKeyEntries) != 1 || got[0].APIKeyEntries[0].AuthIndex != wantIndex {
		t.Fatalf("nested auth-index = %+v, want %q", got, wantIndex)
	}
}

func TestPutMinimaxKeysRestoresMaskedKeys(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: minimaxTestRawKey, BaseURL: "https://api.minimaxi.com/anthropic"},
		{BaseURL: "https://api.minimax.io/anthropic", APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: minimaxTestNestedKey}}},
	}}, configFilePath: writeTestConfigFile(t)}
	body := `[{"api-key":"` + util.HideAPIKey(minimaxTestRawKey) + `","base-url":"https://api.minimaxi.com/anthropic","comment":"edited"},` +
		`{"base-url":"https://api.minimax.io/anthropic","api-key-entries":[{"api-key":"` + util.HideAPIKey(minimaxTestNestedKey) + `"}]}]`
	recorder, ctx := minimaxFollowupRequest(http.MethodPut, body)

	h.PutMinimaxKeys(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if h.cfg.MinimaxKey[0].APIKey != minimaxTestRawKey || h.cfg.MinimaxKey[0].Comment != "edited" {
		t.Fatalf("top-level key not restored: %+v", h.cfg.MinimaxKey[0])
	}
	if got := h.cfg.MinimaxKey[1].APIKeyEntries[0].APIKey; got != minimaxTestNestedKey {
		t.Fatalf("nested key = %q, want the stored key", got)
	}
}

func TestPatchAndDeleteMinimaxKeyAcceptMaskedKey(t *testing.T) {
	newHandler := func() *Handler {
		return &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
			{APIKey: minimaxTestRawKey, BaseURL: "https://api.minimaxi.com/anthropic"},
			{APIKey: "other-key-1234567890", BaseURL: "https://api.minimax.io/anthropic"},
		}}, configFilePath: writeTestConfigFile(t)}
	}
	masked := util.HideAPIKey(minimaxTestRawKey)

	h := newHandler()
	recorder, ctx := minimaxFollowupRequest(http.MethodPatch, `{"match":"`+masked+`","value":{"comment":"patched"}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusOK || h.cfg.MinimaxKey[0].Comment != "patched" {
		t.Fatalf("PATCH by mask = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[0])
	}

	h = newHandler()
	recorder = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key?api-key="+masked, nil)
	h.DeleteMinimaxKey(ctx)
	if recorder.Code != http.StatusOK || len(h.cfg.MinimaxKey) != 1 || h.cfg.MinimaxKey[0].APIKey != "other-key-1234567890" {
		t.Fatalf("DELETE by mask = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyRejectsAmbiguousMask(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: "abcd-1111-wxyz"},
		{APIKey: "abcd-2222-wxyz"},
	}}, configFilePath: writeTestConfigFile(t)}
	recorder, ctx := minimaxFollowupRequest(http.MethodPatch, `{"match":"`+util.HideAPIKey("abcd-1111-wxyz")+`","value":{"comment":"x"}}`)

	h.PatchMinimaxKey(ctx)

	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "matches several stored keys") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
}

func TestPutMinimaxKeysRollsBackWhenSaveFails(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: minimaxTestRawKey}}}, configFilePath: failingSavePath(t)}
	recorder, ctx := minimaxFollowupRequest(http.MethodPut, `[{"api-key":"replacement-key"}]`)

	h.PutMinimaxKeys(ctx)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("PUT status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.MinimaxKey) != 1 || h.cfg.MinimaxKey[0].APIKey != minimaxTestRawKey {
		t.Fatalf("live config kept a PUT that was not saved: %+v", h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyRollsBackWhenSaveFails(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: minimaxTestRawKey, Comment: "before"}}}, configFilePath: failingSavePath(t)}
	recorder, ctx := minimaxFollowupRequest(http.MethodPatch, `{"index":0,"value":{"comment":"after"}}`)

	h.PatchMinimaxKey(ctx)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("PATCH status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if h.cfg.MinimaxKey[0].Comment != "before" {
		t.Fatalf("live config kept a PATCH that was not saved: %+v", h.cfg.MinimaxKey[0])
	}
}

func TestDeleteMinimaxKeyRollsBackWhenSaveFails(t *testing.T) {
	newHandler := func() *Handler {
		return &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
			{BaseURL: "https://api.minimaxi.com/anthropic", APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested-one"}, {APIKey: "nested-two"}}},
			{APIKey: "second-group"},
		}}, configFilePath: failingSavePath(t)}
	}
	for name, target := range map[string]string{
		"nested key by api-key": "?api-key=nested-one",
		"group by index":        "?index=0",
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandler()
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key"+target, nil)

			h.DeleteMinimaxKey(ctx)

			if recorder.Code != http.StatusInternalServerError {
				t.Fatalf("DELETE status = %d; body=%s", recorder.Code, recorder.Body.String())
			}
			if len(h.cfg.MinimaxKey) != 2 || len(h.cfg.MinimaxKey[0].APIKeyEntries) != 2 ||
				h.cfg.MinimaxKey[0].APIKeyEntries[0].APIKey != "nested-one" || h.cfg.MinimaxKey[1].APIKey != "second-group" {
				t.Fatalf("live config kept a DELETE that was not saved: %+v", h.cfg.MinimaxKey)
			}
		})
	}
}

func TestMinimaxSingleKeyWeightIsValidatedAndStored(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: minimaxTestRawKey}}}, configFilePath: writeTestConfigFile(t)}

	recorder, ctx := minimaxFollowupRequest(http.MethodPatch, `{"index":0,"value":{"weight":3}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusOK || h.cfg.MinimaxKey[0].Weight == nil || *h.cfg.MinimaxKey[0].Weight != 3 {
		t.Fatalf("PATCH weight = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[0].Weight)
	}

	recorder, ctx = minimaxFollowupRequest(http.MethodPatch, `{"index":0,"value":{"weight":2000000}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusBadRequest || *h.cfg.MinimaxKey[0].Weight != 3 {
		t.Fatalf("invalid PATCH weight = %d %s", recorder.Code, recorder.Body.String())
	}

	recorder, ctx = minimaxFollowupRequest(http.MethodPut, `[{"api-key":"k","weight":2000000}]`)
	h.PutMinimaxKeys(ctx)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid PUT weight = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestPutMinimaxKeysRejectsDuplicateAlias(t *testing.T) {
	h := &Handler{cfg: &config.Config{}, configFilePath: writeTestConfigFile(t)}
	recorder, ctx := minimaxFollowupRequest(http.MethodPut, `[{"api-key":"k","models":[{"name":"MiniMax-M3","alias":"m"},{"name":"MiniMax-M4","alias":"M"}]}]`)

	h.PutMinimaxKeys(ctx)

	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "duplicate alias") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.MinimaxKey) != 0 {
		t.Fatalf("rejected PUT changed the live config: %+v", h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyRestoresMaskedValues(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: minimaxTestRawKey},
		{APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: minimaxTestNestedKey}}},
	}}, configFilePath: writeTestConfigFile(t)}

	recorder, ctx := minimaxFollowupRequest(http.MethodPatch, `{"index":0,"value":{"api-key":"`+util.HideAPIKey(minimaxTestRawKey)+`","comment":"c"}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusOK || h.cfg.MinimaxKey[0].APIKey != minimaxTestRawKey {
		t.Fatalf("PATCH api-key mask = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[0])
	}

	recorder, ctx = minimaxFollowupRequest(http.MethodPatch, `{"index":1,"value":{"api-key-entries":[{"api-key":"`+util.HideAPIKey(minimaxTestNestedKey)+`","comment":"n"}]}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusOK || h.cfg.MinimaxKey[1].APIKeyEntries[0].APIKey != minimaxTestNestedKey || h.cfg.MinimaxKey[1].APIKeyEntries[0].Comment != "n" {
		t.Fatalf("PATCH api-key-entries mask = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[1])
	}
}

func TestMinimaxWritesRejectAmbiguousAndStaleMasks(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: "abcd-1111-wxyz"},
		{APIKey: "abcd-2222-wxyz"},
	}}, configFilePath: writeTestConfigFile(t)}
	ambiguous := util.HideAPIKey("abcd-1111-wxyz")
	stale := "zzzz...zzzz"

	recorder, ctx := minimaxFollowupRequest(http.MethodPut, `[{"api-key":"`+ambiguous+`"}]`)
	h.PutMinimaxKeys(ctx)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "matches several stored keys") {
		t.Fatalf("PUT ambiguous mask = %d %s", recorder.Code, recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key?api-key="+ambiguous, nil)
	h.DeleteMinimaxKey(ctx)
	if recorder.Code != http.StatusBadRequest || len(h.cfg.MinimaxKey) != 2 {
		t.Fatalf("DELETE ambiguous mask = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey)
	}

	recorder, ctx = minimaxFollowupRequest(http.MethodPut, `[{"api-key":"`+stale+`"}]`)
	h.PutMinimaxKeys(ctx)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "matches no stored key") || len(h.cfg.MinimaxKey) != 2 {
		t.Fatalf("PUT stale mask = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey)
	}

	recorder, ctx = minimaxFollowupRequest(http.MethodPatch, `{"index":0,"value":{"api-key":"`+stale+`"}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusBadRequest || h.cfg.MinimaxKey[0].APIKey != "abcd-1111-wxyz" {
		t.Fatalf("PATCH stale mask = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[0])
	}
}

func TestMinimaxShortKeysRoundTripThroughMasking(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: "abcde"},
		{APIKey: "abcdef12"},
		{APIKey: "abc"},
	}}, configFilePath: writeTestConfigFile(t)}
	body := `[{"api-key":"` + util.HideAPIKey("abcde") + `"},{"api-key":"` + util.HideAPIKey("abcdef12") + `"},{"api-key":"` + util.HideAPIKey("abc") + `"}]`
	recorder, ctx := minimaxFollowupRequest(http.MethodPut, body)

	h.PutMinimaxKeys(ctx)

	if recorder.Code != http.StatusOK || len(h.cfg.MinimaxKey) != 3 ||
		h.cfg.MinimaxKey[0].APIKey != "abcde" || h.cfg.MinimaxKey[1].APIKey != "abcdef12" || h.cfg.MinimaxKey[2].APIKey != "abc" {
		t.Fatalf("PUT of masked short keys = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyRejectsDuplicateAlias(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: "k", Models: []config.MinimaxModel{{Name: "MiniMax-M3", Alias: "m"}}}}}, configFilePath: writeTestConfigFile(t)}
	recorder, ctx := minimaxFollowupRequest(http.MethodPatch, `{"index":0,"value":{"models":[{"name":"MiniMax-M3","alias":"m"},{"name":"MiniMax-M4","alias":"M"}]}}`)

	h.PatchMinimaxKey(ctx)

	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "duplicate alias") || len(h.cfg.MinimaxKey[0].Models) != 1 {
		t.Fatalf("PATCH duplicate alias = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[0].Models)
	}
}

func TestPatchMinimaxKeyGroupedEntryWeightHandling(t *testing.T) {
	weight := 3
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: "single", Weight: &weight},
		{APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "grouped"}}},
	}}, configFilePath: writeTestConfigFile(t)}

	recorder, ctx := minimaxFollowupRequest(http.MethodPatch, `{"index":1,"value":{"weight":5}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusBadRequest || h.cfg.MinimaxKey[1].Weight != nil {
		t.Fatalf("group-level weight = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[1].Weight)
	}

	recorder, ctx = minimaxFollowupRequest(http.MethodPatch, `{"index":0,"value":{"api-key":"","api-key-entries":[{"api-key":"moved","weight":2}]}}`)
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusOK || h.cfg.MinimaxKey[0].Weight != nil || *h.cfg.MinimaxKey[0].APIKeyEntries[0].Weight != 2 {
		t.Fatalf("single->group conversion = %d %s / %+v", recorder.Code, recorder.Body.String(), h.cfg.MinimaxKey[0])
	}
}
