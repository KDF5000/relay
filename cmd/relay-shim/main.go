package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"github.com/KDF5000/relay/runtime/sandboxproxy/proxy"
)

// relay-shim is a BusyBox-style transparent forwarder for zero-credential containers.
// Symlink any host-proxied CLI (e.g. bytedcli, codebase, lark-cli, orthrus-cli) to relay-shim:
//   ln -s /usr/local/bin/relay-shim /usr/local/bin/bytedcli
// Or invoke `relay-shim repo-checkout <repo> <branch> <dest>` to request a pooled checkout.
func main() {
	sock := os.Getenv("RELAY_PROXY_SOCK")
	if sock == "" {
		sock = "/run/relay/proxy.sock"
	}
	token := os.Getenv("RELAY_RUN_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "relay-shim: RELAY_RUN_TOKEN is not set")
		os.Exit(126)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		},
	}

	tool := filepath.Base(os.Args[0])
	args := os.Args[1:]

	if tool == "relay-shim" && len(args) >= 1 && args[0] == "challenge" {
		kind := "approval"
		provider := ""
		title := ""
		summary := ""
		authURL := ""
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--kind":
				if i+1 < len(args) {
					kind = args[i+1]
					i++
				}
			case "--provider":
				if i+1 < len(args) {
					provider = args[i+1]
					i++
				}
			case "--title":
				if i+1 < len(args) {
					title = args[i+1]
					i++
				}
			case "--summary":
				if i+1 < len(args) {
					summary = args[i+1]
					i++
				}
			case "--url":
				if i+1 < len(args) {
					authURL = args[i+1]
					i++
				}
			}
		}
		if summary == "" {
			fmt.Fprintln(os.Stderr, "usage: relay-shim challenge --kind <approval|url> --summary <text> [--title <text>] [--provider <name>] [--url <auth_url>]")
			os.Exit(2)
		}
		reqBody, _ := json.Marshal(proxy.AuthChallengeRequest{
			Kind:     kind,
			Provider: provider,
			Title:    title,
			Summary:  summary,
			AuthURL:  authURL,
		})
		req, _ := http.NewRequest(http.MethodPost, "http://unix/v1/challenge", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Relay-Run-Token", token)
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "relay-shim: %v\n", err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		fmt.Println(string(body))
		if resp.StatusCode >= 400 {
			os.Exit(1)
		}
		var parsed struct {
			OK bool `json:"ok"`
		}
		if json.Unmarshal(body, &parsed) == nil && !parsed.OK {
			os.Exit(126)
		}
		return
	}

	if tool == "relay-shim" && len(args) >= 1 && args[0] == "repo-checkout" {
		if len(args) < 4 {
			fmt.Fprintln(os.Stderr, "usage: relay-shim repo-checkout <repo> <branch> <dest_dir>")
			os.Exit(2)
		}
		reqBody, _ := json.Marshal(proxy.CheckoutRequest{
			Repo:    args[1],
			Branch:  args[2],
			DestDir: args[3],
		})
		req, _ := http.NewRequest(http.MethodPost, "http://unix/v1/repo/checkout", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Relay-Run-Token", token)
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "relay-shim: %v\n", err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			fmt.Fprintln(os.Stderr, string(body))
			os.Exit(1)
		}
		fmt.Println(string(body))
		return
	}

	if tool == "relay-shim" && len(args) >= 1 {
		tool = args[0]
		args = args[1:]
	}

	cwd, _ := os.Getwd()
	var stdinStr string
	if fi, err := os.Stdin.Stat(); err == nil && (fi.Mode()&os.ModeCharDevice) == 0 {
		if b, err := io.ReadAll(os.Stdin); err == nil {
			stdinStr = string(b)
		}
	}

	reqBody, _ := json.Marshal(proxy.ExecRequest{
		Tool:  tool,
		Args:  args,
		Cwd:   cwd,
		Stdin: stdinStr,
	})
	req, _ := http.NewRequest(http.MethodPost, "http://unix/v1/exec", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Relay-Run-Token", token)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay-shim: failed to reach relay sandbox proxy (%s): %v\n", sock, err)
		os.Exit(1)
	}
	defer resp.Body.Close()

	var out proxy.ExecResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fmt.Fprintf(os.Stderr, "relay-shim: invalid proxy response: %v\n", err)
		os.Exit(1)
	}
	if out.Stdout != "" {
		_, _ = io.WriteString(os.Stdout, out.Stdout)
	}
	if out.Stderr != "" {
		_, _ = io.WriteString(os.Stderr, out.Stderr)
	}
	if out.Error != "" && out.Stderr == "" {
		fmt.Fprintln(os.Stderr, out.Error)
	}
	if out.ExitCode != 0 {
		os.Exit(out.ExitCode)
	}
	if resp.StatusCode >= 400 {
		os.Exit(1)
	}
}
