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
	capabilities := protocol.Capabilities{Features: []string{"tools", "tool_choice", "parallel_tools", "strict_tools", "structured_output", "sampling", "service_tier", "reasoning", "image", "audio", "video", "file"}}
	apiRule := execution.BaseURLRule{Default: nativeAPIBase, OptionalSuffix: "/v1"}
	oauthRule := execution.BaseURLRule{Default: ChatGPTWSURL, OptionalSuffix: "/responses"}
	endpoint := func(id protocol.ID, rule execution.BaseURLRule) execution.Endpoint {
		caps := capabilities
		if id == "responses" {
			caps.Features = append(slices.Clone(caps.Features), "search", "image_generation")
		}
		return execution.Endpoint{Interface: protocol.Interface{Protocol: id, Operation: "generate", Transport: "http"}, BaseURLRule: rule, HTTPPaths: generation.HTTPPaths(id), MeterScheme: nativeTokenScheme, MeterVersion: 1, Capabilities: caps}
	}
	return execution.Description{ContractVersion: execution.ContractVersion,
		Templates: []execution.Template{
			{ID: "api_key", AccountType: "apikey", Interfaces: []execution.Endpoint{endpoint("chat", apiRule), endpoint("responses", apiRule), imageEndpoint(false, apiRule), imageEndpoint(true, apiRule)}},
			{ID: "oauth", AccountType: "oauth", Interfaces: []execution.Endpoint{endpoint("responses", oauthRule), imageEndpoint(false, oauthRule), imageEndpoint(true, oauthRule)}},
		},
		MeterSchemes: []metering.Scheme{generation.TokenMeter("responses"), imageOutputMeter()},
	}, nil
}

type responseStop struct {
	Status  string         `json:"status"`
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

func (s responseStop) failed() bool {
	return s.Status == "failed" || len(s.Error) != 0 && string(s.Error) != "null" || s.Status == "incomplete" && !s.outputLimitReached()
}

func (e responseEvent) failed() bool {
	if e.Response != nil && e.Response.failed() {
		return true
	}
	return len(e.Error) != 0 && string(e.Error) != "null" || e.Type == "error" ||
		e.Type == "response.failed" || e.Type == "response.incomplete" && !e.outputLimitReached()
}

func (e responseEvent) outputLimitReached() bool {
	return e.Type == "response.incomplete" && e.Response != nil && e.Response.outputLimitReached()
}

func executionFailure(evidence execution.Evidence, class execution.FailureClass, message string) execution.Result {
	return execution.Result{Status: execution.Failed, Evidence: evidence, Failure: &execution.Failure{Class: class, Message: message}}
}

// Upstream bytes and emitted bytes have separate cumulative budgets: a
// recovered terminal event can be larger than its sparse upstream snapshot.
type nativeOutputBudget struct {
	execution.Sink
	streamResponseBudget
}

func (s *nativeOutputBudget) Emit(ctx context.Context, output protocol.Output) error {
	if err := s.take(len(output.Native.Data), len(output.Native.Data)); err != nil {
		return err
	}
	return s.Sink.Emit(ctx, output)
}

// Execute performs at most one generation send for the physical model chosen by Core.
func (g *OpenAIGateway) Execute(ctx context.Context, req execution.Request, sink execution.Sink) (execution.Result, error) {
	oauth := req.Account.Type == "oauth"
	if req.Account.Platform != "openai" || (!oauth && (req.Account.Type != "apikey" || req.Account.Credentials["api_key"] == "")) || req.Input.Native == nil || req.Input.Semantic != nil || req.Continuation != nil || sink == nil || req.Model == "" || req.Deadline.IsZero() {
		return executionFailure(execution.NotSent, execution.Unsupported, "unsupported native execution request"), nil
	}
	image := req.Interface == imageGenerate || req.Interface == imageEdit
	if !image && (req.Operation != "generate" || req.Transport != "http" || req.Protocol != "responses" && (oauth || req.Protocol != "chat")) {
		return executionFailure(execution.NotSent, execution.Unsupported, "unsupported execution interface"), nil
	}
	if len(req.Input.Native.Body) > generation.MaxMediaBody {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "request exceeds limit"), nil
	}
	ctx, cancel := context.WithDeadline(ctx, req.Deadline)
	defer cancel()
	ctx, req, blocked := g.beginExecutionSafety(ctx, req)
	if blocked {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "request blocked by safety policy"), nil
	}
	var body map[string]jsontext.Value
	if err := json.Unmarshal(req.Input.Native.Body, &body); err != nil || body == nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "request must be a JSON object"), nil
	}
	if !image {
		if len(req.Input.Native.Body) > 16<<20 && !nativeMediaInput(body) {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "request exceeds limit"), nil
		}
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
	id, err := strconv.ParseInt(req.Account.ID, 10, 64)
	if err != nil || id <= 0 {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid account identity"), nil
	}
	if req.Account.ProxyURL != "" {
		proxy, err := url.Parse(req.Account.ProxyURL)
		if err != nil || proxy.Host == "" || (proxy.Scheme != "http" && proxy.Scheme != "https" && proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid account proxy"), nil
		}
	}
	limit := &responseLimit{streamBytes: g.streamResponseLimitBytes()}
	ctx = context.WithValue(ctx, responseLimitKey{}, limit)
	sink = &nativeOutputBudget{Sink: sink, streamResponseBudget: streamResponseBudget{limit: limit}}
	if oauth {
		result, err := g.executeOAuthNative(ctx, req, sink, body, stream, id)
		if image && result.Failure != nil && result.Failure.Class == execution.RateLimited && result.Failure.Backoff == nil {
			result.Failure.RetryAfter = max(result.Failure.RetryAfter, imageRateLimitMinRetryAfter)
		}
		return applyOAuthAccessPolicy(req, result), err
	}
	return g.executeAPIKeyNative(ctx, req, sink, body, stream, id)
}

func (g *OpenAIGateway) executeAPIKeyNative(ctx context.Context, req execution.Request, sink execution.Sink, body map[string]jsontext.Value, stream bool, id int64) (execution.Result, error) {
	image := req.Protocol == "images"
	var encoded []byte
	var err error
	var images imageMeter
	contentType := "application/json"
	switch {
	case image:
		encoded, contentType, err = images.encode(ctx, req, body)
	case req.Protocol == "responses":
		if err = prepareNativeResponses(body, nativeProtocolHeaders(req.Input.Native.Headers), openAISessionResolution{}, false); err == nil {
			body["model"], _ = json.Marshal(req.Model)
			encoded, err = json.Marshal(body, json.Deterministic(true))
		}
	default:
		encoded, err = sjson.SetBytes(req.Input.Native.Body, "model", req.Model)
		if tier := normalizeOpenAIWireServiceTier(req.Input.Native.Headers["x-airgate-service-tier"]); err == nil && tier != "" {
			encoded, err = sjson.SetBytes(encoded, "service_tier", tier)
		}
	}
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
	}
	hideChatUsage := stream && req.Protocol == "chat" && gjson.GetBytes(body["stream_options"], "include_usage").Type != gjson.True
	if hideChatUsage {
		encoded, err = sjson.SetBytes(encoded, "stream_options.include_usage", true)
		if err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid stream options"), nil
		}
	}
	if len(encoded) > generation.MaxMediaBody {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "encoded request exceeds limit"), nil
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
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(encoded))
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid upstream request"), nil
	}
	upstream.Header.Set("Authorization", "Bearer "+req.Account.Credentials["api_key"])
	upstream.Header.Set("Content-Type", contentType)
	if beta := req.Input.Native.Headers["openai-beta"]; beta != "" {
		upstream.Header.Set("OpenAI-Beta", beta)
	}
	if req.Protocol == "responses" {
		h := nativeProtocolHeaders(req.Input.Native.Headers)
		passResponsesProtocolHeaders(h, upstream.Header)
		if beta := h.Get(codexBetaFeaturesHeader); beta != "" {
			upstream.Header.Set(codexBetaFeaturesHeader, beta)
		}
		if hasCompactionTrigger(encoded) {
			ensureRemoteCompactionV2Header(upstream.Header)
		}
	}
	if stream && !image {
		upstream.Header.Set("Accept", "text/event-stream")
	}
	if req.Account.ProxyURL != "" && g.transportPool == nil {
		return executionFailure(execution.NotSent, execution.Transient, "proxy transport pool unavailable"), nil
	}
	client := g.buildHTTPClient(&sdk.Account{ID: id, Credentials: req.Account.Credentials, ProxyURL: req.Account.ProxyURL})
	// Redirects may resend a generation or expose authorization to another host.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	// Images REST is buffered upstream even when the client requests SSE.
	response, cancel, err := g.doStreamableUpstream(ctx, client, upstream, stream && !image)
	if err != nil {
		return executionFailure(execution.PossiblyExecuted, execution.Transient, "upstream transport failed"), err
	}
	defer cancel()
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
	if !stream || image {
		data, err := readResponseBody(response)
		if err != nil {
			return result, err
		}
		// A buffered upstream exposes one observable response, not a stream.
		result.Timing.Observe(start, false)
		if image {
			return images.deliver(ctx, sink, result, data, stream)
		}
		var state struct {
			usageEnvelope
			responseStop
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return result, err
		}
		var meter apiMeter
		result.Usage, err = meter.measure(state.usageEnvelope, req.Protocol)
		if err != nil {
			return result, err
		}
		if req.Protocol == "responses" {
			meter.observeImages("", data, &result)
		}
		if state.failed() {
			cacheNativeSafetyRejection(ctx, data)
			if result.Usage == nil && nativeContextRejected(data) {
				return contextRejection(result.Timing).WithUpstreamError(data), nil
			}
			return nativeEventFailure(result, data, false)
		}
		if req.Protocol == "chat" && isChatCompletionsOutput(data) || req.Protocol == "responses" && responseItemsHaveOutput(gjson.GetBytes(data, "output")) {
			result.Timing.FirstTokenMs = result.Timing.FirstEventMs
		}
		if err := sink.Checkpoint(ctx, result.Snapshot(true)); err != nil {
			return result, err
		}
		return result, sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: data}})
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		return result, errors.New("upstream did not return SSE")
	}
	var reader *generation.SSEReader
	if req.Protocol == "responses" {
		reader = generation.NewMediaSSEReader(response.Body)
	} else {
		reader = generation.NewSSEReader(response.Body)
	}
	budget := streamResponseBudget{limit: responseLimitFor(ctx)}
	var meter apiMeter
	var completed responsesOutputAccumulator
	emitted := false
	for {
		frame, payload, err := reader.Read()
		if err == io.EOF {
			return result, errors.New("upstream stream missing terminal event")
		}
		if err != nil {
			return result, err
		}
		if err := budget.take(len(payload), len(frame)); err != nil {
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
			previous := result.Usage
			if err := meter.updateUsage(&result, event.usageEnvelope, req.Protocol); err != nil {
				return result, err
			}
			if req.Protocol == "responses" {
				meter.observeImages(event.Type, payload, &result)
			}
			if event.failed() {
				cacheNativeSafetyRejection(ctx, payload)
				return nativeEventFailure(result, payload, emitted)
			}
			if req.Protocol == "responses" {
				terminal = event.Type == "response.completed" || event.Type == "response.done" || event.outputLimitReached()
			}
			// Some Chat usage-only frames are hidden from the consumer. Publish
			// their cumulative counters before filtering, not only on [DONE].
			if !terminal && result.Usage != nil && (result.Usage != previous || event.Type == "response.output_item.done") {
				if err := sink.Checkpoint(ctx, result.Snapshot(false)); err != nil {
					return result, err
				}
			}
			// Meter the original event before hiding usage requested only by this hop.
			if hideChatUsage && event.hasUsage() {
				filtered, suppress, changed := filterChatCompletionsUsageForClient(payload)
				if suppress {
					continue
				}
				if changed {
					frame, err = replaceSSEPayload(frame, filtered)
					if err != nil {
						return result, err
					}
				}
			}
			if req.Protocol == "responses" {
				if event.Type != "" && event.Type != "ping" && result.Timing.FirstTokenMs == 0 {
					result.Timing.Observe(start, isResponseOutputEvent(event.Type, payload))
				}
				frame, err = completed.streamFrame(event.Type, payload, frame)
				if err != nil {
					return result, err
				}
			}
		}
		if terminal {
			if err := sink.Checkpoint(ctx, result.Snapshot(true)); err != nil {
				return result, err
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
	// Media and hosted tools are native protocol fields. Only asynchronous
	// generation would outlive the execution permit and its usage journal.
	if raw := body["background"]; raw != nil {
		var background bool
		if json.Unmarshal(raw, &background) != nil || background {
			return errors.New("background generation requires an asynchronous endpoint")
		}
		delete(body, "background")
	}
	return nil
}

var nativeMediaTypes = []string{"image_url", "input_image", "input_audio", "input_file", "file", "video", "input_video", "video_url"}

func nativeMediaInput(fields map[string]jsontext.Value) bool {
	for _, key := range []string{"input", "messages"} {
		raw := fields[key]
		if mayContainMedia(raw) && nativeHasMedia(gjson.Parse(readOnlyBytesString(raw))) {
			return true
		}
	}
	return false
}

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

// Inspect the already-validated JSON in place. In particular, do not decode a
// second copy of large base64 strings just to authorize the media size limit.
func nativeHasMedia(value gjson.Result) bool {
	if !value.IsObject() && !value.IsArray() {
		return false
	}
	found := false
	value.ForEach(func(key, item gjson.Result) bool {
		if key.Type == gjson.Number { // array index
			found = nativeHasMedia(item)
			return !found
		}
		switch key.String() {
		case "type":
			found = slices.Contains(nativeMediaTypes, item.String())
		case "content", "input", "output":
			found = nativeHasMedia(item)
		}
		return !found
	})
	return found
}
