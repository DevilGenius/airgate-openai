package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/gorilla/websocket"
)

func TestNativeOAuthWebSocketKeepsResponsesWireFormat(t *testing.T) {
	for _, stream := range []bool{false, true} {
		calls := 0
		upgrader := websocket.Upgrader{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.Header.Get("Authorization") != "Bearer access" {
				t.Error("OAuth token missing")
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			var input map[string]any
			if err := conn.ReadJSON(&input); err != nil {
				t.Error(err)
				return
			}
			if input["model"] != "mapped" || input["type"] != "response.create" || input["vendor_option"] != "preserved" {
				t.Error(input)
			}
			if _, exists := input["stream"]; exists {
				t.Error("HTTP stream leaked to WS")
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"model":"mapped","status":"completed","service_tier":"default","output":[],"usage":{"input_tokens":10,"output_tokens":3,"input_tokens_details":{"cached_tokens":2}}}}`))
		}))
		req := nativeExecutionRequest(server.URL)
		req.Protocol = "responses"
		req.Account.Type = "oauth"
		req.Account.Credentials = map[string]string{"access_token": "access"}
		req.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
		req.Input.Native.Body, _ = json.Marshal(map[string]any{"model": "original", "input": "hello", "stream": stream, "vendor_option": "preserved"})
		sink := &nativeExecutionSink{}
		result, err := (&OpenAIGateway{}).Execute(context.Background(), req, sink)
		server.Close()
		if err != nil || result.Status != execution.Completed || result.Usage == nil || !result.Usage.Complete || calls != 1 {
			t.Fatal(result, err, calls)
		}
		if stream != strings.HasPrefix(sink.String(), "data: ") {
			t.Fatal(sink.String())
		}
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

func TestNativeCodexNormalizesShorthandWithoutDroppingLimits(t *testing.T) {
	body := map[string]json.RawMessage{"input": json.RawMessage(`"hello"`)}
	if err := normalizeNativeCodexBody(body); err != nil {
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
	body["max_output_tokens"] = json.RawMessage(`32`)
	if err := normalizeNativeCodexBody(body); err == nil {
		t.Fatal("unsupported ceiling silently discarded")
	}
}

func TestNativeOAuthValidationRejectionIsNotUnknownUsage(t *testing.T) {
	result, err := consumeNativeOAuth(context.Background(), &nativeExecutionSink{}, false, func() ([]byte, []byte, error) {
		return []byte(`{"type":"error","error":{"type":"invalid_request_error"}}`), nil, nil
	})
	if err != nil || result.Evidence != execution.Rejected || result.Failure.Class != execution.InvalidRequest {
		t.Fatal(result, err)
	}
}

func TestNativeOAuthQuotaRejectionOnlyBeforeGeneration(t *testing.T) {
	for _, started := range []bool{false, true} {
		calls := 0
		result, err := consumeNativeOAuth(context.Background(), &nativeExecutionSink{}, false, func() ([]byte, []byte, error) {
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
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer access" {
			t.Error("invalid SSE request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\nid: terminal\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"mapped\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"input_tokens_details\":{\"cached_tokens\":0}}}}\n\n"))
	}))
	defer server.Close()
	req := nativeExecutionRequest(server.URL)
	req.Protocol = "responses"
	req.Account.Type = "oauth"
	req.Endpoint = server.URL
	req.Account.Credentials = map[string]string{"access_token": "access"}
	req.Input.Native.Body = []byte(`{"model":"x","input":"hello","stream":true}`)
	sink := &nativeExecutionSink{}
	result, err := (&OpenAIGateway{}).Execute(context.Background(), req, sink)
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
		req.Endpoint = server.URL
		req.Account.Credentials = map[string]string{"access_token": "access"}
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
