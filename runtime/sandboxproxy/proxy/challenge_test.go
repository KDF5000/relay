package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
	"github.com/KDF5000/relay/runtime/sandboxproxy/repopool"
)

func TestExecApprovalChallengeApprovedAndRejected(t *testing.T) {
	for _, decision := range []string{"approved", "rejected"} {
		t.Run(decision, func(t *testing.T) {
			challengeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Relay-Run-Token") != "tok-1" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodPost {
					_ = json.NewEncoder(w).Encode(AuthChallengeResponse{ID: "ch-1", Status: "pending"})
					return
				}
				_ = json.NewEncoder(w).Encode(AuthChallengeResponse{ID: "ch-1", Status: decision, DecidedBy: "ou_alice"})
			}))
			defer challengeSrv.Close()

			cfg := &config.Config{
				DataDir:      t.TempDir(),
				ChallengeURL: challengeSrv.URL,
				Tools: map[string]config.ToolConfig{
					"echo": {
						Bin:             "/bin/echo",
						RequireApproval: []string{"danger*"},
					},
				},
				RunTokens: map[string]config.Principal{
					"tok-1": {OpenID: "ou_alice"},
				},
			}
			srv := NewServer(cfg, repopool.NewManager(cfg))
			body, _ := json.Marshal(ExecRequest{Tool: "echo", Args: []string{"danger", "ok"}})
			req := httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewReader(body))
			req.Header.Set("X-Relay-Run-Token", "tok-1")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if decision == "approved" {
				if rec.Code != http.StatusOK {
					t.Fatalf("expected 200 when approved, got %d: %s", rec.Code, rec.Body.String())
				}
				var out ExecResponse
				_ = json.Unmarshal(rec.Body.Bytes(), &out)
				if !out.OK || out.Stdout != "danger ok\n" {
					t.Fatalf("unexpected stdout: %+v", out)
				}
			} else {
				if rec.Code != http.StatusForbidden {
					t.Fatalf("expected 403 when rejected, got %d: %s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}
