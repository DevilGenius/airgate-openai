package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
)

func TestImageExecutorCountsDeliveredOutputsNotRequestedCount(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var input map[string]any
		if r.URL.Path != "/v1/images/generations" || json.NewDecoder(r.Body).Decode(&input) != nil || input["model"] != "mapped" || input["n"] != float64(3) {
			t.Error(r.URL.Path, input)
		}
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"YQ=="},{"b64_json":"Yg=="}]}`)
	}))
	defer s.Close()
	g := new(OpenAIGateway)
	r := nativeExecutionRequest(s.URL)
	r.Interface = imageGenerate
	r.Input.Native.Body = []byte(`{"model":"alias","n":3,"prompt":"text"}`)
	sink := new(nativeExecutionSink)
	out, err := g.Execute(t.Context(), r, sink)
	if err != nil || out.Validate() != nil || out.Status != execution.Completed || out.Usage == nil || out.Usage.Scheme != imageMeterScheme || out.Usage.Items[0].Dimensions[metering.OutputImages] != "2" || calls != 1 {
		t.Fatal(out, err, calls)
	}
	r.Interface = imageEdit
	r.Input.Native.Body = []byte(`{"prompt":"text","image":"https://example.invalid/file.png"}`)
	if out, err = g.Execute(t.Context(), r, sink); err != nil || out.Evidence != execution.NotSent || calls != 1 {
		t.Fatal(out, err, calls)
	}
	for _, bad := range []string{`{"data":[]}`, `{"data":[{}]}`, `{"data":[{"url":"u"}],"error":{}}`} {
		if _, err := imageMeasurement([]byte(bad)); err == nil {
			t.Fatal(bad)
		}
	}
}
