package gateway

import (
	"bytes"
	"context"
	"net/http"
	"strconv"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

// One snapshot per attempt. Only explicit policy rejections populate caches;
// execution failures and context limits never affect later routing decisions.
func (g *OpenAIGateway) beginExecutionSafety(ctx context.Context, req execution.Request) (context.Context, execution.Request, bool) {
	var path string
	switch req.Interface {
	case imageGenerate:
		path = "/v1/images/generations"
	case imageEdit:
		path = "/v1/images/edits"
	default:
		paths := generation.HTTPPaths(req.Protocol)
		if len(paths) == 0 || req.Operation != "generate" || req.Transport != "http" {
			return ctx, req, false
		}
		path = paths[0]
	}
	id, err := strconv.ParseInt(req.Account.ID, 10, 64)
	if err != nil || id <= 0 {
		return ctx, req, false
	}
	input := *req.Input.Native
	local := &providerRequest{Account: &sdk.Account{ID: id, Type: req.Account.Type}, Model: req.Model, Body: input.Body, Headers: http.Header{"Content-Type": {"application/json"}}}
	hash, begin := g.runtimeHash.BeginRequest(ctx, local, http.MethodPost, path)
	if begin.Outcome != nil || hash.CheckImage(local, http.MethodPost, path) != nil {
		return ctx, req, true
	}
	if req.Protocol == "responses" && bytes.Contains(input.Body, []byte(`"encrypted_content"`)) {
		session := encryptedContentHashSessionFromContext(begin.Context)
		if session != disabledEncryptedContent {
			input.Body = sanitizeResponsesReasoningEncryptedContentKnownPresentWithState(input.Body, session)
			req.Input.Native = &input
		}
	}
	return begin.Context, req, false
}

func cacheNativeSafetyRejection(ctx context.Context, body []byte) {
	if !isExplicitSafetyRejectedPayload(body) {
		return
	}
	runtimeHashRequestFromContext(ctx).Finish(sdk.ForwardOutcome{Kind: sdk.OutcomeClientError, SafetyRejected: true, Upstream: sdk.UpstreamResponse{Body: body}}, nil)
}
