package codex

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/KDF5000/relay"
)

func respondAppServerApproval(ctx context.Context, broker relay.InteractionBroker, message rpcMessage, write func(any) error) error {
	if len(message.ID) == 0 || string(message.ID) == "null" || message.Method == "" {
		return nil
	}
	var prompt string
	switch message.Method {
	case "item/commandExecution/requestApproval":
		prompt = "运行命令"
	case "item/fileChange/requestApproval":
		prompt = "修改文件"
	default:
		return write(map[string]any{"id": message.ID, "error": rpcError{Code: -32601, Message: "Unsupported Relay app-server request"}})
	}

	var params struct {
		Reason             string            `json:"reason"`
		Command            string            `json:"command"`
		Directory          string            `json:"cwd"`
		GrantRoot          string            `json:"grantRoot"`
		AvailableDecisions []json.RawMessage `json:"availableDecisions"`
	}
	if len(message.Params) > 0 {
		if err := json.Unmarshal(message.Params, &params); err != nil {
			return write(map[string]any{"id": message.ID, "result": map[string]string{"decision": "cancel"}})
		}
	}
	if params.Reason != "" {
		prompt += "：" + params.Reason
	}
	if params.Directory == "" {
		params.Directory = params.GrantRoot
	}
	canAccept := params.AvailableDecisions == nil
	reject := "cancel"
	for _, decision := range params.AvailableDecisions {
		switch string(decision) {
		case `"accept"`:
			canAccept = true
		case `"decline"`:
			reject = "decline"
		}
	}

	// A grant root can authorize writes beyond the requested patch.
	if params.GrantRoot != "" {
		canAccept = false
	}

	decision := reject
	if broker != nil {
		type option struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		}
		options := []option{{ID: reject, Kind: "reject_once"}}
		if canAccept {
			options = append([]option{{ID: "accept", Kind: "allow_once"}}, options...)
		}
		data, err := json.Marshal(map[string]any{"command": params.Command, "cwd": params.Directory, "options": options})
		if err != nil {
			return err
		}
		response, err := broker.Request(ctx, relay.InteractionRequest{Kind: relay.InteractionApproval, Prompt: prompt, Data: data})
		if err != nil {
			return fmt.Errorf("wait for app-server approval: %w", err)
		}
		var result struct {
			Approved bool   `json:"approved"`
			OptionID string `json:"optionId"`
		}
		if json.Unmarshal(response, &result) == nil && canAccept && result.Approved && (result.OptionID == "" || result.OptionID == "accept") {
			decision = "accept"
		}
	}
	return write(map[string]any{"id": message.ID, "result": map[string]string{"decision": decision}})
}
