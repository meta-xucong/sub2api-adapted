package service

import (
	"bytes"
	"context"
	"errors"

	"github.com/tidwall/gjson"
)

// Only the unified group's Astra Responses routes have been measured with
// Codex audio. Keep the choice local to this request, never to the API key.
type astraAudioRouteKey struct{}

func WithAstraAudioRouting(ctx context.Context, groupID *int64, platform, model string, body []byte) (context.Context, bool) {
	if groupID == nil || *groupID != 16 || platform != PlatformOpenAI || model != "gpt-6.3-astra" ||
		!bytes.Contains(body, []byte("input_audio")) {
		return ctx, false
	}
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return ctx, false
	}
	// Examine actual blocks, including history. Text, tool schemas and quoted
	// tool output are not inputs. Do not decode or re-serialize audio data.
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		var blocks gjson.Result
		switch item.Get("type").Str {
		case "", "message":
			blocks = item.Get("content")
		case "custom_tool_call_output", "function_call_output":
			blocks = item.Get("output")
		}
		if blocks.IsArray() {
			blocks.ForEach(func(_, block gjson.Result) bool {
				found = block.Get("type").Str == "input_audio"
				return !found
			})
		}
		return !found
	})
	if !found {
		return ctx, false
	}
	return context.WithValue(ctx, astraAudioRouteKey{}, true), true
}

// Use the existing scheduler (including quota, profit, concurrency and failed
// account exclusions) for both tiers. Never fall back to the text-only pool.
func selectAstraAudioAccount(
	ctx context.Context, previousID string,
	pick func(context.Context) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error),
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	if previousID != "" {
		// A response ID is scoped to the upstream account. An alternate
		// selection after a binding miss must not receive the continuation.
		selection, decision, err := pick(WithCompositeOpenAIRoutingAccountIDs(ctx, []int64{15, 27, 6, 47}))
		if err == nil && selection != nil && !decision.StickyPreviousHit {
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
		}
		return selection, decision, err
	}
	primary, decision, err := pick(WithCompositeOpenAIRoutingAccountIDs(ctx, []int64{15, 27}))
	if err != nil && !errors.Is(err, ErrNoAvailableAccounts) {
		return primary, decision, err
	}
	if primary != nil && primary.Account != nil && primary.WaitPlan == nil {
		return primary, decision, err
	}
	backup, fallbackDecision, fallbackErr := pick(WithCompositeOpenAIRoutingAccountIDs(ctx, []int64{6, 47}))
	// Prefer a free backup over waiting. If both tiers need to queue, wait
	// for the primary. Wait plans hold no slot before handler admission.
	noFreeBackup := errors.Is(fallbackErr, ErrNoAvailableAccounts) ||
		(fallbackErr == nil && (backup == nil || backup.WaitPlan != nil))
	if primary != nil && primary.WaitPlan != nil && noFreeBackup {
		return primary, decision, err
	}
	return backup, fallbackDecision, fallbackErr
}
