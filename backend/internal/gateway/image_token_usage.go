package gateway

import (
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type imagesInputTokenEstimate struct {
	TextTokens  int
	ImageTokens int
}

func (e imagesInputTokenEstimate) Total() int {
	return e.TextTokens + e.ImageTokens
}

// One request-level input and one output total, even when several images were
// delivered. These are consumption estimates, independent of any rate card.
type imageTokenUsage struct {
	Input    imagesInputTokenEstimate
	Output   int
	reported gjson.Result
}

// resolveImageTokens implements the Images API accounting rules. An upstream
// prompt count takes precedence over the text heuristic. For GPT Image we use
// the local image calculator even when the provider sends placeholder zeroes.
func resolveImageTokens(model string, input imagesInputTokenEstimate, size, quality string, count int, reported gjson.Result) imageTokenUsage {
	imageInput := int(reported.Get("input_tokens_details.image_tokens").Int())
	if text := reported.Get("input_tokens_details.text_tokens"); text.Type == gjson.Number {
		input.TextTokens = int(text.Int())
	} else if total := reported.Get("input_tokens"); total.Type == gjson.Number {
		input.TextTokens = int(total.Int())
		if imageInput > 0 && imageInput <= input.TextTokens {
			input.TextTokens -= imageInput
		}
	}
	if !isGPTImageModel(model) || input.ImageTokens == 0 {
		input.ImageTokens = imageInput
	}
	output := calculateGPTImageOutputTokensForImages(model, size, quality, count)
	if output == 0 {
		output = int(reported.Get("output_tokens").Int())
	}
	return imageTokenUsage{Input: input, Output: output, reported: reported}
}

// The API includes cache hits in input_tokens. UsageLog sums exclusive buckets.
func (u imageTokenUsage) inputBuckets() (int, int, int) {
	cached := int(u.reported.Get("cache_read_input_tokens").Int())
	if cached == 0 {
		cached = int(u.reported.Get("input_tokens_details.cached_tokens").Int())
	}
	if cached == 0 {
		cached = int(u.reported.Get("prompt_tokens_details.cached_tokens").Int())
	}
	return splitInputTokenBuckets(u.Input.Total(), cached, cacheCreationTokensFromUsage(u.reported))
}

// Keep provider-specific usage details. Patch the small object first so a
// multi-megabyte base64 payload is copied only once.
func (u imageTokenUsage) writeResponse(body []byte) ([]byte, error) {
	total := u.Input.Total() + u.Output
	if total == 0 && !u.reported.Exists() {
		return body, nil
	}
	usage := []byte(`{}`)
	if u.reported.IsObject() {
		usage = []byte(u.reported.Raw)
	}
	for _, field := range []struct {
		path  string
		value int
	}{
		{"input_tokens", u.Input.Total()},
		{"output_tokens", u.Output},
		{"total_tokens", total},
		{"input_tokens_details.text_tokens", u.Input.TextTokens},
		{"input_tokens_details.image_tokens", u.Input.ImageTokens},
	} {
		var err error
		usage, err = sjson.SetBytes(usage, field.path, field.value)
		if err != nil {
			return body, err
		}
	}
	return sjson.SetRawBytes(body, "usage", usage)
}
