package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type responsesFirstOutputBudgetUpstream struct {
	service.HTTPUpstream
	accounts      []int64
	produceOutput bool
	partialEvent  bool
	fallbackWait  time.Duration
}

func (u *responsesFirstOutputBudgetUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.accounts = append(u.accounts, accountID)
	if len(u.accounts) == 1 {
		time.Sleep(450 * time.Millisecond)
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"upstream unavailable"}}`))}, nil
	}
	start := time.Now()
	if u.partialEvent {
		reader, writer := io.Pipe()
		go func() {
			defer writer.Close()
			if _, err := io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"incomplete\"}\n"); err != nil {
				return
			}
			select {
			case <-req.Context().Done():
				u.fallbackWait = time.Since(start)
				_ = writer.CloseWithError(req.Context().Err())
			case <-time.After(3 * time.Second):
			}
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader}, nil
	}
	if !u.produceOutput {
		select {
		case <-req.Context().Done():
			u.fallbackWait = time.Since(start)
			return nil, req.Context().Err()
		case <-time.After(3 * time.Second):
			return nil, fmt.Errorf("fallback waited without a first-output deadline")
		}
	}
	reader, writer := io.Pipe()
	go func() {
		defer writer.Close()
		if _, err := io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered\"}\n\n"); err != nil {
			return
		}
		select {
		case <-req.Context().Done():
			_ = writer.CloseWithError(req.Context().Err())
		case <-time.After(750 * time.Millisecond):
			_, _ = io.WriteString(writer, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_recovered\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
		}
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader}, nil
}

func TestOpenAIResponsesFirstOutputBudgetAcrossAccounts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name          string
		passthrough   bool
		produceOutput bool
		partialEvent  bool
		useModelAlias bool
	}{
		{name: "native fallback inherits remaining time"},
		{name: "passthrough fallback inherits remaining time", passthrough: true},
		{name: "passthrough incomplete event does not disarm deadline", passthrough: true, partialEvent: true},
		{name: "account-mapped GPT alias inherits remaining time", useModelAlias: true},
		{name: "native success continues after deadline", produceOutput: true},
		{name: "passthrough success continues after deadline", passthrough: true, produceOutput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groupID := int64(7100)
			accounts := []service.Account{
				{ID: 7101, Name: "first", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true, Priority: 1, Credentials: map[string]any{"api_key": "test-first"}},
				{ID: 7102, Name: "fallback", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true, Priority: 2, Credentials: map[string]any{"api_key": "test-fallback"},
					Extra: map[string]any{"openai_passthrough": tc.passthrough}},
			}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Gateway.MaxAccountSwitches = 1
			cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 1
			cfg.Default.RateMultiplier = 1
			model := "gpt-5.2"
			if tc.useModelAlias {
				model = "team-chat"
				for i := range accounts {
					accounts[i].Credentials["model_mapping"] = map[string]any{model: "gpt-5.2"}
				}
			}
			upstream := &responsesFirstOutputBudgetUpstream{produceOutput: tc.produceOutput, partialEvent: tc.partialEvent}
			repo := &openAIWSFailoverHandlerAccountRepoStub{accounts: accounts}
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
				service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"hello","stream":true}`, model)))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 7100})
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
				ID: 7100, GroupID: &groupID, User: &service.User{ID: 7100, Status: service.StatusActive},
				Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
			})

			h.Responses(c)

			require.Equal(t, []int64{7101, 7102}, upstream.accounts)
			if tc.produceOutput {
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Contains(t, recorder.Body.String(), "recovered")
				require.Contains(t, recorder.Body.String(), "response.completed")
				return
			}
			require.Equal(t, http.StatusGatewayTimeout, recorder.Code, recorder.Body.String())
			require.Contains(t, recorder.Body.String(), "first_output_timeout")
			require.NotContains(t, recorder.Body.String(), `"delta":"incomplete"`)
			require.Positive(t, upstream.fallbackWait)
			require.Less(t, upstream.fallbackWait, 850*time.Millisecond)
			if events, ok := c.Get(service.OpsUpstreamErrorsKey); ok {
				for _, event := range events.([]*service.OpsUpstreamErrorEvent) {
					require.NotEqual(t, int64(7102), event.AccountID)
				}
			}
		})
	}
}

func TestOpenAIForwardMayFailoverOnlyAfterNonSemanticWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	before := service.OpenAICompactKeepaliveAdjustedWrittenSize(c)

	_, err := fmt.Fprint(c.Writer, ":\n\n")
	require.NoError(t, err)
	c.Writer.Flush()

	require.True(t, openAIForwardMayFailover(c, before, &service.UpstreamFailoverError{
		SafeToFailoverAfterWrite: true,
	}))
	require.False(t, openAIForwardMayFailover(c, before, &service.UpstreamFailoverError{}))
}

func TestOpenAIFirstOutputFailoverStopsAfterOneAccountSwitch(t *testing.T) {
	failoverErr := &service.UpstreamFailoverError{SafeToFailoverAfterWrite: true}
	count := 0

	require.False(t, openAIFirstOutputFailoverExhausted(failoverErr, &count))
	require.Equal(t, 1, count)
	require.True(t, openAIFirstOutputFailoverExhausted(failoverErr, &count))
	require.Equal(t, 1, count)
}

func TestOpenAIRequestAllowsFailoverReplayStopsCanceledClient(t *testing.T) {
	require.False(t, openAIRequestAllowsFailoverReplay(nil))

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	requestCtx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil).WithContext(requestCtx)

	require.True(t, openAIRequestAllowsFailoverReplay(c))
	cancel()
	require.False(t, openAIRequestAllowsFailoverReplay(c))
}
