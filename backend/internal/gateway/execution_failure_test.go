package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

func TestExecutionPolicyFacts(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		class  execution.FailureClass
		scope  execution.FailureScope
		delay  time.Duration
	}{
		{400, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":133107}}`, execution.RateLimited, execution.ScopeAccount, 133107 * time.Second},
		{403, `{"error":{"message":"Rate limit, please try again in 5m"}}`, execution.RateLimited, execution.ScopeModelFamily, 5 * time.Minute},
		{429, `{"error":{"code":"rate_limit_exceeded","message":"try again in 0.7s"}}`, execution.RateLimited, execution.ScopeModelFamily, 700 * time.Millisecond},
		{402, `Account balance is exhausted. Please recharge.`, execution.QuotaExhausted, "", 0},
		{402, `{"error":{"code":"deactivated_workspace"}}`, execution.AccountDisabled, execution.ScopeAccount, 0},
		{403, `{"error":{"message":"not an active member of the selected workspace"}}`, execution.AccountDisabled, execution.ScopeAccount, 0},
		{400, `{"error":{"message":"Account suspended"}}`, execution.AccountDisabled, execution.ScopeAccount, 0},
		{400, `{"error":{"message":"model does not support reasoning effort none"}}`, execution.InvalidRequest, "", 0},
		{400, `{"error":{"code":"model_not_supported"}}`, execution.Unsupported, "", 0},
		{400, `{"error":{"message":"overloaded"}}`, execution.Transient, execution.ScopeModelFamily, 0},
		{400, `{"error":{"code":"invalid_encrypted_content","message":"Rate limit"}}`, execution.InvalidRequest, "", 0},
	} {
		got := nativeHTTPFailure(&http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, "responses", false)
		f := got.Failure
		if got.Validate() != nil || f.Class != tc.class || f.Scope != tc.scope || f.RetryAfter != tc.delay || f.HTTPStatus != tc.status || string(got.UpstreamErrorBody()) != tc.body {
			t.Errorf("%s: %+v", tc.body, f)
		}
	}
}

func TestExecutionImageMinimumCooldown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(429)
	}))
	defer server.Close()
	req := nativeExecutionRequest(server.URL)
	req.Interface = imageGenerate
	req.Input.Native.Body = []byte(`{"prompt":"test"}`)
	r, err := (&OpenAIGateway{}).Execute(t.Context(), req, new(nativeExecutionSink))
	if err != nil || r.Validate() != nil || r.Failure == nil || r.Failure.RetryAfter != time.Minute {
		t.Fatal(r, err)
	}
}

func TestExecutionUsageSnapshotBeforeLimitDoesNotStartGeneration(t *testing.T) {
	const id = 818037
	frames := []string{
		`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":93,"reset_after_seconds":33}}}`,
		`{"type":"error","error":{"type":"usage_limit_reached","resets_in_seconds":33}}`,
	}
	sink := new(nativeExecutionSink)
	r, err := consumeNativeOAuth(t.Context(), "818037", sink, true, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
		data := []byte(frames[0])
		frames = frames[1:]
		return data, data, nil
	})
	snapshot := GetCodexUsage(id)
	if err != nil || r.Evidence != execution.Rejected || r.Failure.RetryAfter != 33*time.Second || sink.Len() != 0 || snapshot == nil || snapshot.PrimaryUsedPercent != 93 {
		t.Fatal(r, err, snapshot)
	}
}

func TestExecutionOAuthModelEntitlement(t *testing.T) {
	const problem = `{"type":"invalid_request_error","message":"The 'gpt-5.5' model is not supported when using Codex with a ChatGPT account."}`
	for _, stream := range []bool{true, false} {
		body := `{"error":` + problem + `}`
		if stream {
			body = `{"type":"error","status":400,"error":` + problem + `}`
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+body+"\n\n")
			} else {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, body)
			}
		}))
		req := nativeExecutionRequest(server.URL)
		req.Protocol, req.Account.Type = "responses", "oauth"
		req.Account.Credentials = map[string]string{"access_token": "test", "base_url": server.URL}
		req.Input.Native.Body = []byte(`{"input":"test","stream":true}`)
		got, err := (&OpenAIGateway{}).Execute(t.Context(), req, new(nativeExecutionSink))
		server.Close()
		if err != nil || got.Validate() != nil || got.Evidence != execution.Rejected || got.Failure.Class != execution.ModelAccessDenied || got.Failure.Scope != execution.ScopeModelFamily || string(got.UpstreamErrorBody()) != body || (got.Failure.HTTPStatus == 0) != stream {
			t.Fatalf("stream=%v result=%+v failure=%+v err=%v", stream, got, got.Failure, err)
		}
		for i, want := range []time.Duration{time.Minute, 3 * time.Minute, 10 * time.Minute, 30 * time.Minute, 2 * time.Hour, 2 * time.Hour} {
			if got.Failure.Backoff.Delay(int64(i+1)) != want {
				t.Fatalf("step %d: %+v", i+1, got.Failure.Backoff)
			}
		}
	}
}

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
