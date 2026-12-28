package gateway

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
)

const defaultServiceTier = generation.DefaultServiceTier

type apiTokenDetails struct {
	Cached    *int64 `json:"cached_tokens"`
	Reasoning *int64 `json:"reasoning_tokens"`
	Audio     *int64 `json:"audio_tokens"`
	Image     *int64 `json:"image_tokens"`
}

type apiTokenUsage struct {
	Total             *int64          `json:"total_tokens"`
	Input             *int64          `json:"input_tokens"`
	Output            *int64          `json:"output_tokens"`
	Prompt            *int64          `json:"prompt_tokens"`
	Completion        *int64          `json:"completion_tokens"`
	InputDetails      apiTokenDetails `json:"input_tokens_details"`
	OutputDetails     apiTokenDetails `json:"output_tokens_details"`
	PromptDetails     apiTokenDetails `json:"prompt_tokens_details"`
	CompletionDetails apiTokenDetails `json:"completion_tokens_details"`
}

// One meter per response. Streaming counters are cumulative snapshots: merge
// present fields, never sum chunks or forget a tier reported on an earlier one.
type apiMeter struct {
	requestedTier string
	tier          string
	usage         apiTokenUsage
	seenTools     map[string]bool
	toolCounts    map[string]int
	imageSize     string
}

type usageFields struct {
	Usage jsontext.Value `json:"usage"`
	Tier  string         `json:"service_tier"`
}

func (u usageFields) hasUsage() bool {
	return len(u.Usage) > 0 && string(u.Usage) != "null"
}

// Decode the outer and nested counters with the event itself. Only retain the
// small usage object; copying response.output here can duplicate the full reply.
type usageEnvelope struct {
	usageFields
	Response *struct {
		usageFields
		responseStop
		Response jsontext.Value `json:"response"`
	} `json:"response"`
}

// Empty kind denotes a buffered Responses document. Retain only identities,
// never image payloads; the terminal snapshot may repeat or omit done items.
func (meter *apiMeter) observeTools(kind string, data []byte, result *execution.Result) {
	var output gjson.Result
	root := gjson.Parse(readOnlyBytesString(data))
	switch kind {
	case "response.output_item.done":
		meter.observeTool(root.Get("item"), root.Get("output_index").Int())
	case "":
		output = root.Get("output")
	case "response.completed", "response.done", "response.incomplete", "response.failed":
		output = root.Get("response.output")
	default:
		return
	}
	if output.IsArray() {
		var index int64
		output.ForEach(func(_, item gjson.Result) bool {
			meter.observeTool(item, index)
			index++
			return true
		})
	}
	if len(meter.toolCounts) == 0 {
		return
	}
	if result.Usage == nil {
		// Do not invent zero token counts when a tool precedes usage or
		// when the final provider document has no token counters.
		result.Usage = &metering.Measurement{Scheme: nativeTokenScheme, Version: 1, Items: []metering.Item{{Dimensions: map[string]string{}, Attributes: map[string]string{}}}}
	}
	meter.addTools(result.Usage)
}

func (meter *apiMeter) addTools(m *metering.Measurement) {
	for d, n := range meter.toolCounts {
		m.Items[0].Dimensions[d] = strconv.Itoa(n)
	}
	if meter.imageSize != "" {
		m.Items[0].Attributes["image_size"] = meter.imageSize
	}
}

func (meter *apiMeter) observeTool(item gjson.Result, index int64) {
	if status := item.Get("status").String(); status != "" && status != "completed" {
		return
	}
	if failure := item.Get("error"); failure.Exists() && failure.Type != gjson.Null {
		return
	}
	var dimension string
	switch item.Get("type").String() {
	case "image_generation_call":
		dimension = metering.OutputImages
	case "web_search_call":
		dimension = metering.SearchRequests
	case "file_search_call":
		dimension = metering.FileSearchRequests
	case "code_interpreter_call":
		dimension = metering.CodeInterpreterCalls
	case "mcp_call":
		dimension = metering.MCPCalls
	default:
		return
	}
	if meter.seenTools == nil {
		meter.seenTools = map[string]bool{}
		meter.toolCounts = map[string]int{}
	}
	// A sparse terminal snapshot can omit an ID present on item.done (or
	// vice versa). Only consult position as a fallback for anonymous items.
	id := firstNonEmptyString(item.Get("id").String(), item.Get("call_id").String())
	pos := dimension + "#" + strconv.FormatInt(index, 10)
	key := dimension + ":" + id
	if id == "" {
		key = pos
	}
	if meter.seenTools[key] {
		return
	}
	if dimension == metering.OutputImages {
		ok, size := collectImageGenCallSummaryFromItem(item)
		if !ok {
			return
		}
		if meter.imageSize == "" {
			meter.imageSize = strings.Clone(normalizeImagesResponseSize(size))
		}
	}
	if id == "" {
		meter.seenTools["anonymous:"+pos] = true
	} else if meter.seenTools["anonymous:"+pos] {
		delete(meter.seenTools, "anonymous:"+pos)
		meter.seenTools[key] = true
		return
	}
	meter.seenTools[pos], meter.seenTools[key] = true, true
	meter.toolCounts[dimension]++
}

// Merge observations before classifying any terminal event, including failures.
// Frames without a new snapshot must not erase the previous measurement.
func (meter *apiMeter) updateUsage(result *execution.Result, envelope usageEnvelope, iface protocol.ID) error {
	usage, err := meter.measure(envelope, iface)
	if err == nil && usage != nil {
		result.Usage = usage
	}
	return err
}

func (meter *apiMeter) measure(envelope usageEnvelope, iface protocol.ID) (*metering.Measurement, error) {
	previousTier := meter.tier
	if envelope.Tier != "" {
		meter.tier = envelope.Tier
	}
	if nested := envelope.Response; nested != nil {
		if len(nested.Response) > 0 && string(nested.Response) != "null" {
			return nil, errors.New("nested response envelope")
		}
		if nested.Tier != "" {
			meter.tier = nested.Tier
		}
		if nested.hasUsage() {
			envelope.Usage = nested.Usage
		}
	}
	u := &meter.usage
	if !envelope.hasUsage() {
		if meter.tier == previousTier {
			return nil, nil
		}
	} else {
		// Never reconstruct a missing side from a previous frame's stale total.
		u.Total = nil
		if err := json.Unmarshal(envelope.Usage, u); err != nil {
			return nil, err
		}
	}
	input, output, inDetails, outDetails := u.Input, u.Output, u.InputDetails, u.OutputDetails
	if iface == "chat" {
		input, output, inDetails, outDetails = u.Prompt, u.Completion, u.PromptDetails, u.CompletionDetails
	}
	// A total plus exactly one side determines the other. Never split a
	// total alone between different input and output rates.
	if u.Total != nil && *u.Total < 0 {
		return nil, errors.New("negative total token count")
	}
	derived := false
	if u.Total != nil && (input == nil) != (output == nil) {
		known := input
		if known == nil {
			known = output
		}
		if *known < 0 || *known > *u.Total {
			return nil, errors.New("inconsistent total token count")
		}
		rest := *u.Total - *known
		if input == nil {
			input = &rest
		} else {
			output = &rest
		}
		derived = true
	}
	// Media details are subsets of the provider's totals, not additional
	// input/output buckets. Cached tokens may overlap either subset.
	for _, side := range []struct{ total, audio, image *int64 }{{input, inDetails.Audio, inDetails.Image}, {output, outDetails.Audio, outDetails.Image}} {
		var observed int64
		for _, count := range []*int64{side.audio, side.image} {
			if count != nil {
				if *count < 0 || side.total != nil && *count > *side.total-observed {
					return nil, errors.New("invalid media token subset")
				}
				observed += *count
			}
		}
	}
	// The API does not separately bill cache writes. Do not create a synthetic
	// zero-only measurement when the provider reported no usable counters.
	if input == nil && output == nil && inDetails.Cached == nil && outDetails.Reasoning == nil && u.Total == nil && inDetails.Audio == nil && inDetails.Image == nil && outDetails.Audio == nil && outDetails.Image == nil {
		return nil, nil
	}
	tier := meter.tier
	if tier == "" {
		tier = normalizeOpenAIWireServiceTier(meter.requestedTier)
	}
	if tier == "" {
		tier = defaultServiceTier
	}
	var write *int64
	if input != nil || output != nil || inDetails.Cached != nil {
		write = new(int64)
	}
	// Chat and Responses providers may omit cached_tokens on a cache miss.
	// Default only this snapshot so later stream frames can report a hit.
	cached := inDetails.Cached
	if cached == nil && input != nil {
		cached = new(int64)
	}
	m, err := NormalizeTokenObservation(TokenObservation{Input: input, Output: output, CacheRead: cached, CacheWrite: write, Reasoning: outDetails.Reasoning, ServiceTier: tier})
	if err != nil {
		return nil, err
	}
	if u.Total != nil && (derived || (input == nil && output == nil)) {
		m.Items[0].Attributes["total_tokens"] = strconv.FormatInt(*u.Total, 10)
	}
	for name, count := range map[string]*int64{metering.InputAudioTokens: inDetails.Audio, metering.OutputAudioTokens: outDetails.Audio, metering.InputImageTokens: inDetails.Image, metering.OutputImageTokens: outDetails.Image} {
		if count != nil {
			m.Items[0].Attributes[name] = strconv.FormatInt(*count, 10)
		}
	}
	meter.addTools(&m)
	m.Scheme = nativeTokenScheme
	m.Complete = m.Complete && !derived
	return &m, nil
}
