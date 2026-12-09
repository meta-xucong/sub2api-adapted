package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// shouldRouteChatCompletionsViaResponses preserves Chat ingress for ordinary
// OpenAI API-key accounts in auto mode except when GPT-6 Sol or Luna needs
// Responses for reasoning tool calls and the account has confirmed support.
func shouldRouteChatCompletionsViaResponses(account *Account, body []byte, defaultMappedModel string) bool {
	if account != nil && account.Platform == PlatformOpenAI && account.Type == AccountTypeAPIKey && !account.IsOpenCodeGo() {
		mode := openai_compat.NormalizeResponsesSupportMode(account.GetExtraString(openai_compat.ExtraKeyResponsesMode))
		if mode == openai_compat.ResponsesSupportModeForceResponses {
			return true
		}
		if mode != openai_compat.ResponsesSupportModeAuto || openai_compat.ResolveResponsesSupport(account.Extra) != openai_compat.ResponsesSupportYes {
			return false
		}
		requestedModel := gjson.GetBytes(body, "model").String()
		if requestedModel == "" {
			return false
		}
		mappedModel := resolveOpenAIForwardModel(account, requestedModel, defaultMappedModel)
		return gpt6ReasoningToolsRequireResponses(body, normalizeOpenAIModelForUpstream(account, mappedModel))
	}
	return !shouldForwardOpenAIResponsesViaRawChatCompletions(account)
}

func gpt6ReasoningToolsRequireResponses(body []byte, upstreamModel string) bool {
	return openai.IsGPT6SolOrLunaModelSpelling(upstreamModel) &&
		gjson.GetBytes(body, "reasoning_effort").String() != "none" &&
		(len(gjson.GetBytes(body, "tools").Array()) > 0 || len(gjson.GetBytes(body, "functions").Array()) > 0)
}

// shouldRouteResponsesViaChatCompletions selects an upstream protocol for the
// explicit /v1/responses ingress. Ordinary OpenAI API-key accounts stay on
// Responses unless an administrator explicitly forces Chat Completions.
// Legacy compact keeps its existing official eligibility/route semantics, and
// native Responses compaction v2 always remains on the official Responses path.
func shouldRouteResponsesViaChatCompletions(c *gin.Context, account *Account) bool {
	if c != nil && isOpenAINativeCompactionV2(c) {
		return false
	}
	if c != nil && isOpenAIResponsesCompactPath(c) {
		return shouldForwardOpenAIResponsesViaRawChatCompletions(account)
	}
	if account != nil && account.Platform == PlatformOpenAI && account.Type == AccountTypeAPIKey && !account.IsOpenCodeGo() {
		mode := openai_compat.NormalizeResponsesSupportMode(account.GetExtraString(openai_compat.ExtraKeyResponsesMode))
		return mode == openai_compat.ResponsesSupportModeForceChatCompletions
	}
	return shouldForwardOpenAIResponsesViaRawChatCompletions(account)
}
