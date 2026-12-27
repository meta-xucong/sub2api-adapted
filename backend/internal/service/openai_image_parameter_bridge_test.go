//go:build unit

package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestResponsesImageBridgeDeliveredOptionsOnly(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			reply string
			sizes []string
		}{
			{`{"size":"2048x992","quality":"low","output_format":"webp","data":[{"b64_json":"aGVsbG8=","size":"1365x2048","quality":"medium","background":"transparent"},{"b64_json":"aGk="}]}`, []string{"1365x2048", "2048x992"}},
			{`{"data":[{"b64_json":"aGVsbG8="}]}`, nil},
			{`{"quality":80,"size":{},"data":[{"b64_json":"aGVsbG8=","size":false}]}`, nil},
		} {
			body := []byte(fmt.Sprintf(`{"stream":%t,"model":"gpt-image-2","input":"offline","tools":[{"type":"image_generation","size":"1536x2048","quality":"high","background":"opaque","output_format":"png"}]}`, stream))
			c, r := grokMediaContentTestContext(http.MethodPost, "https://mock.invalid/v1/responses", nil)
			require.NoError(t, writeResponsesImageBridgeResponse(c, body, []byte(tc.reply)))
			require.Equal(t, tc.sizes, collectOpenAIResponseImageOutputSizesFromJSONBytes([]byte(tc.reply)))
			out := r.Body.String()
			if stream {
				var completed string
				forEachOpenAISSEDataPayload(out, func(data []byte) {
					if gjson.GetBytes(data, "type").String() == "response.completed" {
						completed = gjson.GetBytes(data, "response").Raw
					}
				})
				require.NotEmpty(t, completed)
				out = completed
			}
			first := gjson.Get(out, "output.0")
			require.Equal(t, "aGVsbG8=", first.Get("result").String())
			if len(tc.sizes) == 0 {
				for _, k := range []string{"size", "quality", "output_format", "background"} {
					require.False(t, first.Get(k).Exists())
				}
			} else {
				require.Equal(t, "1365x2048", first.Get("size").String())
				require.Equal(t, "medium", first.Get("quality").String())
				require.Equal(t, "transparent", first.Get("background").String())
				require.Equal(t, "webp", first.Get("output_format").String())
				require.Equal(t, "2048x992", gjson.Get(out, "output.1.size").String())
			}
		}
	}
}

func TestImageBridgeRejectsLostReferencesAndMasks(t *testing.T) {
	require.False(t, IsResponsesImageBridgeRequest([]byte(`{"model":"gpt-5.5","input":"draw","tools":[{"type":"image_generation","model":"gpt-image-2"}]}`)), "a passive tool must remain on Responses")
	require.True(t, IsResponsesImageBridgeRequest([]byte(`{"model":"gpt-5.5","input":"draw","tools":[{"type":"image_generation","model":"gpt-image-2"}],"tool_choice":{"type":"image_generation"}}`)))
	for _, bad := range []string{`"bad"`, `{"url":"u"}`, `{"image_url":{}}`, `{}`} {
		b := []byte(`{"images":[{"image_url":"a"},` + bad + `]}`)
		require.Error(t, parseOpenAIImagesJSONRequest(b, &OpenAIImagesRequest{Endpoint: openAIImagesEditsEndpoint}))
	}
	for _, bad := range []string{`{"input":"offline","tools":[{"type":"image_generation","input_image_mask":{"file_id":"f"}}]}`,
		`{"input":"offline","tools":[{"type":"image_generation","aspect_ratio":"9:16"}]}`,
		`{"input":[{"type":"input_text","text":"offline"},{"type":"input_image","image_url":"a"},{"type":"input_image"}],"tools":[{"type":"image_generation"}]}`} {
		_, _, err := BuildOpenAIResponsesImageBridgeRequest([]byte(bad))
		require.Error(t, err)
	}
	_, p, e := BuildOpenAIResponsesImageBridgeRequest([]byte(`{"model":"gpt-image-2","input":"offline","size":"1152x2048","tools":[{"type":"image_generation"}]}`))
	require.NoError(t, e)
	require.Equal(t, "1152x2048", p.Size)
}

func TestWokeyGPTEditBoundariesAreLocal(t *testing.T) {
	ref := "data:image/png;base64," + base64.StdEncoding.EncodeToString(testWokeyPNG)
	for _, n := range []int{1, 8, 9} {
		for _, mask := range []bool{false, true} {
			src := `{"type":"input_image","image_url":"` + ref + `"}`
			m := ""
			if mask {
				m = `,"input_image_mask":{"image_url":"` + ref + `"}`
			}
			body := []byte(`{"model":"gpt-image-2","input":[{"type":"input_text","text":"offline"}` + strings.Repeat(","+src, n) + `],"tools":[{"type":"image_generation"` + m + `}]}`)
			stub := &grokMediaContentUpstreamStub{response: grokMediaContentStatusResponse(localWokeyGenerated)}
			svc := &OpenAIGatewayService{cfg: &config.Config{RunMode: config.RunModeSimple}, httpUpstream: stub}
			ac := &Account{ID: 27, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Credentials: map[string]any{"api_key": "offline", "base_url": "https://api.wokey.ai/v1"}}
			c, r := grokMediaContentTestContext(http.MethodPost, "https://mock.invalid/v1/responses", map[string]string{"Content-Type": "application/json"})
			_, err := svc.ForwardResponsesImageBridge(context.Background(), c, ac, body, false)
			if n > 8 || mask {
				require.ErrorAs(t, err, new(*OpenAIImagesUpstreamError))
				require.Equal(t, 400, r.Code)
				require.Empty(t, stub.requests)
				continue
			}
			require.NoError(t, err)
			require.Len(t, stub.requests, 1)
		}
	}
	raw := base64.StdEncoding.EncodeToString(testWokeyPNG)
	r := &OpenAIImagesRequest{Endpoint: openAIImagesEditsEndpoint, InputImageURLs: []string{raw}}
	require.Nil(t, validateWokeyImageRequest(r))
	r.InputImageURLs = []string{"data:image/gif;base64,AAAA"}
	require.NotNil(t, validateWokeyImageRequest(r))
	r.InputImageURLs = nil
	data := make([]byte, 10<<20+1)
	copy(data, testWokeyPNG)
	img := OpenAIImagesUpload{Data: data[:10<<20]}
	r.Uploads = []OpenAIImagesUpload{img, img, img, img}
	require.Nil(t, validateWokeyImageRequest(r))
	r.Uploads = append(r.Uploads, img)
	require.NotNil(t, validateWokeyImageRequest(r))
	r.Uploads = []OpenAIImagesUpload{{Data: data}}
	require.NotNil(t, validateWokeyImageRequest(r))
}
