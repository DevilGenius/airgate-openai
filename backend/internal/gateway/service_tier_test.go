package gateway

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

type serviceTierTestProtocol struct {
	name    string
	path    string
	stream  bool
	chat    bool
	compact bool
}

var serviceTierTestProtocols = []serviceTierTestProtocol{
	{name: "responses-json", path: "/v1/responses"},
	{name: "responses-sse", path: "/v1/responses", stream: true},
	{name: "compact-sse", path: "/v1/responses", stream: true, compact: true},
	{name: "chat-json", path: "/v1/chat/completions", chat: true},
	{name: "chat-sse", path: "/v1/chat/completions", chat: true, stream: true},
}

func TestServiceTierDoesNotModifyNonTextRequests(t *testing.T) {
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits", "/v1/audio/transcriptions", "/v1/models"} {
		t.Run(path, func(t *testing.T) {
			req := &providerRequest{
				Account: &sdk.Account{Credentials: map[string]string{"api_key": "test"}},
				Body:    []byte(`{"model":"test","prompt":"hello"}`),
				Headers: http.Header{"X-Forwarded-Path": {path}},
			}
			if got := preprocessRequestBody(req.Body, "", path); string(got) != string(req.Body) {
				t.Fatalf("non-text request gained service_tier: %s", got)
			}
		})
	}
}

func TestOAuthWebSocketServiceTier(t *testing.T) {
	for _, terminal := range []string{"response.completed", "response.done", "response.incomplete", "response.failed"} {
		for _, tc := range []struct {
			name, requested, reported, billed string
			multiplier                        float64
		}{
			{"default-served-as-priority", "", "priority", "priority", 2},
			{"priority-unreported", "priority", "", "priority", 2},
			{"priority-downgraded", "priority", "default", "", 1},
			{"priority-confirmed", "priority", "priority", "priority", 2},
			{"fast-confirmed", "fast", "priority", "priority", 2},
			{"fast-response-alias", "fast", "fast", "priority", 2},
			{"fast-unreported", "fast", "", "priority", 2},
			{"fast-downgraded", "fast", "default", "", 1},
			{"fast-served-as-flex", "fast", "flex", "flex", 0.5},
			{"flex-served-as-default", "flex", "default", "", 1},
			{"flex-served-as-priority", "flex", "priority", "priority", 2},
			{"flex-unreported", "flex", "", "flex", 0.5},
		} {
			t.Run(terminal+"/"+tc.name, func(t *testing.T) {
				payload := map[string]any{"model": "gpt-5.6-sol", "input": "hello"}
				if tc.requested != "" {
					payload["service_tier"] = tc.requested
				}
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				req := &providerRequest{Body: body, Model: "gpt-5.6-sol", Headers: http.Header{}}
				wire, err := (&OpenAIGateway{}).buildWSRequest(req, openAISessionResolution{})
				if err != nil {
					t.Fatal(err)
				}
				wireTier := gjson.GetBytes(wire, "service_tier").String()
				wantWire := tc.requested
				switch wantWire {
				case "":
					wantWire = "default"
				case "fast":
					wantWire = "priority"
				}
				if wireTier != wantWire {
					t.Fatalf("WS wire tier = %q, want %q", wireTier, wantWire)
				}
				frames := serviceTierTestResponse(t, serviceTierTestProtocols[1], tc.reported, terminal, "")
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer func() { _ = conn.Close() }()
					for _, line := range strings.Split(frames, "\n") {
						if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
							if err := conn.WriteMessage(websocket.TextMessage, []byte(strings.TrimSpace(data))); err != nil {
								return
							}
						}
					}
				}))
				defer server.Close()
				conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
				if response != nil && response.Body != nil {
					defer func() { _ = response.Body.Close() }()
				}
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				result := ReceiveWSResponse(ctx, conn, nil)
				wantReported := tc.reported
				if wantReported == "fast" {
					wantReported = "priority"
				}
				if result.ServiceTier != wantReported {
					t.Fatalf("terminal WS tier = %q, want %q; err=%v", result.ServiceTier, wantReported, result.Err)
				}
				usage := newTokenUsage(result.Model, result.ServiceTier,
					result.InputTokens, result.OutputTokens, result.CachedInputTokens, result.CacheCreationTokens, result.ReasoningOutputTokens, 0, wireTier)
				fillUsageCost(usage)
				assertServiceTierTestUsage(t, usage, tc.billed, tc.multiplier)
			})
		}
	}
}

func serviceTierTestResponse(t *testing.T, protocol serviceTierTestProtocol, reported, terminal, earlyChatTier string) string {
	t.Helper()
	encode := func(value any) string {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	usage := map[string]any{
		"input_tokens": 100, "output_tokens": 50,
		"input_tokens_details":        map[string]any{"cached_tokens": 20},
		"cache_creation_input_tokens": 10,
	}
	response := map[string]any{
		"id": "resp_service_tier", "model": "gpt-5.6-sol", "status": "completed", "usage": usage,
		"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "OK"}}}},
	}
	if protocol.compact {
		response["output"] = []any{map[string]any{"type": "compaction", "encrypted_content": "opaque-test-content"}}
	}
	if reported != "" {
		response["service_tier"] = reported
	}
	if protocol.chat {
		response["choices"] = []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "OK"}, "finish_reason": "stop"}}
		response["usage"] = map[string]any{"prompt_tokens": 100, "completion_tokens": 50, "prompt_tokens_details": map[string]any{"cached_tokens": 20}, "cache_creation_input_tokens": 10}
		if !protocol.stream {
			return encode(response)
		}
		first := map[string]any{"model": "gpt-5.6-sol", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "OK"}}}}
		if earlyChatTier != "" {
			first["service_tier"] = earlyChatTier
		}
		delete(response, "output")
		response["choices"] = []any{}
		return "data: " + encode(first) + "\n\ndata: " + encode(response) + "\n\ndata: [DONE]\n\n"
	}
	if !protocol.stream {
		return encode(response)
	}
	switch terminal {
	case "response.failed":
		response["status"] = "failed"
		response["error"] = map[string]any{"code": "server_error", "message": "test upstream failure"}
	case "response.incomplete":
		response["status"] = "incomplete"
		response["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	if protocol.compact {
		return "data: " + encode(map[string]any{"type": terminal, "response": response}) + "\n\n"
	}
	// An early priority echo must never override the completed response tier.
	return "data: " + encode(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_service_tier", "service_tier": "priority"}}) + "\n\n" +
		"data: " + encode(map[string]any{"type": "response.output_text.delta", "delta": "OK", "output_index": 0, "content_index": 0}) + "\n\n" +
		"data: " + encode(map[string]any{"type": terminal, "response": response}) + "\n\n"
}

func assertServiceTierTestUsage(t *testing.T, usage *sdk.Usage, tier string, multiplier float64) {
	t.Helper()
	if usage == nil {
		t.Fatal("missing usage")
	}
	if got := usage.Metadata[usageAttrServiceTier]; got != tier {
		t.Fatalf("billed service_tier = %q, want %q", got, tier)
	}
	if usage.InputTokens != 70 || usage.CachedInputTokens != 20 || usage.CacheCreationTokens != 10 || usage.OutputTokens != 50 {
		t.Fatalf("unexpected token buckets: %+v", usage)
	}
	assertUsagePricesAndCosts(t, usage, 5*multiplier, 0.5*multiplier, 6.25*multiplier, 30*multiplier)
}
