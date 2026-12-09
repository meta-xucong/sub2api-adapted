package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestSmartRouterTextProbeUsesAccountMappingForAliases(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		testSmartRouterTextProbeUsesAccountMappingForAliases(t, "false")
	})
	t.Run("advanced", func(t *testing.T) {
		testSmartRouterTextProbeUsesAccountMappingForAliases(t, "true")
	})
}

func testSmartRouterTextProbeUsesAccountMappingForAliases(t *testing.T, advancedScheduler string) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.SmartRouter.Enabled = true
	cfg.Gateway.SmartRouter.TextProbeEnabled = true
	account := Account{
		ID: 15, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"model_mapping": map[string]any{
			"team-chat": "gpt-alpha", "other-chat": "claude-test",
		}},
	}
	gateway := &OpenAIGatewayService{
		cfg: cfg, accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{account}},
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
		rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(advancedScheduler),
	}
	selectModel := func(ctx context.Context, model string) (*AccountSelectionResult, error) {
		selection, _, err := gateway.SelectAccountWithSchedulerForCapability(ctx, nil, "", "", model, nil,
			OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, false, false, true)
		if selection != nil && selection.ReleaseFunc != nil {
			selection.ReleaseFunc()
		}
		return selection, err
	}

	ctx := context.Background()
	selection, err := selectModel(ctx, "team-chat")
	require.NoError(t, err)
	require.True(t, selection.SmartRouterTextProbeProtected)

	gateway.applySmartRouterTextProbe(account.ID, resolveSmartRouterTextProbeTarget(&account, "team-chat"), textProbeSlow, time.Now())
	selection, err = selectModel(ctx, "team-chat")
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, selection)

	selection, err = selectModel(WithOpenAIImageGenerationIntent(ctx), "team-chat")
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	require.False(t, selection.SmartRouterTextProbeProtected)

	selection, err = selectModel(ctx, "other-chat")
	require.NoError(t, err)
	require.Equal(t, account.ID, selection.Account.ID)
	require.False(t, selection.SmartRouterTextProbeProtected)
}

func TestSmartRouterTextProbeUsesTheWebSocketIngressModel(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.SmartRouter.Enabled = true
	cfg.Gateway.SmartRouter.TextProbeEnabled = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	account := &Account{
		ID: 15, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"model_mapping": map[string]any{"team-chat": "gpt-alpha"}},
	}
	gateway := &OpenAIGatewayService{cfg: cfg}
	gateway.applySmartRouterTextProbe(account.ID, resolveSmartRouterTextProbeTarget(account, "team-chat"), textProbeSlow, time.Now())
	text := []byte(`{"type":"response.create","model":"team-chat"}`)
	image := []byte(`{"type":"response.create","model":"team-chat","tools":[{"type":"image_generation"}]}`)

	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeDedicated
	require.True(t, gateway.IsSmartRouterOpenAIWSFirstRequestPaused(account, "team-chat", "team-chat", text))
	require.False(t, gateway.IsSmartRouterOpenAIWSFirstRequestPaused(account, "team-chat", "team-chat", image))

	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModePassthrough
	require.False(t, gateway.IsSmartRouterOpenAIWSFirstRequestPaused(account, "team-chat", "team-chat", text))
	require.True(t, gateway.IsSmartRouterOpenAIWSFirstRequestPaused(account, "team-chat", "gpt-alpha", text))

	cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
	cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
	require.True(t, gateway.IsSmartRouterOpenAIWSFirstRequestPaused(account, "team-chat", "team-chat", text))
	require.False(t, gateway.IsSmartRouterOpenAIWSFirstRequestPaused(account, "team-chat", "team-chat", image))
	account.Extra = map[string]any{"openai_passthrough": true}
	require.False(t, gateway.IsSmartRouterOpenAIWSFirstRequestPaused(account, "team-chat", "team-chat", text))
}
