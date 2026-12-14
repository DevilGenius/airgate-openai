package gateway

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/DevilGenius/airgate-sdk/execution"
)

func BenchmarkNativeTextValidation(b *testing.B) {
	const message = `{"role":"user","content":[{"type":"input_text","text":"hello"}]}`
	input := "[" + strings.Repeat(message+",", 99) + message + "]"
	fields := map[string]jsontext.Value{"input": jsontext.Value(input)}
	b.ReportAllocs()
	for b.Loop() {
		if err := prepareNativeResponses(fields, nil, openAISessionResolution{}, false); err != nil {
			b.Fatal(err)
		}
	}
}

func TestNativeMediaDetection(t *testing.T) {
	for _, tc := range []struct {
		input string
		media bool
	}{
		{`"input_image"`, false},
		{`[{"content":[{"type":"input_text","text":"input_audio"}]}]`, false},
		{`[{"arguments":{"type":"input_image"}}]`, false},
		{`[{"content":[{"type":"input_image"}]}]`, true},
		{`[{"cont\u0065nt":[{"ty\u0070e":"input_\u0061udio"}]}]`, true},
		{`[{"output":[{"type":"input_file"}]}]`, true},
		{`[{"input":{"type":"video"}}]`, true},
		{`[{"type":"image_url"}]`, true},
	} {
		var fields map[string]jsontext.Value
		if err := json.Unmarshal([]byte(`{"input":`+tc.input+`}`), &fields); err != nil {
			t.Fatal(err)
		}
		if nativeMediaInput(fields) != tc.media {
			t.Fatalf("wrong classification for %s", tc.input)
		}
		if err := validateNativeTokenRequest(fields); err != nil {
			t.Fatal(err)
		}
	}
}

func BenchmarkOAuthTerminalUsage(b *testing.B) {
	data := append([]byte(`{"type":"response.completed","response":{"model":"mapped","output":[{"text":"`), bytes.Repeat([]byte("x"), 64<<10)...)
	data = append(data, `"}],"usage":{"input_tokens":10,"output_tokens":3,"input_tokens_details":{"cached_tokens":2}}}}`...)
	read := func() ([]byte, []byte, error) { return data, data, nil }
	var sink nativeExecutionSink
	b.ReportAllocs()
	for b.Loop() {
		sink.Reset()
		result, err := consumeNativeOAuth(b.Context(), "1", &sink, true, time.Now(), execution.Timing{}, read)
		if err != nil || result.Usage == nil || !result.Usage.Complete {
			b.Fatal(result, err)
		}
	}
}
