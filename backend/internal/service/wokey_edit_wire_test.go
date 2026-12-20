package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWokeyEditWire(t *testing.T) {
	first, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAAEElEQVR4nGP8zwACTGCSAQANHQEDgslx/wAAAABJRU5ErkJggg==")
	require.NoError(t, err)
	second, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAAEklEQVR4nGNkYPjPwMDAxAAGAAsfAQMU4wsAAAAAAElFTkSuQmCC")
	require.NoError(t, err)
	for _, tc := range []struct {
		label string
		id    int64
		refs  [][]byte
	}{
		{"single", 27, [][]byte{first}},
		{"multiple", 27, [][]byte{second, first}},
		{"four-with-repeated-references", 27, [][]byte{second, first, first, second}},
		{"generation", 27, nil},
		{"other-account", 18, [][]byte{first}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			content := []map[string]string{{"type": "input_text", "text": "edit fixture"}}
			for _, raw := range tc.refs {
				content = append(content, map[string]string{"type": "input_image", "image_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)})
			}
			envelope, err := json.Marshal(map[string]any{
				"model":       "gpt-image-2.5",
				"input":       []any{map[string]any{"role": "user", "content": content}},
				"tools":       []any{map[string]string{"type": "image_generation", "size": "2048x2048"}},
				"tool_choice": map[string]string{"type": "image_generation"},
			})
			require.NoError(t, err)
			body, parsed, err := BuildOpenAIResponsesImageBridgeRequest(envelope)
			require.NoError(t, err)
			wire := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"b64_json":"eA=="}]}`))}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: wire}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", parsed.Endpoint, bytes.NewReader(body))
			acct := &Account{ID: tc.id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture", "base_url": "https://api.wokey.ai/v1", "model_mapping": map[string]any{"gpt-image-2.5": "gpt-image-2.6"}}}
			_, err = svc.ForwardImages(context.Background(), c, acct, body, parsed, "")
			require.NoError(t, err)
			var out map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire.lastBody, &out))
			require.JSONEq(t, `"gpt-image-2.6"`, string(out["model"]))
			require.JSONEq(t, `"edit fixture"`, string(out["prompt"]))
			require.JSONEq(t, `"2048x2048"`, string(out["size"]))
			if len(tc.refs) == 0 {
				require.Equal(t, "/v1/images/generations", wire.lastReq.URL.Path)
				require.NotContains(t, out, "image")
				return
			}
			require.Equal(t, "/v1/images/edits", wire.lastReq.URL.Path)
			if tc.id != 27 {
				require.NotContains(t, out, "image")
				require.Contains(t, out, "images")
				return
			}
			require.NotContains(t, out, "images")
			var urls []string
			if len(tc.refs) == 1 {
				var single string
				require.NoError(t, json.Unmarshal(out["image"], &single))
				urls = []string{single}
			} else {
				require.NoError(t, json.Unmarshal(out["image"], &urls))
			}
			require.Len(t, urls, len(tc.refs))
			for i, url := range urls {
				data, ok := strings.CutPrefix(url, "data:image/png;base64,")
				require.True(t, ok)
				raw, err := base64.StdEncoding.DecodeString(data)
				require.NoError(t, err)
				require.Equal(t, tc.refs[i], raw)
			}
		})
	}
}
