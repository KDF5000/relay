package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/KDF5000/relay/runtime/agentcli"
	runtimecodex "github.com/KDF5000/relay/runtime/codex"
	runtimeprocess "github.com/KDF5000/relay/runtime/process"
)

// ProbeModels reads the CLI's SDK initialize response without submitting a
// prompt or persisting a session.
func ProbeModels(ctx context.Context, config Config) ([]runtimecodex.ModelInfo, error) {
	binary := config.Binary
	if binary == "" {
		binary = "claude"
	}
	processCtx, stop := context.WithCancel(ctx)
	defer stop()
	command := exec.CommandContext(processCtx, binary,
		"--print", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json",
		"--no-session-persistence", "--strict-mcp-config", "--settings", `{"disableAllHooks":true}`)
	runtimeprocess.Configure(command)
	command.Dir = config.WorkDir
	if command.Dir == "" {
		command.Dir = os.TempDir()
	}
	command.Env = claudeEnvironment(config, agentcli.Run{})
	command.Stdin = strings.NewReader(`{"type":"control_request","request_id":"relay-models","request":{"subtype":"initialize"}}` + "\n")
	command.Stderr = io.Discard
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("relay claude: start model discovery: %w", err)
	}
	defer func() { stop(); _ = command.Wait() }()

	scanner := bufio.NewScanner(io.LimitReader(stdout, 8<<20))
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		var message struct {
			Type     string `json:"type"`
			Response struct {
				ID      string `json:"request_id"`
				Subtype string `json:"subtype"`
				Data    struct {
					Models []struct {
						Value       string `json:"value"`
						DisplayName string `json:"displayName"`
						Description string `json:"description"`
					} `json:"models"`
				} `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal(scanner.Bytes(), &message) != nil || message.Type != "control_response" || message.Response.ID != "relay-models" {
			continue
		}
		if message.Response.Subtype != "success" {
			return nil, errors.New("relay claude: model catalog request failed")
		}
		seen := map[string]bool{}
		models := make([]runtimecodex.ModelInfo, 0, len(message.Response.Data.Models))
		for _, item := range message.Response.Data.Models {
			id := strings.TrimSpace(item.Value)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			name := strings.TrimSpace(item.DisplayName)
			if name == "" || strings.EqualFold(name, "auto") {
				name = id
			}
			models = append(models, runtimecodex.ModelInfo{ID: id, DisplayName: name, Description: item.Description, Default: id == "default"})
		}
		if len(models) == 0 {
			return nil, errors.New("relay claude: initialize returned no models")
		}
		return models, nil
	}
	if err := processCtx.Err(); err != nil {
		return nil, err
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("relay claude: read model catalog: %w", err)
	}
	return nil, errors.New("relay claude: initialize response did not arrive")
}
