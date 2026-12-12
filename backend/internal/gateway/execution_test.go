package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

type nativeExecutionSink struct{ strings.Builder }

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
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != "mapped" {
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
	item := result.Usage.Items[0]
	if item.Dimensions["input"] != "70" || item.Dimensions["cache_read"] != "30" || item.Dimensions["cache_write"] != "0" || item.Attributes["service_tier"] != "priority" {
		t.Fatal(item)
	}
	if sink.Len() == 0 {
		t.Fatal("no native response")
	}
}

func TestNativeExecutionDoesNotRetryOrFollowRedirect(t *testing.T) {
	for _, code := range []int{429, 503, 307} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Location", "/another-generation")
				w.WriteHeader(code)
			}))
			defer server.Close()
			result, err := (&OpenAIGateway{}).Execute(context.Background(), nativeExecutionRequest(server.URL), &nativeExecutionSink{})
			if err != nil || result.Status != execution.Failed || calls != 1 {
				t.Fatal(result, err, calls)
			}
			if code == 503 && result.Evidence != execution.PossiblyExecuted {
				t.Fatal("unsafe replay evidence")
			}
		})
	}
}

func TestNativeExecutionSSEUsageAndTerminal(t *testing.T) {
	for _, terminal := range []bool{true, false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"service_tier\":\"default\",\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\n")
			if terminal {
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}
		}))
		req := nativeExecutionRequest(server.URL)
		req.Input.Native.Body = []byte(`{"model":"x","stream":true,"messages":[]}`)
		result, err := (&OpenAIGateway{}).Execute(context.Background(), req, &nativeExecutionSink{})
		server.Close()
		if (err == nil) != terminal || result.Usage == nil || !result.Usage.Complete {
			t.Fatalf("terminal=%v result=%+v error=%v", terminal, result, err)
		}
	}
}

func TestNativeResponsesLengthStopIsMetered(t *testing.T) {
	const response = `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"service_tier":"default","output":[],"usage":{"input_tokens":2,"output_tokens":32,"input_tokens_details":{"cached_tokens":0}}}`
	for _, stream := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || string(body["max_output_tokens"]) != "32" {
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
	if outputLimitReached([]byte(`{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}`)) {
		t.Fatal("treated a different interruption as a length stop")
	}
}

func TestNativeTokenSchemeDoesNotGuessMissingFacts(t *testing.T) {
	usage, err := nativeAPIUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":2}}`), "chat")
	if err != nil || usage == nil || usage.Complete {
		t.Fatal("missing cache/tier inferred", usage, err)
	}
	_, err = nativeAPIUsage([]byte(`{"usage":{"prompt_tokens":10.5,"completion_tokens":2}}`), "chat")
	if err == nil {
		t.Fatal("fractional tokens accepted")
	}
	_, err = nativeAPIUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"audio_tokens":1}}}`), "chat")
	if err == nil {
		t.Fatal("media silently priced as text")
	}
}
