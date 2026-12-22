package handler

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type gptReservationSettings struct{ service.SettingRepository }

func (gptReservationSettings) GetValue(_ context.Context, key string) (string, error) {
	if key != service.UnifiedGatewayRoutePricingSettingKey {
		return "", service.ErrSettingNotFound
	}
	return `{"target_group_id":16,"revision":1,"entries":[
		{"account_id":15,"model":"gpt-6.3-astra","kind":"token","multiplier":0.05},
		{"account_id":27,"model":"gpt-6.3-astra","kind":"token","token_base_price":{
		 "input_per_million":3.036,"output_per_million":15.18,"cache_read_per_million":0.1518,
		 "cache_write_per_million":7.59,"cache_write_5m_per_million":3.795,"cache_write_1h_per_million":7.59}}
	]}`, nil
}

func TestOpenAIResponsesInflightU89(t *testing.T) {
	const (
		model   = "gpt-6.3-astra"
		size    = 9_145_060
		balance = 40.926051
		held    = 22.784255
	)
	ctx := context.Background()
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{
		Enabled: true, DefaultMaxTokens: 8192, MaxInputTokens: 200_000, MaxOutputTokens: 128_000,
	}
	settings := service.NewSettingService(gptReservationSettings{}, cfg)
	require.NoError(t, settings.LoadUnifiedGatewayRoutePricingAtStartup(ctx))
	group := &service.Group{ID: 16, Platform: service.PlatformComposite, RateMultiplier: 1.25}
	user := &service.User{ID: 1}
	key := &service.APIKey{ID: 2, UserID: user.ID, User: user, GroupID: &group.ID, Group: group}
	cfg.Pricing.DataDir = t.TempDir()
	cfg.Pricing.UpdateIntervalHours = 24
	const catalog = `{"gpt-6.3-astra":{"input_cost_per_token":0.000008,"output_cost_per_token":0.00004}}`
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Pricing.DataDir, "model_pricing.json"), []byte(catalog), 0600))
	pricing := service.NewPricingService(cfg, nil)
	require.NoError(t, pricing.Initialize())
	t.Cleanup(pricing.Stop)
	billing := service.NewBillingService(cfg, pricing)
	gateway := service.NewOpenAIGatewayService(
		nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, billing, nil, nil, nil, nil, nil, nil,
		service.NewModelPricingResolver(nil, billing), nil, nil, settings, nil,
	)
	// Reproduce only the recorded size and billing inputs, without customer content.
	const prefix = `{"model":"gpt-6.3-astra","input":"`
	body := []byte(prefix + strings.Repeat("x", size-len(prefix)-2) + `"}`)
	req := tokenInflightEstimate(model, body)
	req.ResponsesImage = service.OpenAIResponsesImageInflightEstimate(model, body)
	require.Nil(t, req.ResponsesImage)
	require.Equal(t, size, req.BodyBytes)
	native, priced := gateway.EstimateInflightReservation(ctx, key, req)
	require.True(t, priced)
	require.InDelta(t, 2.4096, native, 1e-9)
	_, card, planned := gateway.PrepareUnifiedGatewayRoutePricingReservation(ctx, key, req, 0, false)
	require.True(t, planned)
	uncapped := (float64(size/4)*7.59 + 8192*15.18) * 1.25 / 1e6
	require.InDelta(t, 21.846382, uncapped, 1e-6)
	require.Greater(t, uncapped, balance-held)
	t.Logf("uncapped=%.9f card=%.9f native=%.9f priced=%v available=%.6f", uncapped, card, native, priced, balance-held)
	require.InDelta(t, 2.0529432, card, 1e-9)

	for _, tc := range []struct {
		name          string
		balance, held float64
		wantMessage   string
	}{
		{"original request", balance, held, ""},
		{"other requests temporarily hold funds", balance, balance - 0.01, "other requests"},
		{"balance below estimate even without holds", 1, 0.1, "insufficient balance"},
		{"empty balance", 0, 0, "insufficient balance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newHandlerInflightCache(tc.balance)
			svc := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(svc.Stop)
			if tc.held > 0 {
				other, err := svc.ReserveInflight(ctx, user, group, nil, tc.held)
				require.NoError(t, err)
				require.NotNil(t, other)
				defer other.HandlerDone()
			}
			err := svc.CheckBillingEligibility(ctx, user, key, group, nil, "")
			if tc.balance > 0 {
				require.NoError(t, err)
				reserved, done, reserveErr := reserveInflightBalanceCtx(ctx, svc, gateway, key, nil, req)
				err = reserveErr
				if tc.wantMessage == "" {
					require.NoError(t, err)
					defer done()
					r := service.InflightReservationFromContext(reserved)
					require.NotNil(t, r)
					require.InDelta(t, max(native, card), r.Amount(), 1e-9)
					t.Logf("final reservation=%.9f", r.Amount())
					require.Equal(t, 2, cache.count())
					return
				}
				done()
				require.Equal(t, 1, cache.count())
			}
			if tc.wantMessage != "" {
				require.ErrorIs(t, err, service.ErrInsufficientBalance)
				status, code, msg, _ := billingErrorDetails(err)
				require.Equal(t, http.StatusForbidden, status)
				require.Equal(t, "billing_error", code)
				if tc.wantMessage == "insufficient balance" {
					require.Equal(t, tc.wantMessage, msg)
				} else {
					require.Contains(t, strings.ToLower(msg), tc.wantMessage)
					require.Contains(t, strings.ToLower(msg), "retry")
				}
			}
		})
	}
}
