//go:build unit

package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type astraAudioUpstream struct {
	service.HTTPUpstream
	hits     []int64
	bodies   [][]byte
	failures int
}

func (u *astraAudioUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.hits = append(u.hits, id)
	u.bodies = append(u.bodies, body)
	if len(u.hits) <= u.failures {
		return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"upstream unavailable"}}`))}, nil
	}
	sse := `data: {"type":"response.output_text.delta","delta":"heard"}

data: {"type":"response.completed","response":{"id":"resp_astra","model":"gpt-6.3-astra","status":"completed","usage":{"input_tokens":5,"output_tokens":2}}}

`
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
}

const audioDataURL = "data:audio/mpeg;base64,QUJD"
const astraAudioBlock = `{"type":"input_audio","audio_url":"` + audioDataURL + `"}`
const astraAudioInput = `[{"role":"user","content":[` + astraAudioBlock + `]}]`

func TestAstraAudioResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, input, path string
		ids               []int64
		failures          int
		want              []int64
	}{
		{"tools", `[{"role":"user","content":"listen"},{"type":"custom_tool_call","name":"exec","call_id":"call_1","input":"sample"},{"type":"custom_tool_call_output","call_id":"call_1","output":[{"type":"input_text","text":"sample"},` + astraAudioBlock + `]}]`, "input.2.output.1.audio_url", []int64{16, 24, 47, 15}, 0, []int64{15}},
		{"user", astraAudioInput, "input.0.content.0.audio_url", []int64{16, 6, 27}, 0, []int64{27}},
		{"retry", astraAudioInput, "input.0.content.0.audio_url", []int64{24, 6, 27}, 1, []int64{27, 6}},
		{"onlyBackup", astraAudioInput, "input.0.content.0.audio_url", []int64{16, 47}, 0, []int64{47}},
		{"noAudioRoute", astraAudioInput, "", []int64{16, 24, 99}, 0, nil},
		{"ordinary", `"input_audio"`, "", []int64{16}, 0, []int64{16}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var accounts []service.Account
			group := int64(16)
			for priority, id := range tc.ids {
				accounts = append(accounts, service.Account{ID: id, GroupIDs: []int64{group}, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: priority,
					Credentials: map[string]any{"api_key": "placeholder", "base_url": "https://audio.example.test", "model_mapping": map[string]any{"gpt-6.3-astra": "gpt-6.3-astra"}},
					Extra:       map[string]any{"openai_responses_supported": true}})
			}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Gateway.MaxAccountSwitches = 3
			cfg.Default.RateMultiplier = 1
			upstream := &astraAudioUpstream{failures: tc.failures}
			repo := openAIImagesFailoverAccountRepo{accounts: accounts}
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":`+tc.input+`}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{Matched: true, GroupID: group, PublicModel: "gpt-6.3-astra", TargetPlatform: service.PlatformOpenAI}))
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 42, GroupID: &group, Group: &service.Group{ID: group, Platform: service.PlatformComposite, Status: service.StatusActive}, User: &service.User{ID: 41, Status: service.StatusActive}})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 41})
			h.Responses(c)
			require.Equal(t, tc.want, upstream.hits, rec.Body.String())
			if len(tc.want) == 0 {
				require.NotEqual(t, 200, rec.Code)
				return
			}
			require.Equal(t, 200, rec.Code)
			require.Contains(t, rec.Body.String(), "heard")
			for _, body := range upstream.bodies {
				require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(body, "model").String())
				if tc.path != "" {
					require.Equal(t, audioDataURL, gjson.GetBytes(body, tc.path).String())
				}
			}
		})
	}
}

func TestAstraAudioWebsocketFirstFrame(t *testing.T) {
	group := &service.Group{ID: 16, Platform: service.PlatformOpenAI, Status: service.StatusActive}
	got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
		group: group, requestGroupID: 16,
		firstPayload:         `{"type":"response.create","model":"gpt-6.3-astra","input":` + astraAudioInput + `}`,
		additionalAccountIDs: []int64{16, 47, 15},
	})
	require.Len(t, got.logs, 1)
	require.EqualValues(t, 15, got.logs[0].AccountID)
	require.Equal(t, audioDataURL, gjson.GetBytes(got.upstreamFirstPayload, "input.0.content.0.audio_url").String())
}
