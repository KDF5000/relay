package proxy

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
)

var authURLPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

func (s *Server) authLock(key string) *sync.Mutex {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authLocks == nil {
		s.authLocks = map[string]*sync.Mutex{}
	}
	mu, ok := s.authLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		s.authLocks[key] = mu
	}
	return mu
}

func expandUserPath(tmpl string, p config.Principal) string {
	r := strings.NewReplacer(
		"{{.User.OpenID}}", p.OpenID,
		"{{.User.Username}}", p.Username,
		"{{.User.BytedCLIProfile}}", p.BytedCLIProfile,
		"{{.User.LarkHome}}", p.LarkHome,
		"{{.User.KRB5CCName}}", p.KRB5CCName,
	)
	out := strings.TrimSpace(r.Replace(tmpl))
	if strings.HasPrefix(out, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			out = filepath.Join(home, out[2:])
		}
	}
	return out
}

func (s *Server) runToolAuthCheck(ctx context.Context, tcfg config.ToolConfig, p config.Principal) bool {
	if tcfg.Auth == nil || len(tcfg.Auth.CheckCmd) == 0 {
		return true
	}
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, tcfg.Bin, tcfg.Auth.CheckCmd...)
	cmd.Env = buildEnv(os.Environ(), tcfg.UnsetEnv, tcfg.Env, p)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	// If the tool returns JSON with a boolean "authenticated" field (e.g. bytedcli),
	// respect it; otherwise exit code 0 means authenticated.
	var probe struct {
		Authenticated *bool `json:"authenticated"`
		Data          *struct {
			Authenticated *bool `json:"authenticated"`
		} `json:"data"`
	}
	if json.Unmarshal(out, &probe) == nil {
		if probe.Data != nil && probe.Data.Authenticated != nil {
			return *probe.Data.Authenticated
		}
		if probe.Authenticated != nil {
			return *probe.Authenticated
		}
	}
	return true
}

func extractAuthURL(text string) string {
	// Prefer JSON fields if output is structured JSON.
	var obj map[string]any
	if json.Unmarshal([]byte(text), &obj) == nil {
		for _, k := range []string{"verification_uri_complete", "auth_url", "login_url", "url"} {
			if v, ok := obj[k].(string); ok && strings.HasPrefix(v, "http") {
				return v
			}
		}
		if data, ok := obj["data"].(map[string]any); ok {
			for _, k := range []string{"verification_uri_complete", "auth_url", "login_url", "url", "verification_uri"} {
				if v, ok := data[k].(string); ok && strings.HasPrefix(v, "http") {
					return v
				}
			}
		}
	}
	m := authURLPattern.FindString(text)
	return strings.TrimRight(m, ".,;)")
}

func (s *Server) ensureToolAuth(ctx context.Context, rawToken string, p config.Principal, toolName string, tcfg config.ToolConfig) error {
	if tcfg.Auth == nil || len(tcfg.Auth.CheckCmd) == 0 {
		return nil
	}
	provider := strings.TrimSpace(tcfg.Auth.Provider)
	if provider == "" {
		provider = toolName
	}
	mu := s.authLock(p.OpenID + "|" + provider)
	mu.Lock()
	defer mu.Unlock()

	if s.runToolAuthCheck(ctx, tcfg, p) {
		return nil
	}

	vaultDir := expandUserPath(tcfg.Auth.VaultDir, p)
	// 1. Try restoring portable credentials from control-plane encrypted vault (multi-node sync).
	if strings.TrimSpace(s.cfg.VaultURL) != "" && vaultDir != "" {
		if err := s.pullVaultBundle(ctx, rawToken, provider, vaultDir); err == nil {
			if s.runToolAuthCheck(ctx, tcfg, p) {
				return nil
			}
		}
	}

	if len(tcfg.Auth.BeginCmd) == 0 || strings.TrimSpace(s.cfg.ChallengeURL) == "" {
		return fmt.Errorf("%s is not authenticated for %s", provider, p.OpenID)
	}

	title := strings.TrimSpace(tcfg.Auth.Title)
	if title == "" {
		title = fmt.Sprintf("%s 身份授权", provider)
	}
	summary := strings.TrimSpace(tcfg.Auth.Summary)
	if summary == "" {
		summary = fmt.Sprintf("需要完成 %s 本人身份认证后才能继续执行", provider)
	}

	// 2a. Two-step non-blocking login (e.g. bytedcli auth login --begin / --complete).
	if len(tcfg.Auth.CompleteCmd) > 0 {
		beginCtx, cancelBegin := context.WithTimeout(ctx, 20*time.Second)
		defer cancelBegin()
		beginCmd := exec.CommandContext(beginCtx, tcfg.Bin, tcfg.Auth.BeginCmd...)
		beginCmd.Env = buildEnv(os.Environ(), tcfg.UnsetEnv, tcfg.Env, p)
		combined, err := beginCmd.CombinedOutput()
		authURL := extractAuthURL(string(combined))
		if err != nil && authURL == "" {
			return fmt.Errorf("start %s auth login: %w (%s)", provider, err, strings.TrimSpace(string(combined)))
		}
		if authURL == "" {
			return fmt.Errorf("%s login --begin did not emit an authorization URL", provider)
		}

		ch, err := s.requestChallenge(ctx, rawToken, AuthChallengeRequest{
			Kind:     "url",
			Provider: provider,
			Title:    title,
			Summary:  summary,
			AuthURL:  authURL,
		})
		if err != nil {
			return fmt.Errorf("deliver %s auth card: %w", provider, err)
		}
		if ch.Status != "approved" {
			return fmt.Errorf("%s authorization not completed (%s)", provider, ch.Status)
		}

		compCtx, cancelComp := context.WithTimeout(ctx, 30*time.Second)
		defer cancelComp()
		compCmd := exec.CommandContext(compCtx, tcfg.Bin, tcfg.Auth.CompleteCmd...)
		compCmd.Env = buildEnv(os.Environ(), tcfg.UnsetEnv, tcfg.Env, p)
		compOut, compErr := compCmd.CombinedOutput()
		if compErr != nil && !s.runToolAuthCheck(ctx, tcfg, p) {
			return fmt.Errorf("complete %s auth login: %w (%s)", provider, compErr, strings.TrimSpace(string(compOut)))
		}
	} else {
		// 2b. Single-step blocking Device Flow (e.g. lark-cli auth login).
		loginCtx, cancelLogin := context.WithTimeout(ctx, time.Duration(s.cfg.ChallengeTimeoutSec)*time.Second)
		defer cancelLogin()
		loginCmd := exec.CommandContext(loginCtx, tcfg.Bin, tcfg.Auth.BeginCmd...)
		loginCmd.Env = buildEnv(os.Environ(), tcfg.UnsetEnv, tcfg.Env, p)
		pr, pw := io.Pipe()
		loginCmd.Stdout = pw
		loginCmd.Stderr = pw
		if err := loginCmd.Start(); err != nil {
			pw.Close()
			pr.Close()
			return fmt.Errorf("start %s auth login: %w", provider, err)
		}
		cmdDone := make(chan error, 1)
		go func() {
			err := loginCmd.Wait()
			pw.Close()
			cmdDone <- err
		}()

		urlCh := make(chan string, 1)
		go func() {
			scanner := bufio.NewScanner(pr)
			for scanner.Scan() {
				if u := extractAuthURL(scanner.Text()); u != "" {
					select {
					case urlCh <- u:
					default:
					}
					break
				}
			}
			_, _ = io.Copy(io.Discard, pr)
			pr.Close()
		}()

		var authURL string
		select {
		case authURL = <-urlCh:
		case err := <-cmdDone:
			if err == nil && s.runToolAuthCheck(ctx, tcfg, p) {
				goto syncVault
			}
			return fmt.Errorf("%s login exited before emitting auth URL: %v", provider, err)
		case <-time.After(15 * time.Second):
			cancelLogin()
			return fmt.Errorf("timed out waiting for %s auth URL", provider)
		case <-ctx.Done():
			cancelLogin()
			return ctx.Err()
		}

		chDone := make(chan AuthChallengeResponse, 1)
		chErr := make(chan error, 1)
		go func() {
			resp, err := s.requestChallenge(loginCtx, rawToken, AuthChallengeRequest{
				Kind:     "url",
				Provider: provider,
				Title:    title,
				Summary:  summary,
				AuthURL:  authURL,
			})
			if err != nil {
				chErr <- err
				return
			}
			chDone <- resp
		}()

		select {
		case err := <-cmdDone:
			if err != nil && !s.runToolAuthCheck(ctx, tcfg, p) {
				return fmt.Errorf("%s login failed: %w", provider, err)
			}
		case resp := <-chDone:
			if resp.Status != "approved" {
				cancelLogin()
				return fmt.Errorf("%s authorization cancelled (%s)", provider, resp.Status)
			}
			// Give the background login process a brief moment to flush tokens.
			select {
			case <-cmdDone:
			case <-time.After(5 * time.Second):
				cancelLogin()
			}
		case err := <-chErr:
			cancelLogin()
			return fmt.Errorf("deliver %s auth card: %w", provider, err)
		case <-loginCtx.Done():
			return fmt.Errorf("%s authorization timed out", provider)
		}
	}

syncVault:
	if !s.runToolAuthCheck(ctx, tcfg, p) {
		return fmt.Errorf("%s still not authenticated after authorization flow", provider)
	}
	if strings.TrimSpace(s.cfg.VaultURL) != "" && vaultDir != "" {
		_ = s.pushVaultBundle(ctx, rawToken, provider, vaultDir)
	}
	return nil
}

func (s *Server) pullVaultBundle(ctx context.Context, rawToken, provider, destDir string) error {
	url := strings.TrimRight(strings.TrimSpace(s.cfg.VaultURL), "/") + "/" + provider
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Relay-Run-Token", rawToken)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("vault get HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Data string `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || payload.Data == "" {
		return errors.New("empty vault payload")
	}
	raw, err := base64.StdEncoding.DecodeString(payload.Data)
	if err != nil {
		return err
	}
	return unpackTarGz(raw, destDir)
}

func (s *Server) pushVaultBundle(ctx context.Context, rawToken, provider, srcDir string) error {
	raw, err := packTarGz(srcDir)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{
		"data": base64.StdEncoding.EncodeToString(raw),
	})
	url := strings.TrimRight(strings.TrimSpace(s.cfg.VaultURL), "/") + "/" + provider
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Relay-Run-Token", rawToken)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("vault put HTTP %d", resp.StatusCode)
	}
	return nil
}

func packTarGz(srcDir string) ([]byte, error) {
	info, err := os.Stat(srcDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("vault dir %s unavailable", srcDir)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err = filepath.Walk(srcDir, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return nil
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		f.Close()
		return copyErr
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unpackTarGz(raw []byte, destDir string) error {
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return err
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		target := filepath.Join(absDest, filepath.FromSlash(hdr.Name))
		if !isSubpath(absDest, target) {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, io.LimitReader(tr, 4<<20))
			f.Close()
			if copyErr != nil {
				return copyErr
			}
		}
	}
	return nil
}
