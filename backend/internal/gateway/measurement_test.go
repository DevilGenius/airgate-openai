package gateway

import "testing"

func tokenCount(n int64) *int64 { return &n }

func TestNormalizeTokenObservation(t *testing.T) {
	m, err := NormalizeTokenObservation(TokenObservation{Input: tokenCount(100), Output: tokenCount(20), CacheRead: tokenCount(30), CacheWrite: tokenCount(10), Reasoning: tokenCount(5)})
	if err != nil {
		t.Fatal(err)
	}
	if !m.Complete || m.Items[0].Dimensions["input"] != "60" || m.Items[0].Dimensions["output"] != "20" || len(m.Items[0].Dimensions) != 4 {
		t.Fatalf("bad measurement: %+v", m)
	}
}

func TestUnknownAndContradictoryTokens(t *testing.T) {
	m, err := NormalizeTokenObservation(TokenObservation{Input: tokenCount(100), Output: tokenCount(0)})
	if err != nil || m.Complete {
		t.Fatalf("missing cache counters treated as zero: %+v %v", m, err)
	}
	_, err = NormalizeTokenObservation(TokenObservation{Input: tokenCount(10), CacheRead: tokenCount(9), CacheWrite: tokenCount(2)})
	if err == nil {
		t.Fatal("invalid cache totals silently clamped")
	}
}

func TestTokenObservationCacheTTL(t *testing.T) {
	ttl := int64(300)
	m, err := NormalizeTokenObservation(TokenObservation{CacheTTLSeconds: &ttl})
	if err != nil {
		t.Fatal(err)
	}
	ttl = 3600
	if m.CacheTTLSeconds == nil || *m.CacheTTLSeconds != 300 {
		t.Fatal("TTL not copied")
	}
	m, err = NormalizeTokenObservation(TokenObservation{})
	if err != nil || m.CacheTTLSeconds != nil {
		t.Fatal("omitted TTL must stay default")
	}
	zero := int64(0)
	if _, err := NormalizeTokenObservation(TokenObservation{CacheTTLSeconds: &zero}); err == nil {
		t.Fatal("zero TTL accepted")
	}
}
