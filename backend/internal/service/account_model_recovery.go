package service

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Only authenticated, mapped text routes can be retested automatically.
// In particular a model name supplied by a passthrough client must not initiate media work.
type autoResumeKey struct{}

func withAuthFailureModel(ctx context.Context, a *Account, model string) context.Context {
	model = strings.TrimSpace(model)
	if a == nil || a.Type != AccountTypeAPIKey || (a.Platform != PlatformOpenAI && a.Platform != PlatformAnthropic) || !recoveryTextModel(model) {
		return ctx
	}
	// The gateway has already applied the account's model mapping.
	if !hasRecoveryTarget(a, model) {
		return ctx
	}
	return context.WithValue(ctx, autoResumeKey{}, model)
}

func hasRecoveryTarget(a *Account, model string) bool {
	for _, target := range a.GetModelMapping() {
		if target == model {
			return true
		}
	}
	return a.IsModelSupported(model) && (isSmartRouterGPTTextModel(model) || strings.HasPrefix(model, "claude-"))
}

func recoveryTextModel(model string) bool {
	if model == "" || len(model) > 160 || strings.ContainsAny(model, " \r\n\t*") {
		return false
	}
	for _, s := range strings.FieldsFunc(strings.ToLower(model), func(r rune) bool { return strings.ContainsRune("-_/.:", r) }) {
		switch s {
		case "image", "images", "imagine", "video", "audio", "tts", "realtime", "transcribe", "embedding", "moderation", "visiongen":
			return false
		}
	}
	return true
}

func AutoResumeModel(ctx context.Context) string {
	model, _ := ctx.Value(autoResumeKey{}).(string)
	return model
}

type PendingAccountModelTest struct {
	AccountID int64
	Model     string
	Revision  time.Time
}

func (t PendingAccountModelTest) matches(a *Account, model string) bool {
	return a.ID == t.AccountID && !a.Schedulable && !a.IsSyntheticUITest() &&
		a.Type == AccountTypeAPIKey && (a.Platform == PlatformOpenAI || a.Platform == PlatformAnthropic) &&
		a.UpdatedAt.Equal(t.Revision) && a.GetMappedModel(model) == t.Model &&
		recoveryTextModel(t.Model) && hasRecoveryTarget(a, t.Model)
}

type modelRecoveryRepository interface {
	PendingAccountModelTests(context.Context) ([]PendingAccountModelTest, error)
	ResumeTestedAccount(context.Context, int64, string, time.Time) (bool, error)
}

// Bound to one probe and its pre-request account revision. Never derived from client JSON.
type AccountModelProbe struct {
	paused                  bool
	revision                time.Time
	model                   string
	text, terminal, invalid bool
}

const modelProbeKey = "sub2api.accountModelProbe"

func pausedProbe(c *gin.Context) *AccountModelProbe {
	v, _ := c.Get(modelProbeKey)
	p, _ := v.(*AccountModelProbe)
	return p
}

func (p *AccountModelProbe) checkModel(value any) {
	if model, _ := value.(string); model != "" && model != p.model {
		p.invalid = true
	}
}

func (p *AccountModelProbe) passed() bool {
	return p.paused && !p.revision.IsZero() && p.model != "" && p.text && p.terminal && !p.invalid
}

func (s *RateLimitService) resumeModelProbe(ctx context.Context, id int64, p *AccountModelProbe) (*SuccessfulTestRecoveryResult, error) {
	result := &SuccessfulTestRecoveryResult{}
	repo, ok := s.accountRepo.(modelRecoveryRepository)
	if !ok || !p.passed() {
		return result, nil
	}
	resumed, err := repo.ResumeTestedAccount(ctx, id, p.model, p.revision)
	if resumed {
		result.ClearedError = true
		s.ResetOpenAI403Counter(ctx, id)
		s.notifyAccountSchedulingBlockCleared(id)
		slog.Info("account_resumed_after_model_test", "account_id", id, "model", p.model)
	}
	return result, err
}

// Existing plans keep their schedules. Once per day cover only fault models
// without a matching plan, including routes with no generic connectivity plan.
func (s *ScheduledTestRunnerService) runPendingModelTests() {
	if s.rateLimitSvc == nil || s.accountTestSvc == nil {
		return
	}
	repo, ok := s.rateLimitSvc.accountRepo.(modelRecoveryRepository)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	tests, err := repo.PendingAccountModelTests(ctx)
	if err != nil {
		slog.Warn("model_recovery_list_failed", "error", err)
		return
	}
	for _, target := range tests {
		if ctx.Err() != nil {
			return
		}
		probeCtx, stop := context.WithTimeout(ctx, time.Minute)
		var proof AccountModelProbe
		result, err := s.accountTestSvc.RunTestBackground(probeCtx, target.AccountID, target.Model, AccountTestOptions{Recovery: &proof, pending: &target})
		stop()
		if err != nil || result.Status != "success" || !proof.passed() {
			slog.Warn("model_recovery_not_confirmed", "account_id", target.AccountID, "model", target.Model)
			continue
		}
		if _, err := s.rateLimitSvc.resumeModelProbe(ctx, target.AccountID, &proof); err != nil {
			slog.Warn("model_recovery_write_failed", "account_id", target.AccountID, "error", err)
		}
	}
}
