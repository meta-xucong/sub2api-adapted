package service

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

const astraAudioSample = `{"type":"input_audio","audio_url":"data:audio/mpeg;base64,QUJD"}`
const astraToolSample = `{"input":[{"type":"custom_tool_call_output","output":[{"type":"input_text","text":"sample"},` + astraAudioSample + `]}, {"role":"user","content":"what did you hear?"}]}`

func TestAstraAudioDetection(t *testing.T) {
	ctx := context.Background()
	group, other := int64(16), int64(19)
	for _, tc := range []struct {
		name, body string
		audio      bool
	}{
		{"user", `{"input":[{"role":"user","content":[` + astraAudioSample + `]}]}`, true},
		{"function", `{"input":[{"type":"function_call_output","output":[` + astraAudioSample + `]}]}`, true},
		{"history", astraToolSample, true},
		{"ws", `{"type":"response.create","input":[{"type":"message","role":"user","content":[{"type": "input_audio","input_audio":{"data":"QQ==","format":"mp3"}}]}]}`, true},
		{"toolSchema", `{"tools":[{"type":"function","name":"input_audio","parameters":{"type":"input_audio"}}],"input":"play audio"}`, false},
		{"toolText", `{"input":[{"type":"custom_tool_call_output","output":"[{\"type\":\"input_audio\"}]"}]}`, false},
		{"textAndImage", `{"input":[{"role":"user","content":[{"type":"input_text","text":"input_audio"},{"type":"input_image","image_url":"input_audio"}]}]}`, false},
		{"text", `{"input":"hello"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := WithAstraAudioRouting(ctx, &group, PlatformOpenAI, "gpt-6.3-astra", []byte(tc.body))
			require.Equal(t, tc.audio, ok)
		})
	}
	for _, tc := range []struct {
		group           *int64
		platform, model string
	}{
		{&other, PlatformOpenAI, "gpt-6.3-astra"}, {nil, PlatformOpenAI, "gpt-6.3-astra"}, {&group, PlatformGrok, "gpt-6.3-astra"}, {&group, PlatformOpenAI, "gpt-6-sol"},
	} {
		actual, ok := WithAstraAudioRouting(ctx, tc.group, tc.platform, tc.model, []byte(astraToolSample))
		require.False(t, ok)
		require.Equal(t, ctx, actual)
	}
}

func TestAstraAudioNativeSelection(t *testing.T) {
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	const model = "gpt-6.3-astra"
	group := int64(16)
	original := WithCompositeOpenAIRoutingAccountIDs(context.Background(), []int64{16})
	ctx, enabled := WithAstraAudioRouting(original, &group, PlatformOpenAI, model, []byte(astraToolSample))
	require.True(t, enabled)
	for _, advanced := range []bool{false, true} {
		for _, load := range []bool{false, true} {
			t.Run("advanced="+strconv.FormatBool(advanced)+"/batch="+strconv.FormatBool(load), func(t *testing.T) {
				resetOpenAIAdvancedSchedulerSettingCacheForTest()
				var ac []Account
				for priority, id := range []int64{16, 24, 99, 47, 6, 15, 27} {
					ac = append(ac, Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, GroupIDs: []int64{group}, Concurrency: 2, Priority: priority, Extra: map[string]any{"openai_responses_supported": true}})
				}
				cfg := &config.Config{}
				cfg.Gateway.Scheduling.LoadBatchEnabled = load
				cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:ordinary": 16}}
				svc := &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: ac}, cfg: cfg, cache: cache,
					concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
					rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(strconv.FormatBool(advanced))}
				store := NewOpenAIWSStateStore(cache)
				svc.openaiWSStateStore = store
				pick := func(prev string, excluded ...int64) int64 {
					skip := map[int64]struct{}{}
					for _, id := range excluded {
						skip[id] = struct{}{}
					}
					sel, _, err := svc.SelectAccountWithSchedulerForCapability(ctx, &group, prev, "", model, skip, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, false, false, true)
					if err != nil {
						require.ErrorIs(t, err, ErrNoAvailableAccounts)
						require.Nil(t, sel)
						return 0
					}
					require.NotNil(t, sel)
					if sel.ReleaseFunc != nil {
						sel.ReleaseFunc()
					}
					return sel.Account.ID
				}
				require.Contains(t, []int64{15, 27}, pick(""))
				require.EqualValues(t, 27, pick("", 15))
				require.EqualValues(t, 15, pick("", 27))
				require.EqualValues(t, 6, pick("", 15, 27, 47))
				require.EqualValues(t, 47, pick("", 15, 27, 6))
				require.Zero(t, pick("", 6, 15, 27, 47))
				require.NoError(t, store.BindResponseAccount(ctx, group, "resp_ok", 47, time.Minute))
				require.EqualValues(t, 47, pick("resp_ok"))
				require.Zero(t, pick("resp_ok", 47))
				require.NoError(t, store.BindResponseAccount(ctx, group, "resp_bad", 16, time.Minute))
				require.Zero(t, pick("resp_bad"))
				require.Zero(t, pick("resp_unknown"))
				busy := map[int64]bool{15: false, 27: false}
				svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: busy})
				require.Contains(t, []int64{6, 47}, pick(""), "an idle backup takes precedence over a primary queue")
				busy[6], busy[47] = false, false
				require.Contains(t, []int64{15, 27}, pick(""), "when both tiers queue, keep the original primary wait plan")
				svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{})
				ac[5].Schedulable = false
				ac[6].Extra["openai_responses_supported"] = false
				require.Contains(t, []int64{47, 6}, pick(""))
				require.Equal(t, []int64{16}, CompositeOpenAIRoutingAccountIDsFromContext(original))
				sel, _, err := svc.SelectAccountWithSchedulerForCapability(original, &group, "", "ordinary", model, nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, false, false, true)
				require.NoError(t, err)
				require.EqualValues(t, 16, sel.Account.ID)
				if sel.ReleaseFunc != nil {
					sel.ReleaseFunc()
				}
			})
		}
	}
}
