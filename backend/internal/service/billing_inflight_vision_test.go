//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestAnthropicResponsesVisionEstimateSharesCappedTokens(t *testing.T) {
	const model = "claude-sonnet-5-5"
	body := []byte(`{"input":[
		{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"data:image/png;base64,AAAA"}]},
		{"type":"function_call_output","output":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},
		{"role":"user","content":[{"type":"input_image","image_url":"https://example.test/image.png"},{"type":"input_image","image_url":"data:image/png;base64,"}]}
	]}`)
	cfg := &config.Config{}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{
		DefaultMaxTokens: 4096, MaxInputTokens: 20_000, MaxOutputTokens: 128,
	}
	req := InflightEstimateRequest{Model: model, BodyBytes: len(body)}
	req.SetAnthropicResponsesVisionEstimate(cfg, body)
	require.Equal(t, &inflightTokenCounts{input: (len(body)-8)/4 + 2*4784, output: 128}, req.visionTokens)
	require.Equal(t, len(body), req.BodyBytes)

	cfg.Billing.InflightReservation.MaxInputTokens = 4800
	req.SetAnthropicResponsesVisionEstimate(cfg, body)
	require.Equal(t, &inflightTokenCounts{input: 4800, output: 128}, req.visionTokens)
	ctx := context.Background()
	groupID := int64(7)
	apiKey := &APIKey{GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformComposite}}
	billing := NewBillingService(cfg, nil)
	prices, err := billing.GetModelPricing(model)
	require.NoError(t, err)
	nativeEstimate := (inflightEstimateDeps{cfg: cfg, billing: billing}).estimateOne(ctx, apiKey, model, req, 1, 1)
	require.InDelta(t, 4800*prices.InputPricePerToken+128*prices.OutputPricePerToken, nativeEstimate, 1e-12)

	snapshot, err := buildUnifiedGatewayRoutePricingSnapshot(UnifiedGatewayRoutePricingConfig{
		TargetGroupID: groupID,
		Revision:      1,
		Entries: []UnifiedGatewayRoutePricingEntry{
			{AccountID: 37, Model: model, Kind: UnifiedGatewayRoutePricingToken, TokenBasePrice: routePricingTokenBase(10, 20, 0, 0, 0, 0)},
		},
	})
	require.NoError(t, err)
	settings := &SettingService{cfg: cfg}
	settings.routePricingSnapshot.Store(snapshot)
	_, routeEstimate, planned := settings.prepareUnifiedGatewayRoutePricingDecision(ctx, apiKey, req, nativeEstimate, true, 1)
	require.True(t, planned)
	require.InDelta(t, (4800*10+128*20)/1_000_000.0, routeEstimate, 1e-12)
}

func TestAnthropicResponsesVisionEstimateIgnoresNonVisionRequests(t *testing.T) {
	textBody := []byte(`{"input":[{"role":"user","content":[{"type":"input_text","text":"data:image/png;base64,AAAA"}]}]}`)
	textReq := InflightEstimateRequest{BodyBytes: len(textBody)}
	textReq.SetAnthropicResponsesVisionEstimate(nil, textBody)
	require.Nil(t, textReq.visionTokens)

	imageBody := []byte(`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`)
	imageReq := InflightEstimateRequest{BodyBytes: len(imageBody), Kind: InflightEstimateImage}
	imageReq.SetAnthropicResponsesVisionEstimate(nil, imageBody)
	require.Nil(t, imageReq.visionTokens)
}

func TestAnthropicResponsesVisionEstimateKeepsBytesForToolOutputFallback(t *testing.T) {
	body := []byte(`{"input":[
		{"type":"function_call_output","output":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":42}]},
		{"type":"function_call_output","output":[{"type":"input_image","type":"unsupported","image_url":"data:image/png;base64,AAAA"}]},
		{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}
	]}`)
	req := InflightEstimateRequest{BodyBytes: len(body)}
	req.SetAnthropicResponsesVisionEstimate(nil, body)
	require.Equal(t, &inflightTokenCounts{input: (len(body)-4)/4 + 4784, output: 8192}, req.visionTokens)
}
