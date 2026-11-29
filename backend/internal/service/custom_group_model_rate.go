package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
)

// GroupRateRange 描述分组的有效倍率范围，用于创建密钥/分组徽章的区间展示（如 0.4x ~ 0.7x）。
type GroupRateRange struct {
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
	HasRange bool    `json:"has_range"`
}

const (
	maxGroupModelRateMultiplierEntries = 200
	maxGroupModelRateMultiplierValue   = 1000.0
)

// ValidateGroupModelRateMultipliers 校验分组模型独立倍率映射：
//   - 条目数不超过 200，模型名非空、长度 <= 200、不含通配符 '*'、忽略大小写不可重复；
//   - 倍率必须为有限实数且在 [0, 1000] 区间内（0 表示免费，封顶避免浮点乘法溢出 +Inf）。
func ValidateGroupModelRateMultipliers(in map[string]float64) error {
	if len(in) > maxGroupModelRateMultiplierEntries {
		return fmt.Errorf("model_rate_multipliers cannot exceed %d entries", maxGroupModelRateMultiplierEntries)
	}
	seenLower := make(map[string]string, len(in))
	for rawModel, rate := range in {
		model := strings.TrimSpace(rawModel)
		if model == "" {
			return errors.New("model_rate_multipliers contains an empty model name")
		}
		if len(model) > 200 {
			return fmt.Errorf("model_rate_multipliers model name %q exceeds 200 characters", model)
		}
		if strings.Contains(model, "*") {
			return fmt.Errorf("model_rate_multipliers model name %q does not support wildcard '*'", model)
		}
		lower := strings.ToLower(model)
		if prev, exists := seenLower[lower]; exists {
			return fmt.Errorf("model_rate_multipliers contains case-conflicting keys %q and %q", prev, model)
		}
		seenLower[lower] = model
		if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > maxGroupModelRateMultiplierValue {
			return fmt.Errorf("model_rate_multipliers[%q] must be a finite number in [0, %.0f]", model, maxGroupModelRateMultiplierValue)
		}
	}
	return nil
}

// NormalizeGroupModelRateMultipliers 规范化分组模型独立倍率映射（去空白、键统一转小写、去空表）。
func NormalizeGroupModelRateMultipliers(in map[string]float64) map[string]float64 {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]float64, len(in))
	for rawModel, rate := range in {
		model := strings.ToLower(strings.TrimSpace(rawModel))
		if model == "" || strings.Contains(model, "*") || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > maxGroupModelRateMultiplierValue {
			continue
		}
		out[model] = rate
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// CloneGroupModelRateMultipliers 返回深拷贝，避免缓存污染。
func CloneGroupModelRateMultipliers(in map[string]float64) map[string]float64 {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}

// LookupModelRateMultiplier 在分组模型独立倍率表中 O(1) 查找（优先原键，次选小写键，兼容旧未归一化数据）。
// 生产从 DB / 鉴权快照加载的分组（Hydrated=true）键已全部由 NormalizeGroupModelRateMultipliers 转为小写，
// 未命中时直接跳过线性遍历保持严格 O(1)；仅未归一化的内存测试对象回退 EqualFold 兼容。
func (g *Group) LookupModelRateMultiplier(candidateModels ...string) (float64, bool) {
	if g == nil || len(g.ModelRateMultipliers) == 0 {
		return 0, false
	}
	for _, raw := range candidateModels {
		model := strings.TrimSpace(raw)
		if model == "" {
			continue
		}
		if rate, ok := g.ModelRateMultipliers[model]; ok {
			if rate < 0 {
				return 0, true
			}
			return rate, true
		}
		if lower := strings.ToLower(model); lower != model {
			if rate, ok := g.ModelRateMultipliers[lower]; ok {
				if rate < 0 {
					return 0, true
				}
				return rate, true
			}
		}
		if g.Hydrated {
			continue
		}
		for k, rate := range g.ModelRateMultipliers {
			if strings.EqualFold(k, model) {
				if rate < 0 {
					return 0, true
				}
				return rate, true
			}
		}
	}
	return 0, false
}

// GroupMinMaxModelRateMultipliers 计算分组模型独立倍率的最小与最大值（忽略非法值）。
func GroupMinMaxModelRateMultipliers(group *Group) (minRate float64, maxRate float64, ok bool) {
	if group == nil || len(group.ModelRateMultipliers) == 0 {
		return 0, 0, false
	}
	for _, r := range group.ModelRateMultipliers {
		if math.IsNaN(r) || math.IsInf(r, 0) {
			continue
		}
		if r < 0 {
			r = 0
		}
		if !ok {
			minRate, maxRate, ok = r, r, true
			continue
		}
		if r < minRate {
			minRate = r
		}
		if r > maxRate {
			maxRate = r
		}
	}
	return minRate, maxRate, ok
}

func isVolcesEndpointModelID(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "ep-")
}

func isExplicitChannelCrossModelRename(originalModel, channelMappedModel string) bool {
	orig := strings.TrimSpace(originalModel)
	mapped := strings.TrimSpace(channelMappedModel)
	if orig == "" || mapped == "" || strings.EqualFold(orig, mapped) {
		return false
	}
	return !strings.EqualFold(ResolveSeedreamModelAlias(orig), ResolveSeedreamModelAlias(mapped))
}

func isSameCanonicalSeedreamAlias(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(ResolveSeedreamModelAlias(a), ResolveSeedreamModelAlias(b))
}

// usageModelRateCandidates 将模型独立倍率查找严格约束到本次实际生效的计价模型（及其同模型官方别名），
// 禁止跨越异构渠道映射或账号级 model_mapping 贪婪滑落到非计价模型；同时保留火山方舟无语义接入点（ep-*）
// 与 Composite 未改名公开入口别名的既有兼容回退。
func usageModelRateCandidates(
	effectiveModel string,
	billingSource string,
	originalModel string,
	channelMappedModel string,
	upstreamModel string,
	resultModel string,
	group *Group,
) []string {
	effectiveModel = strings.TrimSpace(effectiveModel)
	orig := strings.TrimSpace(originalModel)
	chMapped := strings.TrimSpace(channelMappedModel)
	up := strings.TrimSpace(upstreamModel)
	resModel := strings.TrimSpace(resultModel)

	switch billingSource {
	case BillingModelSourceRequested:
		target := orig
		if target == "" {
			target = effectiveModel
		}
		return usageBillingModelCandidates(target, ResolveSeedreamModelAlias(target))

	case BillingModelSourceUpstream:
		if isVolcesEndpointModelID(up) {
			return usageBillingModelCandidates(
				up,
				effectiveModel,
				ResolveSeedreamModelAlias(effectiveModel),
				chMapped,
				ResolveSeedreamModelAlias(chMapped),
				resModel,
				ResolveSeedreamModelAlias(resModel),
				orig,
				ResolveSeedreamModelAlias(orig),
			)
		}
		target := effectiveModel
		if target == "" {
			target = up
		}
		out := []string{ResolveSeedreamModelAlias(target)}
		if chMapped != "" && isSameCanonicalSeedreamAlias(chMapped, target) {
			out = append(out, chMapped)
		}
		if orig != "" && isSameCanonicalSeedreamAlias(orig, target) {
			out = append(out, orig)
		}
		return usageBillingModelCandidates(target, out...)

	default:
		// channel_mapped（默认）与 response 基线：
		if isExplicitChannelCrossModelRename(orig, chMapped) && !strings.EqualFold(effectiveModel, orig) {
			if isVolcesEndpointModelID(up) {
				return usageBillingModelCandidates(effectiveModel, ResolveSeedreamModelAlias(effectiveModel), up)
			}
			return usageBillingModelCandidates(effectiveModel, ResolveSeedreamModelAlias(effectiveModel))
		}
		out := []string{ResolveSeedreamModelAlias(effectiveModel)}
		if orig != "" && isSameCanonicalSeedreamAlias(orig, effectiveModel) {
			out = append(out, orig)
		}
		if group != nil && group.Platform == PlatformComposite && orig != "" {
			out = append(out, orig, ResolveSeedreamModelAlias(orig))
		}
		if isVolcesEndpointModelID(up) {
			out = append(out, up)
		}
		return usageBillingModelCandidates(effectiveModel, out...)
	}
}

// resolveGroupModelUsageMultipliers 根据候选计费模型解析最终倍率。
// 命中分组模型级独立倍率时，同步覆盖文本/图片/视频倍率；
// 未命中时恢复调用方原始基准倍率与上下文（支持 billing_model_source=response 切换后准确重算）。
func resolveGroupModelUsageMultipliers(
	basePricingCtx context.Context,
	group *Group,
	baseTextMultiplier float64,
	baseImageMultiplier float64,
	baseVideoMultiplier float64,
	candidateModels ...string,
) (context.Context, float64, float64, float64) {
	if group != nil {
		if modelOverride, ok := group.LookupModelRateMultiplier(candidateModels...); ok {
			return basePricingCtx, modelOverride, modelOverride, modelOverride
		}
	}
	return basePricingCtx, baseTextMultiplier, baseImageMultiplier, baseVideoMultiplier
}

// ResolveEffectiveMediaRateMultiplier 解析媒体请求的有效倍率。
// 优先级：分组模型独立倍率 > 用户级分组专属倍率（已融入 fallbackMultiplier） > 分组默认倍率。
// 不叠加高峰倍率，保持媒体计费稳定。
func ResolveEffectiveMediaRateMultiplier(group *Group, fallbackMultiplier float64, candidateModels ...string) float64 {
	if rate, ok := group.LookupModelRateMultiplier(candidateModels...); ok {
		return rate
	}
	if fallbackMultiplier < 0 {
		return 0
	}
	return fallbackMultiplier
}

// ResolveEffectiveImageRateMultiplier 解析生图请求与创作记录快照使用的实际图片倍率。
// 优先级：分组模型独立倍率 > 分组图片独立倍率（ImageRateIndependent=true）> 用户级分组专属倍率（userGroupBaseRate）> 分组默认倍率。
// 与 resolveImageRateMultiplier / computePeakAwareMultipliers 保持一致，不叠加高峰倍率。
func ResolveEffectiveImageRateMultiplier(group *Group, userGroupBaseRate float64, candidateModels ...string) float64 {
	fallback := userGroupBaseRate
	if group != nil && group.ImageRateIndependent {
		fallback = group.ImageRateMultiplier
	}
	return ResolveEffectiveMediaRateMultiplier(group, fallback, candidateModels...)
}

// UsageBillingModelCandidatesForResult 按与 resolveOpenAIUsagePricing 相同的 BillingModelSource 优先级
// 构建计费模型候选序列，确保创作记录等业务快照与最终账单倍率一致。
func UsageBillingModelCandidatesForResult(fields ChannelUsageFields, result *OpenAIForwardResult) []string {
	var resultModel, upstreamModel, resultBillingModel string
	if result != nil {
		resultModel = result.Model
		upstreamModel = result.UpstreamModel
		resultBillingModel = result.BillingModel
	}
	billingModel := forwardResultBillingModel(resultModel, upstreamModel)
	if resultBillingModel != "" {
		billingModel = strings.TrimSpace(resultBillingModel)
	}
	if fields.BillingModelSource == BillingModelSourceUpstream && strings.TrimSpace(upstreamModel) != "" {
		billingModel = strings.TrimSpace(upstreamModel)
	}
	if fields.BillingModelSource == BillingModelSourceChannelMapped && fields.ChannelMappedModel != "" && fields.ChannelMappedModel != fields.OriginalModel {
		billingModel = fields.ChannelMappedModel
	}
	if fields.BillingModelSource == BillingModelSourceRequested && fields.OriginalModel != "" {
		billingModel = fields.OriginalModel
	}
	return usageModelRateCandidates(
		billingModel,
		fields.BillingModelSource,
		fields.OriginalModel,
		fields.ChannelMappedModel,
		upstreamModel,
		resultModel,
		nil,
	)
}

// ResolveImageUsageRateMultiplier 按最终图片结算同源的候选顺序与过滤规则解析有效图片倍率。
func (s *OpenAIGatewayService) ResolveImageUsageRateMultiplier(
	ctx context.Context,
	apiKey *APIKey,
	account *Account,
	fields ChannelUsageFields,
	result *OpenAIForwardResult,
) float64 {
	if apiKey == nil || apiKey.Group == nil {
		return 1.0
	}
	baseRate := apiKey.Group.RateMultiplier
	if s != nil && apiKey.GroupID != nil {
		userID := apiKey.UserID
		if userID <= 0 && apiKey.User != nil {
			userID = apiKey.User.ID
		}
		if userID > 0 {
			baseRate = s.ResolveUserGroupRateMultiplier(ctx, userID, *apiKey.GroupID, baseRate)
		}
	}
	var resultModel, upstreamModel, resultBillingModel string
	if result != nil {
		resultModel = result.Model
		upstreamModel = result.UpstreamModel
		resultBillingModel = result.BillingModel
	}
	billingModel := forwardResultBillingModel(resultModel, upstreamModel)
	if resultBillingModel != "" {
		billingModel = strings.TrimSpace(resultBillingModel)
	}
	if fields.BillingModelSource == BillingModelSourceUpstream && strings.TrimSpace(upstreamModel) != "" {
		billingModel = strings.TrimSpace(upstreamModel)
	}
	if fields.BillingModelSource == BillingModelSourceChannelMapped && fields.ChannelMappedModel != "" && fields.ChannelMappedModel != fields.OriginalModel {
		billingModel = fields.ChannelMappedModel
	}
	if fields.BillingModelSource == BillingModelSourceRequested && fields.OriginalModel != "" {
		billingModel = fields.OriginalModel
	}
	candidates := usageModelRateCandidates(
		billingModel,
		fields.BillingModelSource,
		fields.OriginalModel,
		fields.ChannelMappedModel,
		upstreamModel,
		resultModel,
		apiKey.Group,
	)
	if s != nil {
		candidates = s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, candidates)
	}
	return ResolveEffectiveImageRateMultiplier(apiKey.Group, baseRate, candidates...)
}

// ComputeGroupRateRange 将分组默认倍率与所有已配置的模型独立倍率合并计算最小/最大区间。
// 当未设置独立倍率或全部值相等时 HasRange 为 false。
func ComputeGroupRateRange(defaultRate float64, overrides map[string]float64) GroupRateRange {
	if defaultRate < 0 {
		defaultRate = 0
	}
	minRate, maxRate := defaultRate, defaultRate
	for _, r := range overrides {
		if math.IsNaN(r) || math.IsInf(r, 0) {
			continue
		}
		if r < 0 {
			r = 0
		}
		if r < minRate {
			minRate = r
		}
		if r > maxRate {
			maxRate = r
		}
	}
	return GroupRateRange{
		Min:      minRate,
		Max:      maxRate,
		HasRange: len(overrides) > 0 && math.Abs(maxRate-minRate) > 1e-9,
	}
}

// resolveChannelRoutingModel 在一次渠道映射解析中同时得到账户调度模型和渠道限制结果。
func resolveChannelRoutingModel(ctx context.Context, channelService *ChannelService, groupID *int64, requestedModel string) (ChannelMappingResult, string, bool) {
	mapping, routingModel := resolveChannelMappingForRouting(ctx, channelService, groupID, requestedModel)
	if groupID == nil || channelService == nil || requestedModel == "" {
		return mapping, routingModel, false
	}
	billingModel := billingModelForRestriction(mapping.BillingModelSource, requestedModel, routingModel)
	if billingModel == "" {
		return mapping, routingModel, false
	}
	return mapping, routingModel, channelService.IsModelRestricted(ctx, *groupID, billingModel)
}

func resolveChannelMappingForRouting(ctx context.Context, channelService *ChannelService, groupID *int64, requestedModel string) (ChannelMappingResult, string) {
	if groupID == nil || channelService == nil || requestedModel == "" {
		return ChannelMappingResult{MappedModel: requestedModel}, requestedModel
	}
	mapping := channelService.ResolveChannelMapping(ctx, *groupID, requestedModel)
	if mapping.Mapped && strings.TrimSpace(mapping.MappedModel) != "" {
		return mapping, mapping.MappedModel
	}
	return mapping, requestedModel
}

// profitControlBillingModel 返回调度阶段已经能够确定的计费模型。
func profitControlBillingModel(source, requestedModel, channelMappedModel string) string {
	if source == BillingModelSourceRequested {
		return requestedModel
	}
	return channelMappedModel
}

// profitControlPricingAvailable 判断模型是否具备有效定价（含显式零价）。
func profitControlPricingAvailable(resolved *ResolvedPricing) bool {
	return resolved != nil && (resolved.Source == PricingSourceChannel || resolved.Source == PricingSourceGroup || resolved.BasePricing != nil)
}

// withProfitControlChannelMappingProtection 在保留原始请求模型与显式渠道映射标记的同时，
// 补齐调度时尚不能由请求独立确定的计费模型保护。
func withProfitControlChannelMappingProtection(
	ctx context.Context,
	source string,
	originalModel string,
	routingModel string,
	channelMapped bool,
	resolver *ModelPricingResolver,
	_ *ChannelService,
	groupID *int64,
) context.Context {
	gate, _ := ctx.Value(openAIProfitControlGateCtxKey{}).(*openAIProfitControlGate)
	if gate == nil {
		return ctx
	}
	if gate.billingGroupID > 0 {
		billingGroupID := gate.billingGroupID
		groupID = &billingGroupID
	}
	clone := *gate
	clone.billingModelSource = source
	if strings.TrimSpace(originalModel) != "" {
		clone.originalModel = originalModel
	}
	clone.routingModel = routingModel
	clone.channelMapped = channelMapped || (strings.TrimSpace(clone.originalModel) != "" && strings.TrimSpace(routingModel) != "" && !strings.EqualFold(strings.TrimSpace(clone.originalModel), strings.TrimSpace(routingModel)))
	// 通用网关在渠道映射目标为无价别名时结算会经 billableModelWithFallback 回退至账号映射模型，
	// 存在模型独立倍率时预先标记以便准入同步回退。
	if clone.channelMapped && clone.billingGroup != nil && len(clone.billingGroup.ModelRateMultipliers) > 0 &&
		resolver != nil && groupID != nil && NormalizeOpenAICompatiblePlatform(clone.platform) == "" &&
		(source == BillingModelSourceChannelMapped || source == "") {
		resolved := resolver.Resolve(ctx, PricingInput{Model: clone.model, GroupID: groupID, Group: clone.billingGroup})
		if !profitControlPricingAvailable(resolved) {
			clone.unpricedFallback = true
		}
	}
	return context.WithValue(ctx, openAIProfitControlGateCtxKey{}, &clone)
}
