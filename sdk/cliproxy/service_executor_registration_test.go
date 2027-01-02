package cliproxy

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type serviceTestPluginExecutor struct{}
type serviceTestSDKExecutor struct{ serviceTestPluginExecutor }

func (serviceTestSDKExecutor) Identifier() string { return "sdk-provider" }

func (serviceTestPluginExecutor) Identifier() string {
	return "plugin-provider"
}

func (serviceTestPluginExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (serviceTestPluginExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (serviceTestPluginExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (serviceTestPluginExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (serviceTestPluginExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestRegisterAvailableExecutors(t *testing.T) {
	oldRegisterPluginExecutors := registerPluginExecutors
	pluginRegisterCalls := 0
	var expectedPluginHost *pluginhost.Host
	var expectedManager *coreauth.Manager
	registerPluginExecutors = func(host *pluginhost.Host, manager *coreauth.Manager) {
		pluginRegisterCalls++
		if host != expectedPluginHost {
			t.Fatalf("plugin executor registration host = %p, want %p", host, expectedPluginHost)
		}
		if manager != expectedManager {
			t.Fatalf("plugin executor registration manager = %p, want %p", manager, expectedManager)
		}
		manager.RegisterExecutor(serviceTestPluginExecutor{})
	}
	t.Cleanup(func() {
		registerPluginExecutors = oldRegisterPluginExecutors
	})

	service := &Service{
		cfg:         &config.Config{},
		coreManager: coreauth.NewManager(nil, nil, nil),
		pluginHost:  pluginhost.New(),
	}
	expectedPluginHost = service.pluginHost
	expectedManager = service.coreManager
	service.ensureWebsocketGateway()

	service.registerAvailableExecutors(nil, executorRegistrationOptions{
		includeBaseline: true,
		includePlugins:  true,
	})

	if pluginRegisterCalls != 1 {
		t.Fatalf("plugin executor registration calls = %d, want 1", pluginRegisterCalls)
	}

	providers := []string{
		"codex",
		"claude",
		"commandcode",
		"gemini",
		"gemini-interactions",
		"vertex",
		"aistudio",
		"antigravity",
		"kimi",
		"kimi-ai",
		"kimi.ai",
		"xai",
		"workbuddy",
		"openai-compatibility",
		"plugin-provider",
	}
	for _, provider := range providers {
		resolved, ok := service.coreManager.Executor(provider)
		if !ok || resolved == nil {
			t.Fatalf("expected executor for provider %s after registration", provider)
		}
	}

	resolved, _ := service.coreManager.Executor("plugin-provider")
	if _, isPlugin := resolved.(serviceTestPluginExecutor); !isPlugin {
		t.Fatalf("executor type = %T, want serviceTestPluginExecutor", resolved)
	}
}

func TestSyncPluginModelRuntimePreservesSDKExecutorUnlessForced(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	custom := serviceTestSDKExecutor{}
	manager.RegisterExecutor(custom)
	auth := &coreauth.Auth{ID: "private-auth", Provider: custom.Identifier()}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	service := &Service{cfg: &config.Config{}, coreManager: manager, pluginHost: pluginhost.New()}

	service.syncPluginModelRuntime(context.Background())
	got, ok := manager.Executor(custom.Identifier())
	if !ok || got != custom {
		t.Fatalf("plugin model sync replaced SDK executor with %T", got)
	}

	service.registerExecutorForAuth(auth, true)
	got, ok = manager.Executor(custom.Identifier())
	if !ok {
		t.Fatal("forced registration removed executor")
	}
	if _, replaced := got.(*runtimeexecutor.OpenAICompatExecutor); !replaced {
		t.Fatalf("forced registration kept %T, want *executor.OpenAICompatExecutor", got)
	}
}

func TestRegisterExecutorForAuth_OpenAICompatUsesNamespacedProviderKey(t *testing.T) {
	testCases := []struct {
		name  string
		auths []*coreauth.Auth
	}{
		{
			name: "native first",
			auths: []*coreauth.Auth{
				{ID: "native-kimi", Provider: "kimi"},
				openAICompatKimiAuth(),
			},
		},
		{
			name: "compat first",
			auths: []*coreauth.Auth{
				openAICompatKimiAuth(),
				{ID: "native-kimi", Provider: "kimi"},
			},
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			service := &Service{
				cfg:         &config.Config{},
				coreManager: coreauth.NewManager(nil, nil, nil),
			}

			service.registerExecutorsForAuths(tt.auths, true)

			nativeExecutor, okNative := service.coreManager.Executor("kimi")
			if !okNative {
				t.Fatal("expected native kimi executor")
			}
			if _, okKimi := nativeExecutor.(*runtimeexecutor.KimiExecutor); !okKimi {
				t.Fatalf("native executor type = %T, want *executor.KimiExecutor", nativeExecutor)
			}

			compatExecutor, okCompat := service.coreManager.Executor("openai-compatible-kimi")
			if !okCompat {
				t.Fatal("expected namespaced OpenAI-compatible executor")
			}
			if _, okOpenAICompat := compatExecutor.(*runtimeexecutor.OpenAICompatExecutor); !okOpenAICompat {
				t.Fatalf("compat executor type = %T, want *executor.OpenAICompatExecutor", compatExecutor)
			}
		})
	}
}

func TestRegisterExecutorForAuth_WorkBuddyUsesNativeExecutor(t *testing.T) {
	service := &Service{
		cfg:         &config.Config{},
		coreManager: coreauth.NewManager(nil, nil, nil),
	}

	service.registerExecutorForAuth(&coreauth.Auth{ID: "workbuddy-oauth", Provider: "workbuddy"}, true)

	resolved, ok := service.coreManager.Executor("workbuddy")
	if !ok || resolved == nil {
		t.Fatal("expected native workbuddy executor")
	}
	if _, okWorkBuddy := resolved.(*runtimeexecutor.WorkBuddyExecutor); !okWorkBuddy {
		t.Fatalf("executor type = %T, want *executor.WorkBuddyExecutor", resolved)
	}
	if _, isOpenAICompat := resolved.(*runtimeexecutor.OpenAICompatExecutor); isOpenAICompat {
		t.Fatalf("workbuddy executor type = %T, must not use OpenAICompatExecutor", resolved)
	}
}

func TestRegisterExecutorForAuth_CommandCodeUsesNativeExecutor(t *testing.T) {
	service := &Service{
		cfg:         &config.Config{},
		coreManager: coreauth.NewManager(nil, nil, nil),
	}

	service.registerExecutorForAuth(&coreauth.Auth{
		ID:       "commandcode-key",
		Provider: "commandcode",
		Attributes: map[string]string{
			"api_key": "user_test",
		},
	}, true)

	resolved, ok := service.coreManager.Executor("commandcode")
	if !ok || resolved == nil {
		t.Fatal("expected native commandcode executor")
	}
	if _, okCommandCode := resolved.(*runtimeexecutor.CommandCodeExecutor); !okCommandCode {
		t.Fatalf("executor type = %T, want *executor.CommandCodeExecutor", resolved)
	}
	if _, isOpenAICompat := resolved.(*runtimeexecutor.OpenAICompatExecutor); isOpenAICompat {
		t.Fatalf("commandcode executor type = %T, must not use OpenAICompatExecutor", resolved)
	}
}

func TestRegisterExecutorForAuthMimocodeUsesNativeWrapper(t *testing.T) {
	service := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	service.registerExecutorForAuth(&coreauth.Auth{ID: "mimocode-key", Provider: "mimocode", Attributes: map[string]string{"api_key": "secret"}}, true)

	resolved, ok := service.coreManager.Executor("mimocode")
	if !ok || resolved == nil {
		t.Fatal("expected native mimocode executor")
	}
	if _, okMimocode := resolved.(*runtimeexecutor.MimocodeExecutor); !okMimocode {
		t.Fatalf("executor type = %T, want *executor.MimocodeExecutor", resolved)
	}
}

func TestRegisterExecutorForAuthMinimaxUsesNativeExecutor(t *testing.T) {
	service := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	service.registerExecutorForAuth(&coreauth.Auth{ID: "minimax-key", Provider: "minimax", Attributes: map[string]string{"api_key": "secret"}}, true)

	resolved, ok := service.coreManager.Executor("minimax")
	if !ok || resolved == nil {
		t.Fatal("expected native minimax executor")
	}
	if _, okMinimax := resolved.(*runtimeexecutor.MinimaxExecutor); !okMinimax {
		t.Fatalf("executor type = %T, want *executor.MinimaxExecutor", resolved)
	}
}

func openAICompatKimiAuth() *coreauth.Auth {
	return &coreauth.Auth{
		ID:       "compat-kimi",
		Provider: "openai-compatibility",
		Label:    "kimi",
		Attributes: map[string]string{
			"compat_name":  "kimi",
			"provider_key": "kimi",
		},
	}
}

func TestRegisterExecutorForAuthCursorKeepsLiveExecutorAcrossReconfigure(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: &config.Config{}, coreManager: manager, pluginHost: pluginhost.New()}
	auth := &coreauth.Auth{ID: "cursor-auth", Provider: "cursor", Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register(auth) error = %v", err)
	}

	service.registerExecutorForAuth(auth, true)
	first, ok := manager.Executor("cursor")
	if !ok || first == nil {
		t.Fatal("cursor executor was not registered")
	}
	if _, isCursor := first.(*runtimeexecutor.CursorExecutor); !isCursor {
		t.Fatalf("executor type = %T, want *executor.CursorExecutor", first)
	}

	service.cfg = &config.Config{}
	updated := auth.Clone()
	updated.Status = coreauth.StatusActive
	service.registerExecutorForAuth(updated, true)
	second, ok := manager.Executor("cursor")
	if !ok || second == nil {
		t.Fatal("cursor executor disappeared after reconfigure")
	}
	if first != second {
		t.Fatalf("cursor executor was replaced on reconfigure: %p -> %p", first, second)
	}
}
