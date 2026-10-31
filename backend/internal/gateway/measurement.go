package gateway

import (
	"fmt"
	"strconv"

	"github.com/DevilGenius/airgate-sdk/metering"
)

// TokenObservation is populated by protocol decoders, not the old Usage cost
// helpers. Nil means unknown; decoders may supply zero only when the protocol
// establishes it. Input/output totals include their cached/reasoning subsets.
type TokenObservation struct {
	CacheTTLSeconds *int64
	Input           *int64
	Output          *int64
	CacheRead       *int64
	CacheWrite      *int64
	Reasoning       *int64
	ServiceTier     string
}

// NormalizeTokenObservation performs no model lookup, pricing or clamping of
// contradictory measurements. Image/audio meters must use their own scheme.
func NormalizeTokenObservation(raw TokenObservation) (metering.Measurement, error) {
	m := metering.Measurement{Scheme: metering.TokensV1, Version: 1,
		Items: []metering.Item{{Dimensions: make(map[string]string), Attributes: make(map[string]string)}}}
	if raw.CacheTTLSeconds != nil {
		ttl := *raw.CacheTTLSeconds
		m.CacheTTLSeconds = &ttl
	}
	if err := m.ValidateCacheTTL(); err != nil {
		return m, err
	}
	if raw.ServiceTier != "" {
		m.Items[0].Attributes["service_tier"] = raw.ServiceTier
	}
	for _, value := range []*int64{raw.Input, raw.Output, raw.CacheRead, raw.CacheWrite, raw.Reasoning} {
		if value != nil && *value < 0 {
			return m, fmt.Errorf("negative token observation")
		}
	}
	if raw.Output != nil {
		m.Items[0].Dimensions["output"] = strconv.FormatInt(*raw.Output, 10)
		if raw.Reasoning != nil && *raw.Reasoning > *raw.Output {
			return m, fmt.Errorf("reasoning exceeds output")
		}
	}
	if raw.Reasoning != nil {
		m.Items[0].Attributes["reasoning_tokens"] = strconv.FormatInt(*raw.Reasoning, 10)
	}
	if raw.CacheRead != nil {
		m.Items[0].Dimensions["cache_read"] = strconv.FormatInt(*raw.CacheRead, 10)
	}
	if raw.CacheWrite != nil {
		m.Items[0].Dimensions["cache_write"] = strconv.FormatInt(*raw.CacheWrite, 10)
	}
	if raw.Input != nil && raw.CacheRead != nil && raw.CacheWrite != nil {
		// Subtraction avoids overflow from adding two untrusted int64 counts.
		if *raw.CacheRead > *raw.Input || *raw.CacheWrite > *raw.Input-*raw.CacheRead {
			return m, fmt.Errorf("cache buckets exceed input")
		}
		m.Items[0].Dimensions["input"] = strconv.FormatInt(*raw.Input-*raw.CacheRead-*raw.CacheWrite, 10)
	}
	m.Complete = len(m.Items[0].Dimensions) == len(metering.TokenDimensions())
	return m, nil
}
