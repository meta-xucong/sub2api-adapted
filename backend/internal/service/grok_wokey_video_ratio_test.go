//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestWokeyVideoRatioOnWire(t *testing.T) {
	image := map[string]string{"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}
	for _, mode := range []string{"text_to_video", "image_to_video", "multimodal_reference"} {
		for _, ratio := range []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"} {
			t.Run(mode+"/"+ratio, func(t *testing.T) {
				payload := map[string]any{
					"model": "grok-imagine-video-1.5", "prompt": "waves",
					"duration": 9, "resolution": "720p", "aspect_ratio": ratio,
				}
				switch mode {
				case "image_to_video":
					payload["image"] = image
				case "multimodal_reference":
					payload["reference_images"] = []any{image, image, image, image}
				}
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				upstream := &grokMediaContentUpstreamStub{response: grokMediaContentStatusResponse(`{"id":"video-test","status":"queued"}`)}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				account := grokMediaContentTestAccount()
				account.Credentials["base_url"] = "https://api.wokey.ai/v1"
				c, _ := grokMediaContentTestContext(http.MethodPost, "/v1/videos/generations", nil)
				_, err = svc.ForwardGrokMedia(context.Background(), c, account, GrokMediaEndpointVideosGenerations, "", body, "application/json")
				require.NoError(t, err)
				require.Len(t, upstream.requests, 1)
				req := upstream.request
				require.Equal(t, "/v1/videos", req.URL.Path)
				if mode == "text_to_video" {
					var fields map[string]any
					require.NoError(t, json.NewDecoder(req.Body).Decode(&fields))
					require.Equal(t, ratio, fields["ratio"])
					require.NotContains(t, fields, "aspect_ratio")
					require.Equal(t, mode, fields["mode"])
					require.Equal(t, "720p", fields["video_resolution"])
					return
				}
				require.NoError(t, req.ParseMultipartForm(1<<20))
				defer req.MultipartForm.RemoveAll()
				fields := req.MultipartForm.Value
				require.Equal(t, []string{ratio}, fields["ratio"])
				require.NotContains(t, fields, "aspect_ratio")
				require.Equal(t, []string{mode}, fields["mode"])
				require.Equal(t, []string{"720p"}, fields["video_resolution"])
				wantImages := 1
				if mode == "multimodal_reference" {
					wantImages = 4
				}
				require.Len(t, req.MultipartForm.File["image[]"], wantImages)
			})
		}
	}
}

func TestWokeyVideoRatioPrecedence(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"native", `{"ratio":"3:4"}`, "3:4"},
		{"native wins", `{"ratio":"4:3","aspect_ratio":"9:16"}`, "4:3"},
		{"empty native", `{"ratio":" ","aspect_ratio":"9:16"}`, "9:16"},
		{"empty aspect", `{"aspect_ratio":""}`, "16:9"},
		{"missing", `{"prompt":"waves"}`, "16:9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			got, _, err := normalizeWokeyVideoForwardBody(body, "application/json", ParseGrokMediaRequest("application/json", body))
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(got, "ratio").String())
			require.False(t, gjson.GetBytes(got, "aspect_ratio").Exists())
		})
	}
}
