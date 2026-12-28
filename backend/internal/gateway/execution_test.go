package gateway

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

const compactV2TestBody = `{"model":"gpt-5.6-sol","stream":true,"input":[{"role":"user","content":"Remember release 42"},{"type":"compaction_trigger"}]}`

var consumeNativeOAuth = (nativeOAuthTurn{}).consume

type nativeExecutionSink struct {
	checkpoints []execution.Snapshot
	strings.Builder
}

func (s *nativeExecutionSink) Checkpoint(_ context.Context, snapshot execution.Snapshot) error {
	s.checkpoints = append(s.checkpoints, snapshot.Clone())
	return nil
}

func (s *nativeExecutionSink) Emit(_ context.Context, output protocol.Output) error {
	_, err := s.Write(output.Native.Data)
	return err
}

func nativeExecutionRequest(url string) execution.Request {
	return execution.Request{Interface: protocol.Interface{Protocol: "chat", Operation: "generate", Transport: "http"}, RequestID: "root", AttemptID: "attempt", AdapterVersion: "1", Account: execution.Account{ID: "1", Platform: "openai", Type: "apikey", Credentials: map[string]string{"api_key": "secret", "base_url": url}}, Model: "mapped", Deadline: time.Now().Add(time.Minute), Input: protocol.Input{Native: &protocol.RawRequest{Body: []byte(`{"model":"original","messages":[{"role":"user","content":"hello"}]}`)}}}
}

func TestNativeExecutionUsesMappedModelAndReportsOnlyUsage(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("wrong native request", r.URL.Path)
		}
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil || body["model"] != "mapped" {
			t.Error("mapping was not applied", body)
		}
		_, _ = io.WriteString(w, `{"model":"mapped","service_tier":"priority","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":30},"completion_tokens_details":{"reasoning_tokens":5}}}`)
	}))
	defer server.Close()
	g := &OpenAIGateway{}
	description, err := g.Describe(context.Background())
	if err != nil || description.Validate() != nil {
		t.Fatal(description, err)
	}
	sink := &nativeExecutionSink{}
	result, err := g.Execute(context.Background(), nativeExecutionRequest(server.URL), sink)
	if err != nil || result.Status != execution.Completed || result.Usage == nil || !result.Usage.Complete || calls != 1 {
		t.Fatalf("%+v %v calls=%d", result, err, calls)
	}
	if result.Timing.FirstEventMs <= 0 || result.Timing.WSDialMs != 0 || result.Timing.FirstTokenMs != 0 {
		t.Fatal(result.Timing)
	}
	item := result.Usage.Items[0]
	if item.Dimensions["input"] != "70" || item.Dimensions["cache_read"] != "30" || item.Dimensions["cache_write"] != "0" || item.Attributes["service_tier"] != "priority" {
		t.Fatal(item)
	}
	if sink.Len() == 0 {
		t.Fatal("no native response")
	}
}

func TestNativeExecutionDoesNotRetryOrFollowRedirect(t *testing.T) {
	for _, code := range []int{401, 403, 429, 503, 307} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Location", "/another-generation")
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(code)
			}))
			defer server.Close()
			result, err := (&OpenAIGateway{}).Execute(context.Background(), nativeExecutionRequest(server.URL), &nativeExecutionSink{})
			if err != nil || result.Status != execution.Failed || calls != 1 {
				t.Fatal(result, err, calls)
			}
			if result.Failure.HTTPStatus != code || (code == 429 && result.Failure.RetryAfter != 17*time.Second) {
				t.Fatal(result.Failure)
			}
			if code == 503 && result.Evidence != execution.PossiblyExecuted {
				t.Fatal("unsafe replay evidence")
			}
		})
	}
}

func TestNativeHTTPFailureScope(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		class  execution.FailureClass
		scope  execution.FailureScope
	}{
		{502, `{"error":{"message":"overloaded"}}`, execution.Transient, execution.ScopeModelFamily},
		{502, `{"error":{"message":"bad gateway"}}`, execution.Transient, ""},
		{403, `{"error":{"code":"insufficient_quota"}}`, execution.QuotaExhausted, ""},
		{403, `{"error":{"code":"quota_information_unavailable"}}`, execution.Authentication, ""},
	} {
		result := nativeHTTPFailure(&http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, "responses", false)
		if result.Validate() != nil || result.Failure.Class != tc.class || result.Failure.Scope != tc.scope || result.Failure.HTTPStatus != tc.status {
			t.Fatal(tc, result.Failure)
		}
	}
}

func TestNativeExecutionSSEUsageAndTerminal(t *testing.T) {
	for _, terminal := range []bool{true, false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": keepalive\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"service_tier\":\"default\",\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\n")
			if terminal {
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}
		}))
		req := nativeExecutionRequest(server.URL)
		req.Input.Native.Body = []byte(`{"model":"x","stream":true,"messages":[]}`)
		result, err := (&OpenAIGateway{}).Execute(context.Background(), req, &nativeExecutionSink{})
		server.Close()
		if result.Timing.FirstEventMs <= 0 || result.Timing.FirstTokenMs != result.Timing.FirstEventMs || result.Timing.WSDialMs != 0 {
			t.Fatal(terminal, result.Timing)
		}
		if (err == nil) != terminal || result.Usage == nil || !result.Usage.Complete {
			t.Fatalf("terminal=%v result=%+v error=%v", terminal, result, err)
		}
	}
}

func TestNativeResponsesLengthStopIsMetered(t *testing.T) {
	const response = `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"service_tier":"default","output":[],"usage":{"input_tokens":2,"output_tokens":32,"input_tokens_details":{"cached_tokens":0}}}`
	for _, stream := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]jsontext.Value
			if err := json.UnmarshalRead(r.Body, &body); err != nil || string(body["max_output_tokens"]) != "32" {
				t.Error("lost output limit", err)
			}
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"type":"response.incomplete","response":`+response+"}\n\n")
				return
			}
			_, _ = io.WriteString(w, response)
		}))
		req := nativeExecutionRequest(server.URL)
		req.Protocol = "responses"
		req.Input.Native.Body, _ = json.Marshal(map[string]any{"input": "hello", "max_output_tokens": 32, "stream": stream})
		sink := &nativeExecutionSink{}
		result, err := (&OpenAIGateway{}).Execute(context.Background(), req, sink)
		server.Close()
		if err != nil || result.Status != execution.Completed || result.Usage == nil || !result.Usage.Complete || !strings.Contains(sink.String(), `"reason":"max_output_tokens"`) {
			t.Fatal(result, err, sink.String())
		}
	}
	var stop responseStop
	if err := json.Unmarshal([]byte(`{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}`), &stop); err != nil || stop.outputLimitReached() {
		t.Fatal("treated a different interruption as a length stop")
	}
}

func nativeAPIUsage(data []byte, iface protocol.ID) (*metering.Measurement, error) {
	var meter apiMeter
	return meter.observe(data, iface)
}

func (meter *apiMeter) observe(data []byte, iface protocol.ID) (*metering.Measurement, error) {
	var event responseEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, err
	}
	return meter.measure(event.usageEnvelope, iface)
}

func TestNativeCompatibleUsageWithoutTierPreservesMeteredTokens(t *testing.T) {
	for id, data := range map[protocol.ID]string{
		"responses": `{"type":"response.completed","response":{"usage":{"input_tokens":2645,"output_tokens":89,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":50}}}}`,
		"chat":      `{"usage":{"prompt_tokens":2645,"completion_tokens":89,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":50}}}`,
	} {
		u, err := nativeAPIUsage([]byte(data), id)
		if err != nil || u == nil || !u.Complete || len(u.Items) != 1 {
			t.Fatal(id, u, err)
		}
		item := u.Items[0]
		if item.Attributes["service_tier"] != defaultServiceTier || item.Attributes["reasoning_tokens"] != "50" || item.Dimensions["input"] != "2645" || item.Dimensions["output"] != "89" {
			t.Fatal("wrong default tier or token counts", item)
		}
	}
}

func TestNativeUsageCumulativeFramesPreserveTierAndKnownBuckets(t *testing.T) {
	desc, err := (&OpenAIGateway{}).Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if fallback := desc.MeterSchemes[0].Attributes["service_tier"].Default; fallback == nil || *fallback != "default" {
		t.Fatal(fallback)
	}
	var meter apiMeter
	for _, data := range []string{`{"service_tier":"priority"}`, `{"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":20},"completion_tokens":1}}`} {
		if _, err := meter.observe([]byte(data), "chat"); err != nil {
			t.Fatal(err)
		}
	}
	m, err := meter.observe([]byte(`{"usage":{"completion_tokens":4}}`), "chat")
	if err != nil || !m.Complete || m.Items[0].Attributes["service_tier"] != "priority" || m.Items[0].Dimensions["input"] != "80" || m.Items[0].Dimensions["output"] != "4" {
		t.Fatal(m, err)
	}
	m, err = nativeAPIUsage([]byte(`{"response":{"usage":{"input_tokens":19,"input_tokens_details":{"cached_tokens":7}}}}`), "responses")
	if err != nil || m.Complete || m.Items[0].Dimensions["input"] != "12" || m.Items[0].Dimensions["output"] != "" {
		t.Fatal(m, err)
	}
}

func TestNativeUsageEnvelopePrecedence(t *testing.T) {
	usage, err := nativeAPIUsage([]byte(`{"service_tier":"default","usage":{"input_tokens":999},"response":{"service_tier":"priority","usage":{"input_tokens":12,"output_tokens":3,"input_tokens_details":{"cached_tokens":2}}}}`), "responses")
	if err != nil || usage == nil || !usage.Complete || usage.Items[0].Attributes["service_tier"] != "priority" || usage.Items[0].Dimensions["input"] != "10" {
		t.Fatal(usage, err)
	}
	for _, raw := range []string{`{"response":{"response":{}}}`, `{"usage":{},"usage":{}}`, `{"response":{"usage":{}}} {}`} {
		if _, err := nativeAPIUsage([]byte(raw), "responses"); err == nil {
			t.Fatalf("invalid metering envelope accepted: %s", raw)
		}
	}
}

func TestNativeUsagePartialTotals(t *testing.T) {
	for _, data := range []string{`{"usage":{"prompt_tokens":8,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":2}}}`, `{"usage":{"completion_tokens":3,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":2}}}`} {
		m, err := nativeAPIUsage([]byte(data), "chat")
		if err != nil || m == nil || m.Complete || m.Items[0].Dimensions["input"] != "6" || m.Items[0].Dimensions["output"] != "3" {
			t.Fatal(m, err)
		}
	}
	m, err := nativeAPIUsage([]byte(`{"usage":{"total_tokens":11}}`), "chat")
	if m == nil || err != nil || m.Items[0].Attributes["total_tokens"] != "11" || len(m.Items[0].Dimensions) != 0 {
		t.Fatal(m, err)
	}
}

func TestNativeUsageDefaultsMissingCacheReadToZero(t *testing.T) {
	for _, tc := range []struct {
		protocol protocol.ID
		data     string
	}{
		{"chat", `{"usage":{"prompt_tokens":8627,"completion_tokens":162,"total_tokens":8789}}`},
		{"responses", `{"response":{"usage":{"input_tokens":8627,"output_tokens":162,"input_tokens_details":{}}}}`},
	} {
		usage, err := nativeAPIUsage([]byte(tc.data), tc.protocol)
		if err != nil || usage == nil || !usage.Complete {
			t.Fatal(tc.protocol, usage, err)
		}
		d := usage.Items[0].Dimensions
		if d["input"] != "8627" || d["output"] != "162" || d["cache_read"] != "0" || d["cache_write"] != "0" {
			t.Fatal(tc.protocol, d)
		}
	}
	var meter apiMeter
	partial, err := meter.observe([]byte(`{"usage":{"prompt_tokens":10}}`), "chat")
	if err != nil || partial == nil || partial.Complete {
		t.Fatal(partial, err)
	}
	final, err := meter.observe([]byte(`{"usage":{"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}`), "chat")
	if err != nil || final == nil || !final.Complete || final.Items[0].Dimensions["cache_read"] != "3" || final.Items[0].Dimensions["input"] != "7" {
		t.Fatal(final, err)
	}
}

func TestNativeUsageRequiresPositiveTokenTotals(t *testing.T) {
	for _, tc := range []struct {
		protocol            protocol.ID
		data, input, output string
	}{
		{"chat", `{"usage":{"prompt_tokens":0,"completion_tokens":2}}`, "0", "2"},
		{"chat", `{"usage":{"prompt_tokens":10,"completion_tokens":0}}`, "10", "0"},
		{"responses", `{"usage":{"input_tokens":0,"output_tokens":0}}`, "0", "0"},
		{"responses", `{"usage":{"input_tokens":10,"output_tokens":0,"input_tokens_details":{"cached_tokens":0}}}`, "10", "0"},
	} {
		m, err := nativeAPIUsage([]byte(tc.data), tc.protocol)
		if err != nil || m == nil || m.Complete || m.Items[0].Dimensions["input"] != tc.input || m.Items[0].Dimensions["output"] != tc.output {
			t.Fatal(tc.data, m, err)
		}
	}
	var meter apiMeter
	m, err := meter.observe([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":10}}}`), "chat")
	if err != nil || m == nil || m.Complete {
		t.Fatal(m, err)
	}
	m, err = meter.observe([]byte(`{"usage":{"completion_tokens":2}}`), "chat")
	if err != nil || m == nil || !m.Complete || m.Items[0].Dimensions["input"] != "0" || m.Items[0].Dimensions["cache_read"] != "10" {
		t.Fatal(m, err)
	}
}

func TestNativeTokenSchemeValidatesTokenCounts(t *testing.T) {
	_, err := nativeAPIUsage([]byte(`{"usage":{"prompt_tokens":10.5,"completion_tokens":2}}`), "chat")
	if err == nil {
		t.Fatal("fractional tokens accepted")
	}
	usage, err := nativeAPIUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"audio_tokens":1}}}`), "chat")
	if err != nil || usage == nil || usage.Items[0].Attributes[metering.InputAudioTokens] != "1" || usage.Items[0].Dimensions["input"] != "10" {
		t.Fatal("media subset lost or counted twice", usage, err)
	}
	if _, err := nativeAPIUsage([]byte(`{"usage":{"input_tokens":1,"input_tokens_details":{"image_tokens":2}}}`), "responses"); err == nil {
		t.Fatal("media exceeds input")
	}
}

func TestNativeChatServiceTierNormalizationCacheKeyAndUsageFallback(t *testing.T) {
	longKey := strings.Repeat("k", 80)
	for _, tc := range []struct {
		name           string
		body           string
		headers        map[string]string
		wantSentTier   string
		wantBilledTier string
		checkCacheKey  bool
	}{
		{
			name:           "omitted defaults to default",
			body:           `{"model":"x","messages":[{"role":"user","content":"hi"}]}`,
			wantSentTier:   "default",
			wantBilledTier: "default",
		},
		{
			name:           "fast normalizes to priority and falls back for billing",
			body:           `{"model":"x","service_tier":"fast","prompt_cache_key":"` + longKey + `","messages":[{"role":"user","content":"hi"}]}`,
			wantSentTier:   "priority",
			wantBilledTier: "priority",
			checkCacheKey:  true,
		},
		{
			name:           "group override wins and falls back for billing",
			body:           `{"model":"x","service_tier":"default","messages":[{"role":"user","content":"hi"}]}`,
			headers:        map[string]string{"x-airgate-service-tier": "flex"},
			wantSentTier:   "flex",
			wantBilledTier: "flex",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.UnmarshalRead(r.Body, &gotBody); err != nil {
					t.Error(err)
				}
				// Omit service_tier in upstream response to exercise requested-tier billing fallback.
				_, _ = io.WriteString(w, `{"model":"mapped","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":0}}}`)
			}))
			defer server.Close()
			req := nativeExecutionRequest(server.URL)
			req.Input.Native.Body = []byte(tc.body)
			req.Input.Native.Headers = tc.headers
			result, err := (&OpenAIGateway{}).Execute(context.Background(), req, &nativeExecutionSink{})
			if err != nil || result.Status != execution.Completed || result.Usage == nil {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if gotBody["service_tier"] != tc.wantSentTier {
				t.Fatalf("sent service_tier=%v, want %s", gotBody["service_tier"], tc.wantSentTier)
			}
			if tc.checkCacheKey {
				key, _ := gotBody["prompt_cache_key"].(string)
				if key == "" || key == longKey || len(key) > maxUpstreamPromptCacheKeyLength {
					t.Fatalf("prompt_cache_key not normalized: %q", key)
				}
			}
			if got := result.Usage.Items[0].Attributes["service_tier"]; got != tc.wantBilledTier {
				t.Fatalf("billed service_tier=%q, want %q", got, tc.wantBilledTier)
			}
		})
	}
}
