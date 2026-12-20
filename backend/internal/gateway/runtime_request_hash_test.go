package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
)

func TestNativeSafetyCacheRequiresExplicitPolicyRejection(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_prompt"}}`)
	}))
	defer server.Close()
	g := &OpenAIGateway{}
	req := nativeExecutionRequest(server.URL)
	for i := 0; i < 2; i++ {
		result, err := g.Execute(t.Context(), req, &nativeExecutionSink{})
		if err != nil || result.Failure == nil || result.Failure.Class != execution.InvalidRequest || i == 1 && result.Evidence != execution.NotSent || calls.Load() != 1 {
			t.Fatalf("attempt %d: %+v %v calls=%d", i, result, err, calls.Load())
		}
	}
	g.runtimeHash.SetState(runtimeHashState{})
	_, _ = g.Execute(t.Context(), req, &nativeExecutionSink{})
	if calls.Load() != 2 {
		t.Fatal("disabled safety cache intercepted request")
	}
}

func TestRepeatedContextRejectionsAlwaysReachSelectedModel(t *testing.T) {
	for _, body := range []string{`{"input":"hello"}`, compactV2TestBody} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			data, _ := io.ReadAll(r.Body)
			if gjson.GetBytes(data, "model").String() != "mapped" {
				t.Error("plugin changed the selected model")
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded"}}`)
		}))
		t.Cleanup(server.Close)
		g := &OpenAIGateway{}
		req := nativeExecutionRequest(server.URL)
		req.Protocol = "responses"
		req.Input.Native.Body = []byte(body)
		for i := 1; i <= 2; i++ {
			result, err := g.Execute(t.Context(), req, &nativeExecutionSink{})
			if err != nil || result.Evidence != execution.Rejected || result.Failure == nil || result.Failure.Class != execution.ContextExceeded || int(calls.Load()) != i {
				t.Fatalf("send %d: %+v, %v calls=%d", i, result, err, calls.Load())
			}
		}
	}
}
