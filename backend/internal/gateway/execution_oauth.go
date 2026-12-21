package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

var nativeOAuthLocks [128]sync.Mutex

func (g *OpenAIGateway) nativeOAuthCredentials(ctx context.Context, req execution.Request) (map[string]string, error) {
	id, err := strconv.ParseInt(req.Account.ID, 10, 64)
	if err != nil || id <= 0 {
		return nil, errors.New("invalid account identity")
	}
	lock := &nativeOAuthLocks[id%int64(len(nativeOAuthLocks))]
	lock.Lock()
	defer lock.Unlock()
	credentials := maps.Clone(req.Account.Credentials)
	expiry := credentials["access_token_expires_at"]
	// Subscription/session expiry is not access-token expiry. JWT exp is used
	// only to schedule refresh, never as proof of authorization.
	if parts := strings.Split(credentials["access_token"], "."); len(parts) == 3 {
		if raw, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Exp int64 `json:"exp"`
			}
			if json.Unmarshal(raw, &claims) == nil && claims.Exp > 0 {
				expiry = time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339)
			}
		}
	}
	refresh := req.RefreshCredentials
	if !refresh && expiry != "" {
		expires, err := time.Parse(time.RFC3339, expiry)
		if err != nil {
			return nil, errors.New("invalid token expiry")
		}
		refresh = time.Until(expires) < 3*time.Minute
	}
	if refresh {
		if strings.TrimSpace(credentials["refresh_token"]) == "" {
			return nil, errors.New("expired OAuth credentials")
		}
		tokens, err := g.refreshTokens(ctx, credentials["refresh_token"], req.Account.ProxyURL, credentials["client_id"])
		if err != nil {
			return nil, err
		}
		if tokens.AccessToken == "" || tokens.ExpiresIn <= 0 {
			return nil, errors.New("invalid refreshed credentials")
		}
		credentials["access_token"] = tokens.AccessToken
		if tokens.RefreshToken != "" {
			credentials["refresh_token"] = tokens.RefreshToken
		}
		credentials["access_token_expires_at"] = time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
		if err := sdk.PersistCredentials(ctx, g.ctx, id, req.Account.Credentials, credentials); err != nil {
			return nil, err
		}
	}
	if credentials["access_token"] == "" {
		return nil, errors.New("missing OAuth access token")
	}
	return credentials, nil
}

// Images and Responses share a single upstream Responses send. Only the
// request/terminal projection differs; neither path can replay a generation.
type nativeOAuthTurn struct {
	headers       http.Header
	session       openAISessionResolution
	image         *imageMeter
	requestedTier string
}

func (g *OpenAIGateway) executeOAuthNative(ctx context.Context, req execution.Request, sink execution.Sink, body map[string]jsontext.Value, stream bool, id int64) (execution.Result, error) {
	image := req.Protocol == "images"
	upstream, err := nativeOAuthEndpoint(req.Account.Credentials["base_url"])
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
	}
	base := upstream.String()
	clientHeaders := nativeProtocolHeaders(req.Input.Native.Headers)
	turn := nativeOAuthTurn{headers: make(http.Header)}
	if image {
		turn.image = new(imageMeter)
		msg, _, err := turn.image.encode(ctx, req, body)
		if err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
		}
		body = nil // never merge Images parameters into the Responses envelope
		if err := json.Unmarshal(msg, &body); err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid image tool request"), nil
		}
	} else {
		if err := normalizeNativeOAuthBody(body, base); err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
		}
		// Only Core can supply the authenticated scope. Do not share stored
		// response IDs across principals, credentials or custom endpoints.
		if scope := req.Input.Native.Headers["x-airgate-session-scope"]; scope != "" {
			sessionScope := scope + "\x00" + req.Account.ID + "\x00" + base
			turn.session = resolveOpenAISessionWithScope(clientHeaders, req.Input.Native.Body, id, sessionScope)
			if turn.session.StateError != nil {
				return executionFailure(execution.NotSent, execution.Transient, "OAuth session unavailable").WithFailurePhase(execution.PhaseSession), nil
			}
			if turn.session.SessionKey == "" {
				if fallbackKey := deriveNativeConversationCacheKey(body); fallbackKey != "" {
					turn.session = resolveOpenAISessionWithScope(clientHeaders, []byte(`{"prompt_cache_key":`+strconv.Quote(fallbackKey)+`}`), id, sessionScope)
					if turn.session.StateError != nil {
						return executionFailure(execution.NotSent, execution.Transient, "OAuth session unavailable").WithFailurePhase(execution.PhaseSession), nil
					}
				}
			}
		}
		// Core only knows a digest of the last delivered anchor. Never silently
		// drop orphan outputs or attach them to a stale branch on another node.
		if expected := req.Input.Native.Headers["x-airgate-expected-anchor"]; expected == "none" {
			if strings.TrimSpace(gjson.ParseBytes(body["previous_response_id"]).String()) == "" {
				turn.session.PreviousRespID = ""
			}
		} else if expected != "" {
			prior := turn.session.PreviousRespID
			sum := sha256.Sum256([]byte(prior))
			if prior == "" || hex.EncodeToString(sum[:]) != expected || strings.TrimSpace(gjson.ParseBytes(body["previous_response_id"]).String()) != "" {
				return executionFailure(execution.NotSent, execution.InvalidRequest, "continuation state unavailable; provide previous_response_id or complete history"), nil
			}
			body["previous_response_id"], _ = json.Marshal(prior)
		}
		if err := prepareNativeResponses(body, clientHeaders, turn.session, base == ChatGPTWSURL || base == ChatGPTSSEURL); err != nil {
			return executionFailure(execution.NotSent, execution.InvalidRequest, err.Error()), nil
		}
		turn.requestedTier = gjson.ParseBytes(body["service_tier"]).String()
		body["model"], _ = json.Marshal(req.Model)
		if _, ok := body["instructions"]; !ok {
			body["instructions"] = jsontext.Value(`""`)
		}
		passResponsesProtocolHeaders(clientHeaders, turn.headers)
		if beta := clientHeaders.Get(codexBetaFeaturesHeader); beta != "" {
			turn.headers.Set(codexBetaFeaturesHeader, beta)
		}
	}
	// An explicit anchor rejection invalidates only the entry used for this
	// turn. It neither permits a second send nor clears a concurrent success.
	if turn.session.PreviousRespID != "" && gjson.ParseBytes(body["previous_response_id"]).String() != turn.session.PreviousRespID {
		turn.session.PreviousRespID = ""
	}
	credentials, err := g.nativeOAuthCredentials(ctx, req)
	if err != nil {
		return execution.OAuthFailure("OAuth credentials unavailable", err), nil
	}
	ensureRemoteCompactionV2Header(turn.headers)
	turn.headers.Set("originator", resolveCodexOriginator(clientHeaders.Get("originator")))
	if session := turn.session; session.SessionKey != "" {
		updateSessionStateFromRequest(session, id)
		wireSessionID := session.wireValue("session_id", session.SessionID)
		if session.PromptCacheKey != "" && session.SessionID == session.PromptCacheKey {
			wireSessionID = upstreamPromptCacheKey(session.wireValue("prompt_cache_key", session.PromptCacheKey))
		}
		if wireSessionID != "" {
			turn.headers.Set("session_id", wireSessionID)
			turn.headers.Set("session-id", wireSessionID)
			turn.headers.Set("thread-id", wireSessionID)
		}
		if session.ConversationID != "" {
			turn.headers.Set("conversation_id", session.wireValue("conversation_id", session.ConversationID))
		}
		if session.LastTurnState != "" {
			turn.headers.Set("x-codex-turn-state", session.LastTurnState)
		}
	}
	fingerprintHeaders := clientHeaders
	if extractCodexClientSessionID(fingerprintHeaders) == "" && turn.session.SessionID != "" {
		fingerprintHeaders = clientHeaders.Clone()
		fingerprintHeaders.Set("session-id", turn.session.SessionID)
	}
	if ids := g.resolveCodexFingerprintIDs(&sdk.Account{ID: id, Credentials: credentials}, fingerprintHeaders); ids != nil {
		metadata := make(map[string]any)
		if raw := body["client_metadata"]; raw != nil {
			if json.Unmarshal(raw, &metadata, protocol.PreserveNumbers()) != nil || metadata == nil {
				return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid client_metadata"), nil
			}
		}
		applyCodexFingerprintMetadata(metadata, ids)
		body["client_metadata"], _ = json.Marshal(metadata, json.Deterministic(true))
		if value := clientHeaders.Get("x-codex-turn-metadata"); value != "" {
			turn.headers.Set("x-codex-turn-metadata", value)
		}
		applyCodexFingerprintHeaders(turn.headers, ids)
	}
	if upstream.Scheme == "https" || upstream.Scheme == "http" {
		return g.executeOAuthSSE(ctx, req, sink, stream, credentials, base, body, turn)
	}
	body["type"] = jsontext.Value(`"response.create"`)
	delete(body, "stream")
	message, err := json.Marshal(body, json.Deterministic(true))
	if err != nil || len(message) > generation.MaxMediaBody {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid or oversized OAuth request"), nil
	}
	start := time.Now()
	conn, response, err := openWebSocket(ctx, WSConfig{URL: base, Token: credentials["access_token"], AccountID: credentials["chatgpt_account_id"], ProxyURL: req.Account.ProxyURL, Headers: turn.headers})
	if err != nil {
		if response != nil {
			if response.Body != nil {
				defer func() { _ = response.Body.Close() }()
			}
			if response.StatusCode >= 400 {
				failure := execution.ReadHTTPFailure(response)
				failure.Evidence = execution.NotSent // no response.create frame sent
				failure.Failure.Phase = execution.PhaseHandshake
				failure = classifyNativeHTTPFailure(response, req.Protocol, false, failure)
				if response.StatusCode == http.StatusPaymentRequired && failure.Failure.Class == execution.InvalidRequest {
					failure.Failure.Class, failure.Failure.Scope = execution.AccountDisabled, execution.ScopeAccount
				}
				return oauthBearerFailure(req, credentials, failure), nil
			}
		}
		return executionFailure(execution.NotSent, execution.Transient, "OAuth handshake failed").WithFailurePhase(execution.PhaseHandshake), nil
	}
	var timing execution.Timing
	timing.Dialed(start)
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if response != nil {
		updateSessionStateTurnState(turn.session.SessionKey, decodeTurnStateHeader(response.Header))
	}
	if err := conn.SetWriteDeadline(minNativeDeadline(req.Deadline, 30*time.Second)); err != nil {
		return executionFailure(execution.NotSent, execution.Transient, "WebSocket deadline failed").WithFailurePhase(execution.PhaseSend), err
	}
	if err := conn.WriteMessage(websocket.TextMessage, message); err != nil {
		return executionFailure(execution.PossiblyExecuted, execution.Transient, "WebSocket send failed").WithFailurePhase(execution.PhaseSend), err
	}
	return turn.consume(ctx, req.Account.ID, sink, stream, start, timing, func() ([]byte, []byte, error) {
		if err := conn.SetReadDeadline(req.Deadline); err != nil {
			return nil, nil, err
		}
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return nil, nil, err
		}
		if kind != websocket.TextMessage {
			return nil, nil, errors.New("unexpected WebSocket message type")
		}
		if !stream || image {
			return data, data, nil // only the wire byte count is needed
		}
		frame := append([]byte("data: "), data...)
		return data, append(frame, '\n', '\n'), nil
	})
}

func (turn nativeOAuthTurn) invalidateRejectedAnchor(data []byte) {
	session := turn.session
	if session.SessionKey == "" || session.PreviousRespID == "" {
		return
	}
	problem, _ := openAIProblem(data)
	if problem.Get("code").String() != "previous_response_not_found" {
		return
	}
	touchSessionState(session.SessionKey, func(state *openAISessionState) {
		if state.AccountID == session.AccountID && state.LastResponseID == session.PreviousRespID {
			state.LastResponseID, state.LastResponseAt = "", time.Time{}
			state.LastTurnState, state.LastTurnStateAt = "", time.Time{}
		}
	})
}

type oauthParameterError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Param   string `json:"param"`
	Message string `json:"message"`
}

func (e oauthParameterError) unsupportedLimit() bool {
	if e.Code == "unsupported_parameter" && e.Param == "max_output_tokens" {
		return true
	}
	if e.Type != "invalid_request_error" && e.Code != "unsupported_parameter" {
		return false
	}
	message := strings.ToLower(e.Message)
	return (e.Param == "max_output_tokens" || strings.Contains(message, "max_output_tokens")) &&
		(strings.Contains(message, "unsupported parameter") || strings.Contains(message, "not supported") || strings.Contains(message, "does not support"))
}

func unsupportedOAuthLimit() execution.Result {
	result := executionFailure(execution.Rejected, execution.Unsupported, "This OAuth endpoint does not support max_output_tokens. Omit the output token limit or use a route that supports it.")
	result.Failure.Scope = execution.ScopeEndpointParameter
	return result
}

func (turn nativeOAuthTurn) consume(ctx context.Context, accountID string, sink execution.Sink, stream bool, start time.Time, timing execution.Timing, read func() ([]byte, []byte, error)) (execution.Result, error) {
	result := execution.Result{Status: execution.Completed, Evidence: execution.Executed, Timing: timing}
	started := false
	meter := apiMeter{requestedTier: turn.requestedTier}
	var document oauthDocument
	var responseID string
	budget := streamResponseBudget{limit: responseLimitFor(ctx)}
	for {
		data, frame, err := read()
		if err != nil {
			return result, err
		}
		if err := budget.take(len(data), len(frame)); err != nil {
			return result, err
		}
		var event responseEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return result, err
		}
		if event.Type == "codex.rate_limits" && !event.failed() {
			if id, err := strconv.ParseInt(accountID, 10, 64); err == nil && id > 0 {
				if snapshot := parseCodexUsageFromSSEEvent(data); snapshot != nil {
					StoreCodexUsage(id, snapshot)
				}
			}
			continue
		}
		if event.Type != "" && event.Type != "ping" && result.Timing.FirstTokenMs == 0 {
			result.Timing.Observe(start, isResponseOutputEvent(event.Type, data))
		}
		previous := result.Usage
		if turn.image == nil {
			if event.Response != nil || event.Tier != "" || len(event.Usage) > 0 {
				if err := meter.updateUsage(&result, event.usageEnvelope, "responses"); err != nil {
					return result, err
				}
			}
			meter.observeTools(event.Type, data, &result)
		}
		if event.failed() {
			turn.invalidateRejectedAnchor(data)
			cacheNativeSafetyRejection(ctx, data)
			if !started && result.Usage == nil && nativeContextRejected(data) {
				return contextRejection(result.Timing).WithUpstreamError(data), nil
			}
			var problem oauthParameterError
			if initialRejection(result, data, started) && json.Unmarshal(event.Error, &problem) == nil && problem.unsupportedLimit() {
				return unsupportedOAuthLimit().WithUpstreamError(data), nil
			}
			return nativeEventFailure(result, data, started, execution.PhaseStream)
		}
		started = true
		terminal := event.Type == "response.completed" || event.Type == "response.done" || event.outputLimitReached()
		if turn.session.SessionKey != "" && (event.Type == "response.created" || terminal) {
			if id := gjson.GetBytes(data, "response.id").String(); id != "" {
				responseID = id
			}
		}
		if turn.image == nil && !terminal && result.Usage != nil && (result.Usage != previous || event.Type == "response.output_item.done") {
			if err := sink.Checkpoint(ctx, result.Snapshot(false)); err != nil {
				return result, err
			}
		}
		if stream && turn.image == nil {
			frame, err = document.completed.streamFrame(event.Type, data, frame)
			if err != nil {
				return result, err
			}
			if terminal {
				if err := sink.Checkpoint(ctx, result.Snapshot(true)); err != nil {
					return result, err
				}
			}
			if err := sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: frame}}); err != nil {
				return result, err
			}
		} else if terminal {
			body, err := document.finish(data)
			if err != nil {
				return result, err
			}
			if turn.image != nil {
				body, err = turn.image.fromResponses(body)
				if err != nil {
					return result, err
				}
				return turn.image.deliver(ctx, sink, result, body, stream)
			}
			if err := sink.Checkpoint(ctx, result.Snapshot(true)); err != nil {
				return result, err
			}
			if err := sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: body}}); err != nil {
				return result, err
			}
		} else if err := document.observe(event.Type, data); err != nil {
			return result, err
		}
		if terminal {
			if event.Type != "response.incomplete" {
				updateSessionStateResponseID(turn.session.SessionKey, responseID, turn.session.AccountID)
			}
			return result, nil
		}
	}
}

// The OAuth credential owns its server and optional base path; Responses is
// the only native OAuth interface regardless of the upstream transport.
func nativeOAuthEndpoint(base string) (*url.URL, error) {
	if base == "" {
		base = ChatGPTWSURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ws" && u.Scheme != "wss") {
		return nil, errors.New("invalid OAuth account base URL")
	}
	// Preserve escaped base paths when joining the protocol path.
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	if !strings.HasSuffix(u.EscapedPath(), "/responses") {
		u = u.JoinPath("responses")
	}
	return u, nil
}

func normalizeNativeOAuthBody(body map[string]jsontext.Value, endpoint string) error {
	key, _, err := generation.OutputLimit(body)
	if err != nil {
		return err
	}
	limit := body[key]
	delete(body, "max_tokens")
	delete(body, "max_completion_tokens")
	if key == "" {
		delete(body, "max_output_tokens")
	} else {
		body["max_output_tokens"] = limit
	}
	// Built-in Codex transports cannot enforce
	// client output limits; custom Responses endpoints keep the validated limit.
	switch endpoint {
	case "", ChatGPTWSURL, ChatGPTSSEURL:
		for _, key := range codexUnsupportedFields {
			delete(body, key)
		}
	}
	if raw := bytes.TrimSpace(body["input"]); len(raw) > 0 && raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		body["input"], _ = json.Marshal([]any{map[string]any{"role": "user", "content": []any{map[string]string{"type": "input_text", "text": text}}}}, json.Deterministic(true))
	}
	return nil
}

func (g *OpenAIGateway) executeOAuthSSE(ctx context.Context, req execution.Request, sink execution.Sink, stream bool, credentials map[string]string, endpoint string, body map[string]jsontext.Value, turn nativeOAuthTurn) (execution.Result, error) {
	if req.Account.ProxyURL != "" && g.transportPool == nil {
		return executionFailure(execution.NotSent, execution.Transient, "proxy transport pool unavailable").WithFailurePhase(execution.PhaseConnect), nil
	}
	body["stream"] = jsontext.Value(`true`)
	delete(body, "type")
	data, err := json.Marshal(body, json.Deterministic(true))
	if err != nil || len(data) > generation.MaxMediaBody {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid or oversized OAuth request"), nil
	}
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return executionFailure(execution.NotSent, execution.InvalidRequest, "invalid OAuth endpoint"), nil
	}
	upstream.Header = turn.headers.Clone()
	upstream.Header.Set("Authorization", "Bearer "+credentials["access_token"])
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", "text/event-stream")
	if account := credentials["chatgpt_account_id"]; account != "" {
		upstream.Header.Set("ChatGPT-Account-ID", account)
	}
	id, _ := strconv.ParseInt(req.Account.ID, 10, 64)
	client := g.buildHTTPClient(&sdk.Account{ID: id, Credentials: credentials, ProxyURL: req.Account.ProxyURL})
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	// OAuth HTTP always consumes SSE, including buffered client responses.
	response, cancel, err := g.doStreamableUpstream(ctx, client, upstream, true)
	if err != nil {
		return execution.HTTPTransportFailure(err, "OAuth HTTP send failed")
	}
	defer cancel()
	defer func() { _ = response.Body.Close() }()
	if snapshot := parseCodexUsageFromHeaders(response.Header); snapshot != nil {
		StoreCodexUsage(id, snapshot)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		failure := nativeHTTPFailure(response, req.Protocol, body["max_output_tokens"] != nil)
		turn.invalidateRejectedAnchor(failure.UpstreamErrorBody())
		return oauthBearerFailure(req, credentials, failure), nil
	}
	contentType := response.Header.Get("Content-Type")
	// Some Codex edges omit Content-Type. Still require valid native events and
	// a terminal response; an absent header alone is not evidence of failure.
	if contentType != "" && !strings.HasPrefix(contentType, "text/event-stream") {
		mediaType, _, _ := mime.ParseMediaType(contentType)
		return executionFailure(execution.PossiblyExecuted, execution.Transient, "OAuth upstream did not return SSE: content_type="+mediaType).WithFailurePhase(execution.PhaseResponse), nil
	}
	updateSessionStateTurnState(turn.session.SessionKey, decodeTurnStateHeader(response.Header))
	reader := generation.NewMediaSSEReader(response.Body)
	return turn.consume(ctx, req.Account.ID, sink, stream, start, execution.Timing{}, func() ([]byte, []byte, error) {
		for {
			frame, payload, err := reader.Read()
			if err == io.EOF {
				return nil, nil, errors.New("OAuth SSE missing terminal event")
			}
			if err != nil || len(payload) > 0 {
				return payload, frame, err
			}
		}
	})
}

func minNativeDeadline(deadline time.Time, timeout time.Duration) time.Time {
	if other := time.Now().Add(timeout); other.Before(deadline) {
		return other
	}
	return deadline
}

// deriveNativeConversationCacheKey hashes the stable conversation prefix
// (instructions + items up to the first user message) into a deterministic
// UUID-shaped key so cross-protocol or headerless turns still keep prompt
// caching and turn-state continuity once scoped by Core's session scope.
func deriveNativeConversationCacheKey(body map[string]jsontext.Value) string {
	rawInput := bytes.TrimSpace(body["input"])
	if len(rawInput) == 0 || rawInput[0] != '[' {
		return ""
	}
	// Only the stable prefix is materialized. Validate the remaining item
	// shapes without allocating their content, as the old []map decoder did.
	d := jsontext.NewDecoder(bytes.NewBuffer(rawInput))
	if !takeDelimiter(d, '[') {
		return ""
	}
	h := sha256.New()
	if rawInst := bytes.TrimSpace(body["instructions"]); len(rawInst) > 0 && rawInst[0] == '"' {
		var inst string
		if json.Unmarshal(rawInst, &inst) == nil && inst != "" {
			_, _ = h.Write([]byte(inst))
		}
	}
	_, _ = h.Write([]byte{0})
	foundUser := false
	for d.PeekKind() != ']' {
		if foundUser {
			if k := d.PeekKind(); (k != '{' && k != 'n') || d.SkipValue() != nil {
				return ""
			}
			continue
		}
		var item map[string]any
		if err := json.UnmarshalDecode(d, &item, protocol.PreserveNumbers()); err != nil {
			return ""
		}
		if item == nil {
			continue
		}
		delete(item, "id")
		delete(item, "status")
		encoded, err := json.Marshal(item, json.Deterministic(true))
		if err != nil {
			continue
		}
		_, _ = h.Write(encoded)
		_, _ = h.Write([]byte{0})
		foundUser = strings.EqualFold(strings.TrimSpace(jsonString(item["role"])), "user")
	}
	if !foundUser || !takeDelimiter(d, ']') || !endOfJSON(d) {
		return ""
	}
	s := hex.EncodeToString(h.Sum(nil))
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}
