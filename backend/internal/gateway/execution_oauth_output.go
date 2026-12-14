package gateway

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"

	"github.com/tidwall/gjson"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"
)

// OAuth always streams Responses upstream. A non-stream client needs a native
// document even when Codex omits output from the terminal event. Completed
// items win over deltas; never reconstruct reasoning or billing fields.
type oauthDocument struct {
	completed responsesOutputAccumulator
	drafts    []*oauthDraft
	bytes     int
}

type oauthDraft struct {
	index                             int64
	id, kind, name, callID, namespace string
	value                             strings.Builder
	partStart                         int // output_text.done is per content part, not per message
	done                              bool
}

func (d *oauthDraft) completeIn(item gjson.Result) bool {
	if !item.Exists() || item.Get("type").String() != d.kind || item.Get("name").String() == "" || item.Get("call_id").String() == "" {
		return false
	}
	switch d.kind {
	case "function_call":
		return item.Get("arguments").Type == gjson.String
	case "custom_tool_call":
		return item.Get("input").Type == gjson.String
	}
	return false
}

func (d *oauthDocument) observe(kind string, data []byte) error {
	switch kind {
	case "response.output_item.done":
		d.completed.collect(data)
		if d.completed.err != nil {
			return d.completed.err
		}
	case "response.output_item.added", "response.output_text.delta", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.output_text.done":
	default:
		return nil
	}
	e := gjson.ParseBytes(data)
	item := e.Get("item")
	id, typ := e.Get("item_id").String(), "function_call"
	if item.Exists() {
		id, typ = item.Get("id").String(), item.Get("type").String()
		if typ != "message" && typ != "function_call" && typ != "custom_tool_call" {
			return nil
		}
	} else if strings.HasPrefix(kind, "response.output_text.") {
		typ = "message"
	} else if strings.HasPrefix(kind, "response.custom_tool_call_input.") {
		typ = "custom_tool_call"
	}
	index := int64(-1)
	if n := e.Get("output_index"); n.Type == gjson.Number {
		index = n.Int()
	}
	var draft *oauthDraft
	for _, v := range d.drafts {
		if id != "" && id == v.id || index >= 0 && index == v.index || id == "" && index < 0 && v.kind == typ && !v.done {
			if draft != nil || v.kind != typ || v.id != "" && id != "" && v.id != id || v.index >= 0 && index >= 0 && v.index != index {
				return errors.New("conflicting OAuth output item")
			}
			draft = v
		}
	}
	if draft == nil {
		if len(d.drafts) >= 1024 {
			return errResponseTooLarge
		}
		draft = &oauthDraft{index: index, kind: typ}
		d.drafts = append(d.drafts, draft)
	}
	if index >= 0 {
		draft.index = index
	}
	if draft.id == "" {
		draft.id = id
		d.bytes += len(id)
	}
	if kind == "response.output_item.done" {
		draft.done = true
		return nil
	}
	if draft.done {
		return errors.New("OAuth delta after item completion")
	}
	var delta string
	switch kind {
	case "response.output_item.added":
		draft.callID, draft.name = item.Get("call_id").String(), item.Get("name").String()
		draft.namespace = item.Get("namespace").String()
		d.bytes += len(draft.callID) + len(draft.name) + len(draft.namespace)
		if typ == "custom_tool_call" {
			delta = item.Get("input").String()
		} else {
			delta = item.Get("arguments").String()
		}
	case "response.function_call_arguments.done", "response.custom_tool_call_input.done", "response.output_text.done":
		field := "arguments"
		if typ == "custom_tool_call" {
			field = "input"
		} else if typ == "message" {
			field = "text"
		}
		args := e.Get(field).String()
		pending := draft.value.String()[draft.partStart:]
		if !strings.HasPrefix(args, pending) {
			return errors.New("conflicting OAuth output completion")
		}
		delta = args[len(pending):]
		if typ == "message" {
			draft.partStart += len(args)
		}
	default:
		delta = e.Get("delta").String()
	}
	d.bytes += len(delta)
	if d.bytes > sdk.MaxBufferedResponseBytes {
		return errResponseTooLarge
	}
	draft.value.WriteString(delta)
	return nil
}

func (d *oauthDocument) finish(data []byte) ([]byte, error) {
	snapshot := gjson.Get(readOnlyBytesString(data), "response")
	if !snapshot.IsObject() {
		return nil, errors.New("missing OAuth terminal document")
	}
	// A terminal call may supply name/call_id and complete arguments even
	// when the stream omitted output_item.added or ended mid-argument.
	output := snapshot.Get("output").Array()
	byID := make(map[string]gjson.Result, len(output))
	for _, item := range output {
		if id := item.Get("id").String(); id != "" {
			byID[id] = item
		}
	}
	for _, draft := range d.drafts {
		if draft.done || draft.value.Len() == 0 {
			continue
		}
		itemSnapshot := byID[draft.id]
		if !itemSnapshot.Exists() && draft.index >= 0 && draft.index < int64(len(output)) {
			candidate := output[draft.index]
			if draft.id == "" || candidate.Get("id").String() == "" {
				itemSnapshot = candidate
			}
		}
		if draft.completeIn(itemSnapshot) {
			continue
		}
		// Unidentified deltas cannot safely be added beside a snapshot of
		// the same kind; it may already contain their complete content.
		if draft.id == "" && draft.index < 0 && snapshot.Get(`output.#(type=="`+draft.kind+`")`).Exists() {
			continue
		}
		item := map[string]any{"type": draft.kind, "status": "completed"}
		if draft.id != "" {
			item["id"] = draft.id
		}
		if draft.kind == "message" {
			item["role"] = "assistant"
			item["content"] = []any{map[string]any{"type": "output_text", "text": draft.value.String(), "annotations": []any{}}}
		} else {
			if draft.callID == "" || draft.name == "" {
				return nil, errors.New("incomplete OAuth tool call")
			}
			item["name"], item["call_id"] = draft.name, draft.callID
			if draft.namespace != "" {
				item["namespace"] = draft.namespace
			}
			if draft.kind == "custom_tool_call" {
				item["input"] = draft.value.String()
			} else {
				if !jsontext.Value(draft.value.String()).IsValid() {
					return nil, errors.New("incomplete OAuth function call")
				}
				item["arguments"] = draft.value.String()
			}
		}
		encoded, err := json.Marshal(map[string]any{"output_index": draft.index, "item": item})
		if err != nil {
			return nil, err
		}
		d.completed.collect(encoded)
		if d.completed.err != nil {
			return nil, d.completed.err
		}
	}
	data = d.completed.complete(data)
	if d.completed.err != nil {
		return nil, d.completed.err
	}
	return []byte(gjson.Get(readOnlyBytesString(data), "response").Raw), nil
}
