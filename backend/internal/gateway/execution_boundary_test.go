package gateway

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

var consumeNativeOAuth = (nativeOAuthTurn{}).consume

func TestOpenAIHasNoMessagesIngress(t *testing.T) {
	g := &OpenAIGateway{}
	for _, path := range []string{"/messages", "/v1/messages", "/messages/count_tokens", "/v1/messages/count_tokens"} {
		if isOpenAIRoute(path) {
			t.Fatal(path)
		}
		req := &providerRequest{Headers: http.Header{"X-Forwarded-Path": {path}}, Body: []byte(`{"messages":[]}`), Account: &sdk.Account{}}
		out, err := g.forwardHTTP(t.Context(), req)
		if err != nil || out.Kind != sdk.OutcomeClientError || out.Upstream.StatusCode != http.StatusNotFound {
			t.Fatal(path, out, err)
		}
	}
}

func TestOAuthNativeDocumentRecoversSparseOutput(t *testing.T) {
	events := []string{
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs","encrypted_content":"opaque"}}`,
		`{"type":"response.output_text.delta","output_index":1,"item_id":"m","delta":"hello"}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"id":"f","type":"function_call","name":"run","call_id":"c"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"f","delta":"{"}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"}"}`,
		`{"type":"response.completed","response":{"output":[],"usage":{"input_tokens":11,"input_tokens_details":{"cached_tokens":0},"output_tokens":3},"extra":9007199254740993}}`,
	}
	sink := &nativeExecutionSink{}
	result, err := consumeNativeOAuth(t.Context(), "1", sink, false, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
		if len(events) == 0 {
			return nil, nil, io.EOF
		}
		e := events[0]
		events = events[1:]
		return []byte(e), nil, nil
	})
	if err != nil || result.Usage == nil || !result.Usage.Complete {
		t.Fatal(result, err)
	}
	for path, want := range map[string]string{"output.#": "3", "output.0.encrypted_content": "opaque", "output.1.content.0.text": "hello", "output.2.arguments": "{}", "output.2.call_id": "c", "output.2.name": "run", "usage.input_tokens": "11", "extra": "9007199254740993"} {
		if gjson.Get(sink.String(), path).String() != want {
			t.Fatal(path, sink.String())
		}
	}
}
