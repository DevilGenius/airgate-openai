package gateway

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestResolveOpenAISessionUsesPromptCacheKeyAsFallback(t *testing.T) {
	headers := http.Header{}
	resolution := resolveSessionFixture(headers, []byte(`{"prompt_cache_key":"pcache_123"}`), 101)
	if resolution.SessionKey != "pcache:pcache_123" {
		t.Fatalf("expected session key from prompt_cache_key, got %q", resolution.SessionKey)
	}
	if resolution.SessionID != "pcache_123" {
		t.Fatalf("expected session_id fallback from prompt_cache_key, got %q", resolution.SessionID)
	}
}

func TestResolveOpenAISessionMetadataUserIDJSONWithoutSessionFallsBackToHeader(t *testing.T) {
	headers := http.Header{}
	headers.Set("Session-Id", "header-session")
	body := []byte(`{"metadata":{"user_id":"{\"device_id\":\"device-a\"}"}}`)
	resolution := resolveSessionFixture(headers, body, 101)

	if resolution.SessionID != "header-session" {
		t.Fatalf("SessionID = %q, want header-session", resolution.SessionID)
	}
	if resolution.SessionSource != "header_session_id" {
		t.Fatalf("SessionSource = %q, want header_session_id", resolution.SessionSource)
	}
}

func TestResolveOpenAISessionMetadataUserIDJSONWithoutSessionFallsBackToPromptCache(t *testing.T) {
	body := []byte(`{"metadata":{"user_id":"{\"device_id\":\"device-a\"}"},"prompt_cache_key":"pcache-1"}`)
	resolution := resolveSessionFixture(http.Header{}, body, 101)

	if resolution.SessionKey != "pcache:pcache-1" {
		t.Fatalf("SessionKey = %q, want pcache:pcache-1", resolution.SessionKey)
	}
	if resolution.SessionID != "pcache-1" {
		t.Fatalf("SessionID = %q, want pcache-1", resolution.SessionID)
	}
	if resolution.SessionSource != "prompt_cache_key" {
		t.Fatalf("SessionSource = %q, want prompt_cache_key", resolution.SessionSource)
	}
}

func TestResolveOpenAISessionUsesHeaderSessionFallback(t *testing.T) {
	headers := http.Header{"Session-Id": []string{"header-session"}}
	resolution := resolveSessionFixture(headers, nil, 101)

	if resolution.SessionID != "header-session" {
		t.Fatalf("SessionID = %q, want header-session", resolution.SessionID)
	}
	if resolution.SessionSource != "header_session_id" {
		t.Fatalf("SessionSource = %q, want header_session_id", resolution.SessionSource)
	}
}

func TestResolveOpenAISessionUsesBodyConversationID(t *testing.T) {
	body := []byte(`{"conversation_id":"conv-123"}`)
	resolution := resolveSessionFixture(http.Header{}, body, 101)

	if resolution.SessionKey != "cid:conv-123" {
		t.Fatalf("SessionKey = %q, want cid:conv-123", resolution.SessionKey)
	}
	if resolution.SessionID != "conv-123" {
		t.Fatalf("SessionID = %q, want conv-123", resolution.SessionID)
	}
	if resolution.SessionSource != "body_conversation_id" {
		t.Fatalf("SessionSource = %q, want body_conversation_id", resolution.SessionSource)
	}
}

func TestUpstreamPromptCacheKeyKeepsMaxLengthKey(t *testing.T) {
	key := strings.Repeat("a", maxUpstreamPromptCacheKeyLength)
	if got := upstreamPromptCacheKey(key); got != key {
		t.Fatalf("upstreamPromptCacheKey changed max-length key: got %q", got)
	}
}

func TestUpstreamPromptCacheKeyHashesLongKey(t *testing.T) {
	key := strings.Repeat("a", maxUpstreamPromptCacheKeyLength+6)
	got := upstreamPromptCacheKey(key)
	sum := sha256.Sum256([]byte(key))
	want := fmt.Sprintf("%x", sum[:])
	if got != want {
		t.Fatalf("upstreamPromptCacheKey = %q, want %q", got, want)
	}
	if len(got) != maxUpstreamPromptCacheKeyLength {
		t.Fatalf("hashed prompt_cache_key length = %d, want %d", len(got), maxUpstreamPromptCacheKeyLength)
	}
}

func TestResolveOpenAISessionReadsStoredState(t *testing.T) {
	sessionStateStore.Delete("pcache:pcache_456")
	upsertSessionState(&openAISessionState{
		SessionKey:     "pcache:pcache_456",
		PromptCacheKey: "pcache_456",
		SessionID:      "pcache_456",
		AccountID:      202,
		LastResponseID: "resp_abc",
		LastTurnState:  "turn_state_xyz",
	})

	resolution := resolveSessionFixture(http.Header{}, []byte(`{"prompt_cache_key":"pcache_456"}`), 202)
	if resolution.PreviousRespID != "resp_abc" {
		t.Fatalf("expected previous response id from stored state, got %q", resolution.PreviousRespID)
	}
	if resolution.LastTurnState != "turn_state_xyz" {
		t.Fatalf("expected turn state from stored state, got %q", resolution.LastTurnState)
	}
}

func TestResolveOpenAISessionIgnoresStoredResponseFromDifferentAccount(t *testing.T) {
	sessionStateStore.Delete("pcache:pcache_account_mismatch")
	upsertSessionState(&openAISessionState{
		SessionKey:     "pcache:pcache_account_mismatch",
		PromptCacheKey: "pcache_account_mismatch",
		SessionID:      "pcache_account_mismatch",
		AccountID:      301,
		LastResponseID: "resp_wrong_account",
		LastTurnState:  "turn_state_wrong_account",
	})

	resolution := resolveSessionFixture(http.Header{}, []byte(`{"prompt_cache_key":"pcache_account_mismatch"}`), 302)
	if resolution.PreviousRespID != "" {
		t.Fatalf("expected previous response id to be ignored across accounts, got %q", resolution.PreviousRespID)
	}
	if resolution.LastTurnState != "" {
		t.Fatalf("expected turn state to be ignored across accounts, got %q", resolution.LastTurnState)
	}
	if !resolution.FromStoredState {
		t.Fatalf("expected stored state to still be detected")
	}
}

func TestUpdateSessionStateFromRequestClearsContinuationStateOnAccountChange(t *testing.T) {
	sessionStateStore.Delete("pcache:pcache_account_change")
	upsertSessionState(&openAISessionState{
		SessionKey:     "pcache:pcache_account_change",
		PromptCacheKey: "pcache_account_change",
		SessionID:      "pcache_account_change",
		AccountID:      401,
		LastResponseID: "resp_old",
		LastTurnState:  "turn_state_old",
	})

	resolution := resolveSessionFixture(http.Header{}, []byte(`{"prompt_cache_key":"pcache_account_change"}`), 402)
	updateSessionStateFromRequest(resolution, 402)

	state := getSessionState("pcache:pcache_account_change")
	if state == nil {
		t.Fatalf("expected stored state")
	}
	if state.AccountID != 402 {
		t.Fatalf("AccountID = %d, want 402", state.AccountID)
	}
	if state.LastResponseID != "" {
		t.Fatalf("expected LastResponseID to be cleared, got %q", state.LastResponseID)
	}
	if state.LastTurnState != "" {
		t.Fatalf("expected LastTurnState to be cleared, got %q", state.LastTurnState)
	}
}
