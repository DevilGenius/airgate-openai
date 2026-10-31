package gateway

import (
	"encoding/json"
	"errors"

	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

type apiTokenDetails struct {
	Cached    *int64 `json:"cached_tokens"`
	Reasoning *int64 `json:"reasoning_tokens"`
	Audio     *int64 `json:"audio_tokens"`
	Image     *int64 `json:"image_tokens"`
}

type apiTokenUsage struct {
	Input             *int64          `json:"input_tokens"`
	Output            *int64          `json:"output_tokens"`
	Prompt            *int64          `json:"prompt_tokens"`
	Completion        *int64          `json:"completion_tokens"`
	InputDetails      apiTokenDetails `json:"input_tokens_details"`
	OutputDetails     apiTokenDetails `json:"output_tokens_details"`
	PromptDetails     apiTokenDetails `json:"prompt_tokens_details"`
	CompletionDetails apiTokenDetails `json:"completion_tokens_details"`
}

func nativeAPIUsage(data []byte, iface protocol.ID) (*metering.Measurement, error) {
	return nativeAPIUsageDepth(data, iface, 0)
}

func nativeAPIUsageDepth(data []byte, iface protocol.ID, depth int) (*metering.Measurement, error) {
	if depth > 1 {
		return nil, errors.New("nested response envelope")
	}
	var envelope struct {
		Usage    *apiTokenUsage  `json:"usage"`
		Tier     string          `json:"service_tier"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	if len(envelope.Response) > 0 && string(envelope.Response) != "null" {
		return nativeAPIUsageDepth(envelope.Response, iface, depth+1)
	}
	if envelope.Usage == nil {
		return nil, nil
	}
	u := envelope.Usage
	input, output, inDetails, outDetails := u.Input, u.Output, u.InputDetails, u.OutputDetails
	if iface == "chat" {
		input, output, inDetails, outDetails = u.Prompt, u.Completion, u.PromptDetails, u.CompletionDetails
	}
	for _, value := range []*int64{inDetails.Audio, inDetails.Image, outDetails.Audio, outDetails.Image} {
		if value != nil && *value != 0 {
			return nil, errors.New("media usage cannot be priced with the token-only scheme")
		}
	}
	// This API template has no separately billable cache-write dimension. It is
	// explicitly zero, unlike omitted total/cache-read observations (unknown).
	zero := int64(0)
	m, err := NormalizeTokenObservation(TokenObservation{Input: input, Output: output, CacheRead: inDetails.Cached, CacheWrite: &zero, Reasoning: outDetails.Reasoning, ServiceTier: envelope.Tier})
	if err != nil {
		return nil, err
	}
	m.Scheme = nativeTokenScheme
	switch envelope.Tier {
	case "default", "priority", "flex", "scale":
	default:
		m.Complete = false
	}
	return &m, nil
}
