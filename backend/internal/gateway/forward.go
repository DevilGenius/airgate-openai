package gateway

import (
	"context"
	"net/http"
	"time"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

// requestTimeout 获取插件默认请求超时配置
func (g *OpenAIGateway) requestTimeout() time.Duration {
	const fallback = 300 * time.Second
	if g == nil || g.ctx == nil || g.ctx.Config() == nil {
		return fallback
	}
	timeout := g.ctx.Config().GetDuration("default_timeout")
	if timeout <= 0 {
		return fallback
	}
	return timeout
}

// buildHTTPClient 构建带代理支持的 HTTP 客户端
// 使用 TransportPool 按账户+代理隔离连接，同一账户复用连接
func (g *OpenAIGateway) buildHTTPClient(account *sdk.Account) *http.Client {
	if g == nil || g.transportPool == nil {
		return &http.Client{
			Timeout: g.requestTimeout(),
		}
	}
	transport := g.transportPool.GetTransport(account.ID, account.ProxyURL)

	return &http.Client{
		Transport: transport,
		Timeout:   g.requestTimeout(),
	}
}

const (
	defaultFirstByteTimeout  = 60 * time.Second
	defaultStreamIdleTimeout = 60 * time.Second
)

func (g *OpenAIGateway) streamTimeoutSetting(key string, fallback time.Duration) time.Duration {
	if g == nil {
		return fallback
	}
	if cfg := g.pluginConfig(); cfg != nil {
		if d := cfg.GetDuration(key); d > 0 {
			return d
		}
	}
	return fallback
}

func (g *OpenAIGateway) firstByteTimeout() time.Duration {
	return g.streamTimeoutSetting("first_byte_timeout", defaultFirstByteTimeout)
}

func (g *OpenAIGateway) streamIdleTimeout() time.Duration {
	return g.streamTimeoutSetting("stream_idle_timeout", defaultStreamIdleTimeout)
}

func (g *OpenAIGateway) doStreamableUpstream(ctx context.Context, client *http.Client, upstreamReq *http.Request, stream bool) (*http.Response, context.CancelFunc, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	upstreamReq = upstreamReq.WithContext(reqCtx)

	var firstByteTimer *time.Timer
	if stream {
		client.Timeout = 0
		firstByteTimer = time.AfterFunc(g.firstByteTimeout(), cancel)
	}

	resp, err := client.Do(upstreamReq)
	if firstByteTimer != nil {
		firstByteTimer.Stop()
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if stream {
		resp.Body = newStallGuardBody(resp.Body, g.streamIdleTimeout(), cancel)
	}
	return resp, cancel, nil
}
