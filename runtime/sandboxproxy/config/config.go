package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

type Config struct {
	SocketPath          string                `json:"socket_path"`
	DataDir             string                `json:"data_dir"`
	BytedCLIBin         string                `json:"bytedcli_bin"`
	GitBin              string                `json:"git_bin"`
	PermCacheSec        int                   `json:"perm_cache_sec"`
	HMACSecret          string                `json:"hmac_secret,omitempty"`
	ChallengeURL        string                `json:"challenge_url,omitempty"`
	VaultURL            string                `json:"vault_url,omitempty"`
	ChallengeTimeoutSec int                   `json:"challenge_timeout_sec,omitempty"`
	Tools               map[string]ToolConfig `json:"tools"`
	Repos               []RepoConfig          `json:"repos"`
	RunTokens           map[string]Principal  `json:"run_tokens,omitempty"`
}

type ToolAuthConfig struct {
	Provider    string   `json:"provider,omitempty"`     // vault key, defaults to tool name
	CheckCmd    []string `json:"check_cmd,omitempty"`    // args passed to ToolConfig.Bin to check auth status
	BeginCmd    []string `json:"begin_cmd,omitempty"`    // args passed to ToolConfig.Bin to initiate login and emit auth URL
	CompleteCmd []string `json:"complete_cmd,omitempty"` // optional args for 2-step non-blocking login (e.g. --complete)
	VaultDir    string   `json:"vault_dir,omitempty"`    // portable per-user credential dir synced with control-plane vault
	Title       string   `json:"title,omitempty"`        // Feishu card title
	Summary     string   `json:"summary,omitempty"`      // Feishu card description
}

type SSHPolicyConfig struct {
	Enabled              bool     `json:"enabled,omitempty"`
	RequireAuthTool      string   `json:"require_auth_tool,omitempty"`      // e.g. "bytedcli" — require initiator auth & resolve user identity for audit log
	AllowedJumpHosts     []string `json:"allowed_jump_hosts,omitempty"`     // optional jump host allowlist; empty allows any valid hostname/IP
	DefaultJumpUser      string   `json:"default_jump_user,omitempty"`      // rewrite container placeholder jump user (e.g. root/nobody/empty) to host SSH user
	RequireApprovalWrite bool     `json:"require_approval_write,omitempty"` // require initiator approval card for write commands and root logins
	AuditLogPath         string   `json:"audit_log_path,omitempty"`         // JSONL audit log path (defaults to <data_dir>/ssh-audit.jsonl)
}

type ToolConfig struct {
	Bin             string            `json:"bin"`
	Env             map[string]string `json:"env,omitempty"`
	UnsetEnv        []string          `json:"unset_env,omitempty"`
	RequireApproval []string          `json:"require_approval,omitempty"`
	TimeoutSec      int               `json:"timeout_sec,omitempty"`
	Auth            *ToolAuthConfig   `json:"auth,omitempty"`
	SharedFiles     map[string]string `json:"shared_files,omitempty"` // host src -> per-user dst symlinks (e.g. shared plugin-lock.json)
	SSHPolicy       *SSHPolicyConfig  `json:"ssh_policy,omitempty"`   // controlled SSH gateway with read/write classification and approval
}

type RepoConfig struct {
	Repo      string   `json:"repo"`       // e.g. "storage/bytestore"
	Branches  []string `json:"branches"`   // e.g. ["dev-v2.3.1", "release-v1.5.3-p9"]
	PoolSize  int      `json:"pool_size"`  // slots per branch, default 2
	RemoteURL string   `json:"remote_url"` // optional override, default https://code.byted.org/<repo>.git
}

type Principal struct {
	OpenID          string `json:"open_id"`
	Username        string `json:"username"`
	BytedCLIProfile string `json:"bytedcli_profile,omitempty"`
	LarkHome        string `json:"lark_home,omitempty"`
	KRB5CCName      string `json:"krb5ccname,omitempty"`
	AllowedTaskDir  string `json:"allowed_task_dir,omitempty"`
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.ApplyDefaults()
	return &cfg, nil
}

// ApplyDefaults fills empty paths, binaries, and environment fallbacks in-place
// so Config can be embedded directly inside relay-node's node.json.
func (cfg *Config) ApplyDefaults() {
	if cfg.DataDir == "" {
		home, _ := os.UserHomeDir()
		cfg.DataDir = filepath.Join(home, ".local", "share", "relay", "sandbox-proxy")
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join(cfg.DataDir, "run", "proxy.sock")
	}
	if cfg.GitBin == "" {
		cfg.GitBin = "/usr/bin/git"
	}
	if cfg.PermCacheSec <= 0 {
		cfg.PermCacheSec = 300
	}
	if cfg.HMACSecret == "" {
		cfg.HMACSecret = os.Getenv("RELAY_PROXY_HMAC_SECRET")
	}
	if cfg.ChallengeURL == "" {
		cfg.ChallengeURL = os.Getenv("RELAY_CHALLENGE_URL")
	}
	if cfg.VaultURL == "" {
		cfg.VaultURL = os.Getenv("RELAY_VAULT_URL")
	}
	if cfg.ChallengeTimeoutSec <= 0 {
		cfg.ChallengeTimeoutSec = 120
	}
	for i := range cfg.Repos {
		if cfg.Repos[i].PoolSize <= 0 {
			cfg.Repos[i].PoolSize = 2
		}
		if cfg.Repos[i].RemoteURL == "" {
			cfg.Repos[i].RemoteURL = fmt.Sprintf("https://code.byted.org/%s.git", cfg.Repos[i].Repo)
		}
	}
}
