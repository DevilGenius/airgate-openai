package gateway

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/DevilGenius/airgate-sdk/execution"
)

func TestNativeOAuthWebSocketKeepsResponsesWireFormat(t *testing.T) {
	for _, stream := range []bool{false, true} {
		calls := 0
		upgrader := websocket.Upgrader{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.URL.Path != "/codex/responses" || r.Header.Get("Authorization") != "Bearer access" {
				t.Error("OAuth token missing")
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = conn.Close() }()
			var input map[string]any
			if err := conn.ReadJSON(&input); err != nil {
				t.Error(err)
				return
			}
			if input["model"] != "mapped" || input["type"] != "response.create" || input["vendor_option"] != "preserved" {
				t.Error(input)
			}
			if _, exists := input["max_output_tokens"]; exists {
				t.Error("null ceiling leaked to WebSocket")
			}
			if _, exists := input["stream"]; exists {
				t.Error("HTTP stream leaked to WS")
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created"}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"hi"}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"model":"mapped","status":"completed","service_tier":"default","output":[],"usage":{"input_tokens":10,"output_tokens":3,"input_tokens_details":{"cached_tokens":2}}}}`))
		}))
		req := nativeExecutionRequest(server.URL)
		req.Protocol = "responses"
		req.Account.Type = "oauth"
		req.Account.Credentials = map[string]string{"access_token": "access", "base_url": "ws" + strings.TrimPrefix(server.URL, "http") + "/codex"}
		req.Input.Native.Body, _ = json.Marshal(map[string]any{"model": "original", "input": "hello", "stream": stream, "vendor_option": "preserved", "max_output_tokens": nil})
		sink := &nativeExecutionSink{}
		result, err := (&OpenAIGateway{}).Execute(context.Background(), req, sink)
		server.Close()
		if err != nil || result.Status != execution.Completed || result.Usage == nil || !result.Usage.Complete || calls != 1 {
			t.Fatal(result, err, calls)
		}
		if timing := result.Timing; timing.WSDialMs <= 0 || timing.FirstEventMs < timing.WSDialMs || timing.FirstTokenMs < timing.FirstEventMs {
			t.Fatalf("stream=%v timing=%+v", stream, timing)
		}
		if !stream && !strings.Contains(sink.String(), `"text":"hi"`) {
			t.Fatal("lost native text delta:", sink.String())
		}
		if stream != strings.HasPrefix(sink.String(), "data: ") {
			t.Fatal(sink.String())
		}
	}
}

func TestNativeOAuthReportsHTTPRejectionBeforeGeneration(t *testing.T) {
	for _, code := range []int{401, 403, 429, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(code)
		}))
		for _, scheme := range []string{"ws", "http"} {
			req := nativeExecutionRequest(server.URL)
			req.Protocol = "responses"
			req.Account.Type = "oauth"
			req.Account.Credentials = map[string]string{"access_token": "access", "base_url": scheme + strings.TrimPrefix(server.URL, "http") + "/codex"}
			req.Input.Native.Body = []byte(`{"model":"original","input":"hello"}`)
			result, err := (&OpenAIGateway{}).Execute(t.Context(), req, &nativeExecutionSink{})
			wantPhase := execution.PhaseResponse
			if scheme == "ws" {
				wantPhase = execution.PhaseHandshake
			}
			if result.Failure == nil || result.Failure.Phase != wantPhase {
				t.Fatalf("%s %d: expected phase %s, got %+v", scheme, code, wantPhase, result.Failure)
			}
			if err != nil || result.Validate() != nil || result.Failure == nil || result.Failure.HTTPStatus != code || (code == 429 && result.Failure.RetryAfter != 7*time.Second) || (scheme == "ws") != (result.Evidence == execution.NotSent) {
				t.Errorf("%s %d: %+v failure=%+v err=%v", scheme, code, result, result.Failure, err)
			}
		}
		server.Close()
	}
}

func TestNativeOAuthExpiredCredentialsCannotSendGeneration(t *testing.T) {
	req := nativeExecutionRequest("http://127.0.0.1:1")
	req.Protocol = "responses"
	req.Account.Type = "oauth"
	req.Account.Credentials = map[string]string{"access_token": "opaque", "access_token_expires_at": time.Now().Add(-time.Minute).Format(time.RFC3339)}
	result, err := (&OpenAIGateway{}).Execute(context.Background(), req, &nativeExecutionSink{})
	if err != nil || result.Evidence != execution.NotSent || result.Failure.Class != execution.Authentication {
		t.Fatal(result, err)
	}
}

func TestNativeOAuthAccountBaseURL(t *testing.T) {
	for base, want := range map[string]string{
		"":                                    ChatGPTWSURL,
		"https://example.test/v1/":            "https://example.test/v1/responses",
		"wss://example.test/codex/responses/": "wss://example.test/codex/responses",
	} {
		u, err := nativeOAuthEndpoint(base)
		if err != nil || u.String() != want {
			t.Fatalf("base URL %q: got %v, %v; want %s", base, u, err, want)
		}
	}
	for _, invalid := range []string{"https://user:secret@example.test", "https://example.test?token=secret", "https://example.test#fragment", "file:///responses"} {
		if _, err := nativeOAuthEndpoint(invalid); err == nil {
			t.Fatal("accepted invalid OAuth account URL")
		}
	}
}

func TestCustomOAuthNormalizesShorthandWithoutDroppingLimits(t *testing.T) {
	const endpoint = "wss://example.test/responses"
	body := map[string]jsontext.Value{"input": jsontext.Value(`"hello"`), "temperature": jsontext.Value(`0.5`)}
	if err := normalizeNativeOAuthBody(body, endpoint); err != nil {
		t.Fatal(err)
	}
	var input []struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body["input"], &input); err != nil || len(input) != 1 || input[0].Role != "user" || len(input[0].Content) != 1 || input[0].Content[0].Text != "hello" {
		t.Fatal(string(body["input"]), err)
	}
	body["max_output_tokens"] = jsontext.Value(`null`)
	body["max_completion_tokens"] = jsontext.Value(`32`)
	if err := normalizeNativeOAuthBody(body, endpoint); err != nil || string(body["max_output_tokens"]) != "32" || body["max_completion_tokens"] != nil || string(body["temperature"]) != "0.5" {
		t.Fatal("explicit ceiling not normalized", err)
	}
	body["max_tokens"] = jsontext.Value(`128`)
	if err := normalizeNativeOAuthBody(body, endpoint); err == nil {
		t.Fatal("accepted conflicting limits")
	}
}

func TestBuiltinCodexStripsUnsupportedFields(t *testing.T) {
	for _, endpoint := range []string{"", ChatGPTWSURL, ChatGPTSSEURL} {
		for _, key := range []string{"max_output_tokens", "max_completion_tokens", "max_tokens"} {
			body := map[string]jsontext.Value{
				key: jsontext.Value(`32`), "input": jsontext.Value(`"hello"`),
				"temperature": jsontext.Value(`0.5`), "top_p": jsontext.Value(`1`),
				"context_management": jsontext.Value(`[]`), "truncation": jsontext.Value(`"auto"`),
				"stream_options": jsontext.Value(`{}`), "user": jsontext.Value(`"u"`),
				"output_config": jsontext.Value(`{}`), "messages": jsontext.Value(`[]`),
				"reasoning": jsontext.Value(`{"effort":"high"}`),
				"tools":     jsontext.Value(`[{"type":"function","name":"f","parameters":{"properties":{"max_output_tokens":{"type":"integer"}}}}]`),
			}
			tools := string(body["tools"])
			if err := normalizeNativeOAuthBody(body, endpoint); err != nil {
				t.Fatal(endpoint, key, err)
			}
			if len(body) != 3 || body["input"] == nil || string(body["reasoning"]) != `{"effort":"high"}` || string(body["tools"]) != tools {
				t.Fatalf("unexpected Codex fields for %q with %s: %s", endpoint, key, body)
			}
		}
	}
}

func TestBuiltinCodexValidatesLimitsBeforeStripping(t *testing.T) {
	for _, raw := range []string{`{"max_tokens":0}`, `{"max_output_tokens":1.5}`, `{"max_tokens":32,"max_completion_tokens":64}`} {
		var body map[string]jsontext.Value
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatal(err)
		}
		if err := normalizeNativeOAuthBody(body, ""); err == nil {
			t.Fatal("accepted invalid limits", raw)
		}
	}
}

func TestOAuthLimitRejectionIsOnlyReplayableBeforeGeneration(t *testing.T) {
	for _, started := range []bool{false, true} {
		calls := 0
		result, err := consumeNativeOAuth(context.Background(), "1", &nativeExecutionSink{}, false, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
			calls++
			if started && calls == 1 {
				return []byte(`{"type":"response.created"}`), nil, nil
			}
			return []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"unsupported_parameter","param":"max_output_tokens"}}`), nil, nil
		})
		if started {
			if err == nil || result.Evidence == execution.Rejected {
				t.Fatal("unsafe replay")
			}
		} else if err != nil || result.Evidence != execution.Rejected || result.Failure.Class != execution.Unsupported || result.Failure.Scope != execution.ScopeEndpointParameter {
			t.Fatal(result, err)
		}
	}
}

func TestOAuthExplicitEndpointPreservesOutputLimit(t *testing.T) {
	for _, reject := range []bool{false, true} {
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			var in map[string]jsontext.Value
			if err := json.UnmarshalRead(r.Body, &in); err != nil || string(in["max_output_tokens"]) != "32" {
				t.Error("lost limit", err)
			}
			if reject {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"Unsupported parameter: max_output_tokens"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"service_tier":"default","output":[],"usage":{"input_tokens":2,"output_tokens":32,"input_tokens_details":{"cached_tokens":0}}}}` + "\n\n"))
		}))
		req := nativeExecutionRequest(server.URL)
		req.Protocol = "responses"
		req.Account.Type = "oauth"
		req.Account.Credentials = map[string]string{"access_token": "access", "base_url": server.URL}
		req.Input.Native.Body = []byte(`{"input":"hello","max_output_tokens":32}`)
		sink := &nativeExecutionSink{}
		result, err := (&OpenAIGateway{}).Execute(context.Background(), req, sink)
		server.Close()
		if err != nil || calls != 1 {
			t.Fatal(calls, err)
		}
		if reject {
			if result.Evidence != execution.Rejected || result.Failure == nil || result.Failure.Scope != execution.ScopeEndpointParameter || sink.Len() != 0 {
				t.Fatal(result)
			}
		} else if result.Status != execution.Completed || result.Usage == nil || !result.Usage.Complete || !strings.Contains(sink.String(), `"status":"incomplete"`) {
			t.Fatal(result, sink.String())
		}
	}
}

func TestNativeOAuthUpstreamErrorEvents(t *testing.T) {
	for _, event := range []string{
		`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"The 'gpt-5.5' model is not supported when using Codex with a ChatGPT account."}}`,
		`{"type":"error","error":{"type":"invalid_request_error","message":"Unexpected option: example"}}`,
		`{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"Original quota message"}}`,
		`{"error":"upstream temporarily unavailable"}`,
		`{"error":{"type":"server_error","message":"No event type"}}`,
		`{"type":"error","status":500,"error":{"type":"server_error","message":"Provider failure"}}`,
		`{"type":"response.failed","response":{"error":{"code":"custom_error","message":"Provider detail"}}}`,
	} {
		sink := &nativeExecutionSink{}
		calls := 0
		result, err := consumeNativeOAuth(t.Context(), "1", sink, true, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
			calls++
			if calls != 1 {
				t.Fatal("read beyond terminal error")
			}
			return []byte(event), nil, nil
		})
		if got := string(result.UpstreamErrorBody()); got != event || sink.Len() != 0 || result.Status != execution.Failed || result.Validate() != nil {
			t.Fatalf("event=%q capture=%q result=%+v err=%v output=%q", event, got, result, err, sink.String())
		}
	}
}

func TestNativeOAuthHTTPUpstreamError(t *testing.T) {
	const problem = `{"error":{"type":"server_error","message":"Provider detail"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(problem))
	}))
	defer server.Close()
	for _, scheme := range []string{"ws", "http"} {
		req := nativeExecutionRequest(server.URL)
		req.Protocol, req.Account.Type = "responses", "oauth"
		req.Account.Credentials = map[string]string{"access_token": "access", "base_url": scheme + strings.TrimPrefix(server.URL, "http")}
		req.Input.Native.Body = []byte(`{"input":"hello","stream":true}`)
		result, err := (&OpenAIGateway{}).Execute(t.Context(), req, &nativeExecutionSink{})
		if err != nil || result.Failure == nil || result.Failure.HTTPStatus != 500 || result.Failure.Class != execution.Transient ||
			strings.Contains(result.Failure.Message, "Provider detail") || string(result.UpstreamErrorBody()) != problem {
			t.Fatalf("%s: failure=%+v err=%v capture=%q", scheme, result.Failure, err, result.UpstreamErrorBody())
		}
	}
}

func TestNativeOAuthValidationRejectionIsNotUnknownUsage(t *testing.T) {
	result, err := consumeNativeOAuth(context.Background(), "1", &nativeExecutionSink{}, false, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
		return []byte(`{"type":"error","error":{"type":"invalid_request_error"}}`), nil, nil
	})
	if err != nil || result.Evidence != execution.Rejected || result.Failure.Class != execution.InvalidRequest {
		t.Fatal(result, err)
	}
}

func TestNativeOAuthQuotaRejectionOnlyBeforeGeneration(t *testing.T) {
	for _, started := range []bool{false, true} {
		calls := 0
		result, err := consumeNativeOAuth(context.Background(), "1", &nativeExecutionSink{}, false, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
			calls++
			if started && calls == 1 {
				return []byte(`{"type":"response.created"}`), nil, nil
			}
			return []byte(`{"type":"error","error":{"type":"usage_limit_reached"}}`), nil, nil
		})
		if !started && (err != nil || result.Evidence != execution.Rejected || result.Failure.Class != execution.RateLimited) {
			t.Fatal(result, err)
		}
		if started && (err == nil || result.Evidence == execution.Rejected) {
			t.Fatal("quota after generation authorized replay")
		}
	}
}

func TestNativeOAuthSSEUsesExplicitTransportWithoutRetry(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer access" {
			t.Error("invalid SSE request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\nid: terminal\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"mapped\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"input_tokens_details\":{\"cached_tokens\":0}}}}\n\n"))
	}))
	defer server.Close()
	req := nativeExecutionRequest(server.URL)
	req.Protocol = "responses"
	req.Account.Type = "oauth"
	req.Account.Credentials = map[string]string{"access_token": "access", "base_url": server.URL + "/v1/"}
	req.Input.Native.Body = []byte(`{"model":"x","input":"hello","stream":true}`)
	sink := &nativeExecutionSink{}
	result, err := (&OpenAIGateway{}).Execute(context.Background(), req, sink)
	if timing := result.Timing; timing.WSDialMs != 0 || timing.FirstEventMs <= 0 || timing.FirstTokenMs != 0 {
		t.Fatal("SSE usage-only timing", timing)
	}
	if err != nil || result.Usage == nil || !result.Usage.Complete || calls != 1 || !strings.Contains(sink.String(), "id: terminal") {
		t.Fatal(result, err, calls, sink.String())
	}
}

func TestNativeOAuthSSEWithoutContentTypeStillRequiresTerminal(t *testing.T) {
	for _, valid := range []bool{true, false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			if valid {
				_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"mapped\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"input_tokens_details\":{\"cached_tokens\":0}}}}\n\n"))
			} else {
				_, _ = w.Write([]byte("<html>not an event stream</html>\n"))
			}
		}))
		req := nativeExecutionRequest(server.URL)
		req.Protocol = "responses"
		req.Account.Type = "oauth"
		req.Account.Credentials = map[string]string{"access_token": "access", "base_url": server.URL}
		req.Input.Native.Body = []byte(`{"model":"x","input":"hello","stream":true}`)
		result, err := (&OpenAIGateway{}).Execute(context.Background(), req, &nativeExecutionSink{})
		server.Close()
		if valid && (err != nil || result.Usage == nil || !result.Usage.Complete) {
			t.Fatal(result, err)
		}
		if !valid && err == nil {
			t.Fatal("non-SSE response accepted")
		}
	}
}
