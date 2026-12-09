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
	smartRouterTextProbeInterval          = 10 * time.Minute
	smartRouterTextProbeWorkers           = 8
	smartRouterTextProbeConfirmationAfter = 20 * time.Second
	smartRouterTextProbeShortLimit        = 30 * time.Second
	smartRouterTextProbeHighTimeout       = 60 * time.Second
	smartRouterTextStreamFailureWindow    = 5 * time.Minute
	smartRouterTextStreamFailureThreshold = 2
)

// SmartRouterTextStreamRequest belongs to a single gateway request and is
// reused by its forwarding attempts. Only confirmed failures allocate state.
type SmartRouterTextStreamRequest struct {
	failedAccounts map[int64]struct{}
}

type smartRouterTextProbeUsage interface {
	GetModelStatsWithUsageFiltersBySource(context.Context, time.Time, time.Time, usagestats.UsageLogFilters, string) ([]usagestats.ModelStat, error)
}

type smartRouterTextProbeTarget struct {
	model           string
	upstreamModel   string
	endpoint        string
	highReasoning   bool
	streamFailureAt time.Time
}

func (target smartRouterTextProbeTarget) timeout(short int) time.Duration {
	if target.highReasoning {
		return smartRouterTextProbeHighTimeout
	}
	return smartRouterTextProbeShortTimeout(short)
}

func smartRouterTextProbeShortTimeout(seconds int) time.Duration {
	return min(time.Duration(seconds)*time.Second, smartRouterTextProbeShortLimit)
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
	s.gateway.expireSmartRouterTextStreamFailures(now)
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
		"active_accounts", len(accounts), "interval_seconds", int(smartRouterTextProbeInterval.Seconds()), "timeout_seconds", int(smartRouterTextProbeShortTimeout(s.cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds).Seconds()))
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
		if quarantined.streamFailureAt.After(now) {
			continue
		}
		model := chooseSmartRouterTextProbeModel(account, ranking, quarantined.model)
		if model == "" {
			continue
		}
		target := resolveSmartRouterTextProbeTarget(account, model)
		target.highReasoning = quarantined.highReasoning
		target.streamFailureAt = quarantined.streamFailureAt
		if !target.streamFailureAt.IsZero() && target.model == quarantined.model && target.upstreamModel == quarantined.upstreamModel &&
			quarantined.endpoint == "/v1/chat/completions" && account.Type == AccountTypeAPIKey &&
			openai_compat.NormalizeResponsesSupportMode(account.GetExtraString(openai_compat.ExtraKeyResponsesMode)) != openai_compat.ResponsesSupportModeForceResponses {
			// An auto-mode account may accept both protocols. Recheck its actual
			// failed Chat route while respecting an explicit protocol change.
			target.endpoint = "/v1/chat/completions"
		}
		probes.Go(func() error {
			s.gateway.runTextProbeForAccount(ctx, now, account, target, quarantined.model != "", s.gateway.probeSmartRouterTextFirstOutput)
			return nil
		})
	}
	_ = probes.Wait()
	return ranking
}

func (s *OpenAIGatewayService) runTextProbeForAccount(
	ctx context.Context,
	roundAt time.Time,
	account *Account,
	target smartRouterTextProbeTarget,
	rechecking bool,
	probe func(context.Context, *Account, smartRouterTextProbeTarget) smartRouterTextProbeObservation,
) {
	started := time.Now()
	observation := probe(ctx, account, target)
	if ctx.Err() != nil {
		return
	}
	if target.needsHighConfirmation(observation) {
		s.logTextProbeResult(ctx, roundAt, account.ID, target, observation, time.Since(started), "high_confirmation", rechecking)
		target.highReasoning = true
		started = time.Now()
		observation = probe(ctx, account, target)
		if ctx.Err() != nil {
			return
		}
	}
	action := s.applySmartRouterTextProbe(account.ID, target, observation.outcome, roundAt)
	s.logTextProbeResult(ctx, roundAt, account.ID, target, observation, time.Since(started), action, rechecking)
}

func (target smartRouterTextProbeTarget) needsHighConfirmation(observation smartRouterTextProbeObservation) bool {
	return !target.highReasoning && observation.outcome == textProbeHealthy &&
		observation.elapsed > smartRouterTextProbeConfirmationAfter && observation.elapsed <= smartRouterTextProbeShortLimit
}

func (s *OpenAIGatewayService) logTextProbeResult(ctx context.Context, roundAt time.Time, accountID int64, target smartRouterTextProbeTarget, observation smartRouterTextProbeObservation, elapsed time.Duration, action string, rechecking bool) {
	var outputMillis any
	if observation.outcome == textProbeHealthy {
		outputMillis = observation.elapsed.Milliseconds()
	}
	effort := "default"
	if target.highReasoning {
		effort = "high"
	}
	level := slog.LevelInfo
	if action == "paused" {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "smart_router_text_probe_result", "round_at", roundAt, "account_id", accountID, "model", target.model, "upstream_model", target.upstreamModel,
		"probe_endpoint", target.endpoint, "reasoning_effort", effort, "timeout_seconds", int(target.timeout(s.cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds).Seconds()),
		"status_code", observation.statusCode, "probe_elapsed_ms", elapsed.Milliseconds(), "first_output_ms", outputMillis, "outcome", observation.outcome,
		"action", action, "rechecking", rechecking, "requires_stream_completion", !target.streamFailureAt.IsZero(), "paused", s.IsSmartRouterTextProbePaused(accountID))
}

type smartRouterTextProbeOutcome string

const (
	textProbeHealthy      smartRouterTextProbeOutcome = "healthy"
	textProbeSlow         smartRouterTextProbeOutcome = "first_output_timeout"
	textProbeUnavailable  smartRouterTextProbeOutcome = "upstream_unavailable"
	textProbeInconclusive smartRouterTextProbeOutcome = "inconclusive"
)

func (s *OpenAIGatewayService) applySmartRouterTextProbe(accountID int64, target smartRouterTextProbeTarget, outcome smartRouterTextProbeOutcome, roundAt time.Time) string {
	s.smartRouterTextStreamMu.Lock()
	defer s.smartRouterTextStreamMu.Unlock()

	prior, wasPaused := s.smartRouterTextProbeBlocks.Load(accountID)
	previous, _ := prior.(smartRouterTextProbeTarget)
	// A probe may only change the pause it was started to check. A later
	// production failure requires a complete-stream result from the next round.
	if previous.streamFailureAt.After(roundAt) || previous.streamFailureAt != target.streamFailureAt {
		return "none"
	}
	switch outcome {
	case textProbeHealthy:
		if wasPaused {
			s.smartRouterTextProbeBlocks.Delete(accountID)
			if previous != target {
				return "requalified_after_route_change"
			}
			return "recovered"
		}
	case textProbeSlow, textProbeUnavailable:
		s.smartRouterTextProbeBlocks.Store(accountID, target)
		if !wasPaused {
			return "paused"
		}
	}
	return "none"
}

// ObserveSmartRouterTextStreamFailure keeps transport-driven quarantine in the
// same text-only state consumed by the periodic probe and scheduler.
func (s *OpenAIGatewayService) ObserveSmartRouterTextStreamFailure(ctx context.Context, request *SmartRouterTextStreamRequest, account *Account, requestedModel, endpoint string, body []byte, result *OpenAIForwardResult, err error) {
	if !s.smartRouterTextProbeEnabled() || account == nil || ctx.Err() != nil || OpenAIImageGenerationIntentFromContext(ctx) ||
		(endpoint != "/v1/chat/completions" && endpoint != "/v1/responses") ||
		(result != nil && (result.ClientDisconnect || result.OpenAIWSMode || result.ImageRequest || result.ImageCount > 0)) {
		return
	}
	code := smartRouterTextStreamFailureCode(err)
	if code == "" || !smartRouterTextProbeAccountEligible(account) || IsExplicitImageGenerationIntent(endpoint, requestedModel, body) {
		return
	}
	model := gjson.GetBytes(body, "model").String()
	target := resolveSmartRouterTextProbeTarget(account, model)
	if result != nil && result.UpstreamModel != "" {
		target.upstreamModel = result.UpstreamModel
	}
	if model == "" || !isSmartRouterGPTTextModel(target.upstreamModel) || IsExplicitImageGenerationIntent(endpoint, model, body) {
		return
	}
	target.endpoint = endpoint
	if _, alreadyCounted := request.failedAccounts[account.ID]; alreadyCounted {
		return
	}
	if request.failedAccounts == nil {
		request.failedAccounts = make(map[int64]struct{})
	}
	request.failedAccounts[account.ID] = struct{}{}
	count := s.recordSmartRouterTextStreamFailure(account.ID, target, time.Now())
	slog.WarnContext(ctx, "smart_router_text_stream_failed", "account_id", account.ID, "model", requestedModel,
		"upstream_model", target.upstreamModel, "upstream_endpoint", endpoint, "error_code", code,
		"qualifying_failures", count, "failure_window_seconds", int(smartRouterTextStreamFailureWindow.Seconds()),
		"stream_pause", count == smartRouterTextStreamFailureThreshold)
}

func (s *OpenAIGatewayService) recordSmartRouterTextStreamFailure(accountID int64, target smartRouterTextProbeTarget, now time.Time) int {
	s.smartRouterTextStreamMu.Lock()
	defer s.smartRouterTextStreamMu.Unlock()

	prior, _ := s.smartRouterTextProbeBlocks.Load(accountID)
	previous, _ := prior.(smartRouterTextProbeTarget)
	first, counted := s.smartRouterTextStreamFirst[accountID]
	if previous.streamFailureAt.IsZero() && (!counted || now.Sub(first) > smartRouterTextStreamFailureWindow) {
		if s.smartRouterTextStreamFirst == nil {
			s.smartRouterTextStreamFirst = make(map[int64]time.Time)
		}
		s.smartRouterTextStreamFirst[accountID] = now
		return 1
	}
	delete(s.smartRouterTextStreamFirst, accountID)
	target.highReasoning = previous.highReasoning
	target.streamFailureAt = now
	if !now.After(previous.streamFailureAt) {
		target.streamFailureAt = previous.streamFailureAt.Add(time.Nanosecond)
	}
	s.smartRouterTextProbeBlocks.Store(accountID, target)
	return smartRouterTextStreamFailureThreshold
}

func (s *OpenAIGatewayService) expireSmartRouterTextStreamFailures(now time.Time) {
	s.smartRouterTextStreamMu.Lock()
	defer s.smartRouterTextStreamMu.Unlock()
	for accountID, first := range s.smartRouterTextStreamFirst {
		if now.Sub(first) > smartRouterTextStreamFailureWindow {
			delete(s.smartRouterTextStreamFirst, accountID)
		}
	}
}

func smartRouterTextStreamFailureCode(err error) string {
	if !shouldClassifyOpenAIUpstreamStreamReadError(err) || errors.Is(err, bufio.ErrTooLong) || IsOpenAIStreamClientDisconnect(err) {
		return ""
	}
	var streamEvent *openAIChatStreamErrorEvent
	if errors.As(err, &streamEvent) && streamEvent != nil && streamEvent.requestRejected {
		return ""
	}
	if code, _, ok := OpenAIUpstreamStreamReadErrorDetails(err); ok {
		return code
	}
	var failover *UpstreamFailoverError
	if !errors.As(err, &failover) || failover == nil || failover.StatusCode != http.StatusBadGateway ||
		failover.RequestScopedTransient || failover.Scope == GatewayFailureScopeRequest || failover.IsCredentialFailure() {
		return ""
	}
	code := gjson.GetBytes(failover.ResponseBody, "error.code").String()
	switch code {
	case OpenAIUpstreamHTTP2StreamErrorCode, OpenAIUpstreamStreamReadErrorCode, OpenAIUpstreamStreamTruncatedCode:
		return code
	default:
		return ""
	}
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
	timeout := target.timeout(s.cfg.Gateway.SmartRouter.TextProbeTimeoutSeconds)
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
		if !target.streamFailureAt.IsZero() {
			observation.outcome, observation.elapsed = readSmartRouterTextProbeCompletion(probeCtx, resp.Body, target.endpoint, started)
			return observation
		}
		observation.outcome = readSmartRouterTextProbe(probeCtx, resp.Body)
	default:
		observation.outcome = textProbeInconclusive
	}
	observation.elapsed = time.Since(started)
	return observation
}

type smartRouterTextProbeObservation struct {
	outcome    smartRouterTextProbeOutcome
	statusCode int
	elapsed    time.Duration
}

func (s *OpenAIGatewayService) buildSmartRouterTextProbeRequest(ctx context.Context, account *Account, target smartRouterTextProbeTarget) (*http.Request, error) {
	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	prompt := "Reply with only OK."
	if target.highReasoning {
		prompt = "Compute (19 * 7) - 8. Reply with the integer only."
	}
	if target.endpoint == "/v1/chat/completions" {
		url, err := s.openAIChatCompletionsTargetURL(account)
		if err != nil {
			return nil, err
		}
		payload := createOpenAIChatCompletionsTestPayload(target.upstreamModel, prompt)
		if target.highReasoning {
			payload["reasoning_effort"] = "high"
		}
		body, _ := json.Marshal(payload)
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
	if target.highReasoning {
		payload["reasoning"] = map[string]string{"effort": "high"}
	}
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
			case "server_error", "upstream_error", "service_unavailable", OpenAIUpstreamHTTP2StreamErrorCode, OpenAIUpstreamStreamReadErrorCode, OpenAIUpstreamStreamTruncatedCode:
				return textProbeUnavailable
			}
		}
	}
	return smartRouterTextProbeReadFailure(ctx)
}

func readSmartRouterTextProbeCompletion(ctx context.Context, body io.Reader, endpoint string, started time.Time) (smartRouterTextProbeOutcome, time.Duration) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 256*1024)
	frames := newBoundedGatewaySSEFrames(nil)
	var chatTerminal openAIRawStreamTerminalState
	var firstOutput time.Duration
	var sawText bool
	observe := func(frame openAICompatSSEFrame) smartRouterTextProbeOutcome {
		if ctx.Err() != nil {
			return smartRouterTextProbeReadFailure(ctx)
		}
		data := strings.TrimSpace(frame.Data)
		if frame.EventType == "error" {
			return textProbeUnavailable
		}
		if data == "[DONE]" {
			if endpoint == "/v1/chat/completions" && sawText {
				return textProbeHealthy
			}
			return textProbeInconclusive
		}
		if !gjson.Valid(data) {
			return textProbeInconclusive
		}
		event := gjson.Parse(openAICompatPayloadWithEventType(data, frame.EventType))
		if event.Get("error").IsObject() || event.Get("response.error").IsObject() {
			return textProbeUnavailable
		}
		if !sawText && smartRouterTextProbeHasText(event) {
			sawText = true
			firstOutput = time.Since(started)
		}
		switch event.Get("type").String() {
		case "error", "response.failed", "response.incomplete":
			return textProbeUnavailable
		case "response.completed", "response.done":
			status := event.Get("response.status").String()
			if endpoint == "/v1/responses" && sawText && (status == "" || status == "completed") {
				return textProbeHealthy
			}
			return textProbeInconclusive
		}
		if endpoint == "/v1/chat/completions" && chatTerminal.ObserveDataLine(data) != nil {
			return textProbeInconclusive
		}
		return ""
	}
	for scanner.Scan() {
		frame, ready, err := frames.AddLine(scanner.Text())
		if err != nil {
			return textProbeInconclusive, firstOutput
		}
		if ready {
			if outcome := observe(frame); outcome != "" {
				return outcome, firstOutput
			}
		}
	}
	if scanner.Err() != nil || ctx.Err() != nil {
		return smartRouterTextProbeReadFailure(ctx), firstOutput
	}
	if frame, ready := frames.Finish(); ready {
		if outcome := observe(frame); outcome != "" {
			return outcome, firstOutput
		}
	}
	if sawText && chatTerminal.Terminated() {
		return textProbeHealthy, firstOutput
	}
	return textProbeInconclusive, firstOutput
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
