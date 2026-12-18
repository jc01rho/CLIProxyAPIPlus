package logging

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

func TestGinLogrusLoggerIncludesTraceIDAndServerID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var logBuffer bytes.Buffer
	previousOut := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	t.Cleanup(func() {
		log.SetOutput(previousOut)
		log.SetLevel(previousLevel)
	})
	log.SetOutput(&logBuffer)
	log.SetLevel(log.InfoLevel)

	engine := gin.New()
	engine.Use(GinLogrusLogger(&config.Config{ServerID: " 11111111-2222-4333-8444-555555555555 "}))
	engine.Use(CPATraceIDMiddlewareWithServerID(func() string { return " 11111111-2222-4333-8444-555555555555 " }))
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		SetGinCPATraceID(c, "auth-index")
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	engine.POST("/v1/chat/completions/unselected", func(c *gin.Context) {
		c.JSON(http.StatusUnauthorized, gin.H{"status": "denied"})
	})

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)))
	traceID := recorder.Header().Get(CPATraceIDHeader)
	if traceID == "" {
		t.Fatal("expected trace ID response header")
	}
	logOutput := logBuffer.String()
	if !strings.Contains(logOutput, "trace_id="+traceID) {
		t.Fatalf("expected trace_id=%s in access log, got: %s", traceID, logOutput)
	}
	if !strings.Contains(logOutput, "server_id=11111111-2222-4333-8444-555555555555") {
		t.Fatalf("expected server_id in access log, got: %s", logOutput)
	}
	if strings.Contains(logOutput, "server_id= 11111111-2222-4333-8444-555555555555 ") {
		t.Fatalf("server_id must be trimmed to match the response header, got: %s", logOutput)
	}

	logBuffer.Reset()
	engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions/unselected", strings.NewReader(`{"model":"m"}`)))
	if out := logBuffer.String(); strings.Contains(out, "trace_id=") || strings.Contains(out, "server_id=") {
		t.Fatalf("access log without a selected credential must not carry trace fields, got: %s", out)
	}
}
