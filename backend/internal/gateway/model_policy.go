package gateway

import sdk "github.com/DevilGenius/airgate-sdk/sdkgo"

// The gateway declares operations and timeouts only. Core owns
// every model selection, including aliases, long-context and image routes.
func openAIDispatchDSL() sdk.DispatchDSL {
	identity := func(id, operation, path string, methods ...string) sdk.DispatchRule {
		return sdk.DispatchRule{
			ID: id, Operation: operation,
			When:       sdk.DispatchWhen{Methods: methods, Paths: []string{"/v1" + path, path}},
			Candidates: []sdk.DispatchCandidate{{Scheduling: "${model}", Wire: "${model}"}},
		}
	}
	image := func(id, operation, path string) sdk.DispatchRule {
		rule := identity(id, operation, path, "POST")
		rule.TimeoutProfile = "image"
		return rule
	}
	return sdk.DispatchDSL{Rules: []sdk.DispatchRule{
		image("images-generate", "images.generate", "/images/generations"),
		image("images-edit", "images.edit", "/images/edits"),
		identity("chat-completions", "chat.generate", "/chat/completions", "POST"),
		identity("responses-default", "chat.generate", "/responses", "POST", "WS"),
	}}
}
