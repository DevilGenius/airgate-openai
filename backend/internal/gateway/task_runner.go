package gateway

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"

	"github.com/DevilGenius/airgate-sdk/protocol"
)

const (
	// taskExecHeader 递归守卫：ProcessTask 通过 gateway.forward 回调 Core 时携带此头，
	// forwardHTTP 看到后走原始同步转发，不再创建新任务。
	taskExecHeader = "X-Airgate-Task-Execution"
)

// TaskError 结构化任务错误。Core 可按 Type 决定是否重试。
type TaskError struct {
	Type      string `json:"type"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func (e *TaskError) Error() string { return e.Message }

// TaskRuntime 供 handler 安全地更新任务状态。
// 状态机由 Core 校验，runtime 只负责发送状态更新请求。
type TaskRuntime struct {
	g      *OpenAIGateway
	taskID int64
	logger *slog.Logger
}

func (rt *TaskRuntime) SetProgress(ctx context.Context, progress int) error {
	return rt.g.updateHostTask(ctx, rt.taskID, "", progress, nil, "")
}

func (rt *TaskRuntime) SaveExecution(ctx context.Context, execution map[string]any) error {
	return rt.g.updateHostTask(ctx, rt.taskID, "", 0, nil, "", WithExecution(execution))
}

func (rt *TaskRuntime) Complete(ctx context.Context, output map[string]any) error {
	return rt.g.updateHostTask(ctx, rt.taskID, sdk.TaskStatusCompleted, 100, output, "")
}

func (rt *TaskRuntime) Fail(ctx context.Context, taskErr *TaskError) error {
	msg := taskErr.Message
	if taskErr.Type != "" {
		msg = fmt.Sprintf("[%s] %s", taskErr.Type, msg)
	}
	rt.logger.Warn("task_failed", "task_id", rt.taskID, "error_type", taskErr.Type, "error", msg)
	userMsg := sanitizeTaskMessage(taskErr)
	return rt.g.updateHostTask(ctx, rt.taskID, sdk.TaskStatusFailed, 0, nil, userMsg)
}

func sanitizeTaskMessage(taskErr *TaskError) string {
	if taskErr == nil {
		return ""
	}
	msg := taskErr.Message
	if strings.Contains(msg, "rpc error:") {
		if desc := extractGRPCDesc(msg); desc != "" {
			return desc
		}
		return userFriendlyFallback(taskErr.Type)
	}
	if strings.Contains(msg, "upstream 转发失败") {
		return userFriendlyFallback(taskErr.Type)
	}
	if taskErr.Type == "invalid_request" {
		return msg
	}
	return userFriendlyFallback(taskErr.Type)
}

func userFriendlyFallback(errType string) string {
	switch errType {
	case "rate_limited":
		return "当前请求过多，请稍后重试"
	case "auth_error":
		return "账号认证失败，请联系管理员"
	default:
		return "请求暂时无法完成，请稍后重试"
	}
}

func extractGRPCDesc(s string) string {
	const prefix = "desc = "
	if i := strings.Index(s, prefix); i >= 0 {
		return strings.TrimSpace(s[i+len(prefix):])
	}
	return ""
}

// ── ProcessTask 分发入口 ──

func (g *OpenAIGateway) TaskTypes() []string {
	return g.tasks.Types()
}

func (g *OpenAIGateway) ProcessTask(ctx context.Context, task sdk.HostTask) error {
	handler := g.tasks.Get(task.TaskType)
	if handler == nil {
		return fmt.Errorf("不支持的任务类型: %s", task.TaskType)
	}

	logger := g.logger.With("task_id", task.ID, "task_type", task.TaskType)

	// Fetch full task from core to get Execution and Attempts (gRPC only sends minimal fields).
	full, err := g.getHostTask(ctx, 0, task.ID)
	if err == nil && full != nil {
		task.Attempts = full.Attempts
		task.Execution = full.Execution
	}

	if task.Attempts > 1 {
		logger.Info("task_redispatch", "attempts", task.Attempts)
	} else {
		logger.Info("task_start")
	}

	if err := g.updateHostTask(ctx, task.ID, sdk.TaskStatusProcessing, 10, nil, ""); err != nil {
		return err
	}

	rt := &TaskRuntime{g: g, taskID: task.ID, logger: logger}
	if err := handler.Execute(ctx, g, task, rt); err != nil {
		logger.Error("task_execute_failed", sdk.LogFieldError, err)
		return err
	}

	logger.Info("task_completed")
	return nil
}

// ── 创建任务 ──

func imageTaskLocation(reqPath string, taskID string) string {
	if strings.HasPrefix(reqPath, "/images/") {
		return "/images/tasks?task_id=" + url.QueryEscape(taskID)
	}
	return "/v1/images/tasks?task_id=" + url.QueryEscape(taskID)
}

// isTaskExecution 检测当前请求是否由 ProcessTask 通过 gateway.forward 发起（递归守卫）。
func isTaskExecution(headers http.Header) bool {
	return headers.Get(taskExecHeader) == "true"
}

// ── Task HTTP 查询 ──

func imageTaskIDFromRequest(req *providerRequest) string {
	if req == nil {
		return ""
	}
	if qs := req.Headers.Get("X-Forwarded-Query"); qs != "" {
		if values, err := url.ParseQuery(qs); err == nil {
			if taskID := strings.TrimSpace(values.Get("task_id")); taskID != "" {
				return taskID
			}
		}
	}
	if len(req.Body) == 0 {
		return ""
	}
	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return ""
	}
	return stringIDFromAny(body["task_id"])
}

// ── helpers ──

func isNumeric(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(s) > 0
}

func externalTaskID(task *sdk.HostTask) string {
	if task == nil {
		return ""
	}
	if task.PublicTaskID != "" {
		return task.PublicTaskID
	}
	return strconv.FormatInt(task.ID, 10)
}

func stringIDFromAny(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v > 0 && v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
	case protocol.JSONNumber:
		return strings.TrimSpace(v.String())
	}
	return ""
}
