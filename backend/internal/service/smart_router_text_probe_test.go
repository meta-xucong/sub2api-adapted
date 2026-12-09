package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type smartRouterTextProbeUsageTestRepo struct {
	UsageLogRepository
	models []usagestats.ModelStat
	err    error
	calls  int
}

func (r *smartRouterTextProbeUsageTestRepo) GetModelStatsWithUsageFiltersBySource(_ context.Context, start, end time.Time, filters usagestats.UsageLogFilters, source string) ([]usagestats.ModelStat, error) {
	r.calls++
	if end.Sub(start) != 24*time.Hour {
		return nil, errors.New("expected a rolling 24-hour window")
	}
	if !filters.ExcludeImageUsage || source != usagestats.ModelSourceRequested {
		return nil, errors.New("expected requested models without image usage")
	}
	return append([]usagestats.ModelStat(nil), r.models...), r.err
}

type smartRouterTextProbeAccountTestRepo struct {
	AccountRepository
	accounts []Account
}

func (r *smartRouterTextProbeAccountTestRepo) ListActive(context.Context) ([]Account, error) {
	return r.accounts, nil
}

type smartRouterTextProbeMockUpstream struct {
	HTTPUpstream
	do func(*http.Request, int64) (*http.Response, error)
}

func (s smartRouterTextProbeMockUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	return s.do(req, accountID)
}

func TestSmartRouterTextProbeRankingAndRecovery(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.SmartRouter.Enabled = true
	cfg.Gateway.SmartRouter.TextProbeEnabled = true
	cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds = 10
	newAccount := func(id int64, models map[string]any) Account {
		return Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
			Credentials: map[string]any{"api_key": "example", "model_mapping": models}}
	}
	accounts := &smartRouterTextProbeAccountTestRepo{accounts: []Account{
		newAccount(15, map[string]any{"gpt-alpha": "gpt-alpha", "gpt-beta": "gpt-beta"}),
		newAccount(27, map[string]any{"gpt-image-2": "gpt-image-2"}),
	}}
	usage := &smartRouterTextProbeUsageTestRepo{models: []usagestats.ModelStat{
		{Model: "gpt-beta", Requests: 10, TotalTokens: 10000},
		{Model: "gpt-alpha", Requests: 20},
		{Model: "gpt-image-2", Requests: 1000},
	}}
	var calls sync.Map
	fail := true
	gateway := &OpenAIGatewayService{cfg: cfg, httpUpstream: smartRouterTextProbeMockUpstream{do: func(req *http.Request, id int64) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		calls.Store(id, gjson.GetBytes(body, "model").String())
		status := http.StatusOK
		if fail && id == 15 {
			status = http.StatusBadGateway
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"))}, nil
	}}}
	worker := NewSmartRouterCalibrationService(accounts, gateway, nil, cfg)
	worker.textProbeUsage = usage
	ctx := context.Background()

	ranking := worker.runTextProbeRound(ctx, nil)
	require.Equal(t, []string{"gpt-alpha", "gpt-beta"}, ranking)
	model, _ := calls.Load(int64(15))
	require.Equal(t, "gpt-alpha", model)
	_, imageProbed := calls.Load(int64(27))
	require.False(t, imageProbed)
	require.True(t, gateway.IsSmartRouterTextProbePaused(15))

	usage.models[0].Requests = 30
	accounts.accounts = append(accounts.accounts, newAccount(16, map[string]any{"gpt-beta": "gpt-beta"}))
	fail = false
	ranking = worker.runTextProbeRound(ctx, ranking)
	require.Equal(t, []string{"gpt-beta", "gpt-alpha"}, ranking)
	model, _ = calls.Load(int64(15))
	require.Equal(t, "gpt-alpha", model, "recovery must re-test the failed model")
	model, _ = calls.Load(int64(16))
	require.Equal(t, "gpt-beta", model, "new accounts are checked automatically")
	require.False(t, gateway.IsSmartRouterTextProbePaused(15))

	usage.err = errors.New("statistics unavailable")
	require.Equal(t, ranking, worker.runTextProbeRound(ctx, ranking))
	model, _ = calls.Load(int64(15))
	require.Equal(t, "gpt-beta", model, "healthy accounts use the latest good ranking")
	require.Equal(t, 3, usage.calls)
}

func TestSmartRouterTextProbeOnlyCountsText(t *testing.T) {
	ctx := context.Background()
	for _, data := range []string{
		`{"type":"response.created"}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"thinking"}`,
		`{"choices":[{"delta":{"role":"assistant","reasoning_content":"thinking"}}]}`,
	} {
		require.Equal(t, textProbeInconclusive, readSmartRouterTextProbe(ctx, strings.NewReader("data: "+data+"\n\n")))
	}
	require.Equal(t, textProbeInconclusive, readSmartRouterTextProbe(ctx, strings.NewReader("data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"model_not_found\"}}}\n\n")))
	require.Equal(t, textProbeUnavailable, readSmartRouterTextProbe(ctx, strings.NewReader("data: {\"type\":\"error\",\"error\":{\"code\":\"server_error\"}}\n\n")))
	require.Equal(t, textProbeHealthy, readSmartRouterTextProbe(ctx, strings.NewReader("data: {\"type\":\"response.output_text.done\",\"text\":\"OK\"}\n\n")))
	require.Equal(t, textProbeHealthy, readSmartRouterTextProbe(ctx, strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n")))
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	require.Equal(t, textProbeSlow, readSmartRouterTextProbe(expired, strings.NewReader("")))
}

func TestSmartRouterTextProbeHighConfirmationAndRecovery(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	ctx := context.Background()
	account := Account{
		ID: 15, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"api_key": "example", "model_mapping": map[string]any{"gpt-alpha": "gpt-alpha", "gpt-beta": "gpt-beta", "gpt-image-2": "gpt-image-2"}},
	}
	cfg := &config.Config{}
	cfg.Gateway.SmartRouter.Enabled = true
	cfg.Gateway.SmartRouter.TextProbeEnabled = true
	cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds = 30
	gateway := &OpenAIGatewayService{
		cfg: cfg, accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{account}},
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}
	target := resolveSmartRouterTextProbeTarget(&account, "gpt-alpha")
	for _, elapsed := range []time.Duration{time.Second, 20 * time.Second, 30*time.Second + time.Nanosecond} {
		require.False(t, target.needsHighConfirmation(smartRouterTextProbeObservation{outcome: textProbeHealthy, elapsed: elapsed}))
	}
	require.Equal(t, 30*time.Second, target.timeout(45))
	require.True(t, target.needsHighConfirmation(smartRouterTextProbeObservation{outcome: textProbeHealthy, elapsed: 30 * time.Second}))
	require.False(t, target.needsHighConfirmation(smartRouterTextProbeObservation{outcome: textProbeSlow, elapsed: 30 * time.Second}))
	chat := target
	chat.endpoint = "/v1/chat/completions"
	chat.highReasoning = true
	chatReq, err := gateway.buildSmartRouterTextProbeRequest(ctx, &account, chat)
	require.NoError(t, err)
	chatBody, err := io.ReadAll(chatReq.Body)
	require.NoError(t, err)
	require.Equal(t, "high", gjson.GetBytes(chatBody, "reasoning_effort").String())

	var probeEfforts []bool
	gateway.runTextProbeForAccount(ctx, time.Now(), &account, target, false, func(_ context.Context, _ *Account, t smartRouterTextProbeTarget) smartRouterTextProbeObservation {
		probeEfforts = append(probeEfforts, t.highReasoning)
		if !t.highReasoning {
			return smartRouterTextProbeObservation{outcome: textProbeHealthy, elapsed: 20*time.Second + time.Nanosecond}
		}
		return smartRouterTextProbeObservation{outcome: textProbeSlow, elapsed: time.Minute}
	})
	require.Equal(t, []bool{false, true}, probeEfforts)
	require.True(t, gateway.IsSmartRouterTextProbePaused(account.ID))
	selection, _, err := gateway.SelectAccountWithScheduler(ctx, nil, "", "", "gpt-beta", nil, OpenAIUpstreamTransportAny, false)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, selection)
	selection, _, err = gateway.SelectAccountWithSchedulerForImages(ctx, nil, "", "gpt-image-2", nil, OpenAIImagesCapabilityBasic)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.Equal(t, account.ID, selection.Account.ID)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}

	probes := 0
	gateway.httpUpstream = smartRouterTextProbeMockUpstream{do: func(req *http.Request, _ int64) (*http.Response, error) {
		probes++
		deadline, ok := req.Context().Deadline()
		require.True(t, ok)
		require.InDelta(t, float64(time.Minute), float64(time.Until(deadline)), float64(time.Second))
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, "gpt-alpha", gjson.GetBytes(body, "model").String(), "recovery rechecks the model that triggered the pause")
		require.Equal(t, "high", gjson.GetBytes(body, "reasoning.effort").String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"125\"}\n\n"))}, nil
	}}
	repo := &smartRouterTextProbeAccountTestRepo{accounts: []Account{account}}
	worker := NewSmartRouterCalibrationService(repo, gateway, nil, cfg)
	worker.textProbeUsage = &smartRouterTextProbeUsageTestRepo{models: []usagestats.ModelStat{{Model: "gpt-beta", Requests: 25}}}
	worker.runTextProbeRound(ctx, nil)
	require.Equal(t, 1, probes, "paused high-reasoning routes perform only the high recheck")
	require.False(t, gateway.IsSmartRouterTextProbePaused(account.ID))
}

func TestSmartRouterTextProbeRequalifiesChangedMapping(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"model_mapping": map[string]any{"fast": "gpt-alpha", "gpt-image-2": "gpt-beta"},
	}}
	chosen := chooseSmartRouterTextProbeModel(account, []string{"gpt-gamma"}, "")
	require.Equal(t, "fast", chosen)
	previous := resolveSmartRouterTextProbeTarget(account, chosen)
	current := previous
	current.upstreamModel = "gpt-beta"
	gateway := &OpenAIGatewayService{}
	require.Equal(t, "paused", gateway.applySmartRouterTextProbe(17, previous, textProbeSlow, time.Now()))
	require.Equal(t, "requalified_after_route_change", gateway.applySmartRouterTextProbe(17, current, textProbeHealthy, time.Now()))
}

func TestSmartRouterTextProbeSchedulingScope(t *testing.T) {
	ctx := context.Background()
	require.True(t, isSmartRouterTextProbeSelection(ctx, "gpt-beta", PlatformOpenAI, OpenAIEndpointCapabilityChatCompletions, "", ""))
	require.False(t, isSmartRouterTextProbeSelection(ctx, "gpt-image-2", PlatformOpenAI, "", "", ""))
	require.False(t, isSmartRouterTextProbeSelection(ctx, "gpt-beta", PlatformOpenAI, "", OpenAIImagesCapabilityBasic, ""))
	require.False(t, isSmartRouterTextProbeSelection(WithOpenAIImageGenerationIntent(ctx), "gpt-beta", PlatformOpenAI, OpenAIEndpointCapabilityResponses, "", ""))
	require.False(t, isSmartRouterTextProbeSelection(ctx, "gpt-beta", PlatformOpenAI, OpenAIEndpointCapabilityEmbeddings, "", ""))

	cfg := &config.Config{}
	cfg.Gateway.SmartRouter.Enabled = true
	cfg.Gateway.SmartRouter.TextProbeEnabled = true
	gateway := &OpenAIGatewayService{cfg: cfg}
	gateway.applySmartRouterTextProbe(15, smartRouterTextProbeTarget{model: "gpt-alpha"}, textProbeSlow, time.Now())
	require.True(t, gateway.IsSmartRouterTextProbeRequestPaused(15, "gpt-beta", nil))
	require.False(t, gateway.IsSmartRouterTextProbeRequestPaused(15, "gpt-beta", []byte(`{"tools":[{"type":"image_generation","model":"gpt-image-2"}]}`)))
	callerExcluded := map[int64]struct{}{99: {}}
	require.Equal(t, map[int64]struct{}{15: {}, 99: {}}, gateway.excludeSmartRouterTextProbeAccounts(callerExcluded))
	require.Equal(t, map[int64]struct{}{99: {}}, callerExcluded)
}

func TestSmartRouterTextProbePausesWholeTextAccountThroughScheduler(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	ctx := context.Background()
	account := Account{
		ID: 15, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"model_mapping": map[string]any{"gpt-alpha": "gpt-alpha", "gpt-beta": "gpt-beta", "gpt-image-2": "gpt-image-2"}},
	}
	cfg := &config.Config{}
	cfg.Gateway.SmartRouter.Enabled = true
	cfg.Gateway.SmartRouter.TextProbeEnabled = true
	gateway := &OpenAIGatewayService{
		cfg: cfg, accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{account}},
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}
	target := smartRouterTextProbeTarget{model: "gpt-alpha"}
	require.Equal(t, "paused", gateway.applySmartRouterTextProbe(account.ID, target, textProbeSlow, time.Now()))
	selection, _, err := gateway.SelectAccountWithScheduler(ctx, nil, "", "", "gpt-beta", nil, OpenAIUpstreamTransportAny, false)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, selection)
	selection, _, err = gateway.SelectAccountWithSchedulerForImages(ctx, nil, "", "gpt-image-2", nil, OpenAIImagesCapabilityBasic)
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
	require.Equal(t, "recovered", gateway.applySmartRouterTextProbe(account.ID, target, textProbeHealthy, time.Now()))
	selection, _, err = gateway.SelectAccountWithScheduler(ctx, nil, "", "", "gpt-beta", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}
