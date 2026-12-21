package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/matthisholleville/argocd-mcp/internal/config"
	"github.com/matthisholleville/argocd-mcp/internal/httputil"
)

func TestResolveOAuthProxy_ForwardsTLSConfigToTokenExchange(t *testing.T) {
	tlsConfig, err := httputil.TLSConfig(true, "")
	if err != nil {
		t.Fatal(err)
	}

	var provider *httptest.Server
	provider = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 provider.URL,
			"authorization_endpoint": provider.URL + "/authorize",
			"token_endpoint":         provider.URL + "/token",
		})
	}))
	t.Cleanup(provider.Close)

	tests := []struct {
		name string
		cfg  config.Config
	}{
		{"oauth", config.Config{AuthMode: "oauth", ArgoCDBaseURL: "https://argocd.example.com", DexClientID: "argo-cd-cli"}},
		{"oidc", config.Config{AuthMode: "oidc", ArgoCDBaseURL: "https://argocd.example.com", OIDCIssuer: provider.URL, OIDCClientID: "argo-cd", ServerBaseURL: "https://mcp.example.com"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxy, err := resolveOAuthProxy(context.Background(), &tt.cfg, tlsConfig, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatalf("resolveOAuthProxy: %v", err)
			}
			if proxy.token.TLSConfig != tlsConfig {
				t.Fatal("shared TLS config (ARGOCD_TLS_INSECURE, ARGOCD_CA_BUNDLE) not forwarded to the token exchange")
			}
		})
	}
}

func TestFrontend_NotReadyUntilAppIsSet(t *testing.T) {
	f := newFrontend()

	status := func(method, path string) int {
		rec := httptest.NewRecorder()
		f.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec.Code
	}

	tests := []struct {
		method, path string
		starting     int
		ready        int
	}{
		{http.MethodGet, "/healthz", http.StatusOK, http.StatusOK},
		{http.MethodGet, "/readyz", http.StatusServiceUnavailable, http.StatusOK},
		{http.MethodPost, "/mcp", http.StatusServiceUnavailable, http.StatusTeapot},
		{http.MethodGet, "/.well-known/oauth-authorization-server", http.StatusServiceUnavailable, http.StatusTeapot},
	}
	for _, tt := range tests {
		if got := status(tt.method, tt.path); got != tt.starting {
			t.Errorf("starting: %s %s = %d, want %d", tt.method, tt.path, got, tt.starting)
		}
	}

	f.setApp(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	for _, tt := range tests {
		if got := status(tt.method, tt.path); got != tt.ready {
			t.Errorf("ready: %s %s = %d, want %d", tt.method, tt.path, got, tt.ready)
		}
	}
}

func TestDexClientRouting(t *testing.T) {
	const callback = "https://editor.example/callback"
	dex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dex/token" || r.FormValue("client_id") != "editor" {
			t.Errorf("unexpected Dex request %s, client %q", r.URL.Path, r.FormValue("client_id"))
		}
		if scope := r.FormValue("scope"); scope != "" && scope != "openid audience:server:client_id:audience" {
			t.Errorf("unexpected refresh scope %q", scope)
		}
		io.WriteString(w, `{"id_token":"id","refresh_token":"next"}`)
	}))
	defer dex.Close()
	t.Setenv("AUTH_MODE", "oauth")
	t.Setenv("MCP_TRANSPORT", "http")
	t.Setenv("ARGOCD_BASE_URL", dex.URL)
	t.Setenv("DEX_CLIENT_ID", "audience")
	t.Setenv("DEX_CLIENTS", `{"https://editor.example/callback":"editor","http://localhost:9876/cb":"cli"}`)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy, err := resolveOAuthProxy(t.Context(), cfg, nil, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mountOAuthProxy(mux, http.NotFoundHandler(), cfg, logger, proxy)
	for _, tc := range []struct {
		name, path, body string
		status           int
	}{
		{"register", "/register", `{"redirect_uris":["https://editor.example/callback"]}`, 201},
		{"unknown", "/register", `{"redirect_uris":["https://editor.example/callback/"]}`, 400},
		{"ambiguous", "/register", `{"redirect_uris":["https://editor.example/callback","http://localhost:9876/cb"]}`, 400},
		{"malformed", "/register", `{"redirect_uris":["https://editor.example/callback"]`, 400},
		{"authorize", "/authorize?client_id=editor&redirect_uri=" + callback + "&scope=bad", "", 302},
		{"mismatch", "/authorize?client_id=cli&redirect_uri=" + callback, "", 400},
		{"duplicate", "/authorize?client_id=editor&client_id=cli&redirect_uri=" + callback, "", 400},
		{"exchange", "/token", "grant_type=authorization_code&code=x&client_id=editor&redirect_uri=" + callback, 200},
		{"wrong exchange", "/token", "grant_type=authorization_code&code=x&client_id=cli&redirect_uri=" + callback, 400},
		{"refresh", "/token", "grant_type=refresh_token&refresh_token=x&client_id=editor", 200},
		{"scoped refresh", "/token", "grant_type=refresh_token&refresh_token=x&client_id=editor&scope=openid", 200},
		{"scoped refresh with audience", "/token", "grant_type=refresh_token&refresh_token=x&client_id=editor&scope=openid+audience:server:client_id:audience", 200},
		{"unknown refresh", "/token", "grant_type=refresh_token&refresh_token=x&client_id=evil", 400},
		{"missing refresh client", "/token", "grant_type=refresh_token&refresh_token=x", 400},
		{"duplicate grant", "/token", "grant_type=refresh_token&grant_type=authorization_code&client_id=editor", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
			if tc.body == "" {
				req.Method = "GET"
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d", rec.Code, tc.status)
			}
			switch tc.status {
			case 201:
				if !strings.Contains(rec.Body.String(), `"client_id":"editor"`) {
					t.Error(rec.Body.String())
				}
			case 302:
				u, err := rec.Result().Location()
				if err != nil {
					t.Fatal(err)
				}
				q := u.Query()
				if q.Get("client_id") != "editor" || q.Get("scope") != "openid profile email groups offline_access audience:server:client_id:audience" {
					t.Error(q)
				}
			case 200:
				if !strings.Contains(rec.Body.String(), `"refresh_token":"next"`) {
					t.Error(rec.Body.String())
				}
			}
		})
	}
}
