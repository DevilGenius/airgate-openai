package gateway

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

const nativeTokenScheme = generation.ChatTokens
const nativeAPIBase = "https://api.openai.com"

var _ execution.Executor = (*OpenAIGateway)(nil)

func (g *OpenAIGateway) Describe(context.Context) (execution.Description, error) {
	capabilities := protocol.Capabilities{Features: []string{"tools", "tool_choice", "parallel_tools", "strict_tools", "structured_output", "sampling", "service_tier", "reasoning"}}
	apiRule := execution.BaseURLRule{Default: nativeAPIBase, OptionalSuffix: "/v1"}
	oauthRule := execution.BaseURLRule{Default: ChatGPTWSURL, OptionalSuffix: "/responses"}
	endpoint := func(id protocol.ID, rule execution.BaseURLRule) execution.Endpoint {
		return execution.Endpoint{Interface: protocol.Interface{Protocol: id, Operation: "generate", Transport: "http"}, BaseURLRule: rule, HTTPPaths: generation.HTTPPaths(id), MeterScheme: nativeTokenScheme, MeterVersion: 1, Capabilities: capabilities}
	}
	return execution.Description{ContractVersion: execution.ContractVersion,
		Templates: []execution.Template{
			{ID: "api_key", AccountType: "apikey", Interfaces: []execution.Endpoint{endpoint("chat", apiRule), endpoint("responses", apiRule), imageEndpoint(false, apiRule), imageEndpoint(true, apiRule)}},
			{ID: "oauth", AccountType: "oauth", Interfaces: []execution.Endpoint{endpoint("responses", oauthRule)}},
		},
		MeterSchemes: []metering.Scheme{generation.TokenMeter("responses"), {ID: imageMeterScheme, Version: 1, Dimensions: []string{metering.OutputImages}}},
	}, nil
}

type responseStop struct {
	Details jsontext.Value `json:"incomplete_details"`
	Error   jsontext.Value `json:"error"`
}

// A length stop is a metered terminal response, not permission to replay.
func (s responseStop) outputLimitReached() bool {
	var details struct {
		Reason string `json:"reason"`
	}
	return (len(s.Error) == 0 || string(s.Error) == "null") && json.Unmarshal(s.Details, &details) == nil && details.Reason == "max_output_tokens"
}

type responseEvent struct {
	usageEnvelope
	Type  string         `json:"type"`
	Error jsontext.Value `json:"error"`
}

func (e responseEvent) failed() bool {
	return len(e.Error) != 0 && string(e.Error) != "null" || e.Type == "error" ||
		e.Type == "response.failed" || e.Type == "response.incomplete" && !e.outputLimitReached()
}

func (e responseEvent) outputLimitReached() bool {
	return e.Type == "response.incomplete" && e.Response != nil && e.Response.outputLimitReached()
}

func executionFailure(evidence execution.Evidence, class execution.FailureClass, message string) execution.Result {
	return execution.Result{Status: execution.Failed, Evidence: evidence, Failure: &execution.Failure{Class: class, Message: message}}
}

// Execute performs at most one generation send for the physical model chosen by Core.
func (g *OpenAIGateway) Execute(ctx context.Context, req execution.Request, sink execution.Sink) (execution.Result, error) {
	if req.Input.Native != nil && len(req.Input.Native.Body) <= 16<<20 {
		var blocked bool
		ctx, req, blocked = g.beginExecutionSafety(ctx, req)
		if blocked {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "request blocked by safety policy"), nil
		}
	}
	if req.Account.Type == "oauth" {
		result, err := g.executeOAuthNative(ctx, req, sink)
		return applyOAuthAccessPolicy(req, result), err
	}
	if req.Account.Platform != "openai" || req.Account.Type != "apikey" || req.Account.Credentials["api_key"] == "" || req.Input.Native == nil || req.Input.Semantic != nil || req.Continuation != nil || sink == nil || req.Model == "" || req.Deadline.IsZero() {
		return executionFailure(execution.NotSent, execution.Unsupported, "unsupported native execution request"), nil
	}
	image := req.Interface == imageGenerate || req.Interface == imageEdit
	if !image && (req.Operation != "generate" || req.Transport != "http" || (req.Protocol != "chat" && req.Protocol != "responses")) {
		return executionFailure(execution.NotSent, execution.Unsupported, "unsupported execution interface"), nil
	}
	if len(req.Input.Native.Body) > 16<<20 {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "request exceeds limit"), nil
	}
	var body map[string]jsontext.Value
	if err := json.Unmarshal(req.Input.Native.Body, &body); err != nil || body == nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "request must be a JSON object"), nil
	}
	if !image {
		if err := validateNativeTokenRequest(body); err != nil {
			return executionFailure(execution.NotSent, execution.Unsupported, err.Error()), nil
		}
	}
	stream := false
	if raw, exists := body["stream"]; exists {
		if err := json.Unmarshal(raw, &stream); err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid stream flag"), nil
		}
	}
	encoded, err := sjson.SetBytes(req.Input.Native.Body, "model", req.Model)
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid model field"), nil
	}
	contentType := "application/json"
	if image {
		if stream {
			return executionFailure(execution.NotSent, execution.Unsupported, "streaming image operation unavailable"), nil
		}
		encoded, contentType, err = encodeImage(ctx, req, body)
		if err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
		}
	}
	if stream && req.Protocol == "chat" {
		encoded, err = sjson.SetBytes(encoded, "stream_options.include_usage", true)
		if err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid stream options"), nil
		}
	}
	base := strings.TrimRight(req.Account.Credentials["base_url"], "/")
	if base == "" {
		base = nativeAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid API endpoint"), nil
	}
	if !strings.HasSuffix(u.Path, "/v1") {
		u.Path += "/v1"
	}
	switch req.Interface {
	case imageGenerate:
		u.Path += "/images/generations"
	case imageEdit:
		u.Path += "/images/edits"
	default:
		if req.Protocol == "chat" {
			u.Path += "/chat/completions"
		} else {
			u.Path += "/responses"
		}
	}
	ctx, cancel := context.WithDeadline(ctx, req.Deadline)
	defer cancel()
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(encoded))
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid upstream request"), nil
	}
	upstream.Header.Set("Authorization", "Bearer "+req.Account.Credentials["api_key"])
	upstream.Header.Set("Content-Type", contentType)
	if beta := req.Input.Native.Headers["openai-beta"]; beta != "" {
		upstream.Header.Set("OpenAI-Beta", beta)
	}
	if req.Protocol == "responses" && hasCompactionTrigger(encoded) {
		ensureRemoteCompactionV2Header(upstream.Header)
	}
	if stream {
		upstream.Header.Set("Accept", "text/event-stream")
	}
	id, err := strconv.ParseInt(req.Account.ID, 10, 64)
	if err != nil || id <= 0 {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid account identity"), nil
	}
	if req.Account.ProxyURL != "" && g.transportPool == nil {
		return executionFailure(execution.NotSent, execution.Transient, "proxy transport pool unavailable"), nil
	}
	if req.Account.ProxyURL != "" {
		proxy, err := url.Parse(req.Account.ProxyURL)
		if err != nil || proxy.Host == "" || (proxy.Scheme != "http" && proxy.Scheme != "https" && proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid account proxy"), nil
		}
	}
	client := *g.buildHTTPClient(&sdk.Account{ID: id, Credentials: req.Account.Credentials, ProxyURL: req.Account.ProxyURL})
	// Redirects may resend a generation or expose authorization to another host.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	response, err := client.Do(upstream)
	if err != nil {
		return executionFailure(execution.PossiblyExecuted, execution.Transient, "upstream transport failed"), err
	}
	defer func() { _ = response.Body.Close() }()
	if snapshot := parseCodexUsageFromHeaders(response.Header); snapshot != nil {
		StoreCodexUsage(id, snapshot)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		failure := nativeHTTPFailure(response, req.Protocol, false)
		if image && failure.Failure.Class == execution.RateLimited {
			failure.Failure.RetryAfter = max(failure.Failure.RetryAfter, imageRateLimitMinRetryAfter)
		}
		if failure.Failure.Class == execution.InvalidRequest && (response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed) {
			failure.Failure.Class = execution.Unsupported
		}
		return failure, nil
	}
	result := execution.Result{Status: execution.Completed, Evidence: execution.Executed}
	if !stream {
		data, err := io.ReadAll(io.LimitReader(response.Body, (32<<20)+1))
		if err != nil {
			return result, err
		}
		if len(data) > 32<<20 {
			return result, errors.New("upstream response exceeds limit")
		}
		// A buffered upstream exposes one observable response, not a stream.
		result.Timing.Observe(start, false)
		if image {
			result.Usage, err = imageMeasurement(data)
			if err != nil {
				return result, err
			}
			return result, sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: data}})
		}
		var state struct {
			usageEnvelope
			responseStop
			Status string `json:"status"`
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return result, err
		}
		var meter apiMeter
		result.Usage, err = meter.measure(state.usageEnvelope, req.Protocol)
		if err != nil {
			return result, err
		}
		if (len(state.Error) > 0 && string(state.Error) != "null") || state.Status == "failed" || state.Status == "incomplete" && !state.outputLimitReached() {
			cacheNativeSafetyRejection(ctx, data)
			if result.Usage == nil && nativeContextRejected(data) {
				return contextRejection(result.Timing).WithUpstreamError(data), nil
			}
			return nativeEventFailure(result, data, false)
		}
		if req.Protocol == "chat" && isChatCompletionsOutput(data) || req.Protocol == "responses" && responseItemsHaveOutput(gjson.GetBytes(data, "output")) {
			result.Timing.FirstTokenMs = result.Timing.FirstEventMs
		}
		return result, sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: data}})
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		return result, errors.New("upstream did not return SSE")
	}
	reader := generation.NewSSEReader(response.Body)
	var meter apiMeter
	emitted := false
	for {
		frame, payload, err := reader.Read()
		if err == io.EOF {
			return result, errors.New("upstream stream missing terminal event")
		}
		if err != nil {
			return result, err
		}
		terminal := bytes.Equal(payload, []byte("[DONE]"))
		if terminal && req.Protocol != "chat" {
			return result, errors.New("responses stream missing response.completed")
		}
		if !terminal && len(payload) > 0 {
			if !emitted && bytes.Contains(payload, []byte(`"error"`)) && nativeContextRejected(payload) {
				return contextRejection(result.Timing).WithUpstreamError(payload), nil
			}
			if req.Protocol == "chat" && result.Timing.FirstTokenMs == 0 {
				result.Timing.Observe(start, isChatCompletionsOutput(payload))
			}
			var event responseEvent
			if err := json.Unmarshal(payload, &event); err != nil {
				return result, err
			}
			usage, err := meter.measure(event.usageEnvelope, req.Protocol)
			if err != nil {
				return result, err
			}
			if usage != nil {
				result.Usage = usage
			}
			if event.failed() {
				cacheNativeSafetyRejection(ctx, payload)
				return nativeEventFailure(result, payload, emitted)
			}
			if req.Protocol == "responses" {
				if event.Type != "" && event.Type != "ping" && result.Timing.FirstTokenMs == 0 {
					result.Timing.Observe(start, isResponseOutputEvent(event.Type, payload))
				}
				terminal = event.Type == "response.completed" || event.outputLimitReached()
			}
		}
		if err := sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: frame}}); err != nil {
			return result, err
		}
		emitted = true
		if terminal {
			return result, nil
		}
	}
}

func validateNativeTokenRequest(body map[string]jsontext.Value) error {
	for _, key := range []string{"audio", "modalities", "background"} {
		if _, ok := body[key]; ok {
			return errors.New("operation requires a dedicated media/background executor")
		}
	}
	var tools []struct {
		Type string `json:"type"`
	}
	if raw := body["tools"]; raw != nil {
		if err := json.Unmarshal(raw, &tools); err != nil {
			return err
		}
		for _, tool := range tools {
			if tool.Type != "function" {
				return errors.New("server tools require a dedicated metering scheme")
			}
		}
	}
	// Only inspect content-bearing fields, not user-defined JSON tool schemas.
	for _, key := range []string{"messages", "input"} {
		raw := body[key]
		if !mayContainMedia(raw) {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		if nativeHasMedia(value) {
			return errors.New("media input requires a dedicated execution template")
		}
	}
	return nil
}

var nativeMediaTypes = []string{"image_url", "input_image", "input_audio", "input_file", "video", "input_video"}

// The enclosing object was already validated by json.Unmarshal. Avoid building
// a second tree for text-only histories. Escaped names require a decoded check.
func mayContainMedia(raw jsontext.Value) bool {
	if len(raw) == 0 || raw[0] == '"' {
		return false
	}
	if bytes.Contains(raw, []byte(`\u`)) {
		return true
	}
	for _, kind := range nativeMediaTypes {
		if bytes.Contains(raw, []byte(kind)) {
			return true
		}
	}
	return false
}

func nativeHasMedia(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if nativeHasMedia(item) {
				return true
			}
		}
	case map[string]any:
		if kind, _ := v["type"].(string); slices.Contains(nativeMediaTypes, kind) {
			return true
		}
		for _, key := range []string{"content", "input", "output"} {
			if nativeHasMedia(v[key]) {
				return true
			}
		}
	}
	return false
}
