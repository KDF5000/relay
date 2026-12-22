package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KDF5000/relay"
	"github.com/KDF5000/relay/binding"
	"github.com/KDF5000/relay/controlplane"
	"github.com/KDF5000/relay/node"
	runtimeagentcli "github.com/KDF5000/relay/runtime/agentcli"
	runtimeantigravity "github.com/KDF5000/relay/runtime/antigravity"
	runtimeclaude "github.com/KDF5000/relay/runtime/claude"
	runtimecodex "github.com/KDF5000/relay/runtime/codex"
	runtimecommand "github.com/KDF5000/relay/runtime/command"
	runtimeopencode "github.com/KDF5000/relay/runtime/opencode"
	runtimepi "github.com/KDF5000/relay/runtime/pi"
	runtimeqoder "github.com/KDF5000/relay/runtime/qoder"
	runtimesandbox "github.com/KDF5000/relay/runtime/sandbox"
	sandboxproxycfg "github.com/KDF5000/relay/runtime/sandboxproxy/config"
	sandboxproxy "github.com/KDF5000/relay/runtime/sandboxproxy/proxy"
	sandboxrepopool "github.com/KDF5000/relay/runtime/sandboxproxy/repopool"
	runtimetrae "github.com/KDF5000/relay/runtime/trae"
	"github.com/KDF5000/relay/transport/httpapi"
	"github.com/KDF5000/relay/workspace"
)

type config struct {
	Server         string                        `json:"server"`
	Token          string                        `json:"token,omitempty"`
	Node           controlplane.NodeRegistration `json:"node"`
	Runtimes       []runtimeConfig               `json:"runtimes"`
	Bindings       []bindingConfig               `json:"bindings"`
	WorkspaceRoot  string                        `json:"workspace_root,omitempty"`
	SkillCacheRoot string                        `json:"skill_cache_root,omitempty"`
	OutboxRoot     string                        `json:"outbox_root,omitempty"`
	OutboxMaxBytes int64                         `json:"outbox_max_bytes,omitempty"`
	Proxy          *sandboxproxycfg.Config       `json:"proxy,omitempty"`
}
type runtimeConfig struct {
	ID               string                      `json:"id,omitempty"`
	Kind             string                      `json:"kind"`
	Provider         string                      `json:"provider"`
	Protocol         string                      `json:"protocol,omitempty"`
	Version          string                      `json:"version"`
	Command          string                      `json:"command"`
	ToolDir          string                      `json:"tool_dir,omitempty"`
	PassEnv          []string                    `json:"pass_env,omitempty"`
	Args             []string                    `json:"args,omitempty"`
	Env              map[string]string           `json:"env,omitempty"`
	InheritEnv       bool                        `json:"inherit_env"`
	Model            string                      `json:"model,omitempty"`
	Models           []string                    `json:"models,omitempty"`
	Profile          string                      `json:"profile,omitempty"`
	ReasoningEffort  string                      `json:"reasoning_effort,omitempty"`
	ServiceTier      string                      `json:"service_tier,omitempty"`
	WorkRoot         string                      `json:"work_root,omitempty"`
	Ephemeral        bool                        `json:"ephemeral,omitempty"`
	AllowedTools     []string                    `json:"allowed_tools,omitempty"`
	DisallowedTools  []string                    `json:"disallowed_tools,omitempty"`
	ShellToolTimeout string                      `json:"shell_tool_timeout,omitempty"`
	IgnoreUserConfig bool                        `json:"ignore_user_config,omitempty"`
	IgnoreRules      bool                        `json:"ignore_rules,omitempty"`
	Sandbox          *runtimesandbox.Config      `json:"sandbox,omitempty"`
	DetectedModels   []controlplane.RuntimeModel `json:"-"`
	DetectedAt       *time.Time                  `json:"-"`
	LastModelProbe   time.Time                   `json:"-"`
	DetectedDefault  string                      `json:"-"`
}
type bindingConfig struct {
	Name       string            `json:"name"`
	Version    string            `json:"version"`
	Kind       string            `json:"kind"`
	Command    string            `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	Endpoint   string            `json:"endpoint,omitempty"`
	TokenEnv   string            `json:"token_env,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	InheritEnv bool              `json:"inherit_env"`
}

func main() {
	configPath := flag.String("config", "relay-node.json", "node configuration file")
	poll := flag.Duration("poll", time.Second, "queue polling interval")
	heartbeat := flag.Duration("heartbeat", 5*time.Second, "node heartbeat interval")
	drainTimeout := flag.Duration("drain-timeout", 30*time.Second, "maximum graceful shutdown drain time")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(relay.VersionLine("relay-node"))
		return
	}
	if *poll <= 0 || *heartbeat <= 0 || *drainTimeout <= 0 {
		log.Fatal("poll, heartbeat, and drain intervals must be positive")
	}
	data, err := os.ReadFile(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatal(err)
	}
	cfg.Node.Version = relay.Version
	cfg.Node.ProtocolVersion = relay.ProtocolVersion
	registry := binding.NewRegistry()
	for _, item := range cfg.Bindings {
		var provider relay.CapabilityProvider
		if item.Kind == "exec" {
			provider = binding.ExecProvider{Config: binding.Exec{Command: item.Command, Args: item.Args, Env: item.Env, InheritEnv: item.InheritEnv}}
		} else if item.Kind == "http" {
			provider = binding.HTTPProvider{Endpoint: item.Endpoint, Token: os.Getenv(item.TokenEnv)}
		} else {
			log.Fatalf("unsupported binding kind %q", item.Kind)
		}
		if err := registry.Register(binding.Descriptor{Name: item.Name, Version: item.Version, Kind: item.Kind}, provider); err != nil {
			log.Fatal(err)
		}
	}
	hasSandbox := false
	firstProxySock := ""
	for index := range cfg.Runtimes {
		if sb := cfg.Runtimes[index].Sandbox; sb.Enabled() {
			hasSandbox = true
			if firstProxySock == "" && strings.TrimSpace(sb.ProxySock) != "" {
				firstProxySock = strings.TrimSpace(sb.ProxySock)
			}
		}
	}
	if cfg.Proxy != nil || hasSandbox {
		if cfg.Proxy == nil {
			cfg.Proxy = &sandboxproxycfg.Config{SocketPath: firstProxySock}
		} else if cfg.Proxy.SocketPath == "" && firstProxySock != "" {
			cfg.Proxy.SocketPath = firstProxySock
		}
		cfg.Proxy.ApplyDefaults()
		for index := range cfg.Runtimes {
			if sb := cfg.Runtimes[index].Sandbox; sb.Enabled() && strings.TrimSpace(sb.ProxySock) == "" {
				sb.ProxySock = cfg.Proxy.SocketPath
			}
		}
	}
	if hasSandbox {
		skillRoot := strings.TrimSpace(cfg.SkillCacheRoot)
		if skillRoot == "" {
			if defaultRoot, err := relay.DefaultSkillCacheRoot(); err == nil {
				skillRoot = defaultRoot
			}
		}
		if skillRoot != "" {
			if absRoot, err := filepath.Abs(skillRoot); err == nil {
				skillRoot = absRoot
			}
			_ = os.MkdirAll(skillRoot, 0o755)
			realRoot := skillRoot
			if resolved, err := filepath.EvalSymlinks(skillRoot); err == nil && resolved != "" {
				realRoot = resolved
			}
			for index := range cfg.Runtimes {
				sb := cfg.Runtimes[index].Sandbox
				if !sb.Enabled() {
					continue
				}
				appendUniqueMount(sb, realRoot+":"+skillRoot+":ro")
				if realRoot != skillRoot {
					appendUniqueMount(sb, realRoot+":"+realRoot+":ro")
				}
			}
		}
	}

	executors := node.ExecutorMap{}
	cfg.Node.Runtimes = nil
	for index := range cfg.Runtimes {
		item := &cfg.Runtimes[index]
		if item.ID == "" {
			item.ID = controlplane.RuntimeInstanceID(cfg.Node.ID, item.Provider)
		}
		if item.Kind == "codex" || (item.Kind == "" && item.Provider == "codex") {
			if item.Command == "" {
				item.Command = "codex"
			}
			if item.Version == "" {
				detected, probeErr := runtimecodex.ProbeVersion(context.Background(), item.Command)
				if probeErr == nil {
					item.Version = detected
				}
			}
			discoverRuntimeModels(item, "codex")
			executors[item.Provider] = runtimecodex.Executor{Config: compatibleConfig(*item)}
		} else if isTrae(*item) {
			if item.Command == "" {
				item.Command = runtimetrae.ResolveBinary("")
			}
			if item.Version == "" {
				if detected, probeErr := runtimetrae.ProbeVersion(context.Background(), item.Command); probeErr == nil {
					item.Version = detected
				}
			}
			discoverRuntimeModels(item, "trae")
			executors[item.Provider] = runtimetrae.Executor{Config: compatibleConfig(*item)}
		} else if isClaude(*item) {
			if item.Command == "" {
				item.Command = "claude"
			}
			if item.Version == "" {
				if detected, probeErr := runtimeclaude.ProbeVersion(context.Background(), item.Command); probeErr == nil {
					item.Version = detected
				}
			}
			discoverRuntimeModels(item, "claude")
			executors[item.Provider] = runtimeclaude.Executor{Config: agentConfig(*item)}
		} else if isPi(*item) {
			if item.Command == "" {
				item.Command = "pi"
			}
			if item.Version == "" {
				if detected, probeErr := runtimepi.ProbeVersion(context.Background(), item.Command); probeErr == nil {
					item.Version = detected
				}
			}
			discoverRuntimeModels(item, "pi")
			executors[item.Provider] = runtimepi.Executor{Config: agentConfig(*item)}
		} else if isOpenCode(*item) {
			if item.Command == "" {
				item.Command = "opencode"
			}
			if item.Version == "" {
				if detected, probeErr := runtimeopencode.ProbeVersion(context.Background(), item.Command); probeErr == nil {
					item.Version = detected
				}
			}
			discoverRuntimeModels(item, "opencode")
			executors[item.Provider] = runtimeopencode.Executor{Config: agentConfig(*item)}
		} else if isAntigravity(*item) {
			if item.Command == "" {
				item.Command = runtimeantigravity.ResolveBinary("")
			}
			if item.Version == "" {
				if detected, probeErr := runtimeantigravity.ProbeVersion(context.Background(), item.Command); probeErr == nil {
					item.Version = detected
				}
			}
			discoverRuntimeModels(item, "antigravity")
			executors[item.Provider] = runtimeantigravity.Executor{Config: antigravityConfig(*item)}
		} else if variant, ok := qoderVariant(*item); ok {
			if item.Command == "" {
				item.Command = runtimeqoder.ResolveBinary(variant, "")
			}
			if item.Version == "" {
				if detected, probeErr := runtimeqoder.ProbeVersion(context.Background(), item.Command); probeErr == nil {
					item.Version = detected
				}
			}
			discoverRuntimeModels(item, variant.Provider)
			executors[item.Provider] = runtimeqoder.Executor{Config: agentConfig(*item), Variant: variant}
		} else {
			executors[item.Provider] = runtimecommand.Executor{Command: item.Command, Args: item.Args, Env: item.Env, InheritEnv: item.InheritEnv, Sandbox: item.Sandbox}
		}
		cfg.Node.Runtimes = append(cfg.Node.Runtimes, probeRuntime(*item))
	}
	token := cfg.Token
	if token == "" {
		token = os.Getenv("RELAY_NODE_TOKEN")
	}
	client := httpapi.NewAuthenticatedClient(cfg.Server, token)
	if cfg.OutboxRoot == "" {
		root, err := os.UserConfigDir()
		if err != nil {
			log.Fatal(err)
		}
		cfg.OutboxRoot = filepath.Join(root, "relay", "outbox")
	}
	scope := sha256.Sum256([]byte(cfg.Server + "\x00" + cfg.Node.ID))
	cfg.OutboxRoot = filepath.Join(cfg.OutboxRoot, fmt.Sprintf("%x", scope[:16]))
	outbox, err := node.OpenOutbox(cfg.OutboxRoot, cfg.OutboxMaxBytes)
	if err != nil {
		log.Fatal(err)
	}
	defer outbox.Close()
	executionCtx, cancelExecutions := context.WithCancel(context.Background())
	defer cancelExecutions()

	if cfg.Proxy != nil {
		proxyPool := sandboxrepopool.NewManager(cfg.Proxy)
		proxySrv := sandboxproxy.NewServer(cfg.Proxy, proxyPool)
		sockPath := cfg.Proxy.SocketPath
		go func() {
			log.Printf("Embedded sandbox proxy listening on unix://%s", sockPath)
			if err := proxySrv.ServeUnix(executionCtx, sockPath); err != nil && executionCtx.Err() == nil {
				log.Printf("embedded sandbox proxy exited: %v", err)
			}
		}()
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if _, statErr := os.Stat(sockPath); statErr == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	baseLabels := make(map[string]string, len(cfg.Node.Labels))
	for k, v := range cfg.Node.Labels {
		baseLabels[k] = v
	}
	cfg.Node.Labels = mergeSandboxLabels(executionCtx, baseLabels, cfg.Runtimes)

	worker := &node.Worker{SkillCacheRoot: cfg.SkillCacheRoot, Registration: cfg.Node, ControlPlane: client, Bindings: registry, Executors: executors, Workspaces: &workspace.Manager{Root: cfg.WorkspaceRoot}}
	worker.SetCapacity(cfg.Node.Capacity)
	worker.Outbox = outbox
	claimCtx, stopClaims := context.WithCancel(context.Background())
	registered, err := worker.Register(executionCtx)
	if err != nil {
		log.Fatal(err)
	}
	if registered.DesiredCapacity > 0 {
		worker.SetCapacity(registered.DesiredCapacity)
	}
	if worker.Registration.Capacity != worker.Capacity() {
		worker.Registration.Capacity = worker.Capacity()
		if _, err := worker.Register(executionCtx); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("Relay node %s registered", cfg.Node.ID)
	if err := outbox.Recover(executionCtx, client, func(message string) { log.Print(message) }); err != nil {
		log.Fatalf("outbox recovery failed; pending events retained: %v", err)
	}
	for index := range cfg.Runtimes {
		if sb := cfg.Runtimes[index].Sandbox; sb.Enabled() {
			go runtimesandbox.RunGC(executionCtx, sb, 30*time.Minute)
			break
		}
	}
	// Model probes can wait on provider APIs. Publish immutable snapshots in a
	// separate loop so discovery never delays registration heartbeats.
	var modelConfigs atomic.Pointer[[]runtimeConfig]
	modelConfigs.Store(&cfg.Runtimes)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-executionCtx.Done():
				return
			case <-ticker.C:
				next := append([]runtimeConfig(nil), (*modelConfigs.Load())...)
				for index := range next {
					if executionCtx.Err() != nil {
						return
					}
					refreshModelCatalog(&next[index])
				}
				modelConfigs.Store(&next)
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(*heartbeat)
		defer ticker.Stop()
		lastSandboxProbe := time.Now()
		for {
			select {
			case <-executionCtx.Done():
				return
			case <-ticker.C:
				cfg.Node.Runtimes = nil
				runtimesSnapshot := *modelConfigs.Load()
				for _, item := range runtimesSnapshot {
					cfg.Node.Runtimes = append(cfg.Node.Runtimes, probeRuntime(item))
				}
				if time.Since(lastSandboxProbe) >= 15*time.Second {
					cfg.Node.Labels = mergeSandboxLabels(executionCtx, baseLabels, runtimesSnapshot)
					worker.Registration.Labels = cfg.Node.Labels
					lastSandboxProbe = time.Now()
				}
				worker.Registration.Runtimes = cfg.Node.Runtimes
				worker.Registration.Capacity = worker.Capacity()
				registered, err := worker.Register(executionCtx)
				if err != nil && executionCtx.Err() == nil {
					log.Printf("heartbeat failed: %v", err)
				} else if err == nil && registered.DesiredCapacity > 0 {
					worker.SetCapacity(registered.DesiredCapacity)
					if worker.Registration.Capacity != worker.Capacity() {
						worker.Registration.Capacity = worker.Capacity()
						if _, err := worker.Register(executionCtx); err != nil && executionCtx.Err() == nil {
							log.Printf("capacity acknowledgement failed: %v", err)
						}
					}
				}
			}
		}
	}()
	poolDone := make(chan struct{})
	go func() {
		worker.RunPool(claimCtx, executionCtx, *poll, func(err error) {
			if !errors.Is(err, controlplane.ErrNoAssignment) {
				log.Printf("run failed: %v", err)
			}
		})
		close(poolDone)
	}()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	<-signals
	log.Printf("Relay node %s draining", cfg.Node.ID)
	stopClaims()
	timer := time.NewTimer(*drainTimeout)
	select {
	case <-poolDone:
		timer.Stop()
	case <-timer.C:
		log.Printf("drain timeout reached; terminating active runtimes")
		cancelExecutions()
		<-poolDone
	case <-signals:
		timer.Stop()
		log.Printf("second shutdown signal received; terminating active runtimes")
		cancelExecutions()
		<-poolDone
	}
	cancelExecutions()
}

func probeRuntime(item runtimeConfig) controlplane.Runtime {
	now := time.Now().UTC()
	defaultModel := item.Model
	if defaultModel == "" {
		defaultModel = item.DetectedDefault
	}
	result := controlplane.Runtime{SupportsReasoningEffort: item.Kind == "codex" || (item.Kind == "" && item.Provider == "codex") || isTrae(item) || isAntigravity(item), ID: item.ID, Provider: item.Provider, Version: item.Version, State: "healthy", DefaultModel: defaultModel, Models: append([]string(nil), item.Models...), ModelCatalog: append([]controlplane.RuntimeModel(nil), item.DetectedModels...), CheckedAt: &now}
	if item.DetectedAt != nil {
		result.ModelCatalogCheckedAt = item.DetectedAt
	}
	for _, model := range item.DetectedModels {
		if !contains(result.Models, model.ID) {
			result.Models = append(result.Models, model.ID)
		}
	}
	for _, model := range item.Models {
		if !catalogContains(result.ModelCatalog, model) {
			result.ModelCatalog = append(result.ModelCatalog, controlplane.RuntimeModel{ID: model, DisplayName: model, Default: model == defaultModel})
		}
	}
	if item.Kind == "codex" || (item.Kind == "" && item.Provider == "codex") {
		command := item.Command
		if command == "" {
			command = "codex"
		}
		version, err := runtimecodex.ProbeVersion(context.Background(), command)
		if err != nil {
			result.State = "unhealthy"
			result.Message = err.Error()
		} else {
			result.Version = version
		}
		return result
	}
	if isTrae(item) {
		command := runtimetrae.ResolveBinary(item.Command)
		version, err := runtimetrae.ProbeVersion(context.Background(), command)
		if err != nil {
			result.State = "unhealthy"
			result.Message = err.Error()
		} else {
			result.Version = version
		}
		return result
	}
	if isClaude(item) {
		command := item.Command
		if command == "" {
			command = "claude"
		}
		version, err := runtimeclaude.ProbeVersion(context.Background(), command)
		if err != nil {
			result.State = "unhealthy"
			result.Message = err.Error()
		} else {
			result.Version = version
		}
		return result
	}
	if isPi(item) {
		command := item.Command
		if command == "" {
			command = "pi"
		}
		version, err := runtimepi.ProbeVersion(context.Background(), command)
		if err != nil {
			result.State = "unhealthy"
			result.Message = err.Error()
		} else {
			result.Version = version
		}
		return result
	}
	if isOpenCode(item) {
		version, err := runtimeopencode.ProbeVersion(context.Background(), item.Command)
		if err != nil {
			result.State = "unhealthy"
			result.Message = err.Error()
		} else {
			result.Version = version
		}
		return result
	}
	if isAntigravity(item) {
		version, err := runtimeantigravity.ProbeVersion(context.Background(), item.Command)
		if err != nil {
			result.State = "unhealthy"
			result.Message = err.Error()
		} else {
			result.Version = version
		}
		return result
	}
	if variant, ok := qoderVariant(item); ok {
		version, err := runtimeqoder.ProbeVersion(context.Background(), runtimeqoder.ResolveBinary(variant, item.Command))
		if err != nil {
			result.State = "unhealthy"
			result.Message = err.Error()
		} else {
			result.Version = version
		}
		return result
	}
	if _, err := exec.LookPath(item.Command); err != nil {
		result.State = "unhealthy"
		result.Message = err.Error()
	}
	return result
}

func refreshModelCatalog(item *runtimeConfig) {
	if time.Since(item.LastModelProbe) < time.Minute {
		return
	}
	if isAntigravity(*item) {
		discoverRuntimeModels(item, "antigravity")
	} else if isTrae(*item) {
		discoverRuntimeModels(item, "trae")
	} else if isClaude(*item) {
		discoverRuntimeModels(item, "claude")
	} else if item.Kind == "codex" || (item.Kind == "" && item.Provider == "codex") {
		discoverRuntimeModels(item, "codex")
	}
}

func discoverRuntimeModels(item *runtimeConfig, kind string) {
	item.LastModelProbe = time.Now().UTC()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var (
		models []runtimecodex.ModelInfo
		err    error
	)
	if kind == "antigravity" {
		models, err = runtimeantigravity.ProbeModels(ctx, antigravityConfig(*item))
	} else if kind == "claude" {
		models, err = runtimeclaude.ProbeModels(ctx, agentConfig(*item))
	} else if kind == "opencode" {
		models, err = runtimeopencode.ProbeModels(ctx, agentConfig(*item))
	} else if kind == "qoder" {
		models, err = runtimeqoder.ProbeModels(ctx, agentConfig(*item), runtimeqoder.Qoder)
	} else if kind == "qwenwork" {
		models, err = runtimeqoder.ProbeModels(ctx, agentConfig(*item), runtimeqoder.QwenWork)
	} else if kind == "pi" {
		models, err = runtimepi.ProbeModels(ctx, agentConfig(*item))
	} else if kind == "trae" {
		models, err = runtimetrae.ProbeModels(ctx, compatibleConfig(*item))
	} else {
		models, err = runtimecodex.ProbeModels(ctx, compatibleConfig(*item), runtimecodex.ForkOptions{Name: "codex", DefaultBinary: "codex"})
	}
	if err != nil {
		log.Printf("Relay %s model discovery unavailable: %v", item.Provider, err)
		return
	}
	now := time.Now().UTC()
	item.DetectedAt = &now
	item.DetectedModels = nil
	item.DetectedDefault = ""
	for _, model := range models {
		options := make([]controlplane.ReasoningEffortOption, 0, len(model.SupportedReasoningEfforts))
		for _, option := range model.SupportedReasoningEfforts {
			options = append(options, controlplane.ReasoningEffortOption{Effort: option.Effort, Description: option.Description})
		}
		item.DetectedModels = append(item.DetectedModels, controlplane.RuntimeModel{ID: model.ID, DisplayName: model.DisplayName, Description: model.Description, Default: model.Default, SupportedReasoningEfforts: options, DefaultReasoningEffort: model.DefaultReasoningEffort, LoadPercent: model.LoadPercent})
		if model.Default {
			item.DetectedDefault = model.ID
		}
	}
}

func contains(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func catalogContains(values []controlplane.RuntimeModel, expected string) bool {
	for _, value := range values {
		if value.ID == expected {
			return true
		}
	}
	return false
}

func isTrae(item runtimeConfig) bool {
	return item.Kind == "trae" || item.Kind == "traex" || item.Kind == "trae-cli" || (item.Kind == "" && (item.Provider == "trae" || item.Provider == "traex"))
}

func isClaude(item runtimeConfig) bool {
	return item.Kind == "claude" || item.Kind == "claude-code" || (item.Kind == "" && item.Provider == "claude")
}

func isPi(item runtimeConfig) bool {
	return item.Kind == "pi" || item.Kind == "pi-coding-agent" || (item.Kind == "" && item.Provider == "pi")
}

func isOpenCode(item runtimeConfig) bool {
	return item.Kind == "opencode" || (item.Kind == "" && item.Provider == "opencode")
}

// qoderVariant selects the Qoder CLI distribution. 千问办公 (QwenWork) ships the
// same engine as qoderclicn with a separate account and configuration root.
func qoderVariant(item runtimeConfig) (runtimeqoder.Variant, bool) {
	switch {
	case item.Kind == "qoder" || item.Kind == "qodercli" || (item.Kind == "" && item.Provider == "qoder"):
		return runtimeqoder.Qoder, true
	case item.Kind == "qwenwork" || item.Kind == "qoderclicn" || (item.Kind == "" && item.Provider == "qwenwork"):
		return runtimeqoder.QwenWork, true
	}
	return runtimeqoder.Variant{}, false
}

func compatibleConfig(item runtimeConfig) runtimecodex.Config {
	return runtimecodex.Config{Binary: item.Command, Protocol: item.Protocol, ToolDir: item.ToolDir, PassEnv: item.PassEnv, Env: item.Env, Model: item.Model, Profile: item.Profile, ReasoningEffort: item.ReasoningEffort, ServiceTier: item.ServiceTier, WorkRoot: item.WorkRoot, Ephemeral: item.Ephemeral, AllowedTools: item.AllowedTools, DisallowedTools: item.DisallowedTools, ShellToolTimeout: item.ShellToolTimeout, IgnoreUserConfig: item.IgnoreUserConfig, IgnoreRules: item.IgnoreRules, ExtraArgs: item.Args, Sandbox: item.Sandbox}
}

func agentConfig(item runtimeConfig) runtimeagentcli.Config {
	return runtimeagentcli.Config{Binary: item.Command, ToolDir: item.ToolDir, PassEnv: item.PassEnv, Env: item.Env, Model: item.Model, WorkRoot: item.WorkRoot, Ephemeral: item.Ephemeral, AllowedTools: item.AllowedTools, DisallowedTools: item.DisallowedTools, ExtraArgs: item.Args, Sandbox: item.Sandbox}
}

func isAntigravity(item runtimeConfig) bool {
	return item.Kind == "antigravity" || item.Kind == "agy" || (item.Kind == "" && (item.Provider == "antigravity" || item.Provider == "agy"))
}

func antigravityConfig(item runtimeConfig) runtimeantigravity.Config {
	return runtimeantigravity.Config{Config: agentConfig(item), ReasoningEffort: item.ReasoningEffort, Protocol: item.Protocol}
}

func appendUniqueMount(sb *runtimesandbox.Config, mount string) {
	if sb == nil || mount == "" {
		return
	}
	for _, existing := range sb.ExtraMounts {
		if existing == mount {
			return
		}
	}
	sb.ExtraMounts = append(sb.ExtraMounts, mount)
}

func mergeSandboxLabels(ctx context.Context, base map[string]string, runtimes []runtimeConfig) map[string]string {
	out := make(map[string]string, len(base)+6)
	for k, v := range base {
		out[k] = v
	}
	var primary *runtimesandbox.Config
	var providers []string
	for _, rt := range runtimes {
		if rt.Sandbox.Enabled() {
			if primary == nil {
				primary = rt.Sandbox
			}
			providers = append(providers, rt.Provider)
		}
	}
	st := runtimesandbox.Probe(ctx, primary)
	out["sandbox_mode"] = st.SandboxMode
	if st.PoolReady {
		out["pool_ready"] = "true"
	} else {
		out["pool_ready"] = "false"
	}
	if st.DockerReady {
		out["sandbox_docker_ready"] = "true"
	} else {
		out["sandbox_docker_ready"] = "false"
	}
	if st.ProxyReady {
		out["sandbox_proxy_ready"] = "true"
	} else {
		out["sandbox_proxy_ready"] = "false"
	}
	if st.Reason != "" {
		out["sandbox_reason"] = st.Reason
	} else {
		delete(out, "sandbox_reason")
	}
	if len(providers) > 0 {
		out["sandbox_providers"] = strings.Join(providers, ",")
	} else {
		delete(out, "sandbox_providers")
	}
	return out
}
