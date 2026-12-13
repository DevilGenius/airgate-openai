package gateway

import "testing"

func TestObservedTierIsPreservedInUsageMetadata(t *testing.T) {
	for tier, want := range map[string]string{"priority": "priority", "flex": "flex", "default": "", "future-tier": ""} {
		usage := newTokenUsage("mapped", tier, 100, 50, 20, 10, 5, 0)
		setUsageMetadata(usage, "oauth_transport", "basispoints")
		setUsageImageSize(usage, "1024x1024")
		setUsageMetadataInt(usage, usageMetricImages, 2)
		if usageServiceTier(usage) != want || usage.Metadata["api_key.billing_policy"] != "" || usage.Metadata["api_key.billing_service_tier"] != "" {
			t.Fatal(usage)
		}
	}
}
