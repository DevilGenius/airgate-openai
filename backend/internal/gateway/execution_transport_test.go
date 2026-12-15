package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

func TestExecuteChatStreamUsageVisibility(t *testing.T) {
	const metadata = ": keepalive\nid: 7\nevent: chat.completion.chunk\n"
	const mixed = metadata + `data: {"choices":[{"delta":{"content":"ok"}}],` + "\n" +
		`data: "usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens":1}}` + "\n\n"
	const usageOnly = `data: {"choices":[],"usage":{"completion_tokens":5}}` + "\n\n"
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		name, options string
		visible       bool
	}{
		{"omitted", "", false},
		{"disabled", `,"stream_options":{"include_usage":false}`, false},
		{"requested", `,"stream_options":{"include_usage":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if gjson.GetBytes(body, "stream_options.include_usage").Type != gjson.True {
					t.Errorf("missing upstream usage request: %s", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, mixed+usageOnly+done)
			}))
			defer server.Close()
			req := nativeExecutionRequest(server.URL)
			req.Input.Native.Body = []byte(`{"stream":true,"messages":[]` + tc.options + `}`)
			sink := new(nativeExecutionSink)
			result, err := (&OpenAIGateway{}).Execute(t.Context(), req, sink)
			if err != nil || result.Status != execution.Completed || result.Usage == nil || !result.Usage.Complete {
				t.Fatal(result, err)
			}
			dims := result.Usage.Items[0].Dimensions
			if dims["input"] != "8" || dims["cache_read"] != "2" || dims["output"] != "5" {
				t.Fatal(dims)
			}
			if len(sink.checkpoints) != 3 || sink.checkpoints[0].Completed || sink.checkpoints[1].Completed || !sink.checkpoints[2].Completed || sink.checkpoints[1].Usage.Items[0].Dimensions["output"] != "5" {
				t.Fatal("usage-only frame lost or completion published early", sink.checkpoints)
			}
			want := mixed + usageOnly + done
			if !tc.visible {
				want = metadata + `data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n" + done
			}
			if sink.String() != want {
				t.Fatalf("stream = %q, want %q", sink.String(), want)
			}
		})
	}
}

type executionTimeoutConfig struct {
	sdk.PluginConfig
	key string
}

func (executionTimeoutConfig) GetInt(string) int       { return 0 }
func (executionTimeoutConfig) GetString(string) string { return "" }
func (c executionTimeoutConfig) GetDuration(key string) time.Duration {
	if key == c.key {
		return 250 * time.Millisecond
	}
	return 0
}

func TestExecuteHTTPStreamTimeout(t *testing.T) {
	for _, account := range []string{"apikey", "oauth"} {
		for _, key := range []string{"first_byte_timeout", "stream_idle_timeout"} {
			t.Run(account+"/"+key, func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					if key == "stream_idle_timeout" {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, `data: {"type":"response.in_progress","response":{"usage":{"input_tokens":4}}}`+"\n\n")
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				defer server.Close()
				req := nativeExecutionRequest(server.URL)
				req.Protocol = "responses"
				req.Input.Native.Body = []byte(`{"input":"hello","stream":true}`)
				if account == "oauth" {
					// OAuth reads an upstream stream even for a buffered client.
					req.Account.Type = account
					req.Account.Credentials = map[string]string{"access_token": "test", "base_url": server.URL}
					req.Input.Native.Body = []byte(`{"input":"hello","stream":false}`)
				}
				req.Deadline = time.Now().Add(5 * time.Second)
				g := &OpenAIGateway{config: executionTimeoutConfig{key: key}}
				result, err := g.Execute(t.Context(), req, new(nativeExecutionSink))
				if err == nil || !time.Now().Before(req.Deadline) || calls.Load() != 1 {
					t.Fatal(result, err, calls.Load())
				}
				if key == "first_byte_timeout" {
					if result.Evidence != execution.PossiblyExecuted || result.Failure == nil || result.Failure.Class != execution.Transient {
						t.Fatal(result)
					}
				} else if result.Usage == nil || result.Usage.Items[0].Dimensions["input"] != "4" {
					t.Fatal("lost usage on idle timeout", result, err)
				}
			})
		}
	}
}
