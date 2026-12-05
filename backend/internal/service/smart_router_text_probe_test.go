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
	require.Equal(t, "paused", gateway.applySmartRouterTextProbe(17, previous, textProbeSlow))
	require.Equal(t, "requalified_after_route_change", gateway.applySmartRouterTextProbe(17, current, textProbeHealthy))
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
	gateway.applySmartRouterTextProbe(15, smartRouterTextProbeTarget{model: "gpt-alpha"}, textProbeSlow)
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
	require.Equal(t, "paused", gateway.applySmartRouterTextProbe(account.ID, target, textProbeSlow))
	selection, _, err := gateway.SelectAccountWithScheduler(ctx, nil, "", "", "gpt-beta", nil, OpenAIUpstreamTransportAny, false)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, selection)
	selection, _, err = gateway.SelectAccountWithSchedulerForImages(ctx, nil, "", "gpt-image-2", nil, OpenAIImagesCapabilityBasic)
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
	require.Equal(t, "recovered", gateway.applySmartRouterTextProbe(account.ID, target, textProbeHealthy))
	selection, _, err = gateway.SelectAccountWithScheduler(ctx, nil, "", "", "gpt-beta", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}
