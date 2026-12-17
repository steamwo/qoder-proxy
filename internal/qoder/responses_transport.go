package qoder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/steamwo/qoder-proxy/internal/credential"
	"github.com/steamwo/qoder-proxy/internal/protocol"
)

// doResponsesAttempt implements the qodercli >= 1.1.92 inference transport.
// Main-model inference is plain JSON over /api/v1/responses with Bearer auth;
// legacy Encode=1/COSY inference signing remains available only to legacy code.
func (c *Client) doResponsesAttempt(ctx context.Context, req protocol.Request, sessionID string, attempt int) (*http.Response, error) {
	modelConfig := cloneMap(req.ModelConfig)
	maxOutput := intField(modelConfig, "max_output_tokens")
	if maxOutput <= 0 {
		maxOutput = 32768
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 || maxTokens > maxOutput {
		maxTokens = maxOutput
	}

	normalizedReq := req
	normalizedReq.Messages = trimMessageImages(req.Messages, maxQoderHistoryImages)

	requestSetID := requestSetIDForRequest(normalizedReq, sessionID)
	requestID, err := randomUUID()
	if err != nil {
		return nil, err
	}
	businessID, err := randomUUID()
	if err != nil {
		return nil, err
	}
	chatRecordID := stableHash("qoder-responses-record", sessionID, normalizedReq.ModelID, normalizedReq.Messages, normalizedReq.Tools, maxTokens, normalizedReq.ReasoningEffort, normalizedReq.ContextWindow)

	body := buildResponsesBody(normalizedReq, maxTokens, businessID)
	plainBody, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	baseURL := strings.TrimRight(strings.TrimSpace(c.InferenceBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultInferenceBaseURL
	}
	u, err := url.Parse(baseURL + ResponsesPath)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("AgentId", DefaultAgent)
	u.RawQuery = q.Encode()
	requestURL := u.String()

	cred, err := c.responseCredential(ctx)
	if err != nil {
		return nil, err
	}
	newRequest := func(token string) (*http.Request, error) {
		httpReq, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(plainBody))
		if requestErr != nil {
			return nil, requestErr
		}
		httpReq.Header = responsesHeaders(token, requestID, sessionID, requestSetID)
		httpReq.Header["User-Agent"] = []string{""}
		return httpReq, nil
	}

	httpReq, err := newRequest(cred.Token)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}

	authRetried := false
	if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.Auth != nil {
		if refreshErr := c.Auth.ForceRefresh(ctx); refreshErr == nil {
			resp.Body.Close()
			refreshed, credErr := c.Auth.Credential(ctx)
			if credErr != nil {
				return nil, credErr
			}
			retryReq, requestErr := newRequest(refreshed.Token)
			if requestErr != nil {
				return nil, requestErr
			}
			resp, err = c.HTTP.Do(retryReq)
			if err != nil {
				return nil, err
			}
			authRetried = true
		} else {
			slog.Warn("qoder responses 401 token refresh failed", "error", refreshErr)
		}
	}

	slog.Info("qoder response",
		"operation", "responses",
		"protocol", sourceProtocolLabel(req.SourceProtocol),
		"model", req.PublicModel,
		"upstream_model", req.ModelID,
		"attempt", attempt+1,
		"session_id", sessionID,
		"request_set_id", requestSetID,
		"chat_record_id", chatRecordID,
		"reasoning_effort", effectiveReasoningLabel(req.ReasoningEffort),
		"context_window", effectiveContextWindowLabel(req.ContextWindow),
		"status", resp.StatusCode,
		"auth_retried", authRetried,
		"duration_ms", time.Since(started).Milliseconds(),
	)

	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, responsesHTTPError(resp, data)
	}

	resp.Body = observeUsageBody(resp.Body, func(usage protocol.Usage) {
		if c.UsageObserver != nil {
			c.UsageObserver(usage)
		}
	})
	return resp, nil
}

func (c *Client) responseCredential(ctx context.Context) (credential.Credential, error) {
	if c.Auth != nil {
		return c.Auth.Credential(ctx)
	}
	if strings.TrimSpace(c.Cred.Token) == "" {
		return credential.Credential{}, fmt.Errorf("qoder credential has no access token")
	}
	return c.Cred, nil
}

func responsesHeaders(token, requestID, sessionID, requestSetID string) http.Header {
	h := make(http.Header)
	h.Set("Accept", "text/event-stream")
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	h.Set("Cosy-ClientType", "5")
	h.Set("Cosy-Version", ResponsesClientVersion)
	h.Set("X-Request-Id", requestID)
	if sessionID != "" {
		h.Set("X-Session-Id", sessionID)
	}
	if requestSetID != "" {
		h.Set("X-Request-Set-Id", requestSetID)
	}
	return h
}

func buildResponsesBody(req protocol.Request, maxTokens int, businessID string) map[string]any {
	metadata := map[string]any{
		"session_type":       "qodercli",
		"task_id":            DefaultTask,
		"business_id":        businessID,
		"business_type":      "agent",
		"business_sub_task":  DefaultTask,
		"business_model_key": req.ModelID,
	}
	if req.ContextWindow > 0 {
		metadata["context_length"] = strconv.Itoa(req.ContextWindow)
	}

	body := map[string]any{
		"model":    req.ModelID,
		"input":    responsesInput(req),
		"stream":   true,
		"store":    false,
		"metadata": metadata,
	}
	if maxTokens > 0 {
		body["max_output_tokens"] = maxTokens
	}
	if tools := responsesTools(req.Tools); len(tools) > 0 {
		body["tools"] = tools
		body["parallel_tool_calls"] = false
	}
	if effort := strings.TrimSpace(req.ReasoningEffort); effort != "" && effort != "none" {
		body["reasoning"] = map[string]any{"effort": effort}
	}
	return body
}

func responsesInput(req protocol.Request) []any {
	input := make([]any, 0, len(req.Messages)+2)
	if system := strings.TrimSpace(req.System); system != "" {
		input = append(input, map[string]any{
			"type": "message", "role": "developer", "content": system,
		})
	}

	validCallIDs := make(map[string]struct{})
	recoverableName, canRecoverName := uniqueResponsesToolName(req.Tools)

	for _, message := range req.Messages {
		role := strings.ToLower(responseString(message["role"]))
		switch role {
		case "tool":
			callID := responseString(message["tool_call_id"])
			if callID == "" {
				continue
			}
			if _, ok := validCallIDs[callID]; !ok {
				continue
			}
			input = append(input, map[string]any{
				"type": "function_call_output", "call_id": callID,
				"output": responsesContent(message["content"]),
			})
		case "assistant":
			if content := responsesContent(message["content"]); content != nil && content != "" {
				input = append(input, map[string]any{"type": "message", "role": "assistant", "content": content})
			}
			if calls, ok := message["tool_calls"].([]any); ok {
				for _, raw := range calls {
					call, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					fn, _ := call["function"].(map[string]any)
					callID := responseString(call["id"])
					if callID == "" {
						continue
					}
					name := responseString(fn["name"])
					if name == "" && canRecoverName {
						name = recoverableName
					}
					if name == "" {
						continue
					}
					input = append(input, map[string]any{
						"type": "function_call",
						"call_id": callID,
						"name": name,
						"arguments": responsesFunctionArguments(fn["arguments"]),
					})
					validCallIDs[callID] = struct{}{}
				}
			}
		case "system", "developer":
			if content := responsesContent(message["content"]); content != nil && content != "" {
				input = append(input, map[string]any{"type": "message", "role": "developer", "content": content})
			}
		default:
			if role == "" {
				role = "user"
			}
			input = append(input, map[string]any{
				"type": "message", "role": role, "content": responsesContent(message["content"]),
			})
		}
	}
	return input
}

func responseString(value any) string {
	s, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func responsesFunctionArguments(value any) string {
	switch v := value.(type) {
	case nil:
		return "{}"
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return "{}"
		}
		return v
	default:
		data, err := json.Marshal(v)
		if err != nil || len(data) == 0 {
			return "{}"
		}
		return string(data)
	}
}

func uniqueResponsesToolName(tools []any) (string, bool) {
	name := ""
	for _, raw := range responsesTools(tools) {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		candidate := responseString(tool["name"])
		if candidate == "" {
			continue
		}
		if name == "" {
			name = candidate
			continue
		}
		if candidate != name {
			return "", false
		}
	}
	return name, name != ""
}

func responsesContent(content any) any {
	switch value := content.(type) {
	case nil:
		return nil
	case string:
		return value
	case []any:
		out := make([]any, 0, len(value))
		for _, raw := range value {
			part, ok := raw.(map[string]any)
			if !ok {
				out = append(out, raw)
				continue
			}
			switch strings.ToLower(strings.TrimSpace(fmt.Sprint(part["type"]))) {
			case "text", "input_text", "output_text":
				if text := fmt.Sprint(part["text"]); text != "" && text != "<nil>" {
					out = append(out, map[string]any{"type": "input_text", "text": text})
				}
			case "image_url", "input_image":
				if imageURL := contentPartImageURL(part); imageURL != "" {
					out = append(out, map[string]any{"type": "input_image", "image_url": imageURL})
				} else if s, ok := part["image_url"].(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, map[string]any{"type": "input_image", "image_url": strings.TrimSpace(s)})
				}
			default:
				out = append(out, part)
			}
		}
		return out
	default:
		b, err := json.Marshal(value)
		if err == nil {
			return string(b)
		}
		return fmt.Sprint(value)
	}
}

func responsesTools(tools []any) []any {
	out := make([]any, 0, len(tools))
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(fmt.Sprint(tool["type"])) != "function" {
			continue
		}
		if fn, ok := tool["function"].(map[string]any); ok {
			name := strings.TrimSpace(fmt.Sprint(fn["name"]))
			if name == "" {
				continue
			}
			item := map[string]any{"type": "function", "name": name}
			for _, key := range []string{"description", "parameters", "strict"} {
				if value, exists := fn[key]; exists {
					item[key] = value
				}
			}
			out = append(out, item)
			continue
		}
		if name := strings.TrimSpace(fmt.Sprint(tool["name"])); name != "" {
			item := cloneMap(tool)
			item["type"] = "function"
			out = append(out, item)
		}
	}
	return out
}

func responsesHTTPError(resp *http.Response, data []byte) error {
	message := strings.TrimSpace(string(data))
	code := ""
	var payload map[string]any
	if json.Unmarshal(data, &payload) == nil {
		if er, ok := payload["error"].(map[string]any); ok {
			code = firstNonEmpty(stringValue(er["code"]), stringValue(er["type"]))
			message = firstNonEmpty(stringValue(er["message"]), message)
		} else {
			code, message = qoderErrorDetails(string(data), resp.StatusCode)
		}
	}
	upstreamErr := classifyUpstreamError(resp.StatusCode, code, message)
	requestID := firstNonEmpty(resp.Header.Get("X-Request-Id"), resp.Header.Get("Request-Id"))
	traceID := firstNonEmpty(resp.Header.Get("X-Trace-Id"), resp.Header.Get("Trace-Id"))
	if requestID != "" || traceID != "" {
		upstreamErr.Message = strings.TrimSpace(fmt.Sprintf("%s [request_id=%s trace_id=%s]", upstreamErr.Message, requestID, traceID))
	}
	return upstreamErr
}
