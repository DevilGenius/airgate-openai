package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DevilGenius/airgate-sdk/execution"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

func TestOAuthOverloadIsClassifiedWithoutClaimingNonExecution(t *testing.T) {
	const overloaded = `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`
	for _, prefix := range []string{"", `{"type":"response.created"}`, `{"type":"response.output_text.delta","delta":"text"}`} {
		events := []string{overloaded}
		if prefix != "" {
			events = append([]string{prefix}, events...)
		}
		r, err := consumeNativeOAuth(t.Context(), "1", new(nativeExecutionSink), false, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
			data := []byte(events[0])
			events = events[1:]
			return data, data, nil
		})
		if r.Validate() != nil || r.Evidence != execution.PossiblyExecuted || r.Failure == nil || r.Failure.Class != execution.Transient ||
			r.Failure.Scope != execution.ScopeModelFamily || r.Failure.Phase != execution.PhaseStream || r.Failure.HTTPStatus != 0 || string(r.UpstreamErrorBody()) != overloaded {
			t.Fatalf("incorrect overload facts: %+v %v", r, err)
		}
		output := strings.Contains(prefix, "output_text")
		if (err != nil) != output || (r.Timing.FirstTokenMs != 0) != output {
			t.Fatalf("prefix=%s timing=%+v err=%v", prefix, r.Timing, err)
		}
	}
}

func TestOAuthFailureRetainsTerminalMeasurementsAndForbidsReplay(t *testing.T) {
	const usage = `{"input_tokens":123,"output_tokens":7,"input_tokens_details":{"cached_tokens":0}}`
	const limit = `{"type":"invalid_request_error","code":"unsupported_parameter","param":"max_output_tokens"}`
	for _, events := range [][]string{
		{`{"type":"response.created"}`, `{"type":"response.failed","response":{"error":{"code":"server_error"},"usage":` + usage + `}}`},
		{`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"},"usage":` + usage + `}}`},
		{`{"type":"error","error":` + limit + `,"usage":` + usage + `}`},
		{`{"type":"error","error":` + limit + `,"response":{"usage":` + usage + `}}`},
		{`{"type":"error","error":` + limit + `,"usage":` + usage + `,"response":{"usage":null}}`},
		{`{"type":"error","error":{"code":"context_length_exceeded"},"usage":` + usage + `}`},
		{`{"type":"response.created","response":{"usage":` + usage + `}}`, `{"type":"error","error":` + limit + `}`},
		{`{"type":"response.created","response":{"usage":{"input_tokens":123}}}`, `{"type":"response.failed","response":{"usage":{"output_tokens":7}}}`},
	} {
		for _, stream := range []bool{false, true} {
			i := 0
			r, err := consumeNativeOAuth(t.Context(), "1", new(nativeExecutionSink), stream, time.Now(), execution.Timing{}, func() ([]byte, []byte, error) {
				if i >= len(events) {
					t.Fatal("read after terminal error")
				}
				data := []byte(events[i])
				i++
				return data, data, nil
			})
			if err == nil || r.Validate() != nil || r.Status != execution.Failed || r.Evidence != execution.PossiblyExecuted || r.Usage == nil || string(r.UpstreamErrorBody()) != events[len(events)-1] {
				t.Fatalf("%v: lost measurement or authorized replay: %+v %v", events, r, err)
			}
			d := r.Usage.Items[0].Dimensions
			if d["input"] != "123" || d["output"] != "7" {
				t.Fatalf("%v: %+v", events, d)
			}
		}
	}
}

func TestOAuthHTTPErrorWithUsageCannotRejectBeforeExecution(t *testing.T) {
	for _, status := range []int{400, 401, 429, 503} {
		body := `{"error":{"code":"unsupported_parameter","param":"max_output_tokens"},"usage":{"input_tokens":123,"output_tokens":7}}`
		r := nativeHTTPFailure(&http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, "responses", true)
		if r.Validate() != nil || r.Evidence != execution.PossiblyExecuted || r.Usage == nil || r.Usage.Items[0].Dimensions["input"] != "123" {
			t.Fatalf("HTTP %d: lost usage or authorized replay: %+v", status, r)
		}
	}
}

func TestNativeOAuthBearerRejectionRequestsOneNewPermit(t *testing.T) {
	for _, tc := range []struct {
		status  int
		problem string
		want    execution.FailureClass
	}{
		{401, `{"error":{"code":"invalid_token"}}`, execution.RefreshRequired},
		{403, `{"error":{"code":"token_expired"}}`, execution.RefreshRequired},
		{403, `{"error":{"message":"Forbidden"}}`, execution.Authentication},
		{401, `{"error":{"message":"Account suspended"}}`, execution.AccountDisabled},
		{403, `{"error":{"type":"usage_limit_reached"}}`, execution.RateLimited},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.problem)
		}))
		for _, scheme := range []string{"http", "ws"} {
			req := nativeExecutionRequest(server.URL)
			req.Protocol, req.Account.Type = "responses", "oauth"
			req.Account.Credentials = map[string]string{"base_url": scheme + strings.TrimPrefix(server.URL, "http"), "access_token": "old", "refresh_token": "rotate"}
			req.Input.Native.Body = []byte(`{"input":"hello"}`)
			result, err := (&OpenAIGateway{}).Execute(t.Context(), req, new(nativeExecutionSink))
			if err != nil || result.Validate() != nil || result.Failure == nil || result.Failure.Class != tc.want || (scheme == "ws") != (result.Evidence == execution.NotSent) {
				t.Errorf("%s %s: %+v %v", scheme, tc.problem, result.Failure, err)
			}
		}
		server.Close()
	}
}

type oauthTestPlugin struct {
	sdk.PluginContext
	host sdk.Host
}

func (p oauthTestPlugin) Host() sdk.Host         { return p.host }
func (oauthTestPlugin) Config() sdk.PluginConfig { return nil }

type oauthTestTransport func(*http.Request) (*http.Response, error)

func (f oauthTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNativeOAuthForcedRefreshPersistsBeforeDispatch(t *testing.T) {
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	for _, persist := range []bool{true, false} {
		var refreshes, sends int
		host := &invokeFakeHost{invoke: func(_ context.Context, call sdk.HostInvokeRequest) (*sdk.HostInvokeResponse, error) {
			if call.Method != sdk.CredentialsCASMethod || call.Payload["previous"].(map[string]string)["access_token"] != "old" || call.Payload["next"].(map[string]string)["refresh_token"] != "rotated" {
				t.Fatal("wrong credential snapshot")
			}
			return &sdk.HostInvokeResponse{Payload: map[string]any{"updated": persist}}, nil
		}}
		http.DefaultTransport = oauthTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == oauthTokenURL {
				refreshes++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"fresh","refresh_token":"rotated","expires_in":3600}`))}, nil
			}
			sends++
			if !persist || len(host.calls) != 1 || r.Header.Get("Authorization") != "Bearer fresh" {
				t.Fatal("generation before CAS or stale token")
			}
			return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_token"}}`))}, nil
		})
		req := nativeExecutionRequest("http://example.invalid")
		req.Protocol, req.Account.Type, req.RefreshCredentials = "responses", "oauth", true
		req.Input.Native.Body = []byte(`{"input":"hello"}`)
		req.Account.Credentials = map[string]string{"base_url": "http://example.invalid", "access_token": "old", "access_token_expires_at": time.Now().Add(time.Hour).Format(time.RFC3339), "refresh_token": "refresh"}
		r, err := (&OpenAIGateway{ctx: oauthTestPlugin{host: host}}).Execute(t.Context(), req, new(nativeExecutionSink))
		if err != nil || r.Validate() != nil || r.Failure == nil || r.Failure.Class == execution.RefreshRequired || refreshes != 1 || len(host.calls) != 1 || req.Account.Credentials["access_token"] != "old" || persist && (sends != 1 || r.Evidence != execution.Rejected) || !persist && (sends != 0 || r.Evidence != execution.NotSent) {
			t.Fatal(persist, r, err, refreshes, sends)
		}
	}
}
