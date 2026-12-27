package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const featureKeyResponsesImageMode = "responses_image_mode"

const (
	ResponsesImageModeNative    = "native"
	ResponsesImageModeImagesAPI = "images_api"
)

// ResponsesImageMode declares which request protocol an OpenAI image lane
// accepts. Unknown values deliberately keep native behavior.
func (a *Account) ResponsesImageMode() string {
	if mode, ok := a.responsesImageModeOverride(); ok {
		return normalizeResponsesImageMode(mode)
	}
	if a.isAutomaticallyImagesAPIOnly() {
		return ResponsesImageModeImagesAPI
	}
	return ResponsesImageModeNative
}

func (a *Account) responsesImageModeOverride() (string, bool) {
	if a == nil || a.Platform != PlatformOpenAI || a.Extra == nil {
		return "", false
	}
	if mode, ok := stringOverrideFromMap(a.Extra, featureKeyResponsesImageMode); ok {
		return mode, true
	}
	openaiConfig, _ := a.Extra[PlatformOpenAI].(map[string]any)
	if mode, ok := stringOverrideFromMap(openaiConfig, featureKeyResponsesImageMode); ok {
		return mode, true
	}
	return "", false
}

// isAutomaticallyImagesAPIOnly identifies the ordinary API-key account shape
// used for third-party image-only lines. AccountTypeUpstream is intentionally
// excluded because ForwardImages does not support that account type on this
// baseline.
func (a *Account) isAutomaticallyImagesAPIOnly() bool {
	if a == nil || a.Platform != PlatformOpenAI || a.Type != AccountTypeAPIKey {
		return false
	}
	baseURL := strings.TrimSpace(a.GetCredential("base_url"))
	if baseURL == "" {
		baseURL = strings.TrimSpace(a.GetOpenAIBaseURL())
	}
	if baseURL == "" || isOfficialOpenAIBaseURL(baseURL) {
		return false
	}
	mapping := a.GetModelMapping()
	if len(mapping) == 0 {
		return false
	}
	for requestedModel := range mapping {
		if !isOpenAIImageGenerationModel(requestedModel) {
			return false
		}
	}
	return true
}

func isOfficialOpenAIBaseURL(baseURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	return host == "api.openai.com"
}

func normalizeResponsesImageMode(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), ResponsesImageModeImagesAPI) {
		return ResponsesImageModeImagesAPI
	}
	return ResponsesImageModeNative
}

func (a *Account) UsesResponsesImageBridge() bool {
	return a != nil && a.ResponsesImageMode() == ResponsesImageModeImagesAPI
}

// IsResponsesImageBridgeRequest only bridges requests that unambiguously select
// image generation. Merely declaring image_generation with tool_choice=auto
// still allows an ordinary text/tool response and must stay on Responses.
func IsResponsesImageBridgeRequest(body []byte) bool {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	if IsGPTImageGenerationModel(strings.TrimSpace(gjson.GetBytes(body, "model").String())) {
		return true
	}
	return hasOpenAIResponsesImageGenerationTool(body) &&
		openAIJSONToolChoiceSelectsExplicitImageGeneration(gjson.GetBytes(body, "tool_choice"))
}

func hasOpenAIResponsesImageGenerationTool(body []byte) bool {
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), "image_generation") {
			return true
		}
	}
	return false
}

// BuildOpenAIResponsesImageBridgeRequest translates one explicit Responses
// image tool request into the JSON form accepted by /v1/images/generations or
// /v1/images/edits. The returned parsed request is shared with normal Images
// routing and billing.
func BuildOpenAIResponsesImageBridgeRequest(body []byte) ([]byte, *OpenAIImagesRequest, error) {
	if !IsGPTImageGenerationModel(strings.TrimSpace(gjson.GetBytes(body, "model").String())) &&
		!hasOpenAIResponsesImageGenerationTool(body) {
		return nil, nil, fmt.Errorf("a Responses image model or image_generation tool is required")
	}

	var tool gjson.Result
	for _, candidate := range gjson.GetBytes(body, "tools").Array() {
		if strings.EqualFold(strings.TrimSpace(candidate.Get("type").String()), "image_generation") {
			tool = candidate
			break
		}
	}

	prompt, imageURLs, inputErr := collectResponsesImageInputs(gjson.GetBytes(body, "input"))
	if inputErr != nil {
		return nil, nil, inputErr
	}
	if prompt == "" {
		prompt = strings.TrimSpace(gjson.GetBytes(body, "instructions").String())
	}
	if prompt == "" {
		return nil, nil, fmt.Errorf("image_generation request requires input text or instructions")
	}

	model := strings.TrimSpace(tool.Get("model").String())
	if !isOpenAIImageGenerationModel(model) {
		model = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	}
	if !isOpenAIImageGenerationModel(model) {
		model = "gpt-image-2"
	}
	endpoint := openAIImagesGenerationsEndpoint
	if len(imageURLs) > 0 || strings.EqualFold(strings.TrimSpace(tool.Get("action").String()), "edit") {
		endpoint = openAIImagesEditsEndpoint
	}

	if tool.Get("input_image_mask.file_id").Exists() {
		return nil, nil, fmt.Errorf("input_image_mask.file_id is not supported by the Images API bridge (use input_image_mask.image_url)")
	}
	if mask := tool.Get("input_image_mask"); mask.Exists() && mask.Type != gjson.Null {
		if url := mask.Get("image_url"); url.Type != gjson.String || strings.TrimSpace(url.String()) == "" || len(imageURLs) == 0 {
			return nil, nil, fmt.Errorf("input_image_mask requires an input image and a nonempty image_url")
		}
	}
	payload := map[string]any{
		"model":           model,
		"prompt":          prompt,
		"n":               positiveIntOrDefault(int(tool.Get("n").Int()), 1),
		"response_format": "b64_json",
	}
	for _, field := range []string{"size", "quality", "background", "output_format", "moderation", "input_fidelity", "style"} {
		if value := strings.TrimSpace(tool.Get(field).String()); value != "" {
			payload[field] = value
		}
	}
	if _, ok := payload["size"]; !ok {
		if size := strings.TrimSpace(gjson.GetBytes(body, "size").String()); size != "" {
			payload["size"] = size
		}
	}
	if _, explicit := payload["size"]; !explicit && (tool.Get("aspect_ratio").Exists() || tool.Get("resolution").Exists()) {
		return nil, nil, fmt.Errorf("GPT Image 请用 image_generation.size 指定像素尺寸，例如 1152x2048")
	}
	if value := tool.Get("output_compression"); value.Exists() && value.Type == gjson.Number {
		payload["output_compression"] = value.Int()
	}
	if value := tool.Get("partial_images"); value.Exists() && value.Type == gjson.Number {
		payload["partial_images"] = value.Int()
	}
	if len(imageURLs) > 0 {
		images := make([]map[string]string, 0, len(imageURLs))
		for _, imageURL := range imageURLs {
			images = append(images, map[string]string{"image_url": imageURL})
		}
		payload["images"] = images
	}
	if mask := strings.TrimSpace(tool.Get("input_image_mask.image_url").String()); mask != "" {
		payload["mask"] = map[string]string{"image_url": mask}
	}

	translated, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal Images API request: %w", err)
	}
	parsed := &OpenAIImagesRequest{
		Endpoint:    endpoint,
		ContentType: "application/json",
		Body:        translated,
		N:           1,
	}
	if sum := sha256.Sum256(translated); len(sum) > 0 {
		parsed.bodyHash = hex.EncodeToString(sum[:8])
	}
	if err := parseOpenAIImagesJSONRequest(translated, parsed); err != nil {
		return nil, nil, err
	}
	applyOpenAIImagesDefaults(parsed)
	if err := validateOpenAIImagesModel(parsed.Model); err != nil {
		return nil, nil, err
	}
	parsed.SizeTier = normalizeOpenAIImageSizeTier(parsed.Size)
	parsed.RequiredCapability = classifyOpenAIImagesCapability(parsed)
	return translated, parsed, nil
}

func positiveIntOrDefault(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func collectResponsesImageInputs(value gjson.Result) (string, []string, error) {
	var prompt strings.Builder
	images := make([]string, 0, 2)
	var inputErr error
	var walk func(gjson.Result)
	walk = func(current gjson.Result) {
		if current.IsArray() {
			for _, item := range current.Array() {
				walk(item)
			}
			return
		}
		if !current.IsObject() {
			if current.Type == gjson.String && prompt.Len() == 0 {
				_, _ = prompt.WriteString(strings.TrimSpace(current.String()))
			}
			return
		}
		typ := strings.ToLower(strings.TrimSpace(current.Get("type").String()))
		switch typ {
		case "input_text":
			appendResponsesImageText(&prompt, current.Get("text").String())
		case "input_image":
			url := current.Get("image_url")
			switch {
			case current.Get("file_id").Exists():
				inputErr = fmt.Errorf("responses input_image file_id is not supported by the Images API bridge")
			case url.Type != gjson.String || strings.TrimSpace(url.String()) == "":
				inputErr = fmt.Errorf("each input_image requires a nonempty image_url")
			default:
				images = append(images, strings.TrimSpace(url.String()))
			}
		case "message":
			walk(current.Get("content"))
		default:
			if content := current.Get("content"); content.Exists() {
				walk(content)
			}
		}
	}
	walk(value)
	return strings.TrimSpace(prompt.String()), images, inputErr
}

func appendResponsesImageText(prompt *strings.Builder, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	if prompt.Len() > 0 {
		_ = prompt.WriteByte('\n')
	}
	_, _ = prompt.WriteString(value)
}

// ForwardResponsesImageBridge executes one Images API attempt and writes the
// public Responses response only after a complete image result is available.
// This keeps an empty/invalid Images response failover-safe.
func (s *OpenAIGatewayService) ForwardResponsesImageBridge(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	preserveStreaming ...bool,
) (*OpenAIForwardResult, error) {
	imageBody, parsed, err := BuildOpenAIResponsesImageBridgeRequest(body)
	if err != nil {
		return nil, err
	}
	if c == nil || c.Request == nil {
		return nil, fmt.Errorf("image bridge request context is required")
	}
	if account == nil {
		return nil, fmt.Errorf("image bridge account is required")
	}

	recorder := httptest.NewRecorder()
	bridgeContext, _ := gin.CreateTestContext(recorder)
	bridgeContext.Request = c.Request.Clone(ctx)
	requestURL := *c.Request.URL
	if parsed.IsEdits() {
		requestURL.Path = openAIImagesEditsEndpoint
	} else {
		requestURL.Path = openAIImagesGenerationsEndpoint
	}
	bridgeContext.Request.URL = &requestURL
	bridgeContext.Request.Header = c.Request.Header.Clone()
	bridgeContext.Request.Header.Set("Content-Type", "application/json")
	bridgeContext.Params = c.Params
	for key, value := range c.Keys {
		bridgeContext.Set(key, value)
	}

	result, err := s.ForwardImages(ctx, bridgeContext, account, imageBody, parsed, "")
	if err != nil {
		var imageUpstreamErr *OpenAIImagesUpstreamError
		if errors.As(err, &imageUpstreamErr) {
			writeOpenAIImagesUpstreamErrorResponse(c, imageUpstreamErr)
		}
		return result, err
	}
	imageResponse := bytes.TrimSpace(recorder.Body.Bytes())
	if len(imageResponse) == 0 || !gjson.ValidBytes(imageResponse) {
		if result != nil {
			result.ImageCount = 0
			result.ImageOutputSizes = nil
		}
		missingErr := fmt.Errorf("%w: image upstream returned an invalid response", ErrOpenAIImageGenerationOutputMissing)
		_ = writeResponsesImageBridgeError(c, body, missingErr.Error())
		return result, missingErr
	}
	preserve := true
	if len(preserveStreaming) > 0 {
		preserve = preserveStreaming[0]
	}
	if err := writeResponsesImageBridgeResponse(c, body, imageResponse, preserve); err != nil {
		// Preserve upstream usage metadata when the client disconnects during
		// response writing; the handler records partial results on this path.
		if errors.Is(err, ErrOpenAIImageGenerationOutputMissing) && result != nil {
			result.ImageCount = 0
			result.ImageOutputSizes = nil
		}
		if errors.Is(err, ErrOpenAIImageGenerationOutputMissing) {
			_ = writeResponsesImageBridgeError(c, body, err.Error())
		}
		return result, err
	}
	return result, nil
}

func writeResponsesImageBridgeError(c *gin.Context, requestBody []byte, message string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		message = ErrOpenAIImageGenerationOutputMissing.Error()
	}
	payload := map[string]any{
		"type":    "upstream_error",
		"code":    "image_generation_output_missing",
		"message": message,
	}
	if gjson.GetBytes(requestBody, "stream").Bool() {
		payload["type"] = "error"
		payload["sequence_number"] = 0
		payload["param"] = nil
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Status(http.StatusOK)
		frame := append(append([]byte("event: error\ndata: "), encoded...), []byte("\n\n")...)
		n, err := c.Writer.Write(frame)
		if err != nil {
			return err
		}
		if n != len(frame) {
			return io.ErrShortWrite
		}
		if flusher, ok := c.Writer.(http.Flusher); ok {
			flusher.Flush()
		}
		return nil
	}
	c.JSON(http.StatusBadGateway, gin.H{"error": payload})
	return nil
}

type imageResponseOptions struct {
	Size         any `json:"size"`
	Quality      any `json:"quality"`
	Background   any `json:"background"`
	OutputFormat any `json:"output_format"`
}

// Ignore unsupported metadata shapes without losing an already generated image.
func returnedImageOption(item, root any) string {
	a, _ := item.(string)
	b, _ := root.(string)
	return firstNonEmpty(strings.TrimSpace(a), strings.TrimSpace(b))
}

func writeResponsesImageBridgeResponse(c *gin.Context, requestBody, imageBody []byte, preserveStreaming ...bool) error {
	var imageResponse struct {
		Created int64 `json:"created"`
		Data    []struct {
			B64JSON       string `json:"b64_json"`
			URL           string `json:"url"`
			RevisedPrompt string `json:"revised_prompt"`
			imageResponseOptions
		} `json:"data"`
		imageResponseOptions
	}
	if err := json.Unmarshal(imageBody, &imageResponse); err != nil {
		return fmt.Errorf("%w: parse Images API response failed", ErrOpenAIImageGenerationOutputMissing)
	}
	if len(imageResponse.Data) == 0 {
		return fmt.Errorf("%w: image upstream returned no image", ErrOpenAIImageGenerationOutputMissing)
	}
	model := strings.TrimSpace(gjson.GetBytes(requestBody, "model").String())
	if model == "" {
		model = "gpt-5.4-mini"
	}
	responseID := "resp_img_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	created := imageResponse.Created
	if created <= 0 {
		created = time.Now().Unix()
	}
	output := make([]map[string]any, 0, len(imageResponse.Data))
	for index, image := range imageResponse.Data {
		result := strings.TrimSpace(image.B64JSON)
		if result == "" {
			result = strings.TrimSpace(image.URL)
		}
		if result == "" {
			return fmt.Errorf("%w: image upstream returned an empty image result", ErrOpenAIImageGenerationOutputMissing)
		}
		item := map[string]any{
			"type":           "image_generation_call",
			"id":             fmt.Sprintf("ig_%s_%d", strings.TrimPrefix(responseID, "resp_"), index),
			"status":         "completed",
			"result":         result,
			"revised_prompt": image.RevisedPrompt,
		}
		// A request is not evidence of the delivered dimensions or quality.
		if model := responsesImageToolField(requestBody, "model"); model != "" {
			item["model"] = model
		}
		for field, value := range map[string]string{
			"size":          returnedImageOption(image.Size, imageResponse.Size),
			"quality":       returnedImageOption(image.Quality, imageResponse.Quality),
			"background":    returnedImageOption(image.Background, imageResponse.Background),
			"output_format": returnedImageOption(image.OutputFormat, imageResponse.OutputFormat),
		} {
			if value != "" {
				item[field] = value
			}
		}
		output = append(output, item)
	}
	completed := map[string]any{
		"id":         responseID,
		"object":     "response",
		"model":      model,
		"status":     "completed",
		"output":     output,
		"created_at": created,
		"tool_usage": map[string]any{"image_gen": map[string]any{"images": len(output)}},
	}
	stream := gjson.GetBytes(requestBody, "stream").Bool()
	if len(preserveStreaming) > 0 && !preserveStreaming[0] {
		stream = false
	}
	if stream {
		return writeResponsesImageBridgeStream(c, responseID, created, output, completed)
	}
	c.Header("Content-Type", "application/json")
	payload, err := json.Marshal(completed)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	c.Status(http.StatusOK)
	written, err := c.Writer.Write(payload)
	if err != nil {
		return err
	}
	if written != len(payload) {
		return io.ErrShortWrite
	}
	return nil
}

func responsesImageToolField(body []byte, field string) string {
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), "image_generation") {
			return strings.TrimSpace(tool.Get(field).String())
		}
	}
	return ""
}

func writeResponsesImageBridgeStream(c *gin.Context, responseID string, created int64, output []map[string]any, completed map[string]any) error {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return fmt.Errorf("responses image bridge requires a streaming response writer")
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Status(http.StatusOK)
	writeEvent := func(event map[string]any) error {
		payload, err := json.Marshal(event)
		if err != nil {
			return err
		}
		frame := append(append([]byte("data: "), payload...), []byte("\n\n")...)
		n, err := c.Writer.Write(frame)
		if err != nil {
			return err
		}
		if n != len(frame) {
			return io.ErrShortWrite
		}
		flusher.Flush()
		return nil
	}
	sequenceNumber := 0
	writeSequencedEvent := func(event map[string]any) error {
		event["sequence_number"] = sequenceNumber
		sequenceNumber++
		return writeEvent(event)
	}
	if err := writeSequencedEvent(map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": responseID, "object": "response", "status": "in_progress", "created_at": created, "output": []any{}},
	}); err != nil {
		return err
	}
	if err := writeSequencedEvent(map[string]any{
		"type":     "response.in_progress",
		"response": map[string]any{"id": responseID, "object": "response", "status": "in_progress", "created_at": created, "output": []any{}},
	}); err != nil {
		return err
	}
	for index, item := range output {
		if err := writeSequencedEvent(map[string]any{"type": "response.output_item.added", "output_index": index, "item": item}); err != nil {
			return err
		}
		if err := writeSequencedEvent(map[string]any{"type": "response.output_item.done", "output_index": index, "item": item}); err != nil {
			return err
		}
	}
	completedEvent := map[string]any{"type": "response.completed", "response": completed}
	if err := writeSequencedEvent(completedEvent); err != nil {
		return err
	}
	n, err := io.WriteString(c.Writer, "data: [DONE]\n\n")
	if err == nil && n != len("data: [DONE]\n\n") {
		err = io.ErrShortWrite
	}
	if err == nil {
		flusher.Flush()
	}
	return err
}
