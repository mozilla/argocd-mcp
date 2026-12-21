//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/matthisholleville/argocd-mcp/e2e/fixtures"
)

var protocolVersions = []string{
	mcp.ProtocolVersion20251125,
	mcp.ProtocolVersion20260728,
}

func TestOAuthProtectedResourceMetadata(t *testing.T) {
	const publicURL = "https://mcp.example.com"
	argo := fixtures.RunArgoCD(t)
	endpoint := startHTTPServer(t, serverEnv(argo, "AUTH_MODE=oauth", "SERVER_BASE_URL="+publicURL))
	base := strings.TrimSuffix(endpoint, "/mcp")
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		t.Run(path, func(t *testing.T) {
			resp, err := http.Get(base + path)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("metadata: %s", resp.Status)
			}
			var meta struct {
				Resource string   `json:"resource"`
				Servers  []string `json:"authorization_servers"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
				t.Fatal(err)
			}
			if meta.Resource != publicURL+"/mcp" || !slices.Equal(meta.Servers, []string{publicURL}) {
				t.Errorf("expected resource %s/mcp and authorization server %s, got %+v", publicURL, publicURL, meta)
			}
		})
	}
}

func TestSearchMode(t *testing.T) {
	argo := fixtures.RunArgoCD(t)
	env := serverEnv(argo)
	endpoint := startHTTPServer(t, env)

	for _, version := range protocolVersions {
		t.Run("http/"+version, func(t *testing.T) {
			assertSearchFlow(t, connectHTTP(t, endpoint, version))
		})
		t.Run("stdio/"+version, func(t *testing.T) {
			assertSearchFlow(t, connectStdio(t, env, version))
		})
	}
}

func assertSearchFlow(t *testing.T, c *client.Client) {
	t.Helper()

	tools := listTools(t, c)
	search, ok := tools["search_operations"]
	if !ok {
		t.Fatalf("search_operations not listed, got %v", keys(tools))
	}
	if _, ok := tools["execute_operation"]; !ok {
		t.Fatalf("execute_operation not listed, got %v", keys(tools))
	}
	if a := search.Annotations; !isTrue(a.ReadOnlyHint) || !isFalse(a.DestructiveHint) {
		t.Errorf("search_operations readOnlyHint=%s destructiveHint=%s, want true/false", show(a.ReadOnlyHint), show(a.DestructiveHint))
	}

	res := callTool(t, c, "search_operations", map[string]any{"query": "list applications"})
	if res.IsError || !strings.Contains(resultText(res), "/api/v1/applications") {
		t.Fatalf("search did not find the applications endpoint: %s", resultText(res))
	}

	res = callTool(t, c, "execute_operation", map[string]any{"method": "GET", "path": "/api/v1/applications"})
	if res.IsError || !strings.Contains(resultText(res), fixtures.DemoApp) {
		t.Fatalf("listing applications did not return %q: %s", fixtures.DemoApp, resultText(res))
	}
}

func TestDisableWriteBlocksDelete(t *testing.T) {
	argo := fixtures.RunArgoCD(t)
	endpoint := startHTTPServer(t, serverEnv(argo, "DISABLE_WRITE=true"))
	c := connectHTTP(t, endpoint, mcp.LATEST_PROTOCOL_VERSION)

	res := callTool(t, c, "execute_operation", map[string]any{
		"method": "DELETE",
		"path":   "/api/v1/applications/" + fixtures.DemoApp,
	})
	if !res.IsError {
		t.Fatalf("DELETE was not blocked: %s", resultText(res))
	}

	res = callTool(t, c, "execute_operation", map[string]any{
		"method": "GET",
		"path":   "/api/v1/applications/" + fixtures.DemoApp,
	})
	if res.IsError {
		t.Fatalf("application gone after blocked DELETE: %s", resultText(res))
	}
}

func TestGeneratedMode(t *testing.T) {
	argo := fixtures.RunArgoCD(t)
	endpoint := startHTTPServer(t, serverEnv(argo, "TOOL_MODE=generated"))
	c := connectHTTP(t, endpoint, mcp.LATEST_PROTOCOL_VERSION)

	tools := listTools(t, c)
	list, ok := tools["argocd_application_list"]
	if !ok {
		t.Fatalf("argocd_application_list not generated (%d tools)", len(tools))
	}
	if a := list.Annotations; !isTrue(a.ReadOnlyHint) || !isFalse(a.DestructiveHint) {
		t.Errorf("argocd_application_list readOnlyHint=%s destructiveHint=%s, want true/false", show(a.ReadOnlyHint), show(a.DestructiveHint))
	}

	res := callTool(t, c, "argocd_application_list", map[string]any{})
	if res.IsError || !strings.Contains(resultText(res), fixtures.DemoApp) {
		t.Fatalf("argocd_application_list did not return %q: %s", fixtures.DemoApp, resultText(res))
	}
}

func TestKeywordSearchRanking(t *testing.T) {
	argo := fixtures.RunArgoCD(t)
	c := connectHTTP(t, startHTTPServer(t, serverEnv(argo)), mcp.LATEST_PROTOCOL_VERSION)

	tests := []struct {
		args map[string]any
		top  []string
		size int
	}{
		{map[string]any{"query": "delete application"}, []string{"ApplicationService_Delete"}, 10},
		{map[string]any{"query": "get logs"}, []string{"ApplicationService_PodLogs", "ApplicationService_PodLogs2"}, 10},
		{map[string]any{"query": "rollback application", "max_results": 3}, []string{"ApplicationService_Rollback"}, 3},
		{map[string]any{"query": "+cluster list"}, []string{"ClusterService_List"}, 0},
		{map[string]any{"query": "ApplicationService_Sync"}, []string{"ApplicationService_Sync"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.args["query"].(string), func(t *testing.T) {
			hits := searchOperationIDs(t, c, tt.args)
			if len(hits) == 0 || !slices.Contains(tt.top, hits[0]) {
				t.Fatalf("top result not in %v, got %v", tt.top, hits)
			}
			if tt.size > 0 && len(hits) != tt.size {
				t.Errorf("got %d results, want %d: %v", len(hits), tt.size, hits)
			}
		})
	}
}

func searchOperationIDs(t *testing.T, c *client.Client, args map[string]any) []string {
	t.Helper()
	res := callTool(t, c, "search_operations", args)
	if res.IsError {
		t.Fatalf("search failed: %s", resultText(res))
	}
	var hits []struct {
		OperationID string `json:"operation_id"`
	}
	if err := json.Unmarshal([]byte(resultText(res)), &hits); err != nil {
		t.Fatalf("decode search results: %v: %s", err, resultText(res))
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.OperationID
	}
	return ids
}

func TestVectorSearch(t *testing.T) {
	argo := fixtures.RunArgoCD(t)
	ollama := fixtures.RunOllama(t)
	endpoint := startHTTPServer(t, serverEnv(argo,
		"EMBEDDINGS_ENABLED=true",
		"OLLAMA_URL="+ollama.URL,
		"EMBEDDINGS_MODEL="+fixtures.EmbeddingsModel,
	))
	c := connectHTTP(t, endpoint, mcp.LATEST_PROTOCOL_VERSION)

	res := callTool(t, c, "search_operations", map[string]any{"query": "uninstall software"})
	if res.IsError {
		t.Fatalf("search failed: %s", resultText(res))
	}
	var hits []struct {
		OperationID string `json:"operation_id"`
	}
	if err := json.Unmarshal([]byte(resultText(res)), &hits); err != nil {
		t.Fatalf("decode search results: %v: %s", err, resultText(res))
	}
	top := make([]string, 0, 3)
	for _, h := range hits[:min(len(hits), 3)] {
		top = append(top, h.OperationID)
	}
	if !slices.Contains(top, "ApplicationService_Delete") {
		t.Fatalf("semantic query did not rank ApplicationService_Delete in the top 3, got %v", top)
	}
}

func TestTLSVerification(t *testing.T) {
	argo := fixtures.RunArgoCD(t)
	upstream, err := url.Parse(argo.URL)
	if err != nil {
		t.Fatal(err)
	}
	tlsArgo := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(upstream))
	t.Cleanup(tlsArgo.Close)

	t.Run("self-signed certificate is rejected by default", func(t *testing.T) {
		out := runServerExpectingFailure(t, serverEnv(argo, "ARGOCD_BASE_URL="+tlsArgo.URL))
		if !strings.Contains(out, "certificate") {
			t.Fatalf("startup did not fail on certificate verification:\n%s", out)
		}
	})

	t.Run("ARGOCD_CA_BUNDLE trusts a private CA", func(t *testing.T) {
		bundle := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsArgo.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
		endpoint := startHTTPServer(t, serverEnv(argo, "ARGOCD_BASE_URL="+tlsArgo.URL, "ARGOCD_CA_BUNDLE="+bundle))
		c := connectHTTP(t, endpoint, mcp.LATEST_PROTOCOL_VERSION)

		res := callTool(t, c, "execute_operation", map[string]any{"method": "GET", "path": "/api/v1/applications"})
		if res.IsError || !strings.Contains(resultText(res), fixtures.DemoApp) {
			t.Fatalf("listing applications with the CA bundle did not return %q: %s", fixtures.DemoApp, resultText(res))
		}
	})

	t.Run("unreadable ARGOCD_CA_BUNDLE fails at startup", func(t *testing.T) {
		out := runServerExpectingFailure(t, serverEnv(argo, "ARGOCD_BASE_URL="+tlsArgo.URL, "ARGOCD_CA_BUNDLE=/nonexistent/ca.pem"))
		if !strings.Contains(out, "CA bundle") {
			t.Fatalf("startup did not fail on the CA bundle:\n%s", out)
		}
	})

	t.Run("ARGOCD_TLS_INSECURE skips verification", func(t *testing.T) {
		endpoint := startHTTPServer(t, serverEnv(argo, "ARGOCD_BASE_URL="+tlsArgo.URL, "ARGOCD_TLS_INSECURE=true"))
		c := connectHTTP(t, endpoint, mcp.LATEST_PROTOCOL_VERSION)

		res := callTool(t, c, "execute_operation", map[string]any{"method": "GET", "path": "/api/v1/applications"})
		if res.IsError || !strings.Contains(resultText(res), fixtures.DemoApp) {
			t.Fatalf("listing applications through TLS did not return %q: %s", fixtures.DemoApp, resultText(res))
		}
	})
}

func listTools(t *testing.T, c *client.Client) map[string]mcp.Tool {
	t.Helper()
	res, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	tools := make(map[string]mcp.Tool, len(res.Tools))
	for _, tool := range res.Tools {
		tools[tool.Name] = tool
	}
	return tools
}

func keys(m map[string]mcp.Tool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func isTrue(b *bool) bool  { return b != nil && *b }
func isFalse(b *bool) bool { return b != nil && !*b }

func show(b *bool) string {
	if b == nil {
		return "unset"
	}
	return strconv.FormatBool(*b)
}

func TestRejectedBearerChallenge(t *testing.T) {
	argo := fixtures.RunArgoCD(t)
	const publicURL = "https://mcp.example.com"
	for _, mode := range []string{"search", "generated"} {
		endpoint := startHTTPServer(t, serverEnv(argo, "AUTH_MODE=oauth", "SERVER_BASE_URL="+publicURL, "TOOL_MODE="+mode))
		for _, version := range protocolVersions {
			t.Run(mode+"/"+version, func(t *testing.T) {
				tr, err := transport.NewStreamableHTTP(endpoint, transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer invalid-token"}))
				if err != nil {
					t.Fatal(err)
				}
				c := connect(t, tr, version)
				var req mcp.CallToolRequest
				req.Params.Name = "argocd_application_list"
				req.Params.Arguments = map[string]any{}
				if mode == "search" {
					req.Params.Name = "execute_operation"
					req.Params.Arguments = map[string]any{"method": "GET", "path": "/api/v1/applications"}
				}
				_, err = c.CallTool(t.Context(), req)
				var challenge *transport.AuthorizationRequiredError
				if !errors.As(err, &challenge) {
					t.Fatalf("expected HTTP authentication challenge, got %v", err)
				}
				if challenge.ResourceMetadataURL != publicURL+"/.well-known/oauth-protected-resource" {
					t.Errorf("unexpected metadata URL %q", challenge.ResourceMetadataURL)
				}
			})
		}
	}
}

func TestDexClientSelection(t *testing.T) {
	const clients = `{"https://app.example/cb":"app","http://localhost:9382/cb":"cli"}`
	dex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/swagger.json":
			http.ServeFile(w, r, "../internal/openapi/testdata/argocd-swagger.json")
		case "/api/dex/auth":
			if !strings.Contains(r.FormValue("scope"), "audience:server:client_id:argo-cd-cli") {
				t.Errorf("missing audience in %q", r.FormValue("scope"))
			}
		case "/api/dex/token":
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.URL.Path != "/swagger.json" {
			w.Header().Set("X-Dex-Client", r.FormValue("client_id"))
			json.NewEncoder(w).Encode(map[string]string{"id_token": r.FormValue("client_id")})
		}
	}))
	defer dex.Close()
	endpoint := startHTTPServer(t, []string{"ARGOCD_BASE_URL=" + dex.URL, "AUTH_MODE=oauth", "DEX_CLIENTS=" + clients})
	base := strings.TrimSuffix(endpoint, "/mcp")
	for callback, id := range map[string]string{"https://app.example/cb": "app", "http://localhost:9382/cb": "cli"} {
		t.Run(id, func(t *testing.T) {
			resp, err := http.Post(base+"/register", "application/json", strings.NewReader(`{"redirect_uris":["`+callback+`"]}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var reg struct {
				ClientID string `json:"client_id"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&reg); err != nil {
				t.Fatal(err)
			}
			if reg.ClientID != id {
				t.Fatalf("registered %q, want %q", reg.ClientID, id)
			}
			params := url.Values{"client_id": {reg.ClientID}, "redirect_uri": {callback}}
			authorization, err := http.Get(base + "/authorize?" + params.Encode())
			if err != nil {
				t.Fatal(err)
			}
			defer authorization.Body.Close()
			if authorization.Header.Get("X-Dex-Client") != id {
				t.Fatalf("wrong authorization client: %s", authorization.Status)
			}
			for _, grant := range []string{"authorization_code", "refresh_token"} {
				params.Set("grant_type", grant)
				if grant == "refresh_token" {
					params.Del("redirect_uri")
					params.Del("code")
					params.Set("refresh_token", "refresh")
				} else {
					params.Set("code", "code")
				}
				token, err := http.PostForm(base+"/token", params)
				if err != nil {
					t.Fatal(err)
				}
				defer token.Body.Close()
				var result struct {
					AccessToken string `json:"access_token"`
				}
				if err := json.NewDecoder(token.Body).Decode(&result); err != nil || result.AccessToken != id {
					t.Fatalf("%s: got %q, want %q, err=%v", grant, result.AccessToken, id, err)
				}
			}
		})
	}
}
