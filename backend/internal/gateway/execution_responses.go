package gateway

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"

	"github.com/DevilGenius/airgate-sdk/protocol"
)

// Decode only the fields owned by Responses policy. Leave vendor extensions,
// schema numbers and unrelated top-level controls on their original wire path.
func prepareNativeResponses(fields map[string]jsontext.Value, headers http.Header, session openAISessionResolution, codex bool) error {
	data := make(map[string]any)
	keys := []string{"input", "instructions", "tools", "previous_response_id", "prompt_cache_key", "service_tier"}
	strict := codex || strings.EqualFold(headers.Get(codexResponsesLiteHeader), "true")
	if strict {
		keys = append(keys, "client_metadata", "parallel_tool_calls", "reasoning", "reasoning_effort", "include", "text")
	}
	opts := responsesNormalizeOptions{strictCodex: strict, finalize: true, headers: headers}
	var keptTools bool
	for _, key := range keys {
		if raw := fields[key]; raw != nil {
			if key == "tools" && unchangedNativeTools(raw) {
				keptTools = true
				continue
			}
			if key == "input" && unchangedNativeInput(raw, opts) {
				// Keep the original field out of the mutable policy map. The
				// scanner has already ruled out orphan outputs and input edits.
				continue
			}
			var value any
			if err := json.Unmarshal(raw, &value, protocol.PreserveNumbers()); err != nil {
				return err
			}
			data[key] = value
		}
	}
	text, shorthand := data["input"].(string)
	if shorthand {
		data["input"] = []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": text}}}}
	}
	// Resolve continuation before the final policy pass: an anchored output
	// need not replay the originating call in the current turn.
	if strings.TrimSpace(jsonString(data["previous_response_id"])) == "" {
		delete(data, "previous_response_id")
		if session.PreviousRespID != "" && requestNeedsPreviousResponseID(data) {
			data["previous_response_id"] = session.PreviousRespID
		}
	}
	if key, ok := data["prompt_cache_key"].(string); ok {
		delete(data, "prompt_cache_key")
		if key = upstreamPromptCacheKey(key); key != "" {
			data["prompt_cache_key"] = key
		}
	}
	applySessionFields(data, session)
	if override := normalizeOpenAIWireServiceTier(headers.Get("X-Airgate-Service-Tier")); override != "" {
		data["service_tier"] = override
	} else if tier := strings.TrimSpace(jsonString(data["service_tier"])); tier == "" || strings.EqualFold(tier, "auto") {
		data["service_tier"] = defaultServiceTier
	} else if normalized := normalizeOpenAIWireServiceTier(tier); normalized != "" {
		data["service_tier"] = normalized
	}
	if raw, ok := data["tools"]; ok && raw != nil {
		if _, ok := raw.([]any); !ok {
			return errors.New("tools must be an array")
		}
	}
	changes := normalizeResponsesFields(data, opts)
	if codex {
		tools, _ := data["tools"].([]any)
		if err := nativeCodexDefaults(data, keptTools || len(tools) > 0); err != nil {
			return err
		}
	}
	// Prompt Cache 依赖稳定的输入前缀；prompt_cache_key 相同不能抵消工具 Schema 的字段顺序变化。
	// input 和 tools 必须独立判断：未修改的保留客户端原文，不能因另一字段变化而重新排序。
	// json/v2 默认不保证 map 键序；改写时必须在这里用 Deterministic(true)，外层序列化
	// 不会重排已经编码的 jsontext.Value。回归测试：TestNativeResponsesStablePromptFields。
	for _, key := range keys {
		if (key == "tools" && !changes.tools) || (key == "input" && !changes.input && !shorthand) {
			continue
		}
		value, ok := data[key]
		if !ok {
			delete(fields, key)
			continue
		}
		raw, err := json.Marshal(value, json.Deterministic(true))
		if err != nil {
			return err
		}
		fields[key] = raw
	}
	fields["store"] = jsontext.Value(`false`)
	return nil
}

// Only the built-in Codex endpoints require these defaults. In particular,
// never overwrite a client's include selectors or explicit parallel=false.
func nativeCodexDefaults(data map[string]any, hasTools bool) error {
	if hasTools && data["parallel_tool_calls"] == nil {
		data["parallel_tool_calls"] = true
	}
	if data["instructions"] == nil {
		data["instructions"] = ""
	}
	if data["text"] == nil {
		data["text"] = map[string]any{}
	}
	if text, ok := data["text"].(map[string]any); ok && text["verbosity"] == nil {
		text["verbosity"] = "medium"
	}
	if data["reasoning"] == nil && data["reasoning_effort"] != nil {
		data["reasoning"] = map[string]any{}
	}
	if reasoning, ok := data["reasoning"].(map[string]any); ok {
		if reasoning["effort"] == nil && data["reasoning_effort"] != nil {
			reasoning["effort"] = data["reasoning_effort"]
		}
		delete(data, "reasoning_effort")
		if reasoning["summary"] == nil {
			reasoning["summary"] = "auto"
		}
	}
	include, ok := data["include"].([]any)
	if !ok && data["include"] != nil {
		return errors.New("include must be an array")
	}
	for _, value := range include {
		if value == "reasoning.encrypted_content" {
			return nil
		}
	}
	data["include"] = append(include, "reasoning.encrypted_content")
	return nil
}

func nativeProtocolHeaders(raw map[string]string) http.Header {
	h := make(http.Header)
	for _, key := range []string{"x-airgate-service-tier", codexResponsesLiteHeader, codexBetaFeaturesHeader, "originator", "session-id", "session_id", "x-session-id", "conversation-id", "conversation_id", "x-codex-turn-metadata"} {
		if value := raw[strings.ToLower(key)]; value != "" {
			h.Set(key, value)
		}
	}
	return h
}
