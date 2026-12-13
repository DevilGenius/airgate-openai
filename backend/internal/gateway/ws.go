// WebSocket 连接与事件处理，供网关转发和 cmd/chat 共用
package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/protocol"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
	"github.com/DevilGenius/airgate-sdk/sdkgo/requesttrace"
)

const (
	// ChatGPTWSURL OAuth 账号的 WebSocket 端点
	ChatGPTWSURL = "wss://chatgpt.com/backend-api/codex/responses"
	// ChatGPTSSEURL OAuth 账号的 SSE 端点
	ChatGPTSSEURL = "https://chatgpt.com/backend-api/codex/responses"
	// WSBetaHeader WebSocket 协议的 OpenAI-Beta 头（仅 WS 模式需要）
	WSBetaHeader = "responses_websockets=2026-02-06"

	webSocketReadTimeout         = 300 * time.Second
	webSocketWriteTimeout        = 30 * time.Second
	webSocketControlWriteTimeout = 10 * time.Second
	webSocketKeepAliveInterval   = 30 * time.Second
	webSocketReadLimitBytes      = maxResponseEventBytes
)

// upstreamWebSocket keeps transport observation below all request modes.
type upstreamWebSocket interface {
	SetWriteDeadline(time.Time) error
	SetReadDeadline(time.Time) error
	WriteJSON(any) error
	WriteMessage(int, []byte) error
	ReadMessage() (int, []byte, error)
	WriteControl(int, []byte, time.Time) error
	Close() error
}

// WSConfig WebSocket 连接配置
type WSConfig struct {
	URL            string
	Token          string
	AccountID      string
	ProxyURL       string
	SessionID      string // prompt 缓存 key，同 SSE 的 session_id
	ConversationID string
	TurnState      string // 粘性路由令牌，从上次握手响应获取
	Originator     string // 客户端标识，如 "codex_cli_rs"
	UserAgent      string
	Headers        http.Header
}

// WSResult 事件解析结果
type WSResult struct {
	Text                  string
	Reasoning             string
	StopReason            string
	ToolUses              []ToolUseBlock
	ResponseID            string
	Model                 string
	ServiceTier           string // Actual tier from the terminal response; empty means unreported.
	InputTokens           int
	OutputTokens          int
	CachedInputTokens     int
	CacheCreationTokens   int
	ReasoningOutputTokens int
	// ToolImageInputTokens / ToolImageOutputTokens 来自 response.usage.tool_usage.image_gen
	// 或 response.completed 的 tool_usage 字段。按图像工具模型（imageToolCostModel）的单价
	// 单独计费，因为主 model（通常是 gpt-5.6-luna）与图像工具内部模型的单价可能不同。
	ToolImageInputTokens  int
	ToolImageOutputTokens int
	// ImageGenCalls 捕获 Responses API 返回的 image_generation_call output items，
	// 供 REST→tools 翻译路径将 base64 结果打包回 OpenAI Images REST 响应，
	// 以及补齐 /v1/responses 非流式 response.output。
	ImageGenCalls           []ImageGenCall
	ImageGenCallFailures    []ImageGenCallFailure
	ImageGenCallDiagnostics []string
	// ToolImageModel 是 response.tools[0].model —— 上游实际为 image_generation
	// 工具选用的内部模型（可能与客户端请求的模型名不同，上游会换成自己当前使用的图像模型）。
	ToolImageModel    string
	CompletedEventRaw []byte
	FailedEventRaw    []byte
	Duration          time.Duration
	Err               error
	EventCount        int
	TokenEventCount   int
	FirstEventType    string
	LastEventType     string

	imageGenCallIndex map[string]int
	retainedBytes     int // text, reasoning, tool payloads and current image results
}

// ImageGenCall 对应 Responses API 输出项中 type="image_generation_call" 的一条记录。
type ImageGenCall struct {
	ID             string
	OutputIndex    int
	HasOutputIndex bool
	Status         string
	Result         string // base64 编码的图像
	Size           string
	Quality        string
	OutputFormat   string
	Background     string
	RevisedPrompt  string
	Model          string // 上游实际使用的图像模型（如 gpt-image-2）
}

type ImageGenCallFailure struct {
	ID               string
	Status           string
	ErrorType        string
	ErrorCode        string
	Message          string
	IncompleteReason string
}

// ToolUseBlock 表示从 Responses 流中聚合出的工具调用块。
type ToolUseBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  *string        `json:"name,omitzero"`
	Input jsontext.Value `json:"input,omitzero"`
}

// WSEventHandler 事件回调接口，不同场景实现不同输出
type WSEventHandler interface {
	OnTextDelta(delta string)
	OnReasoningDelta(delta string)
	OnRawEvent(eventType string, data []byte) // 插件用来做 SSE 转发
	OnRateLimits(usedPercent float64)
}

// DialWebSocket establishes an upstream WebSocket connection and observes ctx cancellation.
func DialWebSocket(ctx context.Context, cfg WSConfig) (*requesttrace.WebSocket, *http.Response, error) {
	conn, resp, err := openWebSocket(ctx, cfg)
	if err != nil {
		err = formatWebSocketDialError(resp, err)
	}
	return conn, resp, err
}

// Native execution owns the raw handshake response and its classification.
func openWebSocket(ctx context.Context, cfg WSConfig) (*requesttrace.WebSocket, *http.Response, error) {
	targetURL := cfg.URL
	if strings.TrimSpace(targetURL) == "" {
		targetURL = ChatGPTWSURL
	}

	headers := cloneHTTPHeader(cfg.Headers)
	if headers == nil {
		headers = http.Header{}
	}
	if cfg.Token != "" {
		headers.Set("Authorization", "Bearer "+cfg.Token)
	}
	if headers.Get("OpenAI-Beta") == "" {
		headers.Set("OpenAI-Beta", WSBetaHeader)
	}
	if cfg.AccountID != "" && headers.Get("ChatGPT-Account-ID") == "" {
		headers.Set("ChatGPT-Account-ID", cfg.AccountID)
	}
	if cfg.SessionID != "" && headers.Get("session_id") == "" {
		headers.Set("session_id", cfg.SessionID)
	}
	if cfg.ConversationID != "" && headers.Get("conversation_id") == "" {
		headers.Set("conversation_id", cfg.ConversationID)
	}
	if cfg.TurnState != "" && headers.Get("x-codex-turn-state") == "" {
		headers.Set("x-codex-turn-state", cfg.TurnState)
	}
	if cfg.Originator != "" && headers.Get("originator") == "" {
		headers.Set("originator", resolveCodexOriginator(cfg.Originator))
	}
	if cfg.UserAgent != "" && headers.Get("User-Agent") == "" {
		headers.Set("User-Agent", cfg.UserAgent)
	}

	return dialWebSocket(ctx, targetURL, cfg.ProxyURL, headers)
}

func dialWebSocket(ctx context.Context, targetURL, proxyURL string, headers http.Header) (*requesttrace.WebSocket, *http.Response, error) {
	networkDialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	dialer := &websocket.Dialer{
		TLSClientConfig:  &tls.Config{MinVersion: tls.VersionTLS12},
		HandshakeTimeout: 30 * time.Second,
		NetDialContext: func(dialCtx context.Context, network, address string) (net.Conn, error) {
			conn, err := networkDialer.DialContext(dialCtx, network, address)
			if err != nil {
				return nil, err
			}
			// Bind the request lifetime, not gorilla's shorter handshake context.
			return &requestBoundConn{Conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}, nil
		},
		EnableCompression: true,
	}

	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil {
			dialer.Proxy = http.ProxyURL(u)
		}
	}

	conn, resp, err := dialer.DialContext(ctx, targetURL, headers)
	if err != nil {
		exchange := requesttrace.Record(ctx, sdk.OutboundRequestDiagnostic{Transport: "websocket", Method: http.MethodGet, URL: targetURL, Headers: headers})
		exchange.WrapResponse(resp)
		return nil, resp, err
	}
	configureWebSocketConn(conn)

	return requesttrace.WrapWebSocket(ctx, conn, targetURL, headers), resp, nil
}

func formatWebSocketDialError(resp *http.Response, err error) error {
	if resp != nil {
		// 尝试读取上游响应体中的错误详情
		upstreamMsg := ""
		if resp.Body != nil {
			defer func() { _ = resp.Body.Close() }()
			if body, readErr := readLimitedErrorBody(resp.Body); readErr == nil && len(body) > 0 {
				// 尝试提取 JSON 中的 error.message
				if msg := gjson.GetBytes(body, "error.message").String(); msg != "" {
					upstreamMsg = msg
				} else {
					upstreamMsg = truncate(string(body), 200)
				}
			}
		}
		hint := ""
		switch resp.StatusCode {
		case 401:
			if strings.Contains(strings.ToLower(upstreamMsg), "task") {
				hint = "认证失败，Agent Identity task 可能已失效"
			} else {
				hint = "认证失败，access_token 已过期或账号已被停用"
			}
		case 402:
			if isDeactivatedWorkspaceText(upstreamMsg) {
				hint = "认证失败，access_token 已过期或账号已被停用"
			}
		case 403:
			hint = "访问被拒绝，账号可能已被禁用或无权限"
		case 429:
			hint = "请求过于频繁，请稍后重试"
		}
		if hint != "" {
			if upstreamMsg != "" {
				return fmt.Errorf("%s: %s (HTTP %d)", hint, upstreamMsg, resp.StatusCode)
			}
			return fmt.Errorf("%s (HTTP %d)", hint, resp.StatusCode)
		}
		if upstreamMsg != "" {
			return fmt.Errorf("WebSocket 握手失败: %s (HTTP %d)", upstreamMsg, resp.StatusCode)
		}
		return fmt.Errorf("WebSocket 握手失败 (HTTP %d): %w", resp.StatusCode, err)
	}
	return fmt.Errorf("WebSocket 连接失败: %w", err)
}

func writeWebSocketJSON(conn upstreamWebSocket, v any) error {
	if err := conn.SetWriteDeadline(time.Now().Add(webSocketWriteTimeout)); err != nil {
		return err
	}
	return conn.WriteJSON(v)
}

func writeWebSocketMessage(conn upstreamWebSocket, messageType int, data []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(webSocketWriteTimeout)); err != nil {
		return err
	}
	return conn.WriteMessage(messageType, data)
}

func configureWebSocketConn(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	conn.SetReadLimit(webSocketReadLimitBytes)
	// Keep inbound permessage-deflate support, but avoid gorilla/websocket flate
	// tail compatibility issues on outbound frames seen with some upstreams.
	conn.EnableWriteCompression(false)
	// Control frames prove transport liveness, not model progress. Only complete
	// application messages may renew the response read deadline.
	conn.SetPongHandler(func(string) error { return nil })
	conn.SetPingHandler(func(appData string) error {
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(webSocketControlWriteTimeout))
	})
}

func startWebSocketKeepAlive(ctx context.Context, conn upstreamWebSocket) func() {
	if conn == nil {
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	keepAliveCtx, cancel := context.WithCancel(ctx)
	stopOnCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(webSocketKeepAliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-keepAliveCtx.Done():
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(webSocketControlWriteTimeout)); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()
	return func() {
		stopOnCancel()
		cancel()
		<-done
	}
}

func cloneHTTPHeader(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	cloned := make(http.Header, len(headers))
	for k, values := range headers {
		copied := append([]string(nil), values...)
		cloned[k] = copied
	}
	return cloned
}

// ReceiveWSResponse 从 WebSocket 读取完整响应，通过 handler 回调输出
func ReceiveWSResponse(ctx context.Context, conn upstreamWebSocket, handler WSEventHandler) WSResult {
	return receiveWSResponse(ctx, conn, handler, webSocketReadTimeout)
}

func receiveWSResponse(ctx context.Context, conn upstreamWebSocket, handler WSEventHandler, idleTimeout time.Duration) WSResult {
	start := time.Now()
	result := WSResult{}
	var textBuilder strings.Builder
	var reasoningBuilder strings.Builder
	var outputItems responsesOutputAccumulator
	budget := streamResponseBudget{limit: responseLimitFor(ctx)}
	stopKeepAlive := startWebSocketKeepAlive(ctx, conn)
	defer stopKeepAlive()

	for {
		// 检查 context
		select {
		case <-ctx.Done():
			result.Err = ctx.Err()
			finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
			return result
		default:
		}

		if err := conn.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
			if ctx.Err() != nil {
				result.Err = ctx.Err()
			} else {
				result.Err = fmt.Errorf("设置 WebSocket 读取超时失败: %w", err)
			}
			break
		}

		_, msg, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				result.Err = ctx.Err()
			} else if errors.Is(err, websocket.ErrReadLimit) {
				budget.limit.trip()
				result.Err = errResponseTooLarge
			} else if websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
				result.Err = &responsesFailureError{Kind: responsesFailureKindClient, StatusCode: http.StatusRequestEntityTooLarge, Code: "context_too_large", Message: contextTooLargeMessage}
			} else {
				result.Err = fmt.Errorf("读取 WebSocket 消息失败: %w", err)
			}
			break
		}

		var ev map[string]any
		if err := budget.take(len(msg), len(msg)); err != nil {
			result.Err = err
			_ = conn.Close()
			break
		}
		if json.Unmarshal(msg, &ev) != nil {
			continue
		}

		eventType, _ := ev["type"].(string)
		if eventType != "" {
			result.EventCount++
			if result.FirstEventType == "" {
				result.FirstEventType = eventType
			}
			result.LastEventType = eventType
			if isWebSocketTokenEvent(eventType) {
				result.TokenEventCount++
			}
		}

		msg = outputItems.apply(eventType, msg)
		if outputItems.err != nil {
			result.Err = outputItems.err
			budget.limit.trip()
			_ = conn.Close()
			break
		}

		// 在转发终止事件前补齐 output，供流式快照和非流式 JSON 共用。
		if handler != nil {
			handler.OnRawEvent(eventType, msg)
			if err := handlerResponseError(handler); err != nil {
				result.Err = err
				if errors.Is(err, errResponseTooLarge) {
					budget.limit.trip()
				}
				_ = conn.Close()
				break
			}
		}

		switch eventType {
		case "response.created":
			if resp, ok := ev["response"].(map[string]any); ok {
				mergeResponseMetadata(&result, resp)
			}

		case "response.output_text.delta":
			if delta, ok := ev["delta"].(string); ok {
				if !result.appendText(&textBuilder, delta) {
					break
				}
				if handler != nil {
					handler.OnTextDelta(delta)
				}
			}

		case "response.reasoning_summary_text.delta":
			if delta, ok := ev["delta"].(string); ok {
				if !result.appendText(&reasoningBuilder, delta) {
					break
				}
				if handler != nil {
					handler.OnReasoningDelta(delta)
				}
			}

		case "response.output_item.done":
			if item, ok := responseOutputItem(ev); ok {
				appendToolUseBlock(&result, item)
				collectImageGenCall(&result, item)
			}

		case "response.output_item.added":
			if item, ok := responseOutputItem(ev); ok {
				collectImageGenCallMetadata(&result, item)
			}

		case "response.image_generation_call.partial_image":
			collectImageGenCallPartial(&result, ev)

		case "response.completed", "response.done":
			result.CompletedEventRaw = append([]byte(nil), msg...)
			if resp, ok := ev["response"].(map[string]any); ok {
				mergeResponseMetadata(&result, resp)
				result.StopReason = jsonString(resp["stop_reason"])
				extractUsageFromResponseMap(&result, resp)
			}
			finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
			return result

		case "response.failed":
			result.FailedEventRaw = append([]byte(nil), msg...)
			if resp, ok := ev["response"].(map[string]any); ok {
				extractUsageFromResponseMap(&result, resp)
				mergeResponseMetadata(&result, resp)
			}
			if failureErr := parseResponsesFailureEvent(eventType, msg); failureErr != nil {
				result.Err = failureErr
			} else {
				result.Err = fmt.Errorf("上游错误: %s", string(msg))
			}
			finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
			return result

		case "response.incomplete":
			reason := "unknown"
			if resp, ok := ev["response"].(map[string]any); ok {
				extractUsageFromResponseMap(&result, resp)
				mergeResponseMetadata(&result, resp)
				if details, ok := resp["incomplete_details"].(map[string]any); ok {
					if r, ok := details["reason"].(string); ok {
						reason = r
					}
				}
			}
			if reason == "max_output_tokens" {
				result.CompletedEventRaw = append([]byte(nil), msg...)
				result.StopReason = reason
			} else {
				result.FailedEventRaw = append([]byte(nil), msg...)
				result.Err = fmt.Errorf("响应不完整: %s", reason)
			}
			finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
			return result

		case "error":
			result.FailedEventRaw = append([]byte(nil), msg...)
			if failureErr := parseResponsesFailureEvent(eventType, msg); failureErr != nil {
				result.Err = failureErr
			} else {
				errMsg := string(msg)
				if errObj, ok := ev["error"].(map[string]any); ok {
					if m, ok := errObj["message"].(string); ok {
						errMsg = m
					}
				}
				result.Err = fmt.Errorf("WebSocket 错误: %s", errMsg)
			}
			finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
			return result

		case "codex.rate_limits":
			if handler != nil {
				if rateLimits, ok := ev["rate_limits"].(map[string]any); ok {
					if primary, ok := rateLimits["primary"].(map[string]any); ok {
						if used, ok := primary["used_percent"].(float64); ok {
							handler.OnRateLimits(used)
						}
					}
				}
			}
		}
		if result.Err != nil {
			break
		}
	}

	if errors.Is(result.Err, errResponseTooLarge) {
		budget.limit.trip()
		_ = conn.Close()
	}
	finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
	return result
}

func isWebSocketTokenEvent(eventType string) bool {
	switch eventType {
	case "response.output_text.delta",
		"response.reasoning_summary_text.delta",
		"response.refusal.delta",
		"response.function_call_arguments.delta",
		"response.image_generation_call.partial_image":
		return true
	default:
		return false
	}
}

func finalizeWSResult(result *WSResult, textBuilder, reasoningBuilder *strings.Builder, start time.Time) {
	result.Text = textBuilder.String()
	result.Reasoning = reasoningBuilder.String()
	result.Duration = time.Since(start)
}

func mergeResponseMetadata(result *WSResult, response map[string]any) {
	if id := jsonString(response["id"]); id != "" {
		result.ResponseID = id
	}
	if model := jsonString(response["model"]); model != "" {
		result.Model = model
	}
	// 从 response.tools[] 里扫出 image_generation 工具的实际 model 字段。
	// 上游会把生效后的 tool 配置回写到 response.tools 里（客户端传的模型名
	// 会被替换为上游真正使用的值，比如 gpt-image-2）。
	if tools, ok := response["tools"].([]any); ok {
		for _, t := range tools {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			if jsonString(tm["type"]) != "image_generation" {
				continue
			}
			if m := jsonString(tm["model"]); m != "" {
				result.ToolImageModel = m
			}
			break
		}
	}
}

// output_index belongs to the event envelope. Carry it into the collected item
// so an ID-less image preview can be replaced by the identified final result.
func responseOutputItem(event map[string]any) (map[string]any, bool) {
	item, ok := event["item"].(map[string]any)
	if ok && item != nil {
		if index, exists := event["output_index"]; exists {
			item["output_index"] = index
		}
	}
	return item, ok
}

// Reserve only when a buffer actually grows. Replacing an image or tool result
// releases its previous payload without replaying protocol events in a second map.
func (r *WSResult) reserveBytes(delta int) bool {
	if r.Err != nil {
		return false
	}
	if delta > sdk.MaxBufferedResponseBytes-r.retainedBytes {
		r.Err = errResponseTooLarge
		return false
	}
	r.retainedBytes += delta
	return true
}

func (r *WSResult) appendText(dst *strings.Builder, text string) bool {
	if !r.reserveBytes(len(text)) {
		return false
	}
	dst.WriteString(text)
	return true
}

func (b ToolUseBlock) payloadBytes() int {
	size := len(b.Type) + len(b.ID) + len(b.Input)
	if b.Name != nil {
		size += len(*b.Name)
	}
	return size
}

func (c ImageGenCall) payloadBytes() int {
	return len(c.ID) + len(c.Status) + len(c.Result) + len(c.Size) + len(c.Quality) +
		len(c.OutputFormat) + len(c.Background) + len(c.RevisedPrompt) + len(c.Model)
}

func appendToolUseBlock(result *WSResult, item map[string]any) {
	block := buildToolUseBlock(item)
	if block == nil {
		return
	}
	if block.ID != "" {
		for index := range result.ToolUses {
			if result.ToolUses[index].ID == block.ID {
				if result.reserveBytes(block.payloadBytes() - result.ToolUses[index].payloadBytes()) {
					result.ToolUses[index] = *block
				}
				return
			}
		}
	}
	if result.reserveBytes(block.payloadBytes()) {
		result.ToolUses = append(result.ToolUses, *block)
	}
}

func buildToolUseBlock(item map[string]any) *ToolUseBlock {
	switch jsonString(item["type"]) {
	case "function_call":
		return buildFunctionCallToolUse(item)
	case "web_search_call":
		return buildWebSearchToolUse(item)
	default:
		return nil
	}
}

func buildFunctionCallToolUse(item map[string]any) *ToolUseBlock {
	name := jsonString(item["name"])
	if name == "" {
		return nil
	}

	id := jsonString(item["call_id"])
	if id == "" {
		id = jsonString(item["id"])
	}

	return &ToolUseBlock{
		Type:  "tool_use",
		ID:    id,
		Name:  stringPointer(name),
		Input: normalizeToolUseInput(jsonString(item["arguments"])),
	}
}

func buildWebSearchToolUse(item map[string]any) *ToolUseBlock {
	name := "web_search"
	return &ToolUseBlock{
		Type:  "tool_use",
		ID:    jsonString(item["id"]),
		Name:  stringPointer(name),
		Input: marshalToolUseInput(item["action"]),
	}
}

func normalizeToolUseInput(raw string) jsontext.Value {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return jsontext.Value(`{}`)
	}
	if jsontext.Value(raw).IsValid() {
		return jsontext.Value(raw)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return jsontext.Value(`{}`)
	}
	return jsontext.Value(encoded)
}

func marshalToolUseInput(value any) jsontext.Value {
	if value == nil {
		return jsontext.Value(`{}`)
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) == 0 {
		return jsontext.Value(`{}`)
	}
	return jsontext.Value(encoded)
}

func jsonString(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	return ""
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	v := value
	return &v
}

// JsonInt 从 map[string]any 安全提取 int
func JsonInt(m map[string]any, key string) int {
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return 0
}

// extractUsageFromResponseMap 从 Responses API response 对象中提取 usage 到 WSResult。
func extractUsageFromResponseMap(result *WSResult, resp map[string]any) {
	result.ServiceTier = normalizeOpenAIWireServiceTier(jsonString(resp["service_tier"]))
	if usage, ok := resp["usage"].(map[string]any); ok {
		rawInputTokens := JsonInt(usage, "input_tokens")
		result.OutputTokens = JsonInt(usage, "output_tokens")
		result.CachedInputTokens = 0
		if details, ok := usage["input_tokens_details"].(map[string]any); ok {
			result.CachedInputTokens = JsonInt(details, "cached_tokens")
		}
		result.CacheCreationTokens = cacheCreationTokensFromFields(func(path string) (int, bool) {
			node := usage
			parts := strings.Split(path, ".")
			for _, part := range parts[:len(parts)-1] {
				node, _ = node[part].(map[string]any)
			}
			key := parts[len(parts)-1]
			_, exists := node[key]
			return JsonInt(node, key), exists
		})
		if details, ok := usage["output_tokens_details"].(map[string]any); ok {
			result.ReasoningOutputTokens = JsonInt(details, "reasoning_tokens")
		}
		result.InputTokens, result.CachedInputTokens, result.CacheCreationTokens = splitInputTokenBuckets(
			rawInputTokens,
			result.CachedInputTokens,
			result.CacheCreationTokens,
		)
	}
	// ChatGPT OAuth 响应把 image_generation tool 的用量放在 response.tool_usage.image_gen，
	// 与主 usage 分开上报。这里提取出来让计费层按图像工具模型单价额外计费。
	if toolUsage, ok := resp["tool_usage"].(map[string]any); ok {
		if img, ok := toolUsage["image_gen"].(map[string]any); ok {
			result.ToolImageInputTokens = JsonInt(img, "input_tokens")
			result.ToolImageOutputTokens = JsonInt(img, "output_tokens")
		}
	}
}

// collectImageGenCall 读取 response.output_item.done 里 type=image_generation_call 的 item，
// 把 base64 结果与尺寸/质量等元信息累加到 WSResult。仅在 REST→tools 翻译路径使用。
func collectImageGenCall(result *WSResult, item map[string]any) {
	if jsonString(item["type"]) != "image_generation_call" {
		return
	}
	call := ImageGenCall{
		ID:             firstNonEmptyString(jsonString(item["id"]), jsonString(item["call_id"])),
		OutputIndex:    jsonInt(item["output_index"]),
		HasOutputIndex: hasJSONKey(item, "output_index"),
		Status:         jsonString(item["status"]),
		Result:         jsonString(item["result"]),
		Size:           jsonString(item["size"]),
		Quality:        jsonString(item["quality"]),
		OutputFormat:   jsonString(item["output_format"]),
		Background:     jsonString(item["background"]),
		RevisedPrompt:  jsonString(item["revised_prompt"]),
		Model:          jsonString(item["model"]),
	}
	if call.Result == "" {
		result.ImageGenCallFailures = append(result.ImageGenCallFailures, imageGenCallFailureFromItem(item))
		result.ImageGenCallDiagnostics = append(result.ImageGenCallDiagnostics, summarizeImageGenCallItem(item))
		return
	}
	upsertImageGenCall(result, call)
}

func collectImageGenCallMetadata(result *WSResult, item map[string]any) {
	if jsonString(item["type"]) != "image_generation_call" {
		return
	}
	call := ImageGenCall{
		ID:             firstNonEmptyString(jsonString(item["id"]), jsonString(item["call_id"])),
		OutputIndex:    jsonInt(item["output_index"]),
		HasOutputIndex: hasJSONKey(item, "output_index"),
		Status:         jsonString(item["status"]),
		Size:           jsonString(item["size"]),
		Quality:        jsonString(item["quality"]),
		OutputFormat:   jsonString(item["output_format"]),
		Background:     jsonString(item["background"]),
		RevisedPrompt:  jsonString(item["revised_prompt"]),
		Model:          jsonString(item["model"]),
	}
	if call.ID == "" && !call.HasOutputIndex {
		return
	}
	upsertImageGenCall(result, call)
}

func collectImageGenCallPartial(result *WSResult, ev map[string]any) {
	if jsonString(ev["type"]) != "response.image_generation_call.partial_image" {
		return
	}
	call := ImageGenCall{
		ID:             firstNonEmptyString(jsonString(ev["id"]), jsonString(ev["item_id"]), jsonString(ev["call_id"])),
		OutputIndex:    jsonInt(ev["output_index"]),
		HasOutputIndex: hasJSONKey(ev, "output_index"),
		Status:         firstNonEmptyString(jsonString(ev["status"]), "in_progress"),
		Result:         firstNonEmptyString(jsonString(ev["partial_image"]), jsonString(ev["partial_image_b64"]), jsonString(ev["result"])),
		Size:           jsonString(ev["size"]),
		Quality:        jsonString(ev["quality"]),
		OutputFormat:   jsonString(ev["output_format"]),
		Background:     jsonString(ev["background"]),
		RevisedPrompt:  jsonString(ev["revised_prompt"]),
		Model:          jsonString(ev["model"]),
	}
	if call.Result == "" {
		return
	}
	upsertImageGenCall(result, call)
}

func upsertImageGenCall(result *WSResult, call ImageGenCall) {
	if result == nil {
		return
	}
	if result.imageGenCallIndex == nil {
		result.imageGenCallIndex = map[string]int{}
	}
	if idx, ok := findImageGenCallIndex(result, call); ok {
		merged := result.ImageGenCalls[idx]
		mergeImageGenCall(&merged, call)
		if !result.reserveBytes(merged.payloadBytes() - result.ImageGenCalls[idx].payloadBytes()) {
			return
		}
		result.ImageGenCalls[idx] = merged
		registerImageGenCallKeys(result, result.ImageGenCalls[idx], idx)
		return
	}
	if !result.reserveBytes(call.payloadBytes()) {
		return
	}
	result.ImageGenCalls = append(result.ImageGenCalls, call)
	registerImageGenCallKeys(result, result.ImageGenCalls[len(result.ImageGenCalls)-1], len(result.ImageGenCalls)-1)
}

func findImageGenCallIndex(result *WSResult, call ImageGenCall) (int, bool) {
	if result == nil {
		return 0, false
	}
	for _, key := range imageGenCallKeys(call) {
		if idx, ok := result.imageGenCallIndex[key]; ok {
			return idx, true
		}
	}
	return 0, false
}

func registerImageGenCallKeys(result *WSResult, call ImageGenCall, index int) {
	for _, key := range imageGenCallKeys(call) {
		result.imageGenCallIndex[key] = index
	}
}

func imageGenCallKeys(call ImageGenCall) []string {
	keys := make([]string, 0, 3)
	if call.ID != "" {
		keys = append(keys, "id:"+call.ID)
	}
	if call.HasOutputIndex {
		keys = append(keys, fmt.Sprintf("output_index:%d", call.OutputIndex))
	}
	if call.ID != "" && call.HasOutputIndex {
		keys = append(keys, fmt.Sprintf("id:%s|output_index:%d", call.ID, call.OutputIndex))
	}
	return keys
}

func mergeImageGenCall(dst *ImageGenCall, src ImageGenCall) {
	if dst == nil {
		return
	}
	if src.ID != "" {
		dst.ID = src.ID
	}
	if src.HasOutputIndex {
		dst.OutputIndex = src.OutputIndex
		dst.HasOutputIndex = true
	}
	if src.Status != "" {
		dst.Status = src.Status
	}
	if src.Result != "" {
		dst.Result = src.Result
	}
	if src.Size != "" {
		dst.Size = src.Size
	}
	if src.Quality != "" {
		dst.Quality = src.Quality
	}
	if src.OutputFormat != "" {
		dst.OutputFormat = src.OutputFormat
	}
	if src.Background != "" {
		dst.Background = src.Background
	}
	if src.RevisedPrompt != "" {
		dst.RevisedPrompt = src.RevisedPrompt
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
}

func imageGenCallFailureFromItem(item map[string]any) ImageGenCallFailure {
	return ImageGenCallFailure{
		ID:               jsonString(item["id"]),
		Status:           jsonString(item["status"]),
		ErrorType:        nestedJSONString(item["error"], "type"),
		ErrorCode:        nestedJSONString(item["error"], "code"),
		Message:          nestedJSONString(item["error"], "message"),
		IncompleteReason: nestedJSONString(item["incomplete_details"], "reason"),
	}
}

func summarizeImageGenCallItem(item map[string]any) string {
	parts := make([]string, 0, 5)
	if id := jsonString(item["id"]); id != "" {
		parts = append(parts, "id="+id)
	}
	if status := jsonString(item["status"]); status != "" {
		parts = append(parts, "status="+status)
	}
	if typ := nestedJSONString(item["error"], "type"); typ != "" {
		parts = append(parts, "error_type="+typ)
	}
	if code := nestedJSONString(item["error"], "code"); code != "" {
		parts = append(parts, "error_code="+code)
	}
	if msg := nestedJSONString(item["error"], "message"); msg != "" {
		parts = append(parts, "error="+truncate(msg, 200))
	}
	if reason := nestedJSONString(item["incomplete_details"], "reason"); reason != "" {
		parts = append(parts, "incomplete_reason="+reason)
	}
	if raw, err := json.Marshal(item); err == nil && len(raw) > 0 {
		parts = append(parts, "item="+truncate(string(raw), 500))
	}
	if len(parts) == 0 {
		return "image_generation_call result 为空"
	}
	return strings.Join(parts, ", ")
}

func nestedJSONString(value any, key string) string {
	obj, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	return jsonString(obj[key])
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func jsonInt(value any) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case float32:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case protocol.JSONNumber:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	}
	return 0
}

func hasJSONKey(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	_, ok := m[key]
	return ok
}
