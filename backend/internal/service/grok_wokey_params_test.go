//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Capture the final HTTP request after the real provider adapter. Never dial a provider.
func captureWokeyMedia(t *testing.T, endpoint GrokMediaEndpoint, ct string, body []byte, response string) (*http.Request, *OpenAIForwardResult, error) {
	t.Helper()
	account := grokMediaContentTestAccount()
	account.ID = 28
	account.Credentials["base_url"] = "https://api.wokey.ai/v1"
	stub := &grokMediaContentUpstreamStub{response: grokMediaContentStatusResponse(response)}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: stub}
	c, _ := grokMediaContentTestContext(http.MethodPost, "https://mock.invalid/v1/media", map[string]string{"Content-Type": ct})
	result, err := svc.ForwardGrokMedia(context.Background(), c, account, endpoint, "task", body, ct)
	if err != nil {
		require.Empty(t, stub.requests)
	} else {
		require.Len(t, stub.requests, 1)
	}
	return stub.request, result, err
}

func readWokeyForm(t *testing.T, req *http.Request) (map[string]string, []string, [][]byte) {
	t.Helper()
	reader, err := req.MultipartReader()
	require.NoError(t, err)
	fields := map[string]string{}
	var names []string
	var data [][]byte
	for {
		p, e := reader.NextPart()
		if e == io.EOF {
			break
		}
		require.NoError(t, e)
		b, e := io.ReadAll(p)
		require.NoError(t, e)
		if p.FileName() == "" {
			fields[p.FormName()] = string(b)
		} else {
			names = append(names, p.FormName())
			data = append(data, b)
		}
	}
	return fields, names, data
}

const localWokeyGenerated = `{"data":[{"b64_json":"aGVsbG8="}]}`
const localWokeyQueued = `{"id":"task","status":"queued"}`

func TestWokeyImageGeometryWire(t *testing.T) {
	for _, tt := range []struct{ ratio, tier, pixels string }{
		{"1:1", "1k", "1024x1024"}, {"1:1", "2k", "2048x2048"}, {"9:16", "2K", "1152x2048"}, {"16:9", "2k", "2048x1152"}, {"2:3", "2k", "1024x1536"}, {"3:2", "2k", "1536x1024"},
	} {
		src := fmt.Sprintf(`{"model":"grok-imagine-image-2.0","prompt":"test","size":"%s"}`, tt.pixels)
		req, result, e := captureWokeyMedia(t, GrokMediaEndpointImagesGenerations, "application/json", []byte(src), localWokeyGenerated)
		require.NoError(t, e)
		body, e := io.ReadAll(req.Body)
		require.NoError(t, e)
		require.Equal(t, tt.pixels, gjson.GetBytes(body, "size").String())
		require.Equal(t, tt.pixels, result.ImageInputSize)
		require.Equal(t, NormalizeImageBillingTierOrDefault(tt.pixels), result.ImageSize)
		img := "data:image/png;base64," + base64.StdEncoding.EncodeToString(testWokeyPNG)
		src = fmt.Sprintf(`{"model":"grok-imagine-image-2.0","prompt":"test","aspect_ratio":"%s","resolution":"%s","image":{"url":"%s"}}`, tt.ratio, tt.tier, img)
		req, result, e = captureWokeyMedia(t, GrokMediaEndpointImagesEdits, "application/json", []byte(src), localWokeyGenerated)
		require.NoError(t, e)
		fields, keys, data := readWokeyForm(t, req)
		require.Equal(t, tt.pixels, fields["size"])
		require.NotContains(t, fields, "aspect_ratio")
		require.NotContains(t, fields, "resolution")
		require.Equal(t, []string{"image"}, keys)
		require.Equal(t, [][]byte{testWokeyPNG}, data)
		require.Equal(t, NormalizeImageBillingTierOrDefault(tt.pixels), result.ImageSize)
	}
	for _, invalid := range []string{`"n":2`, `"aspect_ratio":"4:3"`, `"aspect_ratio":"9:16","resolution":"1k"`, `"size":"1152x2048","aspect_ratio":"16:9"`} {
		_, _, err := captureWokeyMedia(t, GrokMediaEndpointImagesGenerations, "application/json", []byte(`{"model":"grok-imagine-image-2.0","prompt":"x",`+invalid+`}`), localWokeyGenerated)
		require.ErrorAs(t, err, new(*GrokImageEditInputValidationError))
	}
}

func TestWokeyMediaFormGeometryAndDuration(t *testing.T) {
	for _, tc := range []struct {
		model string
		ep    GrokMediaEndpoint
		image bool
	}{
		{"grok-imagine-image-2.0", GrokMediaEndpointImagesGenerations, false},
		{"grok-imagine-image-2.0", GrokMediaEndpointImagesEdits, true},
		{"grok-imagine-video-1.5", GrokMediaEndpointVideosGenerations, false},
		{"grok-imagine-video-1.5", GrokMediaEndpointVideosGenerations, true},
	} {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		values := map[string]string{"model": tc.model, "prompt": "mock", "aspect_ratio": "9:16", "resolution": "2k"}
		reply := localWokeyGenerated
		if tc.ep == GrokMediaEndpointVideosGenerations {
			values["duration_seconds"] = "13"
			values["resolution"] = "1080p"
			reply = localWokeyQueued
		}
		for k, v := range values {
			require.NoError(t, w.WriteField(k, v))
		}
		if tc.image {
			part, err := w.CreateFormFile("image", "a.png")
			require.NoError(t, err)
			_, err = part.Write(testWokeyPNG)
			require.NoError(t, err)
		}
		require.NoError(t, w.Close())
		if tc.image {
			parsed := ParseGrokMediaRequest(w.FormDataContentType(), buf.Bytes())
			require.Len(t, parsed.Uploads, 1)
			require.Equal(t, "image/png", parsed.Uploads[0].ContentType)
			require.NotEmpty(t, parsed.Uploads[0].ModerationDataURL())
		}
		req, result, err := captureWokeyMedia(t, tc.ep, w.FormDataContentType(), buf.Bytes(), reply)
		require.NoError(t, err)
		fields := map[string]string{}
		if tc.image {
			var data [][]byte
			fields, _, data = readWokeyForm(t, req)
			require.Equal(t, [][]byte{testWokeyPNG}, data)
		} else {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			for k, v := range gjson.ParseBytes(body).Map() {
				fields[k] = v.String()
			}
			if tc.ep == GrokMediaEndpointVideosGenerations {
				require.Equal(t, gjson.Number, gjson.GetBytes(body, "duration").Type)
			}
		}
		if tc.ep == GrokMediaEndpointVideosGenerations {
			require.Equal(t, "1080p", result.VideoResolution)
			require.Equal(t, 13, result.VideoDurationSeconds)
			require.Equal(t, "1080p", fields["video_resolution"])
			require.Equal(t, "13", fields["duration"])
			require.Equal(t, "9:16", fields["ratio"])
		} else {
			require.Equal(t, "1152x2048", fields["size"])
		}
	}
}

func TestWokeyVideoAliasAndFrameOrder(t *testing.T) {
	const video = "grok-imagine-video-1.5"
	first := encodeOpenAIImageTestPNG(t, 1, 2)
	last := encodeOpenAIImageTestPNG(t, 2, 1)
	a, e := base64.StdEncoding.DecodeString(first)
	require.NoError(t, e)
	b, e := base64.StdEncoding.DecodeString(last)
	require.NoError(t, e)
	u, v := "data:image/png;base64,"+first, "data:image/png;base64,"+last
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, value := range map[string]string{"prompt": "offline", "model": video, "duration_seconds": "13", "video_resolution": "720p", "aspect_ratio": "9:16"} {
		require.NoError(t, w.WriteField(k, value))
	}
	for i, k := range []string{"last_frame", "first_frame"} {
		f, err := w.CreateFormFile(k, k+".png")
		require.NoError(t, err)
		_, err = f.Write([][]byte{b, a}[i])
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	for _, tt := range []struct {
		ct   string
		body []byte
	}{
		{w.FormDataContentType(), buf.Bytes()},
		{"application/json", []byte(fmt.Sprintf(`{"model":"%s","first_frame":{"url":"%s"},"last_frame":"%s","resolution":"720p","duration":"13","aspect_ratio":"9:16"}`, video, u, v))},
		{"application/json", []byte(fmt.Sprintf(`{"model":"%s","images":["%s","%s"],"mode":"first_last_frames","video_resolution":"720p","duration_seconds":13,"ratio":"9:16"}`, video, u, v))},
	} {
		held := ParseGrokMediaRequest(tt.ct, tt.body)
		require.Equal(t, 13, held.DurationSeconds)
		require.Equal(t, "720p", held.Resolution)
		req, res, err := captureWokeyMedia(t, GrokMediaEndpointVideosGenerations, tt.ct, tt.body, localWokeyQueued)
		require.NoError(t, err)
		require.Equal(t, 0, res.VideoCount)
		require.Equal(t, 13, res.VideoDurationSeconds)
		require.Equal(t, "720p", res.VideoResolution)
		fields, keys, data := readWokeyForm(t, req)
		require.Equal(t, "first_last_frames", fields["mode"])
		require.Equal(t, "9:16", fields["ratio"])
		require.Equal(t, "13", fields["duration"])
		require.Equal(t, "720p", fields["video_resolution"])
		for _, k := range []string{"aspect_ratio", "duration_seconds", "resolution"} {
			require.NotContains(t, fields, k)
		}
		require.Equal(t, []string{"first_frame", "last_frame"}, keys)
		require.Equal(t, [][]byte{a, b}, data)
	}
}

func TestWokeyVideoReferenceLimitAndIncompatibleSKUs(t *testing.T) {
	var refs []map[string]string
	var want [][]byte
	for i := 1; i <= 15; i++ {
		png := encodeOpenAIImageTestPNG(t, i, 2)
		b, e := base64.StdEncoding.DecodeString(png)
		require.NoError(t, e)
		want = append(want, b)
		refs = append(refs, map[string]string{"url": "data:image/png;base64," + png})
	}
	for _, n := range []int{1, 8, 14, 15} {
		body, err := json.Marshal(map[string]any{"model": "grok-imagine-video-1.5", "resolution": "720p", "reference_images": refs[:n]})
		require.NoError(t, err)
		req, _, err := captureWokeyMedia(t, GrokMediaEndpointVideosGenerations, "application/json", body, localWokeyQueued)
		if n > 14 {
			require.ErrorAs(t, err, new(*GrokVideoInputValidationError))
			continue
		}
		require.NoError(t, err)
		fields, keys, data := readWokeyForm(t, req)
		require.Equal(t, "multimodal_reference", fields["mode"])
		require.Equal(t, want[:n], data)
		for _, k := range keys {
			require.Equal(t, "image[]", k)
		}
		if n > 7 {
			require.Error(t, ValidateGrokVideoGenerationRequest("application/json", body), "native limit is unchanged")
		}
	}
	for _, invalid := range []map[string]any{
		{"reference_images": refs[:2], "video_resolution": "1080p"},
		{"images": refs[:2], "mode": "first_last_frames", "resolution": "1080p"},
		{"model": "grok-imagine-video-1.5-lite", "reference_images": refs[:1]},
		{"image": refs[0], "reference_images": refs[1:3]},
		{"duration": 9, "duration_seconds": "13"}, {"duration": 16}, {"ratio": "9:15"}, {"images": []any{refs[0], nil}},
		{"first_frame": refs[0], "mode": "multimodal_reference"}, {"last_frame": refs[0]},
	} {
		if invalid["model"] == nil {
			invalid["model"] = "grok-imagine-video-1.5"
		}
		body, err := json.Marshal(invalid)
		require.NoError(t, err)
		_, _, err = captureWokeyMedia(t, GrokMediaEndpointVideosGenerations, "application/json", body, localWokeyQueued)
		require.ErrorAs(t, err, new(*GrokVideoInputValidationError))
	}
}

func TestWokeyVideoStatusBillingAliases(t *testing.T) {
	for _, tt := range []struct {
		reply, res string
		seconds    int
	}{
		{`{"status":"completed","video_url":"https://mock.invalid/v","duration_seconds":13,"video_resolution":"1080p"}`, "1080p", 13},
		{`{"status":"completed","content_url":"https://mock.invalid/v","duration":"12","resolution":"720p"}`, "720p", 12},
		{`{"status":"done","video":{"url":"https://mock.invalid/v","duration":7,"resolution":"480p"},"duration_seconds":13}`, "480p", 7},
		{`{"status":"completed","video_url":"https://mock.invalid/v","resolution":"unknown"}`, "", 0},
	} {
		_, result, err := captureWokeyMedia(t, GrokMediaEndpointVideoStatus, "", nil, tt.reply)
		require.NoError(t, err)
		require.Equal(t, 1, result.VideoCount)
		require.Equal(t, tt.seconds, result.VideoDurationSeconds)
		require.Equal(t, tt.res, result.VideoResolution)
	}
}
