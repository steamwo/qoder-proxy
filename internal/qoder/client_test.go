package qoder

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/steamwo/qoder-proxy/internal/credential"
	"github.com/steamwo/qoder-proxy/internal/protocol"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func decodeQoderBodyForTest(t *testing.T, body []byte) []byte {
	t.Helper()
	if len(body) == 0 {
		t.Fatal("empty qoder request body")
	}
	if json.Valid(body) {
		return body
	}

	reverse := [256]byte{}
	seen := [256]bool{}
	for i := 0; i < len(qoderStdAlphabet); i++ {
		reverse[qoderCustomAlphabet[i]] = qoderStdAlphabet[i]
		seen[qoderCustomAlphabet[i]] = true
	}
	reverse['$'] = '='
	seen['$'] = true

	rearranged := make([]byte, len(body))
	for i, ch := range body {
		if seen[ch] {
			rearranged[i] = reverse[ch]
		} else {
			rearranged[i] = ch
		}
	}
	n := len(rearranged)
	a := n / 3
	std := append([]byte{}, rearranged[n-a:]...)
	std = append(std, rearranged[a:n-a]...)
	std = append(std, rearranged[:a]...)
	decoded, err := base64.StdEncoding.DecodeString(string(std))
	if err != nil {
		t.Fatalf("decode qoder body: %v", err)
	}
	return decoded
}

func TestChatUsesPlainResponsesRequestWhenToolsOmitted(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != ResponsesPath {
			t.Fatalf("path=%s want %s", r.URL.Path, ResponsesPath)
		}
		if r.URL.Query().Get("AgentId") != DefaultAgent {
			t.Fatalf("AgentId=%q", r.URL.Query().Get("AgentId"))
		}
		if r.URL.Query().Get("Encode") != "" {
			t.Fatalf("legacy Encode leaked into Responses URL: %s", r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer token" {
			t.Fatalf("Authorization=%q", got)
		}
		if got := r.Header.Get("Cosy-Key"); got != "" {
			t.Fatalf("legacy Cosy-Key leaked into Responses request: %q", got)
		}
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
		PublicModel: "Display", ModelID: "model-id",
		ModelConfig: map[string]any{"key": "model-id", "max_output_tokens": 1024},
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if body["model"] != "model-id" || body["stream"] != true || body["store"] != false {
		t.Fatalf("responses body=%#v", body)
	}
	if _, exists := body["tools"]; exists {
		t.Fatalf("empty tools should be omitted: %#v", body["tools"])
	}
}

func TestChatWithQueueRetries10605AndReplaysSuccess(t *testing.T) {
	queuePayload, _ := json.Marshal(map[string]any{
		"isQueued": true, "modelKey": "model-id", "queueCount": 42,
		"queueType": "slow", "retryAfterSeconds": 30, "serviceAvailable": true, "waitTime": 90,
	})
	queueMiddle, _ := json.Marshal(map[string]any{"code": "10605", "message": string(queuePayload)})
	queueBody, _ := json.Marshal(map[string]any{"code": 403, "message": string(queueMiddle)})
	queueEnvelope, _ := json.Marshal(map[string]any{"statusCodeValue": 403, "body": string(queueBody)})
	successInner := `{"model":"model-id","choices":[{"delta":{"content":"ok"},"finish_reason":null}]}`
	successEnvelope, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": successInner})

	calls := 0
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		body := "data: " + string(successEnvelope) + "\n\n"
		if calls == 1 {
			body = "data: " + string(queueEnvelope) + "\n\n"
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	c.QueueRetry = QueueRetryPolicy{MaxRetries: 2, MaxWait: time.Minute}
	var waited time.Duration
	c.queueWait = func(ctx context.Context, d time.Duration) error { waited += d; return nil }
	var queued []QueueInfo
	resp, err := c.ChatWithQueue(context.Background(), protocol.Request{
		PublicModel: "Display", ModelID: "model-id", ModelConfig: map[string]any{"key": "model-id", "max_output_tokens": 1024},
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	}, func(info QueueInfo) error { queued = append(queued, info); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
	if len(queued) != 1 || queued[0].Code != "10605" || queued[0].QueueCount != 42 || queued[0].RetryAfterSeconds != 30 {
		t.Fatalf("queued=%#v", queued)
	}
	if waited != 30*time.Second {
		t.Fatalf("waited=%s", waited)
	}
	if !strings.Contains(string(got), `\\"content\\":\\"ok\\"`) {
		t.Fatalf("successful first frame not replayed: %s", got)
	}
}

func TestChatWithQueueReturnsTypedInsufficientQuotaBeforeStreaming(t *testing.T) {
	quotaBody, _ := json.Marshal(map[string]any{"code": 112, "message": `{"pricingUrl":"https://qoder.com/pricing?client=qoder"}`})
	quotaEnvelope, _ := json.Marshal(map[string]any{"statusCodeValue": 403, "body": string(quotaBody)})
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + string(quotaEnvelope) + "\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	resp, err := c.ChatWithQueue(context.Background(), protocol.Request{
		PublicModel: "Display", ModelID: "model-id", ModelConfig: map[string]any{"key": "model-id", "max_output_tokens": 1024},
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	}, nil)
	if resp != nil {
		resp.Body.Close()
		t.Fatal("expected no response for quota rejection")
	}
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) {
		t.Fatalf("expected UpstreamError, got %T: %v", err, err)
	}
	if upstreamErr.HTTPStatus != http.StatusTooManyRequests || upstreamErr.PublicCode != "insufficient_quota" || upstreamErr.Type != "insufficient_quota" {
		t.Fatalf("unexpected upstream error: %#v", upstreamErr)
	}
}

func TestChatSendsReasoningEffort(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(decodeQoderBodyForTest(t, b), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Reason Model", ModelID: "reason-id",
		ModelConfig: map[string]any{"key": "reason-id", "max_output_tokens": 1024, "is_reasoning": true},
		ReasoningEffort: "high",
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	reasoning, ok := body["reasoning"].(map[string]any)
	if !ok || reasoning["effort"] != "high" {
		t.Fatalf("reasoning=%#v", body["reasoning"])
	}
}

func TestChatOmitsReasoningEffortWhenNormalizedAway(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(decodeQoderBodyForTest(t, b), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Plain Model", ModelID: "plain-id",
		ModelConfig: map[string]any{"key": "plain-id", "max_output_tokens": 1024},
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, exists := body["reasoning"]; exists {
		t.Fatalf("reasoning leaked into Responses payload: %#v", body["reasoning"])
	}
}

func TestChatUsesBearerResponsesHeadersAndVerifiedEndpoint(t *testing.T) {
	var auths, hosts, paths []string
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if got := r.Header.Get("Accept-Encoding"); got != "" {
			t.Fatalf("inference request leaked Accept-Encoding=%q", got)
		}
		if got := r.Header.Get("Cosy-Key"); got != "" {
			t.Fatalf("legacy infer signing header leaked: %q", got)
		}
		if r.Header.Get("X-Request-Id") == "" || r.Header.Get("X-Session-Id") == "" || r.Header.Get("X-Request-Set-Id") == "" {
			t.Fatalf("missing attribution headers: %#v", r.Header)
		}
		auths = append(auths, r.Header.Get("Authorization"))
		hosts = append(hosts, r.URL.Host)
		paths = append(paths, r.URL.Path)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	req := protocol.Request{
		PublicModel: "Display", ModelID: "model-id",
		ModelConfig: map[string]any{"key": "model-id", "source": "system", "max_output_tokens": 1024},
		ClientSessionKey: "thread-1",
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	}
	for i := 0; i < 2; i++ {
		resp, err := c.Chat(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if len(auths) != 2 || auths[0] != "Bearer token" || auths[1] != "Bearer token" {
		t.Fatalf("Authorization values=%#v", auths)
	}
	if hosts[0] != "api2.qoder.sh" || paths[0] != ResponsesPath {
		t.Fatalf("host/path=%s%s", hosts[0], paths[0])
	}
}

func TestChatUsesStringContextLengthMetadata(t *testing.T) {
	var body map[string]any
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(decodeQoderBodyForTest(t, b), &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	c := NewClient(hc, credential.Credential{Token: "token", UserID: "u1", MachineID: "m1"})
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Display", ModelID: "model-id", ContextWindow: 262144,
		ModelConfig: map[string]any{"key": "model-id", "max_output_tokens": 1024},
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	metadata := body["metadata"].(map[string]any)
	if got := metadata["context_length"]; got != "262144" {
		t.Fatalf("context_length=%#v", got)
	}
}

func TestChatRetriesInitial401AfterForceRefresh(t *testing.T) {
	var inferBodies []string
	var authorizations []string
	var refreshCalls int
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/v1/deviceToken/refresh":
			refreshCalls++
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"device_token":"new-token","refresh_token":"new-refresh","expires_in":7200}`)), Request: r}, nil
		case "/api/v1/userinfo":
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"u1","organization_id":"org-1","organization_tags":["team"],"data_policy_agreed":true}`)), Request: r}, nil
		case ResponsesPath:
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			inferBodies = append(inferBodies, string(raw))
			authorizations = append(authorizations, r.Header.Get("Authorization"))
			if len(inferBodies) == 1 {
				return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"expired","type":"authentication_error"}}`)), Request: r}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
		default:
			t.Fatalf("unexpected request %s", r.URL.String())
			return nil, nil
		}
	})}
	c := NewClient(hc, credential.Credential{
		Token: "old-token", RefreshToken: "old-refresh", UserID: "u1", MachineID: "m1",
		RuntimeProfileVersion: currentRuntimeProfileVersion,
		ExpiresAt: time.Now().Add(2 * time.Hour).Unix(),
	})
	resp, err := c.Chat(context.Background(), protocol.Request{
		PublicModel: "Display", ModelID: "model-id",
		ModelConfig: map[string]any{"key": "model-id", "source": "system", "max_output_tokens": 1024},
		Messages: []map[string]any{{"role": "user", "content": "hello"}}, LastUserText: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if refreshCalls != 1 || len(inferBodies) != 2 {
		t.Fatalf("refresh=%d inference attempts=%d", refreshCalls, len(inferBodies))
	}
	if inferBodies[0] != inferBodies[1] {
		t.Fatal("401 retry changed Responses JSON body")
	}
	if authorizations[0] != "Bearer old-token" || authorizations[1] != "Bearer new-token" {
		t.Fatalf("authorization was not rebuilt after refresh: %#v", authorizations)
	}
}
