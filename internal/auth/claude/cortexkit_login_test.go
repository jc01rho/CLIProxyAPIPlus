package claude

import (
	"io"
	"net/http"
	"net/url"
	"testing"
)

// Expected values pinned to cortexkit anthropic-auth packages/core/src/auth.ts
// and packages/core/src/constants.ts.
const (
	cortexkitClientID           = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	cortexkitAuthorizeMaxURL    = "https://claude.com/cai/oauth/authorize"
	cortexkitAuthorizeConsole   = "https://platform.claude.com/oauth/authorize"
	cortexkitCodeCallbackURL    = "https://platform.claude.com/oauth/code/callback"
	cortexkitTokenURL           = "https://platform.claude.com/v1/oauth/token"
	cortexkitAxiosUserAgent     = "axios/1.15.2"
	cortexkitOAuthScopes        = "org:create_api_key user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"
	cortexkitAxiosAcceptHeader  = "application/json, text/plain, */*"
	cortexkitAxiosContentHeader = "application/json"
)

func TestCortexkitAuthorizeURLQueryMatchesCoreAuth(t *testing.T) {
	const (
		state          = "0123456789abcdef0123456789abcdef"
		challenge      = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdE"
		wantQueryCount = 8
	)

	cases := []struct {
		name     string
		mode     AnthropicAuthMode
		endpoint string
	}{
		{name: "max", mode: AnthropicAuthModeMax, endpoint: cortexkitAuthorizeMaxURL},
		{name: "console", mode: AnthropicAuthModeConsole, endpoint: cortexkitAuthorizeConsole},
	}

	wantQuery := map[string]string{
		"code":                  "true",
		"client_id":             cortexkitClientID,
		"response_type":         "code",
		"redirect_uri":          cortexkitCodeCallbackURL,
		"scope":                 cortexkitOAuthScopes,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"state":                 state,
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &ClaudeAuth{}
			authURL, returnedState, errGenerate := auth.GenerateAuthURLWithMode(state, &PKCECodes{CodeVerifier: "verifier", CodeChallenge: challenge}, tc.mode)
			if errGenerate != nil {
				t.Fatalf("GenerateAuthURLWithMode(%s) error = %v", tc.mode, errGenerate)
			}

			parsed, errParse := url.Parse(authURL)
			if errParse != nil {
				t.Fatalf("parse authorization URL: %v", errParse)
			}
			if got := parsed.Scheme + "://" + parsed.Host + parsed.Path; got != tc.endpoint {
				t.Errorf("authorization endpoint = %q, want %q", got, tc.endpoint)
			}
			if returnedState != state {
				t.Errorf("returned state = %q, want %q", returnedState, state)
			}

			query := parsed.Query()
			if len(query) != wantQueryCount {
				t.Errorf("authorization query parameter count = %d, want %d", len(query), wantQueryCount)
			}
			for key, want := range wantQuery {
				if got := query.Get(key); got != want {
					t.Errorf("authorization query %s = %q, want %q", key, got, want)
				}
				if values := query[key]; len(values) != 1 {
					t.Errorf("authorization query %s has %d values, want 1", key, len(values))
				}
			}
			for key := range query {
				if _, expected := wantQuery[key]; !expected {
					t.Errorf("unexpected authorization query parameter %q = %q", key, query.Get(key))
				}
			}
		})
	}
}

func TestCortexkitExchangeCodeRequestMatchesCoreAuth(t *testing.T) {
	var (
		gotMethod  string
		gotURL     string
		gotHeaders http.Header
		gotBody    []byte
	)

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case TokenURL:
					gotMethod = req.Method
					gotURL = req.URL.String()
					gotHeaders = req.Header.Clone()
					body, errRead := io.ReadAll(req.Body)
					if errRead != nil {
						t.Fatalf("read token exchange body: %v", errRead)
					}
					gotBody = body
					return jsonResponse(req, `{"refresh_token":"refresh","access_token":"access","expires_in":28800}`), nil
				case ProfileURL:
					return jsonResponse(req, `{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`), nil
				case RolesURL:
					return jsonResponse(req, `{"roles":["claude_code_user"]}`), nil
				default:
					t.Fatalf("unexpected OAuth request %s %s", req.Method, req.URL)
					return nil, nil
				}
			}),
		},
	}

	if _, errExchange := auth.ExchangeCodeForTokens(t.Context(), "mycode#mystate", "mystate", &PKCECodes{CodeVerifier: "myverifier"}); errExchange != nil {
		t.Fatalf("ExchangeCodeForTokens() error = %v", errExchange)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("token exchange method = %q, want POST", gotMethod)
	}
	if gotURL != cortexkitTokenURL {
		t.Errorf("token exchange URL = %q, want %q", gotURL, cortexkitTokenURL)
	}

	wantHeaders := map[string]string{
		"Accept":       cortexkitAxiosAcceptHeader,
		"Content-Type": cortexkitAxiosContentHeader,
		"User-Agent":   cortexkitAxiosUserAgent,
	}
	for name, want := range wantHeaders {
		if got := gotHeaders.Get(name); got != want {
			t.Errorf("token exchange header %s = %q, want %q", name, got, want)
		}
	}
	for name := range gotHeaders {
		if _, expected := wantHeaders[name]; !expected {
			t.Errorf("token exchange has unexpected header %q = %q", name, gotHeaders.Get(name))
		}
	}

	wantBody := `{"code":"mycode","state":"mystate","grant_type":"authorization_code","client_id":"` + cortexkitClientID + `","redirect_uri":"` + cortexkitCodeCallbackURL + `","code_verifier":"myverifier"}`
	if got := string(gotBody); got != wantBody {
		t.Errorf("token exchange body = %s, want %s", got, wantBody)
	}
}
