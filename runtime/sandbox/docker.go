// Package sandbox provides native container execution for Relay Node runtimes.
// When enabled ("mode": "docker"), each conversation/workspace key runs inside a
// reusable, zero-credential container that bind-mounts the task directory at the
// identical host path and optionally mounts a host steer-proxy Unix socket.
package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KDF5000/relay"
)

const (
	LabelManaged = "relay.sandbox"
	LabelKey     = "relay.sandbox.key"
	LabelWorkDir = "relay.sandbox.workdir"
)

type Config struct {
	Mode          string   `json:"mode,omitempty"`           // "" / "host" or "docker"
	Image         string   `json:"image,omitempty"`          // e.g. "steer-task:dev"
	DockerBin     string   `json:"docker_bin,omitempty"`     // default "docker"
	ProxySock     string   `json:"proxy_sock,omitempty"`     // host path to steer-proxy unix socket
	ContainerSock string   `json:"container_sock,omitempty"` // default "/run/steer/proxy.sock"
	ExtraMounts   []string `json:"extra_mounts,omitempty"`   // e.g. ["/opt/skills:/opt/skills:ro"]
	Network       string   `json:"network,omitempty"`        // optional docker network
	User          string   `json:"user,omitempty"`           // default "<uid>:<gid>"
	IdleStop      string   `json:"idle_stop,omitempty"`      // e.g. "12h"
	IdleRemove    string   `json:"idle_remove,omitempty"`    // e.g. "168h"
	OnlyPoolMode  bool     `json:"only_pool_mode,omitempty"` // when true, only sandbox runs with source.metadata.execution_mode=="pool"
}

func (c *Config) Enabled() bool {
	return c != nil && strings.EqualFold(strings.TrimSpace(c.Mode), "docker")
}

// ShouldSandbox returns true when this specific execution should run inside a
// Docker sandbox container. When cfg.OnlyPoolMode is true, fixed-mode runs
// execute directly on the host while pool-mode runs execute in Docker.
func ShouldSandbox(cfg *Config, execution relay.Execution) bool {
	if !cfg.Enabled() {
		return false
	}
	if !cfg.OnlyPoolMode {
		return true
	}
	if len(execution.Source.Metadata) == 0 {
		return false
	}
	var meta struct {
		ExecutionMode string `json:"execution_mode"`
	}
	if json.Unmarshal(execution.Source.Metadata, &meta) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(meta.ExecutionMode), "pool")
}

// UnmarshalJSON accepts either a structured sandbox object or ignores legacy
// string values (such as Codex's legacy "sandbox": "workspace-write").
func (c *Config) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] == '"' {
		return nil
	}
	type alias Config
	var parsed alias
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return err
	}
	*c = Config(parsed)
	return nil
}

func (c *Config) dockerBin() string {
	if c != nil && strings.TrimSpace(c.DockerBin) != "" {
		return c.DockerBin
	}
	return "docker"
}

func (c *Config) containerSock() string {
	if c != nil && strings.TrimSpace(c.ContainerSock) != "" {
		return c.ContainerSock
	}
	return "/run/relay/proxy.sock"
}

func (c *Config) userSpec() string {
	if c != nil && strings.TrimSpace(c.User) != "" {
		return c.User
	}
	return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
}

// ContainerName deterministically maps a session/workspace key to a Docker container name.
func ContainerName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "relay-sandbox-" + hex.EncodeToString(sum[:8])
}

func ReuseKey(execution relay.Execution, workDir string) string {
	if len(execution.Source.Metadata) > 0 {
		var meta struct {
			SandboxKey          string `json:"sandbox_key"`
			SteerConversationID string `json:"steer_conversation_id"`
		}
		if json.Unmarshal(execution.Source.Metadata, &meta) == nil {
			if k := strings.TrimSpace(meta.SandboxKey); k != "" {
				return k
			}
			if k := strings.TrimSpace(meta.SteerConversationID); k != "" {
				return "conv:" + k
			}
		}
	}
	if k := strings.TrimSpace(workDir); k != "" {
		return "dir:" + k
	}
	if k := strings.TrimSpace(execution.RuntimeSessionID); k != "" {
		return "session:" + k
	}
	return "run:" + execution.RunID
}

// ExtractRunToken pulls a per-turn STEER_RUN_TOKEN from execution.Source.Metadata
// or execution.Runtime.Labels so it can be injected strictly into `docker exec`
// (never baked into container creation env).
func ExtractRunToken(execution relay.Execution) string {
	if len(execution.Source.Metadata) > 0 {
		var meta struct {
			RelayRunToken string `json:"relay_run_token"`
		}
		if json.Unmarshal(execution.Source.Metadata, &meta) == nil && strings.TrimSpace(meta.RelayRunToken) != "" {
			return strings.TrimSpace(meta.RelayRunToken)
		}
	}
	if execution.Runtime.Labels != nil {
		if tok := strings.TrimSpace(execution.Runtime.Labels["relay_run_token"]); tok != "" {
			return tok
		}
	}
	return ""
}

var containerLocks sync.Map // name -> *sync.Mutex

func lockContainer(name string) *sync.Mutex {
	v, _ := containerLocks.LoadOrStore(name, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// EnsureContainer creates or starts the reusable container for (key, workDir).
func EnsureContainer(ctx context.Context, cfg *Config, key, workDir string) (string, error) {
	if !cfg.Enabled() {
		return "", errors.New("sandbox: docker mode is not enabled")
	}
	if strings.TrimSpace(cfg.Image) == "" {
		return "", errors.New("sandbox: docker image is required")
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absWorkDir); err == nil {
		absWorkDir = resolved
	}
	if err := os.MkdirAll(absWorkDir, 0o755); err != nil {
		return "", err
	}

	name := ContainerName(key)
	mu := lockContainer(name)
	mu.Lock()
	defer mu.Unlock()

	dockerBin := cfg.dockerBin()
	inspectOut, err := exec.CommandContext(ctx, dockerBin, "inspect", "-f", `{{.State.Running}}|{{index .Config.Labels "`+LabelWorkDir+`"}}`, name).Output()
	if err == nil {
		parts := strings.SplitN(strings.TrimSpace(string(inspectOut)), "|", 2)
		running := len(parts) > 0 && parts[0] == "true"
		mountedWorkDir := ""
		if len(parts) > 1 {
			mountedWorkDir = strings.TrimSpace(parts[1])
		}
		if mountedWorkDir == absWorkDir {
			if running {
				return name, nil
			}
			startCmd := exec.CommandContext(ctx, dockerBin, "start", name)
			if out, startErr := startCmd.CombinedOutput(); startErr != nil {
				return "", fmt.Errorf("sandbox: docker start %s: %w (%s)", name, startErr, strings.TrimSpace(string(out)))
			}
			return name, nil
		}
		// Existing container was bound to a different host workdir; recreate cleanly.
		_ = exec.CommandContext(ctx, dockerBin, "rm", "-f", name).Run()
	}

	args := []string{
		"run", "-d",
		"--name", name,
		"--init",
		"--user", cfg.userSpec(),
		// Older Docker daemons (18.09/19.03) return EPERM instead of ENOSYS for
		// clone3 on Linux 5.3+ kernels, breaking thread creation in modern glibc/Rust CLIs.
		"--security-opt", "seccomp=unconfined",
		"--label", LabelManaged + "=true",
		"--label", LabelKey + "=" + key,
		"--label", LabelWorkDir + "=" + absWorkDir,
		"-v", absWorkDir + ":" + absWorkDir,
		"-w", absWorkDir,
	}
	if sock := strings.TrimSpace(cfg.ProxySock); sock != "" {
		if resolved, err := filepath.EvalSymlinks(sock); err == nil {
			sock = resolved
		}
		// Mount the dedicated socket directory (not the socket file itself) so
		// recreating proxy.sock on relay-node restart keeps existing containers connected.
		args = append(args, "-v", filepath.Dir(sock)+":"+filepath.Dir(cfg.containerSock()))
	}
	for _, m := range cfg.ExtraMounts {
		if strings.TrimSpace(m) != "" {
			args = append(args, "-v", m)
		}
	}
	if netName := strings.TrimSpace(cfg.Network); netName != "" {
		args = append(args, "--network", netName)
	}
	args = append(args, cfg.Image, "sleep", "infinity")

	runCmd := exec.CommandContext(ctx, dockerBin, args...)
	var stderr bytes.Buffer
	runCmd.Stderr = &stderr
	if err := runCmd.Run(); err != nil {
		return "", fmt.Errorf("sandbox: docker run %s: %w (%s)", name, err, strings.TrimSpace(stderr.String()))
	}
	return name, nil
}

// FilterContainerEnv strips host credential/home variables so host secrets never
// cross into the zero-credential container via `docker exec`.
func FilterContainerEnv(env []string) []string {
	blocked := map[string]bool{
		"HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
		"KRB5CCNAME": true, "SSH_AUTH_SOCK": true, "SSH_AGENT_PID": true,
		"PATH": true, "PWD": true, "OLDPWD": true, "SHLVL": true,
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || blocked[strings.ToUpper(k)] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

type PreloadRepo struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch,omitempty"`
	Subdir string `json:"subdir,omitempty"`
}

type PreloadOutcome struct {
	Repo   string
	Branch string
	Subdir string
	Commit string
	Status string // "ready", "existing", "skipped"
	Detail string
}

// ExtractPreloadRepos pulls optional preload_repos configured by Steer from execution.Source.Metadata.
func ExtractPreloadRepos(execution relay.Execution) []PreloadRepo {
	if len(execution.Source.Metadata) == 0 {
		return nil
	}
	var meta struct {
		PreloadRepos []PreloadRepo `json:"preload_repos"`
	}
	if json.Unmarshal(execution.Source.Metadata, &meta) != nil {
		return nil
	}
	return meta.PreloadRepos
}

// EnsurePreloadRepos checks out any configured preload_repos into absWorkDir via the
// host steer-proxy Unix socket (1ms pooled mv) and updates a managed context block
// in absWorkDir/AGENTS.md so the Agent immediately sees ready repos, commits, and CLIs.
func EnsurePreloadRepos(ctx context.Context, cfg *Config, execution relay.Execution, absWorkDir string) []PreloadOutcome {
	repos := ExtractPreloadRepos(execution)
	if len(repos) == 0 {
		return nil
	}
	sock := strings.TrimSpace(cfg.ProxySock)
	tok := ExtractRunToken(execution)
	if sock != "" {
		if resolved, err := filepath.EvalSymlinks(sock); err == nil {
			sock = resolved
		}
	}

	var client *http.Client
	if sock != "" {
		client = &http.Client{
			Timeout: 10 * time.Minute,
			Transport: &http.Transport{
				DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(dctx, "unix", sock)
				},
			},
		}
	}

	checkoutOne := func(r PreloadRepo) PreloadOutcome {
		repo := strings.Trim(strings.TrimSpace(r.Repo), "/")
		subdir := strings.Trim(strings.TrimSpace(r.Subdir), "/")
		if subdir == "" {
			parts := strings.Split(repo, "/")
			subdir = parts[len(parts)-1]
			if r.Branch != "" {
				subdir += "-" + strings.NewReplacer("/", "-", " ", "-").Replace(r.Branch)
			}
		}
		if strings.Contains(subdir, "..") || filepath.IsAbs(subdir) {
			return PreloadOutcome{Repo: repo, Branch: r.Branch, Subdir: subdir, Status: "skipped", Detail: "invalid subdir"}
		}
		dest := filepath.Join(absWorkDir, subdir)
		if info, err := os.Stat(dest); err == nil && info.IsDir() {
			commit := readGitHead(ctx, dest)
			return PreloadOutcome{Repo: repo, Branch: r.Branch, Subdir: subdir, Commit: commit, Status: "existing"}
		}
		if client == nil || tok == "" {
			return PreloadOutcome{Repo: repo, Branch: r.Branch, Subdir: subdir, Status: "skipped", Detail: "proxy_sock or relay_run_token not configured"}
		}
		body, _ := json.Marshal(map[string]string{
			"repo":     repo,
			"branch":   r.Branch,
			"dest_dir": dest,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/repo/checkout", bytes.NewReader(body))
		if err != nil {
			return PreloadOutcome{Repo: repo, Branch: r.Branch, Subdir: subdir, Status: "skipped", Detail: err.Error()}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Relay-Run-Token", tok)
		resp, err := client.Do(req)
		if err != nil {
			return PreloadOutcome{Repo: repo, Branch: r.Branch, Subdir: subdir, Status: "skipped", Detail: err.Error()}
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var parsed struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
			Data  struct {
				Commit string `json:"commit"`
			} `json:"data"`
		}
		unmarshalErr := json.Unmarshal(raw, &parsed)
		if resp.StatusCode >= 400 || unmarshalErr != nil || !parsed.OK {
			detail := strings.TrimSpace(parsed.Error)
			if detail == "" {
				detail = fmt.Sprintf("http %d", resp.StatusCode)
			}
			return PreloadOutcome{Repo: repo, Branch: r.Branch, Subdir: subdir, Status: "skipped", Detail: detail}
		}
		return PreloadOutcome{Repo: repo, Branch: r.Branch, Subdir: subdir, Commit: parsed.Data.Commit, Status: "ready"}
	}

	valid := make([]PreloadRepo, 0, len(repos))
	for _, r := range repos {
		if strings.Trim(strings.TrimSpace(r.Repo), "/") != "" {
			valid = append(valid, r)
		}
	}
	outcomes := make([]PreloadOutcome, len(valid))
	if len(valid) > 0 {
		// Run the first repo synchronously so any interactive auth card fires once cleanly,
		// then check out remaining repos concurrently (up to 4 workers).
		outcomes[0] = checkoutOne(valid[0])
		if len(valid) > 1 {
			sem := make(chan struct{}, 4)
			var wg sync.WaitGroup
			for i := 1; i < len(valid); i++ {
				wg.Add(1)
				go func(idx int, item PreloadRepo) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					outcomes[idx] = checkoutOne(item)
				}(i, valid[i])
			}
			wg.Wait()
		}
	}
	writeSandboxContextBlock(absWorkDir, outcomes)
	return outcomes
}

func readGitHead(ctx context.Context, dir string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

const (
	sandboxCtxBegin = "<!-- BEGIN RELAY-SANDBOX-CONTEXT -->"
	sandboxCtxEnd   = "<!-- END RELAY-SANDBOX-CONTEXT -->"
)

func writeSandboxContextBlock(workDir string, outcomes []PreloadOutcome) {
	var b strings.Builder
	b.WriteString(sandboxCtxBegin + "\n")
	b.WriteString("## Preloaded Workspace Repositories\n\n")
	for _, o := range outcomes {
		branchPart := ""
		if o.Branch != "" {
			branchPart = "@" + o.Branch
		}
		switch o.Status {
		case "ready", "existing":
			commitPart := ""
			if o.Commit != "" {
				short := o.Commit
				if len(short) > 12 {
					short = short[:12]
				}
				commitPart = " (`" + short + "`)"
			}
			fmt.Fprintf(&b, "- `./%s` — `%s%s`%s [%s]\n", o.Subdir, o.Repo, branchPart, commitPart, o.Status)
		default:
			fmt.Fprintf(&b, "- `./%s` — `%s%s` [skipped: %s]\n", o.Subdir, o.Repo, branchPart, o.Detail)
		}
	}
	b.WriteString("\n" + sandboxCtxEnd + "\n")
	block := b.String()

	agentsPath := filepath.Join(workDir, "AGENTS.md")
	existing, _ := os.ReadFile(agentsPath)
	content := string(existing)
	if start := strings.Index(content, sandboxCtxBegin); start >= 0 {
		if end := strings.Index(content[start:], sandboxCtxEnd); end >= 0 {
			endIdx := start + end + len(sandboxCtxEnd)
			if endIdx < len(content) && content[endIdx] == '\n' {
				endIdx++
			}
			content = content[:start] + block + content[endIdx:]
			_ = os.WriteFile(agentsPath, []byte(content), 0o644)
			return
		}
	}
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if content != "" {
		content += "\n"
	}
	content += block
	_ = os.WriteFile(agentsPath, []byte(content), 0o644)
}

// BuildExecCommand returns either a direct host exec.Cmd (when sandbox is disabled)
// or a `docker exec` Cmd running inside the conversation's reusable zero-credential container.
func BuildExecCommand(ctx context.Context, cfg *Config, execution relay.Execution, workDir string, env []string, binary string, args ...string) (*exec.Cmd, error) {
	if !ShouldSandbox(cfg, execution) {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = workDir
		cmd.Env = env
		return cmd, nil
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(absWorkDir); err == nil {
		absWorkDir = resolved
	}
	if err := os.MkdirAll(absWorkDir, 0o755); err != nil {
		return nil, err
	}
	EnsurePreloadRepos(ctx, cfg, execution, absWorkDir)
	name, err := EnsureContainer(ctx, cfg, ReuseKey(execution, absWorkDir), absWorkDir)
	if err != nil {
		return nil, err
	}

	execArgs := []string{"exec", "-i", "-w", absWorkDir, "-e", "HOME=/tmp"}
	for _, kv := range FilterContainerEnv(env) {
		execArgs = append(execArgs, "-e", kv)
	}
	if cfg.ProxySock != "" {
		execArgs = append(execArgs, "-e", "RELAY_PROXY_SOCK="+cfg.containerSock())
	}
	if tok := ExtractRunToken(execution); tok != "" {
		execArgs = append(execArgs, "-e", "RELAY_RUN_TOKEN="+tok)
	}
	execArgs = append(execArgs, name, binary)
	execArgs = append(execArgs, args...)
	return exec.CommandContext(ctx, cfg.dockerBin(), execArgs...), nil
}

// SweepOnce stops managed sandbox containers idle longer than idleStop and removes
// stopped containers idle longer than idleRemove.
func SweepOnce(ctx context.Context, cfg *Config, now time.Time) error {
	if !cfg.Enabled() {
		return nil
	}
	idleStop := 12 * time.Hour
	if cfg.IdleStop != "" {
		if d, err := time.ParseDuration(cfg.IdleStop); err == nil && d > 0 {
			idleStop = d
		}
	}
	idleRemove := 7 * 24 * time.Hour
	if cfg.IdleRemove != "" {
		if d, err := time.ParseDuration(cfg.IdleRemove); err == nil && d > 0 {
			idleRemove = d
		}
	}

	dockerBin := cfg.dockerBin()
	out, err := exec.CommandContext(ctx, dockerBin, "ps", "-a",
		"--filter", "label="+LabelManaged+"=true",
		"--format", "{{.Names}}\t{{.State}}\t{{.Label \""+LabelWorkDir+"\"}}",
	).Output()
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		name, state, workDir := parts[0], parts[1], parts[2]
		var lastActive time.Time
		if info, statErr := os.Stat(workDir); statErr == nil {
			lastActive = info.ModTime()
		} else {
			tsOut, tsErr := exec.CommandContext(ctx, dockerBin, "inspect", "-f", "{{.State.StartedAt}}", name).Output()
			if tsErr == nil {
				lastActive, _ = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(tsOut)))
			}
		}
		if lastActive.IsZero() {
			continue
		}
		idle := now.Sub(lastActive)
		if state == "running" && idle >= idleStop {
			_ = exec.CommandContext(ctx, dockerBin, "stop", "-t", "5", name).Run()
		} else if state != "running" && idle >= idleRemove {
			_ = exec.CommandContext(ctx, dockerBin, "rm", "-f", name).Run()
		}
	}
	return nil
}

// RunGC periodically sweeps idle managed sandbox containers until ctx is cancelled.
func RunGC(ctx context.Context, cfg *Config, interval time.Duration) {
	if !cfg.Enabled() {
		return
	}
	if interval <= 0 {
		interval = 30 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			_ = SweepOnce(ctx, cfg, now)
		}
	}
}

// ProbeStatus describes whether this node is ready to execute pool-mode
// sandboxed tasks (Docker daemon + task image + steer-proxy socket).
type ProbeStatus struct {
	SandboxMode string
	DockerReady bool
	ProxyReady  bool
	PoolReady   bool
	Reason      string
}

// Probe checks whether the configured Docker sandbox and steer-proxy socket
// are currently healthy. It uses short timeouts so heartbeats never stall.
func Probe(ctx context.Context, cfg *Config) ProbeStatus {
	if !cfg.Enabled() {
		return ProbeStatus{
			SandboxMode: "none",
			Reason:      "sandbox not configured",
		}
	}
	st := ProbeStatus{SandboxMode: strings.ToLower(strings.TrimSpace(cfg.Mode))}

	dockerCtx, cancelDocker := context.WithTimeout(ctx, 2*time.Second)
	defer cancelDocker()
	if err := exec.CommandContext(dockerCtx, cfg.dockerBin(), "info", "--format", "{{.ServerVersion}}").Run(); err != nil {
		st.Reason = "docker daemon unavailable"
	} else if err := exec.CommandContext(dockerCtx, cfg.dockerBin(), "image", "inspect", cfg.Image).Run(); err != nil {
		st.Reason = fmt.Sprintf("image %s missing", cfg.Image)
	} else {
		st.DockerReady = true
	}

	sock := strings.TrimSpace(cfg.ProxySock)
	if sock == "" {
		if st.Reason == "" {
			st.Reason = "proxy_sock not configured"
		}
	} else {
		conn, err := net.DialTimeout("unix", sock, 500*time.Millisecond)
		if err != nil {
			if st.Reason == "" {
				st.Reason = "sandbox proxy unreachable"
			}
		} else {
			_ = conn.Close()
			st.ProxyReady = true
		}
	}

	st.PoolReady = st.DockerReady && st.ProxyReady
	return st
}

// ResolveWorkDir returns a stable per-session directory when sandbox is enabled
// so multi-turn conversations reuse both the same container and the same mounted
// workspace directory (preserving preloaded repos and user files across turns).
func ResolveWorkDir(cfg *Config, execution relay.Execution, root string) string {
	if ShouldSandbox(cfg, execution) {
		if key := ReuseKey(execution, ""); key != "" && key != execution.RunID {
			return filepath.Join(root, ContainerName(key))
		}
	}
	return filepath.Join(root, execution.RunID)
}

// ParseTimeoutSeconds helper kept exported for tests.
func ParseTimeoutSeconds(v string, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		return n
	}
	return fallback
}
