package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestPutMinimaxKeysRejectsEmptyAPIKey(t *testing.T) {
	h := &Handler{cfg: &config.Config{}, configFilePath: writeTestConfigFile(t)}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/v0/management/minimax-api-key", strings.NewReader(`[{"base-url":"https://api.minimaxi.com/anthropic","models":[{"name":"MiniMax-M3"}]}]`))
	ctx.Request.Header.Set("Content-Type", "application/json")

	h.PutMinimaxKeys(ctx)

	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "api-key is required") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
}

func TestPutAndGetMinimaxKeys(t *testing.T) {
	h := &Handler{cfg: &config.Config{}, configFilePath: writeTestConfigFile(t)}
	putRecorder := httptest.NewRecorder()
	putCtx, _ := gin.CreateTestContext(putRecorder)
	putCtx.Request = httptest.NewRequest(http.MethodPut, "/v0/management/minimax-api-key", strings.NewReader(`[{"api-key":"secret","base-url":"https://api.minimaxi.com/anthropic","models":[{"name":"MiniMax-M3","alias":"m3"}]}]`))
	putCtx.Request.Header.Set("Content-Type", "application/json")
	h.PutMinimaxKeys(putCtx)
	if putRecorder.Code != http.StatusOK {
		t.Fatalf("PUT status = %d; body=%s", putRecorder.Code, putRecorder.Body.String())
	}

	getRecorder := httptest.NewRecorder()
	getCtx, _ := gin.CreateTestContext(getRecorder)
	getCtx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/minimax-api-key", nil)
	h.GetMinimaxKeys(getCtx)
	if getRecorder.Code != http.StatusOK || !strings.Contains(getRecorder.Body.String(), `"minimax-api-key"`) || !strings.Contains(getRecorder.Body.String(), `"MiniMax-M3"`) {
		t.Fatalf("GET status/body = %d/%s", getRecorder.Code, getRecorder.Body.String())
	}
}

func TestPatchMinimaxKeyUpdatesHeadersAndComment(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		APIKey:  "secret",
		BaseURL: "https://api.minimaxi.com/anthropic",
		Models:  []config.MinimaxModel{{Name: "MiniMax-M3"}},
	}}}, configFilePath: writeTestConfigFile(t)}

	patchRecorder := httptest.NewRecorder()
	patchCtx, _ := gin.CreateTestContext(patchRecorder)
	patchCtx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/minimax-api-key", strings.NewReader(`{"index":0,"value":{"headers":{"User-Agent":"custom/1"},"comment":" primary "}}`))
	patchCtx.Request.Header.Set("Content-Type", "application/json")
	h.PatchMinimaxKey(patchCtx)
	if patchRecorder.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d; body=%s", patchRecorder.Code, patchRecorder.Body.String())
	}
	if got := h.cfg.MinimaxKey[0].Headers["User-Agent"]; got != "custom/1" {
		t.Fatalf("User-Agent header = %q", got)
	}
	if got := h.cfg.MinimaxKey[0].Comment; got != "primary" {
		t.Fatalf("comment = %q", got)
	}

	deleteRecorder := httptest.NewRecorder()
	deleteCtx, _ := gin.CreateTestContext(deleteRecorder)
	deleteCtx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key?index=0", nil)
	h.DeleteMinimaxKey(deleteCtx)
	if deleteRecorder.Code != http.StatusOK || len(h.cfg.MinimaxKey) != 0 {
		t.Fatalf("DELETE status = %d; entries=%d", deleteRecorder.Code, len(h.cfg.MinimaxKey))
	}
}

func TestPatchMinimaxKeyKeepsEntryWhenOnlyAPIKeyCleared(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		APIKey:        "secret",
		BaseURL:       "https://api.minimaxi.com/anthropic",
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested"}},
	}}}, configFilePath: writeTestConfigFile(t)}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/minimax-api-key", strings.NewReader(`{"match":"nested","value":{"api-key":""}}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PatchMinimaxKey(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.MinimaxKey) != 1 || len(h.cfg.MinimaxKey[0].APIKeyEntries) != 1 {
		t.Fatalf("entry = %+v", h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyRollsBackWhenSanitizeRejects(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		APIKey:  "secret",
		BaseURL: "https://api.minimaxi.com/anthropic",
	}}}, configFilePath: writeTestConfigFile(t)}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/minimax-api-key", strings.NewReader(`{"index":0,"value":{"api-key":""}}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PatchMinimaxKey(ctx)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("PATCH status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.MinimaxKey) != 1 || h.cfg.MinimaxKey[0].APIKey != "secret" || h.cfg.MinimaxKey[0].BaseURL != "https://api.minimaxi.com/anthropic" {
		t.Fatalf("live config mutated on rejected patch: %+v", h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyRejectsInvalidNestedWeight(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		APIKey: "secret",
	}}}, configFilePath: writeTestConfigFile(t)}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/minimax-api-key", strings.NewReader(`{"index":0,"value":{"api-key-entries":[{"api-key":"nested","weight":1000001}]}}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PatchMinimaxKey(ctx)

	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "api-key-entries[0].weight") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.MinimaxKey) != 1 || len(h.cfg.MinimaxKey[0].APIKeyEntries) != 0 {
		t.Fatalf("live config mutated on rejected weight: %+v", h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyRejectsAPIKeyOnGroupedEntry(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested"}},
	}}}, configFilePath: writeTestConfigFile(t)}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/minimax-api-key", strings.NewReader(`{"index":0,"value":{"api-key":"other"}}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PatchMinimaxKey(ctx)

	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "api-key-entries") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.MinimaxKey[0].APIKeyEntries) != 1 || h.cfg.MinimaxKey[0].APIKey != "" {
		t.Fatalf("live config mutated on rejected api-key patch: %+v", h.cfg.MinimaxKey)
	}
}

func TestDeleteMinimaxKeyRemovesOnlyNestedCredential(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		BaseURL: "https://api.minimaxi.com/anthropic",
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{
			{APIKey: "keep"},
			{APIKey: "drop"},
		},
	}}}, configFilePath: writeTestConfigFile(t)}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key?api-key=drop", nil)
	h.DeleteMinimaxKey(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.MinimaxKey) != 1 {
		t.Fatalf("group dropped: %+v", h.cfg.MinimaxKey)
	}
	entries := h.cfg.MinimaxKey[0].APIKeyEntries
	if len(entries) != 1 || entries[0].APIKey != "keep" {
		t.Fatalf("nested entries = %+v", entries)
	}
}

func TestDeleteMinimaxKeyDropsGroupWhenLastNestedCredentialRemoved(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "only"}},
	}}}, configFilePath: writeTestConfigFile(t)}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key?api-key=only", nil)
	h.DeleteMinimaxKey(ctx)

	if recorder.Code != http.StatusOK || len(h.cfg.MinimaxKey) != 0 {
		t.Fatalf("status/entries = %d/%d", recorder.Code, len(h.cfg.MinimaxKey))
	}
}

func TestDeleteMinimaxKeyReportsAmbiguousAndMissingMatches(t *testing.T) {
	cfg := &config.Config{MinimaxKey: []config.MinimaxKey{
		{APIKey: "dup"},
		{APIKey: "dup"},
	}}
	h := &Handler{cfg: cfg, configFilePath: writeTestConfigFile(t)}

	ambiguous := httptest.NewRecorder()
	ambiguousCtx, _ := gin.CreateTestContext(ambiguous)
	ambiguousCtx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key?api-key=dup", nil)
	h.DeleteMinimaxKey(ambiguousCtx)
	if ambiguous.Code != http.StatusConflict {
		t.Fatalf("ambiguous status = %d; body=%s", ambiguous.Code, ambiguous.Body.String())
	}
	if len(h.cfg.MinimaxKey) != 2 {
		t.Fatalf("ambiguous delete mutated config: %+v", h.cfg.MinimaxKey)
	}

	missing := httptest.NewRecorder()
	missingCtx, _ := gin.CreateTestContext(missing)
	missingCtx.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/minimax-api-key?api-key=absent", nil)
	h.DeleteMinimaxKey(missingCtx)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d; body=%s", missing.Code, missing.Body.String())
	}
}

func TestPutMinimaxKeysRejectsWrapperWithoutItems(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: "secret"}}}, configFilePath: writeTestConfigFile(t)}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/v0/management/minimax-api-key", strings.NewReader(`{"api-key":"other"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PutMinimaxKeys(ctx)
	if recorder.Code != http.StatusBadRequest || len(h.cfg.MinimaxKey) != 1 {
		t.Fatalf("status/entries = %d/%d", recorder.Code, len(h.cfg.MinimaxKey))
	}
}

func patchMinimaxForTest(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/minimax-api-key", strings.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PatchMinimaxKey(ctx)
	return recorder
}

func TestPatchMinimaxKeyBlankMatchReturnsNotFound(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: "secret"}}}, configFilePath: writeTestConfigFile(t)}
	recorder := patchMinimaxForTest(t, h, `{"match":"   ","value":{"prefix":"changed"}}`)
	if recorder.Code != http.StatusNotFound || h.cfg.MinimaxKey[0].Prefix != "" {
		t.Fatalf("status/prefix = %d/%q", recorder.Code, h.cfg.MinimaxKey[0].Prefix)
	}
}

func TestPatchMinimaxKeyRejectsEmptyNestedAPIKey(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: "old"}}}, configFilePath: writeTestConfigFile(t)}
	recorder := patchMinimaxForTest(t, h, `{"index":0,"value":{"api-key-entries":[{"api-key":"k1"},{"api-key":""}]}}`)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "api-key is required") {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if h.cfg.MinimaxKey[0].APIKey != "old" || len(h.cfg.MinimaxKey[0].APIKeyEntries) != 0 {
		t.Fatalf("live config mutated: %+v", h.cfg.MinimaxKey)
	}
}

func TestPatchMinimaxKeyConvertsGroupToSingleKey(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested"}},
	}}}, configFilePath: writeTestConfigFile(t)}
	recorder := patchMinimaxForTest(t, h, `{"index":0,"value":{"api-key":"single","api-key-entries":[]}}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if h.cfg.MinimaxKey[0].APIKey != "single" || len(h.cfg.MinimaxKey[0].APIKeyEntries) != 0 {
		t.Fatalf("entry = %+v", h.cfg.MinimaxKey[0])
	}
}

func TestPatchMinimaxKeyRejectsTopLevelKeyWithNestedEntries(t *testing.T) {
	h := &Handler{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{APIKey: "old"}}}, configFilePath: writeTestConfigFile(t)}
	recorder := patchMinimaxForTest(t, h, `{"index":0,"value":{"api-key":"top","api-key-entries":[{"api-key":"nested"}]}}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if h.cfg.MinimaxKey[0].APIKey != "old" || len(h.cfg.MinimaxKey[0].APIKeyEntries) != 0 {
		t.Fatalf("live config mutated: %+v", h.cfg.MinimaxKey)
	}
}
