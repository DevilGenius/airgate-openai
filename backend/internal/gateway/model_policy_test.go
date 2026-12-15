package gateway

import "testing"

func TestDispatchOnlyDescribesOperations(t *testing.T) {
	rules := BuildPluginInfo().DispatchDSL.Rules
	if len(rules) != 4 {
		t.Fatal("unexpected dispatch rules", rules)
	}
	operations := map[string]string{
		"images-generate": "images.generate", "images-edit": "images.edit",
		"responses-default": "chat.generate", "chat-completions": "chat.generate",
	}
	for _, rule := range rules {
		if operation, ok := operations[rule.ID]; !ok || operation != rule.Operation {
			t.Fatalf("unexpected operation: %+v", rule)
		}
		delete(operations, rule.ID)
		if len(rule.When.Models) != 0 || len(rule.Candidates) != 1 ||
			rule.Candidates[0].Scheduling != "${model}" || rule.Candidates[0].Wire != "${model}" {
			t.Fatalf("gateway selected a model: %+v", rule)
		}
		if rule.Gate.RequiredOperation != "" {
			t.Fatalf("endpoint requires group permission: %+v", rule)
		}
		if rule.Operation != "chat.generate" && rule.TimeoutProfile != "image" {
			t.Fatalf("missing image timeout: %+v", rule)
		}
	}
}
