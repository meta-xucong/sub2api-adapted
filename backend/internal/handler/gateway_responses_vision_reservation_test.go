//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type visionReservationSettings struct{ service.SettingRepository }

func (visionReservationSettings) GetValue(_ context.Context, key string) (string, error) {
	if key != service.UnifiedGatewayRoutePricingSettingKey {
		return "", service.ErrSettingNotFound
	}
	return `{"target_group_id":7,"revision":1,"entries":[
		{"account_id":37,"model":"claude-sonnet-5-5","kind":"token",
		 "token_base_price":{"input_per_million":8.28,"output_per_million":20.7,"cache_read_per_million":0}}
	]}`, nil
}

func TestGatewayResponsesVisionReservationMatchesU89Scenario(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		model       = "claude-sonnet-5-5"
		bodySize    = 51_246_119
		balance     = 160.315899
		preexisting = 146.766739
	)
	// Six copies of a reproducible, valid PNG as two rounds of tool results.
	img := image.NewNRGBA(image.Rect(0, 0, 1600, 1000))
	_, err := rand.New(rand.NewSource(89)).Read(img.Pix)
	require.NoError(t, err)
	var pngData bytes.Buffer
	require.NoError(t, (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&pngData, img))
	encoded := base64.StdEncoding.EncodeToString(pngData.Bytes())
	var payload strings.Builder
	payload.Grow(bodySize)
	payload.WriteString(`{"model":"claude-sonnet-5-5","stream":true,"input":[{"role":"user","content":"Review these pages"}`)
	for i := 0; i < 6; i++ {
		fmt.Fprintf(&payload, `,{"type":"function_call","name":"view_image","call_id":"call_%d","arguments":"{}"},{"type":"function_call_output","call_id":"call_%d","output":[{"type":"input_image","image_url":"data:image/png;base64,`, i, i)
		payload.WriteString(encoded)
		payload.WriteString(`"}]}`)
	}
	payload.WriteString(`],"instructions":"`)
	padding := bodySize - payload.Len() - len(`"}`)
	require.GreaterOrEqual(t, padding, 0)
	require.Less(t, padding, 100_000)
	payload.WriteString(strings.Repeat(" ", padding))
	payload.WriteString(`"}`)
	body := payload.String()
	require.Len(t, body, bodySize)

	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{
		Enabled: true, DefaultMaxTokens: 8192, MaxInputTokens: 200_000, MaxOutputTokens: 128_000,
	}
	ctx := context.Background()
	settings := service.NewSettingService(visionReservationSettings{}, cfg)
	require.NoError(t, settings.LoadUnifiedGatewayRoutePricingAtStartup(ctx))
	groupID := int64(7)
	group := &service.Group{
		ID: groupID, Hydrated: true, Status: service.StatusActive, Platform: service.PlatformComposite, RateMultiplier: 1.25,
	}
	account := &service.Account{
		ID: 37, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		AccountGroups: []service.AccountGroup{{AccountID: 37, GroupID: groupID}},
	}
	scheduler := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil)
	billing := service.NewBillingService(cfg, nil)
	gateway := service.NewGatewayService(
		nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, nil, cfg, scheduler, nil, billing, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, settings, nil, nil, service.NewModelPricingResolver(nil, billing), nil, nil, nil,
	)
	accountKey := &service.APIKey{
		ID: 3, UserID: 9, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 9, Balance: balance, Concurrency: 10},
	}
	ctx = service.WithResolvedTargetPlatform(context.WithValue(ctx, ctxkey.Group, group), service.PlatformAnthropic)

	legacyReq := service.InflightEstimateRequest{Model: model, BodyBytes: bodySize}
	nativeEstimate, priced := gateway.EstimateInflightReservation(ctx, accountKey, legacyReq)
	_, legacyEstimate, planned := gateway.PrepareUnifiedGatewayRoutePricingReservation(ctx, accountKey, legacyReq, nativeEstimate, priced)
	require.True(t, planned)
	require.InDelta(t, 132.811293, legacyEstimate, 0.000001)

	for _, tc := range []struct {
		name    string
		held    float64
		allowed bool
	}{
		{name: "u89 reservation passes", held: preexisting, allowed: true},
		{name: "true insufficient available balance is rejected", held: balance - 0.01},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newHandlerInflightCache(balance)
			billingCache := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCache.Stop)
			held, err := billingCache.ReserveInflight(ctx, accountKey.User, group, nil, tc.held)
			require.NoError(t, err)
			defer held.HandlerDone()
			_, _, err = reserveInflightBalanceCtx(ctx, billingCache, gateway, accountKey, nil, legacyReq)
			require.ErrorIs(t, err, service.ErrInsufficientBalance, "the old whole-body estimate would reject this request")

			h := &GatewayHandler{
				gatewayService: gateway, billingCacheService: billingCache, cfg: cfg,
				concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)).WithContext(ctx)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware.ContextKeyAPIKey), accountKey)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: accountKey.UserID, Concurrency: 10})
			h.Responses(c)

			if tc.allowed {
				require.NotEqual(t, http.StatusForbidden, w.Code, w.Body.String())
				selected, ok := c.Get(opsAccountIDKey)
				require.True(t, ok, w.Body.String())
				require.Equal(t, account.ID, selected)
				reservation := service.InflightReservationFromContext(c.Request.Context())
				require.NotNil(t, reservation)
				require.InDelta(t, ((float64((bodySize-6*len(encoded))/4+6*4784)*8.28+8192*20.7)/1_000_000)*1.25, reservation.Amount(), 1e-9)
				t.Logf("legacy reservation %.6f, corrected reservation %.6f, available %.6f", legacyEstimate, reservation.Amount(), balance-tc.held)
			} else {
				require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), "insufficient balance")
				_, selected := c.Get(opsAccountIDKey)
				require.False(t, selected)
			}
			require.Equal(t, 1, cache.count(), "only the preexisting request should still hold a reservation")
		})
	}
}
