package service

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
)

// AsyncImageEstimateParams 描述异步生图提交阶段的预留估价入参。
type AsyncImageEstimateParams struct {
	Model           string
	OriginalModel   string
	SizeTier        string
	ImageCount      int
	InputImageCount int
	BodyBytes       int
}

// EstimateAsyncImageCost 使用图片最终计费路径估算异步任务需要软预留的金额。
func (s *OpenAIGatewayService) EstimateAsyncImageCost(ctx context.Context, apiKey *APIKey, model, sizeTier string, imageCount int) (float64, error) {
	return s.EstimateAsyncImageCostWithInputs(ctx, apiKey, model, sizeTier, imageCount, 0)
}

// EstimateAsyncImageCostWithInputs 支持将输入参考图张数一并纳入两段式图片计费余额预留估算。
func (s *OpenAIGatewayService) EstimateAsyncImageCostWithInputs(ctx context.Context, apiKey *APIKey, model, sizeTier string, imageCount, inputImageCount int) (float64, error) {
	return s.EstimateAsyncImageCostWithOriginalModel(ctx, apiKey, model, model, sizeTier, imageCount, inputImageCount)
}

// EstimateAsyncImageCostWithOriginalModel 在保留客户端原始公开模型名（例如 Composite 分组公开别名）的同时，
// 结合渠道映射模型、候选账号映射模型与自适应尺寸上界估算异步生图预留金额。
func (s *OpenAIGatewayService) EstimateAsyncImageCostWithOriginalModel(ctx context.Context, apiKey *APIKey, model, originalModel, sizeTier string, imageCount, inputImageCount int) (float64, error) {
	return s.EstimateAsyncImageCostWithRequest(ctx, apiKey, AsyncImageEstimateParams{
		Model:           model,
		OriginalModel:   originalModel,
		SizeTier:        sizeTier,
		ImageCount:      imageCount,
		InputImageCount: inputImageCount,
	})
}

// EstimateAsyncImageCostWithRequest 按实际生效的计费模式（Token 价卡或按张/像素区间价卡）估算异步生图共享预留金额。
func (s *OpenAIGatewayService) EstimateAsyncImageCostWithRequest(ctx context.Context, apiKey *APIKey, params AsyncImageEstimateParams) (float64, error) {
	if s == nil || s.billingService == nil {
		return 0, errors.New("image billing service is unavailable")
	}
	if apiKey == nil || apiKey.User == nil || apiKey.Group == nil {
		return 0, errors.New("image billing identity is unavailable")
	}
	model := strings.TrimSpace(params.Model)
	billingModel := model
	origModel := strings.TrimSpace(params.OriginalModel)
	if origModel == "" {
		origModel = billingModel
	}
	imageCount := params.ImageCount
	if billingModel == "" || imageCount <= 0 {
		return 0, errors.New("image estimate input is invalid")
	}
	var billingSource string
	var channelMappedModel string
	routingModel := billingModel
	if apiKey.GroupID != nil {
		mapping := s.ResolveChannelMapping(ctx, *apiKey.GroupID, billingModel)
		if !mapping.Mapped {
			if canonical := ResolveSeedreamModelAlias(billingModel); canonical != billingModel {
				if canonMapping := s.ResolveChannelMapping(ctx, *apiKey.GroupID, canonical); canonMapping.Mapped {
					mapping = canonMapping
				} else if !s.hasExplicitImagePricing(ctx, billingModel, apiKey) {
					billingModel = canonical
				}
			}
		}
		billingSource = mapping.BillingModelSource
		if mapping.Mapped {
			if mapped := strings.TrimSpace(mapping.MappedModel); mapped != "" {
				channelMappedModel = mapped
				routingModel = mapped
				if mapping.BillingModelSource != BillingModelSourceRequested || !s.hasExplicitImagePricing(ctx, billingModel, apiKey) {
					billingModel = mapped
					if !s.hasExplicitImagePricing(ctx, billingModel, apiKey) {
						if canonical := ResolveSeedreamModelAlias(billingModel); canonical != billingModel {
							billingModel = canonical
						}
					}
				}
			}
		}
	} else if !s.hasExplicitImagePricing(ctx, billingModel, apiKey) {
		if canonical := ResolveSeedreamModelAlias(billingModel); canonical != billingModel {
			billingModel = canonical
		}
	}

	pricingAt := time.Now()
	baseMultiplier := 1.0
	if s.cfg != nil {
		baseMultiplier = s.cfg.Default.RateMultiplier
	}
	if apiKey.GroupID != nil {
		baseMultiplier = s.ResolveUserGroupRateMultiplier(ctx, apiKey.User.ID, *apiKey.GroupID, apiKey.Group.RateMultiplier)
	}
	defaultTextMultiplier, defaultImageMultiplier := computePeakAwareMultipliers(apiKey, baseMultiplier, pricingAt)
	normalizedInputs := max(0, params.InputImageCount)
	sizeTier := params.SizeTier
	explicitSize := IsExplicitImageSizeHint(sizeTier)
	tierCandidates := []string{strings.TrimSpace(sizeTier)}
	if !explicitSize {
		tierCandidates = []string{"1K", "1.5K", "2K", "3K", "4K"}
	}
	hasUnconfiguredGroupTier := false
	for _, tier := range []string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K} {
		if !apiKeyHasConfiguredImagePrice(apiKey, tier) {
			hasUnconfiguredGroupTier = true
			break
		}
	}
	deps := s.inflightEstimateDeps()
	targetPlat, _ := ResolvedTargetPlatformFromContext(ctx)
	isSeedreamGroup := apiKey.Group.Platform == PlatformSeedream || targetPlat == PlatformSeedream

	resolveCandidateRates := func(effectiveModel, upstreamCandidate string) (float64, float64) {
		rateCands := usageModelRateCandidates(
			effectiveModel,
			billingSource,
			origModel,
			channelMappedModel,
			upstreamCandidate,
			model,
			apiKey.Group,
		)
		if ov, ok := apiKey.Group.LookupModelRateMultiplier(rateCands...); ok {
			return ov, ov
		}
		imgMult := ResolveEffectiveMediaRateMultiplier(apiKey.Group, defaultImageMultiplier, rateCands...)
		return defaultTextMultiplier, imgMult
	}

	calc := func(targetModel string, textMult, imageMult float64) (float64, bool) {
		resolved := s.resolveOpenAIChannelPricing(ctx, targetModel, apiKey)
		// 未开启分组按张覆盖且命中分组/渠道 Token 价卡时，最终结算按 Token 计费，预留须同步走 Token 估算。
		if !imageCountBillingEnabled(apiKey) && resolved != nil &&
			(resolved.Source == PricingSourceGroup || resolved.Source == PricingSourceChannel) &&
			resolved.Mode == BillingModeToken {
			est := deps.estimateOneFixedRates(ctx, apiKey, targetModel, InflightEstimateRequest{
				Model:           model,
				OriginalModel:   origModel,
				BodyBytes:       params.BodyBytes,
				Kind:            InflightEstimateImage,
				Units:           imageCount,
				InputImageCount: normalizedInputs,
			}, textMult, imageMult)
			if !math.IsNaN(est) && !math.IsInf(est, 0) && est >= 0 {
				return est, true
			}
		}

		var maxCost float64
		var anyValid bool
		isSeedreamModel := isSeedreamGroup ||
			(resolved != nil && resolved.channelPricing != nil && resolved.channelPricing.Platform == PlatformSeedream)
		for _, candidateSize := range tierCandidates {
			normalizedTier := normalizeImageCostSizeTier(candidateSize)
			if isSeedreamModel {
				normalizedTier = NormalizeSeedreamSizeTier(candidateSize)
			}
			var outputSizes []string
			if explicitSize && ParseImageSizePixels(candidateSize) > 0 {
				repeatCount := min(imageCount, 200)
				outputSizes = make([]string, repeatCount)
				for i := range outputSizes {
					outputSizes[i] = candidateSize
				}
			}
			c := s.calculateOpenAIImageCost(ctx, targetModel, apiKey, &OpenAIForwardResult{
				ImageCount:       imageCount,
				ImageInputCount:  normalizedInputs,
				ImageSize:        normalizedTier,
				ImageOutputSizes: outputSizes,
			}, imageMult)
			if c == nil || math.IsNaN(c.ActualCost) || math.IsInf(c.ActualCost, 0) || c.ActualCost < 0 {
				continue
			}
			anyValid = true
			if c.ActualCost > maxCost {
				maxCost = c.ActualCost
			}
		}
		// 省略尺寸或 adaptive 时遍历价卡全部区间与默认单价取上界，防止任意自定义像素区间漏网低估。
		if !explicitSize && resolved != nil &&
			(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage) &&
			(resolved.Source == PricingSourceGroup || (resolved.Source == PricingSourceChannel && hasUnconfiguredGroupTier)) {
			perImg := maxPerRequestPrice(resolved)
			inputCost := calculateImageInputCost(resolved, normalizedInputs)
			totalBase := perImg*float64(imageCount) + inputCost
			actualCost := totalBase * imageMult
			if !math.IsNaN(actualCost) && !math.IsInf(actualCost, 0) && actualCost >= 0 {
				anyValid = true
				if actualCost > maxCost {
					maxCost = actualCost
				}
			}
		}
		return maxCost, anyValid
	}

	textMult, imageMultiplier := resolveCandidateRates(billingModel, routingModel)
	best, ok := calc(billingModel, textMult, imageMultiplier)
	if !ok {
		return 0, errors.New("image cost estimate is invalid")
	}
	if origModel != "" && !strings.EqualFold(origModel, billingModel) {
		origTextMult := defaultTextMultiplier
		origMult := defaultImageMultiplier
		if ov, found := apiKey.Group.LookupModelRateMultiplier(origModel, ResolveSeedreamModelAlias(origModel)); found {
			origTextMult, origMult = ov, ov
		}
		if s.hasExplicitImagePricing(ctx, origModel, apiKey) {
			if est, ok := calc(origModel, origTextMult, origMult); ok && est > best {
				best = est
			}
		} else if !isExplicitChannelCrossModelRename(origModel, channelMappedModel) || billingSource == BillingModelSourceRequested {
			if origMult > imageMultiplier || origTextMult > textMult {
				if est, ok := calc(billingModel, origTextMult, origMult); ok && est > best {
					best = est
				}
			}
		}
	}

	// 当分组配置了模型独立倍率或属于 composite 分组时，按候选账号级映射模型（如火山 ep-*）
	// 保守复算异步估算上限，确保准入预留与最终结算倍率及价卡保持一致。
	hasModelRateOverrides := len(apiKey.Group.ModelRateMultipliers) > 0
	isComposite := apiKey.Group.Platform == PlatformComposite
	if hasModelRateOverrides || isComposite {
		if deps.canLookupAccountMappedModels() {
			mappedModels := deps.lookupAccountMappedModels(
				ctx, apiKey,
				routingModel, ResolveSeedreamModelAlias(routingModel), billingModel,
			)
			if len(mappedModels) > 0 {
				maxMappedOverride := -1.0
				for _, mm := range mappedModels {
					if s.hasExplicitImagePricing(ctx, mm, apiKey) {
						mmTextMult, mmMult := resolveCandidateRates(mm, mm)
						if est, ok := calc(mm, mmTextMult, mmMult); ok && est > best {
							best = est
						}
					}
					if hasModelRateOverrides {
						if ov, found := apiKey.Group.LookupModelRateMultiplier(mm); found && ov > maxMappedOverride {
							maxMappedOverride = ov
						}
					}
				}
				if maxMappedOverride >= 0 {
					if est, ok := calc(billingModel, maxMappedOverride, maxMappedOverride); ok && est > best {
						best = est
					}
					if origModel != "" && !strings.EqualFold(origModel, billingModel) && s.hasExplicitImagePricing(ctx, origModel, apiKey) {
						if est, ok := calc(origModel, maxMappedOverride, maxMappedOverride); ok && est > best {
							best = est
						}
					}
				}
			}
		}
	}
	return best, nil
}

func (s *OpenAIGatewayService) hasExplicitImagePricing(ctx context.Context, model string, apiKey *APIKey) bool {
	if resolved := s.resolveOpenAIChannelPricing(ctx, model, apiKey); resolved != nil &&
		(resolved.Source == PricingSourceGroup || resolved.Source == PricingSourceChannel) {
		return true
	}
	if s.billingService != nil && s.billingService.pricingService != nil {
		if pricing := s.billingService.pricingService.GetModelPricing(model); pricing != nil && pricing.OutputCostPerImage > 0 {
			return true
		}
	}
	return false
}

func collectAccountMappedModelCandidates(
	ctx context.Context,
	lookup func(ctx context.Context, apiKey *APIKey, model string) []string,
	apiKey *APIKey,
	queryModels ...string,
) []string {
	if lookup == nil {
		return nil
	}
	var (
		seenQueries map[string]struct{}
		seenMapped  map[string]struct{}
		out         []string
	)
	for _, q := range queryModels {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		if seenQueries == nil {
			seenQueries = make(map[string]struct{}, len(queryModels))
		}
		if _, dup := seenQueries[q]; dup {
			continue
		}
		seenQueries[q] = struct{}{}
		for _, mm := range lookup(ctx, apiKey, q) {
			mm = strings.TrimSpace(mm)
			if mm == "" {
				continue
			}
			if seenMapped == nil {
				seenMapped = make(map[string]struct{})
			}
			if _, dup := seenMapped[mm]; dup {
				continue
			}
			seenMapped[mm] = struct{}{}
			out = append(out, mm)
		}
	}
	return out
}
