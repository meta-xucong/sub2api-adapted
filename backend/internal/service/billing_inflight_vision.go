package service

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/tidwall/gjson"
)

// Use Claude's high-resolution tier ceiling for each inline image.
// https://platform.claude.com/docs/en/build-with-claude/vision#resolution-and-token-cost
const anthropicVisionTokensPerImage = 4784

type inflightTokenCounts struct {
	input  int
	output int
}

// SetAnthropicResponsesVisionEstimate prepares one bounded estimate for both
// native and route pricing. The original body and its byte count are preserved.
func (req *InflightEstimateRequest) SetAnthropicResponsesVisionEstimate(cfg *config.Config, body []byte) {
	req.visionTokens = nil
	if req.Kind != InflightEstimateToken {
		return
	}
	inputItems := parseRawJSONView(body).Get("input")
	if !inputItems.IsArray() {
		return
	}
	var imageBytes, imageCount int
	inputItems.ForEach(func(_, item gjson.Result) bool {
		var parts gjson.Result
		role := item.Get("role").Str
		itemType := item.Get("type").Str
		switch {
		case role == "system" || role == "developer":
			return true
		case itemType == "function_call_output":
			parts = item.Get("output")
		case role == "user" && (itemType == "" || itemType == "message"):
			parts = item.Get("content")
		}
		if !parts.IsArray() {
			return true
		}
		var partBytes, partCount int
		parsedParts := true
		parts.ForEach(func(_, part gjson.Result) bool {
			encodedBytes, valid := anthropicVisionPartBytes(part)
			if !valid {
				parsedParts = false
				return false
			}
			if encodedBytes == 0 {
				return true
			}
			partBytes += encodedBytes
			partCount++
			return true
		})
		// The Anthropic adapter falls back if any part cannot be decoded.
		if parsedParts {
			imageBytes += partBytes
			imageCount += partCount
		}
		return true
	})
	if imageCount == 0 {
		return
	}
	textTokens := (len(body) - imageBytes) / inflightInputBytesPerTokenEstimate
	input, output := boundedInflightTokenCounts(inflightReservationCfg(cfg), textTokens+imageCount*anthropicVisionTokensPerImage, req.MaxTokens)
	req.visionTokens = &inflightTokenCounts{input: input, output: output}
}

func anthropicVisionPartBytes(part gjson.Result) (int, bool) {
	if !part.IsObject() {
		return 0, false
	}
	// Match the string fields of apicompat.ResponsesContentPart without
	// decoding or copying the inline image. Ambiguous fields keep byte pricing.
	var kind, url gjson.Result
	valid := true
	part.ForEach(func(key, value gjson.Result) bool {
		switch {
		case strings.EqualFold(key.Str, "type"):
			valid = !kind.Exists() && (value.Type == gjson.String || value.Type == gjson.Null)
			kind = value
		case strings.EqualFold(key.Str, "image_url"):
			valid = !url.Exists() && (value.Type == gjson.String || value.Type == gjson.Null)
			url = value
		case strings.EqualFold(key.Str, "text"), strings.EqualFold(key.Str, "filename"),
			strings.EqualFold(key.Str, "file_data"), strings.EqualFold(key.Str, "file_id"):
			valid = value.Type == gjson.String || value.Type == gjson.Null
		}
		return valid
	})
	if !valid || kind.Str != "input_image" {
		return 0, valid
	}
	prefix, encoded, ok := strings.Cut(url.Str, ";base64,")
	if ok {
		switch prefix {
		case "data:image/jpeg", "data:image/png", "data:image/gif", "data:image/webp":
			return len(encoded), true
		}
	}
	return 0, true
}
