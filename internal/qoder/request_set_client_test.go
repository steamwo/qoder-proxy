package qoder

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/steamwo/qoder-proxy/internal/credential"
	"github.com/steamwo/qoder-proxy/internal/protocol"
)

func TestChatKeepsSessionAndRequestSetAcrossToolContinuation(t *testing.T) {
	type seenRequest struct {
		sessionID    string
		requestSetID string
		requestID    string
		body         map[string]any
	}
	var seen []seenRequest
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(decodeQoderBodyForTest(t, raw), &body); err != nil {
			t.Fatal(err)
		}
		seen = append(seen, seenRequest{
			sessionID: r.Header.Get("X-Session-Id"), requestSetID: r.Header.Get("X-Request-Set-Id"),
			requestID: r.Header.Get("X-Request-Id"), body: body,
		})
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	client := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})

	base := protocol.Request{
		PublicModel: "Lite", ModelID: "lite",
		ModelConfig: map[string]any{"key": "lite", "max_output_tokens": 4096},
		MaxTokens: 4096, ClientSessionKey: "claude-code/session/session-123",
		Messages: []map[string]any{{"role": "user", "content": "analyze project"}}, LastUserText: "analyze project",
	}
	resp, err := client.Chat(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	continuation := base
	continuation.Messages = []map[string]any{
		{"role": "user", "content": "analyze project"},
		{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
			"id": "call_1", "type": "function", "function": map[string]any{"name": "Read", "arguments": `{"file_path":"README.md"}`},
		}}},
		{"role": "tool", "tool_call_id": "call_1", "content": "contents"},
	}
	resp, err = client.Chat(context.Background(), continuation)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	newTask := continuation
	newTask.Messages = append(append([]map[string]any{}, continuation.Messages...), map[string]any{"role": "user", "content": "now fix it"})
	newTask.LastUserText = "now fix it"
	resp, err = client.Chat(context.Background(), newTask)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if len(seen) != 3 {
		t.Fatalf("requests=%d", len(seen))
	}
	first, second, third := seen[0], seen[1], seen[2]
	if first.sessionID == "" || first.sessionID != second.sessionID || second.sessionID != third.sessionID {
		t.Fatalf("session IDs=%q %q %q", first.sessionID, second.sessionID, third.sessionID)
	}
	if first.requestSetID != second.requestSetID {
		t.Fatalf("tool continuation changed request set: %q != %q", first.requestSetID, second.requestSetID)
	}
	if second.requestSetID == third.requestSetID {
		t.Fatalf("new user task reused request set: %q", third.requestSetID)
	}
	if first.requestID == second.requestID || second.requestID == third.requestID {
		t.Fatalf("wire request IDs must be unique: %q %q %q", first.requestID, second.requestID, third.requestID)
	}

	input, _ := second.body["input"].([]any)
	var sawCall, sawOutput bool
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		switch item["type"] {
		case "function_call":
			sawCall = item["call_id"] == "call_1" && item["name"] == "Read"
		case "function_call_output":
			sawOutput = item["call_id"] == "call_1" && item["output"] == "contents"
		}
	}
	if !sawCall || !sawOutput {
		t.Fatalf("Responses tool continuation not preserved: %#v", input)
	}
}
