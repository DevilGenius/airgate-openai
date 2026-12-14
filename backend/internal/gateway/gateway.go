package gateway

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/devkit/modelprobe"
	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"

	"github.com/DevilGenius/airgate-openai/backend/internal/model"
)

// OpenAIGateway OpenAI 网关插件（SimpleGatewayPlugin 实现）
// 核心处理鉴权、账号选择、计费、限流和并发控制，插件只负责协议适配与上游转发。
type OpenAIGateway struct {
	logger        *slog.Logger
	ctx           sdk.PluginContext
	host          sdk.Host
	snapshotStore *codexUsagePersistenceStore
	transportPool *TransportPool
	tasks         *TaskRegistry
	runtimeHash   runtimeHash
	configMu      sync.RWMutex
	config        sdk.PluginConfig
}

const oauthUsageProbeModel = "gpt-5.6-luna"

func (g *OpenAIGateway) Info() sdk.PluginInfo {
	info := BuildPluginInfo()
	info.Capabilities = append(info.Capabilities, sdk.CapabilityForHostMethod(sdk.CredentialsCASMethod))
	return info
}

func (g *OpenAIGateway) Init(ctx sdk.PluginContext) error {
	g.ctx = ctx
	var config sdk.PluginConfig
	if ctx != nil {
		config = ctx.Config()
	}
	if err := validateCognitionTestConfig(config); err != nil {
		return err
	}
	g.configMu.Lock()
	g.config = config
	g.configMu.Unlock()
	g.runtimeHash.initialize()
	g.transportPool = NewTransportPool()
	g.tasks = NewTaskRegistry()
	g.tasks.Register(imageGenerateHandler{})
	g.tasks.Register(imageEditHandler{})
	if ctx != nil {
		g.logger = ctx.Logger()
	}
	if g.logger == nil {
		g.logger = slog.Default()
	}
	if hostAware, ok := ctx.(sdk.HostAware); ok {
		g.host = hostAware.Host()
	}
	if g.host != nil {
		shared := &sdk.RuntimeStateClient{Host: g.host}
		readyCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, _, err := shared.Get(readyCtx, "readiness")
		cancel()
		if err != nil {
			return fmt.Errorf("core runtime state is unavailable: %w", err)
		}
		sessionStateStore.shared = shared
	}
	if dsn := sdk.GetPluginDSN(ctx); dsn != "" {
		store, err := newCodexUsagePersistenceStore(dsn, PluginID, g.logger)
		if err != nil {
			g.logger.Warn("初始化 Codex 用量快照持久化失败，将退回内存缓存", "error", err)
		} else {
			g.snapshotStore = store
			setCodexUsagePersistenceStore(store)
			if err := store.WarmCache(context.Background()); err != nil {
				g.logger.Warn("预热 Codex 用量快照缓存失败", "error", err)
			}
		}
	}
	g.logger.Info("OpenAI 网关插件初始化")
	return nil
}

// OnConfigUpdate applies plugin configuration without restarting the process.
func (g *OpenAIGateway) OnConfigUpdate(config sdk.PluginConfig) error {
	if err := validateCognitionTestConfig(config); err != nil {
		return err
	}
	g.configMu.Lock()
	g.config = config
	g.configMu.Unlock()
	if g.logger == nil {
		g.logger = slog.Default()
	}
	g.logger.Info("OpenAI 网关插件配置已热更新")
	return nil
}

func (g *OpenAIGateway) pluginConfig() sdk.PluginConfig {
	g.configMu.RLock()
	config := g.config
	g.configMu.RUnlock()
	if config != nil {
		return config
	}
	if g.ctx != nil {
		return g.ctx.Config()
	}
	return nil
}

func (g *OpenAIGateway) Start(_ context.Context) error {
	g.logger.Info("OpenAI 网关插件启动")
	return nil
}

func (g *OpenAIGateway) Stop(ctx context.Context) error {
	var stopErr error
	if g.transportPool != nil {
		g.transportPool.CloseIdle()
	}
	if g.snapshotStore != nil {
		setCodexUsagePersistenceStore(nil)
		if err := g.snapshotStore.CloseContext(ctx); err != nil {
			g.logger.Warn("关闭 Codex 用量快照持久化失败", "error", err)
			stopErr = err
		}
		g.snapshotStore = nil
	}
	g.logger.Info("OpenAI 网关插件停止")
	return stopErr
}

func (g *OpenAIGateway) Platform() string {
	return PluginPlatform
}

func (g *OpenAIGateway) Routes() []sdk.RouteDefinition {
	return PluginRouteDefinitions()
}

func (g *OpenAIGateway) forwardWithinResponseLimit(ctx context.Context, req *providerRequest) (sdk.ForwardOutcome, error) {
	// 抽取/生成 request_id 并派生请求级 logger，注入 ctx 供下游使用
	rid := sdk.ExtractOrGenerateRequestID(req.Headers)
	logger := sdk.LoggerFromContext(ctx).With(sdk.LogFieldRequestID, rid)
	if logger == nil {
		logger = g.logger.With(sdk.LogFieldRequestID, rid)
	}
	ctx = sdk.WithLogger(ctx, logger)
	ctx = sdk.WithRequestID(ctx, rid)
	if isOpenAIAgentIdentityAccount(req.Account) {
		ctx = withAgentIdentityRequestState(ctx)
	}

	method, path := resolveAPIKeyRoute(req)
	logger.Debug("plugin_request_received",
		sdk.LogFieldMethod, method,
		sdk.LogFieldPath, path,
		sdk.LogFieldModel, req.Model,
		"stream", req.Stream,
	)
	hashRequest, hashBegin := g.runtimeHash.BeginRequest(
		ctx,
		req,
		method,
		path,
	)
	ctx = hashBegin.Context
	if hashBegin.Outcome != nil {
		switch hashBegin.Event {
		case textHashBeginSafetyCacheHit:
			logger.Info("text_safety_request_cache_hit",
				sdk.LogFieldModel, req.Model,
				sdk.LogFieldPath, path,
				"retry_after_ms", hashBegin.Outcome.RetryAfter.Milliseconds(),
			)
		case textHashBeginCyberSafetyCacheHit:
			logger.Info("cyber_safety_cache_hit",
				sdk.LogFieldModel, req.Model,
				sdk.LogFieldPath, path,
				"retry_after_ms", hashBegin.Outcome.RetryAfter.Milliseconds(),
			)
		case textHashBeginPromptSafetyCacheHit:
			logger.Info("prompt_safety_cache_hit",
				sdk.LogFieldModel, req.Model,
				sdk.LogFieldPath, path,
				"retry_after_ms", hashBegin.Outcome.RetryAfter.Milliseconds(),
			)
		}
		return *hashBegin.Outcome, nil
	}

	// 诊断：Info 级别打印代理状态，让运维 / 开发者直观确认绑定代理是否到了插件这一层。
	// proxy_target 已 redact 掉 user:pass，仅保留 protocol://host:port。
	accountID := int64(0)
	if req.Account != nil {
		accountID = req.Account.ID
	}
	proxyURL := ""
	if req.Account != nil {
		proxyURL = req.Account.ProxyURL
	}
	logger.Info("forward_proxy_resolved",
		sdk.LogFieldAccountID, accountID,
		sdk.LogFieldModel, req.Model,
		"via_proxy", proxyURL != "",
		"proxy_target", redactProxyURL(proxyURL),
	)
	outcome, err := g.forwardHTTP(ctx, req)
	hashFinish := hashRequest.Finish(outcome, err)
	if hashFinish.EncryptedContentSanitized {
		logger.Info("encrypted_content_violation_retry_sanitized",
			sdk.LogFieldModel, req.Model,
			sdk.LogFieldPath, path,
		)
	}
	if hashFinish.EncryptedContentCached {
		logger.Info("encrypted_content_violation_cached",
			sdk.LogFieldModel, req.Model,
			sdk.LogFieldPath, path,
		)
	}
	if hashFinish.TextSafetyCached {
		logger.Info("text_safety_request_cached",
			sdk.LogFieldModel, req.Model,
			sdk.LogFieldPath, path,
		)
	}
	if hashFinish.CyberSafetyCached {
		logger.Info("cyber_safety_cached",
			sdk.LogFieldModel, req.Model,
			sdk.LogFieldPath, path,
		)
	}
	if hashFinish.PromptSafetyCached {
		logger.Info("prompt_safety_cached",
			sdk.LogFieldModel, req.Model,
			sdk.LogFieldPath, path,
		)
	}
	if hashFinish.ImageSafetyCached {
		logger.Info("image_safety_request_cached",
			sdk.LogFieldModel, req.Model,
			sdk.LogFieldPath, path,
		)
	}
	if isOpenAIAgentIdentityAccount(req.Account) {
		mergeAgentIdentityUpdatedCredentials(&outcome, ctx)
	}
	return outcome, err
}

// redactProxyURL 去掉 proxy URL 中的 user:pass，避免日志泄露代理凭证。
// 解析失败时返回 "<invalid>"，空串返回空串。
func redactProxyURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid>"
	}
	u.User = nil
	return u.String()
}

// ValidateAccount 验证凭证有效性
func (g *OpenAIGateway) ValidateAccount(ctx context.Context, credentials map[string]string) error {
	apiKey := credentials["api_key"]
	accessToken := credentials["access_token"]
	if isOpenAIAgentIdentityCredentials(credentials) {
		if _, err := agentIdentityKeyFromCredentials(credentials, credentials["task_id"]); err != nil {
			return err
		}
		return nil
	}

	if apiKey == "" && accessToken == "" {
		return fmt.Errorf("缺少 api_key 或 access_token")
	}

	// API Key 模式：调用 /v1/models 验证
	if apiKey != "" {
		account := &sdk.Account{Credentials: credentials}
		if err := g.validateAPIKeyViaModels(ctx, account, apiKey); err != nil {
			g.logger.Warn("OpenAI API Key /v1/models 验证失败，尝试回退 /v1/responses", "error", err)
			if fallbackErr := g.validateAPIKeyViaResponses(ctx, account, apiKey); fallbackErr != nil {
				return fmt.Errorf("验证请求失败: models=%v; responses=%v", err, fallbackErr)
			}
		}
		return nil
	}

	// OAuth 模式：access_token 非空即通过
	return nil
}

func (g *OpenAIGateway) validateAPIKeyViaModels(ctx context.Context, account *sdk.Account, apiKey string) error {
	targetURL := buildAPIKeyURL(account, "/v1/models")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("构建 /v1/models 验证请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	client := g.buildHTTPClient(account)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("API Key 无效")
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("/v1/models 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func (g *OpenAIGateway) validateAPIKeyViaResponses(ctx context.Context, account *sdk.Account, apiKey string) error {
	targetURL := buildAPIKeyURL(account, "/v1/responses")
	body, err := json.Marshal(map[string]any{
		"model":             model.DefaultModelID,
		"input":             "Reply with just ok.",
		"max_output_tokens": 8,
	})
	if err != nil {
		return fmt.Errorf("构建 /v1/responses 验证请求体失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("构建 /v1/responses 验证请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := g.buildHTTPClient(account)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("API Key 无效")
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return fmt.Errorf("/v1/responses 不可用: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode >= 500 {
		return fmt.Errorf("/v1/responses 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

// ReauthRequiredPrefix 是 RefreshToken 在 refresh_token 失效且无法本地降级时返回的错误前缀。
// Core 侧按前缀匹配以映射为"需要重新授权"的领域错误（gRPC 会保留 Go error 的字符串）。
const ReauthRequiredPrefix = "reauth_required: "

// RefreshToken 刷新账号令牌及订阅元数据。
// OAuth 账号：优先用 refresh_token 刷新；refresh_token 为空但 session_token 存在
// 时走 chatgpt.com session 端点刷新；两者都失败则降级解析存储的 access_token。
// API Key 账号：不支持令牌刷新。
func (g *OpenAIGateway) RefreshToken(ctx context.Context, credentials map[string]string) (*tokenRefreshInfo, error) {
	if isOpenAIAgentIdentityCredentials(credentials) {
		return g.refreshAgentIdentityToken(ctx, credentials)
	}
	refreshToken := credentials["refresh_token"]
	sessionToken := credentials["session_token"]
	proxyURL := credentials["proxy_url"]

	if refreshToken == "" {
		// 没有 RT：优先尝试 session 端点刷新；失败再降级到存储的 access_token。
		if sessionToken != "" {
			if info, err := g.tokenRefreshViaSession(ctx, sessionToken, credentials, proxyURL); err == nil {
				return info, nil
			} else if access := credentials["access_token"]; access != "" {
				return g.tokenRefreshFromAccessToken(ctx, access, credentials, "session_refresh_failed: "+err.Error())
			} else {
				return nil, fmt.Errorf("%ssession_token 刷新失败且无 access_token 可用 (原因: %s)", ReauthRequiredPrefix, err.Error())
			}
		}
		if access := credentials["access_token"]; access != "" {
			return g.tokenRefreshFromAccessToken(ctx, access, credentials, "")
		}
		return nil, sdk.ErrNotSupported
	}

	// 用 refresh_token 换取新的 token 组，从中获取最新订阅状态
	clientID := credentials["client_id"]
	tokens, err := g.refreshTokens(ctx, refreshToken, proxyURL, clientID)
	if err != nil {
		// refresh_token 失效，按优先级依次降级：
		//   1. session_token 还在 → 走 chatgpt.com session 端点
		//   2. access_token 还在 → 不验签解析 JWT claims（数据可能陈旧）
		//   3. 都没有 → 视为彻底失效
		// 历史上这里要求 claims 里必须有 plan_type 才降级，导致 JWT claims 被
		// 精简（只含 sub / exp 等）的账号直接触发 ErrReauthRequired，前端弹出
		// "需要重新授权"，其实账号还能正常服务请求。现在放宽：有 access_token
		// 就成功返回，带上 refresh_warning 标记数据陈旧即可。
		if sessionToken != "" {
			if info, sessErr := g.tokenRefreshViaSession(ctx, sessionToken, credentials, proxyURL); sessErr == nil {
				return info, nil
			}
		}
		if access := credentials["access_token"]; access != "" {
			return g.tokenRefreshFromAccessToken(ctx, access, credentials, "refresh_token_invalid: "+err.Error())
		}
		return nil, fmt.Errorf("%srefresh_token 已失效，请重新授权 OAuth (原因: %s)", ReauthRequiredPrefix, err.Error())
	}

	info := parseRefreshTokenInfo(tokens.IDToken, tokens.AccessToken)

	extra := map[string]string{
		"plan_type":                 info.PlanType,
		"subscription_active_until": info.SubscriptionActiveUntil,
	}
	if info.AccountID != "" {
		extra["chatgpt_account_id"] = info.AccountID
	}
	if info.AccountName != "" {
		extra["account_name"] = info.AccountName
	}
	if info.Email != "" {
		extra["email"] = info.Email
	}
	// 将刷新后的 token 也放入 extra，供调用方更新存储
	if tokens.AccessToken != "" {
		extra["access_token"] = tokens.AccessToken
	}
	if tokens.RefreshToken != "" {
		extra["refresh_token"] = tokens.RefreshToken
	}

	return &tokenRefreshInfo{
		ExpiresAt: info.SubscriptionActiveUntil,
		Extra:     extra,
	}, nil
}

// tokenRefreshViaSession 走 chatgpt.com /api/auth/session 拉一份新 session，
// 把 accessToken / session_token / 元信息回写到 extra，供调用方持久化。
func (g *OpenAIGateway) tokenRefreshViaSession(ctx context.Context, sessionToken string, credentials map[string]string, proxyURL string) (*tokenRefreshInfo, error) {
	sess, err := g.refreshViaSession(ctx, sessionToken, proxyURL)
	if err != nil {
		return nil, err
	}
	// Refresh metadata belongs to the returned JWT, not another workspace
	// selected by accounts/check or the session's account metadata.
	info := parseRefreshTokenInfo("", sess.AccessToken)
	if info.Email == "" {
		info.Email = sess.User.Email
	}
	if info.AccountID == "" {
		info.AccountID = sess.Account.ID
	}
	if info.AccountName == "" {
		if sess.User.Name != "" {
			info.AccountName = sess.User.Name
		} else {
			info.AccountName = info.Email
		}
	}

	extra := map[string]string{
		"plan_type":                 info.PlanType,
		"subscription_active_until": info.SubscriptionActiveUntil,
		"access_token":              sess.AccessToken,
		"session_token":             sess.SessionToken,
	}
	if info.AccountID != "" {
		extra["chatgpt_account_id"] = info.AccountID
	}
	if info.AccountName != "" {
		extra["account_name"] = info.AccountName
	}
	if info.Email != "" {
		extra["email"] = info.Email
	}
	return &tokenRefreshInfo{
		ExpiresAt: info.SubscriptionActiveUntil,
		Extra:     extra,
	}, nil
}

func (g *OpenAIGateway) tokenRefreshFromAccessToken(ctx context.Context, access string, credentials map[string]string, warning string) (*tokenRefreshInfo, error) {
	info := parseRefreshTokenInfo("", access)
	extra := map[string]string{
		"plan_type":                 info.PlanType,
		"subscription_active_until": info.SubscriptionActiveUntil,
	}
	if warning != "" {
		extra["refresh_warning"] = warning
	}
	if info.AccountID != "" {
		extra["chatgpt_account_id"] = info.AccountID
	}
	if info.AccountName != "" {
		extra["account_name"] = info.AccountName
	}
	if info.Email != "" {
		extra["email"] = info.Email
	}
	return &tokenRefreshInfo{
		ExpiresAt: info.SubscriptionActiveUntil,
		Extra:     extra,
	}, nil
}

// ProbeUsage retains the credential-error channel used by background probes.
// Manual probes consume their own result, never a previous probe's error.
func (g *OpenAIGateway) ProbeUsage(ctx context.Context, accountID int64, credentials map[string]string) *CodexUsageSnapshot {
	result := g.probeUsage(ctx, accountID, credentials)
	if strings.HasPrefix(result.problem, "HTTP 401:") || strings.HasPrefix(result.problem, "HTTP 403:") {
		StoreProbeError(accountID, result.problem)
	}
	return result.snapshot
}

func (g *OpenAIGateway) probeUsage(ctx context.Context, accountID int64, credentials map[string]string) usageProbeResult {
	var result usageProbeResult
	if isOpenAIOAuthCredentials(credentials) {
		result = g.probeOAuthUsage(ctx, accountID, credentials)
	} else {
		result = g.probeAPIKeyUsage(ctx, accountID, credentials)
	}
	if result.problem != "" {
		return result
	}
	snapshot := result.snapshot
	// A limit name alone can produce placeholder windows for display. It is
	// not an observation and must not advance the timestamp of cached usage.
	if snapshot != nil && (snapshot.CreditsHasCredits || hasCodexPrimaryWindowData(snapshot) || hasCodexSecondaryWindowData(snapshot) || snapshot.hasModelWindows()) {
		StoreCodexUsage(accountID, snapshot)
		return result
	}
	result.snapshot = nil
	if !result.rateLimited {
		result.problem = "探测失败：上游未返回用量数据"
	}
	return result
}

// probeAPIKeyUsage 通过 GET /v1/models 探测 API Key 账号用量
func (g *OpenAIGateway) probeAPIKeyUsage(ctx context.Context, accountID int64, credentials map[string]string) usageProbeResult {
	account := &sdk.Account{ID: accountID, Credentials: credentials}
	targetURL := buildAPIKeyURL(account, "/v1/models")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return usageProbeResult{problem: "探测请求构建失败"}
	}
	setAuthHeaders(req, account)

	client := g.buildHTTPClient(account)
	resp, err := client.Do(req)
	if err != nil {
		return usageProbeResult{problem: "探测请求失败"}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := readLimitedErrorBody(resp.Body)
		return usageProbeHTTPResponse(resp, body)
	}
	return usageProbeResult{snapshot: parseCodexUsageFromHeaders(resp.Header)}
}

func usageProbeHTTPResponse(resp *http.Response, body []byte) usageProbeResult {
	status := resp.StatusCode
	if status == http.StatusTooManyRequests {
		return limitedUsageProbe(resp.Header, body, parseCodexUsageFromHeaders(resp.Header))
	}
	// Credential diagnostics are used internally for workspace membership checks.
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return usageProbeResult{problem: fmt.Sprintf("HTTP %d: %s", status, body)}
	}
	return usageProbeResult{problem: fmt.Sprintf("HTTP %d", status)}
}

func limitedUsageProbe(headers http.Header, body []byte, snapshot *CodexUsageSnapshot) usageProbeResult {
	node, msg := openAIProblem(body)
	delay := max(openAIResetDelay(node), execution.HTTPFailure(http.StatusTooManyRequests, headers).Failure.RetryAfter)
	if delay <= 0 {
		delay = parseRetryDelay(msg)
	}
	return usageProbeResult{snapshot: snapshot, rateLimited: true, retryAfter: delay}
}

// probeOAuthUsage 通过 SSE HTTP POST 到 ChatGPT Codex 端点探测 OAuth 账号用量
func (g *OpenAIGateway) probeOAuthUsage(ctx context.Context, accountID int64, credentials map[string]string) usageProbeResult {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	probeBody := buildOAuthUsageProbeBody()
	account := &sdk.Account{ID: accountID, Credentials: credentials, ProxyURL: credentials["proxy_url"]}
	probeFingerprintIDs := g.resolveCodexFingerprintIDs(account, nil)
	probeBody = applyCodexFingerprintBody(probeBody, probeFingerprintIDs)
	client := g.buildHTTPClient(account)
	for recovered := false; ; {
		// 构建 HTTP POST 请求到 SSE 端点。
		req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, ChatGPTSSEURL, bytes.NewReader(probeBody))
		if err != nil {
			g.logger.Warn("probe_oauth_build_request_failed",
				sdk.LogFieldAccountID, accountID,
				sdk.LogFieldError, err,
			)
			return usageProbeResult{problem: "探测请求构建失败"}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		authHeaders, authErr := g.buildOpenAIAuthHeaders(probeCtx, account, recovered)
		if authErr != nil {
			g.logger.Warn("probe_oauth_auth_header_failed",
				sdk.LogFieldAccountID, accountID,
				sdk.LogFieldError, authErr,
			)
			return usageProbeResult{problem: "探测凭证不可用"}
		}
		for key, values := range authHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
		if aid := credentials["chatgpt_account_id"]; aid != "" {
			req.Header.Set("ChatGPT-Account-ID", aid)
		}
		applyCodexFingerprintHeaders(req.Header, probeFingerprintIDs)

		resp, err := client.Do(req)
		if err != nil {
			g.logger.Warn("probe_oauth_request_failed",
				sdk.LogFieldAccountID, accountID,
				sdk.LogFieldError, err,
			)
			return usageProbeResult{problem: "探测请求失败"}
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := readLimitedErrorBody(resp.Body)
			_ = resp.Body.Close()
			if isOpenAIAgentIdentityAccount(account) && !recovered &&
				isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, body) {
				g.invalidateAgentIdentityTask(account, req.Header)
				recovered = true
				continue
			}
			if resp.StatusCode == http.StatusTooManyRequests {
				return usageProbeHTTPResponse(resp, body)
			}
			g.logger.Warn("probe_oauth_non_2xx",
				sdk.LogFieldAccountID, accountID,
				sdk.LogFieldStatus, resp.StatusCode,
				sdk.LogFieldReason, truncate(string(body), 200),
			)
			return usageProbeHTTPResponse(resp, body)
		}

		// Only observations from this response can establish refresh success.
		// Do not publish provisional headers if a later event reports failure.
		result := readUsageProbe(resp)
		_ = resp.Body.Close()
		return result
	}
}

func readUsageProbe(resp *http.Response) usageProbeResult {
	snapshot := parseCodexUsageFromHeaders(resp.Header)
	reader := generation.NewSSEReader(resp.Body)
	for {
		_, data, err := reader.Read()
		if err == io.EOF {
			return usageProbeResult{snapshot: snapshot}
		}
		if err != nil {
			return usageProbeResult{problem: "用量探测响应读取失败"}
		}
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if !gjson.ValidBytes(data) {
			return usageProbeResult{problem: "用量探测响应无效"}
		}
		event := gjson.GetBytes(data, "type").String()
		if event == "error" || event == "response.failed" || event == "response.incomplete" ||
			gjson.GetBytes(data, "error").Type != gjson.Null || gjson.GetBytes(data, "response.status").String() == "failed" {
			var failure *responsesFailureError
			if nativeDiagnosticStatus(0, data) == http.StatusTooManyRequests ||
				errors.As(parseResponsesFailureEvent(event, data), &failure) && failure.StatusCode == http.StatusTooManyRequests {
				return limitedUsageProbe(resp.Header, data, snapshot)
			}
			return usageProbeResult{problem: "上游用量探测失败"}
		}
		if next := parseCodexUsageFromSSEEvent(data); next != nil {
			mergeCodexUsageSnapshot(next, snapshot)
			snapshot = next
		}
	}
}

func buildOAuthUsageProbeBody() []byte {
	return []byte(`{"model":"` + oauthUsageProbeModel + `","instructions":"reply ok","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"store":false,"stream":true}`)
}

func appendCodexUsageWindow(
	windows []accountUsageWindow,
	key string,
	label string,
	usedPercent *float64,
	resetAfterSeconds *int,
	base time.Time,
	now time.Time,
	force bool,
) []accountUsageWindow {
	if !force && usedPercent == nil && resetAfterSeconds == nil {
		return windows
	}
	used := 0.0
	if usedPercent != nil {
		used = *usedPercent
	}
	var resetAt *time.Time
	if resetAfterSeconds != nil {
		resetAt = resetAtFromBase(base, *resetAfterSeconds)
	}
	return append(windows, newAccountUsageWindow(key, label, used, resetAt, now))
}

func buildCodexUsageWindows(snapshot *CodexUsageSnapshot, limitName string, now time.Time) []accountUsageWindow {
	windows := make([]accountUsageWindow, 0, 4)
	if snapshot == nil {
		return windows
	}
	if normalized := snapshot.Normalize(); normalized != nil {
		windows = appendCodexUsageWindow(
			windows, "5h", "5h", normalized.Used5hPercent, normalized.Reset5hSeconds, snapshot.CapturedAt, now, false,
		)
		windows = appendCodexUsageWindow(
			windows, "7d", "7d", normalized.Used7dPercent, normalized.Reset7dSeconds, snapshot.CapturedAt, now, false,
		)
	}

	hasModelWindows := snapshot.hasModelWindows()
	rawLimitName := strings.TrimSpace(limitName)
	if rawLimitName == "" {
		rawLimitName = strings.TrimSpace(snapshot.LimitName)
	}
	if !hasModelWindows && rawLimitName == "" {
		return windows
	}

	displayLimitName := rawLimitName
	if displayLimitName == "" {
		displayLimitName = "spark"
	}
	modelSnapshot := &CodexUsageSnapshot{
		PrimaryUsedPercent:         snapshot.BengalfoxPrimaryUsedPercent,
		PrimaryResetAfterSeconds:   snapshot.BengalfoxPrimaryResetAfterSeconds,
		PrimaryWindowMinutes:       snapshot.BengalfoxPrimaryWindowMinutes,
		SecondaryUsedPercent:       snapshot.BengalfoxSecondaryUsedPercent,
		SecondaryResetAfterSeconds: snapshot.BengalfoxSecondaryResetAfterSeconds,
		SecondaryWindowMinutes:     snapshot.BengalfoxSecondaryWindowMinutes,
		CapturedAt:                 snapshot.CapturedAt,
	}
	var normalized *NormalizedCodexLimits
	if hasModelWindows {
		normalized = modelSnapshot.Normalize()
	}
	forceModelWindows := rawLimitName != ""
	var modelUsed5h *float64
	var modelReset5h *int
	var modelUsed7d *float64
	var modelReset7d *int
	if normalized != nil {
		modelUsed5h = normalized.Used5hPercent
		modelReset5h = normalized.Reset5hSeconds
		modelUsed7d = normalized.Used7dPercent
		modelReset7d = normalized.Reset7dSeconds
	}
	windows = appendCodexUsageWindow(
		windows,
		"model:5h:"+displayLimitName,
		"5h "+displayLimitName,
		modelUsed5h,
		modelReset5h,
		snapshot.CapturedAt,
		now,
		forceModelWindows,
	)
	windows = appendCodexUsageWindow(
		windows,
		"model:7d:"+displayLimitName,
		"7d "+displayLimitName,
		modelUsed7d,
		modelReset7d,
		snapshot.CapturedAt,
		now,
		forceModelWindows,
	)

	return windows
}

// HandleRequest 处理 Core 透传的自定义请求（实现 sdk.RequestHandler 接口）
func (g *OpenAIGateway) HandleRequest(ctx context.Context, method, path, _ string, _ http.Header, body []byte) (int, http.Header, []byte, error) {
	switch path {
	case "accounts/models":
		return modelprobe.Handle(ctx, method, body, nativeAPIBase, func(headers http.Header, key string) {
			headers.Set("Authorization", "Bearer "+key)
		})
	case "accounts/cognition-test-policy":
		if method != http.MethodGet {
			return http.StatusMethodNotAllowed, nil, jsonError("method not allowed"), nil
		}
		config := g.pluginConfig()
		if err := validateCognitionTestConfig(config); err != nil {
			return http.StatusBadRequest, nil, jsonError(err.Error()), nil
		}
		if config == nil || !config.GetBool("cognition_test_enabled") {
			return http.StatusOK, nil, jsonMarshal(map[string]any{"enabled": false}), nil
		}
		return http.StatusOK, nil, jsonMarshal(map[string]any{
			"enabled": true, "prompt": config.GetString("cognition_test_prompt"), "regexp": config.GetString("cognition_test_regexp"),
		}), nil
	case "accounts/import/compat":
		return g.handleCompatibleAccountImport(ctx, method, body)

	case "runtime/hash":
		switch strings.ToUpper(strings.TrimSpace(method)) {
		case http.MethodGet:
			state := g.runtimeHash.State()
			stats := g.runtimeHash.Stats(time.Now())
			return http.StatusOK, nil, jsonMarshal(map[string]any{
				"text_enabled":      state.TextEnabled,
				"image_enabled":     state.ImageEnabled,
				"text_rejection":    stats.TextRejection,
				"cyber_rejection":   stats.CyberRejection,
				"prompt_rejection":  stats.PromptRejection,
				"image_rejection":   stats.ImageRejection,
				"encrypted_content": stats.EncryptedContent,
			}), nil
		case http.MethodPut:
			var input struct {
				TextEnabled  *bool `json:"text_enabled"`
				ImageEnabled *bool `json:"image_enabled"`
			}
			if err := json.Unmarshal(body, &input); err != nil || input.TextEnabled == nil || input.ImageEnabled == nil {
				return http.StatusBadRequest, nil, jsonError("invalid request body"), nil
			}
			state := g.runtimeHash.SetState(runtimeHashState{
				TextEnabled:  *input.TextEnabled,
				ImageEnabled: *input.ImageEnabled,
			})
			return http.StatusOK, nil, jsonMarshal(state), nil
		default:
			return http.StatusMethodNotAllowed, nil, jsonError("method not allowed"), nil
		}

	case "accounts/token-refresh":
		var req struct {
			ID          int64             `json:"id"`
			Credentials map[string]string `json:"credentials"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.ID == 0 {
			return http.StatusBadRequest, nil, jsonError("invalid request body"), nil
		}
		result, err := g.RefreshToken(ctx, req.Credentials)
		if err != nil {
			if errors.Is(err, sdk.ErrNotSupported) {
				return http.StatusNotFound, nil, jsonError("token refresh unsupported"), nil
			}
			if strings.HasPrefix(err.Error(), ReauthRequiredPrefix) {
				return http.StatusUnauthorized, nil, jsonMarshal(map[string]string{
					"error_code":    "reauth_required",
					"error_message": strings.TrimPrefix(err.Error(), ReauthRequiredPrefix),
				}), nil
			}
			return http.StatusInternalServerError, nil, jsonError(err.Error()), nil
		}
		if result == nil {
			return http.StatusNotFound, nil, jsonError("token refresh unsupported"), nil
		}
		resp := map[string]any{
			"expires_at": result.ExpiresAt,
			"extra":      result.Extra,
		}
		if result.Extra != nil {
			if warning := result.Extra["refresh_warning"]; warning != "" {
				resp["reauth_warning"] = warning
			}
		}
		return http.StatusOK, nil, jsonMarshal(resp), nil

	case "usage/accounts":
		var accounts []struct {
			ID          int64             `json:"id"`
			Credentials map[string]string `json:"credentials"`
		}
		if err := json.Unmarshal(body, &accounts); err != nil {
			return http.StatusBadRequest, nil, jsonError("invalid request body"), nil
		}

		result := make(map[string]accountUsageInfo)
		var probeErrors []accountUsageError
		now := time.Now()
		for _, a := range accounts {
			// 检查是否有探测时发现的凭证错误
			if errMsg := GetProbeError(a.ID); errMsg != "" {
				probeErrors = append(probeErrors, accountUsageError{ID: a.ID, Message: errMsg})
			}
			probe := usageProbeResult{snapshot: GetCodexUsage(a.ID)}
			if probe.snapshot == nil {
				probe = g.probeUsage(ctx, a.ID, a.Credentials)
				if probe.problem != "" {
					probeErrors = append(probeErrors, accountUsageError{ID: a.ID, Message: probe.problem})
					continue
				}
			}
			usage := probe.info(now)
			if usage.RateLimited || len(usage.Windows) > 0 || usage.Credits != nil {
				result[strconv.FormatInt(a.ID, 10)] = usage
			}
		}
		return http.StatusOK, nil, jsonMarshal(accountUsageAccountsResponse{
			Accounts: result,
			Errors:   probeErrors,
		}), nil

	case "usage/probe":
		// 强制重探测单账号：不走 GetCodexUsage 缓存，直接 ProbeUsage 并回写。
		// 用户点"刷新用量"时调用，解决"从未成功探测 → 用量窗口一直为空"的问题。
		var req struct {
			ID          int64             `json:"id"`
			Credentials map[string]string `json:"credentials"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.ID == 0 {
			return http.StatusBadRequest, nil, jsonError("invalid request body"), nil
		}
		probe := g.probeUsage(ctx, req.ID, req.Credentials)
		if probe.problem != "" {
			return http.StatusOK, nil, jsonError(probe.problem), nil
		}
		return http.StatusOK, nil, jsonMarshal(probe.info(time.Now())), nil

	case "oauth/start":
		resp, err := g.StartOAuth(context.Background(), &OAuthStartRequest{})
		if err != nil {
			return http.StatusInternalServerError, nil, jsonError(err.Error()), nil
		}
		return http.StatusOK, nil, jsonMarshal(map[string]string{
			"authorize_url": resp.AuthorizeURL,
			"state":         resp.State,
		}), nil

	case "oauth/exchange":
		var raw struct {
			CallbackURL string `json:"callback_url"`
		}
		if err := json.Unmarshal(body, &raw); err != nil || raw.CallbackURL == "" {
			return http.StatusBadRequest, nil, jsonError("缺少 callback_url 参数"), nil
		}
		parsed, err := url.Parse(raw.CallbackURL)
		if err != nil {
			return http.StatusBadRequest, nil, jsonError("callback_url 格式无效"), nil
		}
		code := parsed.Query().Get("code")
		state := parsed.Query().Get("state")
		if code == "" || state == "" {
			return http.StatusBadRequest, nil, jsonError("callback_url 缺少 code 或 state 参数"), nil
		}
		result, err := g.HandleOAuthCallback(context.Background(), &OAuthCallbackRequest{
			Code:  code,
			State: state,
		})
		if err != nil {
			return http.StatusInternalServerError, nil, jsonError(err.Error()), nil
		}
		return http.StatusOK, nil, jsonMarshal(map[string]interface{}{
			"account_type": result.AccountType,
			"credentials":  result.Credentials,
			"account_name": result.AccountName,
		}), nil

	case "oauth/import-refresh":
		var raw struct {
			RefreshToken string `json:"refresh_token"`
			ProxyURL     string `json:"proxy_url"`
			ClientID     string `json:"client_id"`
		}
		if err := json.Unmarshal(body, &raw); err != nil || strings.TrimSpace(raw.RefreshToken) == "" {
			return http.StatusBadRequest, nil, jsonError("缺少 refresh_token 参数"), nil
		}
		result, err := g.ImportFromRefreshToken(context.Background(), raw.RefreshToken, raw.ProxyURL, raw.ClientID)
		if err != nil {
			return http.StatusInternalServerError, nil, jsonError(err.Error()), nil
		}
		return http.StatusOK, nil, jsonMarshal(map[string]any{
			"account_type": result.AccountType,
			"credentials":  result.Credentials,
			"account_name": result.AccountName,
		}), nil

	case "oauth/batch-import-refresh":
		var raw struct {
			RefreshTokens []string `json:"refresh_tokens"`
			ProxyURL      string   `json:"proxy_url"`
			ClientID      string   `json:"client_id"`
		}
		if err := json.Unmarshal(body, &raw); err != nil || len(raw.RefreshTokens) == 0 {
			return http.StatusBadRequest, nil, jsonError("缺少 refresh_tokens 参数"), nil
		}

		type batchResult struct {
			AccountType string            `json:"account_type,omitempty"`
			AccountName string            `json:"account_name,omitempty"`
			Credentials map[string]string `json:"credentials,omitempty"`
			Status      string            `json:"status"`
			Error       string            `json:"error,omitempty"`
		}

		results := make([]batchResult, 0, len(raw.RefreshTokens))
		for _, rt := range raw.RefreshTokens {
			if strings.TrimSpace(rt) == "" {
				continue
			}
			imported, err := g.ImportFromRefreshToken(context.Background(), rt, raw.ProxyURL, raw.ClientID)
			if err != nil {
				results = append(results, batchResult{Status: "failed", Error: err.Error()})
				continue
			}
			results = append(results, batchResult{
				Status:      "ok",
				AccountType: imported.AccountType,
				AccountName: imported.AccountName,
				Credentials: imported.Credentials,
			})
		}
		return http.StatusOK, nil, jsonMarshal(map[string]any{"results": results}), nil

	case "oauth/import-session":
		var raw struct {
			Session  string `json:"session"`
			ProxyURL string `json:"proxy_url"`
		}
		if err := json.Unmarshal(body, &raw); err != nil || strings.TrimSpace(raw.Session) == "" {
			return http.StatusBadRequest, nil, jsonError("缺少 session 参数"), nil
		}
		result, err := g.ImportFromSessionJSON(context.Background(), raw.Session, raw.ProxyURL)
		if err != nil {
			return http.StatusInternalServerError, nil, jsonError(err.Error()), nil
		}
		return http.StatusOK, nil, jsonMarshal(map[string]any{
			"account_type": result.AccountType,
			"credentials":  result.Credentials,
			"account_name": result.AccountName,
		}), nil

	case "oauth/batch-import-session":
		var raw struct {
			Sessions []string `json:"sessions"`
			ProxyURL string   `json:"proxy_url"`
		}
		if err := json.Unmarshal(body, &raw); err != nil || len(raw.Sessions) == 0 {
			return http.StatusBadRequest, nil, jsonError("缺少 sessions 参数"), nil
		}

		type batchResult struct {
			AccountType string            `json:"account_type,omitempty"`
			AccountName string            `json:"account_name,omitempty"`
			Credentials map[string]string `json:"credentials,omitempty"`
			Status      string            `json:"status"`
			Error       string            `json:"error,omitempty"`
		}

		results := make([]batchResult, 0, len(raw.Sessions))
		for _, s := range raw.Sessions {
			if strings.TrimSpace(s) == "" {
				continue
			}
			imported, err := g.ImportFromSessionJSON(context.Background(), s, raw.ProxyURL)
			if err != nil {
				results = append(results, batchResult{Status: "failed", Error: err.Error()})
				continue
			}
			results = append(results, batchResult{
				Status:      "ok",
				AccountType: imported.AccountType,
				AccountName: imported.AccountName,
				Credentials: imported.Credentials,
			})
		}
		return http.StatusOK, nil, jsonMarshal(map[string]any{"results": results}), nil

	default:
		return http.StatusNotFound, nil, jsonError("未知的操作: " + path), nil
	}
}

// imageToolCostModel 是 Responses API 的 image_generation 内置工具使用的图像模型名。
// 上游没有回传实际 tool model 时，用它做计费与响应 model 字段的兜底；gpt-image-1.5 已下线，
// 改用注册表里的默认图像模型 gpt-image-2（与该系列同价，见 internal/model/registry.go）。
// 计费 helper 见 outcome.go 的 fillUsageCost / fillUsageCostWithImageTool。
const imageToolCostModel = "gpt-image-2"

func jsonError(msg string) []byte {
	b, _ := json.Marshal(map[string]string{"error": msg})
	return b
}

func jsonMarshal(v interface{}) []byte {
	b, _ := json.Marshal(v)
	return b
}
