package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Mirrors CLAUDE_MODEL_CAPABILITIES in cortexkit/anthropic-auth v2.31.0
// packages/core/src/model-capabilities.ts: rejectsForcedToolChoice controls
// whether tool_choice of type any or tool is removed.
var claudeCortexkitForcedToolChoiceModels = []struct {
	model   string
	rejects bool
}{
	{model: "claude-fable-5", rejects: false},
	{model: "claude-mythos-5", rejects: false},
	{model: "claude-fable-5-1", rejects: true},
	{model: "claude-mythos-5-1", rejects: true},
	{model: "claude-fable-5-2", rejects: true},
	{model: "claude-mythos-5-2", rejects: true},
	{model: "claude-opus-4-8", rejects: false},
	{model: "claude-opus-5", rejects: false},
	{model: "claude-opus-5-5", rejects: true},
	{model: "claude-opus-5-6", rejects: true},
	{model: "claude-sonnet-5", rejects: false},
	{model: "claude-sonnet-5-5", rejects: true},
	{model: "claude-sonnet-5-6", rejects: true},
	{model: "claude-haiku-5-5", rejects: false},
}

func claudeCortexkitOAuthAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "claude-cortexkit-tool-choice",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key": "sk-ant-oat01-cortexkit-tool-choice",
		},
		Metadata: map[string]any{
			"type":         "claude",
			"access_token": "sk-ant-oat01-cortexkit-tool-choice",
			"account_uuid": "11111111-2222-4333-8444-555555555555",
		},
	}
}

func TestClaudeCortexkitToolChoiceOAuth(t *testing.T) {
	choices := []struct {
		name   string
		body   string
		choice string
	}{
		{name: "any", body: `{"type":"any"}`, choice: "any"},
		{name: "tool", body: `{"type":"tool","name":"lookup_weather"}`, choice: "tool"},
	}
	for _, tc := range claudeCortexkitForcedToolChoiceModels {
		for _, choice := range choices {
			t.Run(tc.model+"/"+choice.name, func(t *testing.T) {
				executor := NewClaudeExecutor(&config.Config{})
				request := cliproxyexecutor.Request{
					Model:   tc.model,
					Payload: claudeIssue7000Payload(tc.model, choice.body),
				}
				options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
				body, _ := captureClaudeIssue7000(t, executor, claudeCortexkitOAuthAuth(), request, options, "Execute")

				got := ojson.GetBytes(body, "tool_choice")
				if tc.rejects {
					if gotType := ojson.GetBytes(body, "tool_choice.type").String(); gotType == "any" || gotType == "tool" {
						t.Fatalf("tool_choice.type = %q, want forced tool_choice downgraded for %s; body=%s", gotType, tc.model, body)
					}
					return
				}
				if !got.Exists() {
					t.Fatalf("tool_choice is absent for %s, want kept; body=%s", tc.model, body)
				}
				if gotType := ojson.GetBytes(body, "tool_choice.type").String(); gotType != choice.choice {
					t.Fatalf("tool_choice.type = %q, want %q; body=%s", gotType, choice.choice, body)
				}
				if choice.choice == "tool" && ojson.GetBytes(body, "tool_choice.name").String() == "" {
					t.Fatalf("tool_choice.name is empty for %s; body=%s", tc.model, body)
				}
			})
		}
	}
}

func TestClaudeCortexkitToolChoiceOAuthKeepsAutoAndNoneOnRejectingModels(t *testing.T) {
	for _, model := range []string{
		"claude-fable-5-1",
		"claude-mythos-5-1",
		"claude-fable-5-2",
		"claude-mythos-5-2",
		"claude-opus-5-5",
		"claude-opus-5-6",
		"claude-sonnet-5-5",
		"claude-sonnet-5-6",
	} {
		for _, tc := range []struct {
			choice string
			body   string
		}{
			{choice: "auto", body: `{"type":"auto"}`},
			{choice: "none", body: `{"type":"none"}`},
		} {
			t.Run(model+"/"+tc.choice, func(t *testing.T) {
				executor := NewClaudeExecutor(&config.Config{})
				request := cliproxyexecutor.Request{
					Model:   model,
					Payload: claudeIssue7000Payload(model, tc.body),
				}
				options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
				body, _ := captureClaudeIssue7000(t, executor, claudeCortexkitOAuthAuth(), request, options, "Execute")

				if got := ojson.GetBytes(body, "tool_choice.type").String(); got != tc.choice {
					t.Fatalf("tool_choice.type = %q, want %q; body=%s", got, tc.choice, body)
				}
			})
		}
	}
}
