package gateway

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
)

// Explicit per-output rate cards only. This scheme never estimates image
// tokens, derives a price from resolution, or triggers an implicit retry.
const imageMeterScheme = "openai.images.outputs"

var (
	imageGenerate = protocol.Interface{Protocol: "images", Operation: taskTypeImageGenerate, Transport: "http"}
	imageEdit     = protocol.Interface{Protocol: "images", Operation: taskTypeImageEdit, Transport: "http"}
)

func imageEndpoint(edit bool, rule execution.BaseURLRule) execution.Endpoint {
	e := execution.Endpoint{Interface: imageGenerate, HTTPPaths: []string{"/v1/images/generations"}, BaseURLRule: rule, MeterScheme: imageMeterScheme, MeterVersion: 1}
	if edit {
		e.Interface = imageEdit
		e.HTTPPaths = []string{"/v1/images/edits"}
	}
	return e
}

func encodeImage(ctx context.Context, req execution.Request, fields map[string]jsontext.Value) ([]byte, string, error) {
	const contentType = "application/json"
	edit := req.Interface == imageEdit
	for field := range fields {
		switch field {
		case "model", "prompt", "n", "size", "quality", "background", "output_format", "stream":
		case "image", "mask", "input_fidelity":
			if !edit {
				return nil, "", errors.New("image edit input requires edits interface")
			}
		default:
			return nil, "", errors.New("unsupported image control")
		}
	}
	var prompt string
	if json.Unmarshal(fields["prompt"], &prompt) != nil || strings.TrimSpace(prompt) == "" {
		return nil, "", errors.New("image prompt required")
	}
	if raw, ok := fields["n"]; ok {
		var n int
		if json.Unmarshal(raw, &n) != nil || n <= 0 {
			return nil, "", errors.New("image count must be positive")
		}
	}
	delete(fields, "stream")
	fields["model"], _ = json.Marshal(req.Model)
	data, err := json.Marshal(fields)
	if !edit || err != nil {
		return data, contentType, err
	}
	parsed, err := parseImagesJSON(data, true)
	if err != nil {
		return nil, "", errors.New("invalid image edit input")
	}
	// Never introduce a secondary network request through an edit reference.
	for _, ref := range append(parsed.Images, parsed.Mask) {
		if ref != "" && !strings.HasPrefix(ref, "data:image/") {
			return nil, "", errors.New("inline image data required")
		}
	}
	data, mime, _, err := buildAPIKeyImagesEditMultipartBodyWithRequest(data, contentType, ctx)
	if err != nil {
		return nil, "", errors.New("invalid inline edit image")
	}
	return data, mime, nil
}

func imageMeasurement(data []byte) (*metering.Measurement, error) {
	var result struct {
		Error *jsontext.Value `json:"error"`
		Data  []struct {
			B64 string `json:"b64_json"`
			URL string `json:"url"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &result) != nil || result.Error != nil || len(result.Data) == 0 {
		return nil, errors.New("missing image output")
	}
	for _, image := range result.Data {
		if strings.TrimSpace(image.B64) == "" && strings.TrimSpace(image.URL) == "" {
			return nil, errors.New("invalid image output")
		}
	}
	return &metering.Measurement{Scheme: imageMeterScheme, Version: 1, Complete: true, Items: []metering.Item{{Dimensions: map[string]string{metering.OutputImages: strconv.Itoa(len(result.Data))}}}}, nil
}
