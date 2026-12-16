package gateway

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestPrepareChatCompletionsStreamUsageAcrossAirGateHops(t *testing.T) {
	original := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}],"stream":true}`)

	firstHop := prepareChatCompletionsStreamUsage("/v1/chat/completions", true, original)
	if !firstHop.hideUsageFromClient {
		t.Fatal("first AirGate hop should hide the usage chunk it requested internally")
	}
	if !gjson.GetBytes(firstHop.upstreamBody, "stream_options.include_usage").Bool() {
		t.Fatalf("first upstream body did not request usage: %s", firstHop.upstreamBody)
	}

	secondHop := prepareChatCompletionsStreamUsage("/v1/chat/completions", true, firstHop.upstreamBody)
	if secondHop.hideUsageFromClient {
		t.Fatal("upstream AirGate should preserve usage requested by its downstream AirGate client")
	}
	if !gjson.GetBytes(secondHop.upstreamBody, "stream_options.include_usage").Bool() {
		t.Fatalf("second upstream body lost usage request: %s", secondHop.upstreamBody)
	}
	if string(original) == string(firstHop.upstreamBody) {
		t.Fatal("first hop body was not patched")
	}
}

func TestPrepareChatCompletionsStreamUsageScope(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		stream       bool
		body         string
		wantUsage    bool
		wantSuppress bool
	}{
		{name: "explicit false", path: "/v1/chat/completions", stream: true, body: `{"stream_options":{"include_usage":false}}`, wantUsage: true, wantSuppress: true},
		{name: "explicit true", path: "/v1/chat/completions", stream: true, body: `{"stream_options":{"include_usage":true}}`, wantUsage: true, wantSuppress: false},
		{name: "responses", path: "/v1/responses", stream: true, body: `{"stream":true}`, wantUsage: false, wantSuppress: false},
		{name: "non stream", path: "/v1/chat/completions", stream: false, body: `{"stream":false}`, wantUsage: false, wantSuppress: false},
		{name: "invalid json", path: "/v1/chat/completions", stream: true, body: `{`, wantUsage: false, wantSuppress: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := prepareChatCompletionsStreamUsage(tt.path, tt.stream, []byte(tt.body))
			if got := gjson.GetBytes(policy.upstreamBody, "stream_options.include_usage").Bool(); got != tt.wantUsage {
				t.Fatalf("include_usage = %v, want %v; body=%s", got, tt.wantUsage, policy.upstreamBody)
			}
			if policy.hideUsageFromClient != tt.wantSuppress {
				t.Fatalf("hide usage = %v, want %v", policy.hideUsageFromClient, tt.wantSuppress)
			}
		})
	}
}

func TestFilterChatCompletionsUsageForClientKeepsOutputChunk(t *testing.T) {
	data := []byte(`{"id":"chatcmpl_test","choices":[{"delta":{"content":"OK"}}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
	filtered, suppress, changed := filterChatCompletionsUsageForClient(data)
	if suppress || !changed {
		t.Fatalf("filter result suppress=%v changed=%v", suppress, changed)
	}
	if gjson.GetBytes(filtered, "usage").Exists() {
		t.Fatalf("usage was not removed: %s", filtered)
	}
	if got := gjson.GetBytes(filtered, "choices.0.delta.content").String(); got != "OK" {
		t.Fatalf("content = %q, want OK; body=%s", got, filtered)
	}
}
