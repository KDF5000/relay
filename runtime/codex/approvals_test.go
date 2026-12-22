package codex

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/KDF5000/relay"
)

type approvalBrokerFunc func(context.Context, relay.InteractionRequest) (json.RawMessage, error)

func (f approvalBrokerFunc) Request(ctx context.Context, req relay.InteractionRequest) (json.RawMessage, error) {
	return f(ctx, req)
}

func TestAppServerApprovalDecisions(t *testing.T) {
	for _, test := range []struct {
		name, method, decisions, response, want string
	}{
		{"Trae string ID", "item/commandExecution/requestApproval", `["accept","cancel"]`, `{"approved":true,"optionId":"accept"}`, "accept"},
		{"reject", "item/commandExecution/requestApproval", `["accept","decline","cancel"]`, `{"approved":false}`, "decline"},
		{"file change", "item/fileChange/requestApproval", `null`, `{"approved":true}`, "accept"},
		{"persistent grant rejected", "item/commandExecution/requestApproval", `["acceptForSession","cancel"]`, `{"approved":true,"optionId":"acceptForSession"}`, "cancel"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			broker := approvalBrokerFunc(func(_ context.Context, req relay.InteractionRequest) (json.RawMessage, error) {
				calls++
				if req.Kind != relay.InteractionApproval || req.Prompt == "" {
					t.Fatalf("unexpected approval request: %+v", req)
				}
				return json.RawMessage(test.response), nil
			})
			message := rpcMessage{ID: json.RawMessage(`"server-3"`), Method: test.method, Params: json.RawMessage(`{"command":"cat README.md","availableDecisions":` + test.decisions + `}`)}
			var actual any
			err := respondAppServerApproval(context.Background(), broker, message, func(value any) error { actual = value; return nil })
			if err != nil || calls != 1 {
				t.Fatalf("approval calls=%d, err=%v", calls, err)
			}
			raw, _ := json.Marshal(actual)
			if got, want := string(raw), `{"id":"server-3","result":{"decision":"`+test.want+`"}}`; got != want {
				t.Fatalf("response = %s, want %s", got, want)
			}
		})
	}
}
