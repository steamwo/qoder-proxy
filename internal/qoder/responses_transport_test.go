package qoder

import (
	"testing"

	"github.com/steamwo/qoder-proxy/internal/protocol"
)

func TestBuildResponsesBodyUsesDeveloperSystemPlacement(t *testing.T) {
	body := buildResponsesBody(protocol.Request{
		ModelID: "model-id",
		System: "system one\n\nsystem two",
		Messages: []map[string]any{{"role": "user", "content": "hello"}},
	}, 1024, "business-1")

	if _, exists := body["instructions"]; exists {
		t.Fatalf("system prompt must not also be sent as top-level instructions: %#v", body["instructions"])
	}
	input := body["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("input=%#v", input)
	}
	developer := input[0].(map[string]any)
	if developer["type"] != "message" || developer["role"] != "developer" || developer["content"] != "system one\n\nsystem two" {
		t.Fatalf("developer message=%#v", developer)
	}
}

func TestBuildResponsesBodyFlattensFunctionTools(t *testing.T) {
	body := buildResponsesBody(protocol.Request{
		ModelID: "model-id",
		Messages: []map[string]any{{"role": "user", "content": "hello"}},
		Tools: []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "Read", "description": "read a file",
				"parameters": map[string]any{"type": "object"},
			},
		}},
	}, 1024, "business-1")

	if body["parallel_tool_calls"] != false {
		t.Fatalf("parallel_tool_calls=%#v", body["parallel_tool_calls"])
	}
	tools := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools=%#v", tools)
	}
	tool := tools[0].(map[string]any)
	if tool["type"] != "function" || tool["name"] != "Read" {
		t.Fatalf("tool=%#v", tool)
	}
	if _, exists := tool["function"]; exists {
		t.Fatalf("Chat Completions function wrapper leaked into Responses tool: %#v", tool)
	}
}

func TestBuildResponsesBodyConvertsToolHistory(t *testing.T) {
	body := buildResponsesBody(protocol.Request{
		ModelID: "model-id",
		Messages: []map[string]any{
			{"role": "user", "content": "inspect"},
			{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
				"id": "call_1", "type": "function",
				"function": map[string]any{"name": "Read", "arguments": `{"path":"README.md"}`},
			}}},
			{"role": "tool", "tool_call_id": "call_1", "content": "contents"},
		},
	}, 1024, "business-1")

	input := body["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("input=%#v", input)
	}
	call := input[1].(map[string]any)
	output := input[2].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call_1" || call["name"] != "Read" {
		t.Fatalf("function_call=%#v", call)
	}
	if output["type"] != "function_call_output" || output["call_id"] != "call_1" || output["output"] != "contents" {
		t.Fatalf("function_call_output=%#v", output)
	}
}


func TestBuildResponsesBodyDropsOrphanOutputForMissingToolName(t *testing.T) {
	body := buildResponsesBody(protocol.Request{
		ModelID: "model-id",
		Messages: []map[string]any{
			{"role": "user", "content": "inspect"},
			{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
				"id": "call_bad", "type": "function",
				"function": map[string]any{"name": "", "arguments": "{\"path\":\"README.md\"}"},
			}}},
			{"role": "tool", "tool_call_id": "call_bad", "content": "contents"},
			{"role": "user", "content": "continue"},
		},
	}, 1024, "business-1")

	input := body["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("input=%#v", input)
	}
	for _, raw := range input {
		item := raw.(map[string]any)
		if item["type"] == "function_call" || item["type"] == "function_call_output" {
			t.Fatalf("malformed tool history leaked into input: %#v", input)
		}
	}
	if input[1].(map[string]any)["content"] != "continue" {
		t.Fatalf("later user message was not preserved: %#v", input)
	}
}

func TestBuildResponsesBodyRecoversMissingToolNameFromSingleTool(t *testing.T) {
	body := buildResponsesBody(protocol.Request{
		ModelID: "model-id",
		Messages: []map[string]any{
			{"role": "user", "content": "inspect"},
			{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
				"id": "call_1", "type": "function",
				"function": map[string]any{"name": "", "arguments": "{\"path\":\"README.md\"}"},
			}}},
			{"role": "tool", "tool_call_id": "call_1", "content": "contents"},
		},
		Tools: []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "Read",
				"parameters": map[string]any{"type": "object"},
			},
		}},
	}, 1024, "business-1")

	input := body["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("input=%#v", input)
	}
	call := input[1].(map[string]any)
	output := input[2].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call_1" || call["name"] != "Read" {
		t.Fatalf("recovered function_call=%#v", call)
	}
	if output["type"] != "function_call_output" || output["call_id"] != "call_1" {
		t.Fatalf("function_call_output=%#v", output)
	}
}

func TestBuildResponsesBodyDropsToolCallWithoutID(t *testing.T) {
	body := buildResponsesBody(protocol.Request{
		ModelID: "model-id",
		Messages: []map[string]any{
			{"role": "user", "content": "inspect"},
			{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
				"id": "", "type": "function",
				"function": map[string]any{"name": "Read", "arguments": "{}"},
			}}},
			{"role": "tool", "tool_call_id": "", "content": "contents"},
			{"role": "user", "content": "continue"},
		},
		Tools: []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "Read",
				"parameters": map[string]any{"type": "object"},
			},
		}},
	}, 1024, "business-1")

	input := body["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("input=%#v", input)
	}
	for _, raw := range input {
		item := raw.(map[string]any)
		if item["type"] == "function_call" || item["type"] == "function_call_output" {
			t.Fatalf("missing call id leaked into input: %#v", input)
		}
	}
}

func TestBuildResponsesBodyKeepsValidCallWhenAnotherIsMalformed(t *testing.T) {
	body := buildResponsesBody(protocol.Request{
		ModelID: "model-id",
		Messages: []map[string]any{
			{"role": "user", "content": "inspect"},
			{"role": "assistant", "content": "", "tool_calls": []any{
				map[string]any{
					"id": "call_1", "type": "function",
					"function": map[string]any{"name": "Read", "arguments": "{}"},
				},
				map[string]any{
					"id": "call_2", "type": "function",
					"function": map[string]any{"name": "", "arguments": "{}"},
				},
			}},
			{"role": "tool", "tool_call_id": "call_1", "content": "read result"},
			{"role": "tool", "tool_call_id": "call_2", "content": "bad result"},
			{"role": "user", "content": "continue"},
		},
		Tools: []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{"name": "Read", "parameters": map[string]any{"type": "object"}},
			},
			map[string]any{
				"type": "function",
				"function": map[string]any{"name": "Write", "parameters": map[string]any{"type": "object"}},
			},
		},
	}, 1024, "business-1")

	input := body["input"].([]any)
	if len(input) != 4 {
		t.Fatalf("input=%#v", input)
	}
	call := input[1].(map[string]any)
	output := input[2].(map[string]any)
	if call["call_id"] != "call_1" || call["name"] != "Read" {
		t.Fatalf("valid function call changed: %#v", call)
	}
	if output["type"] != "function_call_output" || output["call_id"] != "call_1" {
		t.Fatalf("valid function output changed: %#v", output)
	}
	for _, raw := range input {
		item := raw.(map[string]any)
		if item["call_id"] == "call_2" {
			t.Fatalf("malformed call/output leaked into input: %#v", input)
		}
	}
}

func TestResponsesHeaders(t *testing.T) {
	h := responsesHeaders(" token ", "request-id", "session-id", "request-set-id")
	want := map[string]string{
		"Accept":            "text/event-stream",
		"Content-Type":      "application/json",
		"Authorization":     "Bearer token",
		"Cosy-ClientType":   "5",
		"Cosy-Version":      "1.1.114",
		"X-Request-Id":      "request-id",
		"X-Session-Id":      "session-id",
		"X-Request-Set-Id":  "request-set-id",
	}
	for key, expected := range want {
		if got := h.Get(key); got != expected {
			t.Errorf("%s = %q, want %q", key, got, expected)
		}
	}
}

func TestResponsesHeadersOmitOptionalIDsWhenEmpty(t *testing.T) {
	h := responsesHeaders("token", "request-id", "", "")
	for _, key := range []string{"X-Session-Id", "X-Request-Set-Id"} {
		if _, exists := h[key]; exists {
			t.Errorf("%s should be omitted when empty, got %#v", key, h[key])
		}
	}
}
