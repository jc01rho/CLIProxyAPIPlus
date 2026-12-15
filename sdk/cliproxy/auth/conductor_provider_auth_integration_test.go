package auth_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

type providerAuthIntegrationExecutor struct {
	id string
}

func (e *providerAuthIntegrationExecutor) Identifier() string { return e.id }

func (e *providerAuthIntegrationExecutor) Execute(_ context.Context, _ *cliproxyauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"id":"chatcmpl-test","model":"` + req.Model + `"}`)}, nil
}

func (e *providerAuthIntegrationExecutor) ExecuteStream(_ context.Context, _ *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	chunks := make(chan cliproxyexecutor.StreamChunk)
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *providerAuthIntegrationExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

func (e *providerAuthIntegrationExecutor) CountTokens(_ context.Context, _ *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"total_tokens":0}`)}, nil
}

func (e *providerAuthIntegrationExecutor) HttpRequest(_ context.Context, _ *cliproxyauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, errors.New("not used by provider auth integration test")
}

func TestGinLoggerEndToEndIncludesSelectedProviderAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logger := log.StandardLogger()
	previousOutput := logger.Out
	previousLevel := logger.Level
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	log.SetLevel(log.InfoLevel)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetLevel(previousLevel)
	})

	const (
		model     = "gpt-5.6-sol"
		authID    = "auth-file-1.json"
		authLabel = "someone@example.com"
	)

	manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
	manager.RegisterExecutor(&providerAuthIntegrationExecutor{id: "codex"})
	if _, err := manager.Register(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "codex", Label: authLabel, Status: cliproxyauth.StatusActive}); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

	engine := gin.New()
	engine.Use(internallogging.GinLogrusLogger(&config.Config{}))
	engine.POST("/v1/chat/completions", func(c *gin.Context) {
		if _, err := manager.Execute(c.Request.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
			c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"`+model+`"}`)))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}

	logOutput := logBuffer.String()
	t.Logf("access log: %s", strings.TrimSpace(logOutput))
	want := model + " | codex:" + authLabel
	if !bytes.Contains([]byte(logOutput), []byte(want)) {
		t.Fatalf("expected end-to-end provider auth segment %q in log, got: %s", want, logOutput)
	}
}

type opencodeAliasLogExecutor struct {
	providerAuthIntegrationExecutor
	err       error
	gotModels []string
}

func (e *opencodeAliasLogExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.gotModels = append(e.gotModels, req.Model)
	if e.err != nil {
		return cliproxyexecutor.Response{}, e.err
	}
	return e.providerAuthIntegrationExecutor.Execute(ctx, auth, req, opts)
}

// OpenCode aliases must be resolved by the conductor like CommandCode ones, so
// the access log shows "upstream (alias)" and failure logs name the upstream
// model instead of the client-facing alias.
func TestGinLoggerEndToEndShowsOpenCodeAliasAndUpstreamModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		alias    = "higher-coding"
		upstream = "muse-ember-1.1"
		authID   = "opencode:apikey:test"
	)

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantLogs   []string
	}{
		{
			name:       "success access log",
			wantStatus: http.StatusOK,
			wantLogs:   []string{upstream + " (" + alias + ") | opencode:opencode-apikey"},
		},
		{
			name:       "failure warn log",
			err:        &cliproxyauth.Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream unavailable"},
			wantStatus: http.StatusBadGateway,
			wantLogs: []string{
				"upstream execution failed: provider=opencode model=" + upstream + " ",
				upstream + " (" + alias + ") | opencode:opencode-apikey",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.StandardLogger()
			previousOutput := logger.Out
			previousLevel := logger.Level
			var logBuffer bytes.Buffer
			log.SetOutput(&logBuffer)
			log.SetLevel(log.InfoLevel)
			t.Cleanup(func() {
				log.SetOutput(previousOutput)
				log.SetLevel(previousLevel)
			})

			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(&config.Config{OpenCodeKey: []config.OpenCodeKey{{
				APIKey: "oc-key",
				Models: []config.OpenCodeModel{{Name: upstream, Alias: alias}},
			}}})
			exec := &opencodeAliasLogExecutor{providerAuthIntegrationExecutor: providerAuthIntegrationExecutor{id: "opencode"}, err: tc.err}
			manager.RegisterExecutor(exec)
			if _, err := manager.Register(context.Background(), &cliproxyauth.Auth{
				ID:         authID,
				Provider:   "opencode",
				Label:      "opencode-apikey",
				Status:     cliproxyauth.StatusActive,
				Attributes: map[string]string{"api_key": "oc-key"},
			}); err != nil {
				t.Fatalf("register auth: %v", err)
			}

			modelRegistry := registry.GetGlobalRegistry()
			modelRegistry.RegisterClient(authID, "opencode", []*registry.ModelInfo{{ID: alias}})
			t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

			engine := gin.New()
			engine.Use(internallogging.GinLogrusLogger(&config.Config{}))
			engine.POST("/v1/chat/completions", func(c *gin.Context) {
				if _, err := manager.Execute(c.Request.Context(), []string{"opencode"}, cliproxyexecutor.Request{Model: alias}, cliproxyexecutor.Options{}); err != nil {
					c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": err.Error()})
					return
				}
				c.JSON(http.StatusOK, gin.H{"status": "ok"})
			})

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"`+alias+`"}`)))
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)

			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			if len(exec.gotModels) == 0 || exec.gotModels[0] != upstream {
				t.Fatalf("executor models = %v, want first %q", exec.gotModels, upstream)
			}
			logOutput := logBuffer.String()
			for _, want := range tc.wantLogs {
				if !strings.Contains(logOutput, want) {
					t.Fatalf("expected log to contain %q, got: %s", want, logOutput)
				}
			}
		})
	}
}
