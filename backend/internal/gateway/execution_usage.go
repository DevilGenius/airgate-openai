package gateway

import (
	"encoding/json"
	"errors"
	"strconv"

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
	tier  string
	usage apiTokenUsage
}

type usageEnvelope struct {
	Usage    json.RawMessage `json:"usage"`
	Tier     string          `json:"service_tier"`
	Response json.RawMessage `json:"response"`
}

func nativeAPIUsage(data []byte, iface protocol.ID) (*metering.Measurement, error) {
	var meter apiMeter
	return meter.observe(data, iface)
}

func (meter *apiMeter) observe(data []byte, iface protocol.ID) (*metering.Measurement, error) {
	var envelope usageEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	previousTier := meter.tier
	if envelope.Tier != "" {
		meter.tier = envelope.Tier
	}
	if len(envelope.Response) > 0 && string(envelope.Response) != "null" {
		var nested usageEnvelope
		if err := json.Unmarshal(envelope.Response, &nested); err != nil {
			return nil, err
		}
		if len(nested.Response) > 0 && string(nested.Response) != "null" {
			return nil, errors.New("nested response envelope")
		}
		if nested.Tier != "" {
			meter.tier = nested.Tier
		}
		if len(nested.Usage) > 0 {
			envelope.Usage = nested.Usage
		}
	}
	u := &meter.usage
	if len(envelope.Usage) == 0 || string(envelope.Usage) == "null" {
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
	for _, value := range []*int64{inDetails.Audio, inDetails.Image, outDetails.Audio, outDetails.Image} {
		if value != nil && *value != 0 {
			return nil, errors.New("media usage cannot be priced with the token-only scheme")
		}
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
	// The API does not separately bill cache writes. Do not create a synthetic
	// zero-only measurement when the provider reported no usable counters.
	if input == nil && output == nil && inDetails.Cached == nil && outDetails.Reasoning == nil && u.Total == nil {
		return nil, nil
	}
	tier := meter.tier
	if tier == "" {
		tier = defaultServiceTier
	}
	var write *int64
	if input != nil || output != nil || inDetails.Cached != nil {
		write = new(int64)
	}
	m, err := NormalizeTokenObservation(TokenObservation{Input: input, Output: output, CacheRead: inDetails.Cached, CacheWrite: write, Reasoning: outDetails.Reasoning, ServiceTier: tier})
	if err != nil {
		return nil, err
	}
	if u.Total != nil && (derived || (input == nil && output == nil)) {
		m.Items[0].Attributes["total_tokens"] = strconv.FormatInt(*u.Total, 10)
	}
	m.Scheme = nativeTokenScheme
	m.Complete = m.Complete && !derived
	return &m, nil
}
