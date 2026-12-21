package gateway

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"strings"
)

// This is a proof that the existing policy would leave input alone, not a
// second repair implementation. Ambiguous items and any required edits go to
// normalizeResponsesFields. bytes.Buffer lets jsontext skip payloads in place.
func unchangedResponsesEnvelope(body []byte, opts responsesNormalizeOptions) bool {
	if opts.strictCodex && responsesLiteEnabled(nil, opts) {
		return false
	}
	d := jsontext.NewDecoder(bytes.NewBuffer(body))
	if !takeDelimiter(d, '{') {
		return false
	}
	seenInput := false
	for d.PeekKind() != '}' {
		key, err := d.ReadToken()
		if err != nil || key.Kind() != '"' {
			return false
		}
		switch key.String() {
		case "input":
			if !unchangedResponsesHistory(d, opts) {
				return false
			}
			seenInput = true
			continue
		case "client_metadata":
			if opts.strictCodex {
				return false // may enable the Lite policy
			}
		case "tools":
			if opts.finalize {
				return false // top-level definitions need a separate policy pass
			}
		}
		if d.SkipValue() != nil {
			return false
		}
	}
	return seenInput && takeDelimiter(d, '}') && endOfJSON(d)
}

func takeDelimiter(d *jsontext.Decoder, kind jsontext.Kind) bool {
	t, err := d.ReadToken()
	return err == nil && t.Kind() == kind
}

func endOfJSON(d *jsontext.Decoder) bool {
	_, err := d.ReadToken()
	return err == io.EOF
}

// Only accept already canonical definitions. Missing names, wrapped Chat
// functions, empty namespaces and other repairs go through the full policy.
// The schema can be much larger than the entire set of declaration headers.
type responseToolHeader struct {
	Type  string               `json:"type"`
	Name  string               `json:"name"`
	Tools []responseToolHeader `json:"tools"`
}

func canonicalToolHeaders(tools []responseToolHeader) bool {
	for i := range tools {
		t := &tools[i]
		if t.Type == "" || t.Type != strings.TrimSpace(t.Type) {
			return false
		}
		switch t.Type {
		case "function", "custom", "namespace":
			if strings.TrimSpace(t.Name) == "" {
				return false
			}
			if t.Type == "namespace" && !canonicalToolHeaders(t.Tools) {
				return false
			}
		}
	}
	return len(tools) > 0
}

func unchangedNativeTools(raw jsontext.Value) bool {
	var tools []responseToolHeader
	return raw.Kind() == '[' && json.Unmarshal(raw, &tools) == nil && canonicalToolHeaders(tools)
}

func unchangedNativeInput(raw jsontext.Value, opts responsesNormalizeOptions) bool {
	if raw.Kind() != '[' {
		return false
	}
	d := jsontext.NewDecoder(bytes.NewBuffer(raw))
	return unchangedResponsesHistory(d, opts) && endOfJSON(d)
}

// Keep the common type labels as constants rather than allocating a string
// for every historical item. Noncanonical spellings still use policy trimming.
func historyItemType(token jsontext.Token) string {
	switch token.String() {
	case "message":
		return "message"
	case "reasoning":
		return "reasoning"
	case "function_call":
		return "function_call"
	case "function_call_output":
		return "function_call_output"
	default:
		return strings.TrimSpace(token.String())
	}
}

func unchangedResponsesHistory(d *jsontext.Decoder, opts responsesNormalizeOptions) bool {
	if !takeDelimiter(d, '[') {
		return false
	}
	var calls map[string]struct{}
	for d.PeekKind() != ']' {
		if !takeDelimiter(d, '{') {
			return false
		}
		var kind, id, callID string
		var summary, named, arguments bool
		for d.PeekKind() != '}' {
			key, err := d.ReadToken()
			if err != nil || key.Kind() != '"' {
				return false
			}
			switch k := key.String(); k {
			case "type", "role", "id", "call_id", "name":
				if k == "id" && opts.strictCodex {
					return false
				}
				v, err := d.ReadToken()
				if err != nil || v.Kind() != '"' {
					return false
				}
				switch k {
				case "type":
					kind = historyItemType(v)
				case "role":
					if strings.EqualFold(strings.TrimSpace(v.String()), "system") {
						return false
					}
				case "id":
					id = v.String()
					if id == "" {
						return false
					}
				case "call_id":
					callID = strings.TrimSpace(v.String())
				case "name":
					named = strings.TrimSpace(v.String()) != ""
				}
				continue
			case "summary":
				summary = true
			case "arguments":
				arguments = d.PeekKind() == '"'
			}
			if d.SkipValue() != nil {
				return false
			}
		}
		if !takeDelimiter(d, '}') || id != "" && !isValidResponsesInputItemIDForType(kind, id) {
			return false
		}
		if kind == "reasoning" && (!summary || strings.HasPrefix(id, "rs_")) {
			return false
		}
		if !opts.finalize {
			continue
		}
		// Only locally paired calls can bypass continuation inference. Orphans,
		// server-owned items and embedded tools need the complete policy.
		switch kind {
		case "", "message", "reasoning":
		case "function_call":
			if callID == "" || !named || !arguments {
				return false
			}
			if calls == nil {
				calls = make(map[string]struct{})
			}
			calls[callID] = struct{}{}
		case "function_call_output":
			if _, paired := calls[callID]; !paired {
				return false
			}
		default:
			return false
		}
	}
	return takeDelimiter(d, ']')
}
