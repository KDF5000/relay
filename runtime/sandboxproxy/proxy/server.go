package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
	"github.com/KDF5000/relay/runtime/sandboxproxy/repopool"
	"github.com/KDF5000/relay/runtime/sandboxproxy/token"
)

type ExecRequest struct {
	Tool  string   `json:"tool"`
	Args  []string `json:"args"`
	Cwd   string   `json:"cwd,omitempty"`
	Stdin string   `json:"stdin,omitempty"`
}

type ExecResponse struct {
	OK               bool   `json:"ok"`
	ExitCode         int    `json:"exit_code"`
	Stdout           string `json:"stdout,omitempty"`
	Stderr           string `json:"stderr,omitempty"`
	Error            string `json:"error,omitempty"`
	ApprovalRequired bool   `json:"approval_required,omitempty"`
	Initiator        string `json:"initiator,omitempty"`
}

type CheckoutRequest struct {
	Repo    string `json:"repo"`
	Branch  string `json:"branch,omitempty"`
	DestDir string `json:"dest_dir"`
}

type Server struct {
	cfg       *config.Config
	pool      *repopool.Manager
	mu        sync.RWMutex
	tokens    map[string]config.Principal
	authMu    sync.Mutex
	authLocks map[string]*sync.Mutex
	idMu      sync.Mutex
	idCache   map[string]sshIdentity
}

func NewServer(cfg *config.Config, pool *repopool.Manager) *Server {
	toks := make(map[string]config.Principal, len(cfg.RunTokens))
	for k, v := range cfg.RunTokens {
		toks[k] = v
	}
	return &Server{cfg: cfg, pool: pool, tokens: toks}
}

func (s *Server) RegisterToken(token string, p config.Principal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[token] = p
}

func (s *Server) lookupPrincipal(r *http.Request) (config.Principal, bool) {
	tok := r.Header.Get("X-Relay-Run-Token")
	if tok == "" {
		return config.Principal{}, false
	}
	s.mu.RLock()
	p, ok := s.tokens[tok]
	s.mu.RUnlock()
	if ok {
		return p, true
	}
	if s.cfg.HMACSecret != "" {
		if claims, err := token.Verify(s.cfg.HMACSecret, tok, time.Now()); err == nil {
			return claims.Principal(), true
		}
	}
	return config.Principal{}, false
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repos": s.pool.Status()})
	})
	mux.HandleFunc("/v1/exec", s.handleExec)
	mux.HandleFunc("/v1/repo/checkout", s.handleRepoCheckout)
	mux.HandleFunc("/v1/challenge", s.handleChallenge)
	return mux
}

func (s *Server) ServeUnix(ctx context.Context, sockPath string) error {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	srv := &http.Server{Handler: s.Handler()}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = os.Remove(sockPath)
	}()
	err = srv.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ExecResponse{Error: "method not allowed"})
		return
	}
	principal, ok := s.lookupPrincipal(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, ExecResponse{Error: "unauthorized run token"})
		return
	}
	var req ExecRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ExecResponse{Error: "invalid request json"})
		return
	}
	tcfg, ok := s.cfg.Tools[req.Tool]
	if !ok {
		writeJSON(w, http.StatusForbidden, ExecResponse{Error: fmt.Sprintf("tool %q is not allowed", req.Tool)})
		return
	}

	if len(tcfg.SharedFiles) > 0 {
		for srcTmpl, dstTmpl := range tcfg.SharedFiles {
			src := expandUserPath(srcTmpl, principal)
			dst := expandUserPath(dstTmpl, principal)
			if src == "" || dst == "" {
				continue
			}
			if _, err := os.Stat(src); err != nil {
				continue
			}
			if _, err := os.Lstat(dst); os.IsNotExist(err) {
				if mkErr := os.MkdirAll(filepath.Dir(dst), 0o700); mkErr == nil {
					_ = os.Symlink(src, dst)
				}
			}
		}
	}

	if tcfg.SSHPolicy != nil && tcfg.SSHPolicy.Enabled {
		s.handleSSHExec(w, r, principal, req, tcfg)
		return
	}

	if tcfg.Auth != nil {
		if err := s.ensureToolAuth(r.Context(), r.Header.Get("X-Relay-Run-Token"), principal, req.Tool, tcfg); err != nil {
			writeJSON(w, http.StatusForbidden, ExecResponse{
				Error:     err.Error(),
				Initiator: principal.OpenID,
				ExitCode:  126,
			})
			return
		}
	}

	joinedArgs := strings.Join(req.Args, " ")
	for _, pat := range tcfg.RequireApproval {
		if matchPattern(pat, joinedArgs) {
			if strings.TrimSpace(s.cfg.ChallengeURL) == "" {
				writeJSON(w, http.StatusForbidden, ExecResponse{
					Error:            fmt.Sprintf("action %q requires initiator approval card", req.Tool+" "+joinedArgs),
					ApprovalRequired: true,
					Initiator:        principal.OpenID,
					ExitCode:         126,
				})
				return
			}
			ch, err := s.requestChallenge(r.Context(), r.Header.Get("X-Relay-Run-Token"), AuthChallengeRequest{
				Kind:     "approval",
				Provider: req.Tool,
				Title:    "高危操作审批",
				Summary:  strings.TrimSpace(req.Tool + " " + joinedArgs),
			})
			if err != nil {
				writeJSON(w, http.StatusForbidden, ExecResponse{
					Error:            fmt.Sprintf("approval challenge failed: %v", err),
					ApprovalRequired: true,
					Initiator:        principal.OpenID,
					ExitCode:         126,
				})
				return
			}
			if ch.Status != "approved" {
				reason := ch.Reason
				if reason == "" {
					reason = ch.Status
				}
				writeJSON(w, http.StatusForbidden, ExecResponse{
					Error:            fmt.Sprintf("action %q not approved (%s)", req.Tool+" "+joinedArgs, reason),
					ApprovalRequired: true,
					Initiator:        principal.OpenID,
					ExitCode:         126,
				})
				return
			}
			break
		}
	}

	if req.Cwd != "" && principal.AllowedTaskDir != "" {
		if !isSubpath(principal.AllowedTaskDir, req.Cwd) {
			writeJSON(w, http.StatusForbidden, ExecResponse{Error: "cwd outside allowed task directory", ExitCode: 126})
			return
		}
	}

	timeout := time.Duration(tcfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	execCtx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, tcfg.Bin, req.Args...)
	if req.Cwd != "" {
		cmd.Dir = req.Cwd
	}
	if req.Stdin != "" {
		cmd.Stdin = strings.NewReader(req.Stdin)
	}
	cmd.Env = buildEnv(os.Environ(), tcfg.UnsetEnv, tcfg.Env, principal)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}
	writeJSON(w, http.StatusOK, ExecResponse{
		OK:        exitCode == 0,
		ExitCode:  exitCode,
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		Initiator: principal.OpenID,
	})
}

func (s *Server) handleRepoCheckout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	principal, ok := s.lookupPrincipal(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized run token"})
		return
	}
	var req CheckoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Repo == "" || req.DestDir == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "repo and dest_dir are required"})
		return
	}
	if principal.AllowedTaskDir != "" && !isSubpath(principal.AllowedTaskDir, req.DestDir) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "dest_dir outside allowed task directory"})
		return
	}
	res, err := s.pool.Checkout(r.Context(), principal, req.Repo, req.Branch, req.DestDir)
	if err != nil && strings.Contains(err.Error(), "not authenticated") {
		if tcfg, ok := s.cfg.Tools["bytedcli"]; ok && tcfg.Auth != nil {
			if authErr := s.ensureToolAuth(r.Context(), r.Header.Get("X-Relay-Run-Token"), principal, "bytedcli", tcfg); authErr == nil {
				res, err = s.pool.Checkout(r.Context(), principal, req.Repo, req.Branch, req.DestDir)
			} else {
				err = authErr
			}
		}
	}
	if err != nil {
		code := http.StatusInternalServerError
		if strings.Contains(err.Error(), "permission denied") {
			code = http.StatusForbidden
		}
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": res})
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if _, ok := s.lookupPrincipal(r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized run token"})
		return
	}
	var req AuthChallengeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Summary) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "summary is required"})
		return
	}
	if req.Kind == "" {
		req.Kind = "approval"
	}
	res, err := s.requestChallenge(r.Context(), r.Header.Get("X-Relay-Run-Token"), req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": res.Status == "approved", "data": res})
}

func buildEnv(base []string, unset []string, overrides map[string]string, p config.Principal) []string {
	unsetSet := make(map[string]bool, len(unset))
	for _, k := range unset {
		unsetSet[strings.ToUpper(k)] = true
	}
	envMap := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || unsetSet[strings.ToUpper(k)] {
			continue
		}
		envMap[k] = v
	}
	replacer := strings.NewReplacer(
		"{{.User.OpenID}}", p.OpenID,
		"{{.User.Username}}", p.Username,
		"{{.User.BytedCLIProfile}}", p.BytedCLIProfile,
		"{{.User.LarkHome}}", p.LarkHome,
		"{{.User.KRB5CCName}}", p.KRB5CCName,
	)
	for k, v := range overrides {
		val := replacer.Replace(v)
		if val == "" {
			delete(envMap, k)
		} else {
			envMap[k] = val
		}
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

func matchPattern(pattern, target string) bool {
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(target, prefix) || strings.Contains(target, " "+prefix)
	}
	return target == pattern || strings.HasPrefix(target, pattern+" ")
}

func isSubpath(base, target string) bool {
	b, err1 := filepath.Abs(base)
	t, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	if rt, err := filepath.EvalSymlinks(t); err == nil {
		t = rt
	} else if rp, err := filepath.EvalSymlinks(filepath.Dir(t)); err == nil {
		t = filepath.Join(rp, filepath.Base(t))
	}
	rel, err := filepath.Rel(b, t)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
