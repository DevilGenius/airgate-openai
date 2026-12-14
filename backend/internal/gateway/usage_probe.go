package gateway

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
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
	if result.problem != "" {
		return http.StatusOK, nil, jsonError(result.problem), nil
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
		if message := GetProbeError(a.ID); message != "" {
			resp.Errors = append(resp.Errors, accountUsageError{ID: a.ID, Message: message})
		}
		result := usageProbeResult{snapshot: GetCodexUsage(a.ID)}
		if result.snapshot == nil {
			result = g.probeUsage(ctx, a.ID, a.Credentials)
		}
		if result.problem != "" {
			resp.Errors = append(resp.Errors, accountUsageError{ID: a.ID, Message: result.problem})
			continue
		}
		info := result.info(now)
		if info.RateLimited || len(info.Windows) > 0 || info.Credits != nil {
			resp.Accounts[strconv.FormatInt(a.ID, 10)] = info
		}
	}
	return http.StatusOK, nil, jsonMarshal(resp), nil
}

// ProbeUsage retains the one-shot credential diagnostic for background reads.
func (g *OpenAIGateway) ProbeUsage(ctx context.Context, accountID int64, credentials map[string]string) *CodexUsageSnapshot {
	result := g.probeUsage(ctx, accountID, credentials)
	if strings.HasPrefix(result.problem, "HTTP 401:") || strings.HasPrefix(result.problem, "HTTP 403:") {
		StoreProbeError(accountID, result.problem)
	}
	return result.snapshot
}

func (g *OpenAIGateway) probeUsage(ctx context.Context, id int64, credentials map[string]string) usageProbeResult {
	account := &sdk.Account{ID: id, Credentials: credentials}
	var result usageProbeResult
	if isOpenAIOAuthCredentials(credentials) {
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
		if !result.rateLimited && result.problem == "" {
			result.problem = "探测失败：上游未返回用量数据"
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
		return usageProbeResult{problem: "探测请求构建失败"}
	}
	setAuthHeaders(req, account)
	resp, err := g.buildHTTPClient(account).Do(req)
	if err != nil {
		return usageProbeResult{problem: "探测请求失败"}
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
			g.logger.Warn("probe_oauth_build_request_failed", sdk.LogFieldAccountID, account.ID, sdk.LogFieldError, err)
			return usageProbeResult{problem: "探测请求构建失败"}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		auth, err := g.buildOpenAIAuthHeaders(ctx, account, recovered)
		if err != nil {
			g.logger.Warn("probe_oauth_auth_header_failed", sdk.LogFieldAccountID, account.ID, sdk.LogFieldError, err)
			return usageProbeResult{problem: "探测凭证不可用"}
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
			g.logger.Warn("probe_oauth_request_failed", sdk.LogFieldAccountID, account.ID, sdk.LogFieldError, err)
			return usageProbeResult{problem: "探测请求失败"}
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
		if resp.StatusCode != http.StatusTooManyRequests {
			g.logger.Warn("probe_oauth_non_2xx", sdk.LogFieldAccountID, account.ID, sdk.LogFieldStatus, resp.StatusCode, sdk.LogFieldReason, truncate(string(data), 200))
		}
		return usageProbeHTTPResponse(resp, data)
	}
}

func usageProbeHTTPResponse(resp *http.Response, body []byte) usageProbeResult {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return limitedUsageProbe(resp.Header, body, parseCodexUsageFromHeaders(resp.Header))
	case http.StatusUnauthorized, http.StatusForbidden:
		// Only credential errors require workspace membership diagnostics.
		return usageProbeResult{problem: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, body)}
	default:
		return usageProbeResult{problem: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
}

func limitedUsageProbe(headers http.Header, body []byte, snapshot *CodexUsageSnapshot) usageProbeResult {
	node, msg := openAIProblem(body)
	delay := max(openAIResetDelay(node), execution.HTTPFailure(http.StatusTooManyRequests, headers).Failure.RetryAfter)
	if delay <= 0 {
		delay = parseRetryDelay(msg)
	}
	return usageProbeResult{snapshot: snapshot, rateLimited: true, retryAfter: delay}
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
			return usageProbeResult{problem: "用量探测响应读取失败"}
		}
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if !gjson.ValidBytes(data) {
			return usageProbeResult{problem: "用量探测响应无效"}
		}
		event := gjson.GetBytes(data, "type").String()
		if event == "error" || event == "response.failed" || event == "response.incomplete" ||
			gjson.GetBytes(data, "error").Type != gjson.Null || gjson.GetBytes(data, "response.status").String() == "failed" {
			var failure *responsesFailureError
			if nativeDiagnosticStatus(0, data) == http.StatusTooManyRequests ||
				errors.As(parseResponsesFailureEvent(event, data), &failure) && failure.StatusCode == http.StatusTooManyRequests {
				return limitedUsageProbe(resp.Header, data, snapshot)
			}
			return usageProbeResult{problem: "上游用量探测失败"}
		}
		if next := parseCodexUsageFromSSEEvent(data); next != nil {
			mergeCodexUsageSnapshot(next, snapshot)
			snapshot = next
		}
	}
}
