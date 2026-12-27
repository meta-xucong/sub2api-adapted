//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/stretchr/testify/require"
)

const recoveryAstra = "gpt-6.3-astra"

type modelResumeTestRepo struct {
	AccountRepository
	a       Account
	marker  string
	tried   string
	resumed int
}

func (r *modelResumeTestRepo) GetByID(_ context.Context, _ int64) (*Account, error) {
	a := r.a
	return &a, nil
}
func (r *modelResumeTestRepo) SetError(ctx context.Context, _ int64, _ string) error {
	if r.a.Schedulable {
		r.marker = AutoResumeModel(ctx)
	}
	r.a.Schedulable = false
	r.a.Status = StatusError
	return nil
}
func (r *modelResumeTestRepo) ResumeTestedAccount(_ context.Context, id int64, model string, rev time.Time) (bool, error) {
	r.tried = model
	if r.a.ID != id || r.marker != model || r.a.Schedulable || !r.a.UpdatedAt.Equal(rev) {
		return false, nil
	}
	r.a.Schedulable = true
	r.marker = ""
	r.resumed++
	return true, nil
}
func (r *modelResumeTestRepo) PendingAccountModelTests(ctx context.Context) ([]PendingAccountModelTest, error) {
	if r.marker == "" {
		return nil, nil
	}
	return []PendingAccountModelTest{{AccountID: r.a.ID, Model: r.marker, Revision: r.a.UpdatedAt}}, nil
}
func newRecoveryRepo() *modelResumeTestRepo {
	return &modelResumeTestRepo{a: Account{ID: 24, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, UpdatedAt: time.Now(), Concurrency: 1,
		Credentials: map[string]any{"base_url": "https://compat-upstream.example/v1", "api_key": "test-placeholder", "model_mapping": map[string]any{recoveryAstra: recoveryAstra, "gpt-6-sol": "gpt-6-sol"}},
		Extra:       map[string]any{openai_compat.ExtraKeyResponsesSupported: true}}, marker: recoveryAstra}
}

const recoveryText = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"
const recoveryDone = "data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-6.3-astra\",\"status\":\"completed\"}}\n\n"

func recoveryClient(repo *modelResumeTestRepo, body string) (*AccountTestService, *queuedHTTPUpstream) {
	resp := newJSONResponse(200, "")
	resp.Body = io.NopCloser(strings.NewReader(body))
	httpMock := &queuedHTTPUpstream{responses: []*http.Response{resp}}
	return &AccountTestService{accountRepo: repo, httpUpstream: httpMock, cfg: &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}}}, httpMock
}
func TestModelRecoveryProbe(t *testing.T) {
	for _, item := range []struct {
		name, model, body string
		want              int
	}{
		{"valid", recoveryAstra, recoveryText + recoveryDone, 1},
		{"quotaInside200", recoveryAstra, recoveryText + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"codex_usage_limit_exceeded\",\"message\":\"limit\"}}}\n\n", 0},
		{"wrongPlan", "gpt-6-sol", recoveryText + strings.ReplaceAll(recoveryDone, recoveryAstra, "gpt-6-sol"), 0},
		{"silentFallback", recoveryAstra, recoveryText + strings.ReplaceAll(recoveryDone, recoveryAstra, "gpt-6-sol"), 0},
		{"blank", recoveryAstra, recoveryDone, 0},
		{"partialText", recoveryAstra, recoveryText, 0},
		{"incomplete", recoveryAstra, recoveryText + strings.Replace(recoveryDone, ":\"completed\"", ":\"incomplete\"", 1), 0},
		{"manualOff", recoveryAstra, recoveryText + recoveryDone, 0},
		{"manualDuringProbe", recoveryAstra, recoveryText + recoveryDone, 0},
		{"staleRevision", recoveryAstra, recoveryText + recoveryDone, 0},
	} {
		t.Run(item.name, func(t *testing.T) {
			repo := newRecoveryRepo()
			if item.name == "manualOff" {
				repo.marker = ""
			}
			client, mock := recoveryClient(repo, item.body)
			var proof AccountModelProbe
			ctx := context.Background()
			result, err := client.RunTestBackground(ctx, repo.a.ID, item.model, AccountTestOptions{Recovery: &proof})
			require.NoError(t, err)
			require.Len(t, mock.requests, 1)
			if item.name == "manualDuringProbe" {
				repo.marker = ""
			}
			if item.name == "staleRevision" {
				repo.a.UpdatedAt = time.Now().Add(time.Hour)
			}
			if result.Status == "success" {
				svc := &RateLimitService{accountRepo: repo}
				_, err = svc.RecoverAccountAfterSuccessfulTest(ctx, repo.a.ID, &proof)
				require.NoError(t, err)
			}
			require.Equal(t, item.want, repo.resumed)
			require.Equal(t, item.want == 1, repo.a.Schedulable)
		})
	}
}

func TestModelRecoveryScheduled(t *testing.T) {
	repo := newRecoveryRepo()
	client, mock := recoveryClient(repo, recoveryText+recoveryDone)
	runner := ScheduledTestRunnerService{accountTestSvc: client, rateLimitSvc: &RateLimitService{accountRepo: repo}}
	runner.runPendingModelTests()
	runner.runPendingModelTests()
	require.Len(t, mock.requests, 1)
	require.Equal(t, recoveryAstra, repo.tried)
	require.Equal(t, 1, repo.resumed)
}

func TestModelRecoveryAuthFailure(t *testing.T) {
	repo := newRecoveryRepo()
	repo.a.Schedulable = true
	repo.marker = ""
	gw := OpenAIGatewayService{rateLimitService: &RateLimitService{accountRepo: repo}}
	require.True(t, gw.handleOpenAIAccountUpstreamError(context.Background(), &repo.a, http.StatusUnauthorized, http.Header{}, []byte(`{"error":{"message":"Bad credentials"}}`), recoveryAstra))
	require.Equal(t, recoveryAstra, repo.marker)
	for _, model := range []string{"", "gpt-image-2.5", "grok-imagine-video", "gpt-6-audio", "gpt-6.3-made-up"} {
		require.Empty(t, AutoResumeModel(withAuthFailureModel(context.Background(), &repo.a, model)))
	}
}
