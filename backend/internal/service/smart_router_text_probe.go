package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	smartrouter "github.com/Wei-Shaw/sub2api/internal/smartrouter/core"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"
)

const (
	smartRouterTextProbeInterval = 10 * time.Minute
	smartRouterTextProbeWorkers  = 8
)

type smartRouterTextProbeUsage interface {
	GetModelStatsWithUsageFiltersBySource(context.Context, time.Time, time.Time, usagestats.UsageLogFilters, string) ([]usagestats.ModelStat, error)
}

type smartRouterTextProbeTarget struct {
	model         string
	upstreamModel string
	endpoint      string
}

func resolveSmartRouterTextProbeTarget(account *Account, model string) smartRouterTextProbeTarget {
	endpoint := "/v1/responses"
	if account.Type == AccountTypeAPIKey && !openai_compat.ShouldUseResponsesAPI(account.Extra) {
		endpoint = "/v1/chat/completions"
	}
	return smartRouterTextProbeTarget{model: model, upstreamModel: normalizeOpenAIModelForUpstream(account, account.GetMappedModel(model)), endpoint: endpoint}
}

func smartRouterTextProbeAccountEligible(account *Account) bool {
	if !account.IsOpenAI() || !account.IsSchedulable() || !account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityChatCompletions) {
		return false
	}
	// A custom relay without mappings or a followed catalog does not prove it serves GPT.
	return len(account.GetModelMapping()) > 0 || smartRouterAccountHasChatGPTModel(account) || account.GetUpstreamModelPolicy() == UpstreamModelPolicyFollow
}

func isSmartRouterGPTTextModel(model string) bool {
	model = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	if !isChatGPTModelIdentifier(model) || isOpenAIImageGenerationModel(model) || isOpenAIImageModelName(model) {
		return false
	}
	for _, part := range strings.FieldsFunc(model, func(r rune) bool { return r == '-' || r == '_' || r == ':' }) {
		switch part {
		case "image", "realtime", "audio", "tts", "transcribe", "embedding", "moderation":
			return false
		}
	}
	return true
}

func rankSmartRouterTextProbeModels(stats []usagestats.ModelStat) []string {
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Requests == stats[j].Requests {
			return stats[i].Model < stats[j].Model
		}
		return stats[i].Requests > stats[j].Requests
	})
	var models []string
	for _, stat := range stats {
		if stat.Requests > 0 && isSmartRouterGPTTextModel(stat.Model) {
			models = append(models, stat.Model)
		}
	}
	return models
}

func smartRouterTextProbeSupportsModel(account *Account, model string) bool {
	return strings.TrimSpace(model) != "" && !isOpenAIImageGenerationModel(model) && !isOpenAIImageModelName(model) && account.IsModelSupported(model) &&
		isSmartRouterGPTTextModel(account.GetMappedModel(model))
}

// A quarantined account must prove the specific model that caused the quarantine
// recovered. Fall back to current supported models if that mapping was removed.
func chooseSmartRouterTextProbeModel(account *Account, ranked []string, quarantinedModel string) string {
	if smartRouterTextProbeSupportsModel(account, quarantinedModel) {
		return quarantinedModel
	}
	for _, model := range ranked {
		if smartRouterTextProbeSupportsModel(account, model) {
			return model
		}
	}
	// An unused explicit mapping should still be checked on a newly added account.
	var fallback string
	for model := range account.GetModelMapping() {
		if !strings.Contains(model, "*") && smartRouterTextProbeSupportsModel(account, model) && (fallback == "" || model < fallback) {
			fallback = model
		}
	}
	return fallback
}

func (s *SmartRouterCalibrationService) startTextProbeLoop() {
	if s.textProbeUsage == nil || !s.gateway.smartRouterTextProbeEnabled() {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.textProbeStop = cancel
	go func() {
		ticker := time.NewTicker(smartRouterTextProbeInterval)
		defer ticker.Stop()
		var ranking []string
		for {
			ranking = s.runTextProbeRound(ctx, ranking)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *SmartRouterCalibrationService) runTextProbeRound(ctx context.Context, ranking []string) []string {
	statsCtx, cancelStats := context.WithTimeout(ctx, 15*time.Second)
	now := time.Now().UTC()
	rankingRefreshed := false
	stats, err := s.textProbeUsage.GetModelStatsWithUsageFiltersBySource(statsCtx, now.Add(-24*time.Hour), now, usagestats.UsageLogFilters{ExcludeImageUsage: true}, usagestats.ModelSourceRequested)
	cancelStats()
	if err == nil {
		ranking = rankSmartRouterTextProbeModels(stats)
		rankingRefreshed = true
	} else if ctx.Err() == nil {
		slog.Warn("smart_router_text_probe_usage_stats_failed", "error", err)
	}
	accountsCtx, cancelAccounts := context.WithTimeout(ctx, 15*time.Second)
	accounts, err := s.accountRepo.ListActive(accountsCtx)
	cancelAccounts()
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("smart_router_text_probe_accounts_failed", "error", err)
		}
		return ranking
	}
	topModel := ""
	if len(ranking) > 0 {
		topModel = ranking[0]
	}
	slog.Info("smart_router_text_probe_round", "round_at", now, "top_model", topModel, "ranked_models", len(ranking), "ranking_refreshed", rankingRefreshed,
		"active_accounts", len(accounts), "interval_seconds", int(smartRouterTextProbeInterval.Seconds()), "timeout_seconds", s.cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds)
	var probes errgroup.Group
	probes.SetLimit(smartRouterTextProbeWorkers)
	for i := range accounts {
		if ctx.Err() != nil {
			break
		}
		account := &accounts[i]
		if !smartRouterTextProbeAccountEligible(account) {
			continue
		}
		previous, _ := s.gateway.smartRouterTextProbeBlocks.Load(account.ID)
		quarantined, _ := previous.(smartRouterTextProbeTarget)
		model := chooseSmartRouterTextProbeModel(account, ranking, quarantined.model)
		if model == "" {
			continue
		}
		target := resolveSmartRouterTextProbeTarget(account, model)
		probes.Go(func() error {
			started := time.Now()
			observation := s.gateway.probeSmartRouterTextFirstOutput(ctx, account, target)
			if ctx.Err() == nil {
				action := s.gateway.applySmartRouterTextProbe(account.ID, target, observation.outcome)
				outputMillis := any(nil)
				if observation.outcome == textProbeHealthy {
					outputMillis = observation.elapsedMillis
				}
				level := slog.LevelInfo
				if action == "paused" {
					level = slog.LevelWarn
				}
				slog.Log(ctx, level, "smart_router_text_probe_result", "round_at", now, "account_id", account.ID, "model", target.model, "upstream_model", target.upstreamModel,
					"probe_endpoint", target.endpoint, "status_code", observation.statusCode, "probe_elapsed_ms", time.Since(started).Milliseconds(),
					"first_output_ms", outputMillis, "outcome", observation.outcome, "action", action, "rechecking", quarantined.model != "", "paused", s.gateway.IsSmartRouterTextProbePaused(account.ID))
			}
			return nil
		})
	}
	_ = probes.Wait()
	return ranking
}

type smartRouterTextProbeOutcome string

const (
	textProbeHealthy      smartRouterTextProbeOutcome = "healthy"
	textProbeSlow         smartRouterTextProbeOutcome = "first_output_timeout"
	textProbeUnavailable  smartRouterTextProbeOutcome = "upstream_unavailable"
	textProbeInconclusive smartRouterTextProbeOutcome = "inconclusive"
)

func (s *OpenAIGatewayService) applySmartRouterTextProbe(accountID int64, target smartRouterTextProbeTarget, outcome smartRouterTextProbeOutcome) string {
	switch outcome {
	case textProbeHealthy:
		if prior, wasPaused := s.smartRouterTextProbeBlocks.LoadAndDelete(accountID); wasPaused {
			if prior != target {
				return "requalified_after_route_change"
			}
			return "recovered"
		}
	case textProbeSlow, textProbeUnavailable:
		_, wasPaused := s.smartRouterTextProbeBlocks.Swap(accountID, target)
		if !wasPaused {
			return "paused"
		}
	}
	return "none"
}

func (s *OpenAIGatewayService) smartRouterTextProbeEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.SmartRouter.Enabled && s.cfg.Gateway.SmartRouter.TextProbeEnabled
}

func (s *OpenAIGatewayService) IsSmartRouterTextProbePaused(accountID int64) bool {
	if !s.smartRouterTextProbeEnabled() {
		return false
	}
	_, paused := s.smartRouterTextProbeBlocks.Load(accountID)
	return paused
}

func (s *OpenAIGatewayService) IsSmartRouterTextProbeRequestPaused(accountID int64, model string, body []byte) bool {
	return s.IsSmartRouterTextProbePaused(accountID) && isSmartRouterGPTTextModel(model) &&
		!IsExplicitImageGenerationIntent(openAIResponsesEndpoint, model, body)
}

func isSmartRouterTextProbeSelection(ctx context.Context, model, platform string, capability OpenAIEndpointCapability, imageCapability OpenAIImagesCapability, routeCapability smartrouter.Capability) bool {
	return isSmartRouterGPTTextModel(model) && isSmartRouterTextProbeEligibleSelection(ctx, platform, capability, imageCapability, routeCapability)
}

func isSmartRouterTextProbeEligibleSelection(ctx context.Context, platform string, capability OpenAIEndpointCapability, imageCapability OpenAIImagesCapability, routeCapability smartrouter.Capability) bool {
	if NormalizeOpenAICompatiblePlatform(platform) != PlatformOpenAI || imageCapability != "" || OpenAIImageGenerationIntentFromContext(ctx) || routeCapability == smartrouter.CapabilityImageGeneration || routeCapability == smartrouter.CapabilityImageEdit {
		return false
	}
	return capability == "" || capability == OpenAIEndpointCapabilityChatCompletions || capability == OpenAIEndpointCapabilityResponses
}

func (s *OpenAIGatewayService) excludeSmartRouterTextProbeAccounts(excluded map[int64]struct{}) map[int64]struct{} {
	var filtered map[int64]struct{}
	s.smartRouterTextProbeBlocks.Range(func(key, _ any) bool {
		if filtered == nil {
			filtered = make(map[int64]struct{}, len(excluded)+1)
			for id := range excluded {
				filtered[id] = struct{}{}
			}
		}
		filtered[key.(int64)] = struct{}{}
		return true
	})
	if filtered != nil {
		return filtered
	}
	return excluded
}

// Use the normal authentication, upstream request builder and transport, but do
// not report the synthetic attempt to usage or the account-wide rate limiter.
func (s *OpenAIGatewayService) probeSmartRouterTextFirstOutput(ctx context.Context, account *Account, target smartRouterTextProbeTarget) (observation smartRouterTextProbeObservation) {
	timeout := time.Duration(s.cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds) * time.Second
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := s.buildSmartRouterTextProbeRequest(probeCtx, account, target)
	if err != nil {
		observation.outcome = textProbeInconclusive
		return observation
	}
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	started := time.Now()
	resp, err := s.doOpenAIUpstream(req, proxyURL, account)
	if err != nil {
		observation.outcome = smartRouterTextProbeReadFailure(probeCtx)
		return observation
	}
	defer resp.Body.Close()
	observation.statusCode = resp.StatusCode
	switch resp.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		observation.outcome = textProbeUnavailable
	case http.StatusOK:
		observation.outcome = readSmartRouterTextProbe(probeCtx, resp.Body)
	default:
		observation.outcome = textProbeInconclusive
	}
	observation.elapsedMillis = time.Since(started).Milliseconds()
	return observation
}

type smartRouterTextProbeObservation struct {
	outcome       smartRouterTextProbeOutcome
	statusCode    int
	elapsedMillis int64
}

func (s *OpenAIGatewayService) buildSmartRouterTextProbeRequest(ctx context.Context, account *Account, target smartRouterTextProbeTarget) (*http.Request, error) {
	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	const prompt = "Reply with only OK."
	if target.endpoint == "/v1/chat/completions" {
		url, err := s.openAIChatCompletionsTargetURL(account)
		if err != nil {
			return nil, err
		}
		body, _ := json.Marshal(createOpenAIChatCompletionsTestPayload(target.upstreamModel, prompt))
		req, err := http.NewRequestWithContext(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI), http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		account.ApplyHeaderOverrides(req.Header)
		return req, nil
	}
	payload := createOpenAITestPayload(target.upstreamModel, account.UsesOpenAICodexProtocol())
	payload["instructions"] = prompt
	body, _ := json.Marshal(payload)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	c.Request.Header.Set("Accept", "text/event-stream")
	return s.buildUpstreamRequest(ctx, c, account, body, token, true, "", true)
}

func readSmartRouterTextProbe(ctx context.Context, body io.Reader) smartRouterTextProbeOutcome {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 256*1024)
	for scanner.Scan() {
		data, ok := extractOpenAISSEDataLine(scanner.Text())
		if !ok || !gjson.Valid(data) {
			continue
		}
		if smartRouterTextProbeHasText(gjson.Parse(data)) {
			if ctx.Err() != nil {
				return smartRouterTextProbeReadFailure(ctx)
			}
			return textProbeHealthy
		}
		for _, path := range []string{"error.code", "response.error.code", "code"} {
			switch gjson.Get(data, path).String() {
			case "server_error", "upstream_error", "service_unavailable":
				return textProbeUnavailable
			}
		}
	}
	return smartRouterTextProbeReadFailure(ctx)
}

func smartRouterTextProbeHasText(event gjson.Result) bool {
	textPresent := func(value gjson.Result) bool { return value.Type == gjson.String && strings.TrimSpace(value.Str) != "" }
	switch event.Get("type").String() {
	case "response.output_text.delta":
		return textPresent(event.Get("delta"))
	case "response.output_text.done":
		return textPresent(event.Get("text"))
	case "response.completed", "response.done":
		for _, item := range event.Get("response.output").Array() {
			for _, content := range item.Get("content").Array() {
				if content.Get("type").String() == "output_text" && textPresent(content.Get("text")) {
					return true
				}
			}
		}
	}
	return textPresent(event.Get("choices.0.delta.content")) || textPresent(event.Get("choices.0.message.content"))
}

func smartRouterTextProbeReadFailure(ctx context.Context) smartRouterTextProbeOutcome {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return textProbeSlow
	}
	return textProbeInconclusive
}
