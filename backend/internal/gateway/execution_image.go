package gateway

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
	"github.com/DevilGenius/airgate-sdk/protocol"
	"github.com/DevilGenius/airgate-sdk/protocol/generation"
)

const imageMeterScheme = "openai.images.outputs"

// The same disjoint buckets used by token meters are observations here.
// A rate card can only charge the delivered image count.
func imageOutputMeter() metering.Scheme {
	return metering.Scheme{
		ID: imageMeterScheme, Version: 1, Dimensions: []string{metering.OutputImages},
		Observations: append(metering.TokenDimensions(), "input_text_tokens", metering.InputImageTokens, "image_size"),
	}
}

// Request-local state. Do not retain the prompt, image data or multipart body.
type imageMeter struct {
	model, size, quality, format string
	edit                         bool
	input                        imagesInputTokenEstimate
}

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

func (m *imageMeter) encode(ctx context.Context, req execution.Request, fields map[string]jsontext.Value) ([]byte, string, error) {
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
	if err != nil {
		return nil, "", err
	}
	parsed, err := parseImagesJSON(data, edit)
	if err != nil {
		return nil, "", errors.New("invalid image input")
	}
	m.model, m.size, m.quality, m.format, m.edit = req.Model, parsed.Size, parsed.Quality, parsed.OutputFormat, edit
	m.input.TextTokens = estimatePromptTokens(parsed.Prompt)
	// Never introduce a secondary network request through an edit reference.
	for _, ref := range append(parsed.Images, parsed.Mask) {
		if ref != "" && !strings.HasPrefix(ref, "data:image/") {
			return nil, "", errors.New("inline image data required")
		}
	}
	if req.Account.Type == "oauth" {
		if err := validateImageSize(parsed.Size, req.Model); err != nil {
			return nil, "", err
		}
		msg, _, estimate, err := buildImagesToolCreateMsg(data, contentType, edit, openAISessionResolution{}, ctx)
		if err != nil {
			return nil, "", err
		}
		m.input = estimate
		return msg, contentType, nil
	}
	if !edit {
		return data, contentType, nil
	}
	data, mime, err := buildAPIKeyImagesEditMultipartBody(data, contentType, ctx)
	if err != nil {
		return nil, "", errors.New("invalid inline edit image")
	}
	m.input.ImageTokens = estimateGPTImageInputTokensForImages(parsed.Images, parsed.Size)
	return data, mime, nil
}

// Only Images ingress converts the private Responses document. A native
// Responses client must see the original tool items, including search calls.
func (m imageMeter) fromResponses(data []byte) ([]byte, error) {
	var result WSResult
	root := gjson.Parse(readOnlyBytesString(data))
	root.Get("output").ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").String() != "image_generation_call" {
			return true
		}
		if status := item.Get("status").String(); status != "" && status != "completed" {
			return true
		}
		if call, ok := item.Value().(map[string]any); ok {
			collectImageGenCall(&result, call)
		}
		return true
	})
	if result.Err != nil {
		return nil, result.Err
	}
	if len(result.ImageGenCalls) == 0 {
		return nil, errors.New("OAuth image generation returned no completed image")
	}
	body := buildImagesRESTResponse(result, 0, 0, m.model, imagesResponseOptions{
		BillingSize: result.ImageGenCalls[0].Size, RequestSize: m.size, RequestQuality: m.quality, RequestOutputFormat: m.format,
	})
	// The outer usage belongs to the driver, not to the image generator.
	if usage := root.Get("tool_usage.image_gen"); usage.IsObject() {
		return sjson.SetRawBytes(body, "usage", []byte(usage.Raw))
	}
	return body, nil
}

func (m imageMeter) deliver(ctx context.Context, sink execution.Sink, result execution.Result, data []byte, stream bool) (execution.Result, error) {
	body, usage, err := m.finish(data)
	if err != nil {
		return result, err
	}
	result.Usage = usage
	if len(body) > generation.MaxMediaBody {
		return result, errResponseTooLarge
	}
	if err := sink.Checkpoint(ctx, result.Snapshot(true)); err != nil {
		return result, err
	}
	if !stream {
		return result, sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: body}})
	}
	for _, event := range imagesRESTStreamCompletedEvents(body, m.edit) {
		frame := append([]byte("data: "), event...)
		frame = append(frame, '\n', '\n')
		if err := sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: frame}}); err != nil {
			return result, err
		}
	}
	return result, sink.Emit(ctx, protocol.Output{Native: &protocol.RawChunk{Data: []byte("data: [DONE]\n\n")}})
}

func (m imageMeter) finish(data []byte) ([]byte, *metering.Measurement, error) {
	var result struct {
		Error *jsontext.Value `json:"error"`
		Usage jsontext.Value  `json:"usage"`
		Model string          `json:"model"`
		Size  string          `json:"size"`
		Data  []struct {
			Size string `json:"size"`
			B64  string `json:"b64_json"`
			URL  string `json:"url"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &result) != nil || result.Error != nil || len(result.Data) == 0 {
		return nil, nil, errors.New("missing image output")
	}
	size := normalizeImagesResponseSize(result.Size)
	for _, image := range result.Data {
		if strings.TrimSpace(image.B64) == "" && strings.TrimSpace(image.URL) == "" {
			return nil, nil, errors.New("invalid image output")
		}
		if size == "" {
			size = normalizeImagesResponseSize(image.Size)
			if size == "" && image.B64 != "" {
				size, _ = imageActualSizeFromBase64(image.B64)
			}
		}
	}
	if size == "" {
		size = normalizeImagesResponseSize(m.size)
	}
	if name := strings.TrimSpace(result.Model); name != "" {
		m.model = name
	}
	count := len(result.Data)
	reported := gjson.ParseBytes(result.Usage)
	tokens := resolveImageTokens(m.model, m.input, size, m.quality, count, reported)
	body, err := tokens.writeResponse(data)
	if err != nil {
		return nil, nil, err
	}
	attrs := tokens.observations()
	if size != "" {
		attrs["image_size"] = size
	}
	return body, &metering.Measurement{
		Scheme: imageMeterScheme, Version: 1, Complete: true,
		Items: []metering.Item{{Dimensions: map[string]string{metering.OutputImages: strconv.Itoa(count)}, Attributes: attrs}},
	}, nil
}

func (u imageTokenUsage) observations() map[string]string {
	input, read, write := u.inputBuckets()
	attrs := map[string]string{
		"input": strconv.Itoa(input), "output": strconv.Itoa(u.Output),
		"input_text_tokens": strconv.Itoa(u.Input.TextTokens), metering.InputImageTokens: strconv.Itoa(u.Input.ImageTokens),
	}
	if read > 0 {
		attrs["cache_read"] = strconv.Itoa(read)
	}
	if write > 0 {
		attrs["cache_write"] = strconv.Itoa(write)
	}
	return attrs
}
