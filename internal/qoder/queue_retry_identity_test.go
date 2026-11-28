package qoder

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/steamwo/qoder-proxy/internal/credential"
	"github.com/steamwo/qoder-proxy/internal/protocol"
)

func TestQueueRetryKeepsResponsesTaskIdentity(t *testing.T) {
	queuePayload, _ := json.Marshal(map[string]any{"isQueued": true, "retryAfterSeconds": 1})
	queueMiddle, _ := json.Marshal(map[string]any{"code": "10605", "message": string(queuePayload)})
	queueBody, _ := json.Marshal(map[string]any{"code": 403, "message": string(queueMiddle)})
	queueEnvelope, _ := json.Marshal(map[string]any{"statusCodeValue": 403, "body": string(queueBody)})
	successEnvelope, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`})

	type identity struct{ session, requestSet, request string }
	var ids []identity
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, _ = io.ReadAll(r.Body)
		ids = append(ids, identity{
			session: r.Header.Get("X-Session-Id"),
			requestSet: r.Header.Get("X-Request-Set-Id"),
			request: r.Header.Get("X-Request-Id"),
		})
		frame := successEnvelope
		if len(ids) == 1 {
			frame = queueEnvelope
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + string(frame) + "\n\n")), Request: r}, nil
	})}
	client := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	client.QueueRetry = QueueRetryPolicy{MaxRetries: 1, MaxWait: time.Minute}
	client.queueWait = func(context.Context, time.Duration) error { return nil }

	resp, err := client.Chat(context.Background(), protocol.Request{
		PublicModel: "Lite", ModelID: "lite",
		ModelConfig: map[string]any{"key": "lite", "max_output_tokens": 1024},
		MaxTokens: 1024, ClientSessionKey: "claude-code/session/session-123",
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if len(ids) != 2 {
		t.Fatalf("calls=%d", len(ids))
	}
	if ids[0].session == "" || ids[0].session != ids[1].session {
		t.Fatalf("session changed across retry: %#v", ids)
	}
	if ids[0].requestSet == "" || ids[0].requestSet != ids[1].requestSet {
		t.Fatalf("request set changed across retry: %#v", ids)
	}
	if ids[0].request == "" || ids[0].request == ids[1].request {
		t.Fatalf("wire request ID must be unique across retry: %#v", ids)
	}
}
