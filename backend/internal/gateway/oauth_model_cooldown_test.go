package gateway

import (
	"testing"

	"github.com/DevilGenius/airgate-sdk/execution"
)

func TestOAuthAccessPolicyBoundaries(t *testing.T) {
	const unsupported = `{"error":{"type":"invalid_request_error","message":"The 'gpt-5.5' model is not supported when using Codex with a ChatGPT account."}}`
	const access = `{"error":{"code":"model_not_found","message":"The model gpt-5.5 does not exist or you do not have access to it."}}`
	oauth := map[string]string{"access_token": "test"}
	for _, tc := range []struct {
		name        string
		credentials map[string]string
		status      int
		body        string
		want        bool
	}{
		{"account restriction", oauth, 400, unsupported, true},
		{"no model access", oauth, 400, access, true},
		{"not found", oauth, 404, access, false},
		{"missing model", oauth, 400, `{"error":{"message":"The model does not exist."}}`, false},
		{"api key", map[string]string{"api_key": "test"}, 400, unsupported, false},
		{"mixed", map[string]string{"api_key": "test", "access_token": "test"}, 400, unsupported, false},
		{"agent", map[string]string{"agent_runtime_id": "id", "agent_private_key": "key"}, 400, unsupported, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := execution.Request{Account: execution.Account{Type: "oauth", Credentials: tc.credentials}}
			result := execution.HTTPFailure(tc.status, nil).WithUpstreamError([]byte(tc.body))
			got := applyOAuthAccessPolicy(req, applyNativePolicy(result))
			if got.Validate() != nil || (got.Failure.Backoff != nil) != tc.want || (got.Failure.Class == execution.ModelAccessDenied) != tc.want || string(got.UpstreamErrorBody()) != tc.body || got.Failure.HTTPStatus != tc.status {
				t.Fatal(got.Failure)
			}
		})
	}
}
