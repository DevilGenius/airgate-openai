package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
	"github.com/gorilla/websocket"
)

var nativeOAuthLocks [128]sync.Mutex

func (g *OpenAIGateway) nativeOAuthCredentials(ctx context.Context, req execution.Request) (map[string]string, error) {
	id, err := strconv.ParseInt(req.Account.ID, 10, 64)
	if err != nil || id <= 0 {
		return nil, errors.New("invalid account identity")
	}
	lock := &nativeOAuthLocks[id%int64(len(nativeOAuthLocks))]
	lock.Lock()
	defer lock.Unlock()
	credentials := maps.Clone(req.Account.Credentials)
	expiry := credentials["access_token_expires_at"]
	// Subscription/session expiry is not access-token expiry. JWT exp is used
	// only to schedule refresh, never as proof of authorization.
	if parts := strings.Split(credentials["access_token"], "."); len(parts) == 3 {
		if raw, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Exp int64 `json:"exp"`
			}
			if json.Unmarshal(raw, &claims) == nil && claims.Exp > 0 {
				expiry = time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339)
			}
		}
	}
	if expiry != "" {
		expires, err := time.Parse(time.RFC3339, expiry)
		if err != nil {
			return nil, errors.New("invalid token expiry")
		}
		if time.Until(expires) < 3*time.Minute {
			if credentials["refresh_token"] == "" {
				return nil, errors.New("expired OAuth credentials")
			}
			tokens, err := g.refreshTokens(ctx, credentials["refresh_token"], req.Account.ProxyURL, credentials["client_id"])
			if err != nil {
				return nil, err
			}
			if tokens.AccessToken == "" || tokens.ExpiresIn <= 0 {
				return nil, errors.New("invalid refreshed credentials")
			}
			credentials["access_token"] = tokens.AccessToken
			if tokens.RefreshToken != "" {
				credentials["refresh_token"] = tokens.RefreshToken
			}
			credentials["access_token_expires_at"] = time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
			if err := sdk.PersistCredentials(ctx, g.ctx, id, req.Account.Credentials, credentials); err != nil {
				return nil, err
			}
		}
	}
	if credentials["access_token"] == "" {
		return nil, errors.New("missing OAuth access token")
	}
	return credentials, nil
}

// The execution interface is HTTP Responses wire input/output. The provider's
// WebSocket is private transport; events stay native and never pass through IR.
func (g *OpenAIGateway) executeOAuthNative(ctx context.Context, req execution.Request, sink execution.Sink) (execution.Result, error) {
	if req.Account.Platform != "openai" || req.Protocol != "responses" || req.Operation != "generate" || req.Transport != "http" || req.Input.Native == nil || req.Input.Semantic != nil || req.Continuation != nil || sink == nil || req.Model == "" || req.Deadline.IsZero() {
		return executionFailure(execution.NotSent, execution.Unsupported, "OAuth requires native Responses HTTP input"), nil
	}
	ctx, cancel := context.WithDeadline(ctx, req.Deadline)
	defer cancel()
	if req.Account.ProxyURL != "" {
		u, err := url.Parse(req.Account.ProxyURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid account proxy"), nil
		}
	}
	var body map[string]json.RawMessage
	if len(req.Input.Native.Body) > 16<<20 || json.Unmarshal(req.Input.Native.Body, &body) != nil || body == nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid native request"), nil
	}
	if err := validateNativeTokenRequest(body); err != nil {
		return executionFailure(execution.NotSent, execution.Unsupported, err.Error()), nil
	}
	upstream, err := nativeOAuthEndpoint(req.Account.Credentials["base_url"])
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
	}
	if err := normalizeNativeOAuthBody(body, upstream.String()); err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
	}
	stream := false
	if raw, ok := body["stream"]; ok && json.Unmarshal(raw, &stream) != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid stream flag"), nil
	}
	credentials, err := g.nativeOAuthCredentials(ctx, req)
	if err != nil {
		return executionFailure(execution.NotSent, execution.Authentication, "OAuth credentials unavailable"), nil
	}
	body["model"], _ = json.Marshal(req.Model)
	body["store"] = json.RawMessage(`false`)
	if _, ok := body["instructions"]; !ok {
		body["instructions"] = json.RawMessage(`""`)
	}
	base := upstream.String()
	if upstream.Scheme == "https" || upstream.Scheme == "http" {
		return g.executeOAuthSSE(ctx, req, sink, stream, credentials, base, body)
	}
	conn, response, err := DialWebSocket(ctx, WSConfig{URL: base, Token: credentials["access_token"], AccountID: credentials["chatgpt_account_id"], ProxyURL: req.Account.ProxyURL, Originator: "codex_cli_rs"})
	if err != nil {
		if response != nil {
			if response.Body != nil {
				response.Body.Close()
			}
			if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
				return executionFailure(execution.NotSent, execution.Authentication, "OAuth handshake rejected"), nil
			}
		}
		return executionFailure(execution.NotSent, execution.Transient, "OAuth handshake failed"), nil
	}
	defer conn.Close()
	body["model"], _ = json.Marshal(req.Model)
	body["type"] = json.RawMessage(`"response.create"`)
	body["store"] = json.RawMessage(`false`)
	delete(body, "stream")
	if _, ok := body["instructions"]; !ok {
		body["instructions"] = json.RawMessage(`""`)
	}
	if err := conn.SetWriteDeadline(minNativeDeadline(req.Deadline, 30*time.Second)); err != nil {
		return executionFailure(execution.NotSent, execution.Transient, "WebSocket deadline failed"), err
	}
	if err := conn.WriteJSON(body); err != nil {
		return executionFailure(execution.PossiblyExecuted, execution.Transient, "WebSocket send failed"), err
	}
	return consumeNativeOAuth(ctx, sink, stream, func() ([]byte, []byte, error) {
		if err := conn.SetReadDeadline(req.Deadline); err != nil {
			return nil, nil, err
		}
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return nil, nil, err
		}
		if kind != websocket.TextMessage {
			return nil, nil, errors.New("unexpected WebSocket message type")
		}
		frame := append([]byte("data: "), data...)
		return data, append(frame, '\n', '\n'), nil
	})
}

type oauthParameterError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Param   string `json:"param"`
	Message string `json:"message"`
}

func (e oauthParameterError) unsupportedLimit() bool {
	if e.Code == "unsupported_parameter" && e.Param == "max_output_tokens" {
		return true
	}
	if e.Type != "invalid_request_error" && e.Code != "unsupported_parameter" {
		return false
	}
	message := strings.ToLower(e.Message)
	return (e.Param == "max_output_tokens" || strings.Contains(message, "max_output_tokens")) &&
		(strings.Contains(message, "unsupported parameter") || strings.Contains(message, "not supported") || strings.Contains(message, "does not support"))
}

func unsupportedOAuthLimit() execution.Result {
	result := executionFailure(execution.Rejected, execution.Unsupported, "This OAuth endpoint does not support max_output_tokens. Omit the output token limit or use a route that supports it.")
	result.Failure.Scope = "endpoint_parameter"
	return result
}

func consumeNativeOAuth(ctx context.Context, sink execution.Sink, stream bool, read func() ([]byte, []byte, error)) (execution.Result, error) {
	result := execution.Result{Status: execution.Completed, Evidence: execution.Executed}
	started := false
	var meter apiMeter
	for {
		data, frame, err := read()
		if err != nil {
			return result, err
		}
		var event struct {
			Type     string              `json:"type"`
			Response json.RawMessage     `json:"response"`
			Error    oauthParameterError `json:"error"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return result, err
		}
		limitReached := event.Type == "response.incomplete" && outputLimitReached(event.Response)
		if event.Type == "error" || event.Type == "response.failed" || event.Type == "response.incomplete" && !limitReached {
			if event.Type == "error" && !started && event.Error.unsupportedLimit() {
				return unsupportedOAuthLimit(), nil
			}
			if event.Type == "error" && !started && (event.Error.Type == "usage_limit_reached" || event.Error.Code == "usage_limit_reached") {
				failure := executionFailure(execution.Rejected, execution.RateLimited, "OAuth account usage limit reached")
				failure.Failure.Scope = "account"
				return failure, nil
			}
			if event.Type == "error" && event.Error.Type == "invalid_request_error" && !started {
				return executionFailure(execution.Rejected, execution.InvalidRequest, "Codex rejected native request parameters"), nil
			}
			return result, fmt.Errorf("OAuth generation did not complete: event=%s type=%s code=%s param=%s", event.Type, event.Error.Type, event.Error.Code, event.Error.Param)
		}
		started = true
		terminal := event.Type == "response.completed" || limitReached
		if terminal || len(event.Response) > 0 || bytes.Contains(data, []byte(`"service_tier"`)) {
			usage, err := meter.observe(data, "responses")
			if err != nil {
				return result, err
			}
			if usage != nil {
				result.Usage = usage
			}
		}
		if stream {
			if err := sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: frame}}); err != nil {
				return result, err
			}
		} else if terminal {
			if err := sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: event.Response}}); err != nil {
				return result, err
			}
		}
		if terminal {
			return result, nil
		}
	}
}

// The OAuth credential owns its server and optional base path; Responses is
// the only native OAuth interface regardless of the upstream transport.
func nativeOAuthEndpoint(base string) (*url.URL, error) {
	if base == "" {
		base = ChatGPTWSURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ws" && u.Scheme != "wss") {
		return nil, errors.New("invalid OAuth account base URL")
	}
	// Preserve escaped base paths when joining the protocol path.
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	if !strings.HasSuffix(u.EscapedPath(), "/responses") {
		u = u.JoinPath("responses")
	}
	return u, nil
}

func normalizeNativeOAuthBody(body map[string]json.RawMessage, endpoint string) error {
	var limit json.RawMessage
	for _, key := range []string{"max_output_tokens", "max_completion_tokens", "max_tokens"} {
		raw, ok := body[key]
		if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		if limit != nil {
			return errors.New("conflicting output token limits")
		}
		var n int64
		if json.Unmarshal(raw, &n) != nil || n <= 0 {
			return errors.New("max_output_tokens must be a positive integer")
		}
		limit = raw
	}
	delete(body, "max_tokens")
	delete(body, "max_completion_tokens")
	if limit == nil {
		delete(body, "max_output_tokens")
	} else {
		body["max_output_tokens"] = limit
	}
	// Match Forward on the built-in Codex transports. Codex cannot enforce
	// client output limits; custom Responses endpoints keep the validated limit.
	switch endpoint {
	case "", ChatGPTWSURL, ChatGPTSSEURL:
		for _, key := range codexUnsupportedFields {
			delete(body, key)
		}
	}
	if raw := bytes.TrimSpace(body["input"]); len(raw) > 0 && raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		body["input"], _ = json.Marshal([]any{map[string]any{"role": "user", "content": []any{map[string]string{"type": "input_text", "text": text}}}})
	}
	return nil
}

func (g *OpenAIGateway) executeOAuthSSE(ctx context.Context, req execution.Request, sink execution.Sink, stream bool, credentials map[string]string, endpoint string, body map[string]json.RawMessage) (execution.Result, error) {
	if req.Account.ProxyURL != "" && g.transportPool == nil {
		return executionFailure(execution.NotSent, execution.Transient, "proxy transport pool unavailable"), nil
	}
	body["stream"] = json.RawMessage(`true`)
	delete(body, "type")
	data, err := json.Marshal(body)
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid OAuth request"), nil
	}
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid OAuth endpoint"), nil
	}
	upstream.Header.Set("Authorization", "Bearer "+credentials["access_token"])
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", "text/event-stream")
	upstream.Header.Set("originator", "codex_cli_rs")
	if account := credentials["chatgpt_account_id"]; account != "" {
		upstream.Header.Set("ChatGPT-Account-ID", account)
	}
	id, _ := strconv.ParseInt(req.Account.ID, 10, 64)
	client := *g.buildHTTPClient(&sdk.Account{ID: id, Credentials: credentials, ProxyURL: req.Account.ProxyURL})
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(upstream)
	if err != nil {
		return executionFailure(execution.PossiblyExecuted, execution.Transient, "OAuth HTTP send failed"), err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusBadRequest && body["max_output_tokens"] != nil {
			var rejection struct {
				Error oauthParameterError `json:"error"`
			}
			if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&rejection) == nil && rejection.Error.unsupportedLimit() {
				return unsupportedOAuthLimit(), nil
			}
		} else {
			_, _ = io.CopyN(io.Discard, response.Body, 64<<10)
		}
		class, evidence := execution.InvalidRequest, execution.Rejected
		switch response.StatusCode {
		case 401, 403:
			class = execution.Authentication
		case 429:
			class = execution.RateLimited
		default:
			if response.StatusCode >= 500 {
				class, evidence = execution.Transient, execution.PossiblyExecuted
			}
		}
		return executionFailure(evidence, class, "OAuth HTTP "+strconv.Itoa(response.StatusCode)), nil
	}
	contentType := response.Header.Get("Content-Type")
	// Some Codex edges omit Content-Type. Still require valid native events and
	// a terminal response; an absent header alone is not evidence of failure.
	if contentType != "" && !strings.HasPrefix(contentType, "text/event-stream") {
		mediaType, _, _ := mime.ParseMediaType(contentType)
		return executionFailure(execution.PossiblyExecuted, execution.Transient, "OAuth upstream did not return SSE: content_type="+mediaType), nil
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	return consumeNativeOAuth(ctx, sink, stream, func() ([]byte, []byte, error) {
		var frame bytes.Buffer
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) > 0 && line[0] != ':' && !bytes.HasPrefix(line, []byte("data:")) && !bytes.HasPrefix(line, []byte("event:")) && !bytes.HasPrefix(line, []byte("id:")) && !bytes.HasPrefix(line, []byte("retry:")) {
				return nil, nil, errors.New("OAuth upstream returned a non-SSE body")
			}
			if frame.Len()+len(line)+1 > 4<<20 {
				return nil, nil, errors.New("OAuth SSE event exceeds limit")
			}
			frame.Write(line)
			frame.WriteByte('\n')
			if len(line) == 0 {
				if payload := ssePayload(frame.Bytes()); len(payload) > 0 {
					return payload, frame.Bytes(), nil
				}
				frame.Reset()
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("OAuth SSE missing terminal event")
	})
}

func minNativeDeadline(deadline time.Time, timeout time.Duration) time.Time {
	if other := time.Now().Add(timeout); other.Before(deadline) {
		return other
	}
	return deadline
}
