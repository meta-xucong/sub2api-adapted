package handler

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func (h *OpenAIGatewayHandler) imageNoQueueEnabled(groupID *int64, model string, parsed *service.OpenAIImagesRequest) bool {
	return h.cfg != nil && h.cfg.Gateway.ImageNoQueueBridgeAccountID > 0 &&
		groupID != nil && *groupID > 0 && (*groupID == h.cfg.Gateway.ImageNoQueueGroupID ||
		slices.Contains(h.cfg.Gateway.ImageNoQueueAdditionalGroupIDs, *groupID)) &&
		model == "gpt-image-2" && parsed != nil && !parsed.IsEdits()
}

func (h *OpenAIGatewayHandler) writeImageCapacityUnavailable(c *gin.Context, streamStarted bool) {
	markOpsRoutingCapacityLimited(c)
	h.handleStreamingAwareErrorWithCode(c, http.StatusTooManyRequests, "rate_limit_error",
		"image_capacity_unavailable", "No compatible image provider has an available slot", streamStarted, false)
}

// Images handles OpenAI Images API requests.
// POST /v1/images/generations
// POST /v1/images/edits
func (h *OpenAIGatewayHandler) Images(c *gin.Context) {
	streamStarted := false
	defer h.recoverResponsesPanic(c, &streamStarted)

	requestStart := time.Now()

	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}

	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "User context not found")
		return
	}
	reqLog := requestLogger(
		c,
		"handler.openai_gateway.images",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
	)
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if maxErr, ok := extractMaxBytesError(err); ok {
			h.errorResponse(c, http.StatusRequestEntityTooLarge, "invalid_request_error", buildBodyTooLargeMessage(maxErr.Limit))
			return
		}
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to read request body")
		return
	}
	if len(body) == 0 {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Request body is empty")
		return
	}

	if isMultipartImagesContentType(c.GetHeader("Content-Type")) {
		setOpsRequestContext(c, "", false)
	} else {
		setOpsRequestContext(c, "", false)
	}

	parsed, err := h.gatewayService.ParseOpenAIImagesRequest(c, body)
	if err != nil {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	requestModel := parsed.Model
	ensureCompositeTargetPlatform(c, apiKey, requestModel)
	clientRequestModel := clientRequestedModel(c, requestModel)
	routingModel := requestModel
	if resolvedModel, ok := service.ResolvedUpstreamModelFromContext(c.Request.Context()); ok {
		routingModel = resolvedModel
	}
	if !compositeTargetPlatformAllowed(c, apiKey, requestModel, service.PlatformOpenAI) {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Model is not supported by this OpenAI-compatible endpoint for composite groups")
		return
	}

	reqLog = reqLog.With(
		zap.String("model", clientRequestModel),
		zap.String("routing_model", routingModel),
		zap.Bool("stream", parsed.Stream),
		zap.Bool("multipart", parsed.Multipart),
		zap.String("capability", string(parsed.RequiredCapability)),
		zap.String("img_quality", parsed.Quality),
		zap.String("img_size", parsed.Size),
	)

	if !service.GroupAllowsImageGeneration(apiKey.Group) {
		h.errorResponse(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
		return
	}
	if decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIImages, requestModel, parsed.ModerationBody()); decision != nil && !decision.AllowNextStage {
		h.openAISecurityAuditError(c, decision)
		return
	}
	noQueue := h.imageNoQueueEnabled(apiKey.GroupID, clientRequestModel, parsed)
	parsed.NoQueue = noQueue
	imageReleaseFunc, acquired := h.acquireImageGenerationSlotWithWaitPolicy(c, streamStarted, !noQueue)
	if !acquired {
		return
	}
	if imageReleaseFunc != nil {
		defer imageReleaseFunc()
	}

	setOpsRequestContext(c, clientRequestModel, parsed.Stream)
	setOpsEndpointContext(c, "", int16(service.RequestTypeFromLegacy(parsed.Stream, false)))

	channelMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, routingModel)

	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}

	subscription, _ := middleware2.GetSubscriptionFromContext(c)

	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())
	routingStart := time.Now()

	var userReleaseFunc func()
	if noQueue {
		userReleaseFunc, acquired, err = h.concurrencyHelper.TryAcquireUserSlot(c.Request.Context(), subject.UserID, subject.Concurrency)
		if err != nil {
			h.handleConcurrencyError(c, err, "user", streamStarted)
			return
		}
		if !acquired {
			h.writeImageCapacityUnavailable(c, streamStarted)
			return
		}
		userReleaseFunc = wrapReleaseOnDone(c.Request.Context(), userReleaseFunc)
	} else {
		userReleaseFunc, acquired = h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, parsed.Stream, &streamStarted, reqLog)
	}
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, service.QuotaPlatform(c.Request.Context(), apiKey)); err != nil {
		reqLog.Info("openai.images.billing_eligibility_check_failed", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
		return
	}

	// 余额模式在途预留（与计费同口径估算；计费任务扣减余额缓存后才释放）。
	inflightDone, inflightErr := reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, service.InflightEstimateRequest{Model: routingModel, BodyBytes: len(body), Kind: service.InflightEstimateImage, Units: parsed.N, ImageSize: parsed.Size, ImageQuality: parsed.Quality})
	if inflightErr != nil {
		status, code, message, retryAfter := billingErrorDetails(inflightErr)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
		return
	}
	defer inflightDone()

	sessionHash := h.gatewayService.GenerateExplicitSessionHash(c, body)
	imageRequestContext := service.WithSmartRouterImageRequest(service.WithOpenAIImagesEndpoint(service.WithOpenAIImageGenerationIntent(c.Request.Context())), routingModel, parsed.IsEdits())
	requestCtx, cancelImageRequest := h.gatewayService.WithOpenAIImageRequestTimeout(imageRequestContext)
	defer cancelImageRequest()

	maxAccountSwitches := h.maxAccountSwitches
	switchCount := 0
	profitVetoCount := 0
	failedAccountIDs := make(map[int64]struct{})
	sameAccountRetryCount := make(map[int64]int)
	var lastFailoverErr *service.UpstreamFailoverError
	var lastImageAdmissionErr error
	imageEditCapacityWaited := false
	stopJSONKeepalive := func() {}
	jsonKeepaliveStarted := false
	defer func() { stopJSONKeepalive() }()
	var oauth429FailoverState service.OpenAIOAuth429FailoverState

	for {
		// The request-wide image budget covers account selection and failover,
		// not only the upstream attempt. Do not schedule another account after it
		// has expired.
		if err := service.OpenAIImageRequestContextErr(requestCtx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				reqLog.Warn("openai.images.total_timeout_exhausted",
					zap.Int("switch_count", switchCount),
					zap.Int("excluded_account_count", len(failedAccountIDs)),
				)
				if lastFailoverErr != nil {
					h.handleFailoverExhausted(c, lastFailoverErr, streamStarted)
				} else {
					h.handleFailoverExhaustedSimple(c, http.StatusGatewayTimeout, streamStarted)
				}
			}
			return
		}
		reqLog.Debug("openai.images.account_selecting", zap.Int("excluded_account_count", len(failedAccountIDs)))
		selection, scheduleDecision, err := h.gatewayService.SelectAccountWithSchedulerForImageOperation(
			requestCtx,
			apiKey.GroupID,
			sessionHash,
			routingModel,
			failedAccountIDs,
			parsed.RequiredCapabilityForModel(channelMapping.MappedModel),
			parsed.IsEdits(),
		)
		if err != nil {
			if failoverClientGone(c) {
				reqLog.Info("openai.images.account_select_aborted_client_disconnected", zap.Error(err))
				return
			}
			if requestErr := service.OpenAIImageRequestContextErr(requestCtx); requestErr != nil {
				if errors.Is(requestErr, context.DeadlineExceeded) {
					reqLog.Warn("openai.images.total_timeout_exhausted",
						zap.Int("switch_count", switchCount),
						zap.Int("excluded_account_count", len(failedAccountIDs)),
					)
					if lastFailoverErr != nil {
						h.handleFailoverExhausted(c, lastFailoverErr, streamStarted)
					} else {
						h.handleFailoverExhaustedSimple(c, http.StatusGatewayTimeout, streamStarted)
					}
				}
				return
			}
			if noQueue && (errors.Is(err, service.ErrNoAvailableAccounts) || len(failedAccountIDs) > 0) {
				h.writeImageCapacityUnavailable(c, streamStarted)
				return
			}
			if h.handleSmartRouterImageUnavailable(c, err, streamStarted) {
				return
			}
			if errors.Is(err, service.ErrNoAvailableAccounts) && h.handleSmartRouterImageUnavailable(c, lastImageAdmissionErr, streamStarted) {
				return
			}
			reqLog.Warn("openai.images.account_select_failed",
				zap.Error(err),
				zap.Int("excluded_account_count", len(failedAccountIDs)),
			)
			if parsed.IsEdits() && len(failedAccountIDs) == 0 && !imageEditCapacityWaited {
				if wait := h.gatewayService.OpenAIImageEditCapacityRetryDelay(requestCtx, apiKey.GroupID, requestModel); wait > 0 {
					imageEditCapacityWaited = true
					reqLog.Warn("openai.images.image_edit_capacity_wait", zap.Duration("wait", wait), zap.Error(err))
					timer := time.NewTimer(wait)
					select {
					case <-requestCtx.Done():
						timer.Stop()
						if !failoverClientGone(c) {
							h.setImageEditTransientRetryAfter(c, parsed)
							h.handleFailoverExhaustedSimple(c, http.StatusGatewayTimeout, streamStarted)
						}
						return
					case <-timer.C:
						continue
					}
				}
			}
			if len(failedAccountIDs) == 0 {
				cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, clientRequestModel, routingModel, service.PlatformOpenAI)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				message := cls.Message
				if !cls.ModelNotFound {
					message = "No available compatible accounts"
				}
				h.setImageEditTransientRetryAfter(c, parsed)
				h.handleStreamingAwareError(c, cls.Status, cls.ErrType, message, streamStarted)
				return
			}
			if lastFailoverErr != nil {
				h.setImageEditTransientRetryAfter(c, parsed)
				h.handleFailoverExhausted(c, lastFailoverErr, streamStarted)
			} else {
				h.setImageEditTransientRetryAfter(c, parsed)
				h.handleFailoverExhaustedSimple(c, 502, streamStarted)
			}
			return
		}
		if selection == nil || selection.Account == nil {
			if noQueue {
				h.writeImageCapacityUnavailable(c, streamStarted)
				return
			}
			cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, clientRequestModel, routingModel, service.PlatformOpenAI)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimited(c)
			}
			message := cls.Message
			if !cls.ModelNotFound {
				message = "No available compatible accounts"
			}
			h.setImageEditTransientRetryAfter(c, parsed)
			h.handleStreamingAwareError(c, cls.Status, cls.ErrType, message, streamStarted)
			return
		}

		reqLog.Debug("openai.images.account_schedule_decision",
			zap.String("layer", scheduleDecision.Layer),
			zap.Bool("sticky_session_hit", scheduleDecision.StickySessionHit),
			zap.Int("candidate_count", scheduleDecision.CandidateCount),
			zap.Int("top_k", scheduleDecision.TopK),
			zap.Int64("latency_ms", scheduleDecision.LatencyMs),
			zap.Float64("load_skew", scheduleDecision.LoadSkew),
		)

		account := selection.Account
		sessionHash = ensureOpenAIPoolModeSessionHash(sessionHash, account)
		reqLog.Debug("openai.images.account_selected", zap.Int64("account_id", account.ID), zap.String("account_name", account.Name))
		setOpsSelectedAccount(c, account.ID, account.Platform)

		if noQueue && !selection.Acquired {
			release, acquired, err := h.concurrencyHelper.TryAcquireAccountSlot(requestCtx, account.ID, account.Concurrency)
			if err != nil {
				h.handleConcurrencyError(c, err, "account", streamStarted)
				return
			}
			if !acquired {
				failedAccountIDs[account.ID] = struct{}{}
				if switchCount >= maxAccountSwitches {
					h.writeImageCapacityUnavailable(c, streamStarted)
					return
				}
				switchCount++
				continue
			}
			selection.Acquired = true
			selection.ReleaseFunc = release
		}

		accountReleaseFunc, slotResult := h.acquireResponsesAccountSlot(c, apiKey.GroupID, sessionHash, selection, parsed.Stream, &streamStarted, reqLog)
		if slotResult == openAISlotAcquireProfitVetoed {
			// Images 调度不装利润门，此分支实际不可达；防御性排除重选并受同一否决上限约束。
			if !recordOpenAIProfitVeto(failedAccountIDs, account.ID, &profitVetoCount) {
				h.handleOpenAIProfitVetoExhausted(c, streamStarted, reqLog, profitVetoCount)
				return
			}
			continue
		}
		if slotResult != openAISlotAcquireOK {
			return
		}

		attemptCtx, releaseImageAdmission, admissionErr := h.gatewayService.AcquireSmartRouterImageAttempt(requestCtx, account, parsed, selection.SmartRouterImageLastResort)
		if admissionErr != nil {
			if accountReleaseFunc != nil {
				accountReleaseFunc()
			}
			releaseImageAdmission()
			if service.OpenAIImageRequestContextErr(requestCtx) != nil {
				// Reuse the loop's existing 504/last-failure response for an internal
				// budget expiry; caller cancellation still exits quietly there.
				continue
			}
			lastImageAdmissionErr = admissionErr
			failedAccountIDs[account.ID] = struct{}{}
			if switchCount >= maxAccountSwitches {
				if noQueue {
					h.writeImageCapacityUnavailable(c, streamStarted)
					return
				}
				h.handleSmartRouterImageUnavailable(c, admissionErr, streamStarted)
				return
			}
			switchCount++
			continue
		}
		service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())
		if !parsed.Stream && !jsonKeepaliveStarted {
			stopJSONKeepalive = service.StartOpenAIImagesJSONKeepalive(c, h.openAIImagesJSONKeepaliveInterval())
			jsonKeepaliveStarted = true
		}
		forwardStart := time.Now()
		writerSizeBeforeForward := service.OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c)
		result, err := func() (*service.OpenAIForwardResult, error) {
			defer releaseImageAdmission()
			defer func() {
				if accountReleaseFunc != nil {
					accountReleaseFunc()
				}
			}()
			result, err := h.gatewayService.ForwardImages(attemptCtx, c, account, body, parsed, channelMapping.MappedModel)
			var failover *service.UpstreamFailoverError
			if !noQueue || account.ID != h.cfg.Gateway.ImageNoQueueBridgeAccountID ||
				!errors.As(err, &failover) || !service.IsBridgeImagePreAdmissionBusy(failover.StatusCode, failover.ResponseBody) {
				h.gatewayService.ReportSmartRouterImageResult(attemptCtx, account, parsed, result, err, time.Since(forwardStart).Milliseconds())
			}
			return result, err
		}()
		forwardDurationMs := time.Since(forwardStart).Milliseconds()
		upstreamLatencyMs, _ := getContextInt64(c, service.OpsUpstreamLatencyMsKey)
		responseLatencyMs := forwardDurationMs
		if upstreamLatencyMs > 0 && forwardDurationMs > upstreamLatencyMs {
			responseLatencyMs = forwardDurationMs - upstreamLatencyMs
		}
		service.SetOpsLatencyMs(c, service.OpsResponseLatencyMsKey, responseLatencyMs)
		if result != nil && result.FirstTokenMs != nil {
			service.SetOpsLatencyMs(c, service.OpsTimeToFirstTokenMsKey, int64(*result.FirstTokenMs))
		}
		submitImageUsage := func() {
			userAgent := c.GetHeader("User-Agent")
			clientIP := ip.GetClientIP(c)
			requestPayloadHash := service.HashUsageRequestPayload(body)
			if parsed.Multipart {
				requestPayloadHash = service.HashUsageRequestPayload([]byte(parsed.StickySessionSeed()))
			}
			inboundEndpoint := GetInboundEndpoint(c)
			upstreamEndpoint := GetUpstreamEndpoint(c, account.Platform)
			quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)

			upstreamModel := ""
			if result != nil {
				upstreamModel = result.UpstreamModel
			}
			sessionID := service.ExtractClientSessionID(c)
			channelUsageFields := clientRequestedUsageFields(c, channelMapping, requestModel, upstreamModel)
			h.submitMandatoryUsageRecordTask(c.Request.Context(), func(ctx context.Context) {
				if err := h.gatewayService.RecordUsage(ctx, &service.OpenAIRecordUsageInput{
					Result:             result,
					APIKey:             apiKey,
					User:               apiKey.User,
					Account:            account,
					Subscription:       subscription,
					InboundEndpoint:    inboundEndpoint,
					UpstreamEndpoint:   upstreamEndpoint,
					UserAgent:          userAgent,
					IPAddress:          clientIP,
					RequestPayloadHash: requestPayloadHash,
					APIKeyService:      h.apiKeyService,
					QuotaPlatform:      quotaPlatform,
					SessionID:          sessionID,
					ChannelUsageFields: channelUsageFields,
				}); err != nil {
					logger.L().With(
						zap.String("component", "handler.openai_gateway.images"),
						zap.Int64("user_id", subject.UserID),
						zap.Int64("api_key_id", apiKey.ID),
						zap.Any("group_id", apiKey.GroupID),
						zap.String("model", clientRequestModel),
						zap.Int64("account_id", account.ID),
					).Error("openai.images.record_usage_failed", zap.Error(err))
				}
			})
		}
		if err != nil {
			// Metered zero-artifact terminal failures retain their original error and
			// scheduler handling. Retryable attempts never settle independently.
			var usageFailover *service.UpstreamFailoverError
			if result != nil && result.ImageCount == 0 && !errors.As(err, &usageFailover) {
				submitImageUsage()
			}
			if result != nil && result.ImageCount > 0 {
				reqLog.Warn("openai.images.forward_partial_error_with_image_result",
					zap.Int64("account_id", account.ID),
					zap.Int("image_count", result.ImageCount),
					zap.Error(err),
				)
			} else {
				var imageUpstreamErr *service.OpenAIImagesUpstreamError
				if errors.As(err, &imageUpstreamErr) {
					retryableServerError := service.IsOpenAIImagesRetryableUpstreamError(imageUpstreamErr)
					if retryableServerError {
						h.gatewayService.ReportOpenAIImageScheduleResult(requestCtx, account, openAIAccountScheduleModel(c, account, requestModel, false, result), false, nil, err)
					} else {
						h.gatewayService.ReportOpenAIImageScheduleResult(requestCtx, account, openAIAccountScheduleModel(c, account, requestModel, false, result), true, nil)
					}
					logEvent := "openai.images.upstream_user_error"
					if retryableServerError {
						logEvent = "openai.images.upstream_server_error_after_flush"
					}
					reqLog.Warn(logEvent,
						zap.Int64("account_id", account.ID),
						zap.Int("status_code", imageUpstreamErr.StatusCode),
						zap.String("error_type", imageUpstreamErr.ErrorType),
						zap.String("error_code", imageUpstreamErr.Code),
						zap.Error(err),
					)
					return
				}
				var failoverErr *service.UpstreamFailoverError
				if errors.As(err, &failoverErr) {
					if noQueue && account.ID == h.cfg.Gateway.ImageNoQueueBridgeAccountID &&
						service.IsBridgeImagePreAdmissionBusy(failoverErr.StatusCode, failoverErr.ResponseBody) &&
						service.OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c) == writerSizeBeforeForward && !failoverClientGone(c) {
						failedAccountIDs[account.ID] = struct{}{}
						if switchCount >= maxAccountSwitches {
							h.writeImageCapacityUnavailable(c, streamStarted)
							return
						}
						switchCount++
						continue
					}
					h.gatewayService.ReportOpenAIImageScheduleResult(requestCtx, account, openAIAccountScheduleModel(c, account, requestModel, false, result), false, nil, err)
					if service.OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c) != writerSizeBeforeForward {
						reqLog.Warn("openai.images.upstream_failover_skipped_after_flush",
							zap.Int64("account_id", account.ID),
							zap.Int("upstream_status", failoverErr.StatusCode),
						)
						h.handleFailoverExhausted(c, failoverErr, true)
						return
					}
					if failoverClientGone(c) {
						reqLog.Info("openai.images.failover_aborted_client_disconnected",
							zap.Int64("account_id", account.ID),
							zap.Int("upstream_status", failoverErr.StatusCode),
						)
						return
					}
					if noQueue {
						// An upstream call may already have started generation. Only the
						// configured Bridge's explicit pre-admission reply allows a second provider.
						h.handleFailoverExhausted(c, failoverErr, streamStarted)
						return
					}
					if failoverErr.RetryableOnSameAccount {
						retryLimit := effectiveSameAccountRetryLimit(failoverErr, account)
						if sameAccountRetryAllowed(failoverErr, sameAccountRetryCount[account.ID], retryLimit) {
							sameAccountRetryCount[account.ID]++
							retryDelay := sameAccountRetryDelayFor(failoverErr, sameAccountRetryCount[account.ID])
							reqLog.Warn("openai.images.pool_mode_same_account_retry",
								zap.Int64("account_id", account.ID),
								zap.Int("upstream_status", failoverErr.StatusCode),
								zap.Int("retry_limit", retryLimit),
								zap.Int("retry_count", sameAccountRetryCount[account.ID]),
								zap.Duration("retry_delay", retryDelay),
							)
							select {
							case <-requestCtx.Done():
								return
							case <-time.After(retryDelay):
							}
							continue
						}
					}
					if parsed.IsEdits() {
						h.gatewayService.TempUnscheduleImageEditTransientError(requestCtx, account, failoverErr)
					} else {
						h.gatewayService.TempUnscheduleImageGenerationTransientError(requestCtx, account, failoverErr)
					}
					h.gatewayService.RecordOpenAIAccountSwitch()
					failedAccountIDs[account.ID] = struct{}{}
					lastFailoverErr = failoverErr
					if switchCount >= maxAccountSwitches {
						h.setImageEditTransientRetryAfter(c, parsed)
						h.handleFailoverExhausted(c, failoverErr, streamStarted)
						return
					}
					switchCount++
					if h.gatewayService.ShouldStopOpenAIOAuth429Failover(account, failoverErr.StatusCode, switchCount, &oauth429FailoverState) {
						h.handleFailoverExhausted(c, failoverErr, streamStarted)
						return
					}
					reqLog.Warn("openai.images.upstream_failover_switching",
						zap.Int64("account_id", account.ID),
						zap.Int("upstream_status", failoverErr.StatusCode),
						zap.Int("switch_count", switchCount),
						zap.Int("max_switches", maxAccountSwitches),
					)
					continue
				}
				// A request-wide budget/caller termination does not measure this
				// account's health. Keep independent typed upstream failures above
				// and successful/partial-result accounting below unchanged.
				if service.OpenAIImageRequestContextErr(requestCtx) == nil {
					h.gatewayService.ReportOpenAIImageScheduleResult(requestCtx, account, openAIAccountScheduleModel(c, account, requestModel, false, result), false, nil, err)
				}
				upstreamErrorAlreadyCommunicated := openAIForwardErrorAlreadyCommunicated(c, writerSizeBeforeForward, err)
				wroteFallback := false
				if !upstreamErrorAlreadyCommunicated {
					wroteFallback = h.ensureForwardErrorResponse(c, streamStarted)
				}
				fields := []zap.Field{
					zap.Int64("account_id", account.ID),
					zap.Bool("fallback_error_response_written", wroteFallback),
					zap.Bool("upstream_error_response_already_written", upstreamErrorAlreadyCommunicated),
					zap.Error(err),
				}
				if shouldLogOpenAIForwardFailureAsWarn(c, wroteFallback) {
					reqLog.Warn("openai.images.forward_failed", fields...)
					return
				}
				reqLog.Error("openai.images.forward_failed", fields...)
				return
			}
		}
		if result != nil {
			// 排除 spark 影子:其 codex_* 仅由 QueryUsage(/wham/usage bengalfox)更新(外审第7轮 P1)。
			if account.Type == service.AccountTypeOAuth && !account.IsShadow() {
				h.gatewayService.UpdateCodexUsageSnapshotFromHeaders(c.Request.Context(), account.ID, result.ResponseHeaders)
			}
			h.gatewayService.ReportOpenAIImageScheduleResult(requestCtx, account, openAIAccountScheduleModel(c, account, requestModel, false, result), true, result.FirstTokenMs)
		} else {
			h.gatewayService.ReportOpenAIImageScheduleResult(requestCtx, account, openAIAccountScheduleModel(c, account, requestModel, false, result), true, nil)
		}

		submitImageUsage()

		reqLog.Debug("openai.images.request_completed",
			zap.Int64("account_id", account.ID),
			zap.Int("switch_count", switchCount),
		)
		return
	}
}

func (h *OpenAIGatewayHandler) openAIImagesJSONKeepaliveInterval() time.Duration {
	if h.cfg == nil || h.cfg.Gateway.ImageNonstreamKeepaliveInterval <= 0 {
		return 0
	}
	return time.Duration(h.cfg.Gateway.ImageNonstreamKeepaliveInterval) * time.Second
}

func (h *OpenAIGatewayHandler) setImageEditTransientRetryAfter(c *gin.Context, parsed *service.OpenAIImagesRequest) {
	if h == nil || h.gatewayService == nil || c == nil || parsed == nil || !parsed.IsEdits() {
		return
	}
	if seconds := h.gatewayService.OpenAIImageEditTransientRetryAfterSeconds(); seconds > 0 {
		c.Header("Retry-After", strconv.Itoa(seconds))
	}
}

func isMultipartImagesContentType(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "multipart/form-data")
}

func (h *OpenAIGatewayHandler) handleSmartRouterImageUnavailable(c *gin.Context, err error, streamStarted bool) bool {
	var unavailable *service.SmartRouterImageUnavailableError
	if !errors.As(err, &unavailable) || unavailable == nil {
		return false
	}
	c.Header("Retry-After", strconv.Itoa(unavailable.RetryAfterSeconds()))
	markOpsRoutingCapacityLimited(c)
	h.handleStreamingAwareError(c, http.StatusServiceUnavailable, "upstream_unavailable", "Image capacity is recovering; retry later", streamStarted)
	return true
}
