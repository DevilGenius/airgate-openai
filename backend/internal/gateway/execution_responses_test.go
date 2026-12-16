package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

func TestNativeResponsesStablePromptFields(t *testing.T) {
	// Keep intentionally non-sorted client keys and a schema number that cannot
	// round-trip through float64. A later turn may require only history repair.
	const tools = `[{"type":"function","name":"read","parameters":{"type":"object","properties":{"z":{"const":9007199254740993},"a":{"type":"string"}}}}]`
	const input = `[{"type":"message","role":"user","content":"hello"}]`
	const wrapped = `[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{"z":{"const":9007199254740993},"a":{"type":"string"}}}}}]`
	const history = `[{"role":"system","content":"guide"},{"type":"reasoning","id":"rs_old","encrypted_content":"opaque"},{"type":"function_call","name":"read","call_id":"c","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ok"}]`
	for _, tc := range []struct {
		name, input, tools string
		lite               bool
	}{
		{"history-only", history, tools, false},
		{"tools-only", input, wrapped, false},
		{"both", history, wrapped, false},
		{"lite-options-only", input, tools, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(http.Header)
			if tc.lite {
				headers.Set(codexResponsesLiteHeader, "true")
			}
			var first string
			for range 32 {
				fields := map[string]jsontext.Value{"input": []byte(tc.input), "tools": []byte(tc.tools), "prompt_cache_key": []byte(`"fixed"`)}
				if err := prepareNativeResponses(fields, headers, openAISessionResolution{}, true); err != nil {
					t.Fatal(err)
				}
				if tc.tools == tools && string(fields["tools"]) != tools || tc.input == input && string(fields["input"]) != input {
					t.Fatalf("rewrote unmodified prompt field: tools=%s input=%s", fields["tools"], fields["input"])
				}
				if gjson.GetBytes(fields["tools"], "0.parameters.properties.z.const").Raw != "9007199254740993" || tc.input == history && string(fields["instructions"]) != `"guide"` {
					t.Fatal("lost tool schema or history normalization")
				}
				// Sort only the envelope here, leaving each raw field as prepared.
				wire, err := json.Marshal(fields, json.Deterministic(true))
				if err != nil {
					t.Fatal(err)
				}
				if first != "" && string(wire) != first {
					t.Fatalf("prompt changed between turns:\n%s\n%s", first, wire)
				}
				first = string(wire)
			}
		})
	}
}

func TestExecuteResponsesCompatibility(t *testing.T) {
	const input = `{"model":"public","store":true,"background":false,"instructions":"existing","service_tier":"fast","input":[
		{"role":"system","content":"guide"},
		{"type":"reasoning","id":"rs_old","encrypted_content":"opaque"},
		{"type":"message","role":"user","id":"invalid","content":[{"type":"input_image","image_url":"data:image/png;base64,QUJD","detail":"high"}]},
		{"type":"custom_tool_call","name":"patch","namespace":"editor","call_id":"c","input":"raw"},
		{"type":"custom_tool_call_output","call_id":"c","output":[{"type":"input_image","image_url":"https://example.test/file"}]},
		{"type":"additional_tools","tools":[{"function":{"name":"run","strict":true}}]}],
		"tools":[{"type":"namespace","name":"editor","tools":[{"type":"custom","name":"patch"}]},{"type":"web_search"},{"type":"image_generation"},{"type":"function","function":{"name":"f","parameters":{"const":9007199254740993}}}],
		"tool_choice":"auto","parallel_tool_calls":false,"vendor":{"id":9007199254740993}}`
	const output = `{"id":"resp_1","output":[{"type":"image_generation_call","id":"i","size":"1024x1024","result":"YQ=="}],"usage":{"input_tokens":25,"input_tokens_details":{"cached_tokens":5,"image_tokens":12},"output_tokens":2}}`
	for _, account := range []string{"apikey", "oauth"} {
		t.Run(account, func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				data, _ := io.ReadAll(r.Body)
				for path, want := range map[string]string{
					"model": "mapped", "store": "false", "service_tier": "priority", "instructions": "guide\n\nexisting",
					"input.0.encrypted_content": "opaque", "input.0.summary": "[]", "input.1.content.0.detail": "high",
					"input.2.namespace": "editor", "input.3.call_id": "c", "input.3.output.0.image_url": "https://example.test/file",
					"input.4.tools.0.name": "run", "tools.0.tools.0.name": "patch", "tools.1.type": "web_search", "tools.2.type": "image_generation",
					"tools.3.parameters.const": "9007199254740993", "vendor.id": "9007199254740993", "parallel_tool_calls": "false", "tool_choice": "auto",
				} {
					if gjson.GetBytes(data, path).String() != want {
						t.Errorf("%s: %s", path, data)
					}
				}
				if gjson.GetBytes(data, "input.0.id").Exists() || gjson.GetBytes(data, "input.1.id").Exists() {
					t.Error(string(data))
				}
				if account == "oauth" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":"+gjson.Get(output, "output.0").Raw+"}\n\ndata: {\"type\":\"response.completed\",\"response\":"+output+"}\n\n")
				} else {
					_, _ = io.WriteString(w, output)
				}
			}))
			defer s.Close()
			req := nativeExecutionRequest(s.URL)
			req.Protocol, req.Account.Type = "responses", account
			req.Account.Credentials["access_token"] = "access"
			req.Input.Native.Body = []byte(input)
			sink := new(nativeExecutionSink)
			res, err := new(OpenAIGateway).Execute(t.Context(), req, sink)
			if err != nil || res.Status != execution.Completed || calls != 1 || res.Usage == nil || !res.Usage.Complete {
				t.Fatal(res, err, calls)
			}
			item := res.Usage.Items[0]
			if item.Dimensions["input"] != "20" || item.Attributes[metering.InputImageTokens] != "12" || item.Dimensions[metering.OutputImages] != "1" || item.Attributes["image_size"] != "1024x1024" || gjson.Get(sink.String(), "output.0.result").String() != "YQ==" {
				t.Fatal(item, sink.String())
			}
		})
	}
}

func TestExecuteCodexPolicyAndAnchoredHistory(t *testing.T) {
	for _, anchored := range []bool{false, true} {
		var fields map[string]jsontext.Value
		if err := json.Unmarshal([]byte(`{"tools":[{"type":"web_search"}],"include":["web_search_call.action.sources"],"input":[{"type":"web_search_call"},{"type":"image_generation_call"},{"type":"function_call_output","call_id":"c","output":"value"}]}`), &fields); err != nil {
			t.Fatal(err)
		}
		session := openAISessionResolution{}
		if anchored {
			session.PreviousRespID = "resp_prior"
		}
		headers := nativeProtocolHeaders(map[string]string{"x-openai-internal-codex-responses-lite": "true"})
		if err := prepareNativeResponses(fields, headers, session, true); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(fields)
		for path, want := range map[string]string{"include.0": "web_search_call.action.sources", "include.1": "reasoning.encrypted_content", "text.verbosity": "medium", "parallel_tool_calls": "false", "reasoning.context": "all_turns", "store": "false"} {
			if gjson.GetBytes(data, path).String() != want {
				t.Error(path, string(data))
			}
		}
		if (gjson.GetBytes(data, "input.#").Int() == 3) != anchored || (gjson.GetBytes(data, "previous_response_id").String() == "resp_prior") != anchored {
			t.Error(string(data))
		}
	}
}

func TestExecuteOAuthSessionAndSparseCustomTool(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		data, _ := io.ReadAll(r.Body)
		if r.Header.Get("session_id") == "client" || r.Header.Get("session_id") == "" || r.Header.Get("x-airgate-session-scope") != "" || r.Header.Get("x-airgate-expected-anchor") != "" || !strings.Contains(r.Header.Get(codexBetaFeaturesHeader), "other") {
			t.Error(r.Header)
		}
		if (gjson.GetBytes(data, "previous_response_id").String() == "resp_first") != (calls == 2) || (r.Header.Get("x-codex-turn-state") == "previous") != (calls == 2) {
			t.Error(calls, string(data), r.Header)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("x-codex-turn-state", "previous")
		for _, payload := range []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","namespace":"editor","name":"patch","call_id":"c"}}`,
			`{"type":"response.custom_tool_call_input.delta","item_id":"ctc_1","delta":"raw "}`,
			`{"type":"response.custom_tool_call_input.done","item_id":"ctc_1","input":"raw patch"}`,
			`{"type":"response.done","response":{"id":"resp_first","output":[],"usage":{"input_tokens":1,"output_tokens":1,"input_tokens_details":{"cached_tokens":0}}}}`,
		} {
			_, _ = io.WriteString(w, "data: "+payload+"\n\n")
		}
	}))
	defer s.Close()
	req := nativeExecutionRequest(s.URL)
	req.Account.Type, req.Protocol = "oauth", "responses"
	req.Account.Credentials["access_token"] = "access"
	req.Input.Native.Headers = map[string]string{"x-airgate-session-scope": "a", "session-id": "client", "x-codex-beta-features": "other"}
	for i, scope := range []string{"a", "a", "b"} {
		req.Input.Native.Headers["x-airgate-session-scope"] = scope
		req.Input.Native.Body = []byte(`{"input":"hello"}`)
		if i > 0 {
			req.Input.Native.Body = []byte(`{"input":[{"type":"custom_tool_call_output","call_id":"c","output":"ok"}]}`)
		}
		if i == 1 {
			// A concurrent update must fail before opening another connection.
			req.Input.Native.Headers["x-airgate-expected-anchor"] = strings.Repeat("0", 64)
			res, err := new(OpenAIGateway).Execute(t.Context(), req, new(nativeExecutionSink))
			if err != nil || res.Evidence != execution.NotSent || res.Failure == nil || res.Failure.Class != execution.InvalidRequest || calls != 1 {
				t.Fatal(res, err, calls)
			}
			sum := sha256.Sum256([]byte("resp_first"))
			req.Input.Native.Headers["x-airgate-expected-anchor"] = hex.EncodeToString(sum[:])
		} else {
			delete(req.Input.Native.Headers, "x-airgate-expected-anchor")
		}
		sink := new(nativeExecutionSink)
		res, err := new(OpenAIGateway).Execute(t.Context(), req, sink)
		if err != nil || res.Status != execution.Completed || gjson.Get(sink.String(), "output.0.input").String() != "raw patch" || gjson.Get(sink.String(), "output.0.namespace").String() != "editor" {
			t.Fatal(res, err, sink.String())
		}
	}
}

func TestNativeRoutingNeverInfersAnAnchorForStatelessReplay(t *testing.T) {
	var seen int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen++
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("x-airgate-expected-anchor") != "" || gjson.GetBytes(body, "previous_response_id").Exists() {
			t.Errorf("unrequested continuation: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_prior","output":[],"usage":{"input_tokens":1,"output_tokens":1,"input_tokens_details":{"cached_tokens":0}}}}`+"\n\n")
	}))
	defer s.Close()
	req := nativeExecutionRequest(s.URL)
	req.Account.Type, req.Protocol = "oauth", "responses"
	req.Account.Credentials["access_token"] = "access"
	req.Input.Native.Headers = map[string]string{"x-airgate-session-scope": "owner", "session-id": "session", "x-airgate-expected-anchor": "none"}
	for _, body := range []string{`{"input":"first"}`, `{"input":[{"type":"tool_search_output","execution":"server","call_id":"c","tools":[]}]}`} {
		req.Input.Native.Body = []byte(body)
		res, err := new(OpenAIGateway).Execute(t.Context(), req, new(nativeExecutionSink))
		if err != nil || res.Status != execution.Completed {
			t.Fatal(res, err)
		}
	}
	if seen != 2 {
		t.Fatal(seen)
	}
}

func TestExecuteOAuthCrossProtocolConversationFallbackSessionHeadersAndBillingTier(t *testing.T) {
	type observed struct {
		cacheKey   string
		sessionID  string
		sessionHyp string
		threadID   string
		turnState  string
		prevRespID string
	}
	var calls []observed
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, observed{
			cacheKey:   gjson.GetBytes(body, "prompt_cache_key").String(),
			sessionID:  r.Header.Get("session_id"),
			sessionHyp: r.Header.Get("session-id"),
			threadID:   r.Header.Get("thread-id"),
			turnState:  r.Header.Get("x-codex-turn-state"),
			prevRespID: gjson.GetBytes(body, "previous_response_id").String(),
		})
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("x-codex-turn-state", "turn-state-1")
		// Omit service_tier in response to verify billing falls back to requested priority tier.
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_1","output":[],"usage":{"input_tokens":10,"output_tokens":4,"input_tokens_details":{"cached_tokens":0}}}}`+"\n\n")
	}))
	defer s.Close()

	turn1 := `{"instructions":"sys","service_tier":"fast","input":[{"role":"user","content":[{"type":"input_text","text":"hello world"}]}]}`
	turn2 := `{"instructions":"sys","service_tier":"fast","input":[{"role":"user","content":[{"type":"input_text","text":"hello world"}]},{"role":"assistant","content":[{"type":"output_text","text":"hi"}]},{"role":"user","content":[{"type":"input_text","text":"follow up"}]}]}`

	run := func(scope, body string) execution.Result {
		req := nativeExecutionRequest(s.URL)
		req.Account.Type, req.Protocol = "oauth", "responses"
		req.Account.Credentials["access_token"] = "access"
		req.Input.Native.Headers = map[string]string{
			"x-airgate-session-scope":   scope,
			"x-airgate-expected-anchor": "none",
		}
		req.Input.Native.Body = []byte(body)
		res, err := new(OpenAIGateway).Execute(t.Context(), req, new(nativeExecutionSink))
		if err != nil || res.Status != execution.Completed || res.Usage == nil {
			t.Fatalf("scope=%s res=%+v err=%v", scope, res, err)
		}
		return res
	}

	res1 := run("tenant-a", turn1)
	res2 := run("tenant-a", turn2)
	_ = run("tenant-b", turn1)

	if len(calls) != 3 {
		t.Fatalf("calls=%d", len(calls))
	}
	if got := res1.Usage.Items[0].Attributes["service_tier"]; got != "priority" {
		t.Fatalf("turn1 billed service_tier=%q, want priority", got)
	}
	if got := res2.Usage.Items[0].Attributes["service_tier"]; got != "priority" {
		t.Fatalf("turn2 billed service_tier=%q, want priority", got)
	}
	// Turn 1 & Turn 2 for tenant-a share the exact same scoped cache key and session/thread headers.
	if calls[0].cacheKey == "" || calls[0].cacheKey != calls[0].sessionHyp || calls[0].cacheKey != calls[0].threadID || calls[0].cacheKey != calls[0].sessionID {
		t.Fatalf("turn1 session/cache headers mismatch: %+v", calls[0])
	}
	if calls[1].cacheKey != calls[0].cacheKey || calls[1].sessionHyp != calls[0].sessionHyp || calls[1].threadID != calls[0].threadID {
		t.Fatalf("turn2 did not reuse turn1 key/headers: turn1=%+v turn2=%+v", calls[0], calls[1])
	}
	if calls[1].turnState != "turn-state-1" || calls[1].prevRespID != "" {
		t.Fatalf("turn2 turn-state/anchor wrong: %+v", calls[1])
	}
	// tenant-b with the identical prompt must be isolated from tenant-a.
	if calls[2].cacheKey == "" || calls[2].cacheKey == calls[0].cacheKey || calls[2].turnState != "" {
		t.Fatalf("tenant-b crossed isolation boundary: tenantA=%+v tenantB=%+v", calls[0], calls[2])
	}
}

func TestExecuteOAuthImagesRejectInvalidInputsBeforeSend(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid image request reached upstream")
	}))
	defer s.Close()
	req := nativeExecutionRequest(s.URL)
	req.Account.Type, req.Model = "oauth", "gpt-image-2"
	req.Account.Credentials["access_token"] = "access"
	for _, tc := range []struct {
		iface protocol.Interface
		body  string
	}{
		{imageGenerate, `{"prompt":"cat","n":2}`},
		{imageEdit, `{"prompt":"cat","image":"https://example.invalid/image.png"}`},
		{imageEdit, `{"prompt":"cat","image":"data:image/png;base64,QUJD","mask":"https://example.invalid/mask.png"}`},
	} {
		req.Interface, req.Input.Native.Body = tc.iface, []byte(tc.body)
		result, err := new(OpenAIGateway).Execute(t.Context(), req, new(nativeExecutionSink))
		if err != nil || result.Status != execution.Failed || result.Failure.Class != execution.InvalidRequest || result.Evidence != execution.NotSent || result.Validate() != nil {
			t.Fatal(result, err)
		}
	}
}

func TestExecuteOAuthImagesDoNotReplayAfterUsage(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error"},"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer s.Close()
	req := nativeExecutionRequest(s.URL)
	req.Account.Type, req.Interface, req.Model = "oauth", imageGenerate, "gpt-image-2"
	req.Account.Credentials["access_token"] = "access"
	req.Input.Native.Body = []byte(`{"prompt":"cat"}`)
	result, err := new(OpenAIGateway).Execute(t.Context(), req, new(nativeExecutionSink))
	if err != nil || calls != 1 || result.Validate() != nil || result.Evidence != execution.PossiblyExecuted || result.Usage != nil || result.Failure == nil || result.Failure.RetryAfter < imageRateLimitMinRetryAfter {
		t.Fatal(result, err, calls)
	}
}

func TestExecuteOAuthImagesThroughResponses(t *testing.T) {
	ref := testPNGDataURLFromImage(image.NewRGBA(image.Rect(0, 0, 16, 16)))
	for _, edit := range []bool{false, true} {
		for _, ws := range []bool{false, true} {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer access" {
					t.Error(r.URL, r.Header)
				}
				var data []byte
				var conn *websocket.Conn
				if ws {
					up := websocket.Upgrader{}
					var err error
					conn, err = up.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = conn.Close() }()
					_, data, _ = conn.ReadMessage()
				} else {
					data, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
				}
				if gjson.GetBytes(data, "model").String() != imagesOAuthChatModel || gjson.GetBytes(data, "tools.0.type").String() != "image_generation" || gjson.GetBytes(data, "tools.0.quality").String() != "high" || (gjson.GetBytes(data, "input.0.content.1.type").String() == "input_image") != edit || gjson.GetBytes(data, "prompt").Exists() {
					t.Error(string(data))
				}
				for _, p := range []string{`{"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","status":"completed","id":"ig","size":"1024x1024","result":"YQ=="}}`, `{"type":"response.completed","response":{"output":[],"usage":{"input_tokens":999,"output_tokens":999}}}`} {
					if ws {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(p))
					} else {
						_, _ = io.WriteString(w, "data: "+p+"\n\n")
					}
				}
			}))
			req := nativeExecutionRequest(s.URL)
			req.Account.Type, req.Interface, req.Model = "oauth", imageGenerate, "gpt-image-2"
			req.Account.Credentials["access_token"] = "access"
			if ws {
				req.Account.Credentials["base_url"] = "ws" + strings.TrimPrefix(s.URL, "http")
			}
			body := map[string]any{"prompt": "cat", "quality": "high", "stream": ws}
			if edit {
				req.Interface = imageEdit
				body["image"] = ref
			}
			req.Input.Native.Body, _ = json.Marshal(body)
			sink := new(nativeExecutionSink)
			res, err := new(OpenAIGateway).Execute(t.Context(), req, sink)
			s.Close()
			if err != nil || calls != 1 || res.Status != execution.Completed || res.Usage == nil || res.Usage.Scheme != imageMeterScheme || res.Usage.Items[0].Dimensions[metering.OutputImages] != "1" || res.Usage.Items[0].Attributes["output"] == "999" {
				t.Fatalf("ws=%v edit=%v result=%+v err=%v calls=%d", ws, edit, res, err, calls)
			}
			if ws && !strings.HasSuffix(sink.String(), "data: [DONE]\n\n") {
				t.Fatal("missing Images terminal frame", sink.String())
			}
			if !strings.Contains(sink.String(), `"b64_json":"YQ=="`) || strings.Contains(sink.String(), "response.completed") || ws != strings.Contains(sink.String(), imagesStreamCompletedEventType(edit)) {
				t.Fatal(sink.String())
			}
		}
	}
	desc, _ := new(OpenAIGateway).Describe(t.Context())
	for _, template := range desc.Templates {
		found := map[protocol.Interface]bool{}
		for _, endpoint := range template.Interfaces {
			found[endpoint.Interface] = true
			if endpoint.Protocol == "responses" && endpoint.Capabilities.Supports(protocol.Requirements{Features: []string{"image", "tools", "search", "image_generation"}}) != nil {
				t.Fatal(endpoint)
			}
		}
		if !found[imageGenerate] || !found[imageEdit] {
			t.Fatal(template.ID)
		}
	}
}
