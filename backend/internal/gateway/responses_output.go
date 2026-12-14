package gateway

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"sort"

	sdk "github.com/DevilGenius/airgate-sdk/sdkgo"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type completedResponseOutputItem struct {
	index int64
	id    string
	raw   jsontext.Value
}

// responsesOutputAccumulator retains complete output_item.done payloads. Codex
// can send an empty terminal output even after emitting reasoning ciphertext.
// Retained items are bounded independently of cumulative stream traffic.
type responsesOutputAccumulator struct {
	items   []completedResponseOutputItem
	byID    map[string]int
	byIndex map[int64]int
	bytes   int
	err     error
}

func (a *responsesOutputAccumulator) apply(eventType string, data []byte) []byte {
	if a.err != nil {
		return nil
	}
	switch eventType {
	case "response.output_item.done":
		a.collect(data)
	case "response.completed", "response.done", "response.incomplete":
		data = a.complete(data)
	}
	if a.err == nil {
		a.err = checkResponseEvent(data)
	}
	return data
}

// Preserve upstream SSE metadata verbatim unless a sparse terminal document
// needs completed items restored. WS messages also arrive framed as SSE here.
func (a *responsesOutputAccumulator) streamFrame(kind string, data, frame []byte) ([]byte, error) {
	switch kind {
	case "response.output_item.done":
		a.collect(data)
		return frame, a.err
	case "response.completed", "response.done", "response.incomplete":
	default:
		return frame, nil
	}
	patched := a.complete(data)
	if a.err != nil || bytes.Equal(data, patched) {
		return frame, a.err
	}
	if bytes.Contains(frame, data) {
		return bytes.Replace(frame, data, patched, 1), nil
	}
	return replaceSSEPayload(frame, patched)
}

// Replace only data fields; keep event IDs, comments and other SSE metadata.
func replaceSSEPayload(frame, patched []byte) ([]byte, error) {
	// A multi-line SSE event can span more than one data: field.
	if err := (*jsontext.Value)(&patched).Compact(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for line := range bytes.SplitAfterSeq(frame, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data:")) {
			out.Write(line)
		} else if patched != nil {
			out.WriteString("data: ")
			out.Write(patched)
			out.WriteByte('\n')
			patched = nil
		}
	}
	return out.Bytes(), nil
}

func (a *responsesOutputAccumulator) collect(data []byte) {
	item := gjson.GetBytes(data, "item")
	if !item.IsObject() {
		return
	}
	entry := completedResponseOutputItem{index: -1, id: item.Get("id").String(), raw: jsontext.Value(item.Raw)}
	if index := gjson.GetBytes(data, "output_index"); index.Type == gjson.Number && index.Int() >= 0 {
		entry.index = index.Int()
	}
	if a.byID == nil {
		a.byID = make(map[string]int)
		a.byIndex = make(map[int64]int)
	}
	position, exists := a.byID[entry.id]
	if !exists && entry.index >= 0 {
		position, exists = a.byIndex[entry.index]
	}
	nextBytes := a.bytes + len(entry.raw)
	if exists {
		nextBytes -= len(a.items[position].raw)
	}
	if nextBytes > sdk.MaxBufferedResponseBytes {
		a.err = errResponseTooLarge
		return
	}
	a.bytes = nextBytes
	if exists {
		previous := a.items[position]
		delete(a.byID, previous.id)
		delete(a.byIndex, previous.index)
		a.items[position] = entry
	} else {
		position = len(a.items)
		a.items = append(a.items, entry)
	}
	if entry.id != "" {
		a.byID[entry.id] = position
	}
	if entry.index >= 0 {
		a.byIndex[entry.index] = position
	}
}

func (a *responsesOutputAccumulator) complete(data []byte) []byte {
	if len(a.items) == 0 || !gjson.GetBytes(data, "response").IsObject() {
		return data
	}
	snapshot := gjson.GetBytes(data, "response.output").Array()
	output := make([]jsontext.Value, len(snapshot))
	byID := make(map[string]int, len(snapshot))
	for index, item := range snapshot {
		output[index] = jsontext.Value(item.Raw)
		if id := item.Get("id").String(); id != "" {
			byID[id] = index
		}
	}
	var missing []completedResponseOutputItem
	changed := false
	for _, item := range a.items {
		position, exists := byID[item.id]
		// ID-less items can only be reconciled by index and type. Never replace
		// a different identified item when a partial snapshot has shifted slots.
		if !exists && item.index >= 0 && item.index < int64(len(snapshot)) {
			candidate := snapshot[item.index]
			if (item.id == "" || candidate.Get("id").String() == "") &&
				candidate.Get("type").String() == gjson.GetBytes(item.raw, "type").String() {
				position, exists = int(item.index), true
			}
		}
		if !exists {
			missing = append(missing, item)
			continue
		}
		if patched := mergeCompletedResponseItem(output[position], item.raw); patched != nil {
			output[position] = patched
			changed = true
		}
	}
	if !changed && len(missing) == 0 {
		return data
	}
	sort.SliceStable(missing, func(i, j int) bool {
		if missing[i].index < 0 {
			return false
		}
		return missing[j].index < 0 || missing[i].index < missing[j].index
	})
	merged := make([]jsontext.Value, 0, len(output)+len(missing))
	position := 0
	for _, item := range missing {
		for position < len(output) && (item.index < 0 || int64(len(merged)) < item.index) {
			merged = append(merged, output[position])
			position++
		}
		merged = append(merged, item.raw)
	}
	merged = append(merged, output[position:]...)
	encodedBytes := 2 + max(0, len(merged)-1)
	for _, item := range merged {
		encodedBytes += len(item)
	}
	response := gjson.GetBytes(data, "response")
	if len(response.Raw)-len(response.Get("output").Raw)+encodedBytes > sdk.MaxBufferedResponseBytes {
		a.err = errResponseTooLarge
		return nil
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return data
	}
	patched, err := sjson.SetRawBytes(data, "response.output", encoded)
	if err != nil {
		return data
	}
	return patched
}

// The terminal snapshot wins for existing fields. Only restore missing fields
// (or empty ciphertext) from the completed item; leave encrypted bytes opaque.
func mergeCompletedResponseItem(snapshot, completed jsontext.Value) jsontext.Value {
	var fields, source map[string]jsontext.Value
	if json.Unmarshal(snapshot, &fields) != nil || fields == nil || json.Unmarshal(completed, &source) != nil {
		return nil
	}
	changed := false
	for key, value := range source {
		current, exists := fields[key]
		if exists {
			recoverEmpty := key == "encrypted_content" || key == "result" && gjson.GetBytes(completed, "type").String() == "image_generation_call"
			if !recoverEmpty || gjson.ParseBytes(current).String() != "" || gjson.ParseBytes(value).String() == "" {
				continue
			}
		}
		fields[key] = value
		changed = true
	}
	if !changed {
		return nil
	}
	patched, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return patched
}
