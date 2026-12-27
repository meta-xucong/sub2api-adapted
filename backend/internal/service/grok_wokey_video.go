package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	wokeyVideoReferenceImageMaxBytes      = 8 << 20
	wokeyVideoReferenceImageMaxCount      = 4
	wokeyVideoMultimodalReferenceMaxCount = 14
	grokMediaMaxVideoReferenceImages      = 7
)

type wokeyVideoReferenceImage struct {
	Data        []byte
	ContentType string
	FileName    string
}

var wokeyVideoReferenceImageDownloader = downloadWokeyVideoReferenceImage

type GrokVideoInputValidationError struct {
	Message string
}

func (e *GrokVideoInputValidationError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func normalizeWokeyVideoStatusForBilling(statusBody []byte) []byte {
	if len(statusBody) == 0 || !gjson.ValidBytes(statusBody) {
		return statusBody
	}
	status := strings.TrimSpace(gjson.GetBytes(statusBody, "status").String())
	videoURL := firstNonEmpty(gjson.GetBytes(statusBody, "video.url").String(), gjson.GetBytes(statusBody, "video_url").String(), gjson.GetBytes(statusBody, "content_url").String())
	if (!strings.EqualFold(status, "completed") && !strings.EqualFold(status, "done")) || strings.TrimSpace(videoURL) == "" {
		return statusBody
	}
	out, err := sjson.SetBytes(statusBody, "status", "done")
	if err != nil {
		return statusBody
	}
	if strings.TrimSpace(gjson.GetBytes(out, "video.url").String()) == "" {
		out, err = sjson.SetBytes(out, "video.url", videoURL)
		if err != nil {
			return statusBody
		}
	}
	if v := gjson.GetBytes(out, "video.duration"); v.Type != gjson.Number || v.Float() <= 0 {
		for _, field := range []string{"video.duration", "duration_seconds", "duration"} {
			if seconds, e := strconv.Atoi(gjson.GetBytes(out, field).String()); e == nil && seconds > 0 && seconds <= VideoBillingMaxDurationSeconds {
				if next, e := sjson.SetBytes(out, "video.duration", seconds); e == nil {
					out = next
				}
				break
			}
		}
	}
	return out
}

// Keep completion fields on the billing path only. Missing/unknown values
// must fall back to the creation snapshot, not the cheapest SKU.
func wokeyCompletionResolution(body []byte) string {
	for _, field := range []string{"video.resolution", "video_resolution", "resolution"} {
		if res, ok := LookupVideoBillingResolution(gjson.GetBytes(body, field).String()); ok {
			return res
		}
	}
	return ""
}

func grokMediaSignedVideoContentURLForAccount(account *Account, body []byte, requestID string) (string, error) {
	if account != nil && account.UsesKIEJobsVideoAPI() {
		return kieJobsSignedVideoContentURL(body)
	}
	return grokMediaSignedVideoContentURL(body, requestID)
}

func ValidateGrokVideoGenerationRequest(contentType string, body []byte) error {
	return validateGrokVideoReferences(contentType, body, grokMediaMaxVideoReferenceImages)
}

func validateGrokVideoReferences(contentType string, body []byte, limit int) error {
	if !gjson.ValidBytes(body) {
		return nil
	}
	references := gjson.GetBytes(body, "reference_images")
	if !references.Exists() {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(contentType))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return &GrokVideoInputValidationError{Message: "reference_to_video validation: reference_images requires application/json"}
	}
	if gjson.GetBytes(body, "image").Exists() || gjson.GetBytes(body, "images").Exists() {
		return &GrokVideoInputValidationError{Message: "reference_to_video validation: image/images and reference_images are mutually exclusive"}
	}
	if !references.IsArray() || len(references.Array()) == 0 {
		return &GrokVideoInputValidationError{Message: "reference_to_video validation: reference_images must be a non-empty JSON array"}
	}
	items := references.Array()
	if len(items) > limit {
		return &GrokVideoInputValidationError{Message: fmt.Sprintf("reference_to_video validation: reference_images accepts at most %d images", limit)}
	}
	for index, item := range items {
		if !item.IsObject() {
			return &GrokVideoInputValidationError{Message: fmt.Sprintf("reference_to_video validation: reference_images[%d] must be an object with a url", index)}
		}
		rawURL := strings.TrimSpace(item.Get("url").String())
		if rawURL == "" {
			return &GrokVideoInputValidationError{Message: fmt.Sprintf("reference_to_video validation: reference_images[%d].url is required", index)}
		}
	}
	return nil
}

func normalizeGrokMediaForwardBodyForAccount(account *Account, endpoint GrokMediaEndpoint, body []byte, contentType string) ([]byte, string, error) {
	if isWokeyVideoGeneration(account, endpoint) {
		return normalizeWokeyVideoForwardBody(body, contentType, ParseGrokMediaRequest(contentType, body))
	}
	return normalizeGrokMediaForwardBody(endpoint, body, contentType)
}

func wokeyVideoBillingResolution(body []byte, fallback string) string {
	if gjson.ValidBytes(body) {
		for _, field := range []string{"video_resolution", "resolution"} {
			if resolution := strings.TrimSpace(gjson.GetBytes(body, field).String()); resolution != "" {
				return NormalizeVideoBillingResolutionOrDefault(resolution)
			}
		}
	}
	return NormalizeVideoBillingResolutionOrDefault(fallback)
}

func isWokeyVideoGeneration(account *Account, endpoint GrokMediaEndpoint) bool {
	return account != nil && endpoint == GrokMediaEndpointVideosGenerations && account.UsesWokeyVideoMultipart()
}

func (r GrokMediaRequestInfo) HasReferenceImages() bool {
	return len(r.ReferenceImageURLs) > 0
}

func normalizeLegacyWokeyVideoBody(body []byte, contentType string, info GrokMediaRequestInfo) ([]byte, string, error) {
	if !gjson.ValidBytes(body) {
		return body, contentType, nil
	}
	out := body
	if info.HasReferenceImages() {
		if mode := strings.TrimSpace(gjson.GetBytes(out, "mode").String()); mode != "" && mode != "multimodal_reference" {
			return nil, "", &GrokVideoInputValidationError{Message: "reference_to_video validation: Wokey requires mode=multimodal_reference"}
		}
		var err error
		out, err = sjson.SetBytes(out, "mode", "multimodal_reference")
		if err != nil {
			return nil, "", fmt.Errorf("set Wokey reference-to-video mode: %w", err)
		}
	}
	if !gjson.GetBytes(out, "video_resolution").Exists() {
		if resolution := strings.TrimSpace(gjson.GetBytes(out, "resolution").String()); resolution != "" {
			var err error
			out, err = sjson.SetBytes(out, "video_resolution", resolution)
			if err != nil {
				return nil, "", fmt.Errorf("rewrite Wokey video resolution: %w", err)
			}
		}
	}
	if gjson.GetBytes(out, "resolution").Exists() {
		var err error
		out, err = sjson.DeleteBytes(out, "resolution")
		if err != nil {
			return nil, "", fmt.Errorf("remove Grok video resolution: %w", err)
		}
	}
	if !gjson.GetBytes(out, "mode").Exists() {
		mode := "text_to_video"
		if info.HasInputImage() {
			mode = "image_to_video"
		}
		var err error
		out, err = sjson.SetBytes(out, "mode", mode)
		if err != nil {
			return nil, "", fmt.Errorf("set Wokey video mode: %w", err)
		}
	}
	// Wokey reads ratio. Prefer its native field and send only one aspect ratio.
	if strings.TrimSpace(gjson.GetBytes(out, "ratio").String()) == "" {
		ratio := info.AspectRatio
		if ratio == "" {
			ratio = "16:9"
		}
		var err error
		out, err = sjson.SetBytes(out, "ratio", ratio)
		if err != nil {
			return nil, "", fmt.Errorf("set Wokey video ratio: %w", err)
		}
	}
	if gjson.GetBytes(out, "aspect_ratio").Exists() {
		var err error
		out, err = sjson.DeleteBytes(out, "aspect_ratio")
		if err != nil {
			return nil, "", fmt.Errorf("remove Grok video aspect_ratio: %w", err)
		}
	}
	return out, contentType, nil
}

func normalizeWokeyVideoForwardBody(body []byte, contentType string, info GrokMediaRequestInfo) ([]byte, string, error) {
	if !grokVideo15Model(info.Model) {
		return normalizeLegacyWokeyVideoBody(body, contentType, info)
	}
	// JSON and file uploads must leave through the same mode and SKU rules.
	if !gjson.ValidBytes(body) {
		return normalizeWokeyVideoForm(body, contentType, info)
	}
	for _, unsupported := range []string{"mask", "mask_image_url", "image_url"} {
		if gjson.GetBytes(body, unsupported).Exists() {
			return nil, "", videoInputError("请通过 image、images、reference_images 或首尾帧字段提供图片")
		}
	}
	first, last := gjson.GetBytes(body, "first_frame"), gjson.GetBytes(body, "last_frame")
	if first.Exists() || last.Exists() {
		if gjson.GetBytes(body, "image").Exists() || gjson.GetBytes(body, "images").Exists() || info.HasReferenceImages() {
			return nil, "", videoInputError("首尾帧不能和其他参考图混用")
		}
		if extractGrokMediaImageURL(first) == "" || last.Exists() && extractGrokMediaImageURL(last) == "" {
			return nil, "", videoInputError("请提供有效的首帧和尾帧地址")
		}
	}
	if gjson.GetBytes(body, "image").Exists() && gjson.GetBytes(body, "images").Exists() {
		return nil, "", videoInputError("image 和 images 只能使用一项")
	}
	for _, field := range []string{"image", "images"} {
		if v := gjson.GetBytes(body, field); v.Exists() {
			if count := len(v.Array()); count == 0 || count != len(info.InputImageURLs) {
				return nil, "", videoInputError("请为每张参考图提供有效地址")
			}
		}
	}
	fields := make(map[string]string)
	for _, name := range wokeyVideoFieldNames {
		fields[name] = strings.TrimSpace(gjson.GetBytes(body, name).String())
	}
	if err := mapWokeyVideoFields(fields, info.Model, len(info.InputImageURLs), info.HasReferenceImages(), first.Exists(), last.Exists()); err != nil {
		return nil, "", err
	}
	// Keep video prompts and image data intact. Only rewrite the small control fields.
	var err error
	for _, name := range wokeyVideoFieldNames {
		if value, ok := fields[name]; ok {
			if name == "duration" {
				n, _ := strconv.Atoi(value)
				body, err = sjson.SetBytes(body, name, n)
			} else {
				body, err = sjson.SetBytes(body, name, value)
			}
		} else if gjson.GetBytes(body, name).Exists() {
			body, err = sjson.DeleteBytes(body, name)
		}
		if err != nil {
			return nil, "", err
		}
	}
	return body, contentType, nil
}

var wokeyVideoFieldNames = []string{"ratio", "aspect_ratio", "video_resolution", "resolution", "duration_seconds", "duration", "mode"}

func videoInputError(msg string) error { return &GrokVideoInputValidationError{Message: msg} }

func grokVideo15Model(model string) bool {
	return model == "grok-imagine-video-1.5" || model == "grok-imagine-video-1.5-lite"
}

func mapWokeyVideoFields(fields map[string]string, model string, count int, references, first, frames bool) error {
	ratio := firstNonEmpty(fields["ratio"], fields["aspect_ratio"], "16:9")
	res := firstNonEmpty(fields["video_resolution"], fields["resolution"], VideoBillingResolution480P)
	res, ok := LookupVideoBillingResolution(res)
	if !ok {
		return videoInputError("视频分辨率仅支持 480p、720p 或 1080p")
	}
	duration := firstNonEmpty(fields["duration_seconds"], fields["duration"], strconv.Itoa(VideoBillingDefaultDurationSeconds))
	sec, err := strconv.Atoi(duration)
	if err != nil || sec < VideoBillingMinDurationSeconds || sec > VideoBillingMaxDurationSeconds {
		return videoInputError("视频时长必须为 1–15 秒整数")
	}
	if fields["duration_seconds"] != "" && fields["duration"] != "" && fields["duration_seconds"] != fields["duration"] {
		return videoInputError("duration 和 duration_seconds 不一致")
	}
	mode := fields["mode"]
	if references && mode != "" && mode != "multimodal_reference" {
		return videoInputError("reference_images requires mode=multimodal_reference")
	}
	if first && !frames && mode != "" && mode != "image_to_video" {
		return videoInputError("单独的首帧仅支持 image_to_video 模式")
	}
	if frames && mode != "" && mode != "first_last_frames" {
		return videoInputError("首尾帧要求 first_last_frames 模式")
	}
	if mode == "" {
		switch {
		case frames:
			mode = "first_last_frames"
		case references || count > 1:
			mode = "multimodal_reference"
		case count == 1:
			mode = "image_to_video"
		default:
			mode = "text_to_video"
		}
	}
	switch ratio {
	case "1:1", "9:16", "16:9", "4:3", "3:4", "2:3", "3:2":
	default:
		return videoInputError("Grok Video 1.5 支持 1:1、9:16、16:9、4:3、3:4、2:3、3:2")
	}
	switch mode {
	case "text_to_video":
		if count != 0 {
			return videoInputError("文生视频不能带参考图")
		}
	case "image_to_video":
		if count != 1 {
			return videoInputError("单图视频需要恰好一张首帧图")
		}
	case "first_last_frames", "multimodal_reference":
		if strings.HasSuffix(model, "-lite") {
			return videoInputError("Grok Video 1.5 Lite 仅支持文生视频和单图视频")
		}
		if res == VideoBillingResolution1080P {
			return videoInputError("多参考图和首尾帧仅支持 480p 或 720p，请选择分辨率后再提交")
		}
		if mode == "first_last_frames" && count != 2 {
			return videoInputError("首尾帧需要恰好两张图")
		}
		if count == 0 || count > wokeyVideoMultimodalReferenceMaxCount {
			return videoInputError("多参考图模式需要 1–14 张图片")
		}
	default:
		return videoInputError("此 Grok 视频模式不受支持")
	}
	delete(fields, "duration_seconds")
	delete(fields, "aspect_ratio")
	delete(fields, "resolution")
	fields["duration"], fields["video_resolution"], fields["ratio"], fields["mode"] = strconv.Itoa(sec), res, ratio, mode
	return nil
}

func normalizeWokeyVideoForm(body []byte, ct string, info GrokMediaRequestInfo) ([]byte, string, error) {
	kind, params, err := mime.ParseMediaType(ct)
	if err != nil || kind != "multipart/form-data" || params["boundary"] == "" {
		return nil, "", videoInputError("视频请求需要 JSON 或 multipart 表单")
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	fields := map[string]string{}
	var images []wokeyVideoReferenceImage
	var first, last bool
	for {
		p, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", videoInputError("无法读取视频表单")
		}
		key := p.FormName()
		if p.FileName() == "" {
			if _, ok := fields[key]; ok || isWokeyVideoImageField(key) || strings.HasPrefix(key, "image[") {
				return nil, "", videoInputError("表单字段重复或图片未使用文件上传")
			}
			data, e := io.ReadAll(p)
			if e != nil {
				return nil, "", videoInputError("无法读取视频字段")
			}
			fields[key] = string(data)
			continue
		}
		if len(images) >= len(info.Uploads) || key != info.Uploads[len(images)].FieldName {
			return nil, "", videoInputError("不支持的参考图字段")
		}
		u := info.Uploads[len(images)]
		if len(u.Data) == 0 || len(u.Data) > wokeyVideoReferenceImageMaxBytes {
			return nil, "", videoInputError("每张视频参考图须非空且不超过 8 MB")
		}
		if key == "first_frame" || key == "last_frame" {
			if (len(images) > 0 && !first && !last) || (key == "first_frame" && first) || (key == "last_frame" && last) {
				return nil, "", videoInputError("首尾帧不能重复或混用")
			}
			if key == "first_frame" {
				first = true
			} else {
				last = true
			}
		} else if first || last {
			return nil, "", videoInputError("首尾帧不能和其他图片混用")
		}
		mimeType := firstWokeyImageContentType(u.ContentType, u.Data)
		if mimeType == "" {
			return nil, "", videoInputError("视频参考图需要有效的图片格式")
		}
		images = append(images, wokeyVideoReferenceImage{Data: u.Data, ContentType: mimeType, FileName: u.FileName})
	}
	if last && !first {
		return nil, "", videoInputError("尾帧缺少首帧")
	}
	if first && last && info.Uploads[0].FieldName == "last_frame" {
		images[0], images[1] = images[1], images[0]
	}
	for _, key := range wokeyVideoFieldNames {
		fields[key] = strings.TrimSpace(fields[key])
	}
	if err := mapWokeyVideoFields(fields, info.Model, len(images), false, first, last); err != nil {
		return nil, "", err
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, "", err
	}
	if len(images) == 0 {
		seconds, _ := strconv.Atoi(fields["duration"])
		out, err = sjson.SetBytes(out, "duration", seconds)
		if err != nil {
			return nil, "", err
		}
	}
	return buildWokeyVideoMultipartBody(out, images)
}

func prepareWokeyVideoImageMultipartBody(
	ctx context.Context,
	body []byte,
	contentType string,
	info GrokMediaRequestInfo,
) ([]byte, string, error) {
	if !gjson.ValidBytes(body) {
		return body, contentType, nil
	}
	imageURLs := info.InputImageURLs
	maxImages := wokeyVideoReferenceImageMaxCount
	mode := "image_to_video"
	if info.HasReferenceImages() || (grokVideo15Model(info.Model) && gjson.GetBytes(body, "mode").String() == "multimodal_reference") {
		if info.HasReferenceImages() {
			imageURLs = info.ReferenceImageURLs
		}
		maxImages = grokMediaMaxVideoReferenceImages
		if info.Model == "grok-imagine-video-1.5" {
			maxImages = wokeyVideoMultimodalReferenceMaxCount
		}
		mode = "multimodal_reference"
	}
	if len(imageURLs) == 0 {
		return body, contentType, nil
	}
	if len(imageURLs) > maxImages {
		return nil, "", fmt.Errorf("wokey %s accepts at most %d images", mode, maxImages)
	}

	images := make([]wokeyVideoReferenceImage, 0, len(imageURLs))
	for _, rawURL := range imageURLs {
		image, err := wokeyVideoReferenceImageDownloader(ctx, rawURL)
		if err != nil {
			return nil, "", err
		}
		images = append(images, image)
	}
	return buildWokeyVideoMultipartBody(body, images)
}

func buildWokeyVideoMultipartBody(body []byte, images []wokeyVideoReferenceImage) ([]byte, string, error) {
	if len(images) == 0 {
		return body, "application/json", nil
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, "", fmt.Errorf("decode Wokey video request: %w", err)
	}

	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if isWokeyVideoImageField(key) {
			continue
		}
		value := fields[key]
		var scalar string
		switch {
		case len(value) > 0 && value[0] == '"':
			if err := json.Unmarshal(value, &scalar); err != nil {
				return nil, "", fmt.Errorf("decode Wokey video field %s: %w", key, err)
			}
		case len(value) > 0 && (value[0] == '-' || value[0] >= '0' && value[0] <= '9' || value[0] == 't' || value[0] == 'f'):
			scalar = string(value)
		default:
			continue
		}
		if err := writer.WriteField(key, scalar); err != nil {
			return nil, "", fmt.Errorf("write Wokey video field %s: %w", key, err)
		}
	}

	for i, image := range images {
		if len(image.Data) == 0 {
			return nil, "", errors.New("wokey reference image is empty")
		}
		filename := safeWokeyVideoFileName(image.FileName, image.ContentType)
		header := make(textproto.MIMEHeader)
		key := "image[]"
		if gjson.GetBytes(body, "mode").String() == "first_last_frames" {
			if len(images) != 2 {
				return nil, "", videoInputError("首尾帧需要恰好两张图")
			}
			key = []string{"first_frame", "last_frame"}[i]
		}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, key, filename))
		header.Set("Content-Type", image.ContentType)
		part, err := writer.CreatePart(header)
		if err != nil {
			return nil, "", fmt.Errorf("create Wokey image part: %w", err)
		}
		if _, err := part.Write(image.Data); err != nil {
			return nil, "", fmt.Errorf("write Wokey image part: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", fmt.Errorf("close Wokey multipart body: %w", err)
	}
	return buffer.Bytes(), writer.FormDataContentType(), nil
}

func isWokeyVideoImageField(key string) bool {
	switch strings.TrimSpace(key) {
	case "image", "images", "reference_images", "mask", "image_url", "mask_image_url", "first_frame", "last_frame":
		return true
	default:
		return false
	}
}

func downloadWokeyVideoReferenceImage(ctx context.Context, rawURL string) (wokeyVideoReferenceImage, error) {
	rawURL = strings.TrimSpace(rawURL)
	if strings.HasPrefix(strings.ToLower(rawURL), "data:") {
		return decodeWokeyVideoDataURL(rawURL)
	}
	normalized, err := urlvalidator.ValidateHTTPSURL(rawURL, urlvalidator.ValidationOptions{AllowPrivate: false})
	if err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("reference image URL rejected: %w", err)
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("parse reference image URL: %w", err)
	}
	if err := urlvalidator.ValidateResolvedIP(parsed.Hostname()); err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("reference image host rejected: %w", err)
	}

	client, err := httpclient.GetClient(httpclient.Options{
		Timeout:                  30 * time.Second,
		ResponseHeaderTimeout:    10 * time.Second,
		ValidateResolvedIP:       true,
		RequirePinnedDestination: true,
		AllowPrivateHosts:        false,
		MaxConnsPerHost:          2,
	})
	if err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("build reference image client: %w", err)
	}
	clientCopy := *client
	clientCopy.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		redirectURL, redirectErr := urlvalidator.ValidateHTTPSURL(req.URL.String(), urlvalidator.ValidationOptions{AllowPrivate: false})
		if redirectErr != nil {
			return redirectErr
		}
		redirectParsed, parseErr := url.Parse(redirectURL)
		if parseErr != nil {
			return parseErr
		}
		return urlvalidator.ValidateResolvedIP(redirectParsed.Hostname())
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, normalized, nil)
	if err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("build reference image request: %w", err)
	}
	request.Header.Set("Accept", "image/avif,image/webp,image/png,image/jpeg,image/*;q=0.8")
	response, err := clientCopy.Do(request)
	if err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("download reference image: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return wokeyVideoReferenceImage{}, fmt.Errorf("download reference image: HTTP %d", response.StatusCode)
	}
	if response.ContentLength > wokeyVideoReferenceImageMaxBytes {
		return wokeyVideoReferenceImage{}, fmt.Errorf("reference image exceeds %d bytes", wokeyVideoReferenceImageMaxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, wokeyVideoReferenceImageMaxBytes+1))
	if err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("read reference image: %w", err)
	}
	if len(data) == 0 || len(data) > wokeyVideoReferenceImageMaxBytes {
		return wokeyVideoReferenceImage{}, fmt.Errorf("reference image exceeds %d bytes", wokeyVideoReferenceImageMaxBytes)
	}
	contentType := firstWokeyImageContentType(response.Header.Get("Content-Type"), data)
	if contentType == "" {
		return wokeyVideoReferenceImage{}, errors.New("reference image is not a supported image")
	}
	return wokeyVideoReferenceImage{
		Data:        data,
		ContentType: contentType,
		FileName:    safeWokeyVideoFileName(path.Base(parsed.Path), contentType),
	}, nil
}

func decodeWokeyVideoDataURL(rawURL string) (wokeyVideoReferenceImage, error) {
	meta, encoded, ok := strings.Cut(rawURL, ",")
	if !ok {
		return wokeyVideoReferenceImage{}, errors.New("invalid reference image data URL")
	}
	mediaType := strings.TrimPrefix(strings.TrimSpace(strings.SplitN(meta, ";", 2)[0]), "data:")
	var data []byte
	var err error
	if strings.Contains(strings.ToLower(meta), ";base64") {
		encoded = strings.TrimSpace(encoded)
		// DecodeString allocates from the encoded length, including ignored CR/LF.
		// Reject oversized payloads before decoding, then bound the decoded reader
		// so heavily line-wrapped input cannot cause an oversized allocation either.
		encodedBytes := 0
		for i := 0; i < len(encoded); i++ {
			if encoded[i] != '\r' && encoded[i] != '\n' {
				encodedBytes++
				if encodedBytes > base64.StdEncoding.EncodedLen(wokeyVideoReferenceImageMaxBytes) {
					return wokeyVideoReferenceImage{}, fmt.Errorf("reference image exceeds %d bytes", wokeyVideoReferenceImageMaxBytes)
				}
			}
		}
		if encodedBytes == len(encoded) {
			// The precheck bounds this allocation; preserve the ordinary fast path.
			data, err = base64.StdEncoding.DecodeString(encoded)
		} else {
			decoder := base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded))
			data, err = io.ReadAll(io.LimitReader(decoder, wokeyVideoReferenceImageMaxBytes+1))
		}
	} else {
		// Count the unescaped bytes without allocating the full decoded string.
		// PathUnescape still validates the escapes below for in-limit input.
		decodedBytes := 0
		for i := 0; i < len(encoded); i++ {
			if encoded[i] == '%' && i+2 < len(encoded) {
				i += 2
			}
			decodedBytes++
			if decodedBytes > wokeyVideoReferenceImageMaxBytes {
				return wokeyVideoReferenceImage{}, fmt.Errorf("reference image exceeds %d bytes", wokeyVideoReferenceImageMaxBytes)
			}
		}
		decoded, decodeErr := url.PathUnescape(encoded)
		err = decodeErr
		data = []byte(decoded)
	}
	if err != nil {
		return wokeyVideoReferenceImage{}, fmt.Errorf("decode reference image data URL: %w", err)
	}
	contentType := firstWokeyImageContentType(mediaType, data)
	if contentType == "" {
		return wokeyVideoReferenceImage{}, errors.New("reference image data URL is not a supported image")
	}
	if len(data) == 0 || len(data) > wokeyVideoReferenceImageMaxBytes {
		return wokeyVideoReferenceImage{}, fmt.Errorf("reference image exceeds %d bytes", wokeyVideoReferenceImageMaxBytes)
	}
	return wokeyVideoReferenceImage{Data: data, ContentType: contentType, FileName: safeWokeyVideoFileName("reference", contentType)}, nil
}

func firstWokeyImageContentType(declared string, data []byte) string {
	declared = strings.ToLower(strings.TrimSpace(strings.SplitN(declared, ";", 2)[0]))
	detected := strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(data), ";", 2)[0]))
	allowed := func(value string) bool {
		switch value {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
			return true
		default:
			return false
		}
	}
	if allowed(detected) {
		return detected
	}
	if allowed(declared) {
		return declared
	}
	return ""
}

func safeWokeyVideoFileName(name, contentType string) string {
	name = path.Base(strings.TrimSpace(name))
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
	if name == "" || name == "." || name == "_" {
		name = "reference"
	}
	if !strings.Contains(name, ".") {
		ext := ".png"
		switch strings.ToLower(contentType) {
		case "image/jpeg":
			ext = ".jpg"
		case "image/webp":
			ext = ".webp"
		case "image/gif":
			ext = ".gif"
		}
		name += ext
	}
	return name
}
