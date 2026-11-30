package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
	"github.com/KDF5000/relay/runtime/sandboxproxy/repopool"
)

func TestToolAuthPluginAndMultiNodeVaultSync(t *testing.T) {
	// Fake CLI script simulating a 2-step auth tool (--json auth status / login --begin / login --complete / run).
	cliPath := filepath.Join(t.TempDir(), "fakecli")
	script := `#!/bin/sh
CRED="$FAKE_CRED_DIR/token.txt"
if [ "$1" = "status" ]; then
  if [ -f "$CRED" ]; then
    echo '{"data":{"authenticated":true}}'
    exit 0
  fi
  echo '{"data":{"authenticated":false}}'
  exit 0
fi
if [ "$1" = "begin" ]; then
  echo '{"data":{"verification_uri_complete":"https://sso.example.com/device?code=XYZ"}}'
  exit 0
fi
if [ "$1" = "complete" ]; then
  mkdir -p "$FAKE_CRED_DIR"
  echo "secret-session-token" > "$CRED"
  echo '{"status":"success"}'
  exit 0
fi
if [ "$1" = "whoami" ]; then
  cat "$CRED"
  exit 0
fi
exit 1
`
	if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	vaultStore := map[string]string{}
	challengeCount := 0
	var seenAuthURL string

	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Run-Token") != "tok-alice" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/challenges") {
			if r.Method == http.MethodPost {
				var req AuthChallengeRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				challengeCount++
				seenAuthURL = req.AuthURL
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(AuthChallengeResponse{ID: "ch-1", Status: "pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(AuthChallengeResponse{ID: "ch-1", Status: "approved", DecidedBy: "ou_alice"})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/vault/") {
			provider := strings.TrimPrefix(r.URL.Path, "/vault/")
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodPut {
				var in struct {
					Data string `json:"data"`
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				vaultStore[provider] = in.Data
				w.WriteHeader(http.StatusOK)
				return
			}
			data, ok := vaultStore[provider]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"provider": provider, "data": data})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer controlPlane.Close()

	makeServer := func(credDir string) *Server {
		cfg := &config.Config{
			DataDir:      t.TempDir(),
			ChallengeURL: controlPlane.URL + "/challenges",
			VaultURL:     controlPlane.URL + "/vault",
			Tools: map[string]config.ToolConfig{
				"fakecli": {
					Bin: cliPath,
					Env: map[string]string{"FAKE_CRED_DIR": credDir},
					Auth: &config.ToolAuthConfig{
						Provider:    "fakecli",
						CheckCmd:    []string{"status"},
						BeginCmd:    []string{"begin"},
						CompleteCmd: []string{"complete"},
						VaultDir:    credDir,
					},
				},
			},
			RunTokens: map[string]config.Principal{
				"tok-alice": {OpenID: "ou_alice"},
			},
		}
		return NewServer(cfg, repopool.NewManager(cfg))
	}

	// Node 1: unauthenticated -> triggers URL auth challenge, completes login, pushes to vault.
	node1 := makeServer(filepath.Join(t.TempDir(), "node1-creds"))
	body, _ := json.Marshal(ExecRequest{Tool: "fakecli", Args: []string{"whoami"}})
	req1 := httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewReader(body))
	req1.Header.Set("X-Relay-Run-Token", "tok-alice")
	rec1 := httptest.NewRecorder()
	node1.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("node1 expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}
	var out1 ExecResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &out1)
	if strings.TrimSpace(out1.Stdout) != "secret-session-token" {
		t.Fatalf("node1 unexpected output: %+v", out1)
	}
	if seenAuthURL != "https://sso.example.com/device?code=XYZ" || challengeCount != 1 {
		t.Fatalf("expected 1 challenge with SSO URL, got count=%d url=%q", challengeCount, seenAuthURL)
	}

	// Node 2 (different pool machine with empty local cred dir): pulls from vault -> ZERO new auth card!
	node2 := makeServer(filepath.Join(t.TempDir(), "node2-creds"))
	req2 := httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewReader(body))
	req2.Header.Set("X-Relay-Run-Token", "tok-alice")
	rec2 := httptest.NewRecorder()
	node2.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("node2 expected 200 via vault sync, got %d: %s", rec2.Code, rec2.Body.String())
	}
	var out2 ExecResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &out2)
	if strings.TrimSpace(out2.Stdout) != "secret-session-token" {
		t.Fatalf("node2 unexpected output: %+v", out2)
	}
	if challengeCount != 1 {
		t.Fatalf("expected node2 to reuse vault without triggering another challenge, got count=%d", challengeCount)
	}
}
