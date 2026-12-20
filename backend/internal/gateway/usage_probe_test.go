package gateway

import (
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
)

func TestProbeForwardsFailedStreamAndOverloadScope(t *testing.T) {
	const event = `{"type":"response.failed","response":{"error":{"code":"server_overloaded","message":"Our servers are currently overloaded."}}}`
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = oauthTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"X-Codex-Primary-Used-Percent": {"25"}}, Body: io.NopCloser(strings.NewReader("data: " + event + "\n\n"))}, nil
	})
	g := &OpenAIGateway{logger: slog.Default()}
	const req = `{"id":875722,"credentials":{"access_token":"test"}}`
	_, _, body, err := g.handleUsageProbe(t.Context(), []byte(req))
	var response struct {
		Failure *execution.MaintenanceFailure `json:"failure"`
	}
	if err != nil || json.Unmarshal(body, &response) != nil || response.Failure == nil {
		t.Fatal(err, string(body))
	}
	m := response.Failure
	if m.Failure.HTTPStatus != 0 || m.Failure.Class != execution.Transient || m.Failure.Scope != execution.ScopeModelFamily || m.Model != oauthUsageProbeModel || string(m.Diagnostic) != event || gjson.GetBytes(body, "windows").Exists() {
		t.Fatal(string(body))
	}
}

func TestRefreshOverloadDoesNotRequestReauthorization(t *testing.T) {
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = oauthTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"error":"server_overloaded","access_token":"private"}`))}, nil
	})
	g := &OpenAIGateway{logger: slog.Default()}
	status, _, data, err := g.HandleRequest(t.Context(), http.MethodPost, "accounts/token-refresh", "", nil, []byte(`{"id":7,"credentials":{"refresh_token":"test","access_token":"existing"}}`))
	var response struct {
		Failure *execution.MaintenanceFailure `json:"failure"`
	}
	if err != nil || status == 200 || json.Unmarshal(data, &response) != nil || response.Failure == nil {
		t.Fatalf("status=%d err=%v", status, err)
	}
	m := response.Failure
	if m.Failure.Class != execution.Transient || m.Failure.HTTPStatus != 503 || strings.Contains(string(m.Diagnostic), "private") {
		t.Fatal("expected sanitized transient refresh failure")
	}
}

func TestManualUsageProbeRequiresFreshObservation(t *testing.T) {
	const id = 875721
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old; usageStore.Delete(id) })
	g := &OpenAIGateway{logger: slog.Default()}
	const req = `{"id":875721,"credentials":{"access_token":"test"}}`
	const fresh = "data: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary\":{\"used_percent\":23,\"window_minutes\":300}}}\n\n"
	const done = "data: {\"type\":\"response.completed\"}\n\n"
	for _, tc := range []struct {
		name          string
		status        int
		headers       http.Header
		body, wantErr string
	}{
		{"rate limited", 429, http.Header{"X-Codex-Primary-Used-Percent": {"100"}}, `{"error":{"type":"usage_limit_reached","resets_in_seconds":180}}`, ""},
		{"no window", 429, http.Header{"Retry-After": {"180"}}, `{"error":"limit"}`, ""},
		{"upstream error", 502, nil, "", "transient"},
		{"no rates", 200, nil, done, execution.MaintenanceNoUsage},
		{"name only", 200, http.Header{"X-Codex-Limit-Name": {"spark"}}, done, execution.MaintenanceNoUsage},
		{"stream rate limited", 200, nil, fresh + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"type\":\"usage_limit_reached\",\"resets_in_seconds\":180,\"message\":\"The usage limit has been reached\"}}}\n\n", ""},
		{"failed after rates", 200, nil, fresh + "data: {\"type\":\"response.failed\"}\n\n", "transient"},
		{"truncated event", 200, nil, fresh + "data: {", execution.MaintenanceTransport},
		{"headers", 200, http.Header{"X-Codex-Primary-Used-Percent": {"23"}}, done, ""},
		{"stream", 200, nil, fresh + done, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usageStore.Store(int64(id), &CodexUsageSnapshot{PrimaryUsedPercent: 77, CapturedAt: time.Now().Add(-time.Hour)})
			http.DefaultTransport = oauthTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: tc.headers, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			status, _, data, err := g.HandleRequest(t.Context(), http.MethodPost, "usage/probe", "", nil, []byte(req))
			if err != nil || status != 200 {
				t.Fatal(status, err)
			}
			var response struct {
				Failure *execution.MaintenanceFailure `json:"failure"`
			}
			if err := json.Unmarshal(data, &response); err != nil {
				t.Fatal(err)
			}
			problem := ""
			if f := response.Failure; f != nil {
				problem = f.Reason
				if problem == "" {
					problem = string(f.Failure.Class)
				}
			}
			cached := GetCodexUsage(id)
			limited := tc.status == 429 || tc.name == "stream rate limited"
			if gjson.GetBytes(data, "rate_limited").Bool() != limited || limited && gjson.GetBytes(data, "retry_after_seconds").Int() != 180 {
				t.Fatalf("unexpected probe cooldown: %s", data)
			}
			if limited {
				if response.Failure == nil || response.Failure.Failure.Class != execution.RateLimited || response.Failure.Failure.RetryAfter != 180*time.Second {
					t.Fatal(string(data))
				}
				problem = ""
			}
			if tc.name == "no window" {
				if problem != "" || gjson.GetBytes(data, "windows").Exists() || cached == nil || cached.PrimaryUsedPercent != 77 {
					t.Fatalf("429 without usage: %s cached=%+v", data, cached)
				}
				return
			}
			want := 23.0
			if tc.name == "rate limited" {
				want = 100
			}
			if tc.wantErr != "" {
				if problem != tc.wantErr || gjson.GetBytes(data, "windows").Exists() || cached == nil || cached.PrimaryUsedPercent != 77 {
					t.Fatalf("failed probe returned or replaced cached usage: %s cached=%+v", data, cached)
				}
			} else if problem != "" || gjson.GetBytes(data, "windows.0.used_percent").Float() != want || cached == nil || cached.PrimaryUsedPercent != want {
				t.Fatalf("missing fresh usage: %s cached=%+v", data, cached)
			}
		})
	}
}
