//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type isolatedImageSlots struct {
	grokMediaSlotsCache
	waitCalls int
}

type isolatedImageUpstream struct {
	service.HTTPUpstream
	forward func(*http.Request, int64) (*http.Response, error)
}

func (u isolatedImageUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	return u.forward(req, id)
}

func (s *isolatedImageSlots) AcquireAccountSlot(_ context.Context, id int64, max int, token string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	active := 0
	for _, held := range s.accounts {
		if held == id {
			active++
		}
	}
	if max > 0 && active >= max {
		return false, nil
	}
	s.accounts[token] = id
	s.acquired++
	return true, nil
}

func (s *isolatedImageSlots) IncrementAccountWaitCount(context.Context, int64, int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waitCalls++
	return false, nil
}

func TestImageNoQueueScope(t *testing.T) {
	cfg := &config.Config{}
	h := &OpenAIGatewayHandler{cfg: cfg}
	main, extra, other := int64(220), int64(16), int64(47)
	generation := &service.OpenAIImagesRequest{Endpoint: "/v1/images/generations"}
	edit := &service.OpenAIImagesRequest{Endpoint: "/v1/images/edits"}
	require.False(t, h.imageNoQueueEnabled(&main, "gpt-image-2", generation))
	cfg.Gateway.ImageNoQueueGroupID = main
	cfg.Gateway.ImageNoQueueAdditionalGroupIDs = []int64{extra}
	cfg.Gateway.ImageNoQueueBridgeAccountID = 40
	require.True(t, h.imageNoQueueEnabled(&main, "gpt-image-2", generation))
	require.True(t, h.imageNoQueueEnabled(&extra, "gpt-image-2", generation))
	require.False(t, h.imageNoQueueEnabled(nil, "gpt-image-2", generation))
	require.False(t, h.imageNoQueueEnabled(&other, "gpt-image-2", generation))
	require.False(t, h.imageNoQueueEnabled(&extra, "gpt-image-2.5", generation))
	require.False(t, h.imageNoQueueEnabled(&extra, "gpt-image-2", edit))
	require.False(t, edit.NoQueue)
}

func TestImagesIsolatedGroupNoQueue(t *testing.T) {
	t.Run("existing test group", func(t *testing.T) { testImagesGroupNoQueue(t, 220) })
	t.Run("additional ordinary group", func(t *testing.T) { testImagesGroupNoQueue(t, 16) })
}

func testImagesGroupNoQueue(t *testing.T, groupID int64) {
	gin.SetMode(gin.TestMode)
	model := "gpt-image-2"
	const image = `{"created":1,"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+j7S8AAAAASUVORK5CYII="}]}`
	makeAccount := func(id int64, priority int) service.Account {
		return service.Account{
			ID: id, Priority: priority, Name: fmt.Sprint(id), Platform: service.PlatformOpenAI,
			Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 1,
			Credentials: map[string]any{"api_key": "mock", "base_url": "https://fixture.example/v1",
				"model_mapping": map[string]any{model: model}},
		}
	}
	jsonResponse := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	setup := func(t *testing.T, forward func(*http.Request, int64) (*http.Response, error)) (
		func(int64) *httptest.ResponseRecorder, *isolatedImageSlots) {
		t.Helper()
		service.ResetOpenAIImageSchedulerSettingsForUnitTest()
		t.Cleanup(service.ResetOpenAIImageSchedulerSettingsForUnitTest)
		cfg := &config.Config{RunMode: config.RunModeStandard}
		cfg.Gateway.ImageNoQueueGroupID = 220
		cfg.Gateway.ImageNoQueueAdditionalGroupIDs = []int64{16}
		cfg.Gateway.ImageNoQueueBridgeAccountID = 40
		cfg.Gateway.Scheduling.FallbackWaitTimeout = 10 * time.Second
		cfg.Gateway.Scheduling.FallbackMaxWaiting = 3
		repo := openAIImagesFailoverAccountRepo{accounts: []service.Account{makeAccount(40, 1), makeAccount(18, 2)}}
		slots := &isolatedImageSlots{grokMediaSlotsCache: grokMediaSlotsCache{
			accounts: map[string]int64{}, users: map[string]int64{},
		}}
		concurrency := service.NewConcurrencyService(slots)
		upstream := isolatedImageUpstream{forward: forward}
		logs, charges := &grokRoutePricingCountingUsageLogRepo{}, &grokRoutePricingCountingUsageBillingRepo{}
		billing := service.NewBillingService(cfg, nil)
		rateLimit := service.NewRateLimitService(repo, nil, cfg, nil, nil)
		gateway := service.NewOpenAIGatewayService(repo, logs, charges, nil, nil, nil, nil, cfg, nil,
			concurrency, billing, rateLimit, nil, upstream, &service.DeferredService{}, nil, nil,
			service.NewModelPricingResolver(nil, billing), nil, nil, nil, nil)
		cache := service.NewBillingCacheService(grokRoutePricingBalanceOnlyCache{}, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(cache.Stop)
		h := NewOpenAIGatewayHandler(gateway, concurrency, cache,
			service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), newUsageRecordTestPool(t), nil, nil, nil, cfg)
		h.maxAccountSwitches = 3
		price := 0.25
		return func(user int64) *httptest.ResponseRecorder {
			key := &service.APIKey{ID: user, UserID: user, GroupID: &groupID,
				User: &service.User{ID: user, Balance: 100},
				Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, AllowImageGeneration: true,
					RateMultiplier: 1, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{model: {40, 18}}, ModelPricing: []service.ChannelModelPricing{{
						Models: []string{model}, BillingMode: service.BillingModePerRequest, PerRequestPrice: &price,
					}}},
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations",
				strings.NewReader(`{"model":"gpt-image-2","prompt":"synthetic fixture"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware.ContextKeyAPIKey), key)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: user, Concurrency: 1})
			h.Images(c)
			return recorder
		}, slots
	}

	t.Run("primary held then released and the same backup user returns to primary", func(t *testing.T) {
		var releaseOnce sync.Once
		release := make(chan struct{})
		cleanup := func() { releaseOnce.Do(func() { close(release) }) }
		defer cleanup()
		chosen := make(chan int64, 3)
		request, slots := setup(t, func(_ *http.Request, id int64) (*http.Response, error) {
			chosen <- id
			<-release
			return jsonResponse(http.StatusOK, image)
		})
		call := func(id int64) <-chan *httptest.ResponseRecorder {
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() { result <- request(id) }()
			return result
		}
		requireChoice := func(want int64) {
			t.Helper()
			select {
			case id := <-chosen:
				require.Equal(t, want, id)
			case <-time.After(time.Second):
				t.Fatal("did not reach free upstream before existing upstreams were released")
			}
		}
		primary := call(100)
		requireChoice(40)
		backup := call(101)
		requireChoice(18)
		select {
		case res := <-call(102):
			require.Equal(t, http.StatusTooManyRequests, res.Code, res.Body.String())
			require.Contains(t, res.Body.String(), "image_capacity_unavailable")
		case <-time.After(time.Second):
			t.Fatal("all busy request waited for a slot")
		}
		require.Empty(t, chosen, "all busy request did not reach either upstream")
		cleanup()
		require.Equal(t, http.StatusOK, (<-primary).Code)
		require.Equal(t, http.StatusOK, (<-backup).Code)

		recovered := request(101)
		requireChoice(40)
		require.Equal(t, http.StatusOK, recovered.Code, recovered.Body.String())
		require.Contains(t, recovered.Body.String(), "b64_json")
		require.Empty(t, chosen, "recovery should forward the new request only once")
		require.Zero(t, slots.waitCalls)
	})

	t.Run("only the bridge pre-admission response authorizes switching", func(t *testing.T) {
		for _, scenario := range []struct {
			code  string
			reply int
			calls []int64
		}{
			{"bridge_busy_before_admission", http.StatusOK, []int64{40, 18}},
			{"truncated", http.StatusBadGateway, []int64{40}},
			{"wrong_status", http.StatusBadGateway, []int64{40}},
			{"unrelated_503", http.StatusBadGateway, []int64{40}},
			{"image_task_pending", http.StatusBadGateway, []int64{40}},
			{"bridge_task_unknown", http.StatusBadGateway, []int64{40}},
		} {
			t.Run(scenario.code, func(t *testing.T) {
				var calls []int64
				bridgeRecovered := false
				request, _ := setup(t, func(_ *http.Request, id int64) (*http.Response, error) {
					calls = append(calls, id)
					if id == 40 && !bridgeRecovered {
						status := http.StatusGatewayTimeout
						if scenario.code == "truncated" {
							return jsonResponse(http.StatusServiceUnavailable, `{"error":{"code":"bridge_busy_before_admission"}`)
						}
						if scenario.code == "wrong_status" {
							return jsonResponse(status, `{"error":{"code":"bridge_busy_before_admission"}}`)
						}
						if scenario.code == "bridge_busy_before_admission" || scenario.code == "unrelated_503" {
							status = http.StatusServiceUnavailable
						}
						return jsonResponse(status, fmt.Sprintf(`{"error":{"code":%q,"message":"synthetic response"}}`, scenario.code))
					}
					return jsonResponse(http.StatusOK, image)
				})
				res := request(100)
				require.Equal(t, scenario.calls, calls)
				if scenario.reply == http.StatusOK {
					require.Equal(t, scenario.reply, res.Code, res.Body.String())
					require.Contains(t, res.Body.String(), "b64_json")

					bridgeRecovered = true
					calls = nil
					recovered := request(100)
					require.Equal(t, http.StatusOK, recovered.Code, recovered.Body.String())
					require.Contains(t, recovered.Body.String(), "b64_json")
					require.Equal(t, []int64{40}, calls, "the new request after recovery should not reach the backup")
				} else {
					require.GreaterOrEqual(t, res.Code, 400)
				}
			})
		}
	})
}
