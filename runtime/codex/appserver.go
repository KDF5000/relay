package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/KDF5000/relay"
	runtimeartifacts "github.com/KDF5000/relay/runtime/artifacts"
	runtimeprocess "github.com/KDF5000/relay/runtime/process"
	runtimesandbox "github.com/KDF5000/relay/runtime/sandbox"
	"github.com/KDF5000/relay/runtime/toolbridge"
)

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func executeAppServer(ctx context.Context, config Config, execution relay.Execution, fork ForkOptions) (result relay.Result, resultErr error) {
	binary := config.Binary
	if binary == "" {
		binary = fork.DefaultBinary
	}
	workDir := execution.WorkDir
	if workDir == "" {
		workDir = config.WorkDir
	}
	if workDir == "" {
		root := config.WorkRoot
		if root == "" {
			root = filepath.Join(os.TempDir(), "relay-runs")
		}
		workDir = runtimesandbox.ResolveWorkDir(config.Sandbox, execution, root)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return relay.Result{}, err
	}
	if _, err := relay.MaterializeInstructions(workDir, fork.InstructionProvider, execution.Instructions); err != nil {
		return relay.Result{}, err
	}
	resultDir := filepath.Join(workDir, ".relay")
	if err := os.MkdirAll(resultDir, 0o700); err != nil {
		return relay.Result{}, err
	}
	if err := runtimeartifacts.Reset(workDir); err != nil {
		return relay.Result{}, err
	}
	imagePaths, cleanupImages, err := relay.MaterializeInputImages(workDir, execution.Input)
	if err != nil {
		return relay.Result{}, err
	}
	defer cleanupImages()
	finalPath := filepath.Join(resultDir, fork.Name+"-last-message.txt")
	bridge, err := toolbridge.StartFile(execution.Capabilities, filepath.Join(resultDir, "tool-bridge"))
	if err != nil {
		return relay.Result{}, fmt.Errorf("relay %s: start tool bridge: %w", fork.Name, err)
	}
	defer bridge.Close()

	processCtx, stopProcess := context.WithCancel(ctx)
	defer stopProcess()
	env := runtimeEnv(config, bridge.Dir, bridge.Token, fork.PassEnv)
	command, err := runtimesandbox.BuildExecCommand(processCtx, config.Sandbox, execution, workDir, env, binary, "app-server")
	if err != nil {
		return relay.Result{}, fmt.Errorf("relay %s: sandbox: %w", fork.Name, err)
	}
	runtimeprocess.Configure(command)
	stdin, err := command.StdinPipe()
	if err != nil {
		return relay.Result{}, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return relay.Result{}, err
	}
	var stderr bytes.Buffer
	command.Stderr = &limitedBuffer{buffer: &stderr, remaining: 4 << 20}
	if execution.Emit != nil {
		execution.Emit(ctx, "runtime."+fork.Name+".started", map[string]any{"binary": binary, "protocol": "app-server", "work_dir": workDir})
	}
	if err := command.Start(); err != nil {
		return relay.Result{}, fmt.Errorf("relay %s: start app-server: %w", fork.Name, err)
	}
	defer func() {
		stopProcess()
		waitErr := command.Wait()
		if resultErr == nil && waitErr != nil && ctx.Err() != nil {
			resultErr = ctx.Err()
		}
	}()

	decoder := json.NewDecoder(stdout)
	writeRequest := func(value any) error {
		return json.NewEncoder(stdin).Encode(value)
	}
	handleMessage := func(message rpcMessage) error {
		emitAppServerEvent(ctx, execution, fork.Name, message)
		return respondAppServerApproval(ctx, execution.Interactions, message, writeRequest)
	}
	if err := writeRequest(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]string{"name": "relay", "version": "0.1"}, "capabilities": map[string]bool{"experimentalApi": true}}}); err != nil {
		return relay.Result{}, err
	}
	if _, err := waitRPCResponse(decoder, 1, handleMessage); err != nil {
		return relay.Result{}, appServerError(fork.Name, err, stderr.String())
	}
	if err := writeRequest(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return relay.Result{}, err
	}
	threadParams := map[string]any{"cwd": workDir}
	if config.Model != "" {
		threadParams["model"] = config.Model
	}
	if config.ServiceTier != "" {
		threadParams["serviceTier"] = config.ServiceTier
	}
	threadMethod := "thread/start"
	threadRequestID := 2
	turnRequestID := 3
	prompt := execution.Instructions.Prompt
	resuming := execution.RuntimeSessionID != "" && !config.Ephemeral
	if resuming {
		threadMethod = "thread/resume"
		threadParams["threadId"] = execution.RuntimeSessionID
		threadParams["excludeTurns"] = true
	} else {
		threadParams["ephemeral"] = config.Ephemeral
	}
	if err := writeRequest(map[string]any{"id": threadRequestID, "method": threadMethod, "params": threadParams}); err != nil {
		return relay.Result{}, err
	}
	threadResponse, err := waitRPCResponse(decoder, threadRequestID, handleMessage)
	if err != nil && resuming {
		if execution.Emit != nil {
			execution.Emit(ctx, "runtime."+fork.Name+".thread.resume_failed", map[string]string{"thread_id": execution.RuntimeSessionID, "error": err.Error()})
		}
		delete(threadParams, "threadId")
		delete(threadParams, "excludeTurns")
		threadParams["ephemeral"] = config.Ephemeral
		threadMethod = "thread/start"
		threadRequestID = 4
		turnRequestID = 5
		if execution.FallbackPrompt != "" {
			prompt = execution.FallbackPrompt
		}
		if err := writeRequest(map[string]any{"id": threadRequestID, "method": threadMethod, "params": threadParams}); err != nil {
			return relay.Result{}, err
		}
		threadResponse, err = waitRPCResponse(decoder, threadRequestID, handleMessage)
	}
	if err != nil {
		return relay.Result{}, appServerError(fork.Name, err, stderr.String())
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(threadResponse, &started); err != nil || started.Thread.ID == "" {
		return relay.Result{}, fmt.Errorf("relay %s: invalid %s response", fork.Name, threadMethod)
	}
	threadID := started.Thread.ID
	if execution.Emit != nil {
		execution.Emit(ctx, "runtime."+fork.Name+".usage.scope", map[string]string{"thread_id": threadID})
	}
	turnInput := []map[string]string{{"type": "text", "text": prompt}}
	for _, imagePath := range imagePaths {
		turnInput = append(turnInput, map[string]string{"type": "localImage", "path": imagePath})
	}
	turnParams := map[string]any{"threadId": threadID, "input": turnInput}
	if config.Model != "" {
		turnParams["model"] = config.Model
	}
	if config.ReasoningEffort != "" {
		turnParams["effort"] = config.ReasoningEffort
	}
	if err := writeRequest(map[string]any{"id": turnRequestID, "method": "turn/start", "params": turnParams}); err != nil {
		return relay.Result{}, err
	}

	var message strings.Builder
	messageItemID := ""
	turnID := ""
	turnStarted := false
	turnCompleted := false
	for {
		var rpc rpcMessage
		if err := decoder.Decode(&rpc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return relay.Result{}, fmt.Errorf("relay %s: read app-server stream: %w", fork.Name, err)
		}
		if rpc.isResponseTo(turnRequestID) {
			if rpc.Error != nil {
				return relay.Result{}, errors.New(rpc.Error.Message)
			}
			var startedTurn struct {
				Turn struct {
					ID string `json:"id"`
				} `json:"turn"`
			}
			_ = json.Unmarshal(rpc.Result, &startedTurn)
			turnID = startedTurn.Turn.ID
			// The start response establishes which turn belongs to this Run.
			// Restored usage notifications can arrive before this response.
			emitAppServerEvent(ctx, execution, fork.Name, rpcMessage{Method: "turn/started", Params: rpc.Result})
			turnStarted = true
			continue
		}
		if err := handleMessage(rpc); err != nil {
			return relay.Result{}, err
		}
		if !belongsToMainTurn(rpc.Params, threadID, turnID) {
			// Subagent threads emit their own item/agentMessage/delta,
			// item/completed, and turn/completed notifications on the same
			// app-server stream. Never let a subagent overwrite the main
			// assistant message or prematurely terminate the main turn.
			continue
		}
		if rpc.Method == "item/agentMessage/delta" {
			var params struct {
				ItemID string `json:"itemId"`
				Delta  string `json:"delta"`
			}
			_ = json.Unmarshal(rpc.Params, &params)
			if params.ItemID != "" && messageItemID != "" && params.ItemID != messageItemID {
				message.Reset()
			}
			if params.ItemID != "" {
				messageItemID = params.ItemID
			}
			message.WriteString(params.Delta)
			if execution.Emit != nil && params.Delta != "" {
				execution.Emit(ctx, "assistant.message.delta", map[string]string{"delta": params.Delta, "item_id": params.ItemID})
			}
		}
		if rpc.Method == "item/completed" {
			if text := completedAgentMessage(rpc.Params); text != "" {
				message.Reset()
				message.WriteString(text)
				if execution.Emit != nil {
					execution.Emit(ctx, "assistant.message.completed", map[string]string{"text": text})
				}
			}
		}
		if rpc.Method == "turn/completed" {
			var params struct {
				Turn struct {
					Status string `json:"status"`
					Error  *struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"turn"`
			}
			_ = json.Unmarshal(rpc.Params, &params)
			if params.Turn.Status != "completed" {
				cause := "turn " + params.Turn.Status
				if params.Turn.Error != nil && params.Turn.Error.Message != "" {
					cause = params.Turn.Error.Message
				}
				return relay.Result{}, errors.New(cause)
			}
			turnCompleted = true
			break
		}
	}
	if !turnStarted || !turnCompleted || message.Len() == 0 {
		if turnStarted && !turnCompleted {
			return relay.Result{}, appServerError(fork.Name, errors.New("app-server ended before turn/completed"), stderr.String())
		}
		return relay.Result{}, appServerError(fork.Name, errors.New("app-server ended without a final message"), stderr.String())
	}
	finalMessage := strings.TrimSpace(message.String())
	if err := os.WriteFile(finalPath, []byte(finalMessage), 0o600); err != nil {
		return relay.Result{}, err
	}
	output, _ := json.Marshal(map[string]any{"thread_id": threadID, "message": finalMessage, "work_dir": workDir})
	if execution.Emit != nil {
		execution.Emit(ctx, "assistant.final.completed", map[string]string{"text": finalMessage})
		execution.Emit(ctx, "runtime."+fork.Name+".completed", map[string]string{"thread_id": threadID})
	}
	artifacts, err := runtimeartifacts.Collect(workDir)
	if err != nil {
		return relay.Result{}, fmt.Errorf("relay %s: collect artifacts: %w", fork.Name, err)
	}
	result = relay.Result{Summary: finalMessage, Output: output, Artifacts: artifacts}
	if !config.Ephemeral {
		result.RuntimeSessionID = threadID
	}
	return result, nil
}

func (m rpcMessage) isResponseTo(id int) bool {
	return m.Method == "" && string(m.ID) == strconv.Itoa(id)
}

func waitRPCResponse(decoder *json.Decoder, id int, onNotification func(rpcMessage) error) (json.RawMessage, error) {
	for {
		var message rpcMessage
		if err := decoder.Decode(&message); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("app-server closed the event stream")
			}
			return nil, fmt.Errorf("read app-server stream: %w", err)
		}
		if !message.isResponseTo(id) {
			if onNotification != nil {
				if err := onNotification(message); err != nil {
					return nil, err
				}
			}
			continue
		}
		if message.Error != nil {
			return nil, errors.New(message.Error.Message)
		}
		return message.Result, nil
	}
}

func emitAppServerEvent(ctx context.Context, execution relay.Execution, provider string, message rpcMessage) {
	if execution.Emit == nil || message.Method == "" {
		return
	}
	eventType := strings.ReplaceAll(message.Method, "/", ".")
	var params any
	if len(message.Params) > 0 {
		_ = json.Unmarshal(message.Params, &params)
	}
	execution.Emit(ctx, "runtime."+provider+"."+eventType, params)
}

func belongsToMainTurn(data json.RawMessage, mainThreadID, mainTurnID string) bool {
	if len(data) == 0 {
		return true
	}
	var scope struct {
		ThreadID    string `json:"threadId"`
		ThreadIDAlt string `json:"thread_id"`
		TurnID      string `json:"turnId"`
		TurnIDAlt   string `json:"turn_id"`
		Turn        struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(data, &scope); err != nil {
		return true
	}
	tid := scope.ThreadID
	if tid == "" {
		tid = scope.ThreadIDAlt
	}
	if mainThreadID != "" && tid != "" && tid != mainThreadID {
		return false
	}
	turnID := scope.TurnID
	if turnID == "" {
		turnID = scope.TurnIDAlt
	}
	if turnID == "" {
		turnID = scope.Turn.ID
	}
	if mainTurnID != "" && turnID != "" && turnID != mainTurnID {
		return false
	}
	return true
}

func completedAgentMessage(data json.RawMessage) string {
	var params struct {
		Item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
	}
	_ = json.Unmarshal(data, &params)
	if params.Item.Type == "agentMessage" {
		return params.Item.Text
	}
	return ""
}

func appServerError(provider string, err error, stderr string) error {
	if detail := strings.TrimSpace(stderr); detail != "" {
		return fmt.Errorf("relay %s: %w: %s", provider, err, truncate(detail, 8192))
	}
	return fmt.Errorf("relay %s: %w", provider, err)
}
