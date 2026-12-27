//go:build unit

package handler

import (
	"bytes"
	"mime/multipart"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestGrokVideoReservationAndBillingUseSameAliases(t *testing.T) {
	const model = "grok-imagine-video-1.5"
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for k, v := range map[string]string{"model": model, "duration_seconds": "13", "video_resolution": "1080p"} {
		require.NoError(t, writer.WriteField(k, v))
	}
	require.NoError(t, writer.Close())
	for _, tt := range []struct {
		ct   string
		body []byte
	}{
		{writer.FormDataContentType(), buf.Bytes()},
		{"application/json", []byte(`{"model":"grok-imagine-video-1.5","duration_seconds":13,"video_resolution":"1080p"}`)},
		{"application/json", []byte(`{"model":"grok-imagine-video-1.5","duration":"13","resolution":"1080p"}`)},
	} {
		info := service.ParseGrokMediaRequest(tt.ct, tt.body)
		hold := grokMediaInflightEstimate(service.GrokMediaEndpointVideosGenerations, model, info, tt.body)
		require.Equal(t, "1080p", hold.VideoResolution)
		require.Equal(t, 13, hold.VideoDurationSeconds)
		for _, explicit := range []bool{false, true} {
			h, c, key, subject, _, decision, bindings := grokRoutePricingCompletionFixture(t)
			decision.VideoResolution, decision.VideoDurationSeconds = hold.VideoResolution, hold.VideoDurationSeconds
			decision.Entries[0].VideoResolution, decision.Entries[0].VideoDurationSeconds = hold.VideoResolution, hold.VideoDurationSeconds
			ctx := c.Request.Context()
			err := h.gatewayService.StoreGrokVideoPendingBilling(ctx, "task", subject.UserID, key.ID, service.GrokVideoPendingBilling{
				Model: model, BillingModel: model, VideoResolution: hold.VideoResolution, VideoDurationSeconds: hold.VideoDurationSeconds,
				RoutePricingDecision: &decision,
			})
			require.NoError(t, err)
			status := &service.OpenAIForwardResult{ResponseID: "task", Model: model, VideoCount: 1}
			if explicit {
				status.VideoResolution = "720p"
				status.VideoDurationSeconds = 12
			}
			result := prepareGrokVideoCompletionBilling(ctx, h, zap.NewNop(), key, subject, "task", status)
			require.NotNil(t, result)
			if explicit {
				require.Equal(t, "720p", result.VideoResolution)
				require.Equal(t, 12, result.VideoDurationSeconds)
			} else {
				require.Equal(t, "1080p", result.VideoResolution)
				require.Equal(t, 13, result.VideoDurationSeconds)
			}
			require.Nil(t, prepareGrokVideoCompletionBilling(ctx, h, zap.NewNop(), key, subject, "task", status))
			require.Len(t, bindings.billed, 1)
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
			cache := &grokRoutePricingCountingReservationCache{handlerInflightCache: newHandlerInflightCache(10)}
			h.billingCacheService = service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(h.billingCacheService.Stop)
			release := reserveGrokVideoRoutePricing(c, h, key, nil, &service.Account{ID: 1}, result)
			if release != nil {
				t.Cleanup(release)
			}
			price := &service.CostBreakdown{ActualCost: 0.41}
			service.ApplyUnifiedGatewayRoutePricing(c.Request.Context(), key, 1, model, "", "", nil, 0, 1, result.VideoResolution, result.VideoDurationSeconds, price, 1, 1)
			if explicit {
				require.Equal(t, 0.41, price.ActualCost, "a different delivered SKU cannot reuse the 1080p/13s card")
				require.Zero(t, cache.attempts)
			} else {
				require.Equal(t, 0.29, price.ActualCost)
				require.Equal(t, 1, cache.attempts)
				cache.mu.Lock()
				var reserved float64
				for _, v := range cache.res {
					reserved += v
				}
				cache.mu.Unlock()
				require.InDelta(t, price.ActualCost, reserved, 1e-9)
			}
		}
	}
}
