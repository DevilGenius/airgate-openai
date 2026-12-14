package gateway

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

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
		{"upstream error", 502, nil, "", "HTTP 502"},
		{"no rates", 200, nil, done, "探测失败"},
		{"name only", 200, http.Header{"X-Codex-Limit-Name": {"spark"}}, done, "探测失败"},
		{"stream rate limited", 200, nil, fresh + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"type\":\"usage_limit_reached\",\"resets_in_seconds\":180,\"message\":\"The usage limit has been reached\"}}}\n\n", ""},
		{"failed after rates", 200, nil, fresh + "data: {\"type\":\"response.failed\"}\n\n", "上游用量探测失败"},
		{"truncated event", 200, nil, fresh + "data: {", "用量探测响应读取失败"},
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
			problem := gjson.GetBytes(data, "error").String()
			cached := GetCodexUsage(id)
			limited := tc.status == 429 || tc.name == "stream rate limited"
			if gjson.GetBytes(data, "rate_limited").Bool() != limited || limited && gjson.GetBytes(data, "retry_after_seconds").Int() != 180 {
				t.Fatalf("unexpected probe cooldown: %s", data)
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
				if !strings.HasPrefix(problem, tc.wantErr) || gjson.GetBytes(data, "windows").Exists() || cached == nil || cached.PrimaryUsedPercent != 77 {
					t.Fatalf("failed probe returned or replaced cached usage: %s cached=%+v", data, cached)
				}
			} else if problem != "" || gjson.GetBytes(data, "windows.0.used_percent").Float() != want || cached == nil || cached.PrimaryUsedPercent != want {
				t.Fatalf("missing fresh usage: %s cached=%+v", data, cached)
			}
		})
	}
}
