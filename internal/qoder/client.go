package qoder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/steamwo/qoder-proxy/internal/credential"
	"github.com/steamwo/qoder-proxy/internal/protocol"
)

type QueueRetryPolicy struct {
	MaxRetries int
	MaxWait    time.Duration
}

type QueueInfo struct {
	Status            int
	Code              string
	ModelKey          string
	QueueCount        int
	QueueType         string
	RetryAfterSeconds int
	WaitTime          int
	ServiceAvailable  bool
	Message           string
}

type Client struct {
	HTTP             *http.Client
	Cred             credential.Credential
	Auth             *AuthState
	InferenceBaseURL string
	QueueRetry       QueueRetryPolicy
	UsageObserver    func(protocol.Usage)
	queueWait        func(context.Context, time.Duration) error
}

func NewClient(httpClient *http.Client, cred credential.Credential) *Client {
	return NewClientWithAuth(httpClient, NewAuthState(httpClient, cred))
}

func inferenceHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	clone := *client
	switch transport := client.Transport.(type) {
	case nil:
		if base, ok := http.DefaultTransport.(*http.Transport); ok {
			t := base.Clone()
			t.DisableCompression = true
			clone.Transport = t
		}
	case *http.Transport:
		t := transport.Clone()
		t.DisableCompression = true
		clone.Transport = t
	}
	return &clone
}

func NewClientWithAuth(httpClient *http.Client, auth *AuthState) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("QODER_PROXY_INFER_ENDPOINT")), "/")
	if baseURL == "" {
		baseURL = DefaultInferenceBaseURL
	}
	var cred credential.Credential
	if auth != nil {
		cred = auth.CredentialSnapshot()
	}
	return &Client{
		HTTP:             inferenceHTTPClient(httpClient),
		Cred:             cred,
		Auth:             auth,
		InferenceBaseURL: baseURL,
		QueueRetry:       QueueRetryPolicy{MaxRetries: 20, MaxWait: 10 * time.Minute},
		queueWait:        waitContext,
	}
}

func stableHash(parts ...any) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func shortStableHash(parts ...any) string {
	hash := stableHash(parts...)
	if len(hash) <= 16 {
		return hash
	}
	return hash[:16]
}

func (c *Client) Chat(ctx context.Context, req protocol.Request) (*http.Response, error) {
	return c.ChatWithQueue(ctx, req, nil)
}

// ChatWithQueue preserves one Qoder session, request-set identity, and final
// normalized model options across queue retries. A trustworthy client session
// key is reused across turns; when no such key is available, the public API
// request gets an isolated session.
func (c *Client) ChatWithQueue(ctx context.Context, req protocol.Request, onQueue func(QueueInfo) error) (*http.Response, error) {
	if len(messageImageURLs(req.Messages)) > 0 && !boolField(req.ModelConfig, "is_vl") {
		modelName := strings.TrimSpace(req.PublicModel)
		if modelName == "" {
			modelName = req.ModelID
		}
		return nil, &UpstreamError{
			HTTPStatus:  http.StatusBadRequest,
			QoderStatus: http.StatusBadRequest,
			PublicCode:  "unsupported_image_input",
			Type:        "invalid_request_error",
			Message:     fmt.Sprintf("model %q does not support image input", modelName),
		}
	}

	policy := c.QueueRetry
	if policy.MaxRetries < 0 {
		policy.MaxRetries = 0
	}
	if policy.MaxWait <= 0 {
		policy.MaxWait = 10 * time.Minute
	}
	waitFn := c.queueWait
	if waitFn == nil {
		waitFn = waitContext
	}
	sessionID, err := sessionIDForRequest(req)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	for attempt := 0; ; attempt++ {
		resp, err := c.doChatAttempt(ctx, req, sessionID, attempt)
		if err != nil {
			return nil, err
		}
		info, queued, err := inspectQueueResponse(resp)
		if err != nil {
			resp.Body.Close()
			return nil, err
		}
		if !queued {
			return resp, nil
		}
		resp.Body.Close()
		if info.RetryAfterSeconds <= 0 {
			info.RetryAfterSeconds = 30
		}
		slog.Info("qoder queued",
			"model", req.PublicModel,
			"upstream_model", req.ModelID,
			"reasoning_effort", effectiveReasoningLabel(req.ReasoningEffort),
			"context_window", effectiveContextWindowLabel(req.ContextWindow),
			"attempt", attempt+1,
			"queue_type", info.QueueType,
			"queue_count", info.QueueCount,
			"retry_after_seconds", info.RetryAfterSeconds,
			"wait_time", info.WaitTime,
			"service_available", info.ServiceAvailable,
		)
		if onQueue != nil {
			if err := onQueue(info); err != nil {
				return nil, err
			}
		}
		if attempt >= policy.MaxRetries {
			return nil, fmt.Errorf("Qoder queue retry limit reached after %d retries: %s", policy.MaxRetries, info.Message)
		}
		delay := time.Duration(info.RetryAfterSeconds) * time.Second
		if time.Since(started)+delay > policy.MaxWait {
			return nil, fmt.Errorf("Qoder queue wait limit reached after %s: %s", time.Since(started).Round(time.Second), info.Message)
		}
		if err := waitFn(ctx, delay); err != nil {
			return nil, err
		}
	}
}

func waitContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// doChatAttempt emits the final normalized effort/context values and task
// identity beside both upstream request and response events. attempt is
// zero-based; attempts after the first are explicitly marked is_retry for Qoder.
func (c *Client) doChatAttempt(ctx context.Context, req protocol.Request, sessionID string, attempt int) (*http.Response, error) {
	return c.doResponsesAttempt(ctx, req, sessionID, attempt)
}

func messageImageURLs(messages []map[string]any) []string {
	var out []string
	for _, message := range messages {
		out = append(out, contentImageURLs(message["content"])...)
	}
	return out
}

// latestUserImageURLs returns compatibility attachment metadata for the active
// input segment only. The canonical messages already retain every historical
// image. For an initial/user turn this is the user content after the most recent
// assistant message; for an agent tool round it is the trailing tool/user input
// after the assistant tool call. This avoids re-sending an older user image as
// a top-level attachment on every subsequent tool round.
func latestUserImageURLs(messages []map[string]any) []string {
	lastAssistant := -1
	for i := len(messages) - 1; i >= 0; i-- {
		role, _ := messages[i]["role"].(string)
		if strings.EqualFold(strings.TrimSpace(role), "assistant") {
			lastAssistant = i
			break
		}
	}
	out := make([]string, 0)
	for i := lastAssistant + 1; i < len(messages); i++ {
		role, _ := messages[i]["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "user" && role != "tool" {
			continue
		}
		out = append(out, contentImageURLs(messages[i]["content"])...)
	}
	return out
}

func contentImageURLs(content any) []string {
	var parts []any
	switch value := content.(type) {
	case []any:
		parts = value
	case []map[string]any:
		parts = make([]any, 0, len(value))
		for _, part := range value {
			parts = append(parts, part)
		}
	default:
		return nil
	}
	out := make([]string, 0)
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if imageURL := contentPartImageURL(part); imageURL != "" {
			out = append(out, imageURL)
		}
	}
	return out
}

func contentPartImageURL(part map[string]any) string {
	if strings.ToLower(strings.TrimSpace(fmt.Sprint(part["type"]))) != "image_url" {
		return ""
	}
	switch image := part["image_url"].(type) {
	case string:
		return strings.TrimSpace(image)
	case map[string]any:
		if url, _ := image["url"].(string); url != "" {
			return strings.TrimSpace(url)
		}
	}
	return ""
}

func nullableImageURLs(imageURLs []string) any {
	if len(imageURLs) == 0 {
		return nil
	}
	return imageURLs
}

func jsonSize(value any) int {
	data, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return len(data)
}

func imageTransportBytes(imageURLs []string) int {
	total := 0
	for _, imageURL := range imageURLs {
		total += len(imageURL)
	}
	return total
}

func sourceProtocolLabel(value string) string {
	if strings.TrimSpace(value) == "" {
		return "unknown"
	}
	return value
}

// effectiveReasoningLabel makes the upstream automatic behavior explicit instead of leaving logs blank.
// effectiveReasoningLabel 将上游自动行为明确标为 auto，避免日志留空造成歧义。
func effectiveReasoningLabel(effort string) string {
	if strings.TrimSpace(effort) == "" {
		return "auto"
	}
	return effort
}

func effectiveContextWindowLabel(tokens int) any {
	if tokens <= 0 {
		return "auto"
	}
	return tokens
}

func messageRoles(messages []map[string]any) []string {
	roles := make([]string, 0, len(messages))
	for _, message := range messages {
		role, _ := message["role"].(string)
		roles = append(roles, role)
	}
	return roles
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
