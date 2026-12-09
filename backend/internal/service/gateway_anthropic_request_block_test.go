//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const anthropicRequestBlockFixture = `{"error":{"code":"request_blocked","message":"The model just refused a related request, so this request was not sent. Rephrase it, start a new session, or switch models, then try again. Other requests are not affected.","type":"invalid_request_error"},"type":"error"}`

func TestGatewayAnthropicRequestBlockStaysOnCurrentRequest(t *testing.T) {
	const model = "claude-haiku-5-5"
	const success = `{"id":"msg_other","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":2}}`
	for _, tc := range []struct {
		name        string
		passthrough bool
		retry403    bool
	}{
		{name: "messages standard"},
		{name: "messages passthrough", passthrough: true},
		{name: "stops configured same-account retry in standard mode", retry403: true},
		{name: "stops configured same-account retry in passthrough mode", passthrough: true, retry403: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newAnthropicAPIKeyAccountForTest()
			account.Extra["anthropic_passthrough"] = tc.passthrough
			if tc.retry403 {
				account.Credentials["custom_error_codes_enabled"] = true
				account.Credentials["custom_error_codes"] = []any{float64(http.StatusUnauthorized)}
				require.False(t, account.ShouldHandleErrorCode(http.StatusForbidden))
			}
			makeResponse := func(status int, payload string) *http.Response {
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}
			}
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{
				makeResponse(http.StatusForbidden, anthropicRequestBlockFixture),
				makeResponse(http.StatusOK, success),
			}}
			repo := &rateLimitAccountRepoStub{}
			cfg := &config.Config{}
			rateLimit := NewRateLimitService(repo, nil, cfg, nil, nil)
			gateway := &GatewayService{cfg: cfg, httpUpstream: upstream, rateLimitService: rateLimit}
			forward := func(prompt string) (*httptest.ResponseRecorder, *ForwardResult, error) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				body := []byte(`{"model":"` + model + `","max_tokens":32,"messages":[{"role":"user","content":"` + prompt + `"}]}`)
				result, err := gateway.Forward(context.Background(), c, account, &ParsedRequest{Body: NewRequestBodyRef(body), Model: model})
				return recorder, result, err
			}

			blocked, result, err := forward("first request")
			var requestBlock *AnthropicRequestBlockedError
			require.ErrorAs(t, err, &requestBlock)
			require.Contains(t, requestBlock.Message, "Other requests are not affected")
			require.NotErrorAs(t, err, new(*UpstreamFailoverError))
			require.Nil(t, result)
			require.Equal(t, 1, upstream.callCount)
			require.Empty(t, blocked.Body.String())
			require.Zero(t, repo.setErrorCalls)
			require.Zero(t, repo.tempCalls)
			require.True(t, account.IsSchedulable())

			ok, result, err := forward("other user's request")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, ok.Code)
			require.Equal(t, "OK", gjson.Get(ok.Body.String(), "content.0.text").String())
			require.Equal(t, 2, result.Usage.OutputTokens)
			require.Equal(t, 2, upstream.callCount)
		})
	}
}

func TestRateLimitService_AnthropicRequestBlockAndRealForbidden(t *testing.T) {
	repo := &rateLimitAccountRepoStub{}
	service := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	account := newAnthropicAPIKeyAccountForTest()
	ctx := context.Background()

	require.False(t, service.HandleUpstreamError(ctx, account, http.StatusForbidden, nil, []byte(anthropicRequestBlockFixture)))
	require.Zero(t, repo.setErrorCalls)
	require.Zero(t, repo.tempCalls)

	permissionDenied := []byte(`{"type":"error","error":{"type":"permission_error","message":"This API key has no permission to use the workspace."}}`)
	require.True(t, service.HandleUpstreamError(ctx, account, http.StatusForbidden, nil, permissionDenied))
	require.Equal(t, 1, repo.setErrorCalls)
	require.Equal(t, account.ID, repo.lastErrorID)
}
