package claude_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KDF5000/relay"
	"github.com/KDF5000/relay/runtime/claude"
)

type testApprovalBroker struct{ t *testing.T }

func (b testApprovalBroker) Request(_ context.Context, req relay.InteractionRequest) (json.RawMessage, error) {
	if req.Kind != relay.InteractionApproval || req.Prompt != "Claude Code 工具：Bash" {
		b.t.Fatalf("unexpected approval request: %+v", req)
	}
	return json.RawMessage(`{"approved":true}`), nil
}

func TestClaudeCodeReturnsPermissionDecision(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "claude")
	script := `#!/bin/sh
case "$*" in *"--input-format stream-json --permission-prompt-tool stdio"*) ;; *) exit 22;; esac
IFS= read -r prompt
case "$prompt" in *'"type":"user"'*) ;; *) exit 23;; esac
printf '%s\n' '{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool1","input":{"command":"pwd"}}}'
IFS= read -r decision
case "$decision" in *'"request_id":"r1"'*'"behavior":"allow"'*'"updatedInput":{"command":"pwd"}'*) ;; *) exit 24;; esac
printf '%s\n' '{"type":"result","result":"done","is_error":false}'
`
	if err := os.WriteFile(binary, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := (claude.Executor{Config: claude.Config{Binary: binary}}).Execute(ctx, relay.Execution{
		RunID: "approval-test", WorkDir: dir, Interactions: testApprovalBroker{t},
		Capabilities: relay.NewCapabilityInvoker(relay.CapabilityInvokerOptions{}),
	})
	if err != nil || result.Summary != "done" {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
}
