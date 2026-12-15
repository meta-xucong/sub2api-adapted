package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func streamPauseTestGateway() (*OpenAIGatewayService, *Account) {
	cfg := &config.Config{}
	cfg.Gateway.SmartRouter.Enabled = true
	cfg.Gateway.SmartRouter.TextProbeEnabled = true
	cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds = 30
	account := &Account{
		ID: 16, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 2,
		Extra: map[string]any{openai_compat.ExtraKeyResponsesSupported: true},
		Credentials: map[string]any{
			"api_key": "fixture-key", "base_url": "https://upstream.example",
			"model_mapping": map[string]any{"gpt-6.2-sol": "gpt-6.2-sol", "gpt-6.1-terra": "gpt-6.1-terra", "gpt-image-2": "gpt-image-2"},
		},
	}
	return &OpenAIGatewayService{
		cfg: cfg, accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{*account}},
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}, account
}

func TestSmartRouterTextStreamFailureFreezesTextOnFirstRequest(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	ctx := context.Background()
	gateway, account := streamPauseTestGateway()
	const chat = "/v1/chat/completions"
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n"
	const providerError = "event: error\ndata: {\"error\":{\"code\":\"upstream_http2_stream_error\"}}\n\n"
	body := []byte(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	gateway.httpUpstream = smartRouterTextProbeMockUpstream{do: func(req *http.Request, id int64) (*http.Response, error) {
		require.Equal(t, chat, req.URL.Path)
		require.Equal(t, account.ID, id)
		payload, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, "gpt-6.2-sol", gjson.GetBytes(payload, "model").String())
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(delta + providerError)),
		}, nil
	}}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, chat, bytes.NewReader(body))
	result, err := gateway.ForwardAsChatCompletions(ctx, c, account, body, "", "")
	require.ErrorContains(t, err, "upstream Chat Completions error event")
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), "OK")

	request := &SmartRouterTextStreamRequest{}
	endpoint := GetActualOpenAIUpstreamEndpoint(c)
	gateway.ObserveSmartRouterTextStreamFailure(ctx, request, account, "gpt-6.2-sol", endpoint, body, result, err)
	require.True(t, gateway.IsSmartRouterTextProbePaused(account.ID))

	selection, _, err := gateway.SelectAccountWithScheduler(ctx, nil, "", "", "gpt-6.1-terra", nil, OpenAIUpstreamTransportAny, false)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, selection)
	selection, _, err = gateway.SelectAccountWithSchedulerForImages(ctx, nil, "", "gpt-image-2", nil, OpenAIImagesCapabilityBasic)
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}

	gateway.expireSmartRouterTextStreamCooldowns(gateway.smartRouterTextStreamCooldownUntil[account.ID])
	streamErr := newOpenAIUpstreamStreamReadError(io.ErrUnexpectedEOF)
	gateway.ObserveSmartRouterTextStreamFailure(ctx, request, account, "gpt-6.2-sol", endpoint, body, result, streamErr)
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID), "the same request cannot start another cooldown")
}

func TestSmartRouterTextStreamFailureIgnoresNonTextAndUnclassifiedErrors(t *testing.T) {
	const responses = "/v1/responses"
	textBody := []byte(`{"model":"gpt-6.2-sol","stream":true}`)
	imageBody := []byte(`{"model":"gpt-6.2-sol","tools":[{"type":"image_generation"}]}`)
	ctx := context.Background()
	streamErr := newOpenAIUpstreamStreamReadError(io.ErrUnexpectedEOF)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		body   []byte
		result *OpenAIForwardResult
		err    error
	}{
		{"image intent in request", ctx, imageBody, nil, streamErr},
		{"image generation context", WithOpenAIImageGenerationIntent(ctx), textBody, nil, streamErr},
		{"image creates partial result", ctx, textBody, &OpenAIForwardResult{ImageCount: 1}, streamErr},
		{"client disconnected", ctx, textBody, &OpenAIForwardResult{ClientDisconnect: true}, streamErr},
		{"request cancelled", cancelled, textBody, nil, streamErr},
		{"attempt timed out", ctx, textBody, nil, newOpenAIUpstreamStreamReadError(context.DeadlineExceeded)},
		{"response size limit", ctx, textBody, nil, newOpenAIUpstreamStreamReadError(ErrUpstreamResponseBodyTooLarge)},
		{"validation error in SSE", ctx, textBody, nil, newOpenAIUpstreamStreamReadError(newOpenAIChatStreamErrorEvent(`{"error":{"type":"invalid_request_error"}}`))},
		{"unclassified 502", ctx, textBody, nil, &UpstreamFailoverError{StatusCode: http.StatusBadGateway}},
		{"request scoped 502", ctx, textBody, nil, &UpstreamFailoverError{StatusCode: http.StatusBadGateway, RequestScopedTransient: true, ResponseBody: []byte(`{"error":{"code":"upstream_stream_read_error"}}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway, account := streamPauseTestGateway()
			gateway.ObserveSmartRouterTextStreamFailure(tc.ctx, &SmartRouterTextStreamRequest{}, account, "gpt-6.2-sol", responses, tc.body, tc.result, tc.err)
			require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
			require.Empty(t, gateway.smartRouterTextStreamCooldownUntil)
		})
	}
}

func TestSmartRouterTextStreamCooldownExpiresWithoutAProbe(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	gateway, account := streamPauseTestGateway()
	now := time.Now()
	require.Equal(t, now, gateway.freezeSmartRouterTextAfterStreamFailure(account.ID, now.Add(-5*time.Minute)))
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
	selection, _, err := gateway.SelectAccountWithScheduler(context.Background(), nil, "", "", "gpt-6.1-terra", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
	require.Contains(t, gateway.smartRouterTextStreamCooldownUntil, account.ID, "scheduling honors the deadline before periodic cleanup")
	gateway.expireSmartRouterTextStreamCooldowns(now)
	require.Empty(t, gateway.smartRouterTextStreamCooldownUntil)

	until := gateway.freezeSmartRouterTextAfterStreamFailure(account.ID, now)
	require.Equal(t, now.Add(5*time.Minute), until)
	require.Equal(t, until, gateway.freezeSmartRouterTextAfterStreamFailure(account.ID, now.Add(time.Minute)))
	require.True(t, gateway.IsSmartRouterTextProbePaused(account.ID))
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID+1))
}

func TestSmartRouterTextStreamCooldownDoesNotOverrideProbePause(t *testing.T) {
	gateway, account := streamPauseTestGateway()
	target := resolveSmartRouterTextProbeTarget(account, "gpt-6.2-sol")
	until := gateway.freezeSmartRouterTextAfterStreamFailure(account.ID, time.Now())
	require.Equal(t, "none", gateway.applySmartRouterTextProbe(account.ID, target, textProbeHealthy))
	require.True(t, gateway.IsSmartRouterTextProbePaused(account.ID), "a healthy probe cannot shorten the stream cooldown")

	require.Equal(t, "paused", gateway.applySmartRouterTextProbe(account.ID, target, textProbeSlow))
	gateway.expireSmartRouterTextStreamCooldowns(until)
	require.True(t, gateway.IsSmartRouterTextProbePaused(account.ID), "expiry cannot lift a probe pause")

	require.Equal(t, "recovered", gateway.applySmartRouterTextProbe(account.ID, target, textProbeHealthy))
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
}
