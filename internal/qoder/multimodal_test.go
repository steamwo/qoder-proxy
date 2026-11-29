package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/steamwo/qoder-proxy/internal/credential"
	"github.com/steamwo/qoder-proxy/internal/protocol"
)

func TestChatKeepsImagesInsideResponsesInput(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(decodeQoderBodyForTest(t, raw), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	images := []string{"data:image/png;base64,YWJj", "https://example.com/cat.jpg"}
	messages := []map[string]any{{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": "describe"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": images[0]}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": images[1]}},
		},
	}}
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Vision Model", ModelID: "vision-id",
		ModelConfig: map[string]any{"key": "vision-id", "max_output_tokens": 1024, "is_vl": true},
		SourceProtocol: "openai_responses", Messages: messages, LastUserText: "describe",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if _, exists := body["image_urls"]; exists {
		t.Fatalf("legacy image_urls leaked into Responses payload: %#v", body["image_urls"])
	}
	input := body["input"].([]any)
	user := input[0].(map[string]any)
	parts := user["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("content=%#v", parts)
	}
	for i, want := range images {
		part := parts[i+1].(map[string]any)
		if part["type"] != "input_image" || part["image_url"] != want {
			t.Fatalf("image part[%d]=%#v want %q", i, part, want)
		}
	}
}

func TestChatKeepsHistoricalImageInResponsesHistory(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(decodeQoderBodyForTest(t, raw), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	messages := []map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "first"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/old.png"}},
		}},
		{"role": "assistant", "content": "noted"},
		{"role": "user", "content": "second"},
	}
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Vision Model", ModelID: "vision-id",
		ModelConfig: map[string]any{"key": "vision-id", "is_vl": true}, Messages: messages,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	input := body["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("input=%#v", input)
	}
	first := input[0].(map[string]any)
	parts := first["content"].([]any)
	if parts[1].(map[string]any)["image_url"] != "https://example.com/old.png" {
		t.Fatalf("historical image lost: %#v", first)
	}
	if input[2].(map[string]any)["content"] != "second" {
		t.Fatalf("latest user changed: %#v", input[2])
	}
}

func TestChatProjectsToolResultImageIntoFunctionOutput(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(decodeQoderBodyForTest(t, raw), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	messages := []map[string]any{
		{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "inspect this"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/original.png"}},
		}},
		{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
			"id": "call_1", "type": "function", "function": map[string]any{"name": "screenshot", "arguments": "{}"},
		}}},
		{"role": "tool", "tool_call_id": "call_1", "content": []any{
			map[string]any{"type": "text", "text": "latest screenshot"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,dG9vbA=="}},
		}},
	}
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Vision Model", ModelID: "vision-id",
		ModelConfig: map[string]any{"key": "vision-id", "is_vl": true}, Messages: messages,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	input := body["input"].([]any)
	var output map[string]any
	for _, raw := range input {
		item := raw.(map[string]any)
		if item["type"] == "function_call_output" {
			output = item
			break
		}
	}
	if output == nil || output["call_id"] != "call_1" {
		t.Fatalf("function output=%#v", output)
	}
	parts := output["output"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["image_url"] != "data:image/png;base64,dG9vbA==" {
		t.Fatalf("tool output parts=%#v", parts)
	}
}

func TestChatRejectsImagesForNonVisionModel(t *testing.T) {
	called := false
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("transport must not be called")
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Text Model", ModelID: "text-id",
		ModelConfig: map[string]any{"key": "text-id", "is_vl": false},
		Messages: []map[string]any{{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "describe"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/cat.jpg"}},
		}}},
	})
	if resp != nil {
		resp.Body.Close()
		t.Fatal("expected no response for unsupported image input")
	}
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) {
		t.Fatalf("expected UpstreamError, got %T: %v", err, err)
	}
	if upstreamErr.HTTPStatus != http.StatusBadRequest || upstreamErr.PublicCode != "unsupported_image_input" || upstreamErr.Type != "invalid_request_error" {
		t.Fatalf("unexpected error: %#v", upstreamErr)
	}
	if !strings.Contains(upstreamErr.Message, `model "Text Model" does not support image input`) {
		t.Fatalf("message=%q", upstreamErr.Message)
	}
	if called {
		t.Fatal("non-vision image request reached upstream transport")
	}
}

func TestRequestSetIDChangesWithInlineImages(t *testing.T) {
	request := func(url string) protocol.Request {
		return protocol.Request{ModelID: "vision-id", Messages: []map[string]any{{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "describe"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}},
		}}}}
	}
	if requestSetIDForRequest(request("https://example.com/a.png"), "session") == requestSetIDForRequest(request("https://example.com/b.png"), "session") {
		t.Fatal("different inline image inputs reused request_set_id")
	}
}
