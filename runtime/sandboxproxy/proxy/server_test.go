package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
	"github.com/KDF5000/relay/runtime/sandboxproxy/repopool"
	"github.com/KDF5000/relay/runtime/sandboxproxy/token"
)

func TestExecPolicyAndAuth(t *testing.T) {
	cfg := &config.Config{
		DataDir: t.TempDir(),
		Tools: map[string]config.ToolConfig{
			"echo": {
				Bin:             "/bin/echo",
				RequireApproval: []string{"danger*"},
			},
		},
		RunTokens: map[string]config.Principal{
			"valid-tok": {OpenID: "ou_test", Username: "tester"},
		},
	}
	srv := NewServer(cfg, repopool.NewManager(cfg))
	h := srv.Handler()

	// 1. Missing/invalid token -> 401
	req := httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewBufferString(`{"tool":"echo","args":["hi"]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 2. Allowed command -> 200
	req = httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewBufferString(`{"tool":"echo","args":["hello"]}`))
	req.Header.Set("X-Steer-Run-Token", "valid-tok")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out ExecResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.OK || out.Stdout != "hello\n" {
		t.Fatalf("unexpected exec response: %+v", out)
	}

	// 3. High-risk command matching require_approval -> 403 approval_required
	req = httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewBufferString(`{"tool":"echo","args":["danger-op","--force"]}`))
	req.Header.Set("X-Steer-Run-Token", "valid-tok")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
	out = ExecResponse{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.ApprovalRequired || out.Initiator != "ou_test" {
		t.Fatalf("expected approval_required for ou_test, got %+v", out)
	}
}

func TestStatelessHMACRunToken(t *testing.T) {
	const secret = "test-shared-hmac-secret"
	cfg := &config.Config{
		DataDir:    t.TempDir(),
		HMACSecret: secret,
		Tools: map[string]config.ToolConfig{
			"echo": {Bin: "/bin/echo"},
		},
	}
	h := NewServer(cfg, repopool.NewManager(cfg)).Handler()

	// Valid HMAC token succeeds without pre-registration
	validTok, err := token.Sign(secret, token.Claims{
		OpenID:   "ou_hmac_user",
		Username: "zhangsan",
		Exp:      time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewBufferString(`{"tool":"echo","args":["ok"]}`))
	req.Header.Set("X-Steer-Run-Token", validTok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid HMAC token, got %d: %s", rec.Code, rec.Body.String())
	}

	// Expired token -> 401
	expTok, _ := token.Sign(secret, token.Claims{
		OpenID: "ou_hmac_user",
		Exp:    time.Now().Add(-time.Minute).Unix(),
	})
	req = httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewBufferString(`{"tool":"echo","args":["ok"]}`))
	req.Header.Set("X-Steer-Run-Token", expTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired HMAC token, got %d", rec.Code)
	}

	// Tampered token -> 401
	req = httptest.NewRequest(http.MethodPost, "/v1/exec", bytes.NewBufferString(`{"tool":"echo","args":["ok"]}`))
	req.Header.Set("X-Steer-Run-Token", validTok+"x")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered HMAC token, got %d", rec.Code)
	}
}
