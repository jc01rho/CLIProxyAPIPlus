package executor

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityAgentHTTPKeyOrder(t *testing.T) {
	const request = `{
		"x-root-z":{"z":1,"a":2}, "enabledCreditTypes":["example"], "requestType":"agent", "x-root-a":false,
		"request":{
			"x-request-z":null, "labels":{"x-label-z":"first","x-label-a":"second"}, "x-request-a":{},
			"systemInstruction":{"parts":[{"text":"system"}],"role":"user"},
			"contents":[{"parts":[{"text":"first"},{"text":"second"}],"role":"user"}],
			"sessionId":"example"
		}
	}`
	const overrideContents = `[
		{"parts":[{"text":"first  line\nsecond\tline"},{"text":"second"}],"role":"user"},
		{"parts":[{"x-part-z":1,"thoughtSignature":"skip_thought_signature_validator","x-part-a":2,
			"functionCall":{"args":{"z":900719925474099312345,"a":[{"y":-0,"x":"\u003c\/\\\""},1.200e+03]},"name":"tool","id":"call"}}],"role":"model"},
		{"parts":[{"functionResponse":{"response":{"z":0,"a":{"z":2,"a":1}},"name":"tool","id":"call"}}],"role":"user"}
	]`
	const overrideTools = `[{"functionDeclarations":[{"parameters":{
		"required":["z","a"],"x-schema-z":{"z":0,"a":1},"properties":{
			"z":{"minItems":1,"items":{"required":["b"],"properties":{"b":{"description":"nested","type":"string"}},"type":"object"},"type":"array"},
			"a":{"minLength":2,"description":"example","type":"string"}
		},"x-schema-a":{},"type":"object"
	},"description":"example tool","name":"tool"}]}]`
	const response = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`

	for _, tc := range []struct {
		name, model, requestType, path string
		stream, count, agent, retry    bool
	}{
		// The fork streams non-stream Execute through :streamGenerateContent (ae5fd9fe4),
		// folding the SSE reply into one body, so non-stream agent/web_search cases hit the
		// stream path like the native stream and claude-over-SSE cases.
		{name: "unary", model: "gemini-3-flash", requestType: "agent", path: antigravityStreamPath, agent: true},
		{name: "stream", model: "gemini-3-flash", requestType: "agent", path: antigravityStreamPath, stream: true, agent: true},
		{name: "claude_unary_over_sse", model: "claude-sonnet-4-6", requestType: "agent", path: antigravityStreamPath, agent: true},
		{name: "retry", model: "gemini-3-flash", requestType: "agent", path: antigravityStreamPath, agent: true, retry: true},
		{name: "web_search", model: "gemini-3-flash", requestType: "web_search", path: antigravityStreamPath},
		{name: "image", model: "gemini-3.1-flash-image", requestType: "image_gen", path: antigravityStreamPath},
		{name: "count_tokens", model: "gemini-3-flash", requestType: "agent", path: antigravityCountTokensPath, count: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 1
			if tc.retry {
				attempts = 2
			}
			captured := make(chan []byte, attempts)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != tc.path {
					t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
				}
				raw, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Error(errRead)
				}
				select {
				case captured <- raw:
				default:
					t.Error("unexpected additional request")
				}
				body := response
				w.Header().Set("Content-Type", "application/json")
				if tc.retry && r.Header.Get("Authorization") == "Bearer unavailable-token" {
					w.WriteHeader(http.StatusServiceUnavailable)
					body = `{"error":{"code":503,"status":"UNAVAILABLE","message":"try again"}}`
				} else if tc.path == antigravityStreamPath {
					w.Header().Set("Content-Type", "text/event-stream")
					body = "data: " + response + "\n\n"
				} else if tc.count {
					body = `{"totalTokens":2}`
				}
				if _, errWrite := io.WriteString(w, body); errWrite != nil {
					t.Error(errWrite)
				}
			}))
			defer server.Close()

			auth := &cliproxyauth.Auth{
				ID: t.Name(), Provider: "antigravity", Attributes: map[string]string{"base_url": server.URL},
				Metadata: map[string]any{"project_id": "example-project", "access_token": "token", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)},
			}
			contentsOverride := overrideContents
			if helps.IsAntigravityAnthropicModel(tc.model) {
				const ownedClaudeSig = "owned-claude-key-order-signature"
				cache.ClearAntigravityCredentialSignatures()
				t.Cleanup(cache.ClearAntigravityCredentialSignatures)
				cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(auth), ownedClaudeSig)
				contentsOverride = strings.Replace(overrideContents, "skip_thought_signature_validator", ownedClaudeSig, 1)
			}
			models := []config.PayloadModelRule{{Name: "*"}}
			executor := NewAntigravityExecutor(&config.Config{Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{Models: models, Params: map[string]any{"labels.used_claude": "configured"}}},
				OverrideRaw: []config.PayloadRule{{Models: models, Params: map[string]any{
					"contents": contentsOverride,
					"tools":    overrideTools,
					"generationConfig": `{"thinkingConfig":{"thinkingLevel":"configured","includeThoughts":false},` +
						`"x-a":{},"topP":0.8,"temperature":0.5,"maxOutputTokens":2500,"candidateCount":2}`,
				}}},
				Filter: []config.PayloadFilterRule{{Models: models, Params: []string{"generationConfig.candidateCount"}}},
			}})
			modelEnums := map[string]string{tc.model: "MODEL_ORDER_TEST"}
			if !tc.retry {
				cliproxyauth.StoreAntigravityModelEnums(t.Context(), auth, modelEnums)
			}
			payload := []byte(strings.Replace(request, `"requestType":"agent"`, `"requestType":"`+tc.requestType+`"`, 1))
			req := cliproxyexecutor.Request{Model: tc.model, Payload: payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, Stream: tc.stream}
			switch {
			case tc.retry:
				manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
				manager.RegisterExecutor(executor)
				manager.SetRetryConfig(0, 0, attempts)
				first := auth.Clone()
				first.ID += "/1"
				first.Metadata["access_token"] = "unavailable-token"
				first.Metadata["project_id"] = "unavailable-project"
				auth.ID += "/2"
				reg := registry.GetGlobalRegistry()
				for _, candidate := range []*cliproxyauth.Auth{first, auth} {
					reg.RegisterClient(candidate.ID, "antigravity", []*registry.ModelInfo{{ID: tc.model}})
					t.Cleanup(func() { reg.UnregisterClient(candidate.ID) })
					registered, errRegister := manager.Register(t.Context(), candidate)
					if errRegister != nil {
						t.Fatal(errRegister)
					}
					cliproxyauth.StoreAntigravityModelEnums(t.Context(), registered, modelEnums)
				}
				if _, errExec := manager.Execute(t.Context(), []string{"antigravity"}, req, opts); errExec != nil {
					t.Fatal(errExec)
				}
			case tc.stream:
				res, errStream := executor.ExecuteStream(t.Context(), auth, req, opts)
				if errStream != nil {
					t.Fatal(errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			case tc.count:
				if _, errCount := executor.CountTokens(t.Context(), auth, req, opts); errCount != nil {
					t.Fatal(errCount)
				}
			default:
				if _, errExec := executor.Execute(t.Context(), auth, req, opts); errExec != nil {
					t.Fatal(errExec)
				}
			}

			for i := range attempts {
				var body ojson.Result
				select {
				case raw := <-captured:
					var compact bytes.Buffer
					if errCompact := json.Compact(&compact, raw); errCompact != nil {
						t.Fatalf("invalid outbound JSON: %v", errCompact)
					}
					if !bytes.Equal(raw, compact.Bytes()) {
						t.Errorf("attempt %d: outbound JSON contains %d bytes of formatting whitespace", i+1, len(raw)-compact.Len())
					}
					body = ojson.ParseBytes(raw)
					if text := body.Get("request.contents.0.parts.0.text"); text.Raw != `"first  line\nsecond\tline"` {
						t.Errorf("text whitespace or escaping changed: %s", text.Raw)
					}
				default:
					t.Fatalf("outbound HTTP body missing for attempt %d", i+1)
				}
				if !tc.agent {
					assertAntigravityKeyOrder(t, body, "request.contents.0", "parts", "role")
					continue
				}
				if tc.retry {
					want := []string{"unavailable-project", "example-project"}[i]
					if got := body.Get("project").Str; got != want {
						t.Errorf("project at attempt %d = %q, want %q", i+1, got, want)
					}
				}
				assertAntigravityOrderedAgentBody(t, body, tc.model == "claude-sonnet-4-6")
			}
		})
	}
}

// assertAntigravityOrderedAgentBody verifies the fork's agy CLI 1.1.6 agent wire
// order. The fork serializes agent requests with the agy envelope ordering
// (internal/antigravity OrderAgy*) and only compacts in SerializeAntigravityPayload
// (orderAgentKeys=false), so it does NOT apply the upstream reference key order:
// nested objects keep their source insertion order, and dict values are not sorted.
//
// The envelope and nested-object orders are deterministic, so they are asserted
// exactly. The key sets of request and request.labels are exact too, so an
// unexpected agy key (cascade_id, request_id, root_cascade_id, ...) fails the test.
// Only the relative order of the keys the fork appends from a Go map is relaxed.
func assertAntigravityOrderedAgentBody(t *testing.T, body ojson.Result, expectsToolConfig bool) {
	t.Helper()
	assertAntigravityKeyOrder(t, body, "", "project", "requestId", "request", "model", "userAgent", "requestType", "x-root-z", "x-root-a", "enabledCreditTypes")
	// The agy request reorder runs before the override-injected tools/toolConfig/
	// generationConfig exist, so the agy keys that do exist lead in agy order and the
	// client's unknown x-request-* keys follow in source order. Only those later keys
	// are appended from a Go map (Payload.OverrideRaw params) and keep no order.
	assertAntigravityPrefix(t, body, "request", "contents", "systemInstruction", "labels", "sessionId", "x-request-z", "x-request-a")
	requestKeys := []string{"contents", "systemInstruction", "labels", "sessionId", "x-request-z", "x-request-a", "tools", "generationConfig"}
	if expectsToolConfig {
		requestKeys = append(requestKeys, "toolConfig")
	}
	assertAntigravityExactKeys(t, body, "request", requestKeys...)
	if !expectsToolConfig {
		assertAntigravityKeyAbsent(t, body, "request", "toolConfig")
	}
	// OrderAgyLabels writes the known keys in agy order, then appends model_enum (set by
	// the executor after the wire transform) and the x-label-* extensions from a Go map,
	// so only the known-key order is pinned and the set is asserted exactly.
	assertAntigravitySubsequence(t, body, "request.labels", "last_step_index", "trajectory_id", "used_claude", "used_claude_conservative", "used_non_gemini_model")
	assertAntigravitySubsequence(t, body, "request.labels", "trajectory_id", "trajectory_source", "used_claude")
	assertAntigravityExactKeys(t, body, "request.labels", "last_step_index", "trajectory_id", "trajectory_source", "used_claude", "used_claude_conservative", "used_non_gemini_model", "model_enum", "x-label-z", "x-label-a")
	// Nested objects keep source insertion order (compact-only serialization).
	assertAntigravityKeyOrder(t, body, "request.systemInstruction", "parts", "role")
	assertAntigravityKeyOrder(t, body, "request.contents.1", "parts", "role")
	assertAntigravityKeyOrder(t, body, "request.contents.1.parts.0", "x-part-z", "thoughtSignature", "x-part-a", "functionCall")
	assertAntigravityKeyOrder(t, body, "request.contents.1.parts.0.functionCall", "args", "name", "id")
	assertAntigravityKeyOrder(t, body, "request.contents.2.parts.0.functionResponse", "response", "name", "id")
	assertAntigravityKeyOrder(t, body, "request.tools.0.functionDeclarations.0", "parameters", "description", "name")
	const schema = "request.tools.0.functionDeclarations.0.parameters"
	assertAntigravityKeyOrder(t, body, schema, "required", "x-schema-z", "properties", "x-schema-a", "type")
	assertAntigravityKeyOrder(t, body, schema+".properties", "z", "a")
	assertAntigravityKeyOrder(t, body, schema+".properties.a", "minLength", "description", "type")
	assertAntigravityKeyOrder(t, body, schema+".properties.z", "minItems", "items", "type")
	assertAntigravityKeyOrder(t, body, schema+".properties.z.items", "required", "properties", "type")
	assertAntigravityKeyOrder(t, body, schema+".properties.z.items.properties.b", "description", "type")
	assertAntigravityKeyOrder(t, body, "request.generationConfig", "thinkingConfig", "x-a", "topP", "temperature", "maxOutputTokens")
	assertAntigravityKeyOrder(t, body, "request.generationConfig.thinkingConfig", "thinkingLevel", "includeThoughts")

	for path, want := range map[string]string{
		"x-root-z":                   `{"z":1,"a":2}`,
		"request.labels.used_claude": `"configured"`,
		"request.contents.0.parts":   `[{"text":"first  line\nsecond\tline"},{"text":"second"}]`,
		// Dict values keep source order (not sorted): the fork only compacts.
		"request.contents.1.parts.0.functionCall.args":         `{"z":900719925474099312345,"a":[{"y":-0,"x":"\u003c\/\\\""},1.200e+03]}`,
		"request.contents.2.parts.0.functionResponse.response": `{"z":0,"a":{"z":2,"a":1}}`,
		schema + ".required":                                    `["z","a"]`,
		schema + ".x-schema-z":                                  `{"z":0,"a":1}`,
		"request.generationConfig.maxOutputTokens":              `2500`,
		"request.generationConfig.thinkingConfig.thinkingLevel": `"configured"`,
	} {
		if got := body.Get(path).Raw; got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
}

// assertAntigravitySubsequence checks that want appears, in order, as a subsequence
// of the object's keys at path. Interleaved or trailing keys are ignored, so it pins
// the deterministic agy field order without depending on the nondeterministic
// relative order of the keys the fork appends from a Go map.
func assertAntigravitySubsequence(t *testing.T, body ojson.Result, path string, want ...string) {
	t.Helper()
	got := antigravityObjectKeys(t, body, path)
	next := 0
	for _, key := range got {
		if next < len(want) && key == want[next] {
			next++
		}
	}
	if next != len(want) {
		t.Errorf("keys at %q = %v, want subsequence %v", path, got, want)
	}
}

// assertAntigravityPrefix checks that the object at path starts with want, pinning
// leading keys whose order is deterministic while trailing keys stay unordered.
func assertAntigravityPrefix(t *testing.T, body ojson.Result, path string, want ...string) {
	t.Helper()
	got := antigravityObjectKeys(t, body, path)
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Errorf("keys at %q = %v, want prefix %v", path, got, want)
	}
}

// assertAntigravityExactKeys checks that the object at path holds exactly want: the
// same count, no missing key, and no unexpected key.
func assertAntigravityExactKeys(t *testing.T, body ojson.Result, path string, want ...string) {
	t.Helper()
	got := antigravityObjectKeys(t, body, path)
	sortedGot, sortedWant := slices.Clone(got), slices.Clone(want)
	slices.Sort(sortedGot)
	slices.Sort(sortedWant)
	if !slices.Equal(sortedGot, sortedWant) {
		t.Errorf("keys at %q = %v, want exactly %v", path, got, want)
	}
}

// assertAntigravityKeyAbsent fails when key exists in the object at path.
func assertAntigravityKeyAbsent(t *testing.T, body ojson.Result, path, key string) {
	t.Helper()
	if slices.Contains(antigravityObjectKeys(t, body, path), key) {
		t.Errorf("unexpected key %q at %q", key, path)
	}
}

func antigravityObjectKeys(t *testing.T, body ojson.Result, path string) []string {
	t.Helper()
	if path != "" {
		body = body.Get(path)
	}
	var keys []string
	body.ForEach(func(key, _ ojson.Result) bool {
		keys = append(keys, key.Str)
		return true
	})
	return keys
}

func assertAntigravityKeyOrder(t *testing.T, body ojson.Result, path string, want ...string) {
	t.Helper()
	if got := antigravityObjectKeys(t, body, path); !slices.Equal(got, want) {
		t.Errorf("keys at %q = %v, want %v", path, got, want)
	}
}
