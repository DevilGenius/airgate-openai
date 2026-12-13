package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

func TestNativeContextRejectionAcrossTransports(t *testing.T) {
	const problem = `{"type":"invalid_request_error","code":"context_length_exceeded","message":"private provider detail"}`
	const failed = `{"type":"response.failed","response":{"error":` + problem + `,"output":[],"usage":null}}`
	for _, tc := range []struct {
		name, transport, request, rejection string
		status                              int
	}{
		{"chat", "api", `{"messages":[]}`, `{"error":` + problem + `}`, 400},
		{"responses-json", "api", `{"input":"hello"}`, `{"status":"failed","error":` + problem + `}`, 200},
		{"compact-http", "api", compactV2TestBody, `{"error":` + problem + `}`, 413},
		{"compact-stream", "api", compactV2TestBody, failed, 200},
		{"oauth-limit", "oauth", `{"input":"hello","max_output_tokens":32}`, `{"error":` + problem + `}`, 400},
		{"oauth-stream", "oauth", compactV2TestBody, failed, 200},
		{"oauth-ws", "ws", compactV2TestBody, `{"type":"error","error":` + problem + `}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.request == compactV2TestBody && r.Header.Get(codexBetaFeaturesHeader) != remoteCompactionV2Feature {
					t.Error("missing compaction negotiation")
				}
				var body []byte
				var err error
				if tc.transport == "ws" {
					upgrader := websocket.Upgrader{}
					conn, upgradeErr := upgrader.Upgrade(w, r, nil)
					if upgradeErr != nil {
						t.Error(upgradeErr)
						return
					}
					defer func() { _ = conn.Close() }()
					_, body, err = conn.ReadMessage()
					if err == nil {
						err = conn.WriteMessage(websocket.TextMessage, []byte(tc.rejection))
					}
				} else {
					body, err = io.ReadAll(r.Body)
					if tc.status == 200 && gjson.GetBytes(body, "stream").Bool() {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: "+tc.rejection+"\n\n")
					} else {
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.rejection)
					}
				}
				if err != nil || gjson.GetBytes(body, "model").String() != "mapped" ||
					tc.request == compactV2TestBody && !hasCompactionTrigger(body) {
					t.Error("unexpected wire request", err, string(body))
				}
			}))
			defer server.Close()
			req := nativeExecutionRequest(server.URL)
			if tc.name != "chat" {
				req.Protocol = "responses"
			}
			if tc.transport != "api" {
				base := server.URL
				if tc.transport == "ws" {
					base = "ws" + strings.TrimPrefix(base, "http")
				}
				req.Account.Type = "oauth"
				req.Account.Credentials = map[string]string{"base_url": base, "access_token": "test"}
			}
			req.Input.Native.Body = []byte(tc.request)
			sink := &nativeExecutionSink{}
			result, err := (&OpenAIGateway{}).Execute(t.Context(), req, sink)
			if err != nil || result.Validate() != nil || result.Status != execution.Failed || result.Evidence != execution.Rejected ||
				result.Failure == nil || result.Failure.Class != execution.ContextExceeded || result.Failure.Message != contextTooLargeMessage ||
				string(result.UpstreamErrorBody()) != tc.rejection || (tc.status >= 400 && result.Failure.HTTPStatus != tc.status) || calls.Load() != 1 || sink.Len() != 0 {
				t.Fatalf("result=%+v failure=%+v err=%v sends=%d output=%q", result, result.Failure, err, calls.Load(), sink.String())
			}
		})
	}
}

func TestNativeErrorEventIsNotEmittedAsOutput(t *testing.T) {
	const body = `{"error":{"type":"server_error","message":"private provider detail"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+body+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	for _, iface := range []protocol.ID{"chat", "responses"} {
		req := nativeExecutionRequest(server.URL)
		req.Protocol = iface
		req.Input.Native.Body = []byte(`{"stream":true}`)
		sink := new(nativeExecutionSink)
		result, err := (&OpenAIGateway{}).Execute(t.Context(), req, sink)
		if err == nil || result.Validate() != nil || result.Evidence != execution.PossiblyExecuted || string(result.UpstreamErrorBody()) != body || sink.Len() != 0 {
			t.Fatalf("%s: result=%+v err=%v output=%q", iface, result, err, sink.String())
		}
	}
}

func TestNativeContextRequiresExplicitInputRejection(t *testing.T) {
	for _, raw := range []string{
		`{"type":"error","code":"context_too_large"}`,
		`{"error":{"code":"input_too_long"}}`,
		`{"type":"response.failed","response":{"error":{"code":"context_window_exceeded"}}}`,
	} {
		if !nativeContextRejected([]byte(raw)) {
			t.Error("missed context rejection", raw)
		}
	}
	for _, raw := range []string{
		`{"error":{"message":"too many tokens"}}`,
		`{"error":{"code":"unsupported_parameter","param":"max_output_tokens"}}`,
		`{"status":"completed","error":{"code":"context_too_large"}}`,
		`{"error":{"code":"context_too_large"},"usage":{"input_tokens":7}}`,
		`{"type":"response.failed","response":{"error":{"code":"context_length_exceeded"},"output":[{"type":"message"}]}}`,
		`{"type":"response.incomplete","response":{"error":{"code":"context_length_exceeded"}}}`,
		`{"error":{"code":"context_length_exceeded"}`,
	} {
		if nativeContextRejected([]byte(raw)) {
			t.Error("unsafe rejection", raw)
		}
	}
	for _, status := range []int{413, 429, 503} {
		body := `{"error":{"code":"context_length_exceeded"}}`
		if status == 413 {
			body = `{"error":{"message":"payload too large"}}`
		}
		result := nativeHTTPFailure(&http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, "responses", false)
		if result.Failure.Class == execution.ContextExceeded || status == 503 && result.Evidence != execution.PossiblyExecuted {
			t.Fatal(status, result)
		}
	}
}

func TestNativeLateContextErrorCannotReplay(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range []string{`{"type":"response.created"}`, `{"type":"response.failed","response":{"error":{"code":"context_length_exceeded"}}}`} {
			_, _ = io.WriteString(w, "data: "+frame+"\n\n")
		}
	}))
	defer server.Close()
	for _, account := range []string{"apikey", "oauth"} {
		req := nativeExecutionRequest(server.URL)
		req.Protocol = "responses"
		req.Account.Type = account
		req.Account.Credentials["access_token"] = "test"
		req.Input.Native.Body = []byte(compactV2TestBody)
		sink := &nativeExecutionSink{}
		result, err := (&OpenAIGateway{}).Execute(t.Context(), req, sink)
		if err == nil || result.Evidence == execution.Rejected || result.Evidence == execution.NotSent || sink.Len() == 0 {
			t.Fatal(account, "late failure must not authorize replay", result, err)
		}
	}
}
