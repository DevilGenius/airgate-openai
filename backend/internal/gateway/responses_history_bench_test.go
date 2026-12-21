package gateway

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
)

func BenchmarkResponsesLongHistory(b *testing.B) {
	for _, tc := range []struct{ name, turn string }{
		{"text", `{"role":"user","content":"` + strings.Repeat("x", 970) + `"}`},
		{"agent", `{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"reasoning","summary":[],"encrypted_content":"` + strings.Repeat("x", 256) + `"},{"type":"function_call","call_id":"c","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"` + strings.Repeat("y", 540) + `"}`},
	} {
		body := []byte(`{"store":false,"input":[` + strings.Repeat(tc.turn+`,`, 1940) + `{"role":"user","content":"end"}]}`)
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(body, &fields); err != nil {
			b.Fatal(err)
		}
		b.Run(tc.name+"/normalize", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if out := normalizeResponsesInput(body, "/v1/responses"); &out[0] != &body[0] {
					b.Fatal("unexpected rewrite")
				}
			}
		})
		b.Run(tc.name+"/native", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := prepareNativeResponses(fields, nil, openAISessionResolution{PreviousRespID: "prior"}, true); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/cacheKey", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if deriveNativeConversationCacheKey(fields) == "" {
					b.Fatal("missing prefix key")
				}
			}
		})
	}
}
