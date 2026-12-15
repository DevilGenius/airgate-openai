package gateway

import (
	"net/http"
	"strings"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

func enforceOperationPolicies(req *providerRequest, reqPath string) (sdk.ForwardOutcome, bool) {
	if req == nil {
		return sdk.ForwardOutcome{}, false
	}
	switch {
	case isImagesGenerationsPath(reqPath):
		if !operationEnabled(req.Headers, "images.generate") {
			return operationDeniedOutcome("images_generate_disabled", "Image generation is not enabled for this group"), true
		}
		return sdk.ForwardOutcome{}, false
	case isImagesEditsPath(reqPath):
		if !operationEnabled(req.Headers, "images.edit") {
			return operationDeniedOutcome("images_edit_disabled", "Image generation is not enabled for this group"), true
		}
		return sdk.ForwardOutcome{}, false
	}
	return sdk.ForwardOutcome{}, false
}

func operationEnabled(headers http.Header, operation string) bool {
	if headers == nil || strings.TrimSpace(operation) == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(headers.Get("X-Airgate-Operation-"+canonicalOperationHeader(operation))), "true")
}

func canonicalOperationHeader(operation string) string {
	parts := strings.FieldsFunc(operation, func(r rune) bool {
		return r == '.' || r == '_' || r == '-'
	})
	for i, part := range parts {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		parts[i] = strings.ToUpper(part[:1]) + part[1:]
	}
	return strings.Join(parts, "-")
}

func isImagesGenerationsPath(reqPath string) bool {
	path := normalizeForwardedPath(reqPath)
	return path == "/v1/images/generations" || path == "/images/generations"
}

func isImagesEditsPath(reqPath string) bool {
	path := normalizeForwardedPath(reqPath)
	return path == "/v1/images/edits" || path == "/images/edits"
}

func normalizeForwardedPath(reqPath string) string {
	reqPath = strings.TrimSpace(strings.ToLower(reqPath))
	if reqPath == "" {
		return ""
	}
	if idx := strings.Index(reqPath, "?"); idx >= 0 {
		reqPath = reqPath[:idx]
	}
	if strings.HasSuffix(reqPath, "/") && len(reqPath) > 1 {
		reqPath = strings.TrimRight(reqPath, "/")
	}
	return reqPath
}

func operationDeniedOutcome(code, message string) sdk.ForwardOutcome {
	body := openAIErrorJSON("invalid_request_error", code, message)
	return sdk.ForwardOutcome{
		Kind: sdk.OutcomeClientError,
		Upstream: sdk.UpstreamResponse{
			StatusCode: http.StatusForbidden,
			Headers:    http.Header{"Content-Type": []string{"application/json"}},
			Body:       body,
		},
		Reason: message,
	}
}
