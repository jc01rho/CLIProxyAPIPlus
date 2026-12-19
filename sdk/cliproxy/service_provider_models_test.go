package cliproxy

import (
	"context"
	"testing"

	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestRegisterModelsForAuth_ConfiguredNativeProviderModelsAppearInOpenAIList(t *testing.T) {
	service := &Service{cfg: &config.Config{
		CommandCodeKey: []config.CommandCodeKey{{
			APIKey: "commandcode-key",
			Models: []config.CommandCodeModel{{Name: "qwen3-coder", Alias: "commandcode-visible"}},
		}, {
			BaseURL: "https://commandcode.example/v1",
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{
				{APIKey: "commandcode-nested-key"},
			},
			Models: []config.CommandCodeModel{
				{Name: "nested-upstream", Alias: "commandcode-nested-visible"},
			},
		}},
		MistralKey: []config.MistralKey{{
			APIKey: "mistral-key",
			Models: []config.MistralModel{{Name: "mistral-medium-latest", Alias: "mistral-visible"}},
		}},
	}}

	tests := []struct {
		provider string
		apiKey   string
		modelID  string
	}{
		{provider: "commandcode", apiKey: "commandcode-key", modelID: "commandcode-visible"},
		{
			provider: "commandcode",
			apiKey:   "commandcode-nested-key",
			modelID:  "commandcode-nested-visible",
		},
		{provider: "mistral", apiKey: "mistral-key", modelID: "mistral-visible"},
	}

	modelRegistry := internalregistry.GetGlobalRegistry()
	for _, testCase := range tests {
		t.Run(testCase.provider, func(t *testing.T) {
			authID := "provider-models-" + testCase.provider
			modelRegistry.UnregisterClient(authID)
			t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

			auth := &coreauth.Auth{
				ID:       authID,
				Provider: testCase.provider,
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					coreauth.AttributeAPIKey:      testCase.apiKey,
					coreauth.AttributeConfigIndex: "0",
					coreauth.AttributeSource:      "config:" + testCase.provider + ":test",
				},
			}

			service.registerModelsForAuth(context.Background(), auth)
			assertRegisteredModel(t, modelRegistry.GetModelsForClient(authID), testCase.modelID)
			assertOpenAIModel(t, modelRegistry.GetAvailableModels("openai"), testCase.modelID)
		})
	}
}

func TestRegisterModelsForAuth_AllStaticProviderCatalogsAppearInOpenAIList(t *testing.T) {
	tests := []struct {
		provider string
		modelID  string
	}{
		{provider: "gemini-cli", modelID: internalregistry.GetGeminiCLIModels()[0].ID},
		{provider: "github-copilot", modelID: internalregistry.GetGitHubCopilotModels()[0].ID},
		{provider: "kiro", modelID: "kiro-claude-opus-4-6"},
		{provider: "kilo", modelID: "openrouter/free"},
		{provider: "amazonq", modelID: internalregistry.GetAmazonQModels()[0].ID},
		{provider: "codebuddy", modelID: internalregistry.GetCodeBuddyModels()[0].ID},
		{provider: "workbuddy", modelID: internalregistry.GetWorkBuddyModels()[0].ID},
		{provider: "cursor", modelID: internalregistry.GetCursorModels()[0].ID},
		{provider: "mistral", modelID: internalregistry.GetMistralModels()[0].ID},
		{provider: "commandcode", modelID: internalregistry.GetCommandCodeModels()[0].ID},
		{provider: "minimax", modelID: internalregistry.GetMinimaxModels()[0].ID},
		{provider: "deepai", modelID: internalregistry.GetDeepAIModels()[0].ID},
	}

	service := &Service{cfg: &config.Config{}}
	modelRegistry := internalregistry.GetGlobalRegistry()
	for _, testCase := range tests {
		t.Run(testCase.provider, func(t *testing.T) {
			authID := "static-provider-models-" + testCase.provider
			modelRegistry.UnregisterClient(authID)
			t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

			auth := &coreauth.Auth{ID: authID, Provider: testCase.provider, Status: coreauth.StatusActive}
			service.registerModelsForAuth(context.Background(), auth)
			assertRegisteredModel(t, modelRegistry.GetModelsForClient(authID), testCase.modelID)
			assertOpenAIModel(t, modelRegistry.GetAvailableModels("openai"), testCase.modelID)
		})
	}
}

// TestRegisterModelsForAuth_MistralProviderWithoutExplicitModelsFallsBackToStaticCatalog
// asserts that a configured Mistral credential without an explicit `models`
// field still surfaces the static Mistral catalog through /v1/models. Before
// the fix, registerModelsForAuth dropped the client registration whenever
// buildMistralConfigModels returned nil, leaving Mistral out of the OpenAI-
// compatible model list.
func TestRegisterModelsForAuth_MistralProviderWithoutExplicitModelsFallsBackToStaticCatalog(t *testing.T) {
	static := internalregistry.GetMistralModels()
	if len(static) == 0 {
		t.Fatalf("expected static Mistral catalog to be non-empty")
	}

	service := &Service{cfg: &config.Config{
		MistralKey: []config.MistralKey{{APIKey: "mistral-key"}},
	}}

	modelRegistry := internalregistry.GetGlobalRegistry()
	authID := "static-mistral-fallback"
	modelRegistry.UnregisterClient(authID)
	t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

	auth := &coreauth.Auth{
		ID:       authID,
		Provider: "mistral",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAPIKey: "mistral-key",
			coreauth.AttributeSource: "config:mistral:test",
		},
	}

	service.registerModelsForAuth(context.Background(), auth)

	registered := modelRegistry.GetModelsForClient(authID)
	if len(registered) == 0 {
		t.Fatalf("expected Mistral auth to register fallback models, got none")
	}
	for _, expected := range static {
		assertRegisteredModel(t, registered, expected.ID)
		assertOpenAIModel(t, modelRegistry.GetAvailableModels("openai"), expected.ID)
	}
}

// TestRegisterModelsForAuth_CommandCodeProviderWithoutExplicitModelsFallsBackToCatalog
// asserts that a configured CommandCode credential without an explicit `models`
// field still surfaces the catalog (live /provider/v1/models overlay, or the
// static snapshot on fetch failure) through /v1/models. Before the fix,
// registerModelsForAuth dropped the client registration whenever
// buildCommandCodeConfigModels returned nil.
func TestRegisterModelsForAuth_CommandCodeProviderWithoutExplicitModelsFallsBackToCatalog(t *testing.T) {
	static := internalregistry.GetCommandCodeModels()
	if len(static) == 0 {
		t.Fatalf("expected static CommandCode catalog to be non-empty")
	}

	service := &Service{cfg: &config.Config{
		CommandCodeKey: []config.CommandCodeKey{{APIKey: "commandcode-key"}},
	}}

	modelRegistry := internalregistry.GetGlobalRegistry()
	authID := "static-commandcode-fallback"
	modelRegistry.UnregisterClient(authID)
	t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

	auth := &coreauth.Auth{
		ID:       authID,
		Provider: "commandcode",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAPIKey: "commandcode-key",
			coreauth.AttributeSource: "config:commandcode:test",
		},
	}

	service.registerModelsForAuth(context.Background(), auth)

	registered := modelRegistry.GetModelsForClient(authID)
	if len(registered) == 0 {
		t.Fatalf("expected CommandCode auth to register fallback models, got none")
	}
	assertRegisteredModel(t, registered, static[0].ID)
	assertOpenAIModel(t, modelRegistry.GetAvailableModels("openai"), static[0].ID)
}

// TestRegisterModelsForAuth_MistralProviderWithExplicitModelsUsesConfigAndIgnoresStaticFallback
// ensures that an explicit MistralKey.Models entry still takes precedence and
// the static catalog is not merged in (preserving the existing policy).
func TestRegisterModelsForAuth_MistralProviderWithExplicitModelsUsesConfigAndIgnoresStaticFallback(t *testing.T) {
	const configuredAlias = "mistral-configured-only"

	service := &Service{cfg: &config.Config{
		MistralKey: []config.MistralKey{{
			APIKey: "mistral-key",
			Models: []config.MistralModel{{Name: "mistral-large-latest", Alias: configuredAlias}},
		}},
	}}

	modelRegistry := internalregistry.GetGlobalRegistry()
	authID := "static-mistral-configured-only"
	modelRegistry.UnregisterClient(authID)
	t.Cleanup(func() { modelRegistry.UnregisterClient(authID) })

	auth := &coreauth.Auth{
		ID:       authID,
		Provider: "mistral",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAPIKey: "mistral-key",
			coreauth.AttributeSource: "config:mistral:test",
		},
	}

	service.registerModelsForAuth(context.Background(), auth)

	registered := modelRegistry.GetModelsForClient(authID)
	assertRegisteredModel(t, registered, configuredAlias)
	for _, model := range registered {
		if model == nil {
			continue
		}
		for _, staticModel := range internalregistry.GetMistralModels() {
			if staticModel == nil {
				continue
			}
			if model.ID == staticModel.ID {
				t.Fatalf("static Mistral catalog must not leak when explicit models are configured: %q", model.ID)
			}
		}
	}
}

func assertRegisteredModel(t *testing.T, models []*internalregistry.ModelInfo, want string) {
	t.Helper()
	for _, model := range models {
		if model != nil && model.ID == want {
			return
		}
	}
	t.Fatalf("registered models do not contain %q: %+v", want, models)
}

func assertOpenAIModel(t *testing.T, models []map[string]any, want string) {
	t.Helper()
	for _, model := range models {
		if model["id"] == want {
			return
		}
	}
	t.Fatalf("/v1/models source does not contain %q: %+v", want, models)
}

func TestResolveConfigMinimaxKeyMatchesNestedCredential(t *testing.T) {
	service := &Service{cfg: &config.Config{MinimaxKey: []config.MinimaxKey{{
		BaseURL:       "https://api.minimax.io/anthropic",
		Models:        []config.MinimaxModel{{Name: "MiniMax-M4", Alias: "mm-visible"}},
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "nested-a"}, {APIKey: "nested-b"}},
	}}}}
	auth := &coreauth.Auth{Provider: "minimax", Attributes: map[string]string{
		coreauth.AttributeAPIKey: "nested-b",
		"base_url":               "https://api.minimax.io/anthropic",
	}}
	entry := service.resolveConfigMinimaxKey(auth)
	if entry == nil || len(entry.Models) != 1 || entry.Models[0].Alias != "mm-visible" {
		t.Fatalf("resolved entry = %+v", entry)
	}
}

func TestBuildMinimaxConfigModelsRepeatedAliasServesFirstModel(t *testing.T) {
	models := buildMinimaxConfigModels(&config.MinimaxKey{
		APIKey: "k",
		Models: []config.MinimaxModel{
			{Name: "MiniMax-M3", Alias: "fast"},
			{Name: "MiniMax-M4", Alias: "FAST"},
			{Name: "MiniMax-M5", Alias: "other"},
		},
	})

	if len(models) != 2 {
		t.Fatalf("models = %d, want 2 (repeated alias exposed once)", len(models))
	}
	if models[0].ID != "fast" || models[0].ExecutionTarget != "MiniMax-M3" {
		t.Fatalf("first model = %s -> %s, want fast -> MiniMax-M3", models[0].ID, models[0].ExecutionTarget)
	}
	if models[1].ID != "other" || models[1].ExecutionTarget != "MiniMax-M5" {
		t.Fatalf("second model = %s -> %s, want other -> MiniMax-M5", models[1].ID, models[1].ExecutionTarget)
	}
}

func TestBuildMimocodeAndDeepAIConfigModelsRepeatedAliasServesFirstModel(t *testing.T) {
	mimocode := buildMimocodeConfigModels(&config.MimocodeKey{
		APIKey: "k",
		Models: []config.MimocodeModel{{Name: "mimo-a", Alias: "fast"}, {Name: "mimo-b", Alias: "FAST"}, {Name: "mimo-c", Alias: "other"}},
	})
	deepai := buildDeepAIConfigModels(&config.DeepAIKey{
		APIKey: "k",
		Models: []config.DeepAIModel{{Name: "deep-a", Alias: "fast"}, {Name: "deep-b", Alias: "FAST"}, {Name: "deep-c", Alias: "other"}},
	})

	for name, tc := range map[string]struct {
		models []*ModelInfo
		first  string
	}{"mimocode": {mimocode, "mimo-a"}, "deepai": {deepai, "deep-a"}} {
		if len(tc.models) != 2 || tc.models[0].ID != "fast" || tc.models[0].ExecutionTarget != tc.first {
			t.Fatalf("%s models = %+v, want fast -> %s once plus other", name, tc.models, tc.first)
		}
	}
}
