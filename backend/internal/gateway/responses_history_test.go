package gateway

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/DevilGenius/airgate-sdk/protocol"
)

func TestLongHistoryDoesNotAllocatePerTextItem(t *testing.T) {
	measure := func(turns int) float64 {
		body := []byte(`{"input":[` + strings.Repeat(`{"type":"message","role":"user","content":"hello"},`, turns) + `{"role":"user","content":"end"}]}`)
		return testing.AllocsPerRun(5, func() {
			if out := normalizeResponsesInput(body, "/v1/responses"); &out[0] != &body[0] {
				t.Fatal("rewrote clean history")
			}
		})
	}
	short, long := measure(1), measure(1024)
	if long > short+128 {
		t.Fatalf("allocations grew with the history: short=%.0f long=%.0f", short, long)
	}
}

func TestResponsesHistoryFastPath(t *testing.T) {
	for _, tc := range []struct {
		input             string
		strict, unchanged bool
	}{
		{`[{"role":"user","content":[{"type":"input_text","text":"system"}],"extra":{"id":false}}]`, true, true},
		{`[{"t\u0079pe":"message","i\u0064":"msg_1","role":"user"}]`, false, true},
		{`[{"type":"message","id":"fc_wrong"}]`, false, false},
		{`[{"id":"msg_1","type":"message"}]`, true, false},
		{`[{"type":"reasoning","summary":[],"encrypted_content":"opaque"}]`, true, true},
		{`[{"type":"reasoning","id":"rs_a","summary":[]}]`, false, false},
		{`[{"type":"reasoning","encrypted_content":"opaque"}]`, false, false},
		{`[{"r\u006fle":" sYsTem ","content":"guide"}]`, false, false},
		{`[{"type":"function_call","name":"run","arguments":"{}","call_id":"a"},{"type":"function_call_output","call_id":"a","output":{"id":"unrelated"}}]`, true, true},
		{`[{"type":"function_call","name":"run","arguments":{},"call_id":"a"}]`, false, false},
		{`[{"type":"function_call_output","call_id":"a","output":"ok"}]`, true, false},
		{`[{"type":"web_search_call"}]`, true, false},
		{`[{"type":"additional_tools","tools":[]}]`, false, false},
		{`[{"role":"user","role":"system"}]`, false, false},
		{`[{"role":"user"}] true`, false, false},
		{`"shorthand"`, false, false},
	} {
		opts := responsesNormalizeOptions{strictCodex: tc.strict, finalize: true}
		if got := unchangedNativeInput([]byte(tc.input), opts); got != tc.unchanged {
			t.Fatalf("fast path=%v: %s", got, tc.input)
		}
	}
}

func TestResponsesHistoryProjectionDoesNotChangePolicy(t *testing.T) {
	const input = `[{"role":"user","content":"hello"},{"type":"reasoning","summary":[],"encrypted_content":"opaque"}]`
	const tools = `[{"type":"namespace","name":"ns","tools":[{"type":"function","name":"run","parameters":{"type":"object","properties":{"user_id":{"const":9007199254740993}}}}]}]`
	for _, lite := range []bool{true, false} {
		h := http.Header{}
		if lite {
			h.Set(codexResponsesLiteHeader, "true")
		}
		fields := map[string]jsontext.Value{"input": []byte(input), "tools": []byte(tools)}
		if err := prepareNativeResponses(fields, h, openAISessionResolution{PreviousRespID: "old"}, true); err != nil {
			t.Fatal(err)
		}
		if string(fields["input"]) != input || string(fields["tools"]) != tools || fields["previous_response_id"] != nil || string(fields["parallel_tool_calls"]) != strconv.FormatBool(!lite) {
			t.Fatal(fields)
		}
	}
	for _, bad := range []string{`[{"type":"namespace","name":"n","tools":[]}]`, `[{"type":"function","function":{"name":"run"}}]`, `[{"type":" custom ","name":"tool"}]`, `[null]`} {
		if unchangedNativeTools([]byte(bad)) {
			t.Fatal(bad)
		}
	}
	body := []byte(`{"input":` + input + `,"client_metadata":{"ws_request_header_x_openai_internal_codex_responses_lite":true}}`)
	if unchangedResponsesEnvelope(body, responsesNormalizeOptions{strictCodex: true}) {
		t.Fatal("Lite marker bypassed")
	}
}

func TestConversationKeyOnlyHashesPrefix(t *testing.T) {
	key := func(input string) string {
		return deriveNativeConversationCacheKey(map[string]jsontext.Value{"instructions": []byte(`"guide"`), "input": []byte(input)})
	}
	prefix := `[null,{"role":"developer","content":"hello"},{"role":"user","id":"msg_1","status":"ok","value":9007199254740993}`
	want := key(prefix + `]`)
	if want == "" || key(strings.Replace(prefix, "msg_1", "msg_2", 1)+`,{"role":"assistant","content":"`+strings.Repeat("x", 1<<20)+`"}]`) != want || key(strings.Replace(prefix, "993", "992", 1)+`]`) == want {
		t.Fatal("prefix, precision or tail changed cache key semantics")
	}
	for _, bad := range []string{prefix + `,1]`, prefix + `,{]`, prefix + `] true`, `[{"role":"assistant"}]`} {
		if key(bad) != "" {
			t.Fatal(bad)
		}
	}
}

// The existing mutable policy is the oracle. A speculative skip is safe only
// when it would not rewrite anything and cannot need a stored continuation.
func FuzzResponsesHistoryNoOp(f *testing.F) {
	for _, seed := range []string{`[]`, `[{"role":"user","content":"hello"}]`, `[{"type":"reasoning","summary":[]}]`, `[{"type":"function_call_output","call_id":"a"}]`, `[{"type":"function_call","call_id":"a","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"a"}]`, `[{"\u0069d":"bad id"}]`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		body := []byte(`{"input":` + input + `}`)
		for _, opts := range []responsesNormalizeOptions{{}, {strictCodex: true}, {finalize: true}, {strictCodex: true, finalize: true}} {
			if !unchangedResponsesEnvelope(body, opts) {
				continue
			}
			var data map[string]any
			if err := json.Unmarshal(body, &data, protocol.PreserveNumbers()); err != nil {
				t.Fatal(err)
			}
			if opts.finalize && requestNeedsPreviousResponseID(data) || normalizeResponsesFields(data, opts).any() {
				t.Fatalf("incorrect bypass: %s", body)
			}
			if out := normalizeDecodedResponses(body, opts); !bytes.Equal(out, body) {
				t.Fatalf("rewrite required: %s", body)
			}
		}
	})
}
