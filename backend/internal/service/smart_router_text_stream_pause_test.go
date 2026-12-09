package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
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

func TestSmartRouterTextStreamFailurePausesAndRechecksSameProtocol(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	ctx := context.Background()
	gateway, account := streamPauseTestGateway()
	const chat = "/v1/chat/completions"
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n"
	const providerError = "event: error\ndata: {\"error\":{\"code\":\"upstream_http2_stream_error\"}}\n\n"
	body := []byte(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	stream := providerError
	gateway.httpUpstream = smartRouterTextProbeMockUpstream{do: func(req *http.Request, id int64) (*http.Response, error) {
		require.Equal(t, chat, req.URL.Path, "recheck must use the failed Chat route despite advertised Responses support")
		require.Equal(t, account.ID, id)
		payload, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, "gpt-6.2-sol", gjson.GetBytes(payload, "model").String())
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}, nil
	}}
	observeFailedAttempt := func(request *SmartRouterTextStreamRequest) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, chat, bytes.NewReader(body))
		result, err := gateway.ForwardAsChatCompletions(ctx, c, account, body, "", "")
		require.ErrorContains(t, err, "upstream Chat Completions error event")
		gateway.ObserveSmartRouterTextStreamFailure(ctx, request, account, "gpt-6.2-sol", GetActualOpenAIUpstreamEndpoint(c), body, result, err)
	}
	firstRequest := &SmartRouterTextStreamRequest{}
	observeFailedAttempt(firstRequest)
	observeFailedAttempt(firstRequest)
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
	observeFailedAttempt(&SmartRouterTextStreamRequest{})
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

	repo := &smartRouterTextProbeAccountTestRepo{accounts: []Account{*account}}
	worker := NewSmartRouterCalibrationService(repo, gateway, nil, gateway.cfg)
	worker.textProbeUsage = &smartRouterTextProbeUsageTestRepo{models: []usagestats.ModelStat{{Model: "gpt-6.1-terra", Requests: 10}}}
	for _, broken := range []string{delta, delta + providerError} {
		stream = broken
		worker.runTextProbeRound(ctx, nil)
		require.True(t, gateway.IsSmartRouterTextProbePaused(account.ID), "first text followed by a broken stream cannot recover the route")
	}
	stream = delta + "data: [DONE]\n\n"
	worker.runTextProbeRound(ctx, nil)
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
	stream = providerError
	observeFailedAttempt(firstRequest)
	observeFailedAttempt(&SmartRouterTextStreamRequest{})
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID), "recovery clears the count and a prior request's retry remains deduplicated")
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
			for range 2 {
				gateway.ObserveSmartRouterTextStreamFailure(tc.ctx, &SmartRouterTextStreamRequest{}, account, "gpt-6.2-sol", responses, tc.body, tc.result, tc.err)
			}
			require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
			require.Empty(t, gateway.smartRouterTextStreamFirst)
		})
	}
}

func TestSmartRouterTextStreamFailureSupersedesEarlierProbe(t *testing.T) {
	gateway, account := streamPauseTestGateway()
	ctx := context.Background()
	const responses = "/v1/responses"
	body := []byte(`{"model":"gpt-6.2-sol","stream":true}`)
	target := resolveSmartRouterTextProbeTarget(account, "gpt-6.2-sol")
	gateway.runTextProbeForAccount(ctx, time.Now().Add(-time.Second), account, target, false,
		func(context.Context, *Account, smartRouterTextProbeTarget) smartRouterTextProbeObservation {
			for range 2 {
				gateway.ObserveSmartRouterTextStreamFailure(ctx, &SmartRouterTextStreamRequest{}, account, target.model, responses, body, nil, &UpstreamFailoverError{
					StatusCode: http.StatusBadGateway, ResponseBody: []byte(`{"error":{"code":"upstream_http2_stream_error"}}`),
				})
			}
			return smartRouterTextProbeObservation{outcome: textProbeHealthy, elapsed: time.Second}
		})
	require.True(t, gateway.IsSmartRouterTextProbePaused(account.ID), "a probe started before the 502 cannot resume this account")
}

func TestSmartRouterTextStreamFailureWindowIsPerAccount(t *testing.T) {
	gateway, account := streamPauseTestGateway()
	target := resolveSmartRouterTextProbeTarget(account, "gpt-6.2-sol")
	now := time.Now()
	otherID := account.ID + 1
	require.Equal(t, 1, gateway.recordSmartRouterTextStreamFailure(account.ID, target, now))
	require.Equal(t, 1, gateway.recordSmartRouterTextStreamFailure(otherID, target, now))
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
	require.False(t, gateway.IsSmartRouterTextProbePaused(otherID))
	require.Equal(t, 2, gateway.recordSmartRouterTextStreamFailure(otherID, target, now.Add(5*time.Minute)))
	require.True(t, gateway.IsSmartRouterTextProbePaused(otherID))
	outside := now.Add(5*time.Minute + time.Nanosecond)
	require.Equal(t, 1, gateway.recordSmartRouterTextStreamFailure(account.ID, target, outside))
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
	gateway.expireSmartRouterTextStreamFailures(outside.Add(6 * time.Minute))
	require.Empty(t, gateway.smartRouterTextStreamFirst)
	require.True(t, gateway.IsSmartRouterTextProbePaused(otherID))
}

func TestSmartRouterTextProbeCompletionChecksTerminalEventAndReadError(t *testing.T) {
	const responses = "/v1/responses"
	const chat = "/v1/chat/completions"
	const responseText = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"
	const responseDone = "event: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n"
	const chatTextDone = "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"
	for _, tc := range []struct {
		name, endpoint, stream string
		readError              error
		want                   smartRouterTextProbeOutcome
	}{
		{"responses completed", responses, responseText + responseDone, nil, textProbeHealthy},
		{"responses text then EOF", responses, responseText, nil, textProbeInconclusive},
		{"responses upstream failure", responses, responseText + "data: {\"type\":\"response.failed\"}\n\n", nil, textProbeUnavailable},
		{"chat finish reason then clean EOF", chat, chatTextDone, nil, textProbeHealthy},
		{"chat finish reason then HTTP2 reset", chat, chatTextDone, errors.New("stream error: stream ID 5; INTERNAL_ERROR"), textProbeInconclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader = strings.NewReader(tc.stream)
			if tc.readError != nil {
				body = io.MultiReader(body, iotest.ErrReader(tc.readError))
			}
			outcome, firstOutput := readSmartRouterTextProbeCompletion(context.Background(), body, tc.endpoint, time.Now().Add(-time.Second))
			require.Equal(t, tc.want, outcome)
			require.GreaterOrEqual(t, firstOutput, time.Second)
		})
	}
}
