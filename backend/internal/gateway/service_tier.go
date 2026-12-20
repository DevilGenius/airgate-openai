package gateway

// Billing is independent of upstream transport and downstream protocol.
// A supported actual response tier wins; only an absent/unsupported response
// tier falls back to the effective request tier. Fast is an alias for priority.
// Ordinary billing is represented by an empty Usage service_tier.
func resolveOpenAIUsageServiceTier(requestedTier, upstreamTier string) string {
	if actual := normalizeOpenAIWireServiceTier(upstreamTier); actual != "" {
		return normalizeOpenAIServiceTier(actual)
	}
	return normalizeOpenAIServiceTier(requestedTier)
}
