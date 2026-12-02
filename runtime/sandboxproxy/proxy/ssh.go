package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
)

type sshIdentity struct {
	Username   string
	EmployeeID string
	ExpiresAt  time.Time
}

type sshParsedInvocation struct {
	SanitizedArgs  []string
	JumpHost       string
	JumpUser       string
	EffectiveHost  string
	EffectiveUser  string
	EffectiveCmd   string
	TwoHop         bool
	InteractiveReq bool
}

type sshAuditRecord struct {
	Timestamp      string `json:"ts"`
	OpenID         string `json:"open_id"`
	Username       string `json:"username,omitempty"`
	EmployeeID     string `json:"employee_id,omitempty"`
	JumpHost       string `json:"jump_host,omitempty"`
	TargetHost     string `json:"target_host"`
	TargetUser     string `json:"target_user,omitempty"`
	Classification string `json:"classification"`
	ApprovalStatus string `json:"approval_status,omitempty"`
	Command        string `json:"command"`
	ExitCode       int    `json:"exit_code"`
	DurationMS     int64  `json:"duration_ms"`
	Error          string `json:"error,omitempty"`
}

var allowedSSHFlagsNoArg = map[string]bool{
	"-K": true,
	"-T": true,
	"-t": true,
	"-n": true,
	"-4": true,
	"-6": true,
	"-q": true,
}

var allowedSSHFlagsWithArg = map[string]bool{
	"-p": true,
	"-l": true,
	"-J": true,
	"-o": true,
}

var allowedSSHOptions = map[string]bool{
	"batchmode":                 true,
	"connecttimeout":            true,
	"stricthostkeychecking":     true,
	"serveraliveinterval":       true,
	"serveralivecountmax":       true,
	"gssapiauthentication":      true,
	"gssapidelegatecredentials": true,
	"loglevel":                  true,
	"connectionattempts":        true,
	"forwardagent":              true,
	"userknownhostsfile":        true,
}

var readOnlyCommandAllowlist = map[string]bool{
	"hostname": true, "date": true, "uptime": true, "uname": true, "whoami": true, "id": true,
	"pwd": true, "env": true, "printenv": true, "arch": true, "nproc": true,
	"ps": true, "pgrep": true, "top": true, "pidstat": true, "vmstat": true, "iostat": true,
	"mpstat": true, "sar": true, "free": true, "df": true, "du": true, "lsblk": true,
	"mount": true, "ss": true, "netstat": true, "lsof": true, "ip": true, "ifconfig": true,
	"route": true, "arp": true, "sysctl": true,
	"ls": true, "stat": true, "readlink": true, "realpath": true, "file": true,
	"strings": true, "md5sum": true, "sha256sum": true, "cksum": true, "wc": true, "lsattr": true,
	"cat": true, "head": true, "tail": true, "grep": true, "egrep": true, "fgrep": true,
	"rg": true, "zgrep": true, "zcat": true, "less": true, "more": true,
	"sort": true, "uniq": true, "cut": true, "tr": true, "jq": true, "column": true, "nl": true,
	"awk": true, "sed": true, "find": true, "journalctl": true, "dmesg": true,
	"getent": true, "dig": true, "nslookup": true, "host": true, "ping": true,
	"git": true, "echo": true, "printf": true, "true": true, "false": true, "test": true, "[": true,
	"which": true, "command": true, "type": true, "systemctl": true, "supervisorctl": true,
}

var readOnlyGitSubcommands = map[string]bool{
	"status": true, "log": true, "show": true, "rev-parse": true, "diff": true,
	"branch": true, "describe": true, "tag": true,
}

var readOnlySystemctlSubcommands = map[string]bool{
	"status": true, "is-active": true, "is-enabled": true, "is-failed": true,
	"show": true, "cat": true, "list-units": true, "list-unit-files": true,
}

func (s *Server) handleSSHExec(w http.ResponseWriter, r *http.Request, principal config.Principal, req ExecRequest, tcfg config.ToolConfig) {
	policy := tcfg.SSHPolicy
	runToken := r.Header.Get("X-Relay-Run-Token")
	started := time.Now()

	audit := sshAuditRecord{
		Timestamp: started.UTC().Format(time.RFC3339),
		OpenID:    principal.OpenID,
		Username:  principal.Username,
	}
	defer func() {
		audit.DurationMS = time.Since(started).Milliseconds()
		s.writeSSHAudit(policy, audit)
	}()

	// 1. Require initiator authentication (fail-closed) and resolve real employee identity.
	authTool := strings.TrimSpace(policy.RequireAuthTool)
	if authTool == "" {
		authTool = "bytedcli"
	}
	if atcfg, ok := s.cfg.Tools[authTool]; ok && atcfg.Auth != nil {
		if err := s.ensureToolAuth(r.Context(), runToken, principal, authTool, atcfg); err != nil {
			audit.Classification = "denied"
			audit.Error = err.Error()
			audit.ExitCode = 126
			writeJSON(w, http.StatusForbidden, ExecResponse{
				Error:     fmt.Sprintf("ssh requires initiator authentication (%s): %v", authTool, err),
				Initiator: principal.OpenID,
				ExitCode:  126,
			})
			return
		}
		if id, err := s.resolveSSHInitiatorIdentity(r.Context(), principal, atcfg); err == nil {
			if id.Username != "" {
				audit.Username = id.Username
			}
			audit.EmployeeID = id.EmployeeID
		}
	}

	// 2. Parse & sanitize SSH arguments (blocks ProxyCommand/LocalCommand/-F/-i/port-forwarding).
	parsed, err := parseAndSanitizeSSHArgs(req.Args, policy)
	if err != nil {
		audit.Classification = "blocked"
		audit.Error = err.Error()
		audit.ExitCode = 126
		writeJSON(w, http.StatusForbidden, ExecResponse{
			Error:     fmt.Sprintf("ssh policy rejected arguments: %v", err),
			Initiator: principal.OpenID,
			ExitCode:  126,
		})
		return
	}
	audit.JumpHost = parsed.JumpHost
	audit.TargetHost = parsed.EffectiveHost
	audit.TargetUser = parsed.EffectiveUser
	audit.Command = parsed.EffectiveCmd

	if parsed.InteractiveReq {
		audit.Classification = "blocked"
		audit.Error = "interactive ssh shell without remote command is not allowed"
		audit.ExitCode = 126
		writeJSON(w, http.StatusForbidden, ExecResponse{
			Error:     audit.Error,
			Initiator: principal.OpenID,
			ExitCode:  126,
		})
		return
	}

	// 3. Classify remote command (read_only vs write/high-risk vs blocked).
	classification, reason := classifySSHCommand(parsed.EffectiveUser, parsed.EffectiveCmd)
	audit.Classification = classification
	if classification == "blocked" {
		audit.Error = reason
		audit.ExitCode = 126
		writeJSON(w, http.StatusForbidden, ExecResponse{
			Error:     fmt.Sprintf("ssh command blocked by safety policy: %s", reason),
			Initiator: principal.OpenID,
			ExitCode:  126,
		})
		return
	}

	// 4. Write operations or root logins require initiator approval via Feishu card.
	if classification != "read_only" && policy.RequireApprovalWrite {
		if strings.TrimSpace(s.cfg.ChallengeURL) == "" {
			audit.ApprovalStatus = "unavailable"
			audit.Error = "write ssh command requires approval card but challenge_url is not configured"
			audit.ExitCode = 126
			writeJSON(w, http.StatusForbidden, ExecResponse{
				Error:            audit.Error,
				ApprovalRequired: true,
				Initiator:        principal.OpenID,
				ExitCode:         126,
			})
			return
		}
		targetDesc := parsed.EffectiveHost
		if parsed.EffectiveUser != "" {
			targetDesc = parsed.EffectiveUser + "@" + parsed.EffectiveHost
		}
		summary := fmt.Sprintf("目标主机：%s\n原因：%s\n命令：%s", targetDesc, reason, parsed.EffectiveCmd)
		ch, err := s.requestChallenge(r.Context(), runToken, AuthChallengeRequest{
			Kind:     "approval",
			Provider: "ssh",
			Title:    "线上主机操作审批",
			Summary:  summary,
		})
		if err != nil {
			audit.ApprovalStatus = "error"
			audit.Error = err.Error()
			audit.ExitCode = 126
			writeJSON(w, http.StatusForbidden, ExecResponse{
				Error:            fmt.Sprintf("ssh approval challenge failed: %v", err),
				ApprovalRequired: true,
				Initiator:        principal.OpenID,
				ExitCode:         126,
			})
			return
		}
		audit.ApprovalStatus = ch.Status
		if ch.Status != "approved" {
			denyReason := ch.Reason
			if denyReason == "" {
				denyReason = ch.Status
			}
			audit.Error = "not approved: " + denyReason
			audit.ExitCode = 126
			writeJSON(w, http.StatusForbidden, ExecResponse{
				Error:            fmt.Sprintf("ssh action on %s not approved (%s)", targetDesc, denyReason),
				ApprovalRequired: true,
				Initiator:        principal.OpenID,
				ExitCode:         126,
			})
			return
		}
	}

	// 5. Execute sanitized SSH command on host with bounded timeout.
	timeout := time.Duration(tcfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	execCtx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, tcfg.Bin, parsed.SanitizedArgs...)
	if req.Stdin != "" {
		cmd.Stdin = strings.NewReader(req.Stdin)
	}
	cmd.Env = buildEnv(os.Environ(), tcfg.UnsetEnv, tcfg.Env, principal)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	exitCode := 0
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
		audit.Error = runErr.Error()
	}
	audit.ExitCode = exitCode

	writeJSON(w, http.StatusOK, ExecResponse{
		OK:        exitCode == 0,
		ExitCode:  exitCode,
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		Initiator: principal.OpenID,
	})
}

func (s *Server) resolveSSHInitiatorIdentity(ctx context.Context, p config.Principal, bytedCfg config.ToolConfig) (sshIdentity, error) {
	if p.OpenID == "" {
		return sshIdentity{}, errors.New("missing open_id")
	}
	now := time.Now()
	s.idMu.Lock()
	if s.idCache != nil {
		if cached, ok := s.idCache[p.OpenID]; ok && now.Before(cached.ExpiresAt) {
			s.idMu.Unlock()
			return cached, nil
		}
	}
	s.idMu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, bytedCfg.Bin, "--json", "auth", "userinfo")
	cmd.Env = buildEnv(os.Environ(), bytedCfg.UnsetEnv, bytedCfg.Env, p)
	out, err := cmd.Output()
	if err != nil {
		return sshIdentity{}, err
	}
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			Username   string `json:"username"`
			EmployeeID string `json:"employee_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil || resp.Status != "success" {
		return sshIdentity{}, errors.New("userinfo failed")
	}
	id := sshIdentity{
		Username:   strings.TrimSpace(resp.Data.Username),
		EmployeeID: strings.TrimSpace(resp.Data.EmployeeID),
		ExpiresAt:  now.Add(10 * time.Minute),
	}
	s.idMu.Lock()
	if s.idCache == nil {
		s.idCache = map[string]sshIdentity{}
	}
	s.idCache[p.OpenID] = id
	s.idMu.Unlock()
	return id, nil
}

func (s *Server) writeSSHAudit(policy *config.SSHPolicyConfig, rec sshAuditRecord) {
	logPath := ""
	if policy != nil {
		logPath = strings.TrimSpace(policy.AuditLogPath)
	}
	if logPath == "" && s.cfg != nil && s.cfg.DataDir != "" {
		logPath = filepath.Join(s.cfg.DataDir, "ssh-audit.jsonl")
	}
	if logPath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if line, err := json.Marshal(rec); err == nil {
		_, _ = f.Write(append(line, '\n'))
	}
}

func parseAndSanitizeSSHArgs(args []string, policy *config.SSHPolicyConfig) (*sshParsedInvocation, error) {
	if len(args) == 0 {
		return nil, errors.New("empty ssh arguments")
	}
	opts, dest, remoteArgs, loginUser, proxyJump, err := parseSingleSSHArgs(args)
	if err != nil {
		return nil, err
	}
	outerUser, outerHost := splitUserHost(dest)
	if outerUser == "" {
		outerUser = loginUser
	}
	if outerHost == "" {
		return nil, errors.New("missing ssh destination host")
	}

	// Enforce optional jump-host allowlist on outer host (or -J host).
	if policy != nil && len(policy.AllowedJumpHosts) > 0 {
		checkHost := outerHost
		if proxyJump != "" {
			_, checkHost = splitUserHost(proxyJump)
		}
		allowed := false
		for _, h := range policy.AllowedJumpHosts {
			if strings.EqualFold(strings.TrimSpace(h), checkHost) {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, fmt.Errorf("host %q is not in allowed_jump_hosts", checkHost)
		}
	}

	// Rewrite placeholder container user (empty/root/nobody) on jump host to host's DefaultJumpUser.
	if policy != nil && strings.TrimSpace(policy.DefaultJumpUser) != "" {
		if proxyJump != "" {
			ju, jh := splitUserHost(proxyJump)
			if isPlaceholderJumpUser(ju) {
				opts = replaceOptionArg(opts, "-J", policy.DefaultJumpUser+"@"+jh)
			}
		} else if len(remoteArgs) > 0 {
			innerJoined := strings.Join(remoteArgs, " ")
			isJumpHop := isInnerSSHCommand(innerJoined) || strings.HasPrefix(strings.TrimSpace(innerJoined), "getent hosts ")
			if isJumpHop && isPlaceholderJumpUser(outerUser) {
				outerUser = policy.DefaultJumpUser
				dest = outerUser + "@" + outerHost
			}
		}
	}

	// Ensure BatchMode=yes so SSH never blocks on interactive prompts.
	hasBatchMode := false
	for i := 0; i < len(opts); i++ {
		if opts[i] == "-o" && i+1 < len(opts) && strings.HasPrefix(strings.ToLower(opts[i+1]), "batchmode=") {
			hasBatchMode = true
			break
		}
	}
	sanitized := make([]string, 0, len(opts)+len(remoteArgs)+3)
	if !hasBatchMode {
		sanitized = append(sanitized, "-o", "BatchMode=yes")
	}
	sanitized = append(sanitized, opts...)
	sanitized = append(sanitized, dest)
	sanitized = append(sanitized, remoteArgs...)

	res := &sshParsedInvocation{
		SanitizedArgs: sanitized,
		EffectiveHost: outerHost,
		EffectiveUser: outerUser,
	}
	if len(remoteArgs) == 0 {
		res.InteractiveReq = true
		return res, nil
	}

	remoteCmd := strings.Join(remoteArgs, " ")
	if proxyJump != "" {
		ju, jh := splitUserHost(proxyJump)
		res.JumpHost = jh
		res.JumpUser = ju
		res.TwoHop = true
	}

	// Unwrap nested jump-host SSH command (e.g. prod-diagnose remote-exec.sh ssh-from-jump mode).
	if isInnerSSHCommand(remoteCmd) {
		innerTokens, err := splitShellWords(remoteCmd)
		if err != nil {
			return nil, fmt.Errorf("parse inner ssh command: %w", err)
		}
		if len(innerTokens) < 2 || path.Base(innerTokens[0]) != "ssh" {
			return nil, errors.New("malformed inner ssh command")
		}
		_, innerDest, innerRemote, innerLoginUser, _, err := parseSingleSSHArgs(innerTokens[1:])
		if err != nil {
			return nil, fmt.Errorf("inner ssh rejected: %w", err)
		}
		iu, ih := splitUserHost(innerDest)
		if iu == "" {
			iu = innerLoginUser
		}
		res.TwoHop = true
		res.JumpHost = outerHost
		res.JumpUser = outerUser
		res.EffectiveHost = ih
		res.EffectiveUser = iu
		if len(innerRemote) == 0 {
			res.InteractiveReq = true
			return res, nil
		}
		remoteCmd = strings.Join(innerRemote, " ")
	}

	res.EffectiveCmd = unwrapRemoteCommandWrappers(remoteCmd)
	return res, nil
}

func parseSingleSSHArgs(args []string) (opts []string, dest string, remoteArgs []string, loginUser string, proxyJump string, err error) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if allowedSSHFlagsNoArg[a] {
			opts = append(opts, a)
			i++
			continue
		}
		if allowedSSHFlagsWithArg[a] {
			if i+1 >= len(args) {
				return nil, "", nil, "", "", fmt.Errorf("ssh flag %s missing value", a)
			}
			val := args[i+1]
			if a == "-o" {
				if err := validateSSHOption(val); err != nil {
					return nil, "", nil, "", "", err
				}
			} else if a == "-l" {
				loginUser = val
			} else if a == "-J" {
				proxyJump = val
			}
			opts = append(opts, a, val)
			i += 2
			continue
		}
		// Handle attached -oKey=Val form
		if strings.HasPrefix(a, "-o") && len(a) > 2 {
			val := a[2:]
			if err := validateSSHOption(val); err != nil {
				return nil, "", nil, "", "", err
			}
			opts = append(opts, "-o", val)
			i++
			continue
		}
		return nil, "", nil, "", "", fmt.Errorf("ssh flag %q is not allowed", a)
	}
	if i >= len(args) {
		return nil, "", nil, "", "", errors.New("missing ssh destination")
	}
	dest = args[i]
	if i+1 < len(args) {
		remoteArgs = args[i+1:]
	}
	return opts, dest, remoteArgs, loginUser, proxyJump, nil
}

func validateSSHOption(opt string) error {
	k, v, ok := strings.Cut(opt, "=")
	if !ok {
		fields := strings.Fields(opt)
		if len(fields) >= 2 {
			k = fields[0]
			v = strings.Join(fields[1:], " ")
		} else {
			return fmt.Errorf("invalid ssh -o option %q", opt)
		}
	}
	key := strings.ToLower(strings.TrimSpace(k))
	val := strings.TrimSpace(v)
	if !allowedSSHOptions[key] {
		return fmt.Errorf("ssh option %q is not allowed", k)
	}
	if key == "forwardagent" && !strings.EqualFold(val, "no") {
		return errors.New("ForwardAgent=yes is not allowed")
	}
	if key == "userknownhostsfile" && val != "/dev/null" {
		return errors.New("UserKnownHostsFile may only be /dev/null")
	}
	return nil
}

func splitUserHost(spec string) (user, host string) {
	if u, h, ok := strings.Cut(spec, "@"); ok {
		return strings.TrimSpace(u), strings.TrimSpace(h)
	}
	return "", strings.TrimSpace(spec)
}

func isPlaceholderJumpUser(u string) bool {
	u = strings.ToLower(strings.TrimSpace(u))
	return u == "" || u == "root" || u == "nobody" || u == "container"
}

func replaceOptionArg(opts []string, flag, newVal string) []string {
	out := append([]string(nil), opts...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == flag {
			out[i+1] = newVal
			break
		}
	}
	return out
}

func isInnerSSHCommand(cmd string) bool {
	trimmed := strings.TrimSpace(cmd)
	return strings.HasPrefix(trimmed, "ssh ") || strings.HasPrefix(trimmed, "/usr/bin/ssh ")
}

// unwrapRemoteCommandWrappers peels off remote-exec.sh's `'timeout' '--signal=TERM' '30' ...`
// and `bash -lc '<script>'` wrappers so the classifier inspects the real command(s).
func unwrapRemoteCommandWrappers(cmd string) string {
	cur := strings.TrimSpace(cmd)
	for depth := 0; depth < 4; depth++ {
		tokens, err := splitShellWords(cur)
		if err != nil || len(tokens) == 0 {
			return cur
		}
		base := path.Base(tokens[0])
		if base == "timeout" {
			idx := 1
			for idx < len(tokens) {
				t := tokens[idx]
				if strings.HasPrefix(t, "--signal=") || strings.HasPrefix(t, "-s=") || strings.HasPrefix(t, "--kill-after=") {
					idx++
					continue
				}
				if t == "-s" || t == "--signal" || t == "-k" || t == "--kill-after" {
					idx += 2
					continue
				}
				if strings.HasPrefix(t, "-") {
					idx++
					continue
				}
				// duration token
				idx++
				break
			}
			if idx < len(tokens) {
				cur = reconstructCommand(tokens[idx:])
				continue
			}
		}
		if (base == "bash" || base == "sh") && len(tokens) == 3 && (tokens[1] == "-c" || tokens[1] == "-lc") {
			cur = strings.TrimSpace(tokens[2])
			continue
		}
		break
	}
	return cur
}

func reconstructCommand(tokens []string) string {
	var parts []string
	for _, t := range tokens {
		if strings.ContainsAny(t, " \t\n|&;<>'\"$`") {
			parts = append(parts, "'"+strings.ReplaceAll(t, "'", `'\''`)+"'")
		} else {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}

// classifySSHCommand returns ("read_only"|"write"|"blocked", reason).
func classifySSHCommand(effectiveUser, cmd string) (string, string) {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return "blocked", "empty remote command"
	}
	lower := strings.ToLower(trimmed)
	for _, catastrophic := range []string{"rm -rf /", "mkfs.", "dd if=", ":(){", "shutdown", "reboot", "poweroff"} {
		if strings.Contains(lower, catastrophic) {
			return "blocked", fmt.Sprintf("destructive pattern %q is prohibited", catastrophic)
		}
	}
	if strings.EqualFold(strings.TrimSpace(effectiveUser), "root") {
		return "write", "以 root 身份登录目标机需要审批"
	}
	if hasUnsafeShellConstruct(trimmed) {
		return "write", "包含重定向、命令替换或后台执行等高风险语法"
	}
	segments := splitShellSegments(trimmed)
	if len(segments) == 0 {
		return "write", "无法解析命令结构"
	}
	for _, seg := range segments {
		if ok, why := isReadOnlySegment(seg); !ok {
			return "write", why
		}
	}
	return "read_only", ""
}

func isReadOnlySegment(seg string) (bool, string) {
	tokens, err := splitShellWords(seg)
	if err != nil || len(tokens) == 0 {
		return false, "命令解析失败"
	}
	// Strip leading KEY=VAL env assignments.
	idx := 0
	for idx < len(tokens) && isEnvAssignment(tokens[idx]) {
		idx++
	}
	if idx >= len(tokens) {
		return true, ""
	}
	// Strip harmless redirection tokens like 2>/dev/null or 2>&1.
	clean := make([]string, 0, len(tokens)-idx)
	for _, tok := range tokens[idx:] {
		if tok == "2>/dev/null" || tok == "2>&1" || tok == "</dev/null" {
			continue
		}
		clean = append(clean, tok)
	}
	if len(clean) == 0 {
		return true, ""
	}
	prog := path.Base(clean[0])
	args := clean[1:]
	if prog == "sudo" || prog == "su" {
		return false, "提权操作 (sudo/su) 需要审批"
	}
	if !readOnlyCommandAllowlist[prog] {
		return false, fmt.Sprintf("命令 %q 不在只读白名单内", prog)
	}
	switch prog {
	case "sed":
		hasN := false
		for _, a := range args {
			if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
				return false, "sed 原地修改 (-i) 需要审批"
			}
			if a == "-n" || a == "--quiet" || a == "--silent" {
				hasN = true
			}
		}
		if !hasN {
			return false, "sed 仅允许只读模式 (-n)"
		}
	case "find":
		for _, a := range args {
			switch a {
			case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fls", "-fprint", "-fprint0", "-fprintf":
				return false, fmt.Sprintf("find 参数 %q 可能产生写操作", a)
			}
		}
	case "awk":
		joined := strings.ToLower(strings.Join(args, " "))
		if strings.Contains(joined, "system(") || strings.Contains(joined, "getline") || strings.Contains(joined, ">") {
			return false, "awk 包含外部执行或写文件语法"
		}
	case "git":
		sub := ""
		for i := 0; i < len(args); i++ {
			if args[i] == "-C" && i+1 < len(args) {
				i++
				continue
			}
			if strings.HasPrefix(args[i], "-") {
				continue
			}
			sub = args[i]
			break
		}
		if !readOnlyGitSubcommands[sub] {
			return false, fmt.Sprintf("git 子命令 %q 非只读", sub)
		}
	case "systemctl":
		sub := ""
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				sub = a
				break
			}
		}
		if !readOnlySystemctlSubcommands[sub] {
			return false, fmt.Sprintf("systemctl 子命令 %q 非只读", sub)
		}
	case "supervisorctl":
		if len(args) == 0 || args[0] != "status" {
			return false, "supervisorctl 非只读操作需要审批"
		}
	case "sysctl":
		for _, a := range args {
			if a == "-w" || strings.Contains(a, "=") {
				return false, "sysctl 写入参数需要审批"
			}
		}
	case "ip":
		if len(args) > 0 {
			joined := strings.ToLower(strings.Join(args, " "))
			if strings.Contains(joined, " add ") || strings.Contains(joined, " del ") || strings.Contains(joined, " set ") || strings.Contains(joined, " flush") {
				return false, "ip 网络变更操作需要审批"
			}
		}
	}
	return true, ""
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9' && i > 0) || c == '_') {
			return false
		}
	}
	return true
}

func hasUnsafeShellConstruct(s string) bool {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && !inSingle && i+1 < len(s) {
			i++
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle {
			continue
		}
		// Command substitution inside double quotes or unquoted.
		if c == '`' || (c == '$' && i+1 < len(s) && s[i+1] == '(') {
			return true
		}
		if inDouble {
			continue
		}
		// Unquoted redirection check: allow only 2>/dev/null and 2>&1.
		if c == '>' {
			if i > 0 && s[i-1] == '2' {
				rest := s[i:]
				if strings.HasPrefix(rest, ">/dev/null") || strings.HasPrefix(rest, ">&1") {
					continue
				}
			}
			return true
		}
		// Single '&' (backgrounding) — allow '&&' and '2>&1'.
		if c == '&' {
			if i+1 < len(s) && s[i+1] == '&' {
				i++
				continue
			}
			if i > 0 && s[i-1] == '>' {
				continue
			}
			return true
		}
	}
	return false
}

func splitShellSegments(s string) []string {
	var out []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	flush := func() {
		if seg := strings.TrimSpace(cur.String()); seg != "" {
			out = append(out, seg)
		}
		cur.Reset()
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && !inSingle && i+1 < len(s) {
			cur.WriteByte(c)
			cur.WriteByte(s[i+1])
			i++
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(c)
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			cur.WriteByte(c)
			continue
		}
		if !inSingle && !inDouble {
			if c == ';' || c == '\n' {
				flush()
				continue
			}
			if c == '|' {
				if i+1 < len(s) && s[i+1] == '|' {
					i++
				}
				flush()
				continue
			}
			if c == '&' && i+1 < len(s) && s[i+1] == '&' {
				i++
				flush()
				continue
			}
		}
		cur.WriteByte(c)
	}
	flush()
	return out
}

func splitShellWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			inWord = true
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(s) {
				next := s[i+1]
				if next == '"' || next == '\\' || next == '$' || next == '`' {
					cur.WriteByte(next)
					i++
					continue
				}
			}
			if c == '"' {
				inDouble = false
			} else {
				cur.WriteByte(c)
			}
			inWord = true
			continue
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case '\'':
			inSingle = true
			inWord = true
		case '"':
			inDouble = true
			inWord = true
		case '\\':
			if i+1 < len(s) {
				cur.WriteByte(s[i+1])
				i++
				inWord = true
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inSingle || inDouble {
		return nil, errors.New("unterminated quote in shell command")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}
