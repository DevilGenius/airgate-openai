package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
)

func TestExecuteSparseResponsesStreamPreservesReplayAndFraming(t *testing.T) {
	for _, account := range []string{"apikey", "oauth"} {
		t.Run(account, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				wire, _ := io.ReadAll(r.Body)
				if r.Header.Get(codexBetaFeaturesHeader) != "existing,remote_compaction_v2" || !hasCompactionTrigger(wire) || gjson.GetBytes(wire, "service_tier").String() != "flex" || gjson.GetBytes(wire, "store").Raw != "false" {
					t.Error(r.Header, string(wire))
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, ev := range []string{
					`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","id":"cmp_1","encrypted_content":"opaque"}}`,
					`{"type":"response.output_item.done","output_index":1,"item":{"type":"web_search_call","id":"ws_1","status":"completed"}}`,
					`{"type":"response.image_generation_call.partial_image","item_id":"ig_1","partial_image_b64":"preview"}`,
					`{"type":"response.output_item.done","output_index":2,"item":{"type":"image_generation_call","id":"ig_1","result":"YQ==","size":"1024x1024"}}`,
				} {
					_, _ = io.WriteString(w, "data: "+ev+"\n\n")
				}
				_, _ = io.WriteString(w, "id: terminal\nevent: response.done\ndata: {\"type\":\"response.done\",\ndata: \"response\":{\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"input_tokens_details\":{\"cached_tokens\":2}}}}\n\n")
			}))
			defer server.Close()
			req := nativeExecutionRequest(server.URL)
			req.Protocol, req.Account.Type = "responses", account
			req.Account.Credentials["access_token"] = "access"
			req.Input.Native.Headers = map[string]string{"x-codex-beta-features": "existing,existing", "x-airgate-service-tier": "flex"}
			req.Input.Native.Body = []byte(`{"stream":true,"store":true,"input":[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}],"tools":[{"type":"web_search"},{"type":"image_generation"}],"service_tier":"priority"}`)
			sink := new(nativeExecutionSink)
			result, err := new(OpenAIGateway).Execute(t.Context(), req, sink)
			if err != nil || calls != 1 || result.Status != execution.Completed || result.Usage == nil || result.Usage.Items[0].Attributes[metering.OutputImages] != "1" {
				t.Fatal(result, err, calls)
			}
			reader := generation.NewSSEReader(strings.NewReader(sink.String()))
			var frame, payload []byte
			for range 5 {
				frame, payload, err = reader.Read()
				if err != nil {
					t.Fatal(err, sink.String())
				}
			}
			if !bytes.HasPrefix(frame, []byte("id: terminal\nevent: response.done\n")) || !gjson.ValidBytes(payload) || gjson.GetBytes(payload, "response.output.0.encrypted_content").String() != "opaque" || gjson.GetBytes(payload, "response.output.1.type").String() != "web_search_call" || gjson.GetBytes(payload, "response.output.2.result").String() != "YQ==" {
				t.Fatal(sink.String())
			}
		})
	}
}

func TestOAuthCompleteToolSnapshotWinsOverPartialDeltas(t *testing.T) {
	var doc oauthDocument
	for _, data := range []string{
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{"}`,
		`{"type":"response.output_text.done","item_id":"msg_1","output_index":1,"content_index":0,"text":"hello "}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":1,"delta":"wo"}`,
		`{"type":"response.output_text.done","item_id":"msg_1","output_index":1,"content_index":1,"text":"world"}`,
	} {
		if err := doc.observe(gjson.Get(data, "type").String(), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	data, err := doc.finish([]byte(`{"response":{"output":[{"type":"function_call","id":"fc_1","name":"read","call_id":"c","arguments":"{}"}]}}`))
	if err != nil || gjson.GetBytes(data, "output.#").Int() != 2 || gjson.GetBytes(data, "output.1.content.0.text").String() != "hello world" {
		t.Fatal(string(data), err)
	}
}

func TestOAuthRejectedAnchorDoesNotReplayOrEraseNewerTurn(t *testing.T) {
	const key = "native-rejected-anchor"
	defer sessionStateStore.Delete(key)
	turn := nativeOAuthTurn{session: openAISessionResolution{AccountID: 123, SessionKey: key, PreviousRespID: "resp_old"}}
	const failed = `{"type":"response.failed","response":{"error":{"code":"previous_response_not_found"}}}`
	for _, id := range []string{"resp_old", "resp_new"} {
		updateSessionStateResponseID(key, id, 123)
		calls := 0
		result, _ := turn.consume(t.Context(), "123", new(nativeExecutionSink), false, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
			calls++
			return []byte(failed), nil, nil
		})
		state := getSessionState(key)
		if calls != 1 || result.Status != execution.Failed || state == nil || (state.LastResponseID == "") != (id == "resp_old") {
			t.Fatal(id, state, result, calls)
		}
	}
}

func TestExecuteLargeInlineImageAndOrdinaryLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("large payload")
	}
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n <= 16<<20 {
			t.Error(n, err)
		}
		_, _ = io.WriteString(w, `{"output":[],"usage":{"input_tokens":4,"input_tokens_details":{"image_tokens":3,"cached_tokens":0},"output_tokens":1}}`)
	}))
	defer s.Close()
	req := nativeExecutionRequest(s.URL)
	req.Protocol = "responses"
	data := bytes.Repeat([]byte("A"), 16<<20)
	for _, tc := range []struct {
		prefix, suffix string
		allowed        bool
	}{
		{`{"input":"`, `"}`, false},
		{`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`, `"}]}]}`, true},
	} {
		req.Input.Native.Body = append(append([]byte(tc.prefix), data...), tc.suffix...)
		result, err := new(OpenAIGateway).Execute(t.Context(), req, new(nativeExecutionSink))
		if err != nil || (result.Status == execution.Completed) != tc.allowed || !tc.allowed && result.Evidence != execution.NotSent {
			t.Fatal(result, err)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}
