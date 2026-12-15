package gateway

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

const oauthUsageProbeModel = "gpt-5.6-luna"

type usageProbeRequest struct {
	ID          int64             `json:"id"`
	Credentials map[string]string `json:"credentials"`
}

// Manual probes always use the current response, never the snapshot or error
// left by a previous request. Batch reads only probe missing snapshots.
func (g *OpenAIGateway) handleUsageProbe(ctx context.Context, body []byte) (int, http.Header, []byte, error) {
	var req usageProbeRequest
	if err := json.Unmarshal(body, &req); err != nil || req.ID == 0 {
		return http.StatusBadRequest, nil, jsonError("invalid request body"), nil
	}
	result := g.probeUsage(ctx, req.ID, req.Credentials)
	if result.failure != nil {
		if !result.rateLimited {
			return result.failure.Response(http.StatusOK)
		}
		return http.StatusOK, nil, jsonMarshal(struct {
			accountUsageInfo
			Failure *execution.MaintenanceFailure `json:"failure"`
		}{result.info(time.Now()), result.failure}), nil
	}
	return http.StatusOK, nil, jsonMarshal(result.info(time.Now())), nil
}

func (g *OpenAIGateway) handleUsageAccounts(ctx context.Context, body []byte) (int, http.Header, []byte, error) {
	var accounts []usageProbeRequest
	if err := json.Unmarshal(body, &accounts); err != nil {
		return http.StatusBadRequest, nil, jsonError("invalid request body"), nil
	}
	resp := accountUsageAccountsResponse{Accounts: make(map[string]accountUsageInfo, len(accounts))}
	now := time.Now()
	for _, a := range accounts {
		result := usageProbeResult{snapshot: GetCodexUsage(a.ID)}
		if result.snapshot == nil {
			result = g.probeUsage(ctx, a.ID, a.Credentials)
		}
		if result.failure != nil {
			resp.Errors = append(resp.Errors, accountUsageError{ID: a.ID, Failure: result.failure})
			if !result.rateLimited {
				continue
			}
		}
		info := result.info(now)
		if info.RateLimited || len(info.Windows) > 0 || info.Credits != nil {
			resp.Accounts[strconv.FormatInt(a.ID, 10)] = info
		}
	}
	return http.StatusOK, nil, jsonMarshal(resp), nil
}

// A development probe must not inject stale credential failures into the next batch.
func (g *OpenAIGateway) ProbeUsage(ctx context.Context, accountID int64, credentials map[string]string) *CodexUsageSnapshot {
	return g.probeUsage(ctx, accountID, credentials).snapshot
}

func (g *OpenAIGateway) probeUsage(ctx context.Context, id int64, credentials map[string]string) usageProbeResult {
	account := &sdk.Account{ID: id, Credentials: credentials}
	var result usageProbeResult
	oauth := isOpenAIOAuthCredentials(credentials)
	if oauth {
		account.ProxyURL = credentials["proxy_url"]
		result = g.probeOAuthUsage(ctx, account)
	} else {
		result = g.probeAPIKeyUsage(ctx, account)
	}
	// A limit name alone produces display placeholders, not fresh usage.
	if result.snapshot.hasUsageObservation() {
		StoreCodexUsage(id, result.snapshot)
	} else {
		result.snapshot = nil
		if !result.rateLimited && result.failure == nil {
			result.failure = execution.MaintenanceLocal(execution.MaintenanceNoUsage)
		}
	}
	if oauth && result.failure != nil {
		m := result.failure
		m.Model = oauthUsageProbeModel
		if m.Failure.Class == execution.InvalidRequest || m.Failure.Class == execution.Unsupported {
			r := execution.Result{Status: execution.Failed, Failure: &m.Failure}
			r = applyOAuthAccessPolicy(execution.Request{Account: execution.Account{Credentials: credentials}}, r.WithUpstreamError(m.Diagnostic))
			m.Failure = *r.Failure
		}
	}
	return result
}

func (s *CodexUsageSnapshot) hasUsageObservation() bool {
	return s != nil && (s.CreditsHasCredits || hasCodexPrimaryWindowData(s) || hasCodexSecondaryWindowData(s) || s.hasModelWindows())
}

func (g *OpenAIGateway) probeAPIKeyUsage(ctx context.Context, account *sdk.Account) usageProbeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildAPIKeyURL(account, "/v1/models"), nil)
	if err != nil {
		return usageProbeResult{failure: execution.MaintenanceFromError(err)}
	}
	setAuthHeaders(req, account)
	resp, err := g.buildHTTPClient(account).Do(req)
	if err != nil {
		return usageProbeResult{failure: execution.MaintenanceFromError(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return usageProbeResult{snapshot: parseCodexUsageFromHeaders(resp.Header)}
	}
	body, _ := readLimitedErrorBody(resp.Body)
	return usageProbeHTTPResponse(resp, body)
}

func buildOAuthUsageProbeBody() []byte {
	return []byte(`{"model":"` + oauthUsageProbeModel + `","instructions":"reply ok","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"store":false,"stream":true}`)
}

func (g *OpenAIGateway) probeOAuthUsage(ctx context.Context, account *sdk.Account) usageProbeResult {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ids := g.resolveCodexFingerprintIDs(account, nil)
	body := applyCodexFingerprintBody(buildOAuthUsageProbeBody(), ids)
	client := g.buildHTTPClient(account)
	for recovered := false; ; {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ChatGPTSSEURL, bytes.NewReader(body))
		if err != nil {
			return usageProbeResult{failure: execution.MaintenanceFromError(err)}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		auth, err := g.buildOpenAIAuthHeaders(ctx, account, recovered)
		if err != nil {
			return usageProbeResult{failure: execution.MaintenanceFromError(err)}
		}
		for key, values := range auth {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
		if aid := account.Credentials["chatgpt_account_id"]; aid != "" {
			req.Header.Set("ChatGPT-Account-ID", aid)
		}
		applyCodexFingerprintHeaders(req.Header, ids)
		resp, err := client.Do(req)
		if err != nil {
			return usageProbeResult{failure: execution.MaintenanceFromError(err)}
		}
		if resp.StatusCode == http.StatusOK {
			result := readUsageProbe(resp)
			_ = resp.Body.Close()
			return result
		}
		data, _ := readLimitedErrorBody(resp.Body)
		_ = resp.Body.Close()
		if isOpenAIAgentIdentityAccount(account) && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, data) {
			g.invalidateAgentIdentityTask(account, req.Header)
			recovered = true
			continue
		}
		return usageProbeHTTPResponse(resp, data)
	}
}

func usageProbeHTTPResponse(resp *http.Response, body []byte) usageProbeResult {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return limitedUsageProbe(resp.StatusCode, resp.Header, body, parseCodexUsageFromHeaders(resp.Header))
	default:
		result := applyNativePolicy(execution.HTTPFailure(resp.StatusCode, resp.Header).WithUpstreamError(body))
		return usageProbeResult{failure: execution.MaintenanceFromResult(result)}
	}
}

func limitedUsageProbe(status int, headers http.Header, body []byte, snapshot *CodexUsageSnapshot) usageProbeResult {
	node, msg := openAIProblem(body)
	delay := max(openAIResetDelay(node), execution.HTTPFailure(http.StatusTooManyRequests, headers).Failure.RetryAfter)
	if delay <= 0 {
		delay = parseRetryDelay(msg)
	}
	f := execution.Failure{Class: execution.RateLimited, Scope: execution.ScopeAccount, HTTPStatus: status, RetryAfter: delay}
	result := execution.Result{Status: execution.Failed, Failure: &f}
	return usageProbeResult{snapshot: snapshot, rateLimited: true, retryAfter: delay, failure: execution.MaintenanceFromResult(result.WithUpstreamError(body))}
}

// Headers and frames are provisional until this response has been classified.
func readUsageProbe(resp *http.Response) usageProbeResult {
	snapshot := parseCodexUsageFromHeaders(resp.Header)
	reader := generation.NewSSEReader(resp.Body)
	for {
		_, data, err := reader.Read()
		if err == io.EOF {
			return usageProbeResult{snapshot: snapshot}
		}
		if err != nil {
			return usageProbeResult{failure: execution.MaintenanceFromError(err)}
		}
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if !gjson.ValidBytes(data) {
			return usageProbeResult{failure: execution.MaintenanceLocal(execution.MaintenanceInvalidResponse)}
		}
		event := gjson.GetBytes(data, "type").String()
		if event == "error" || event == "response.failed" || event == "response.incomplete" ||
			gjson.GetBytes(data, "error").Type != gjson.Null || gjson.GetBytes(data, "response.status").String() == "failed" {
			var failure *responsesFailureError
			if nativeDiagnosticStatus(0, data) == http.StatusTooManyRequests ||
				errors.As(parseResponsesFailureEvent(event, data), &failure) && failure.StatusCode == http.StatusTooManyRequests {
				return limitedUsageProbe(0, resp.Header, data, snapshot)
			}
			result := applyNativePolicy(execution.Result{}.WithUpstreamError(data))
			return usageProbeResult{failure: execution.MaintenanceFromResult(result)}
		}
		if next := parseCodexUsageFromSSEEvent(data); next != nil {
			mergeCodexUsageSnapshot(next, snapshot)
			snapshot = next
		}
	}
}
