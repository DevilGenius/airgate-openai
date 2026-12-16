package gateway

import (
	"testing"
)

func TestSplitInputTokenBuckets(t *testing.T) {
	tests := []struct {
		name                               string
		raw, cached, created               int
		wantInput, wantCached, wantCreated int
	}{
		{name: "plain input", raw: 100, wantInput: 100},
		{name: "cache read only", raw: 100, cached: 20, wantInput: 80, wantCached: 20},
		{name: "cache write only", raw: 100, created: 30, wantInput: 70, wantCreated: 30},
		{name: "read and write", raw: 100, cached: 20, created: 30, wantInput: 50, wantCached: 20, wantCreated: 30},
		{name: "clamp invalid components", raw: 100, cached: 80, created: 50, wantCached: 80, wantCreated: 20},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input, cached, created := splitInputTokenBuckets(tt.raw, tt.cached, tt.created)
			if input != tt.wantInput || cached != tt.wantCached || created != tt.wantCreated {
				t.Fatalf("split = %d/%d/%d, want %d/%d/%d", input, cached, created, tt.wantInput, tt.wantCached, tt.wantCreated)
			}
			if input+cached+created != tt.raw {
				t.Fatalf("split total = %d, want raw input %d", input+cached+created, tt.raw)
			}
		})
	}
}
