package gateway

import sdk "github.com/DevilGenius/airgate-sdk/sdkgo"

// The gateway declares operations, access gates and timeouts only. Core owns
// every model selection, including aliases, long-context and image routes.
func openAIDispatchDSL() sdk.DispatchDSL {
	identity := func(id, operation, path string, methods ...string) sdk.DispatchRule {
		return sdk.DispatchRule{
			ID: id, Operation: operation,
			When:       sdk.DispatchWhen{Methods: methods, Paths: []string{"/v1" + path, path}},
			Candidates: []sdk.DispatchCandidate{{Scheduling: "${model}", Wire: "${model}"}},
		}
	}
	image := func(id, operation, path, code, message string) sdk.DispatchRule {
		rule := identity(id, operation, path, "POST")
		rule.TimeoutProfile = "image"
		rule.Gate = sdk.DispatchGate{RequiredOperation: operation, Status: 403, ErrorType: "invalid_request_error", Code: code, Message: message}
		return rule
	}
	return sdk.DispatchDSL{Rules: []sdk.DispatchRule{
		image("images-generate", "images.generate", "/images/generations", "images_generate_disabled", "Image generation is not enabled for this group"),
		image("images-edit", "images.edit", "/images/edits", "images_edit_disabled", "Image editing is not enabled for this group"),
		identity("chat-completions", "chat.generate", "/chat/completions", "POST"),
		identity("responses-default", "chat.generate", "/responses", "POST", "WS"),
	}}
}
