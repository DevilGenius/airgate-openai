package gateway

import "testing"

func TestModelPolicyDSLDeclaresAliasesAndFallbacks(t *testing.T) {
	t.Setenv(longContextModelEnv, "gpt-long-configured")
	rules := openAIDispatchDSL().Rules
	found := map[string]bool{}
	for _, rule := range rules {
		found[rule.ID] = true
		switch rule.ID {
		case "images-generate-sunburst", "images-edit-sunburst":
			if len(rule.When.Models) != 1 || rule.When.Models[0] != "gpt-image-2.5" || len(rule.Candidates) != 1 || rule.Candidates[0].Wire != "gpt-image-2.5-sunburst" || rule.Gate.RequiredOperation == "" || rule.TimeoutProfile != "image" {
				t.Fatalf("incomplete image alias decision: %+v", rule)
			}
		case "responses-default", "chat-completions":
			if rule.Candidates[0].Wire != "${model}" || rule.ContextWindowFallback != "gpt-long-configured" {
				t.Fatalf("invalid identity/fallback: %+v", rule)
			}
		}
		if rule.Operation == "messages.generate" {
			t.Fatalf("unexpected foreign dispatch rule: %+v", rule)
		}
	}
	for _, id := range []string{"images-generate-sunburst", "images-edit-sunburst", "responses-default", "chat-completions"} {
		if !found[id] {
			t.Fatalf("missing rule %s", id)
		}
	}
}
