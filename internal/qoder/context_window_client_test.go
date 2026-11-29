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

func TestChatSendsContextWindowMetadata(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(decodeQoderBodyForTest(t, b), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Context Model", ModelID: "context-id",
		ModelConfig: map[string]any{"key": "context-id", "max_output_tokens": 1024},
		ContextWindow: 1000000,
		Messages: []map[string]any{{"role": "user", "content": "hello"}},
		LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	metadata, ok := body["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("metadata=%#v", body["metadata"])
	}
	if got := metadata["context_length"]; got != "1000000" {
		t.Fatalf("context_length=%#v metadata=%#v", got, metadata)
	}
}

func TestChatOmitsContextWindowMetadataInAutoMode(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(decodeQoderBodyForTest(t, b), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Context Model", ModelID: "context-id",
		ModelConfig: map[string]any{"key": "context-id", "max_output_tokens": 1024},
		Messages: []map[string]any{{"role": "user", "content": "hello"}},
		LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	metadata := body["metadata"].(map[string]any)
	if _, exists := metadata["context_length"]; exists {
		t.Fatalf("context_length must be omitted in auto mode: %#v", metadata)
	}
}
