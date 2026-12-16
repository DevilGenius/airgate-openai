package gateway

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

const upstreamSSEMaxLineBytes = maxResponseEventBytes + len("data: ") + 2

// stallGuardBody cancels the upstream request when a stream stays idle too long.
// Continuous reads keep the stream alive, so long active responses are not cut
// off only because their total duration is high.
type stallGuardBody struct {
	rc     io.ReadCloser
	cancel context.CancelFunc
	idle   time.Duration

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool

	closeOnce sync.Once
	closeErr  error
}

func newStallGuardBody(rc io.ReadCloser, idle time.Duration, cancel context.CancelFunc) io.ReadCloser {
	if idle <= 0 || cancel == nil {
		return rc
	}
	g := &stallGuardBody{rc: rc, cancel: cancel, idle: idle}
	g.timer = time.AfterFunc(idle, g.timeout)
	return g
}

func (g *stallGuardBody) timeout() {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return
	}
	g.stopped = true
	g.mu.Unlock()

	g.cancel()
	_ = g.closeUnderlying()
}

func (g *stallGuardBody) Read(p []byte) (int, error) {
	n, err := g.rc.Read(p)
	if n > 0 {
		g.mu.Lock()
		if !g.stopped {
			g.timer.Reset(g.idle)
		}
		g.mu.Unlock()
	}
	return n, err
}

func (g *stallGuardBody) closeUnderlying() error {
	g.closeOnce.Do(func() {
		g.closeErr = g.rc.Close()
	})
	return g.closeErr
}

func (g *stallGuardBody) Close() error {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
	g.timer.Stop()
	return g.closeUnderlying()
}

// ParseSSEStream 从 SSE 流中解析事件，通过 handler 回调输出，返回统一的 WSResult
// 供 cmd/chat 等外部调用者复用，与 ReceiveWSResponse 签名对齐
func ParseSSEStream(reader io.Reader, handler WSEventHandler, contexts ...context.Context) WSResult {
	start := time.Now()
	result := WSResult{}
	var textBuilder strings.Builder
	var reasoningBuilder strings.Builder
	var outputItems responsesOutputAccumulator
	budget := streamResponseBudget{limit: responseLimitFor(imageRequestContext(contexts))}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), upstreamSSEMaxLineBytes)

	for scanner.Scan() {
		line := scanner.Text()
		data, ok := extractSSEData(line)
		if err := budget.take(len(data), len(line)+1); err != nil {
			result.Err = err
			if closer, ok := reader.(io.Closer); ok {
				_ = closer.Close()
			}
			break
		}

		if !ok || len(data) == 0 || data == "[DONE]" {
			continue
		}

		var ev map[string]any
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}

		eventType := jsonString(ev["type"])
		if eventType == "" {
			eventType = streamDiagnosticEventType(data)
		}
		data = string(outputItems.apply(eventType, []byte(data)))
		if outputItems.err != nil {
			result.Err = outputItems.err
			budget.limit.trip()
			if closer, ok := reader.(io.Closer); ok {
				_ = closer.Close()
			}
			break
		}

		if handler != nil {
			handler.OnRawEvent(eventType, []byte(data))
			if err := handlerResponseError(handler); err != nil {
				result.Err = err
				if errors.Is(err, errResponseTooLarge) {
					budget.limit.trip()
				}
				if closer, ok := reader.(io.Closer); ok {
					_ = closer.Close()
				}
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
			result.CompletedEventRaw = append([]byte(nil), []byte(data)...)
			if resp, ok := ev["response"].(map[string]any); ok {
				mergeResponseMetadata(&result, resp)
				result.StopReason = jsonString(resp["stop_reason"])
				extractUsageFromResponseMap(&result, resp)
			}
			finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
			return result

		case "response.failed":
			result.FailedEventRaw = append([]byte(nil), []byte(data)...)
			if resp, ok := ev["response"].(map[string]any); ok {
				extractUsageFromResponseMap(&result, resp)
				mergeResponseMetadata(&result, resp)
			}
			if failureErr := parseResponsesFailureEvent(eventType, []byte(data)); failureErr != nil {
				result.Err = failureErr
			} else {
				result.Err = fmt.Errorf("上游错误: %s", data)
			}
			finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
			return result

		case "error":
			result.FailedEventRaw = append([]byte(nil), []byte(data)...)
			if failureErr := parseResponsesFailureEvent(eventType, []byte(data)); failureErr != nil {
				result.Err = failureErr
			} else {
				result.Err = fmt.Errorf("上游错误: %s", data)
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
				result.CompletedEventRaw = append([]byte(nil), []byte(data)...)
				result.StopReason = reason
			} else {
				result.Err = fmt.Errorf("响应不完整: %s", reason)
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

	if err := scanner.Err(); err != nil && result.Err == nil {
		result.Err = fmt.Errorf("读取 SSE 失败: %w", err)
		if errors.Is(err, bufio.ErrTooLong) {
			result.Err = errResponseTooLarge
		}
	}

	if errors.Is(result.Err, errResponseTooLarge) {
		budget.limit.trip()
		if closer, ok := reader.(io.Closer); ok {
			_ = closer.Close()
		}
	}
	finalizeWSResult(&result, &textBuilder, &reasoningBuilder, start)
	return result
}

func streamDiagnosticEventType(data string) string {
	eventType := strings.TrimSpace(gjson.Get(data, "type").String())
	if eventType != "" {
		return eventType
	}
	if gjson.Get(data, "choices").Exists() {
		return "chat.completion.chunk"
	}
	if gjson.Get(data, "error").Exists() {
		return "error"
	}
	if data == "[DONE]" {
		return "[DONE]"
	}
	return ""
}

func extractSSEData(line string) (string, bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	s := line[5:]
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	return s, true
}

// parseResponsesFailureEvent 统一解析 Responses API 的 SSE / WebSocket 失败事件。
// 调用方已经完成事件类型分发，因此这里只在终止失败分支执行。
func parseResponsesFailureEvent(eventType string, data []byte) error {
	switch eventType {
	case "response.failed":
		if failure := classifyResponsesFailure(data); failure != nil {
			return failure
		}
	case "error":
		if failure := classifyWSErrorEvent(data); failure != nil {
			return failure
		}
		if failure := classifyGenericSSEErrorEvent(data); failure != nil {
			return failure
		}
	case "response.incomplete":
		reason := gjson.GetBytes(data, "response.incomplete_details.reason").String()
		if reason == "max_output_tokens" {
			return nil
		}
		if reason == "" {
			reason = "unknown"
		}
		return fmt.Errorf("上游返回不完整响应: %s", reason)
	}
	return nil
}

func isResponsesTerminalEvent(eventType string) bool {
	switch eventType {
	case "response.completed", "response.done", "response.incomplete", "response.failed", "error":
		return true
	default:
		return false
	}
}

func cacheCreationTokensFromUsage(usage gjson.Result) int {
	return cacheCreationTokensFromFields(func(path string) (int, bool) {
		value := usage.Get(path)
		return int(value.Int()), value.Exists()
	})
}

func collectImageGenCallSummaryFromItem(item gjson.Result) (bool, string) {
	if item.Get("type").String() != "image_generation_call" {
		return false, ""
	}
	result := item.Get("result").String()
	if result == "" {
		return false, ""
	}
	size := item.Get("size").String()
	if size == "" {
		if actualSize, ok := imageActualSizeFromBase64(result); ok {
			size = actualSize
		}
	}
	return true, size
}

// retryDelayPattern 匹配 "try again in Ns" / "try again in Nms" 格式
var retryDelayPattern = regexp.MustCompile(`(?i)(?:try again in|retry after)\s*(\d+(?:\.\d+)?)\s*(ms|milliseconds?|seconds?|s|minutes?|m|hours?|h)\b`)

// parseRetryDelay 从错误消息中提取建议重试延迟
func parseRetryDelay(msg string) time.Duration {
	matches := retryDelayPattern.FindStringSubmatch(msg)
	if len(matches) < 3 {
		return 0
	}
	val, err := strconv.ParseFloat(matches[1], 64)
	if err != nil {
		return 0
	}
	unit := time.Second
	switch strings.ToLower(matches[2]) {
	case "ms", "millisecond", "milliseconds":
		unit = time.Millisecond
	case "m", "minute", "minutes":
		unit = time.Minute
	case "h", "hour", "hours":
		unit = time.Hour
	}
	return time.Duration(min(val*float64(unit), float64(7*24*time.Hour)))
}

func containsAny(values ...string) bool {
	if len(values) < 4 {
		return false
	}
	haystacks := []string{
		strings.ToLower(values[0]),
		strings.ToLower(values[1]),
		strings.ToLower(values[2]),
	}
	for i := 3; i < len(values); i++ {
		kw := strings.ToLower(values[i])
		if kw == "" {
			continue
		}
		for _, hay := range haystacks {
			if strings.Contains(hay, kw) {
				return true
			}
		}
	}
	return false
}
