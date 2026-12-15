package gateway

import (
	"strings"
	"time"

	"github.com/DevilGenius/airgate-sdk/execution"
)

// tokenRefreshInfo 是 OpenAI 插件私有的令牌及订阅元数据刷新结果。
//
// SDK v1 不再定义统一额度模型；不同网关的账号标识、订阅字段和用量窗口差异很大，
// 这里仅服务本插件的 OAuth 开发接口和账号页面。
type tokenRefreshInfo struct {
	ExpiresAt string            `json:"expires_at,omitempty"`
	Extra     map[string]string `json:"extra,omitempty"`
}

// accountUsageWindow 是 OpenAI 插件私有的账号用量窗口。
type accountUsageWindow struct {
	Key               string  `json:"key"`
	Label             string  `json:"label"`
	DisplayLabel      string  `json:"display_label,omitempty"`
	Slot              string  `json:"slot,omitempty"`
	Group             string  `json:"group,omitempty"`
	UsedPercent       float64 `json:"used_percent"`
	ResetAt           string  `json:"reset_at,omitempty"`
	ResetAfterSeconds int     `json:"reset_after_seconds,omitzero"`
	UpdatedAt         string  `json:"updated_at,omitempty"`
}

type accountUsageCredits struct {
	Balance   float64 `json:"balance"`
	Unlimited bool    `json:"unlimited"`
}

type accountUsageInfo struct {
	RateLimited       bool                 `json:"rate_limited,omitzero"`
	RetryAfterSeconds int64                `json:"retry_after_seconds,omitzero"`
	UpdatedAt         string               `json:"updated_at,omitempty"`
	Windows           []accountUsageWindow `json:"windows,omitempty"`
	Credits           *accountUsageCredits `json:"credits,omitzero"`
}

// A rate limit is a successful observation, even without a usage snapshot.
// Keep it out of the snapshot cache: a cached read must not restart cooldown.
type usageProbeResult struct {
	snapshot    *CodexUsageSnapshot
	failure     *execution.MaintenanceFailure
	rateLimited bool
	retryAfter  time.Duration
}

func (r usageProbeResult) info(now time.Time) accountUsageInfo {
	info := accountUsageInfo{RateLimited: r.rateLimited}
	if r.retryAfter > 0 {
		info.RetryAfterSeconds = int64((min(r.retryAfter, 7*24*time.Hour) + time.Second - 1) / time.Second)
	}
	if s := r.snapshot; s != nil {
		info.UpdatedAt = s.CapturedAt.UTC().Format(time.RFC3339)
		info.Windows = buildCodexUsageWindows(s, s.LimitName, now)
		if s.CreditsHasCredits {
			info.Credits = &accountUsageCredits{Balance: s.CreditsBalance, Unlimited: s.CreditsUnlimited}
		}
	}
	return info
}

type accountUsageError struct {
	ID      int64                         `json:"id"`
	Failure *execution.MaintenanceFailure `json:"failure,omitzero"`
}

type accountUsageAccountsResponse struct {
	Accounts map[string]accountUsageInfo `json:"accounts"`
	Errors   []accountUsageError         `json:"errors,omitempty"`
}

func resetAtFromBase(base time.Time, resetAfterSeconds int) *time.Time {
	if resetAfterSeconds <= 0 {
		return nil
	}
	if base.IsZero() {
		base = time.Now()
	}
	resetAt := base.Add(time.Duration(resetAfterSeconds) * time.Second)
	return &resetAt
}

func newAccountUsageWindow(key, label string, usedPercent float64, resetAt *time.Time, now time.Time) accountUsageWindow {
	slot := usageWindowSlot(key, label)
	window := accountUsageWindow{
		Key:          key,
		Label:        label,
		DisplayLabel: slot,
		Slot:         slot,
		Group:        usageWindowGroup(key, label, slot),
		UsedPercent:  usedPercent,
		UpdatedAt:    now.UTC().Format(time.RFC3339),
	}
	if resetAt != nil {
		window.ResetAt = resetAt.UTC().Format(time.RFC3339)
		if resetAt.After(now) {
			window.ResetAfterSeconds = int(resetAt.Sub(now).Seconds())
		}
	}
	return window
}

func usageWindowSlot(key, label string) string {
	switch {
	case key == "7d" || strings.Contains(key, ":7d") || strings.HasPrefix(label, "7d"):
		return "7d"
	case key == "5h" || strings.Contains(key, ":5h") || strings.HasPrefix(label, "5h"):
		return "5h"
	default:
		return key
	}
}

func usageWindowGroup(key, label, slot string) string {
	if strings.HasPrefix(key, "model:") {
		return strings.Replace(key, "model:"+slot+":", "model:", 1)
	}
	if strings.HasPrefix(label, slot+" ") {
		name := strings.TrimSpace(strings.TrimPrefix(label, slot+" "))
		if name != "" {
			return "model:" + strings.ToLower(strings.ReplaceAll(name, " ", "-"))
		}
	}
	return "base"
}
