package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAccountModelsQueriesOpenAIWithAPIKey(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("x-api-key") != "" {
			t.Error("incorrect OpenAI models request")
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"upstream-a"},{"id":"upstream-b","name":"Upstream B"}]}`))
	}))
	defer upstream.Close()
	status, _, payload, err := new(OpenAIGateway).HandleRequest(t.Context(), "POST", "accounts/models", "", nil, []byte(`{"api_key":"test-key","base_url":"`+upstream.URL+`"}`))
	if err != nil || status != 200 || string(payload) != `[{"id":"upstream-a","name":"upstream-a"},{"id":"upstream-b","name":"Upstream B"}]` {
		t.Fatalf("status=%d models=%s error=%v", status, payload, err)
	}
}
