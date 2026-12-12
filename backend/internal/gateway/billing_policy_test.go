package gateway

import (
	"testing"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

func TestObservedTierIsNotOverriddenByPluginSettings(t *testing.T) {
	for _, tier := range []string{"priority", "flex", "default", "future-tier"} {
		req := bpsRequest()
		req.Headers.Set("X-Airgate-Plugin-Openai-Basispoints-Standard-Key-Billing", "true")
		req.Headers.Set("X-Airgate-Plugin-Openai-Image-Price-1k", "0.08")
		usage := newTokenUsage("mapped", tier, 100, 50, 20, 10, 5, 0)
		setUsageMetadata(usage, "oauth_transport", "basispoints")
		setUsageImageSize(usage, "1024x1024")
		setUsageMetadataInt(usage, usageMetricImages, 2)
		observed := usageServiceTier(usage)
		out := applyForwardOutcomePolicies(nil, req, sdk.ForwardOutcome{Kind: sdk.OutcomeSuccess, Usage: usage})
		if usageServiceTier(out.Usage) != observed || out.Usage.Metadata["api_key.billing_policy"] != "" || out.Usage.Metadata["api_key.billing_service_tier"] != "" {
			t.Fatal(out.Usage)
		}
	}
}
