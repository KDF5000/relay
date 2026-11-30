package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KDF5000/relay"
	"github.com/KDF5000/relay/controlplane"
	"github.com/KDF5000/relay/transport/httpapi"
	"github.com/KDF5000/relay/workspace"
)

func TestLinkedFilesFromOriginalNodeThroughHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	service := controlplane.New(time.Minute)
	server := httptest.NewServer(httpapi.NewHandler(service))
	defer server.Close()
	client := httpapi.NewClient(server.URL)
	cache := t.TempDir()
	worker := &Worker{Registration: controlplane.NodeRegistration{ID: "file-node", ProtocolVersion: relay.ProtocolVersion, Capacity: 1, Runtimes: []controlplane.Runtime{{Provider: "test"}}}, ControlPlane: client, Workspaces: &workspace.Manager{Root: cache}}
	if _, err := worker.Register(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := service.Submit(ctx, relay.Request{AgentID: "agent", IdempotencyKey: "linked-files", Runtime: relay.RuntimeRequirement{Provider: "test"}, Input: relay.Input{Prompt: "generate files"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Claim(ctx, worker.Registration.ID); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	worker.rememberInspection(run.ID, root)
	// Reconstruct a Node after restart: the old Run's workspace index persists.
	restarted := &Worker{Registration: worker.Registration, ControlPlane: client, Workspaces: &workspace.Manager{Root: cache}}
	go restarted.serveInspections(ctx)
	outside := filepath.Join(t.TempDir(), "diagram #%.png")
	data := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 9<<20)...)
	if err := os.WriteFile(outside, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Inspect(ctx, run.ID, "preview-file", outside); err == nil {
		t.Fatal("oversized preview accepted")
	}
	result, err := client.Inspect(ctx, run.ID, "download-file", outside)
	decoded, decodeErr := base64.StdEncoding.DecodeString(result.Content)
	if err != nil || decodeErr != nil || !bytes.Equal(decoded, data) {
		t.Fatalf("large file transport failed: %v %v", err, decodeErr)
	}
	if _, err := client.InspectNodeWorkspace(ctx, worker.Registration.ID, relay.WorkspaceSpec{Kind: "local", Source: root}, "download-file", outside); err == nil {
		t.Fatal("unbound absolute file access accepted")
	}
	if _, err := client.Inspect(ctx, "unknown-run", "download-file", outside); err == nil {
		t.Fatal("unknown Run accepted")
	}
}

func TestLinkedFileBoundariesAndFormats(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "report.pdf")
	data := []byte("%PDF-1.7\n\x00\xffbinary")
	if err := os.WriteFile(outside, data, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := inspectRunFile(root, "preview-file", outside)
	decoded, _ := base64.StdEncoding.DecodeString(result.Content)
	if err != nil || result.ContentType != "application/pdf" || !bytes.Equal(data, decoded) {
		t.Fatalf("PDF: %+v %v", result, err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.pdf")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../outside", "escape.pdf", root, ""} {
		if _, err := inspectRunFile(root, "download-file", p); err == nil {
			t.Fatalf("accepted %q", p)
		}
	}
	large := filepath.Join(root, "large.bin")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(33 << 20); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	if _, err := inspectRunFile(root, "download-file", large); err == nil {
		t.Fatal("oversized download accepted")
	}
}
