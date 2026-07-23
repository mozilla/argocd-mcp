//go:build e2e

package e2e

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/matthisholleville/argocd-mcp/e2e/fixtures"
)

func TestIAP(t *testing.T) {
	t.Run("real-ArgoCD", func(t *testing.T) {
		argo := fixtures.RunArgoCD(t)
		target, err := url.Parse(argo.URL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		assertIAPFlow(t, proxy, argo.Token)
	})

	t.Run("local", func(t *testing.T) {
		argo := http.NewServeMux()
		argo.HandleFunc("/swagger.json", func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"paths":{"/api/v1/applications":{"get":{"operationId":"ApplicationService_List","summary":"List applications"}}}}`)
		})
		argo.HandleFunc("/api/v1/applications", func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"items":[{"metadata":{"name":"guestbook"}}]}`)
		})
		assertIAPFlow(t, argo, "test-argocd-token")
	})
}

func assertIAPFlow(t *testing.T, argo http.Handler, argoToken string) {
	t.Helper()
	const audience = "test-iap-audience"
	iapToken, credentialsPath := fakeIAPCredentials(t)

	protected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "Bearer "+iapToken {
			t.Errorf("%s missing IAP credential", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+argoToken {
			t.Errorf("%s missing ArgoCD credential", r.URL.Path)
		}
		r.Header.Del("Proxy-Authorization")
		argo.ServeHTTP(w, r)
	}))
	t.Cleanup(protected.Close)

	endpoint := startHTTPServer(t, []string{
		"ARGOCD_BASE_URL=" + protected.URL,
		"ARGOCD_TOKEN=" + argoToken,
		"IAP_AUDIENCE=" + audience,
		"GOOGLE_APPLICATION_CREDENTIALS=" + credentialsPath,
	})
	for _, version := range protocolVersions {
		assertSearchFlow(t, connectHTTP(t, endpoint, version))
	}
}

func fakeIAPCredentials(t *testing.T) (string, string) {
	t.Helper()
	payload, err := json.Marshal(map[string]int64{"exp": time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	token := "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".test"
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"id_token": token})
	}))
	t.Cleanup(issuer.Close)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "iap@example.test",
		"private_key": string(pem.EncodeToMemory(&pem.Block{
			Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
		})),
		"token_uri": issuer.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "iap-credentials.json")
	if err := os.WriteFile(path, creds, 0600); err != nil {
		t.Fatal(err)
	}
	return token, path
}
