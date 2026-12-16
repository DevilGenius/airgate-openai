package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

var errResponseTooLarge = errors.New("上游响应超过大小限制")

const (
	maxResponseEventBytes        = sdk.MaxBufferedResponseBytes
	defaultStreamResponseBytes   = 384 << 20
	streamResponseLimitConfigKey = "stream_response_limit_mib"
)

type responseLimitKey struct{}
type responseLimit struct {
	exceeded    atomic.Bool
	cancel      context.CancelCauseFunc
	streamBytes int
}

func (l *responseLimit) trip() {
	if l != nil {
		l.exceeded.Store(true)
		if l.cancel != nil {
			l.cancel(errResponseTooLarge)
		}
	}
}

func responseLimitFor(ctx context.Context) *responseLimit {
	if ctx == nil {
		return nil
	}
	limit, _ := ctx.Value(responseLimitKey{}).(*responseLimit)
	return limit
}

// providerRequest belongs to the local safety, image and task helpers. It is
// never sent to Core and is not a gateway execution contract.
type providerRequest struct {
	Account         *sdk.Account
	Headers         http.Header
	Model           string
	Body            []byte
	Stream          bool
	Writer          http.ResponseWriter
	ClientModel     string // Original async task identity, never an upstream override.
	TraceFinalError bool
}

func readResponseBody(resp *http.Response) ([]byte, error) {
	var limit *responseLimit
	if resp.Request != nil {
		limit = responseLimitFor(resp.Request.Context())
	}
	if resp.ContentLength > sdk.MaxBufferedResponseBytes {
		limit.trip()
		_ = resp.Body.Close()
		return nil, errResponseTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, sdk.MaxBufferedResponseBytes+1))
	if len(data) > sdk.MaxBufferedResponseBytes {
		limit.trip()
		_ = resp.Body.Close()
		return nil, errResponseTooLarge
	}
	return data, err
}

func (l *responseLimit) streamLimitBytes() int {
	if l != nil && l.streamBytes > 0 {
		return l.streamBytes
	}
	return defaultStreamResponseBytes
}

func (g *OpenAIGateway) streamResponseLimitBytes() int {
	if config := g.pluginConfig(); config != nil {
		mib := config.GetInt(streamResponseLimitConfigKey)
		// A stream must fit one full event; bound configuration arithmetic as well.
		if mib >= maxResponseEventBytes>>20 && mib <= 4096 {
			return mib << 20
		}
	}
	return defaultStreamResponseBytes
}

func handlerResponseError(handler WSEventHandler) error {
	if h, ok := handler.(interface{ Err() error }); ok {
		return h.Err()
	}
	return nil
}
