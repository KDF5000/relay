package claude

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/KDF5000/relay"
)

func respondClaudeApproval(ctx context.Context, broker relay.InteractionBroker, line []byte, input *json.Encoder) error {
	var request struct {
		ID      string `json:"request_id"`
		Request struct {
			Subtype string          `json:"subtype"`
			Tool    string          `json:"tool_name"`
			ToolID  string          `json:"tool_use_id"`
			Input   json.RawMessage `json:"input"`
		} `json:"request"`
	}
	if err := json.Unmarshal(line, &request); err != nil {
		return err
	}
	if request.ID == "" {
		return fmt.Errorf("relay claude: control request has no request ID")
	}
	send := func(response map[string]any) error {
		response["request_id"] = request.ID
		return input.Encode(map[string]any{"type": "control_response", "response": response})
	}
	if request.Request.Subtype != "can_use_tool" || request.Request.Tool == "" {
		return send(map[string]any{"subtype": "error", "error": "Unsupported Relay Claude control request"})
	}
	var toolInput struct {
		Command string `json:"command"`
		Path    string `json:"file_path"`
	}
	_ = json.Unmarshal(request.Request.Input, &toolInput)
	prompt := "Claude Code 工具：" + request.Request.Tool
	if toolInput.Path != "" {
		prompt += "\n文件：" + toolInput.Path
	}
	data, _ := json.Marshal(map[string]string{"command": toolInput.Command, "details": string(request.Request.Input)})
	answer, err := broker.Request(ctx, relay.InteractionRequest{Kind: relay.InteractionApproval, Prompt: prompt, Data: data})
	if err != nil {
		return fmt.Errorf("wait for Claude Code approval: %w", err)
	}
	var decision struct {
		Approved bool `json:"approved"`
	}
	result := map[string]any{"behavior": "deny", "message": "Tool request rejected", "toolUseID": request.Request.ToolID}
	if json.Unmarshal(answer, &decision) == nil && decision.Approved {
		result = map[string]any{"behavior": "allow", "updatedInput": request.Request.Input, "toolUseID": request.Request.ToolID}
	}
	return send(map[string]any{"subtype": "success", "response": result})
}
