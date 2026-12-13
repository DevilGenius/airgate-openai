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
	index                  int64
	id, kind, name, callID string
	value                  strings.Builder
	done                   bool
}

func (d *oauthDocument) observe(kind string, data []byte) error {
	switch kind {
	case "response.output_item.done":
		d.completed.collect(data)
		if d.completed.err != nil {
			return d.completed.err
		}
	case "response.output_item.added", "response.output_text.delta", "response.function_call_arguments.delta", "response.function_call_arguments.done":
	default:
		return nil
	}
	e := gjson.ParseBytes(data)
	item := e.Get("item")
	id, typ := e.Get("item_id").String(), "function_call"
	if item.Exists() {
		id, typ = item.Get("id").String(), item.Get("type").String()
		if typ != "message" && typ != "function_call" {
			return nil
		}
	} else if kind == "response.output_text.delta" {
		typ = "message"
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
		d.bytes += len(draft.callID) + len(draft.name)
		delta = item.Get("arguments").String()
	case "response.function_call_arguments.done":
		args := e.Get("arguments").String()
		if !strings.HasPrefix(args, draft.value.String()) {
			return errors.New("conflicting OAuth function arguments")
		}
		delta = args[draft.value.Len():]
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
	snapshot := gjson.GetBytes(data, "response")
	if !snapshot.IsObject() {
		return nil, errors.New("missing OAuth terminal document")
	}
	for _, draft := range d.drafts {
		if draft.done || draft.value.Len() == 0 {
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
			if draft.callID == "" || draft.name == "" || !jsontext.Value(draft.value.String()).IsValid() {
				return nil, errors.New("incomplete OAuth function call")
			}
			item["name"], item["call_id"], item["arguments"] = draft.name, draft.callID, draft.value.String()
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
	return []byte(gjson.GetBytes(data, "response").Raw), nil
}
