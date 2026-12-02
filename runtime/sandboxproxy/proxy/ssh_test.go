package proxy

import (
	"testing"

	"github.com/KDF5000/relay/runtime/sandboxproxy/config"
)

func TestParseAndSanitizeSSHArgsBlocksEscapeOptions(t *testing.T) {
	policy := &config.SSHPolicyConfig{Enabled: true, RequireApprovalWrite: true}
	blocked := [][]string{
		{"-o", "ProxyCommand=sh -c id", "user@host", "hostname"},
		{"-oProxyCommand=id", "user@host", "hostname"},
		{"-o", "LocalCommand=id", "user@host", "hostname"},
		{"-F", "/tmp/evil", "user@host", "hostname"},
		{"-i", "/etc/passwd", "user@host", "hostname"},
		{"-L", "8080:127.0.0.1:80", "user@host", "hostname"},
		{"user@jump", "ssh -o ProxyCommand=id tiger@target hostname"},
	}
	for _, args := range blocked {
		if _, err := parseAndSanitizeSSHArgs(args, policy); err == nil {
			t.Fatalf("expected args %v to be blocked", args)
		}
	}
}

func TestParseAndSanitizeSSHArgsTwoHopRemoteExec(t *testing.T) {
	policy := &config.SSHPolicyConfig{
		Enabled:              true,
		DefaultJumpUser:      "kongdefei",
		RequireApprovalWrite: true,
	}
	// Mirrors prod-diagnose remote-exec.sh ssh-from-jump mode
	inner := `ssh -o BatchMode=yes -o 'ConnectTimeout=15' -o StrictHostKeyChecking=accept-new -o ServerAliveInterval=5 -o ServerAliveCountMax=3 'tiger@dc00-pb008-t43-n143' ''\''timeout'\'' '\''--signal=TERM'\'' '\''30'\'' '\''hostname'\'''`
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
		"-o", "StrictHostKeyChecking=accept-new",
		"root@10.15.41.161",
		inner,
	}
	parsed, err := parseAndSanitizeSSHArgs(args, policy)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !parsed.TwoHop || parsed.JumpHost != "10.15.41.161" || parsed.JumpUser != "kongdefei" {
		t.Fatalf("unexpected jump parsing: %+v", parsed)
	}
	if parsed.EffectiveHost != "dc00-pb008-t43-n143" || parsed.EffectiveUser != "tiger" || parsed.EffectiveCmd != "hostname" {
		t.Fatalf("unexpected target parsing: %+v", parsed)
	}
	if cls, why := classifySSHCommand(parsed.EffectiveUser, parsed.EffectiveCmd); cls != "read_only" {
		t.Fatalf("expected read_only, got %s (%s)", cls, why)
	}
}

func TestClassifySSHCommandReadOnlyVsWrite(t *testing.T) {
	readOnly := []string{
		"hostname && date && uptime",
		"getent hosts 'fdbd:dc00:b008:43::143'",
		"ps aux | grep -i rootserver | head -n 20",
		"tail -n 200 /var/log/bytestore/rs.log 2>/dev/null | rg -n 'undelete'",
		"find /var/log -maxdepth 2 -name '*.log' 2>/dev/null",
		"sed -n '1,50p' /etc/hosts",
		"systemctl status bytestore-rs",
		"git -C /opt/repo rev-parse HEAD",
	}
	for _, cmd := range readOnly {
		if cls, why := classifySSHCommand("tiger", cmd); cls != "read_only" {
			t.Fatalf("expected read_only for %q, got %s (%s)", cmd, cls, why)
		}
	}

	writes := []struct {
		user string
		cmd  string
	}{
		{"root", "hostname"},
		{"tiger", "systemctl restart bytestore-rs"},
		{"tiger", "kill -9 1234"},
		{"tiger", "cp /tmp/new /usr/local/bin/rs"},
		{"tiger", "echo test > /tmp/out.txt"},
		{"tiger", "sudo cat /var/log/messages"},
		{"tiger", "sed -i 's/a/b/' /tmp/conf"},
		{"tiger", "find /tmp -name '*.log' -delete"},
		{"tiger", "awk 'BEGIN{system(\"id\")}'"},
		{"tiger", "hostname && $(whoami)"},
	}
	for _, tc := range writes {
		if cls, _ := classifySSHCommand(tc.user, tc.cmd); cls != "write" {
			t.Fatalf("expected write for (%s) %q, got %s", tc.user, tc.cmd, cls)
		}
	}

	if cls, _ := classifySSHCommand("tiger", "rm -rf /"); cls != "blocked" {
		t.Fatalf("expected blocked for rm -rf /, got %s", cls)
	}
}
