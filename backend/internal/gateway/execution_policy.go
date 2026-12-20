package gateway

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
)

// The provider owns error semantics. The host owns all counters, clocks,
// credential selection and replay decisions. Never copy provider text into a
// journaled message or turn an embedded status into a generation HTTP status.
func openAIProblem(body []byte) (gjson.Result, string) {
	root := gjson.ParseBytes(body)
	node := root.Get("response.error")
	if !node.IsObject() {
		node = root.Get("error")
	}
	if !node.IsObject() {
		if node.Type == gjson.String {
			return root, node.String()
		}
		node = root
	}
	msg := node.Get("message").String()
	if msg == "" {
		msg = node.Get("detail").String()
	}
	if !root.IsObject() && !strings.HasPrefix(strings.TrimSpace(string(body)), "<") {
		msg = string(body)
	}
	return node, msg
}

func nativeDiagnosticStatus(status int, body []byte) int {
	if status == 0 {
		status = int(gjson.GetBytes(body, "status").Int())
		if status == 0 {
			status = int(gjson.GetBytes(body, "status_code").Int())
		}
	}
	return status
}

func applyNativePolicy(result execution.Result) execution.Result {
	f := result.Failure
	body := result.UpstreamErrorBody()
	if len(body) == 0 || f.Scope == execution.ScopeEndpointParameter || f.Class == execution.ContextExceeded {
		return result
	}
	node, msg := openAIProblem(body)
	code, kind := node.Get("code").String(), node.Get("type").String()
	status := nativeDiagnosticStatus(f.HTTPStatus, body)
	inBand := f.HTTPStatus == 0
	usageLimit := code == "usage_limit_reached" || kind == "usage_limit_reached"
	rateLimit := code == "rate_limit_exceeded" || kind == "rate_limit_exceeded" || kind == "rate_limit_error"
	switch {
	case isExplicitTextHashRejectionCode(code) || isExplicitSafetyRejectedCode(code) || isEncryptedContentVerificationError(msg):
		f.Class = execution.InvalidRequest
	case (status == 402 || status == 403) && (isQuotaExhaustionCode(code) || isBalanceExhaustionText(msg)):
		f.Class = execution.QuotaExhausted
	case isOverloadedText(kind, code, msg):
		f.Class, f.Scope = execution.Transient, execution.ScopeModelFamily
	case status == 429 || ((status == 400 || status == 403 || inBand) && (usageLimit || rateLimit || isTemporaryRateLimitText(msg))):
		f.Class = execution.RateLimited
		if usageLimit {
			f.Scope = execution.ScopeAccount
		} else {
			f.Scope = execution.ScopeModelFamily
		}
		if f.RetryAfter == 0 {
			f.RetryAfter = openAIResetDelay(node)
			if f.RetryAfter == 0 {
				f.RetryAfter = parseRetryDelay(msg)
			}
		}
	case status == 402 && isDeactivatedWorkspaceText(code, kind, msg),
		(status == 400 || status == 401 || status == 403 || inBand) && isDisabledAccountText(code, kind, msg):
		f.Class, f.Scope = execution.AccountDisabled, execution.ScopeAccount
	case status == 400 || status == 404 || inBand && (kind == "invalid_request_error" || isModelUnavailable(code, msg)):
		if isModelUnavailable(code, msg) && (node.Get("param").String() == "" || node.Get("param").String() == "model") {
			f.Class = execution.Unsupported
		} else if inBand {
			f.Class = execution.InvalidRequest
		}
	}
	if f.Class != execution.RateLimited {
		f.RetryAfter = 0
	}
	return result
}

// A model rejecting a parameter does not mean that the model is unavailable.
func isModelUnavailable(code, msg string) bool {
	if isModelUnsupportedText(code) {
		return true
	}
	text := strings.ToLower(msg)
	return strings.Contains(text, "model") && (strings.Contains(text, "model is not supported") ||
		strings.Contains(text, "model not supported") || strings.Contains(text, "model not found") ||
		strings.Contains(text, "no such model") || strings.Contains(text, "does not exist") ||
		strings.Contains(text, "is not available") || strings.Contains(text, "unsupported model"))
}

func applyOAuthAccessPolicy(req execution.Request, result execution.Result) execution.Result {
	f := result.Failure
	if f == nil || (f.Class != execution.InvalidRequest && f.Class != execution.Unsupported) || f.Scope != "" ||
		!isOpenAIOAuthCredentials(req.Account.Credentials) || isOpenAIAgentIdentityCredentials(req.Account.Credentials) ||
		strings.TrimSpace(req.Account.Credentials["api_key"]) != "" {
		return result
	}
	body := result.UpstreamErrorBody()
	_, msg := openAIProblem(body)
	status := nativeDiagnosticStatus(f.HTTPStatus, body)
	text := strings.ToLower(msg)
	if (status == 0 || status == http.StatusBadRequest) && strings.Contains(text, "model") &&
		(strings.Contains(text, "not supported when using codex with a chatgpt account") ||
			status == http.StatusBadRequest && strings.Contains(text, "does not exist or you do not have access to it")) {
		f.Class, f.Scope = execution.ModelAccessDenied, execution.ScopeModelFamily
		f.Backoff = &execution.Backoff{StepsMS: []int64{
			time.Minute.Milliseconds(), (3 * time.Minute).Milliseconds(), (10 * time.Minute).Milliseconds(),
			(30 * time.Minute).Milliseconds(), (2 * time.Hour).Milliseconds(),
		}}
	}
	return result
}

func openAIResetDelay(node gjson.Result) time.Duration {
	if seconds := node.Get("resets_in_seconds").Int(); seconds > 0 {
		return time.Duration(min(seconds, int64(7*24*3600))) * time.Second
	}
	if ts := node.Get("resets_at").Int(); ts > 0 {
		return max(0, time.Until(time.Unix(ts, 0)))
	}
	return 0
}

// A rejected upgrade and a rejected generation both allow Core to request a
// single new OAuth permit. Never refresh an explicit account disablement or
// treat a generic permission error as an expired bearer.
func oauthBearerFailure(req execution.Request, credentials map[string]string, result execution.Result) execution.Result {
	f := result.Failure
	if f == nil || f.Class != execution.Authentication || req.RefreshCredentials || result.Usage != nil ||
		(result.Evidence != execution.NotSent && result.Evidence != execution.Rejected) ||
		strings.TrimSpace(credentials["refresh_token"]) == "" || credentials["access_token"] != req.Account.Credentials["access_token"] ||
		isOpenAIAgentIdentityCredentials(credentials) || credentials["api_key"] != "" {
		return result
	}
	node, msg := openAIProblem(result.UpstreamErrorBody())
	code, kind := node.Get("code").String(), node.Get("type").String()
	if isDisabledAccountText(code, kind, msg) || isDeactivatedWorkspaceText(code, kind, msg) {
		f.Class, f.Scope = execution.AccountDisabled, execution.ScopeAccount
		return result
	}
	if f.HTTPStatus == http.StatusUnauthorized || f.HTTPStatus == http.StatusForbidden && (code == "token_expired" || code == "invalid_token" || code == "access_token_expired") {
		f.Class, f.Scope = execution.RefreshRequired, execution.ScopeAccount
	}
	return result
}

var errNativeGeneration = errors.New("upstream generation failed")

func initialRejection(result execution.Result, data []byte, started bool) bool {
	return !started && result.Usage == nil && gjson.GetBytes(data, "type").String() == "error" &&
		!gjson.GetBytes(data, "usage").Exists() && !gjson.GetBytes(data, "response").Exists() &&
		!gjson.GetBytes(data, "output").Exists() && !gjson.GetBytes(data, "choices").Exists()
}

// A first-frame explicit rejection can prove that no work happened. An
// overload is a classified terminal result, not proof of non-execution.
func nativeEventFailure(result execution.Result, data []byte, started bool, phase execution.FailurePhase) (execution.Result, error) {
	result = applyNativePolicy(result.WithUpstreamError(data).WithFailurePhase(phase))
	if result.Failure.Class == execution.Transient && result.Failure.Scope == execution.ScopeModelFamily &&
		result.Usage == nil && result.Timing.FirstTokenMs == 0 {
		// Preserve PossiblyExecuted and let Core decide whether it can switch routes.
		return result, nil
	}
	if initialRejection(result, data, started) {
		node, _ := openAIProblem(data)
		kind, code := node.Get("type").String(), node.Get("code").String()
		if kind == "invalid_request_error" || kind == "usage_limit_reached" || code == "usage_limit_reached" || kind == "rate_limit_exceeded" || code == "rate_limit_exceeded" {
			result.Evidence = execution.Rejected
			return result, nil
		}
	}
	return result, errNativeGeneration
}
