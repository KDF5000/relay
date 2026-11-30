package sandbox

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KDF5000/relay"
)

func TestContainerNameAndReuseKey(t *testing.T) {
	meta, _ := json.Marshal(map[string]string{"steer_conversation_id": "conv_abc"})
	exec1 := relay.Execution{
		RunID:  "run_1",
		Source: relay.Source{Metadata: meta},
	}
	if got := ReuseKey(exec1, "/tmp/work1"); got != "conv:conv_abc" {
		t.Fatalf("expected conv key, got %q", got)
	}
	name1 := ContainerName(ReuseKey(exec1, "/tmp/work1"))
	name2 := ContainerName(ReuseKey(exec1, "/tmp/work1"))
	if name1 != name2 || !strings.HasPrefix(name1, "relay-sandbox-") {
		t.Fatalf("unexpected container name: %q vs %q", name1, name2)
	}

	exec2 := relay.Execution{RunID: "run_2"}
	if got := ReuseKey(exec2, "/tmp/work2"); got != "dir:/tmp/work2" {
		t.Fatalf("expected dir fallback key, got %q", got)
	}
}

func TestExtractRunTokenAndEnvFilter(t *testing.T) {
	meta, _ := json.Marshal(map[string]string{"steer_run_token": "tok_from_meta"})
	exec1 := relay.Execution{
		Source: relay.Source{Metadata: meta},
	}
	if got := ExtractRunToken(exec1); got != "tok_from_meta" {
		t.Fatalf("expected tok_from_meta, got %q", got)
	}

	exec2 := relay.Execution{
		Runtime: relay.RuntimeRequirement{Labels: map[string]string{"steer_run_token": "tok_from_label"}},
	}
	if got := ExtractRunToken(exec2); got != "tok_from_label" {
		t.Fatalf("expected tok_from_label, got %q", got)
	}

	filtered := FilterContainerEnv([]string{
		"HOME=/home/hostuser",
		"KRB5CCNAME=FILE:/tmp/krb5cc_1001",
		"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		"RELAY_TOOL_TOKEN=bridge-tok",
		"CUSTOM_VAR=1",
	})
	joined := strings.Join(filtered, ";")
	if strings.Contains(joined, "KRB5CCNAME") || strings.Contains(joined, "SSH_AUTH_SOCK") || strings.Contains(joined, "HOME=") {
		t.Fatalf("host credentials leaked into filtered env: %v", filtered)
	}
	if !strings.Contains(joined, "RELAY_TOOL_TOKEN=bridge-tok") || !strings.Contains(joined, "CUSTOM_VAR=1") {
		t.Fatalf("expected safe vars preserved, got: %v", filtered)
	}
}

func TestDockerSandboxRealContainerReuse(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not installed")
	}
	if err := exec.Command("docker", "image", "inspect", "steer-task:dev").Run(); err != nil {
		t.Skip("steer-task:dev image not present")
	}

	ctx := context.Background()
	workDir := t.TempDir()
	cfg := &Config{
		Mode:  "docker",
		Image: "steer-task:dev",
	}
	meta1, _ := json.Marshal(map[string]string{"steer_run_token": "turn-1-token", "steer_conversation_id": "e2e_" + t.Name()})
	exec1 := relay.Execution{
		RunID:  "run_e2e_1",
		Source: relay.Source{Metadata: meta1},
	}
	name := ContainerName(ReuseKey(exec1, workDir))
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})

	// Turn 1: creates container and injects turn-1-token
	cmd1, err := BuildExecCommand(ctx, cfg, exec1, workDir, []string{"KRB5CCNAME=FILE:/tmp/secret", "SAFE_FOO=bar"}, "sh", "-c", "printf '%s|%s|%s' \"$STEER_RUN_TOKEN\" \"$SAFE_FOO\" \"${KRB5CCNAME:-none}\"")
	if err != nil {
		t.Fatalf("turn 1 build: %v", err)
	}
	out1, err := cmd1.CombinedOutput()
	if err != nil {
		t.Fatalf("turn 1 run: %v (%s)", err, string(out1))
	}
	if string(out1) != "turn-1-token|bar|none" {
		t.Fatalf("unexpected turn 1 output: %q", string(out1))
	}

	// Turn 2: reuses the SAME container with a DIFFERENT per-turn STEER_RUN_TOKEN!
	meta2, _ := json.Marshal(map[string]string{"steer_run_token": "turn-2-other-user", "steer_conversation_id": "e2e_" + t.Name()})
	exec2 := exec1
	exec2.RunID = "run_e2e_2"
	exec2.Source.Metadata = meta2
	cmd2, err := BuildExecCommand(ctx, cfg, exec2, workDir, nil, "sh", "-c", "printf '%s' \"$STEER_RUN_TOKEN\"")
	if err != nil {
		t.Fatalf("turn 2 build: %v", err)
	}
	out2, err := cmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("turn 2 run: %v (%s)", err, string(out2))
	}
	if string(out2) != "turn-2-other-user" {
		t.Fatalf("expected per-turn token swap on reused container, got %q", string(out2))
	}
}

func TestEnsurePreloadReposAndAgentsMD(t *testing.T) {
	workDir := t.TempDir()
	sockPath := filepath.Join(t.TempDir(), "proxy.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Repo    string `json:"repo"`
			Branch  string `json:"branch"`
			DestDir string `json:"dest_dir"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Repo == "private/forbidden" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "permission denied"})
			return
		}
		_ = os.MkdirAll(req.DestDir, 0o755)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":   true,
			"data": map[string]any{"commit": "abcdef1234567890"},
		})
	})}
	go srv.Serve(ln)
	defer srv.Close()

	meta, _ := json.Marshal(map[string]any{
		"steer_run_token": "tok_test",
		"preload_repos": []PreloadRepo{
			{Repo: "storage/bytestore", Branch: "dev-v2.3.1", Subdir: "bytestore-v2.3.1"},
			{Repo: "private/forbidden", Branch: "main", Subdir: "forbidden"},
		},
	})
	execReq := relay.Execution{RunID: "run_preload", Source: relay.Source{Metadata: meta}}
	cfg := &Config{Mode: "docker", ProxySock: sockPath}

	outcomes := EnsurePreloadRepos(context.Background(), cfg, execReq, workDir)
	if len(outcomes) != 2 || outcomes[0].Status != "ready" || outcomes[1].Status != "skipped" {
		t.Fatalf("unexpected outcomes: %+v", outcomes)
	}
	agentsMD, err := os.ReadFile(filepath.Join(workDir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	content := string(agentsMD)
	if !strings.Contains(content, "./bytestore-v2.3.1") || !strings.Contains(content, "abcdef123456") || !strings.Contains(content, "[skipped: permission denied]") {
		t.Fatalf("unexpected AGENTS.md content:\n%s", content)
	}

	// Second turn: existing directory is reused without re-checkout, and AGENTS.md block is updated in place (not duplicated).
	outcomes2 := EnsurePreloadRepos(context.Background(), cfg, execReq, workDir)
	if outcomes2[0].Status != "existing" {
		t.Fatalf("expected existing status on second turn, got %+v", outcomes2)
	}
	agentsMD2, _ := os.ReadFile(filepath.Join(workDir, "AGENTS.md"))
	if strings.Count(string(agentsMD2), sandboxCtxBegin) != 1 {
		t.Fatalf("expected single managed block in AGENTS.md, got:\n%s", string(agentsMD2))
	}
}

func TestProbeStatus(t *testing.T) {
	st := Probe(context.Background(), nil)
	if st.PoolReady || st.SandboxMode != "none" {
		t.Fatalf("expected unconfigured probe status, got %+v", st)
	}

	st2 := Probe(context.Background(), &Config{
		Mode:      "docker",
		Image:     "steer-task:nonexistent-test",
		DockerBin: "nonexistent-docker-bin-for-test",
		ProxySock: filepath.Join(t.TempDir(), "missing.sock"),
	})
	if st2.PoolReady || st2.DockerReady || st2.ProxyReady || st2.Reason == "" {
		t.Fatalf("expected failed docker/proxy probe, got %+v", st2)
	}
}
