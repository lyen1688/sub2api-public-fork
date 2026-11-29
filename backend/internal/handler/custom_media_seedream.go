package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

const asyncCreationTaskIDContextKey = "custom_async_creation_task_id"

// SeedreamImages 处理火山方舟 Seedream 图像创作双入口请求：
//   - 原生入口：POST /api/v3/images/generations
//   - 兼容入口：POST /v1/images/generations、POST /v1/images/edits（含 multipart 自动转码）
//
// 全程按 PlatformSeedream 隔离选号，不扫描任何文本模型/文本账号。
func (h *OpenAIGatewayHandler) SeedreamImages(c *gin.Context) {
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
		"handler.openai_gateway.seedream_images",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
	)
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if handleRequestBodyReadError(c, reqLog, err) {
			return
		}
		status, message := requestBodyReadFailure(reqLog, c.Request, err)
		h.errorResponse(c, status, "invalid_request_error", message)
		return
	}
	rawPath := ""
	if c.Request != nil && c.Request.URL != nil {
		rawPath = c.Request.URL.Path
	}
	isNativeV3 := strings.HasPrefix(rawPath, "/api/v3/") || strings.HasPrefix(rawPath, "/v3/")
	if !isNativeV3 && apiKey.Group != nil && apiKey.Group.Platform == service.PlatformSeedream {
		body = service.EnsureSeedreamDefaultModelOnOpenAICompat(c.GetHeader("Content-Type"), body)
	}
	parsed, err := service.ParseSeedreamRequest(c.GetHeader("Content-Type"), body)
	if err != nil {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	// /v1/images/* OpenAI 兼容入口做轻量参数适配，/api/v3/images/generations 与 /v3/images/generations 保持 100% 火山原样透传。
	// 注意：InboundEndpointMiddleware 会将任何包含 "/images/generations" 的路径统一归一化为 "/v1/images/generations"，
	// 因此必须使用原始 URL.Path 区分火山原生入口与 OpenAI 兼容入口。
	if !isNativeV3 {
		if err := service.AdaptSeedreamForOpenAICompat(parsed); err != nil {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
	}
	if err := service.ValidateSeedreamRequest(parsed); err != nil {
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
	if !compositeTargetPlatformAllowed(c, apiKey, requestModel, service.PlatformSeedream) {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Model is not supported by Seedream endpoint for this group")
		return
	}

	if !service.GroupAllowsImageGeneration(apiKey.Group) {
		h.errorResponse(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
		return
	}
	if len(parsed.ModerationBody) > 0 {
		modBody := parsed.ModerationBody
		parsed.ModerationBody = nil // 审计后立即释放全量参考图副本，防止生图等待期双倍驻留内存
		if decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIImages, requestModel, modBody); decision != nil && !decision.AllowNextStage {
			h.openAISecurityAuditError(c, decision)
			return
		}
	}

	imageReleaseFunc, acquired := h.acquireImageGenerationSlot(c, streamStarted)
	if !acquired {
		return
	}
	if imageReleaseFunc != nil {
		defer imageReleaseFunc()
	}

	setOpsRequestContext(c, clientRequestModel, parsed.Stream)
	setOpsEndpointContext(c, "", int16(service.RequestTypeFromLegacy(parsed.Stream, false)))

	channelMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, routingModel)
	if !channelMapping.Mapped {
		if canonical := service.ResolveSeedreamModelAlias(routingModel); canonical != routingModel {
			if canonMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, canonical); canonMapping.Mapped {
				channelMapping = canonMapping
			}
		}
	}
	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	// 生图上游采用有界脱钩执行：用户并发槽位不随客户端提前断连释放，改由 defer 在上游真正完成后归还。
	userReleaseFunc, acquired := h.acquireResponsesUserSlotDetached(c, subject.UserID, subject.Concurrency, parsed.Stream, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, service.PlatformSeedream); err != nil {
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
		return
	}

	// 同步路径在此登记在途余额预留；异步任务已在 AsyncImageHandler.Submit 中预先登记并挂入 context，
	// reserveInflightBalance 会自动复用已有预留，既避免重复占额也保证同步/异步共享同一预留池。
	explicitSizeTier := ""
	if service.IsExplicitImageSizeHint(parsed.Size) {
		explicitSizeTier = strings.TrimSpace(parsed.Size)
	}
	inflightDone, inflightErr := reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, service.InflightEstimateRequest{
		Model:           routingModel,
		OriginalModel:   clientRequestModel,
		BodyBytes:       len(parsed.Prompt),
		Kind:            service.InflightEstimateImage,
		Units:           parsed.ExpectedOutput,
		InputImageCount: parsed.InputImages,
		SizeTier:        explicitSizeTier,
	})
	if inflightErr != nil {
		status, code, message, retryAfter := billingErrorDetails(inflightErr)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
		return
	}
	defer inflightDone()

	sessionHash := h.gatewayService.GenerateExplicitSessionHash(c, parsed.JSONBody)
	requestCtx := service.WithOpenAIProfitControlSuppressed(c.Request.Context())
	maxAccountSwitches := h.maxAccountSwitches
	if maxAccountSwitches <= 0 {
		maxAccountSwitches = 3
	}
	failedAccountIDs := make(map[int64]struct{})
	switchCount := 0
	var lastUpstreamErr *service.SeedreamUpstreamError
	var lastFwdErr error
	var accountReleaseFunc func()
	releaseAccount := func() {
		if accountReleaseFunc != nil {
			accountReleaseFunc()
			accountReleaseFunc = nil
		}
	}
	defer releaseAccount()

	writeSeedreamFailure := func(upstreamErr *service.SeedreamUpstreamError, fallbackErr error) {
		if streamStarted || (parsed.Stream && c.Writer.Written()) {
			status := http.StatusBadGateway
			msg := "Seedream upstream request failed"
			if upstreamErr != nil {
				status = upstreamErr.StatusCode
				if trimmed := strings.TrimSpace(string(upstreamErr.Body)); trimmed != "" {
					msg = trimmed
				}
			} else if fallbackErr != nil {
				msg = fallbackErr.Error()
			}
			if c.Writer.Size() > 0 {
				_, _ = c.Writer.Write([]byte("\n\n"))
			}
			h.handleStreamingAwareError(c, status, "upstream_error", msg, true)
			return
		}
		if !c.Writer.Written() {
			if upstreamErr != nil {
				h.gatewayService.WriteSeedreamUpstreamError(c, upstreamErr)
			} else {
				h.handleStreamingAwareError(c, http.StatusBadGateway, "upstream_error", "Seedream upstream request failed", false)
			}
		}
	}

	for {
		releaseAccount()
		if failoverClientGone(c) {
			return
		}
		selection, _, err := h.gatewayService.SelectAccountWithSchedulerForSeedream(
			requestCtx, apiKey.GroupID, sessionHash, routingModel, failedAccountIDs,
		)
		if err != nil || selection == nil || selection.Account == nil {
			// 重试过程中已触发过上游错误但候选账号耗尽时，透传最后一次上游错误并记录失败创作，
			// 避免单账号/小池部署下把真实 429/上游错误正文改写为本地 503。
			if lastFwdErr != nil {
				writeSeedreamFailure(lastUpstreamErr, lastFwdErr)
				h.recordSyncSeedreamCreationFailure(c, apiKey, parsed, clientRequestModel, time.Since(requestStart), lastFwdErr.Error())
				return
			}
			cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, clientRequestModel, routingModel, service.PlatformSeedream)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimited(c)
			}
			msg := cls.Message
			if !cls.ModelNotFound {
				msg = "No available Seedream accounts"
			}
			h.handleStreamingAwareError(c, cls.Status, cls.ErrType, msg, streamStarted)
			return
		}

		account := selection.Account
		setOpsSelectedAccount(c, account.ID, account.Platform)
		// Seedream 账号槽位采用脱钩释放（防客户端断连绕过并发限流），且传空 sessionHash
		// 避免在 Composite 分组下覆写共享 openai:<sessionHash> 文本粘性会话缓存。
		var slotResult openAISlotAcquireResult
		accountReleaseFunc, slotResult = h.acquireResponsesAccountSlotDetached(c, apiKey.GroupID, "", selection, parsed.Stream, &streamStarted, reqLog)
		if slotResult == openAISlotAcquireProfitVetoed {
			failedAccountIDs[account.ID] = struct{}{}
			if switchCount < maxAccountSwitches {
				switchCount++
				continue
			}
			if lastFwdErr != nil {
				writeSeedreamFailure(lastUpstreamErr, lastFwdErr)
				h.recordSyncSeedreamCreationFailure(c, apiKey, parsed, clientRequestModel, time.Since(requestStart), lastFwdErr.Error())
				return
			}
			h.handleStreamingAwareError(c, http.StatusServiceUnavailable, "overloaded_error", "No available Seedream accounts", streamStarted)
			return
		}
		if slotResult != openAISlotAcquireOK {
			return
		}

		writtenBeforeForward := c.Writer.Written()
		sizeBeforeForward := max(0, c.Writer.Size())
		result, fwdErr := h.gatewayService.ForwardSeedream(requestCtx, c, account, parsed, channelMapping.MappedModel)
		upstreamWrote := (c.Writer.Written() && !writtenBeforeForward) || (max(0, c.Writer.Size()) > sizeBeforeForward)
		if parsed.Stream && upstreamWrote {
			streamStarted = true
		}
		if fwdErr != nil {
			var upstreamErr *service.SeedreamUpstreamError
			retryable := isRetryableSeedreamError(fwdErr)
			if errors.As(fwdErr, &upstreamErr) {
				retryable = upstreamErr.Retryable
			}
			// 仅当本次上游尚未写出任何响应头或字节（即便排队期发过本地 : ping 心跳）时才允许换号重试，
			// 严禁在上游已写出半截 SSE 流后换号粘连第二个账号的响应流。
			canRetryAfterWrite := !upstreamWrote && (!c.Writer.Written() || streamStarted) && (result == nil || result.ImageCount == 0)
			if switchCount < maxAccountSwitches && retryable && canRetryAfterWrite && !failoverClientGone(c) {
				lastUpstreamErr = upstreamErr
				lastFwdErr = fwdErr
				failedAccountIDs[account.ID] = struct{}{}
				switchCount++
				continue
			}
			releaseAccount()
			// 流式已向客户端交付图片后发生中断时，仍为已交付图片完成记账与创作记录落库，避免漏扣。
			if result != nil && result.ImageCount > 0 {
				channelFields := clientRequestedUsageFields(c, channelMapping, requestModel, result.UpstreamModel)
				h.recordSyncSeedreamCreationSuccess(c, apiKey, account, parsed, channelFields, clientRequestModel, result)
				h.submitSeedreamUsageRecord(c, apiKey, account, subscription, channelFields, result, requestStart)
				return
			}
			writeSeedreamFailure(upstreamErr, fwdErr)
			h.recordSyncSeedreamCreationFailure(c, apiKey, parsed, clientRequestModel, time.Since(requestStart), formatSeedreamCreationFailureMessage(upstreamErr, fwdErr))
			return
		}

		releaseAccount()

		// 上游明确返回 0 张生成图（如逐图审核拦截）时不记成功创作、不按图片扣费。
		if result == nil || (result.ImageCount <= 0 && len(result.MediaAssets) == 0) {
			h.recordSyncSeedreamCreationFailure(c, apiKey, parsed, clientRequestModel, time.Since(requestStart), "upstream returned 0 generated images")
			return
		}

		// 异步写入创作记录（纯内存构造，绝不阻塞网关返回）
		channelFields := clientRequestedUsageFields(c, channelMapping, requestModel, result.UpstreamModel)
		h.recordSyncSeedreamCreationSuccess(c, apiKey, account, parsed, channelFields, clientRequestModel, result)
		h.submitSeedreamUsageRecord(c, apiKey, account, subscription, channelFields, result, requestStart)
		return
	}
}

func (h *OpenAIGatewayHandler) submitSeedreamUsageRecord(
	c *gin.Context,
	apiKey *service.APIKey,
	account *service.Account,
	subscription *service.UserSubscription,
	channelFields service.ChannelUsageFields,
	result *service.OpenAIForwardResult,
	requestStart time.Time,
) {
	if result == nil || result.ImageCount <= 0 {
		return
	}
	h.recordAsyncCreationEffectiveRate(c, apiKey, account, channelFields, result)
	userAgent := c.GetHeader("User-Agent")
	clientIP := ip.GetClientIP(c)
	inboundEndpoint := GetInboundEndpoint(c)
	upstreamEndpoint := "/api/v3/images/generations"
	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	sessionID := service.ExtractClientSessionID(c)
	usageInput := &service.OpenAIRecordUsageInput{
		Result:             result,
		APIKey:             apiKey,
		User:               apiKey.User,
		Account:            account,
		Subscription:       subscription,
		InboundEndpoint:    inboundEndpoint,
		UpstreamEndpoint:   upstreamEndpoint,
		UserAgent:          userAgent,
		IPAddress:          clientIP,
		PricingAt:          requestStart,
		APIKeyService:      h.apiKeyService,
		QuotaPlatform:      quotaPlatform,
		ChannelUsageFields: channelFields,
		SessionID:          sessionID,
	}
	h.submitMandatoryUsageRecordTask(c.Request.Context(), func(ctx context.Context) {
		if err := h.gatewayService.RecordUsage(ctx, usageInput); err != nil {
			logger.L().Error("seedream.record_usage_failed", zap.Error(err), zap.Int64("api_key_id", apiKey.ID))
		}
	})
}

func isRetryableSeedreamError(err error) bool {
	if err == nil {
		return false
	}
	var upstreamErr *service.SeedreamUpstreamError
	if errors.As(err, &upstreamErr) {
		return upstreamErr.Retryable
	}
	var failoverErr *service.UpstreamFailoverError
	if errors.As(err, &failoverErr) {
		return true
	}
	return !strings.Contains(err.Error(), "seedream upstream status 4")
}

func formatSeedreamCreationFailureMessage(upstreamErr *service.SeedreamUpstreamError, fwdErr error) string {
	if upstreamErr != nil && len(upstreamErr.Body) > 0 {
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(upstreamErr.Body, &envelope) == nil {
			code := strings.TrimSpace(envelope.Error.Code)
			msg := strings.TrimSpace(envelope.Error.Message)
			if msg == "" {
				msg = strings.TrimSpace(envelope.Message)
			}
			if code != "" && msg != "" {
				return fmt.Sprintf("HTTP %d (%s): %s", upstreamErr.StatusCode, code, msg)
			}
			if msg != "" {
				return fmt.Sprintf("HTTP %d: %s", upstreamErr.StatusCode, msg)
			}
		}
	}
	if fwdErr != nil {
		return fwdErr.Error()
	}
	return "seedream generation failed"
}

func (h *OpenAIGatewayHandler) recordSyncSeedreamCreationSuccess(
	c *gin.Context,
	apiKey *service.APIKey,
	account *service.Account,
	parsed *service.SeedreamParsedRequest,
	channelFields service.ChannelUsageFields,
	clientRequestModel string,
	result *service.OpenAIForwardResult,
) {
	if h == nil || h.creationService == nil || apiKey == nil || result == nil {
		return
	}
	// 异步生图任务执行时由 AsyncImageHandler 统一更新同一条 task_id 记录，避免重复新建。
	if taskID, exists := c.Get(asyncCreationTaskIDContextKey); exists {
		if s, ok := taskID.(string); ok && strings.TrimSpace(s) != "" {
			return
		}
	}
	now := time.Now().UTC()
	durMs := int(result.Duration.Milliseconds())
	size := result.ImageOutputSize
	if size == "" {
		size = result.ImageSize
	}
	rate := 1.0
	if apiKey.Group != nil {
		if h.gatewayService != nil {
			rateCtx, rateCancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 2*time.Second)
			defer rateCancel()
			rate = h.gatewayService.ResolveImageUsageRateMultiplier(rateCtx, apiKey, account, channelFields, result)
		} else {
			candidates := service.UsageBillingModelCandidatesForResult(channelFields, result)
			rate = service.ResolveEffectiveImageRateMultiplier(apiKey.Group, apiKey.Group.RateMultiplier, candidates...)
		}
	}
	h.creationService.EnqueueCreate(&service.MediaCreationRecord{
		UserID:          apiKey.UserID,
		APIKeyID:        apiKey.ID,
		GroupID:         apiKey.GroupID,
		Platform:        service.PlatformSeedream,
		MediaType:       string(service.PlatformCategoryImage),
		Mode:            "sync",
		RequestID:       result.RequestID,
		RequestedModel:  clientRequestModel,
		UpstreamModel:   result.UpstreamModel,
		PromptSummary:   parsed.Prompt,
		Size:            size,
		InputImageCount: result.ImageInputCount,
		OutputCount:     result.ImageCount,
		Status:          service.MediaCreationStatusSucceeded,
		Progress:        100,
		Assets:          result.MediaAssets,
		DurationMs:      &durMs,
		RateMultiplier:  rate,
		CreatedAt:       now,
		UpdatedAt:       now,
		CompletedAt:     &now,
	})
}

func (h *OpenAIGatewayHandler) recordSyncSeedreamCreationFailure(
	c *gin.Context,
	apiKey *service.APIKey,
	parsed *service.SeedreamParsedRequest,
	clientRequestModel string,
	duration time.Duration,
	errMsg string,
) {
	if h == nil || h.creationService == nil || apiKey == nil {
		return
	}
	if taskID, exists := c.Get(asyncCreationTaskIDContextKey); exists {
		if s, ok := taskID.(string); ok && strings.TrimSpace(s) != "" {
			return
		}
	}
	now := time.Now().UTC()
	durMs := int(duration.Milliseconds())
	h.creationService.EnqueueCreate(&service.MediaCreationRecord{
		UserID:          apiKey.UserID,
		APIKeyID:        apiKey.ID,
		GroupID:         apiKey.GroupID,
		Platform:        service.PlatformSeedream,
		MediaType:       string(service.PlatformCategoryImage),
		Mode:            "sync",
		RequestedModel:  clientRequestModel,
		PromptSummary:   parsed.Prompt,
		Size:            parsed.Size,
		InputImageCount: parsed.InputImages,
		OutputCount:     0,
		Status:          service.MediaCreationStatusFailed,
		Progress:        0,
		DurationMs:      &durMs,
		ErrorMessage:    errMsg,
		CreatedAt:       now,
		UpdatedAt:       now,
		CompletedAt:     &now,
	})
}
