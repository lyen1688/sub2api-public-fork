package service

import (
	"math"
	"strconv"
	"strings"
)

// Seedream 像素档位上限常量（支持将 1K 与 1.5K 拆分为独立四档区别定价，同时兼容火山官方三档合并定价）：
//   - P <= 1.40M -> 1K（如 1024x1024、1280x720、1344x768）
//   - 1.40M < P <= 2.61M -> 1.5K（如 1536x1024、1920x1080、2048x1152、1600x1600）
//   - 2.61M < P <= 4.63M -> 2K（如 2048x2048、2496x1664、2560x1440）
//   - 4.63M < P <= 8.30M -> 3K（如 3072x3072、3840x2160；无上限档位同时覆盖更高像素）
const (
	SeedreamPixels1KMax   int64 = 1_400_000
	SeedreamPixels1_5KMax int64 = 2_610_000
	SeedreamPixels2KMax   int64 = 4_630_000
	SeedreamPixels3KMax   int64 = 8_300_000

	// Seedream 5.5 代码级默认兜底单价（CNY 积分口径，仅在未配置分组/渠道价卡时启用防漏扣兜底）
	defaultSeedream55InputImagePrice = 0.05
	defaultSeedream55Output1KPrice   = 0.13
	defaultSeedream55Output1_5KPrice = 0.18
	defaultSeedream55Output2KPrice   = 0.23
	defaultSeedream55Output3KPrice   = 0.52
)

// IsExplicitImageSizeHint 判断请求传入的 size 是否为显式固定尺寸（而非空、"auto"、"adaptive"）。
// 当调用方省略 size 或传入自适应尺寸时，在途余额预留应按全档最高价保守锁额，防止拆层/组图返回高档像素透支余额。
func IsExplicitImageSizeHint(rawSize string) bool {
	trimmed := strings.TrimSpace(rawSize)
	if trimmed == "" {
		return false
	}
	switch strings.ToLower(trimmed) {
	case "auto", "adaptive":
		return false
	default:
		return true
	}
}

func isKnownExtendedImageTier(tier string) bool {
	switch strings.TrimSpace(strings.ToUpper(tier)) {
	case "1K", "1.5K", "2K", "3K", "4K":
		return true
	default:
		return false
	}
}

// PersistableUsageLogImageSize 将内存计费尺寸转换为满足 PostgreSQL usage_logs_image_billing_size_check
// 约束（仅允许 '1K' | '2K' | '4K' | 'mixed'）的持久化值，同时将精确的 1.5K/3K 档位无损保存在 JSONB breakdown 中。
// 零 DDL 变更即可在查询时通过 RestoreUsageLogDisplayImageSize 100% 还原显示 1K / 1.5K / 2K / 3K。
func PersistableUsageLogImageSize(rawSize string, breakdown map[string]int, imageCount int) (*string, map[string]int) {
	trimmedRaw := strings.TrimSpace(rawSize)
	if imageCount <= 0 {
		return optionalTrimmedStringPtr(trimmedRaw), breakdown
	}

	knownTierCount := 0
	for k, v := range breakdown {
		if v > 0 && isKnownExtendedImageTier(k) {
			knownTierCount++
		}
	}

	normalizedTier := ""
	if trimmedRaw != "" && !strings.EqualFold(trimmedRaw, "mixed") {
		normalizedTier = normalizeImageCostSizeTier(trimmedRaw)
	}

	if knownTierCount == 0 && (normalizedTier == "1.5K" || normalizedTier == "3K") {
		cloned := make(map[string]int, len(breakdown)+1)
		for k, v := range breakdown {
			cloned[k] = v
		}
		cloned[normalizedTier] = imageCount
		breakdown = cloned
		knownTierCount = 1
	}

	var persisted string
	switch {
	case knownTierCount > 1 || strings.EqualFold(trimmedRaw, "mixed"):
		persisted = "mixed"
	case normalizedTier != "":
		persisted = legacyThreeTierImageSize(normalizedTier)
	default:
		persisted = ImageBillingSize2K
	}
	if persisted != ImageBillingSize1K && persisted != ImageBillingSize2K && persisted != ImageBillingSize4K && persisted != "mixed" {
		persisted = ImageBillingSize2K
	}
	return &persisted, breakdown
}

// RestoreUsageLogDisplayImageSize 在 API 响应层从 JSONB breakdown 无损还原精确显示尺寸（如 "1.5K"、"3K"）。
// 忽略 breakdown 中的非尺寸元数据键（如 "image_cache_read_tokens"），对历史无 breakdown 的记录保持原值不变。
func RestoreUsageLogDisplayImageSize(storedSize *string, breakdown map[string]int) *string {
	if len(breakdown) == 0 {
		return storedSize
	}
	singleTier := ""
	tierCount := 0
	for k, v := range breakdown {
		if v <= 0 || !isKnownExtendedImageTier(k) {
			continue
		}
		tierCount++
		singleTier = strings.ToUpper(strings.TrimSpace(k))
	}
	if tierCount > 1 {
		mixed := "mixed"
		return &mixed
	}
	if tierCount == 1 && singleTier != "" {
		return &singleTier
	}
	return storedSize
}

// hasImagePixelIntervals 判断图片计费层级中是否存在配置了总像素区间（min_tokens > 0 或 max_tokens != nil）的条目。
// 历史仅按分辨率标签（1K/2K/4K）配置的渠道所有区间均为 min_tokens=0 且 max_tokens=nil，返回 false，完全保持旧行为。
func hasImagePixelIntervals(tiers []PricingInterval) bool {
	for i := range tiers {
		if tiers[i].MinTokens > 0 || tiers[i].MaxTokens != nil {
			return true
		}
	}
	return false
}

// ParseImageSizePixels 将尺寸字符串解析为单张图片的总像素数 P = width * height。
// 同时支持精确像素（如 "2496x1664"、"2048×2048"）与标准分辨率档位名（"1K"、"1.5K"、"2K"、"3K"、"4K"），
// 用于响应逐张精算与请求前在途预估。
func ParseImageSizePixels(size string) int {
	trimmed := strings.TrimSpace(size)
	if trimmed == "" {
		return 0
	}
	upper := strings.ToUpper(trimmed)
	switch upper {
	case "1K":
		return 1024 * 1024 // 1,048,576 (<= 2.61M)
	case "1.5K":
		return 1536 * 1536 // 2,359,296 (<= 2.61M)
	case "2K":
		return 2048 * 2048 // 4,194,304 (2.61M < P <= 4.63M)
	case "3K":
		return 3840 * 2160 // 8,294,400 (4.63M < P <= 8.30M)
	case "4K":
		return 4096 * 4096 // 16,777,216 (> 8.30M)
	}
	normalized := strings.ReplaceAll(strings.ToLower(trimmed), "×", "x")
	parts := strings.Split(normalized, "x")
	if len(parts) != 2 {
		return 0
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 || w > math.MaxInt/h {
		return 0
	}
	return w * h
}

// matchImagePixelTierPrice 在显式配置了像素上下限的层级中按左开右闭区间 (MinTokens, MaxTokens] 匹配单张输出图价格。
// 若所有像素区间均有有限上界且实际像素超出最大上界（例如 >8.30M 的 4K 图），兜底返回最高档价格，避免倒挂回落默认 2K 价。
func matchImagePixelTierPrice(tiers []PricingInterval, pixels int) (float64, bool) {
	if pixels <= 0 {
		return 0, false
	}
	var (
		highestUpper int
		highestPrice float64
		hasBounded   bool
	)
	for i := range tiers {
		iv := &tiers[i]
		if iv.MinTokens == 0 && iv.MaxTokens == nil {
			continue
		}
		if iv.PerRequestPrice == nil {
			continue
		}
		if pixels > iv.MinTokens && (iv.MaxTokens == nil || pixels <= *iv.MaxTokens) {
			return *iv.PerRequestPrice, true
		}
		if iv.MaxTokens != nil && (!hasBounded || *iv.MaxTokens > highestUpper) {
			highestUpper = *iv.MaxTokens
			highestPrice = *iv.PerRequestPrice
			hasBounded = true
		}
	}
	if hasBounded && pixels > highestUpper {
		return highestPrice, true
	}
	return 0, false
}

// normalizeImageCostSizeTier 保留扩展分辨率标签（1K/1.5K/2K/3K/4K），
// 避免传统 1K/2K/4K 归一化函数误将 1.5K 或 3K 改写为 2K。
func normalizeImageCostSizeTier(size string) string {
	upper := strings.TrimSpace(strings.ToUpper(size))
	switch upper {
	case "1K", "1.5K", "2K", "3K", "4K":
		return upper
	}
	return NormalizeImageBillingTierOrDefault(size)
}

// legacyThreeTierImageSize 将 Seedream 扩展尺寸标签映射回传统三档（1K/2K/4K），
// 仅用于未启用渠道/分组两段价卡时的传统分组三档图价（image_price_1k/2k/4k）与 CalculateImageCost。
// 映射规则：1.5K -> 1K（第一档），3K -> 4K（第三档），其余标签保持原值。
func legacyThreeTierImageSize(sizeTier string) string {
	switch strings.TrimSpace(strings.ToUpper(sizeTier)) {
	case "1.5K":
		return ImageBillingSize1K
	case "3K":
		return ImageBillingSize4K
	default:
		return sizeTier
	}
}

// calculateImageInputCost 计算输入参考图费用：max(0, inputImageCount - FreeInputImageCount) × PerInputImagePrice。
// 供两段式生图结算与同步/在途余额预留共用，确保输入图扣费与预留口径一致。
func calculateImageInputCost(resolved *ResolvedPricing, inputImageCount int) float64 {
	if resolved == nil || resolved.PerInputImagePrice == nil || *resolved.PerInputImagePrice <= 0 || inputImageCount <= 0 {
		return 0
	}
	freeCount := 0
	if resolved.FreeInputImageCount != nil && *resolved.FreeInputImageCount > 0 {
		freeCount = *resolved.FreeInputImageCount
	}
	billableInputs := inputImageCount - freeCount
	if billableInputs <= 0 {
		return 0
	}
	return float64(billableInputs) * (*resolved.PerInputImagePrice)
}

func isSeedreamImageBilling(resolved *ResolvedPricing, input CostInput) bool {
	if resolved != nil && resolved.channelPricing != nil && resolved.channelPricing.Platform == PlatformSeedream {
		return true
	}
	if input.Group != nil && input.Group.Platform == PlatformSeedream {
		return true
	}
	return false
}

func resolveSingleImageOutputPrice(
	resolved *ResolvedPricing,
	resolver *ModelPricingResolver,
	rawSize string,
	fallbackUnitPrice float64,
	usePixelTiers bool,
	isSeedream bool,
) float64 {
	if resolved == nil {
		return fallbackUnitPrice
	}
	// 1. 优先按总像素区间 (min, max] 精准匹配（支持 1:1 对齐官方像素档位及图层拆分不同尺寸）
	if usePixelTiers {
		if px := ParseImageSizePixels(rawSize); px > 0 {
			if p, ok := matchImagePixelTierPrice(resolved.RequestTiers, px); ok {
				return p
			}
		}
	}
	// 2. 回退到分辨率标签匹配：Seedream 走总像素分档（含 1.5K/3K 兼容回退），
	//    非 Seedream 平台（如 OpenAI 1536x1024 -> 2K）严格保留原有最长边分档规则，避免回归。
	if resolver != nil && strings.TrimSpace(rawSize) != "" {
		if isSeedream {
			tier := NormalizeSeedreamSizeTier(rawSize)
			if p, ok := resolver.LookupRequestTierPrice(resolved, tier); ok {
				return p
			}
			switch tier {
			case "1.5K":
				if p, ok := resolver.LookupRequestTierPrice(resolved, "1K"); ok {
					return p
				}
			case "1K":
				if p, ok := resolver.LookupRequestTierPrice(resolved, "1.5K"); ok {
					return p
				}
			case "3K":
				if p, ok := resolver.LookupRequestTierPrice(resolved, "4K"); ok {
					return p
				}
			case "4K":
				if p, ok := resolver.LookupRequestTierPrice(resolved, "3K"); ok {
					return p
				}
			}
		} else {
			tier := NormalizeImageBillingTierOrDefault(rawSize)
			if p, ok := resolver.LookupRequestTierPrice(resolved, tier); ok {
				return p
			}
		}
	}
	return fallbackUnitPrice
}

// calculateTwoStageImageCost 计算图片模式两段式/像素分层/多图层逐张汇总费用：
//   - 输入图费用 = max(0, InputImageCount - FreeInputImageCount) × PerInputImagePrice
//   - 输出图费用：
//   - 当存在每张输出图的实际尺寸列表 OutputImageSizes 时，逐张按总像素区间（或平台对应分辨率标签）累加，
//     精确支持 Seedream 5.5 / 5.0 Pro 图层拆分场景下各图层归属不同分辨率档位的计费规则；
//   - 否则按 SizeTier（像素区间优先，其次标签/默认价）× OutputImageCount 计算。
//   - 文本提示词 token 不计费。
func calculateTwoStageImageCost(resolved *ResolvedPricing, input CostInput, fallbackUnitPrice float64, outputUnits float64) *CostBreakdown {
	usePixelTiers := resolved != nil && hasImagePixelIntervals(resolved.RequestTiers)
	isSeedream := isSeedreamImageBilling(resolved, input)

	var outputCost float64
	if outputUnits > 0 {
		if len(input.OutputImageSizes) > 0 {
			maxItems := int(math.Floor(outputUnits))
			if maxItems <= 0 {
				maxItems = len(input.OutputImageSizes)
			}
			used := min(len(input.OutputImageSizes), maxItems)
			for i := 0; i < used; i++ {
				outputCost += resolveSingleImageOutputPrice(resolved, input.Resolver, input.OutputImageSizes[i], fallbackUnitPrice, usePixelTiers, isSeedream)
			}
			if remaining := outputUnits - float64(used); remaining > 0 {
				remUnitPrice := resolveSingleImageOutputPrice(resolved, input.Resolver, input.SizeTier, fallbackUnitPrice, usePixelTiers, isSeedream)
				outputCost += remUnitPrice * remaining
			}
		} else {
			effectiveUnitPrice := resolveSingleImageOutputPrice(resolved, input.Resolver, input.SizeTier, fallbackUnitPrice, usePixelTiers, isSeedream)
			outputCost = effectiveUnitPrice * outputUnits
		}
	}

	inputImageCost := calculateImageInputCost(resolved, input.InputImageCount)

	totalCost := inputImageCost + outputCost
	rate := input.RateMultiplier
	if rate < 0 {
		rate = 0
	}
	actualCost := totalCost * rate

	return &CostBreakdown{
		ImageInputCost:  inputImageCost,
		ImageOutputCost: outputCost,
		TotalCost:       totalCost,
		ActualCost:      actualCost,
	}
}

// defaultSeedreamImageResolvedPricing 在未配置分组/渠道显式模型价卡时，
// 为 Seedream 5.5（含短别名及纯 seedream 分组下的 ep-* 接入点）提供内置两段式默认价卡。
func defaultSeedreamImageResolvedPricing(apiKey *APIKey, candidateModels ...string) *ResolvedPricing {
	matched := false
	for _, raw := range candidateModels {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if isSeedream55Model(trimmed) {
			matched = true
			break
		}
	}
	if !matched && apiKey != nil && apiKey.Group != nil && apiKey.Group.Platform == PlatformSeedream {
		for _, raw := range candidateModels {
			lower := strings.ToLower(strings.TrimSpace(raw))
			if strings.HasPrefix(lower, "ep-") {
				matched = true
				break
			}
		}
	}
	if !matched {
		return nil
	}

	inPrice := defaultSeedream55InputImagePrice
	p1k := defaultSeedream55Output1KPrice
	p15k := defaultSeedream55Output1_5KPrice
	p2k := defaultSeedream55Output2KPrice
	p3k := defaultSeedream55Output3KPrice
	max1k := int(SeedreamPixels1KMax)
	max15k := int(SeedreamPixels1_5KMax)
	max2k := int(SeedreamPixels2KMax)

	return &ResolvedPricing{
		Mode:                   BillingModeImage,
		Source:                 PricingSourceFallback,
		DefaultPerRequestPrice: p2k,
		PerInputImagePrice:     &inPrice,
		RequestTiers: []PricingInterval{
			{MinTokens: 0, MaxTokens: &max1k, TierLabel: "1K", PerRequestPrice: &p1k},
			{MinTokens: max1k, MaxTokens: &max15k, TierLabel: "1.5K", PerRequestPrice: &p15k},
			{MinTokens: max15k, MaxTokens: &max2k, TierLabel: "2K", PerRequestPrice: &p2k},
			{MinTokens: max2k, MaxTokens: nil, TierLabel: "3K", PerRequestPrice: &p3k},
		},
		channelPricing: &ChannelModelPricing{
			Platform:    PlatformSeedream,
			BillingMode: BillingModeImage,
		},
	}
}

func calculateDefaultSeedreamImageCost(
	apiKey *APIKey,
	billingModel string,
	resultModel string,
	sizeTier string,
	imageCount int,
	inputImageCount int,
	outputImageSizes []string,
	multiplier float64,
) (*CostBreakdown, bool) {
	if imageCount <= 0 {
		return &CostBreakdown{BillingMode: string(BillingModeImage)}, true
	}
	resolved := defaultSeedreamImageResolvedPricing(apiKey, billingModel, resultModel)
	if resolved == nil {
		return nil, false
	}
	var group *Group
	if apiKey != nil {
		group = apiKey.Group
	}
	bd := calculateTwoStageImageCost(resolved, CostInput{
		Model:            billingModel,
		Group:            group,
		RequestCount:     imageCount,
		InputImageCount:  inputImageCount,
		OutputImageSizes: outputImageSizes,
		SizeTier:         sizeTier,
		RateMultiplier:   multiplier,
		Resolver:         &ModelPricingResolver{},
		Resolved:         resolved,
	}, resolved.DefaultPerRequestPrice, float64(imageCount))
	bd.BillingMode = string(BillingModeImage)
	return bd, true
}

func getDefaultSeedreamImagePrice(model string, imageSize string) (float64, bool) {
	if !isSeedream55Model(model) {
		return 0, false
	}
	switch NormalizeSeedreamSizeTier(imageSize) {
	case "1K":
		return defaultSeedream55Output1KPrice, true
	case "1.5K":
		return defaultSeedream55Output1_5KPrice, true
	case "2K":
		return defaultSeedream55Output2KPrice, true
	case "3K", "4K":
		return defaultSeedream55Output3KPrice, true
	default:
		return defaultSeedream55Output2KPrice, true
	}
}
