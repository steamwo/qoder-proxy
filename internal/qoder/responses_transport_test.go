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
