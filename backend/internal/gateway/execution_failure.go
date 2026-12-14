package gateway

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

// Native execution reports a provider rejection, never a fallback model. Unlike
// the legacy display classifier, generic 413s and token-limit text are not
// evidence that the model's input window was exceeded.
func nativeContextRejected(data []byte) bool {
	type rejection struct {
		Code    string           `json:"code"`
		Type    string           `json:"type"`
		Status  string           `json:"status"`
		Usage   jsontext.Value   `json:"usage"`
		Output  []jsontext.Value `json:"output"`
		Choices []jsontext.Value `json:"choices"`
		Error   struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	var event struct {
		rejection
		Response *rejection `json:"response"`
	}
	if json.Unmarshal(data, &event) != nil {
		return false
	}
	for _, part := range []*rejection{&event.rejection, event.Response} {
		if part == nil {
			continue
		}
		if part.Status != "" && part.Status != "failed" || len(part.Output) != 0 || len(part.Choices) != 0 || len(part.Usage) != 0 && string(part.Usage) != "null" {
			return false
		}
	}
	problem := event.Error
	switch event.Type {
	case "response.failed":
		if event.Response == nil {
			return false
		}
		problem = event.Response.Error
	case "error":
		if problem.Code == "" {
			problem.Code = event.Code
		}
	case "", "response":
	default:
		return false
	}
	if problem.Type != "" && problem.Type != "invalid_request_error" {
		return false
	}
	return explicitContextCode(problem.Code)
}

func explicitContextCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "context_length_exceeded", "context_window_exceeded", "context_too_large", "context_exceeded", "input_too_long":
		return true
	}
	return false
}

func contextRejection(timing execution.Timing) execution.Result {
	result := executionFailure(execution.Rejected, execution.ContextExceeded, contextTooLargeMessage)
	result.Timing = timing
	return result
}

// Read the error body once for both API key and OAuth requests. Never retain
// provider text in the journal or turn an ambiguous 5xx into a retryable rejection.
func nativeHTTPFailure(response *http.Response, iface protocol.ID, oauthLimit bool) execution.Result {
	return classifyNativeHTTPFailure(response, iface, oauthLimit, execution.ReadHTTPFailure(response))
}

func classifyNativeHTTPFailure(response *http.Response, iface protocol.ID, oauthLimit bool, result execution.Result) execution.Result {
	body := result.UpstreamErrorBody()
	if response.Request != nil && response.StatusCode >= 400 && response.StatusCode < 500 {
		cacheNativeSafetyRejection(response.Request.Context(), body)
	}
	// A generation HTTP error may contain the same metered failure envelope
	// as a stream. Even malformed counters contradict a safe rejection.
	if result.Evidence != execution.NotSent && (iface == "responses" || iface == "chat" || iface == "images") {
		var envelope usageEnvelope
		if json.Unmarshal(body, &envelope) == nil && (envelope.hasUsage() || envelope.Response != nil && envelope.Response.hasUsage()) {
			result.Evidence = execution.PossiblyExecuted
			// An Images permit cannot report the driver's token scheme. Usage
			// still contradicts a safe rejection even without a delivered image.
			if iface == "images" {
				return applyNativePolicy(result)
			}
			var meter apiMeter
			if err := meter.updateUsage(&result, envelope, iface); err != nil {
				result.Failure.Message = "invalid upstream failure measurement"
			}
			return applyNativePolicy(result)
		}
	}
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		if iface != "chat" && iface != "responses" {
			return result
		}
		if nativeContextRejected(body) {
			result.Failure.Class = execution.ContextExceeded
			result.Failure.Message = contextTooLargeMessage
		} else if oauthLimit && response.StatusCode == http.StatusBadRequest {
			var rejection struct {
				Error oauthParameterError `json:"error"`
			}
			if json.Unmarshal(body, &rejection) == nil && rejection.Error.unsupportedLimit() {
				result = unsupportedOAuthLimit().WithUpstreamError(body)
				result.Failure.HTTPStatus = response.StatusCode
			}
		}
	}
	return applyNativePolicy(result)
}
