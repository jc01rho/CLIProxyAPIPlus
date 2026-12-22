package thinking_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/gemini"
	log "github.com/sirupsen/logrus"
)

func TestValidateConfigWithContextLogsRawAPIKeyAndRequestID(t *testing.T) {
	var logBuffer bytes.Buffer
	previousOutput := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	log.SetOutput(&logBuffer)
	log.SetLevel(log.WarnLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetLevel(previousLevel)
	})

	ctx := thinking.WithRequestLogMetadata(context.Background(), "request-1234", "sk-raw-configured-key")
	modelInfo := &registry.ModelInfo{
		ID: "gpt-5.6-sol",
		Thinking: &registry.ThinkingSupport{
			Min:         0,
			Max:         0,
			ZeroAllowed: false,
		},
	}

	_, err := thinking.ValidateConfigWithContext(ctx, thinking.ThinkingConfig{
		Mode:   thinking.ModeBudget,
		Budget: 0,
	}, modelInfo, "openai-response", "codex", false)
	if err != nil {
		t.Fatalf("ValidateConfigWithContext() error = %v", err)
	}

	output := logBuffer.String()
	t.Logf("thinking validation WARN: %s", output)
	for _, expected := range []string{
		"thinking: budget zero not allowed",
		"api_key=sk-raw-configured-key",
		"request_id=request-1234",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("expected %q in log output: %s", expected, output)
		}
	}
}

// The apply pipeline must hand its request context to validation, or the
// warnings lose the request ID and API key.
func TestApplyThinkingWithContextKeepsRequestMetadata(t *testing.T) {
	var logBuffer bytes.Buffer
	previousOutput := log.StandardLogger().Out
	previousLevel := log.GetLevel()
	log.SetOutput(&logBuffer)
	log.SetLevel(log.WarnLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetLevel(previousLevel)
	})

	ctx := thinking.WithRequestLogMetadata(context.Background(), "request-5678", "client-key")
	modelInfo := &registry.ModelInfo{
		ID:       "gemini-budget-model",
		Thinking: &registry.ThinkingSupport{Min: 128, Max: 32768, ZeroAllowed: false},
	}
	body := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`)
	if _, err := thinking.ApplyThinkingWithModelInfoAndSummaryContext(ctx, body, body, "gemini-budget-model", "gemini", "gemini", "gemini", modelInfo, thinking.SummaryConfig{}); err != nil {
		t.Fatalf("ApplyThinkingWithModelInfoAndSummaryContext() error = %v", err)
	}

	output := logBuffer.String()
	for _, expected := range []string{"thinking: budget zero not allowed", "request_id=request-5678"} {
		if !strings.Contains(output, expected) {
			t.Fatalf("expected %q in log output: %s", expected, output)
		}
	}
}
