package tui

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStartOAuthFlowForkProvidersUseLegacyV0Endpoint(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"url\":\"https://login.example/authorize\",\"state\":\"st\"}"))
	}))
	defer srv.Close()

	for _, provider := range []string{"cursor", "kilo", "alysis", "kiro"} {
		gotPath, gotQuery, gotAuth = "", "", ""
		client := NewClientWithBaseURL(srv.URL, "secret-key")
		if _, err := client.StartOAuthFlow(provider); err != nil {
			t.Fatalf("StartOAuthFlow(%s): %v", provider, err)
		}
		if want := "/v0/management/" + provider + "-auth-url"; gotPath != want {
			t.Fatalf("%s path = %q, want %q", provider, gotPath, want)
		}
		if gotQuery != "is_webui=true" {
			t.Fatalf("%s query = %q, want is_webui=true", provider, gotQuery)
		}
		if gotAuth != "Bearer secret-key" {
			t.Fatalf("%s Authorization = %q, want Bearer secret-key", provider, gotAuth)
		}
	}
}
