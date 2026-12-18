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

func TestPatchMinimaxKeyUpdatesHeadersAndDeletesOnEmptyBaseURL(t *testing.T) {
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
