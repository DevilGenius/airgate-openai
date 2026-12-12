package gateway

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

const basispointsModelAccessMessage = "Model access has changed. Available models will update automatically. Try again, or contact your workspace admin if no model is available."

func TestBasispointsModelAccessChangedDuringAttachmentUpload(t *testing.T) {
	_, encoded := bpsImageFixture(t)
	req := bpsRequest()
	req.Body = []byte(fmt.Sprintf("{\"model\":\"gpt-5.6-sol\",\"input\":[{\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,%s\"}]}]}", encoded))
	original := bytes.Clone(req.Body)
	var calls atomic.Int32
	g := bpsGateway(t, req, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/basispoints/api/attachments" {
			t.Error("generation called after rejected attachment")
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, basispointsModelAccessMessage)
	})
	outcome, used, err := g.tryBasispointsOAuth(t.Context(), req)
	if err != nil || used || outcome.Kind != sdk.OutcomeUnknown || calls.Load() != 1 || !bytes.Equal(req.Body, original) {
		t.Fatalf("attachment fallback failed: outcome=%+v used=%v err=%v calls=%d", outcome, used, err, calls.Load())
	}
}

func TestBasispointsModelAccessChangedStreamErrorDoesNotFallback(t *testing.T) {
	req := bpsRequest()
	req.Stream = true
	req.Writer = httptest.NewRecorder()
	var calls atomic.Int32
	g := bpsGateway(t, req, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_failed\",\"status\":\"failed\",\"error\":{\"code\":\"permission_denied\",\"message\":%q}}}\n\n", basispointsModelAccessMessage)
	})
	outcome, used, err := g.tryBasispointsOAuth(t.Context(), req)
	if err != nil || !used || outcome.Kind == sdk.OutcomeSuccess || calls.Load() != 1 {
		t.Fatalf("stream failure replayed: outcome=%+v used=%v err=%v calls=%d", outcome, used, err, calls.Load())
	}
}

func TestBasispointsModelAccessChangedDetection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"plain", 403, basispointsModelAccessMessage, true},
		{"nested message", 403, fmt.Sprintf("{\"error\":{\"message\":%q}}", basispointsModelAccessMessage), true},
		{"top-level message", 403, fmt.Sprintf("{\"message\":%q}", basispointsModelAccessMessage), true},
		{"detail", 403, fmt.Sprintf("{\"detail\":%q}", basispointsModelAccessMessage), true},
		{"case insensitive", 403, strings.ToUpper(basispointsModelAccessMessage), true},
		{"ordinary forbidden", 403, "forbidden", false},
		{"access denied code", 403, "{\"error\":{\"code\":\"model_access_denied\"}}", false},
		{"bad request", 400, basispointsModelAccessMessage, false},
		{"authentication", 401, basispointsModelAccessMessage, false},
		{"rate limited", 429, basispointsModelAccessMessage, false},
		{"server error", 503, basispointsModelAccessMessage, false},
		{"successful response", 200, basispointsModelAccessMessage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isBasispointsModelAccessChanged(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("fallback=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestBasispointsModelAccessChangedFallsThroughBeforeOutput(t *testing.T) {
	for _, protocol := range []string{"responses", "chat"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", protocol, stream), func(t *testing.T) {
				req := bpsRequest()
				req.Stream = stream
				if protocol == "chat" {
					req.Headers.Set("X-Airgate-Request-Path", "/v1/chat/completions")
					req.Body = []byte("{\"model\":\"gpt-5.6-sol\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}")
				}
				before, headers, account := bytes.Clone(req.Body), req.Headers.Clone(), req.Account
				writer := &failoverProbeWriter{ResponseRecorder: httptest.NewRecorder()}
				req.Writer = writer
				var calls atomic.Int32
				g := bpsGateway(t, req, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, basispointsModelAccessMessage)
				})
				var outcome sdk.ForwardOutcome
				var used bool
				var err error
				outcome, used, err = g.tryBasispointsOAuth(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if used || outcome.Kind != sdk.OutcomeUnknown || calls.Load() != 1 || writer.committed {
					t.Fatalf("used=%v kind=%s calls=%d committed=%v", used, outcome.Kind, calls.Load(), writer.committed)
				}
				if req.Account != account || !bytes.Equal(req.Body, before) || !reflect.DeepEqual(req.Headers, headers) {
					t.Fatal("fallback changed the account or original request")
				}
			})
		}
	}
}
