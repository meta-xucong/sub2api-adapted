package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	smartrouter "github.com/Wei-Shaw/sub2api/internal/smartrouter/core"
	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
)

const (
	smartRouterCalibrationModel     = "gpt-image-2"
	smartRouterCalibrationTextModel = "gpt-5.5"
	// A red circle on a white 64×64 canvas, shared by both edit transports.
	smartRouterEditPNG    = "iVBORw0KGgoAAAANSUhEUgAAAEAAAABACAIAAAAlC+aJAAAA0UlEQVR42u2ZSxaEMAgEDY/7Xzmzn3ExhibIS7H003YBxsSMOefVOexqHgAAAAAAAAAAAAAAAFAXniU8xs3BhLWH7/D9e1ZH4pus316swLAC98G7xBUImgiXwirdK3RO/g6o0h9Ts1e4D2ie2UIZ6V9VZjLXDyCvf5b0aSEAAACgG0D2ntpDfVqoJUBeFz1XPraFMoqwpGmbnydXO3wUUhUhoOOaZy8vEsIpsMoUKgro4rfwz1K88e/0l7Ou+wPb5nwMowAAAAAAAAAAAAAA1McHAtExi/P+c3QAAAAASUVORK5CYII="
	smartRouterEditPrompt = "Keep the image unchanged except make the red circle blue. No text."
)

type smartRouterCalibrationProbeGateway interface {
	RunSmartRouterImageCalibrationProbeForModel(context.Context, *Account, smartrouter.Capability, string) (int, int64, error)
	RunSmartRouterResponsesCalibrationProbe(context.Context, *Account, string) (int, int64, error)
	RunSmartRouterChatCalibrationProbe(context.Context, *Account, string) (int, int64, error)
	RunSmartRouterEmbeddingCalibrationProbe(context.Context, *Account, string) (int, int64, error)
	RunSmartRouterCompactCalibrationProbe(context.Context, *Account, string) (int, int64, error)
}

// SmartRouterCalibrationService performs one low-volume, capability-aware
// probe cycle at the configured Shanghai calendar time. The ledger's unique
// scheduled_for key prevents duplicate runs if a process is restarted.
type SmartRouterCalibrationService struct {
	accountRepo  AccountRepository
	gateway      *OpenAIGatewayService
	probeGateway smartRouterCalibrationProbeGateway
	ledger       SmartRouterHealthLedger
	cfg          *config.Config

	cron           *cron.Cron
	startOnce      sync.Once
	stopOnce       sync.Once
	probeMu        sync.Mutex
	enrollMu       sync.Mutex
	enrollSeen     map[int64]string
	enrollStop     context.CancelFunc
	textProbeUsage smartRouterTextProbeUsage
	textProbeStop  context.CancelFunc
}

func NewSmartRouterCalibrationService(
	accountRepo AccountRepository,
	gateway *OpenAIGatewayService,
	ledger SmartRouterHealthLedger,
	cfg *config.Config,
) *SmartRouterCalibrationService {
	probeGateway, _ := any(gateway).(smartRouterCalibrationProbeGateway)
	return &SmartRouterCalibrationService{
		accountRepo:  accountRepo,
		gateway:      gateway,
		probeGateway: probeGateway,
		ledger:       ledger,
		cfg:          cfg,
	}
}

func (s *SmartRouterCalibrationService) Start() {
	if s == nil || s.cfg == nil || !s.cfg.Gateway.SmartRouter.Enabled || s.gateway == nil || s.accountRepo == nil {
		return
	}
	s.startOnce.Do(func() {
		s.startTextProbeLoop()
		if !s.cfg.Gateway.SmartRouter.Calibration.Enabled || s.ledger == nil {
			return
		}
		loc := smartRouterCalibrationLocation()
		c := cron.New(cron.WithLocation(loc))
		_, err := c.AddFunc(s.smartRouterCalibrationCronExpression(), func() {
			s.runCalibration()
		})
		if err != nil {
			logger.LegacyPrintf("service.smart_router_calibration", "Smart Router calibration not started: %v", err)
			return
		}
		s.cron = c
		c.Start()
		logger.LegacyPrintf("service.smart_router_calibration", "Smart Router calibration scheduled at %s Asia/Shanghai", s.smartRouterCalibrationCronExpression())
		if s.cfg.Gateway.SmartRouter.Calibration.AutoEnrollEnabled {
			s.startAutoEnrollment()
		}
	})
}

func (s *SmartRouterCalibrationService) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.textProbeStop != nil {
			s.textProbeStop()
		}
		if s.enrollStop != nil {
			s.enrollStop()
		}
		if s.cron == nil {
			return
		}
		ctx := s.cron.Stop()
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
			logger.LegacyPrintf("service.smart_router_calibration", "Smart Router calibration stop timed out")
		}
	})
}

func (s *SmartRouterCalibrationService) smartRouterCalibrationCronExpression() string {
	if s == nil || s.cfg == nil {
		return "0 4 * * *"
	}
	cfg := s.cfg.Gateway.SmartRouter.Calibration
	return fmt.Sprintf("%d %d * * *", cfg.Minute, cfg.Hour)
}

func (s *SmartRouterCalibrationService) startAutoEnrollment() {
	if s == nil || s.accountRepo == nil || s.cfg == nil {
		return
	}
	accounts, err := s.accountRepo.ListActive(context.Background())
	if err != nil {
		logger.LegacyPrintf("service.smart_router_calibration", "auto-enrollment baseline failed: %v", err)
		return
	}
	s.enrollMu.Lock()
	s.enrollSeen = make(map[int64]string, len(accounts))
	for index := range accounts {
		s.enrollSeen[accounts[index].ID] = smartRouterEnrollmentFingerprint(&accounts[index])
	}
	s.enrollMu.Unlock()
	interval := time.Duration(s.cfg.Gateway.SmartRouter.Calibration.AutoEnrollIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.enrollStop = cancel
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.runAutoEnrollment()
			case <-ctx.Done():
				return
			}
		}
	}()
	logger.LegacyPrintf("service.smart_router_calibration", "Smart Router auto-enrollment enabled; reconciliation interval=%s", interval)
}

func (s *SmartRouterCalibrationService) runAutoEnrollment() {
	if s == nil || s.accountRepo == nil || s.gateway == nil || s.cfg == nil {
		return
	}
	if !s.probeMu.TryLock() {
		return
	}
	defer s.probeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), smartRouterEnrollmentBudget(s.cfg))
	defer cancel()
	accounts, err := s.accountRepo.ListActive(ctx)
	if err != nil {
		logger.LegacyPrintf("service.smart_router_calibration", "auto-enrollment account scan failed: %v", err)
		return
	}
	if s.enrollSeen == nil {
		s.enrollSeen = make(map[int64]string)
	}
	for index := range accounts {
		if ctx.Err() != nil {
			return
		}
		account := &accounts[index]
		fingerprint := smartRouterEnrollmentFingerprint(account)
		s.enrollMu.Lock()
		previous, known := s.enrollSeen[account.ID]
		if known && previous == fingerprint {
			s.enrollMu.Unlock()
			continue
		}
		s.enrollSeen[account.ID] = fingerprint
		s.enrollMu.Unlock()
		if !smartRouterAutoEnrollmentEligible(account) {
			continue
		}
		probes := smartRouterAutoEnrollmentProbes(account)
		if len(probes) == 0 {
			_ = s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{
				"smart_router_enrollment": map[string]any{
					"status":      "pending_capability",
					"fingerprint": fingerprint,
					"checked_at":  time.Now().UTC().Format(time.RFC3339),
					"last_error":  "no declared or inferred capability",
				},
			})
			continue
		}
		allSuccess := true
		lastError := ""
		for _, probe := range probes {
			result := s.runProbe(ctx, account, probe)
			if !result.Success {
				allSuccess = false
				lastError = result.ErrorSummary
			}
		}
		status := "ready"
		if !allSuccess {
			status = "degraded"
		}
		updates := map[string]any{
			"smart_router_enrollment": map[string]any{
				"status":       status,
				"fingerprint":  fingerprint,
				"checked_at":   time.Now().UTC().Format(time.RFC3339),
				"capabilities": smartRouterEnrollmentCapabilityNames(probes),
				"last_error":   truncateString(sanitizeUpstreamErrorMessage(lastError), 256),
			},
		}
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, updates); err != nil {
			logger.LegacyPrintf("service.smart_router_calibration", "auto-enrollment state update failed for account %d: %v", account.ID, err)
		}
	}
}

func smartRouterEnrollmentBudget(cfg *config.Config) time.Duration {
	if cfg != nil && cfg.Gateway.SmartRouter.Calibration.TotalBudgetSeconds > 0 {
		return time.Duration(cfg.Gateway.SmartRouter.Calibration.TotalBudgetSeconds) * time.Second
	}
	return 10 * time.Minute
}

func smartRouterAutoEnrollmentEligible(account *Account) bool {
	if account == nil || !account.IsOpenAI() || !account.IsActive() || !account.Schedulable {
		return false
	}
	if !smartRouterAccountHasChatGPTModel(account) &&
		(!smartRouterAccountHasEmbeddingMapping(account) || !account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityEmbeddings)) {
		return false
	}
	if account.TempUnschedulableUntil != nil && time.Now().Before(*account.TempUnschedulableUntil) {
		return false
	}
	_, ok := smartRouterLaneSnapshot(account, nil, false, 0, 0, false, smartrouter.CapabilityChat)
	return ok
}

func smartRouterAutoEnrollmentProbes(account *Account) []smartrouter.CalibrationProbe {
	if account == nil {
		return nil
	}
	lane, ok := smartRouterLaneSnapshot(account, nil, false, 0, 0, false, smartrouter.CapabilityChat)
	if !ok {
		return nil
	}
	capabilities := make(map[smartrouter.Capability]bool)
	for capability := range smartRouterCalibrationTextCapabilities(account) {
		capabilities[capability] = true
	}
	if smartRouterAccountHasImageMapping(account) {
		capabilities[smartrouter.CapabilityImageGeneration] = true
		extra := parseSmartRouterAccountExtra(account)
		if extra.Capabilities[smartrouter.CapabilityImageEdit] {
			capabilities[smartrouter.CapabilityImageEdit] = true
		}
	}
	// A configured chat/responses capability list predates the compact lane in
	// some installations. Missing compact is unknown, not unsupported; the
	// daily probe must still give that account a chance to prove itself.
	if account.AllowsOpenAICompact() && (len(smartRouterCalibrationTextCapabilities(account)) > 0) {
		capabilities[smartrouter.CapabilityResponsesCompact] = true
	}
	ordered := []smartrouter.Capability{
		smartrouter.CapabilityResponses,
		smartrouter.CapabilityChat,
		smartrouter.CapabilityEmbedding,
		smartrouter.CapabilityImageGeneration,
		smartrouter.CapabilityImageEdit,
		smartrouter.CapabilityResponsesCompact,
	}
	probes := make([]smartrouter.CalibrationProbe, 0, len(capabilities))
	for _, capability := range ordered {
		if capabilities[capability] {
			laneID := lane.LaneID
			if capability == smartrouter.CapabilityImageGeneration || capability == smartrouter.CapabilityImageEdit {
				laneID = smartRouterImageLaneID(account.ID, laneID)
			}
			if capability == smartrouter.CapabilityResponsesCompact {
				for _, model := range smartRouterCompactProbeModelsForAccount(account, "gpt-5.4") {
					probes = append(probes, smartrouter.CalibrationProbe{LaneID: laneID, Capability: capability, Model: model, Reason: "new_or_changed_lane"})
				}
				continue
			}
			probes = append(probes, smartrouter.CalibrationProbe{LaneID: laneID, Capability: capability, Reason: "new_or_changed_lane"})
		}
	}
	return probes
}

func smartRouterEnrollmentCapabilityNames(probes []smartrouter.CalibrationProbe) []string {
	seen := make(map[string]struct{}, len(probes))
	result := make([]string, 0, len(probes))
	for _, probe := range probes {
		name := string(probe.Capability)
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		result = append(result, name)
	}
	return result
}

func smartRouterEnrollmentFingerprint(account *Account) string {
	if account == nil {
		return ""
	}
	baseURL := strings.TrimSpace(account.GetCredential("base_url"))
	if parsed, err := url.Parse(baseURL); err == nil {
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.Fragment = ""
		baseURL = parsed.String()
	}
	mapping, _ := json.Marshal(account.GetModelMapping())
	groups := append([]int64(nil), account.GroupIDs...)
	sort.Slice(groups, func(i, j int) bool { return groups[i] < groups[j] })
	extra := parseSmartRouterAccountExtra(account)
	laneID := strings.TrimSpace(extra.LaneID)
	if laneID == "" {
		laneID = fmt.Sprintf("account:%d", account.ID)
	}
	capabilityNames := make([]string, 0, len(extra.Capabilities))
	for capability, enabled := range extra.Capabilities {
		if enabled {
			capabilityNames = append(capabilityNames, string(capability))
		}
	}
	sort.Strings(capabilityNames)
	material := fmt.Sprintf("%d|%s|%s|%s|%s|%s|%v|%d|%d|%s|%s|%s|%t|%t|%t",
		account.ID, account.Name, account.Platform, account.Type, baseURL, mapping, groups,
		account.Priority, account.Concurrency, strings.Join(capabilityNames, ","), laneID,
		smartRouterSourceGroup(account), extra.EnabledSet, extra.Enabled, smartRouterAutoEnrollmentEligible(account))
	digest := sha256.Sum256([]byte(material))
	return fmt.Sprintf("%x", digest[:])
}

func (s *SmartRouterCalibrationService) runCalibration() {
	if s == nil || s.ledger == nil || s.gateway == nil || s.accountRepo == nil || s.cfg == nil {
		return
	}
	if !s.probeMu.TryLock() {
		logger.LegacyPrintf("service.smart_router_calibration", "calibration skipped because another probe cycle is active")
		return
	}
	defer s.probeMu.Unlock()
	budget := time.Duration(s.cfg.Gateway.SmartRouter.Calibration.TotalBudgetSeconds) * time.Second
	if budget <= 0 {
		budget = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	now := time.Now()
	scheduledFor := smartRouterScheduledFor(now, s.cfg.Gateway.SmartRouter.Calibration.Hour, s.cfg.Gateway.SmartRouter.Calibration.Minute)
	run, acquired, err := s.ledger.BeginCalibrationRun(ctx, scheduledFor)
	if err != nil {
		logger.LegacyPrintf("service.smart_router_calibration", "begin calibration failed: %v", err)
		return
	}
	if !acquired {
		return
	}

	success := true
	summary := "no probes required"
	defer func() {
		if err := s.ledger.FinishCalibrationRun(context.Background(), run.ID, success, summary); err != nil {
			logger.LegacyPrintf("service.smart_router_calibration", "finish calibration failed: %v", err)
		}
	}()

	accounts, err := s.accountRepo.ListActive(ctx)
	if err != nil {
		success = false
		summary = "list active accounts failed"
		logger.LegacyPrintf("service.smart_router_calibration", "%s: %v", summary, err)
		return
	}
	recoveryAccounts := accounts
	accounts = filterSmartRouterAccountsByModel(accounts)
	lanes, accountsByLane := s.ordinaryCalibrationLanes(accounts)
	imageLanes, imageAccounts := s.imageCalibrationLanes(accounts)
	compactLanes, compactAccounts := s.compactCalibrationLanes(accounts)
	lanes, accountsByLane = mergeSmartRouterCalibrationLanes(lanes, accountsByLane, compactLanes, compactAccounts)
	// Images use account-qualified lane IDs and a separate account map. A raw
	// custom text lane ID must never overwrite an image account with that ID.
	lanes = append(lanes, imageLanes...)
	evidenceRows, err := s.ledger.ListCapabilityEvidence(ctx)
	if err != nil {
		success = false
		summary = "load health evidence failed"
		logger.LegacyPrintf("service.smart_router_calibration", "%s: %v", summary, err)
		return
	}
	states, err := s.ledger.LoadStates(ctx)
	if err != nil {
		success = false
		summary = "load health states failed"
		logger.LegacyPrintf("service.smart_router_calibration", "%s: %v", summary, err)
		return
	}
	// Recovery must discover the exact production-owned image account even
	// when its model is outside the representative GPT calibration cohort.
	for laneID, account := range s.imageRecoveryAccountsByLane(recoveryAccounts, states) {
		imageAccounts[laneID] = account
	}
	probes := smartrouter.BuildCalibrationPlan(now, lanes, toCoreCapabilityEvidence(evidenceRows), smartrouter.CalibrationPolicy{
		Location:            smartRouterCalibrationLocation(),
		Hour:                s.cfg.Gateway.SmartRouter.Calibration.Hour,
		Minute:              s.cfg.Gateway.SmartRouter.Calibration.Minute,
		FreshEvidenceWindow: 24 * time.Hour,
	})
	probes = s.ensureCompactModelCalibrationProbes(probes, compactLanes, accountsByLane)
	probes = ensureSmartRouterModelRecoveryProbes(probes, states, accountsByLane, imageAccounts)
	if len(probes) == 0 {
		return
	}

	summary = fmt.Sprintf("probes=%d", len(probes))
	for _, probe := range probes {
		if err := ctx.Err(); err != nil {
			success = false
			summary = "calibration budget exhausted"
			return
		}
		account := accountsByLane[probe.LaneID]
		if probe.Capability == smartrouter.CapabilityImageGeneration || probe.Capability == smartrouter.CapabilityImageEdit {
			account = imageAccounts[probe.LaneID]
		}
		if account == nil {
			continue
		}
		result := s.runProbe(ctx, account, probe)
		if !result.Success {
			success = false
		}
		if err := s.ledger.RecordCalibrationResult(ctx, run.ID, result); err != nil {
			success = false
			logger.LegacyPrintf("service.smart_router_calibration", "record calibration result failed: %v", err)
		}
		if probe.Capability == smartrouter.CapabilityResponsesCompact {
			if updates := buildSmartRouterCompactProbeExtraUpdates(result, time.Now()); len(updates) > 0 {
				if err := s.accountRepo.UpdateExtra(ctx, account.ID, updates); err != nil {
					success = false
					logger.LegacyPrintf("service.smart_router_calibration", "persist compact probe result failed: %v", err)
				}
			}
		}
	}
}

func filterSmartRouterAccountsByModel(accounts []Account) []Account {
	filtered := make([]Account, 0, len(accounts))
	for index := range accounts {
		if smartRouterAccountHasChatGPTModel(&accounts[index]) || smartRouterAccountHasEmbeddingMapping(&accounts[index]) {
			filtered = append(filtered, accounts[index])
		}
	}
	return filtered
}

func (s *SmartRouterCalibrationService) imageCalibrationLanes(accounts []Account) ([]smartrouter.LaneSnapshot, map[string]*Account) {
	lanes := make([]smartrouter.LaneSnapshot, 0)
	accountsByLane := make(map[string]*Account)
	for index := range accounts {
		account := &accounts[index]
		if !account.IsOpenAI() || !account.SupportsOpenAIImageCapability(OpenAIImagesCapabilityBasic) || !smartRouterAccountHasImageMapping(account) {
			continue
		}
		if err := validateOpenAIImagesModelForAccount(account, smartRouterCalibrationModel); err != nil {
			continue
		}
		lane, ok := smartRouterLaneSnapshot(account, nil, false, 0, 0, false, smartrouter.CapabilityImageGeneration)
		if !ok || strings.TrimSpace(lane.LaneID) == "" {
			continue
		}
		if !parseSmartRouterAccountExtra(account).CapabilitiesSet {
			lane.Capabilities = map[smartrouter.Capability]bool{
				smartrouter.CapabilityImageGeneration: true,
				smartrouter.CapabilityImageEdit:       true,
			}
		} else {
			lane.Capabilities = map[smartrouter.Capability]bool{
				smartrouter.CapabilityImageGeneration: lane.Capabilities[smartrouter.CapabilityImageGeneration],
				smartrouter.CapabilityImageEdit:       lane.Capabilities[smartrouter.CapabilityImageEdit],
			}
		}
		lanes = append(lanes, lane)
		accountsByLane[lane.LaneID] = account
	}
	return lanes, accountsByLane
}

func (s *SmartRouterCalibrationService) imageRecoveryAccountsByLane(accounts []Account, states []SmartRouterHealthState) map[string]*Account {
	accountsByLane := make(map[string]*Account)
	if s == nil || s.gateway == nil {
		return accountsByLane
	}
	accountsByID := make(map[int64]*Account, len(accounts))
	for index := range accounts {
		accountsByID[accounts[index].ID] = &accounts[index]
	}
	for _, state := range states {
		if state.AccountID <= 0 || (state.Capability != smartrouter.CapabilityImageGeneration && state.Capability != smartrouter.CapabilityImageEdit) {
			continue
		}
		account := accountsByID[state.AccountID]
		if account == nil || !smartRouterAccountSupportsRecoveryModel(account, state.Capability, state.ModelFamily) {
			continue
		}
		lane, ok := s.gateway.smartRouterImageLane(account, state.Capability, state.ModelFamily)
		if !ok || lane.LaneID != smartRouterImageLaneID(state.AccountID, state.LaneID) {
			continue
		}
		accountsByLane[lane.LaneID] = account
	}
	return accountsByLane
}

func (s *SmartRouterCalibrationService) ordinaryCalibrationLanes(accounts []Account) ([]smartrouter.LaneSnapshot, map[string]*Account) {
	lanes := make([]smartrouter.LaneSnapshot, 0)
	accountsByLane := make(map[string]*Account)
	for index := range accounts {
		account := &accounts[index]
		if !account.IsOpenAI() {
			continue
		}
		lane, ok := smartRouterLaneSnapshot(account, nil, false, 0, 0, false, smartrouter.CapabilityResponses)
		if !ok || strings.TrimSpace(lane.LaneID) == "" {
			continue
		}
		capabilities := smartRouterCalibrationTextCapabilities(account)
		if len(capabilities) == 0 {
			continue
		}
		if lane.Capabilities == nil {
			lane.Capabilities = make(map[smartrouter.Capability]bool)
		}
		delete(lane.Capabilities, smartrouter.CapabilityImageGeneration)
		delete(lane.Capabilities, smartrouter.CapabilityImageEdit)
		for capability := range capabilities {
			lane.Capabilities[capability] = true
		}
		lanes = append(lanes, lane)
		accountsByLane[lane.LaneID] = account
	}
	return lanes, accountsByLane
}

func smartRouterCalibrationTextCapabilities(account *Account) map[smartrouter.Capability]bool {
	if account == nil {
		return nil
	}
	extra := parseSmartRouterAccountExtra(account)
	if extra.CapabilitiesSet {
		result := make(map[smartrouter.Capability]bool)
		for _, capability := range []smartrouter.Capability{smartrouter.CapabilityChat, smartrouter.CapabilityResponses, smartrouter.CapabilityEmbedding} {
			if extra.Capabilities[capability] {
				result[capability] = true
			}
		}
		return result
	}
	if smartRouterAccountHasImageMapping(account) {
		if smartRouterAccountHasEmbeddingMapping(account) && account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityEmbeddings) {
			return map[smartrouter.Capability]bool{smartrouter.CapabilityEmbedding: true}
		}
		return nil
	}
	if account.Type == AccountTypeOAuth || openai_compat.ShouldUseResponsesAPI(account.Extra) {
		capabilities := map[smartrouter.Capability]bool{smartrouter.CapabilityResponses: true}
		if account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityEmbeddings) && smartRouterAccountHasEmbeddingMapping(account) {
			capabilities[smartrouter.CapabilityEmbedding] = true
		}
		return capabilities
	}
	capabilities := map[smartrouter.Capability]bool{smartrouter.CapabilityChat: true}
	if account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityEmbeddings) && smartRouterAccountHasEmbeddingMapping(account) {
		capabilities[smartrouter.CapabilityEmbedding] = true
	}
	return capabilities
}

func smartRouterAccountHasImageMapping(account *Account) bool {
	if account == nil {
		return false
	}
	extra := parseSmartRouterAccountExtra(account)
	if extra.CapabilitiesSet {
		return extra.Capabilities[smartrouter.CapabilityImageGeneration] || extra.Capabilities[smartrouter.CapabilityImageEdit]
	}
	for pattern := range account.GetModelMapping() {
		lower := strings.ToLower(strings.TrimSpace(pattern))
		if strings.HasPrefix(lower, "gpt-image") || strings.HasPrefix(lower, "image-") {
			return true
		}
	}
	return false
}

func (s *SmartRouterCalibrationService) compactCalibrationLanes(accounts []Account) ([]smartrouter.LaneSnapshot, map[string]*Account) {
	lanes := make([]smartrouter.LaneSnapshot, 0)
	accountsByLane := make(map[string]*Account)
	for index := range accounts {
		account := &accounts[index]
		if !account.IsOpenAI() || !account.AllowsOpenAICompact() || len(smartRouterCalibrationTextCapabilities(account)) == 0 {
			continue
		}
		lane, ok := smartRouterLaneSnapshot(account, nil, false, 0, 0, false, smartrouter.CapabilityResponsesCompact)
		if !ok || strings.TrimSpace(lane.LaneID) == "" {
			continue
		}
		if lane.Capabilities == nil {
			lane.Capabilities = map[smartrouter.Capability]bool{}
		}
		delete(lane.Capabilities, smartrouter.CapabilityImageGeneration)
		delete(lane.Capabilities, smartrouter.CapabilityImageEdit)
		lane.Capabilities[smartrouter.CapabilityResponsesCompact] = true
		lanes = append(lanes, lane)
		accountsByLane[lane.LaneID] = account
	}
	return lanes, accountsByLane
}

func mergeSmartRouterCalibrationLanes(
	base []smartrouter.LaneSnapshot,
	accountsByLane map[string]*Account,
	additional []smartrouter.LaneSnapshot,
	additionalAccounts map[string]*Account,
) ([]smartrouter.LaneSnapshot, map[string]*Account) {
	indexByLane := make(map[string]int, len(base))
	for index := range base {
		indexByLane[base[index].LaneID] = index
	}
	for _, lane := range additional {
		if index, exists := indexByLane[lane.LaneID]; exists {
			if base[index].Capabilities == nil {
				base[index].Capabilities = map[smartrouter.Capability]bool{}
			}
			for capability, enabled := range lane.Capabilities {
				if enabled {
					base[index].Capabilities[capability] = true
				}
			}
			continue
		}
		indexByLane[lane.LaneID] = len(base)
		base = append(base, lane)
	}
	if accountsByLane == nil {
		accountsByLane = make(map[string]*Account)
	}
	for laneID, account := range additionalAccounts {
		accountsByLane[laneID] = account
	}
	return base, accountsByLane
}

func (s *SmartRouterCalibrationService) runProbe(ctx context.Context, account *Account, probe smartrouter.CalibrationProbe) SmartRouterCalibrationResult {
	if probe.Capability == smartrouter.CapabilityImageGeneration || probe.Capability == smartrouter.CapabilityImageEdit {
		probe.LaneID = smartRouterImageLaneID(account.ID, probe.LaneID)
	}
	model := strings.TrimSpace(probe.Model)
	if model == "" {
		model = s.calibrationModelForCapability(account, probe.Capability)
	}
	result := SmartRouterCalibrationResult{
		LaneID:      probe.LaneID,
		AccountID:   account.ID,
		SourceGroup: smartRouterSourceGroup(account),
		Capability:  probe.Capability,
		ModelFamily: model,
		Reason:      probe.Reason,
	}
	timeout := time.Duration(s.cfg.Gateway.SmartRouter.Calibration.ProbeTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var statusCode int
	var latencyMs int64
	var err error
	runner := s.probeGateway
	if runner == nil && s.gateway != nil {
		runner, _ = any(s.gateway).(smartRouterCalibrationProbeGateway)
	}
	if runner == nil {
		err = errors.New("smart router calibration probe gateway is unavailable")
	} else {
		switch probe.Capability {
		case smartrouter.CapabilityResponsesCompact:
			if strings.TrimSpace(probe.Model) == "" {
				model = s.compactCalibrationModel()
			}
			result.ModelFamily = model
			statusCode, latencyMs, err = runner.RunSmartRouterCompactCalibrationProbe(probeCtx, account, model)
		case smartrouter.CapabilityResponses:
			statusCode, latencyMs, err = runner.RunSmartRouterResponsesCalibrationProbe(probeCtx, account, model)
		case smartrouter.CapabilityChat:
			statusCode, latencyMs, err = runner.RunSmartRouterChatCalibrationProbe(probeCtx, account, model)
		case smartrouter.CapabilityEmbedding:
			statusCode, latencyMs, err = runner.RunSmartRouterEmbeddingCalibrationProbe(probeCtx, account, model)
		default:
			statusCode, latencyMs, err = runner.RunSmartRouterImageCalibrationProbeForModel(probeCtx, account, probe.Capability, model)
		}
	}
	result.StatusCode = statusCode
	result.LatencyMs = latencyMs
	result.Success = err == nil
	if err != nil {
		result.ErrorSummary = safeSmartRouterProbeError(err)
	}
	return result
}

func (s *SmartRouterCalibrationService) calibrationModelForCapability(account *Account, capability smartrouter.Capability) string {
	if capability == smartrouter.CapabilityImageGeneration || capability == smartrouter.CapabilityImageEdit {
		return smartRouterCalibrationModel
	}
	if capability == smartrouter.CapabilityResponsesCompact {
		return s.compactCalibrationModel()
	}
	if capability == smartrouter.CapabilityEmbedding {
		if model := smartRouterMappedModelForCapability(account, smartrouter.CapabilityEmbedding); model != "" {
			return model
		}
		return "text-embedding-3-small"
	}
	preferred := []string{"gpt-5.5", "gpt-5.4", "gpt-5.4-mini"}
	if account != nil {
		mapping := account.GetModelMapping()
		patterns := make([]string, 0, len(mapping))
		for pattern := range mapping {
			patterns = append(patterns, strings.TrimSpace(pattern))
		}
		sort.Strings(patterns)
		for _, candidate := range preferred {
			for _, pattern := range patterns {
				if smartRouterModelPatternMatches(pattern, candidate) {
					return candidate
				}
			}
		}
		for _, pattern := range patterns {
			lower := strings.ToLower(pattern)
			if strings.HasPrefix(lower, "gpt-") && !strings.HasPrefix(lower, "gpt-image") {
				return pattern
			}
		}
	}
	return smartRouterCalibrationTextModel
}

func smartRouterMappedModelForCapability(account *Account, capability smartrouter.Capability) string {
	if account == nil {
		return ""
	}
	patterns := make([]string, 0)
	for pattern := range account.GetModelMapping() {
		patterns = append(patterns, strings.TrimSpace(pattern))
	}
	if capability == smartrouter.CapabilityResponsesCompact {
		for pattern := range account.GetCompactModelMapping() {
			patterns = append(patterns, strings.TrimSpace(pattern))
		}
	}
	sort.Strings(patterns)
	for _, pattern := range patterns {
		lower := strings.ToLower(pattern)
		if pattern == "" || strings.Contains(pattern, "*") {
			continue
		}
		if capability == smartrouter.CapabilityEmbedding && !strings.Contains(lower, "embedding") {
			continue
		}
		return pattern
	}
	return ""
}

func (s *SmartRouterCalibrationService) compactCalibrationModel() string {
	if s != nil && s.cfg != nil {
		if model := strings.TrimSpace(s.cfg.Gateway.OpenAICompactModel); model != "" {
			return model
		}
	}
	return "gpt-5.4"
}

func (s *SmartRouterCalibrationService) ensureCompactModelCalibrationProbes(
	probes []smartrouter.CalibrationProbe,
	compactLanes []smartrouter.LaneSnapshot,
	accountsByLane map[string]*Account,
) []smartrouter.CalibrationProbe {
	if len(compactLanes) == 0 {
		return probes
	}
	seen := make(map[string]struct{}, len(probes))
	for _, probe := range probes {
		seen[smartRouterCalibrationProbeKey(probe)] = struct{}{}
	}
	for _, lane := range compactLanes {
		account := accountsByLane[lane.LaneID]
		if account == nil {
			continue
		}
		for _, model := range smartRouterCompactProbeModelsForAccount(account, s.compactCalibrationModel()) {
			probe := smartrouter.CalibrationProbe{
				LaneID:     lane.LaneID,
				Capability: smartrouter.CapabilityResponsesCompact,
				Model:      model,
				Reason:     "scheduled_model_compact_probe",
			}
			key := smartRouterCalibrationProbeKey(probe)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			probes = append(probes, probe)
		}
	}
	return probes
}

func smartRouterCalibrationProbeKey(probe smartrouter.CalibrationProbe) string {
	return strings.TrimSpace(probe.LaneID) + "|" + string(probe.Capability) + "|" + strings.ToLower(strings.TrimSpace(probe.Model))
}

// ensureSmartRouterModelRecoveryProbes keeps recovery model-specific. The
// normal daily plan intentionally uses a light representative probe for a
// healthy lane, but a lane/model that was temporarily cooled must be tested
// with that exact model before it can return to its configured priority.
func ensureSmartRouterModelRecoveryProbes(
	probes []smartrouter.CalibrationProbe,
	states []SmartRouterHealthState,
	accountsByLane map[string]*Account,
	imageAccountsByLane map[string]*Account,
) []smartrouter.CalibrationProbe {
	seen := make(map[string]struct{}, len(probes))
	for _, probe := range probes {
		seen[smartRouterCalibrationProbeKey(probe)] = struct{}{}
	}
	canonicalImageStates := make(map[smartrouter.HealthKey]struct{})
	for _, state := range states {
		if state.AccountID > 0 && (state.Capability == smartrouter.CapabilityImageGeneration || state.Capability == smartrouter.CapabilityImageEdit) &&
			strings.TrimSpace(state.LaneID) == smartRouterImageLaneID(state.AccountID, state.LaneID) {
			canonicalImageStates[smartrouter.NewHealthKey(state.LaneID, state.Capability, state.ModelFamily)] = struct{}{}
		}
	}
	for _, state := range states {
		if strings.TrimSpace(state.LaneID) == "" || strings.TrimSpace(state.ModelFamily) == "" {
			continue
		}
		// Older builds persisted broad family keys such as "gpt-5" and
		// "gpt-image". Keep them readable for audit history, but never replay
		// them as a real recovery request because they are not user models.
		if !isSmartRouterExactRecoveryModel(state.ModelFamily) {
			continue
		}
		laneID := state.LaneID
		account := accountsByLane[laneID]
		if state.Capability == smartrouter.CapabilityImageGeneration || state.Capability == smartrouter.CapabilityImageEdit {
			// Legacy image states used unqualified custom IDs. Only their
			// persisted account identity can safely attribute a recovery probe.
			if state.AccountID <= 0 {
				continue
			}
			laneID = smartRouterImageLaneID(state.AccountID, laneID)
			if laneID != strings.TrimSpace(state.LaneID) {
				if _, superseded := canonicalImageStates[smartrouter.NewHealthKey(laneID, state.Capability, state.ModelFamily)]; superseded {
					continue
				}
			}
			account = imageAccountsByLane[laneID]
			if account == nil || account.ID != state.AccountID {
				continue
			}
		}
		if account == nil || !smartRouterAccountSupportsRecoveryModel(account, state.Capability, state.ModelFamily) {
			continue
		}
		if state.Snapshot.RecoveryPriority <= 0 &&
			state.Snapshot.RecoveryStage != smartrouter.RecoveryCooling &&
			state.Snapshot.RecoveryStage != smartrouter.RecoveryProbeDue &&
			state.Snapshot.RecoveryStage != smartrouter.RecoveryModelUnavailable {
			continue
		}
		probe := smartrouter.CalibrationProbe{
			LaneID:     laneID,
			Capability: state.Capability,
			Model:      state.ModelFamily,
			Reason:     "model_recovery_due",
		}
		key := smartRouterCalibrationProbeKey(probe)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		probes = append(probes, probe)
	}
	return probes
}

func isSmartRouterExactRecoveryModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" || model == "gpt-5" || model == "gpt-image" {
		return false
	}
	return !strings.HasSuffix(model, "*")
}

func smartRouterAccountSupportsRecoveryModel(account *Account, capability smartrouter.Capability, model string) bool {
	if account == nil || !isSmartRouterExactRecoveryModel(model) {
		return false
	}
	if capability == smartrouter.CapabilityImageGeneration || capability == smartrouter.CapabilityImageEdit {
		extra := parseSmartRouterAccountExtra(account)
		if !smartRouterAccountEligibleForSmartRouter(account, capability, model, "") ||
			(extra.EnabledSet && !extra.Enabled) || (extra.CapabilitiesSet && !extra.Capabilities[capability]) {
			return false
		}
	}
	patterns := make([]string, 0)
	for pattern := range account.GetModelMapping() {
		patterns = append(patterns, pattern)
	}
	if capability == smartrouter.CapabilityResponsesCompact {
		for pattern := range account.GetCompactModelMapping() {
			patterns = append(patterns, pattern)
		}
	}
	if len(patterns) == 0 {
		return true
	}
	for _, pattern := range patterns {
		if smartRouterModelPatternMatches(pattern, model) {
			return true
		}
	}
	return false
}

func smartRouterCompactProbeModelsForAccount(account *Account, fallback string) []string {
	fallback = strings.ToLower(strings.TrimSpace(fallback))
	defaults := []string{"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-5.5", "gpt-5.4"}
	patterns := smartRouterCompactModelPatterns(account)
	seen := make(map[string]struct{}, len(defaults)+len(patterns)+1)
	models := make([]string, 0, len(defaults)+1)
	add := func(model string) {
		model = strings.ToLower(strings.TrimSpace(model))
		if model == "" || isOpenAIImageModelName(model) || !isChatGPTModelIdentifier(model) {
			return
		}
		if _, ok := seen[model]; ok {
			return
		}
		seen[model] = struct{}{}
		models = append(models, model)
	}
	if len(patterns) == 0 {
		for _, model := range defaults {
			add(model)
		}
		add(fallback)
		return models
	}
	for _, model := range defaults {
		for _, pattern := range patterns {
			if smartRouterModelPatternMatches(pattern, model) {
				add(model)
				break
			}
		}
	}
	sort.Strings(patterns)
	for _, pattern := range patterns {
		if strings.Contains(pattern, "*") {
			continue
		}
		add(pattern)
	}
	if len(models) == 0 {
		add(fallback)
	}
	return models
}

func smartRouterCompactModelPatterns(account *Account) []string {
	if account == nil {
		return nil
	}
	seen := map[string]struct{}{}
	patterns := make([]string, 0)
	add := func(pattern string) {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == "" || isOpenAIImageModelName(pattern) {
			return
		}
		if _, ok := seen[pattern]; ok {
			return
		}
		seen[pattern] = struct{}{}
		patterns = append(patterns, pattern)
	}
	for pattern := range account.GetModelMapping() {
		add(pattern)
	}
	for pattern := range account.GetCompactModelMapping() {
		add(pattern)
	}
	return patterns
}

// RunSmartRouterImageCalibrationProbe retains the default image-model probe for
// callers that do not have a model-scoped calibration plan.
func (s *OpenAIGatewayService) RunSmartRouterImageCalibrationProbe(ctx context.Context, account *Account, capability smartrouter.Capability) (int, int64, error) {
	return s.RunSmartRouterImageCalibrationProbeForModel(ctx, account, capability, smartRouterCalibrationModel)
}

// RunSmartRouterImageCalibrationProbeForModel directly tests the planned model
// on one account, without re-entering account selection or consuming user quota.
// The parsed request also carries this model into the health report.
func (s *OpenAIGatewayService) RunSmartRouterImageCalibrationProbeForModel(ctx context.Context, account *Account, capability smartrouter.Capability, model string) (int, int64, error) {
	if s == nil || account == nil {
		return 0, 0, errors.New("smart router image calibration account is required")
	}
	body, contentType, endpoint, err := smartRouterCalibrationRequestForModel(account.ID, capability, model)
	if err != nil {
		return 0, 0, err
	}
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	req := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", contentType)
	ginCtx.Request = req
	parsed, err := s.ParseOpenAIImagesRequest(ginCtx, body)
	if err != nil {
		return 0, 0, err
	}

	startedAt := time.Now()
	forwardResult, forwardErr := s.ForwardImages(ctx, ginCtx, account, body, parsed, "")
	latencyMs := time.Since(startedAt).Milliseconds()
	statusCode := smartRouterProbeStatusCode(forwardErr)
	if forwardErr == nil && forwardResult != nil && forwardResult.ImageCount > 0 {
		statusCode = http.StatusOK
	}
	if forwardErr == nil && (forwardResult == nil || forwardResult.ImageCount == 0) {
		forwardErr = errors.New("image calibration returned no image")
		statusCode = http.StatusBadGateway
	}
	s.ReportSmartRouterImageCalibrationResult(account, parsed, forwardResult, forwardErr, latencyMs)
	return statusCode, latencyMs, forwardErr
}

// RunSmartRouterResponsesCalibrationProbe performs a minimal, non-streaming
// Responses request directly against one account. It never re-enters account
// selection and does not expose the probe to a downstream user.
func (s *OpenAIGatewayService) RunSmartRouterResponsesCalibrationProbe(ctx context.Context, account *Account, model string) (int, int64, error) {
	if s == nil || account == nil {
		return 0, 0, errors.New("smart router responses calibration account is required")
	}
	body, err := json.Marshal(map[string]any{
		"model":             strings.TrimSpace(model),
		"input":             "Reply with OK.",
		"max_output_tokens": 1,
		"stream":            false,
	})
	if err != nil {
		return 0, 0, err
	}
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	ginCtx.Request.Header.Set("Content-Type", "application/json")
	startedAt := time.Now()
	forwardResult, forwardErr := s.Forward(ctx, ginCtx, account, body)
	latencyMs := time.Since(startedAt).Milliseconds()
	statusCode := smartRouterProbeStatusCode(forwardErr)
	if forwardErr == nil && (forwardResult == nil || recorder.Code >= http.StatusBadRequest) {
		forwardErr = errors.New("responses calibration returned no valid response")
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
	}
	if forwardErr == nil {
		statusCode = http.StatusOK
	}
	s.ReportSmartRouterTextCalibrationResult(account, smartrouter.CapabilityResponses, model, forwardResult, forwardErr, latencyMs)
	return statusCode, latencyMs, forwardErr
}

// RunSmartRouterChatCalibrationProbe performs a minimal Chat Completions
// request directly against one account.
func (s *OpenAIGatewayService) RunSmartRouterChatCalibrationProbe(ctx context.Context, account *Account, model string) (int, int64, error) {
	if s == nil || account == nil {
		return 0, 0, errors.New("smart router chat calibration account is required")
	}
	body, err := json.Marshal(map[string]any{
		"model":      strings.TrimSpace(model),
		"messages":   []map[string]string{{"role": "user", "content": "Reply with OK."}},
		"max_tokens": 1,
		"stream":     false,
	})
	if err != nil {
		return 0, 0, err
	}
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(ctx)
	ginCtx.Request.Header.Set("Content-Type", "application/json")
	startedAt := time.Now()
	forwardResult, forwardErr := s.ForwardAsChatCompletions(ctx, ginCtx, account, body, "", model)
	latencyMs := time.Since(startedAt).Milliseconds()
	statusCode := smartRouterProbeStatusCode(forwardErr)
	if forwardErr == nil && (forwardResult == nil || recorder.Code >= http.StatusBadRequest) {
		forwardErr = errors.New("chat calibration returned no valid response")
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
	}
	if forwardErr == nil {
		statusCode = http.StatusOK
	}
	s.ReportSmartRouterTextCalibrationResult(account, smartrouter.CapabilityChat, model, forwardResult, forwardErr, latencyMs)
	return statusCode, latencyMs, forwardErr
}

// RunSmartRouterEmbeddingCalibrationProbe performs a minimal embeddings
// request directly against one account. It is separate from text probes so
// embedding health cannot be confused with chat or Responses health.
func (s *OpenAIGatewayService) RunSmartRouterEmbeddingCalibrationProbe(ctx context.Context, account *Account, model string) (int, int64, error) {
	if s == nil || account == nil {
		return 0, 0, errors.New("smart router embedding calibration account is required")
	}
	body, err := json.Marshal(map[string]any{
		"model": strings.TrimSpace(model),
		"input": "smart-router-health-probe",
	})
	if err != nil {
		return 0, 0, err
	}
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewReader(body)).WithContext(ctx)
	ginCtx.Request.Header.Set("Content-Type", "application/json")
	startedAt := time.Now()
	forwardResult, forwardErr := s.ForwardEmbeddings(ctx, ginCtx, account, body, "")
	latencyMs := time.Since(startedAt).Milliseconds()
	statusCode := smartRouterProbeStatusCode(forwardErr)
	if forwardErr == nil && (forwardResult == nil || recorder.Code >= http.StatusBadRequest) {
		forwardErr = errors.New("embedding calibration returned no valid response")
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
	}
	if forwardErr == nil {
		statusCode = http.StatusOK
	}
	s.ReportSmartRouterEmbeddingCalibrationResult(account, model, forwardResult, forwardErr, latencyMs)
	return statusCode, latencyMs, forwardErr
}

// RunSmartRouterCompactCalibrationProbe directly tests one account's compact
// endpoint. It validates that the response contains a compaction output item,
// not merely a successful HTTP status or usage object.
func (s *OpenAIGatewayService) RunSmartRouterCompactCalibrationProbe(ctx context.Context, account *Account, model string) (int, int64, error) {
	if s == nil || account == nil {
		return 0, 0, errors.New("smart router compact calibration account is required")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = "gpt-5.4"
	}
	body, err := json.Marshal(createOpenAICompactProbePayload(model, account.Type == AccountTypeOAuth))
	if err != nil {
		return 0, 0, err
	}
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	ginCtx.Request = req
	// The probe payload is native remote compaction v2 (streaming /responses
	// with a compaction_trigger), not the legacy unary /responses/compact API.
	MarkOpenAINativeCompactionV2(ginCtx)
	// Calibration is an internal HTTP probe. Do not inherit the account's
	// Responses WebSocket setting, or a WS-only account can turn a native v2
	// health check into a false 404/1011 failure.
	SetOpenAIClientTransport(ginCtx, OpenAIClientTransportHTTP)

	startedAt := time.Now()
	forwardResult, forwardErr := s.Forward(ctx, ginCtx, account, body)
	latencyMs := time.Since(startedAt).Milliseconds()
	statusCode := smartRouterProbeStatusCode(forwardErr)
	if forwardErr == nil && !openAICompactProbeFoundCompactionItem(recorder.Body.Bytes()) {
		forwardErr = errors.New("compact calibration returned no compaction output item")
		statusCode = http.StatusBadGateway
	}
	if forwardErr == nil {
		statusCode = http.StatusOK
	}
	s.ReportSmartRouterCompactCalibrationResult(account, model, forwardResult, forwardErr, latencyMs)
	return statusCode, latencyMs, forwardErr
}

func buildSmartRouterCompactProbeExtraUpdates(result SmartRouterCalibrationResult, now time.Time) map[string]any {
	updates := map[string]any{
		"openai_compact_checked_at":  now.Format(time.RFC3339),
		"openai_compact_last_status": nil,
	}
	if result.StatusCode > 0 {
		updates["openai_compact_last_status"] = result.StatusCode
	}
	if result.Success {
		updates["openai_compact_last_error"] = ""
		return updates
	}
	errorSummary := truncateString(sanitizeUpstreamErrorMessage(result.ErrorSummary), 2048)
	updates["openai_compact_last_error"] = errorSummary
	return updates
}

func smartRouterCalibrationRequest(capability smartrouter.Capability) ([]byte, string, string, error) {
	return smartRouterCalibrationRequestForModel(0, capability, smartRouterCalibrationModel)
}

func smartRouterCalibrationRequestForModel(accountID int64, capability smartrouter.Capability, model string) ([]byte, string, string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = smartRouterCalibrationModel
	}
	if capability == smartrouter.CapabilityImageGeneration {
		body, err := json.Marshal(map[string]any{
			"model":  model,
			"prompt": "A single small red circle on a plain white background. No text.",
			"n":      1,
		})
		return body, "application/json", openAIImagesGenerationsEndpoint, err
	}
	if capability != smartrouter.CapabilityImageEdit {
		return nil, "", "", fmt.Errorf("unsupported smart router calibration capability: %s", capability)
	}
	if accountID == 40 {
		// The RenderBridge edit facade consumes the JSON produced by the Responses bridge.
		body, err := json.Marshal(map[string]any{
			"model": model, "prompt": smartRouterEditPrompt, "n": 1, "response_format": "b64_json",
			"images": []map[string]string{{"image_url": "data:image/png;base64," + smartRouterEditPNG}},
		})
		return body, "application/json", openAIImagesEditsEndpoint, err
	}
	fixture, err := base64.StdEncoding.DecodeString(smartRouterEditPNG)
	if err != nil {
		return nil, "", "", err
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("model", model); err != nil {
		return nil, "", "", err
	}
	if err := writer.WriteField("prompt", smartRouterEditPrompt); err != nil {
		return nil, "", "", err
	}
	if err := writer.WriteField("n", "1"); err != nil {
		return nil, "", "", err
	}
	part, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": []string{`form-data; name="image"; filename="smart-router-probe.png"`},
		"Content-Type":        []string{"image/png"},
	})
	if err != nil {
		return nil, "", "", err
	}
	if _, err := part.Write(fixture); err != nil {
		return nil, "", "", err
	}
	if err := writer.Close(); err != nil {
		return nil, "", "", err
	}
	return body.Bytes(), writer.FormDataContentType(), openAIImagesEditsEndpoint, nil
}

func smartRouterProbeStatusCode(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var imageErr *OpenAIImagesUpstreamError
	if errors.As(err, &imageErr) && imageErr != nil {
		return imageErr.StatusCode
	}
	var failoverErr *UpstreamFailoverError
	if errors.As(err, &failoverErr) && failoverErr != nil {
		return failoverErr.StatusCode
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	return 0
}

func safeSmartRouterProbeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return string(smartrouter.FailureCancelled)
	}
	if errors.Is(err, context.DeadlineExceeded) || smartRouterIsNetTimeout(err) {
		return string(smartrouter.FailureTimeout)
	}
	return smartRouterSafeErrorSummary(smartRouterProbeStatusCode(err), "")
}

func smartRouterCalibrationLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("Asia/Shanghai", 8*60*60)
	}
	return loc
}

func smartRouterScheduledFor(now time.Time, hour, minute int) time.Time {
	loc := smartRouterCalibrationLocation()
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc).UTC()
}

func toCoreCapabilityEvidence(rows []SmartRouterCapabilityEvidence) []smartrouter.CapabilityEvidence {
	evidence := make([]smartrouter.CapabilityEvidence, 0, len(rows))
	for _, row := range rows {
		modesDiverged := row.GenerationLastFailure.After(row.GenerationLastSuccess) != row.EditLastFailure.After(row.EditLastSuccess)
		evidence = append(evidence, smartrouter.CapabilityEvidence{
			LaneID:                     row.LaneID,
			ChatKnown:                  row.ChatKnown,
			ChatLastSuccess:            row.ChatLastSuccess,
			ChatLastFailure:            row.ChatLastFailure,
			ChatRecoveryPriority:       row.ChatRecoveryPriority,
			ResponsesKnown:             row.ResponsesKnown,
			ResponsesLastSuccess:       row.ResponsesLastSuccess,
			ResponsesLastFailure:       row.ResponsesLastFailure,
			ResponsesRecoveryPriority:  row.ResponsesRecoveryPriority,
			GenerationKnown:            row.GenerationKnown,
			EditKnown:                  row.EditKnown,
			GenerationLastSuccess:      row.GenerationLastSuccess,
			GenerationLastFailure:      row.GenerationLastFailure,
			GenerationRecoveryPriority: row.GenerationRecoveryPriority,
			EditLastSuccess:            row.EditLastSuccess,
			EditLastFailure:            row.EditLastFailure,
			EditRecoveryPriority:       row.EditRecoveryPriority,
			CompactKnown:               row.CompactKnown,
			CompactLastSuccess:         row.CompactLastSuccess,
			CompactLastFailure:         row.CompactLastFailure,
			CompactRecoveryPriority:    row.CompactRecoveryPriority,
			EmbeddingKnown:             row.EmbeddingKnown,
			EmbeddingLastSuccess:       row.EmbeddingLastSuccess,
			EmbeddingLastFailure:       row.EmbeddingLastFailure,
			EmbeddingRecoveryPriority:  row.EmbeddingRecoveryPriority,
			ModesDiverged:              modesDiverged,
		})
	}
	return evidence
}
