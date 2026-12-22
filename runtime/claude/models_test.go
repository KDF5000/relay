package claude

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestProbeModelsUsesClaudeInitialize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-specific")
	}
	binary := filepath.Join(t.TempDir(), "claude")
	fixture := `#!/bin/sh
case "$*" in *"--input-format stream-json"*"--no-session-persistence"*"disableAllHooks"*) ;; *) exit 7;; esac
test "$CLAUDE_CONFIG_DIR" = /probe-profile || exit 8
IFS= read -r message
case "$message" in *'"request_id":"relay-models"'*'"subtype":"initialize"'*) ;; *) exit 9;; esac
printf '%s\n' '{"type":"system","subtype":"init"}'
printf '%s\n' '{"type":"control_response","response":{"request_id":"unrelated","subtype":"success","response":{"models":[{"value":"wrong"}]}}}'
printf '%s\n' '{"type":"control_response","response":{"request_id":"relay-models","subtype":"success","response":{"models":[{"value":"default","displayName":"Default","description":"Uses the configured model"},{"value":"sonnet","displayName":"Auto"},{"value":"custom","displayName":"Gateway model"},{"value":"custom"},{"value":""}]}}}'
`
	if err := os.WriteFile(binary, []byte(fixture), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "/probe-profile")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	models, err := ProbeModels(ctx, Config{Binary: binary})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 || models[0].ID != "default" || !models[0].Default || models[0].Description != "Uses the configured model" ||
		models[1].ID != "sonnet" || models[1].DisplayName != "sonnet" || models[2].DisplayName != "Gateway model" {
		t.Fatalf("unexpected model catalog: %+v", models)
	}
}
