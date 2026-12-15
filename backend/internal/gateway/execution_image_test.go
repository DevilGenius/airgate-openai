package gateway

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"image"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
	pb "github.com/DevilGenius/airgate-sdk/protocol/proto"
	sdkgrpc "github.com/DevilGenius/airgate-sdk/runtimego/grpc"
)

type imageCompletionCancelSink struct {
	cancel    context.CancelFunc
	completed bool
	metered   bool
}

func (s *imageCompletionCancelSink) Checkpoint(_ context.Context, snapshot execution.Snapshot) error {
	s.metered = snapshot.Completed && snapshot.Usage != nil && snapshot.Usage.Complete
	return nil
}

func (s *imageCompletionCancelSink) Emit(_ context.Context, out protocol.Output) error {
	if bytes.Contains(out.Native.Data, []byte("image_generation.completed")) {
		s.completed = s.metered
		s.cancel()
	}
	return nil
}

func TestImageResponseAcrossGRPCSurvivesCompletionCancel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"size":"1024x1024","data":[{"b64_json":"YQ=="}]}`)
	}))
	defer upstream.Close()
	listener := bufconn.Listen(1 << 20)
	defer func() { _ = listener.Close() }()
	server := grpc.NewServer()
	pb.RegisterExecutionServiceServer(server, &sdkgrpc.ExecutionServer{Executor: new(OpenAIGateway)})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///image", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return listener.DialContext(ctx)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sink := &imageCompletionCancelSink{cancel: cancel}
	req := nativeExecutionRequest(upstream.URL)
	req.Interface, req.Model = imageGenerate, "gpt-image-2"
	req.Input.Native.Body = []byte(`{"prompt":"hello","stream":true}`)
	result, err := sdkgrpc.NewExecutionClient(conn).Execute(ctx, req, sink)
	if !sink.completed || status.Code(err) != codes.Canceled {
		t.Fatalf("expected cancellation on image completion: result=%+v err=%v", result, err)
	}
	if result.Status != execution.Completed || result.Evidence != execution.Executed || result.Usage == nil || !result.Usage.Complete || len(result.Usage.Items) != 1 || result.Usage.Items[0].Dimensions[metering.OutputImages] != "1" {
		t.Fatalf("image completion lost usage: result=%+v usage=%+v", result, result.Usage)
	}
}

func TestImageExecutorCountsDeliveredOutputsNotRequestedCount(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var input map[string]any
		if r.URL.Path != "/v1/images/generations" || json.UnmarshalRead(r.Body, &input) != nil || input["model"] != "mapped" || input["n"] != float64(3) {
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
		if _, _, err := (imageMeter{}).finish([]byte(bad)); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestImageExecutionLocalUsage(t *testing.T) {
	ref := testPNGDataURLFromImage(image.NewRGBA(image.Rect(0, 0, 1024, 1024)))
	for _, tc := range []struct {
		name, input, upstream           string
		edit                            bool
		count, text, imageInput, output int
	}{
		{
			name:     "generation uses delivered count and size, not requested n or size",
			input:    `{"prompt":"test","n":3,"size":"512x512"}`,
			upstream: `{"size":"1024x1024","data":[{"b64_json":"YQ=="},{"b64_json":"Yg=="}]}`,
			count:    2, text: 2, output: 2 * 1756,
		},
		{
			name: "edit uses input resolution independently of output quality", edit: true,
			input:    `{"prompt":"换背景","image":"` + ref + `","size":"1024x1024","quality":"low"}`,
			upstream: `{"data":[{"url":"https://example.invalid/edit.png"}]}`,
			count:    1, text: 1, imageInput: 7024, output: 196,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.upstream)
			}))
			defer server.Close()
			req := nativeExecutionRequest(server.URL)
			req.Model, req.Interface = "gpt-image-2.5-sunburst", imageGenerate
			if tc.edit {
				req.Interface = imageEdit
			}
			req.Input.Native.Body = []byte(tc.input)
			sink := new(nativeExecutionSink)
			result, err := new(OpenAIGateway).Execute(t.Context(), req, sink)
			if err != nil || result.Status != execution.Completed || result.Usage == nil || !result.Usage.Complete || len(result.Usage.Items) != 1 {
				t.Fatal(result, err)
			}
			item := result.Usage.Items[0]
			if len(item.Dimensions) != 1 || item.Dimensions[metering.OutputImages] != strconv.Itoa(tc.count) || item.Attributes["image_size"] != "1024x1024" {
				t.Fatal(item)
			}
			for key := range item.Attributes {
				if !slices.Contains(imageOutputMeter().Observations, key) {
					t.Fatalf("undeclared observation %q", key)
				}
			}
			if gjson.Get(sink.String(), "data").Raw != gjson.Get(tc.upstream, "data").Raw {
				t.Fatal("image data changed")
			}
			usage := gjson.Get(sink.String(), "usage")
			input := tc.text + tc.imageInput
			for _, counter := range []struct {
				path, key string
				want      int
			}{
				{"input_tokens", "input", input},
				{"input_tokens_details.text_tokens", "input_text_tokens", tc.text},
				{"input_tokens_details.image_tokens", metering.InputImageTokens, tc.imageInput},
				{"output_tokens", "output", tc.output},
				{"total_tokens", "", input + tc.output},
			} {
				got := usage.Get(counter.path).Raw
				if got != strconv.Itoa(counter.want) || (counter.key != "" && item.Attributes[counter.key] != got) {
					t.Fatalf("%s: want %d, client=%s, meter=%v", counter.path, counter.want, usage.Raw, item)
				}
			}
		})
	}
}

func TestImageMeterKeepsReportedDetailsAndDisjointCacheBuckets(t *testing.T) {
	m := imageMeter{model: "gpt-image-2.5", input: imagesInputTokenEstimate{TextTokens: 1}}
	body, measured, err := m.finish([]byte(`{"data":[{"url":"https://example.invalid/image"}],"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":10},"output_tokens":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	attrs := measured.Items[0].Attributes
	if attrs["input"] != "40" || attrs["cache_read"] != "10" || attrs["output"] != "1756" || gjson.GetBytes(body, "usage.input_tokens_details.cached_tokens").Int() != 10 || gjson.GetBytes(body, "usage.total_tokens").Int() != 1806 {
		t.Fatal(attrs, string(body))
	}
}
