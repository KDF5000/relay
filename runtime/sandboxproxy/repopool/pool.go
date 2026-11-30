package repopool

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
)

type CheckoutResult struct {
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	DestDir    string `json:"dest_dir"`
	Method     string `json:"method"` // "pool_mv" or "local_clone"
	Commit     string `json:"commit"`
	DurationMS int64  `json:"duration_ms"`
}

type RepoStatus struct {
	Repo          string         `json:"repo"`
	MirrorPath    string         `json:"mirror_path"`
	MirrorExists  bool           `json:"mirror_exists"`
	PoolReadyByBr map[string]int `json:"pool_ready_by_branch"`
}

type permEntry struct {
	allowed   bool
	expiresAt time.Time
}

type Manager struct {
	cfg *config.Config

	repoMu sync.Mutex
	locks  map[string]*sync.Mutex

	permMu    sync.Mutex
	permCache map[string]permEntry

	fetchMu     sync.Mutex
	lastFetched map[string]time.Time

	poolMu sync.Mutex
}

func NewManager(cfg *config.Config) *Manager {
	return &Manager{
		cfg:         cfg,
		locks:       make(map[string]*sync.Mutex),
		permCache:   make(map[string]permEntry),
		lastFetched: make(map[string]time.Time),
	}
}

func (m *Manager) repoLock(repo string) *sync.Mutex {
	m.repoMu.Lock()
	defer m.repoMu.Unlock()
	mu, ok := m.locks[repo]
	if !ok {
		mu = &sync.Mutex{}
		m.locks[repo] = mu
	}
	return mu
}

func sanitizeKey(s string) string {
	r := strings.NewReplacer("/", "__", "\\", "__", ":", "_", " ", "_")
	return r.Replace(strings.Trim(s, "/"))
}

func (m *Manager) MirrorPath(repo string) string {
	return filepath.Join(m.cfg.DataDir, "repo-cache", sanitizeKey(repo)+".git")
}

func (m *Manager) PoolBranchDir(repo, branch string) string {
	return filepath.Join(m.cfg.DataDir, "pool", sanitizeKey(repo), sanitizeKey(branch))
}

func normalizeRepoSlug(repo string) string {
	s := strings.TrimSpace(repo)
	for _, prefix := range []string{"git@code.byted.org:", "ssh://git@code.byted.org/", "https://code.byted.org/", "http://code.byted.org/"} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimPrefix(s, prefix)
			break
		}
	}
	s = strings.TrimSuffix(s, ".git")
	return strings.Trim(s, "/")
}

func sshRemoteURL(remoteURL, repo string) string {
	u := strings.TrimSpace(remoteURL)
	if strings.HasPrefix(u, "git@") || strings.HasPrefix(u, "ssh://") {
		return u
	}
	if strings.HasPrefix(u, "https://code.byted.org/") {
		return "git@code.byted.org:" + strings.TrimPrefix(u, "https://code.byted.org/")
	}
	if strings.HasPrefix(u, "http://code.byted.org/") {
		return "git@code.byted.org:" + strings.TrimPrefix(u, "http://code.byted.org/")
	}
	slug := normalizeRepoSlug(repo)
	return fmt.Sprintf("git@code.byted.org:%s.git", slug)
}

func (m *Manager) findRepoConfig(repo string) config.RepoConfig {
	slug := normalizeRepoSlug(repo)
	for _, r := range m.cfg.Repos {
		if r.Repo == repo || normalizeRepoSlug(r.Repo) == slug {
			return r
		}
	}
	remote := fmt.Sprintf("https://code.byted.org/%s.git", slug)
	if strings.HasPrefix(repo, "http://") || strings.HasPrefix(repo, "https://") || strings.HasPrefix(repo, "git@") || strings.HasPrefix(repo, "ssh://") {
		remote = repo
	}
	return config.RepoConfig{
		Repo:      slug,
		PoolSize:  2,
		RemoteURL: remote,
	}
}

// bytedcliEnv builds an isolated environment for bytedcli so it NEVER silently
// falls back to the host user's Kerberos ticket or SSH agent.
func bytedcliEnv() []string {
	out := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(k) {
		case "KRB5CCNAME", "SSH_AUTH_SOCK":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "KRB5CCNAME=FILE:/dev/null")
	return out
}

// CheckReadPermission verifies via bytedcli that the initiator is authenticated
// under their own profile (without Kerberos fallback) and has read access to the repo.
func (m *Manager) CheckReadPermission(ctx context.Context, p config.Principal, repo string) error {
	cacheKey := p.OpenID + "|" + p.BytedCLIProfile + "|" + repo
	now := time.Now()
	m.permMu.Lock()
	if entry, ok := m.permCache[cacheKey]; ok && now.Before(entry.expiresAt) {
		m.permMu.Unlock()
		if !entry.allowed {
			return fmt.Errorf("permission denied for %s on repo %s (cached)", p.OpenID, repo)
		}
		return nil
	}
	m.permMu.Unlock()

	// 1. Fail closed unless this profile is genuinely authenticated via ByteCloud Auth.
	statusArgs := []string{"--json"}
	if p.BytedCLIProfile != "" {
		statusArgs = append(statusArgs, "--profile", p.BytedCLIProfile)
	}
	statusArgs = append(statusArgs, "auth", "status")
	statusCmd := exec.CommandContext(ctx, m.cfg.BytedCLIBin, statusArgs...)
	statusCmd.Env = bytedcliEnv()
	statusOut, statusErr := statusCmd.Output()
	var statusResp struct {
		Status string `json:"status"`
		Data   struct {
			Authenticated bool `json:"authenticated"`
		} `json:"data"`
	}
	if statusErr != nil || json.Unmarshal(statusOut, &statusResp) != nil || !statusResp.Data.Authenticated {
		// Do not negative-cache unauthenticated state: the caller may immediately
		// hydrate the profile from the credential vault or run interactive auth and retry.
		return fmt.Errorf("permission denied for %s on repo %s: initiator bytedcli profile is not authenticated", p.OpenID, repo)
	}

	// 2. Verify repository read access using the initiator's isolated profile.
	args := []string{"--json"}
	if p.BytedCLIProfile != "" {
		args = append(args, "--profile", p.BytedCLIProfile)
	}
	args = append(args, "codebase", "repo", "get", repo)

	cmd := exec.CommandContext(ctx, m.cfg.BytedCLIBin, args...)
	cmd.Env = bytedcliEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	allowed := false
	if err == nil {
		var resp struct {
			Status string `json:"status"`
			Data   struct {
				Repository map[string]any `json:"Repository"`
			} `json:"data"`
		}
		if json.Unmarshal(stdout.Bytes(), &resp) == nil && resp.Status == "success" && len(resp.Data.Repository) > 0 {
			allowed = true
		}
	}

	m.permMu.Lock()
	m.permCache[cacheKey] = permEntry{
		allowed:   allowed,
		expiresAt: now.Add(time.Duration(m.cfg.PermCacheSec) * time.Second),
	}
	m.permMu.Unlock()

	if !allowed {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if len(msg) > 240 {
			msg = msg[:240]
		}
		return fmt.Errorf("permission denied for %s on repo %s: %s", p.OpenID, repo, msg)
	}
	return nil
}

// getCodebaseJWT obtains a short-lived Codebase JWT for the initiator via bytedcli.
// The JWT is kept strictly in memory and never persisted to disk or git config.
func (m *Manager) getCodebaseJWT(ctx context.Context, p config.Principal) (string, error) {
	args := []string{"--json"}
	if p.BytedCLIProfile != "" {
		args = append(args, "--profile", p.BytedCLIProfile)
	}
	args = append(args, "auth", "get-codebase-jwt-token")
	cmd := exec.CommandContext(ctx, m.cfg.BytedCLIBin, args...)
	cmd.Env = bytedcliEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("get codebase jwt failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			JWT string `json:"jwt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil || resp.Status != "success" || resp.Data.JWT == "" {
		return "", errors.New("bytedcli returned empty codebase jwt")
	}
	return resp.Data.JWT, nil
}

// EnsureMirror creates or incrementally fetches the host bare mirror using the
// initiator's Codebase JWT when bytedcli is available, falling back to host SSH.
func (m *Manager) EnsureMirror(ctx context.Context, p config.Principal, repo string) (string, error) {
	return m.EnsureBranchMirror(ctx, p, repo, "")
}

// EnsureBranchMirror creates or incrementally fetches a single branch into the
// host bare repo cache using shallow single-branch fetch (--depth=50 --no-tags)
// so huge monorepos clone quickly while keeping all blobs local for containers.
func (m *Manager) EnsureBranchMirror(ctx context.Context, p config.Principal, repo, branch string) (string, error) {
	repo = normalizeRepoSlug(repo)
	branch = strings.TrimSpace(branch)
	mu := m.repoLock(repo)
	mu.Lock()
	defer mu.Unlock()

	rcfg := m.findRepoConfig(repo)
	mirrorPath := m.MirrorPath(repo)
	if err := os.MkdirAll(filepath.Dir(mirrorPath), 0o755); err != nil {
		return "", err
	}

	mirrorExists := false
	if _, err := os.Stat(filepath.Join(mirrorPath, "HEAD")); err == nil {
		mirrorExists = true
	}

	// Fast path: if the bare cache already has this branch and was fetched recently, skip remote network I/O.
	fetchKey := repo + "|" + branch
	if mirrorExists {
		branchPresent := branch == ""
		if !branchPresent {
			if err := exec.CommandContext(ctx, m.cfg.GitBin, "-C", mirrorPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run(); err == nil {
				branchPresent = true
			}
		}
		if branchPresent {
			m.fetchMu.Lock()
			last := m.lastFetched[fetchKey]
			m.fetchMu.Unlock()
			if time.Since(last) < 2*time.Minute {
				return mirrorPath, nil
			}
		}
	}

	jwt, jwtErr := m.getCodebaseJWT(ctx, p)
	useSSH := jwtErr != nil || strings.HasPrefix(rcfg.RemoteURL, "git@") || strings.HasPrefix(rcfg.RemoteURL, "ssh://")
	remoteURL := rcfg.RemoteURL
	var gitPrefixArgs []string
	var extraEnv []string
	if useSSH {
		remoteURL = sshRemoteURL(rcfg.RemoteURL, repo)
		extraEnv = []string{"GIT_SSH_COMMAND=ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new"}
		if jwtErr != nil {
			slog.Info("bytedcli codebase jwt unavailable; falling back to host SSH for mirror", "repo", repo, "remote", remoteURL)
		}
	} else {
		basic := base64.StdEncoding.EncodeToString([]byte("oauth2:" + jwt))
		gitPrefixArgs = []string{"-c", "credential.helper=", "-c", "http.extraHeader=Authorization: Basic " + basic}
		extraEnv = []string{"GIT_TERMINAL_PROMPT=0"}
	}

	if mirrorExists {
		setURL := exec.CommandContext(ctx, m.cfg.GitBin, "-C", mirrorPath, "remote", "set-url", "origin", remoteURL)
		_ = setURL.Run()
		var args []string
		if branch != "" {
			refspec := fmt.Sprintf("+refs/heads/%s:refs/heads/%s", branch, branch)
			args = append(append([]string{}, gitPrefixArgs...), "-C", mirrorPath, "fetch", "--no-tags", "--depth=50", "origin", refspec)
		} else {
			args = append(append([]string{}, gitPrefixArgs...), "-C", mirrorPath, "fetch", "--prune", "--no-tags", "origin")
		}
		cmd := exec.CommandContext(ctx, m.cfg.GitBin, args...)
		if len(extraEnv) > 0 {
			cmd.Env = append(os.Environ(), extraEnv...)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("git fetch mirror %s: %w (%s)", repo, err, strings.TrimSpace(stderr.String()))
		}
		m.fetchMu.Lock()
		m.lastFetched[fetchKey] = time.Now()
		m.fetchMu.Unlock()
		return mirrorPath, nil
	}

	tmpMirror := mirrorPath + ".tmp-" + randHex(4)
	_ = os.RemoveAll(tmpMirror)
	var args []string
	if branch != "" {
		args = append(append([]string{}, gitPrefixArgs...), "clone", "--bare", "--no-tags", "--depth=50", "--single-branch", "--branch", branch, remoteURL, tmpMirror)
	} else {
		args = append(append([]string{}, gitPrefixArgs...), "clone", "--bare", "--no-tags", "--depth=50", remoteURL, tmpMirror)
	}
	cmd := exec.CommandContext(ctx, m.cfg.GitBin, args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(tmpMirror)
		return "", fmt.Errorf("git clone --bare %s: %w (%s)", repo, err, strings.TrimSpace(stderr.String()))
	}
	if err := os.Rename(tmpMirror, mirrorPath); err != nil {
		_ = os.RemoveAll(tmpMirror)
		return "", err
	}
	m.fetchMu.Lock()
	m.lastFetched[fetchKey] = time.Now()
	m.fetchMu.Unlock()
	return mirrorPath, nil
}

// createLocalClone creates a standalone workdir from the bare mirror via `git clone --local` (hardlinked objects).
func (m *Manager) createLocalClone(ctx context.Context, repo, branch, destDir string) (string, error) {
	rcfg := m.findRepoConfig(repo)
	mirrorPath := m.MirrorPath(repo)
	if _, err := os.Stat(filepath.Join(mirrorPath, "HEAD")); err != nil {
		return "", fmt.Errorf("mirror missing for %s: %w", repo, err)
	}
	if err := os.MkdirAll(filepath.Dir(destDir), 0o755); err != nil {
		return "", err
	}
	args := []string{"clone", "--local", "--no-tags"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, mirrorPath, destDir)

	cmd := exec.CommandContext(ctx, m.cfg.GitBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(destDir)
		return "", fmt.Errorf("git clone --local %s@%s: %w (%s)", repo, branch, err, strings.TrimSpace(stderr.String()))
	}

	// Reset origin to the clean remote URL (no local mirror path, no token).
	setURL := exec.CommandContext(ctx, m.cfg.GitBin, "-C", destDir, "remote", "set-url", "origin", rcfg.RemoteURL)
	_ = setURL.Run()

	revOut, err := exec.CommandContext(ctx, m.cfg.GitBin, "-C", destDir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", nil
	}
	return strings.TrimSpace(string(revOut)), nil
}

// FillPool ensures the pre-warmed pool for (repo, branch) has `targetSize` ready slots.
func (m *Manager) FillPool(ctx context.Context, repo, branch string, targetSize int) error {
	poolDir := m.PoolBranchDir(repo, branch)
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		return err
	}
	for {
		ready := m.countReadySlots(poolDir)
		if ready >= targetSize {
			return nil
		}
		tmpSlot := filepath.Join(poolDir, ".building-"+randHex(4))
		readySlot := filepath.Join(poolDir, "slot-"+randHex(6))
		if _, err := m.createLocalClone(ctx, repo, branch, tmpSlot); err != nil {
			return err
		}
		if err := os.Rename(tmpSlot, readySlot); err != nil {
			_ = os.RemoveAll(tmpSlot)
			return err
		}
		slog.Info("pool slot warmed", "repo", repo, "branch", branch, "slot", filepath.Base(readySlot))
	}
}

func (m *Manager) countReadySlots(poolDir string) int {
	entries, err := os.ReadDir(poolDir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "slot-") {
			n++
		}
	}
	return n
}

func (m *Manager) popPoolSlot(repo, branch string) string {
	m.poolMu.Lock()
	defer m.poolMu.Unlock()
	poolDir := m.PoolBranchDir(repo, branch)
	entries, err := os.ReadDir(poolDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "slot-") {
			src := filepath.Join(poolDir, e.Name())
			claimed := filepath.Join(poolDir, ".claimed-"+e.Name())
			if err := os.Rename(src, claimed); err == nil {
				return claimed
			}
		}
	}
	return ""
}

// WarmAll initializes mirrors and pre-warmed pools for all configured repos & branches.
func (m *Manager) WarmAll(ctx context.Context, p config.Principal) error {
	for _, r := range m.cfg.Repos {
		slog.Info("warming mirror", "repo", r.Repo)
		if _, err := m.EnsureMirror(ctx, p, r.Repo); err != nil {
			return err
		}
		for _, br := range r.Branches {
			slog.Info("warming pool", "repo", r.Repo, "branch", br, "pool_size", r.PoolSize)
			if err := m.FillPool(ctx, r.Repo, br, r.PoolSize); err != nil {
				return err
			}
		}
	}
	return nil
}

// Checkout verifies the initiator's Codebase read permission, then delivers a full-history
// working tree to destDir in ~1ms via atomic `mv` from the pre-warmed pool (falling back to
// `git clone --local` if the pool is empty) and asynchronously replenishes the pool.
func (m *Manager) Checkout(ctx context.Context, p config.Principal, repo, branch, destDir string) (*CheckoutResult, error) {
	start := time.Now()
	if err := m.CheckReadPermission(ctx, p, repo); err != nil {
		return nil, err
	}
	if _, err := os.Stat(destDir); err == nil {
		return nil, fmt.Errorf("destination already exists: %s", destDir)
	}
	if err := os.MkdirAll(filepath.Dir(destDir), 0o755); err != nil {
		return nil, err
	}

	rcfg := m.findRepoConfig(repo)
	if branch == "" && len(rcfg.Branches) > 0 {
		branch = rcfg.Branches[0]
	}

	if slot := m.popPoolSlot(repo, branch); slot != "" {
		if err := os.Rename(slot, destDir); err != nil {
			_ = os.RemoveAll(slot)
			return nil, fmt.Errorf("mv pool slot to %s: %w", destDir, err)
		}
		elapsed := time.Since(start).Milliseconds()
		commitOut, _ := exec.CommandContext(ctx, m.cfg.GitBin, "-C", destDir, "rev-parse", "HEAD").Output()

		// Replenish pool asynchronously so the next thread also gets 1ms delivery.
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if err := m.FillPool(bgCtx, repo, branch, rcfg.PoolSize); err != nil {
				slog.Warn("async pool replenish failed", "repo", repo, "branch", branch, "err", err)
			}
		}()

		return &CheckoutResult{
			Repo:       repo,
			Branch:     branch,
			DestDir:    destDir,
			Method:     "pool_mv",
			Commit:     strings.TrimSpace(string(commitOut)),
			DurationMS: elapsed,
		}, nil
	}

	// Pool miss: ensure branch is cached in host bare mirror and run synchronous `git clone --local`.
	if _, err := m.EnsureBranchMirror(ctx, p, repo, branch); err != nil {
		return nil, err
	}
	commit, err := m.createLocalClone(ctx, repo, branch, destDir)
	if err != nil {
		return nil, err
	}
	elapsed := time.Since(start).Milliseconds()

	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		_ = m.FillPool(bgCtx, repo, branch, rcfg.PoolSize)
	}()

	return &CheckoutResult{
		Repo:       repo,
		Branch:     branch,
		DestDir:    destDir,
		Method:     "local_clone",
		Commit:     commit,
		DurationMS: elapsed,
	}, nil
}

func (m *Manager) Status() []RepoStatus {
	out := make([]RepoStatus, 0, len(m.cfg.Repos))
	for _, r := range m.cfg.Repos {
		mp := m.MirrorPath(r.Repo)
		_, err := os.Stat(filepath.Join(mp, "HEAD"))
		ready := make(map[string]int, len(r.Branches))
		for _, br := range r.Branches {
			ready[br] = m.countReadySlots(m.PoolBranchDir(r.Repo, br))
		}
		out = append(out, RepoStatus{
			Repo:          r.Repo,
			MirrorPath:    mp,
			MirrorExists:  err == nil,
			PoolReadyByBr: ready,
		})
	}
	return out
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
