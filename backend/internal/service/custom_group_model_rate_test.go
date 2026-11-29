//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func TestCustomGroupModelRateValidationAndLookup(t *testing.T) {
	require.NoError(t, ValidateGroupModelRateMultipliers(map[string]float64{
		"doubao-seedream-5-5-261028": 0.4,
		"doubao-seedream-5-0-pro":    0.7,
		"free-model":                 0,
	}))
	require.Error(t, ValidateGroupModelRateMultipliers(map[string]float64{"": 0.5}))
	require.Error(t, ValidateGroupModelRateMultipliers(map[string]float64{"m": -0.1}))

	group := &Group{
		ID:             10,
		Platform:       PlatformSeedream,
		RateMultiplier: 0.6,
		ModelRateMultipliers: map[string]float64{
			"doubao-seedream-5-5-261028": 0.4,
			"doubao-seedream-5-0-pro":    0.7,
		},
	}

	// 模型独立倍率优先于 fallback（含用户专属倍率或分组默认倍率）
	require.InDelta(t, 0.4, ResolveEffectiveMediaRateMultiplier(group, 0.6, "doubao-seedream-5-5-261028"), 1e-9)
	require.InDelta(t, 0.4, ResolveEffectiveMediaRateMultiplier(group, 0.3, "DOUBAO-SEEDREAM-5-5-261028"), 1e-9)
	// 先查最终模型未命中时回退客户端原始模型名
	require.InDelta(t, 0.7, ResolveEffectiveMediaRateMultiplier(group, 0.6, "unmapped-upstream", "doubao-seedream-5-0-pro"), 1e-9)
	// 均未命中则回退分组默认倍率 / 用户专属倍率
	require.InDelta(t, 0.6, ResolveEffectiveMediaRateMultiplier(group, 0.6, "other-model"), 1e-9)
	require.InDelta(t, 0.5, ResolveEffectiveMediaRateMultiplier(group, 0.5, "other-model"), 1e-9)

	// 区间计算：默认 0.6 + 模型 0.4 / 0.7 => 0.4 ~ 0.7
	r1 := ComputeGroupRateRange(0.6, group.ModelRateMultipliers)
	require.True(t, r1.HasRange)
	require.InDelta(t, 0.4, r1.Min, 1e-9)
	require.InDelta(t, 0.7, r1.Max, 1e-9)

	// 默认 0.6 + 仅模型 0.4 => 0.4 ~ 0.6
	r2 := ComputeGroupRateRange(0.6, map[string]float64{"m1": 0.4})
	require.True(t, r2.HasRange)
	require.InDelta(t, 0.4, r2.Min, 1e-9)
	require.InDelta(t, 0.6, r2.Max, 1e-9)

	// 未配置模型独立倍率 => 单值
	r3 := ComputeGroupRateRange(0.6, nil)
	require.False(t, r3.HasRange)
	require.InDelta(t, 0.6, r3.Min, 1e-9)
	require.InDelta(t, 0.6, r3.Max, 1e-9)
}

func TestAPIKeyAuthSnapshotModelRateMultipliersRoundtrip(t *testing.T) {
	svc := &APIKeyService{}
	apiKey := &APIKey{
		ID:     1,
		UserID: 2,
		Status: StatusActive,
		User:   &User{ID: 2, Status: StatusActive},
		Group: &Group{
			ID:             3,
			Platform:       PlatformSeedream,
			RateMultiplier: 0.6,
			ModelRateMultipliers: map[string]float64{
				"doubao-seedream-5-5-261028": 0.4,
			},
		},
	}
	snap := svc.snapshotFromAPIKey(context.Background(), apiKey)
	require.NotNil(t, snap)
	require.Equal(t, apiKeyAuthSnapshotVersion, snap.Version)
	require.Equal(t, map[string]float64{"doubao-seedream-5-5-261028": 0.4}, snap.Group.ModelRateMultipliers)

	restored := svc.snapshotToAPIKey("sk-test", snap)
	require.NotNil(t, restored.Group)
	require.Equal(t, map[string]float64{"doubao-seedream-5-5-261028": 0.4}, restored.Group.ModelRateMultipliers)
}

func TestTwoStageImageBillingSeedreamAndLegacyCompat(t *testing.T) {
	billingSvc := &BillingService{}
	perInput := 0.01
	freeInputs := 1
	tier2K := 0.04
	defaultOut := 0.03

	chPricing := &ChannelModelPricing{
		Platform:            PlatformSeedream,
		Models:              []string{"doubao-seedream-5-5-261028"},
		BillingMode:         BillingModeImage,
		PerRequestPrice:     &defaultOut,
		PerInputImagePrice:  &perInput,
		FreeInputImageCount: &freeInputs,
		Intervals: []PricingInterval{
			{TierLabel: "2K", PerRequestPrice: &tier2K},
		},
	}
	resolver := NewModelPricingResolver(nil, billingSvc)
	resolved := &ResolvedPricing{
		Mode:           BillingModeImage,
		Source:         PricingSourceChannel,
		channelPricing: chPricing,
	}
	resolver.applyRequestTierOverrides(chPricing, resolved)

	// 场景 1：输入 3 张参考图（免 1 张 => 计 2 张 * 0.01 = 0.02），输出 2 张 2K（2 * 0.04 = 0.08），总原价 0.10，倍率 0.4 => 实扣 0.04
	bd, err := billingSvc.CalculateCostUnified(CostInput{
		Model:           "doubao-seedream-5-5-261028",
		RequestCount:    2,
		InputImageCount: 3,
		SizeTier:        "2K",
		RateMultiplier:  0.4,
		Resolver:        resolver,
		Resolved:        resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.02, bd.ImageInputCost, 1e-9)
	require.InDelta(t, 0.08, bd.ImageOutputCost, 1e-9)
	require.InDelta(t, 0.10, bd.TotalCost, 1e-9)
	require.InDelta(t, 0.04, bd.ActualCost, 1e-9)

	// 场景 2：纯文生图（输入 0 张），输出 1 张默认尺寸 => 0.03 * 0.6 = 0.018
	bdText, err := billingSvc.CalculateCostUnified(CostInput{
		Model:           "doubao-seedream-5-5-261028",
		RequestCount:    1,
		InputImageCount: 0,
		RateMultiplier:  0.6,
		Resolver:        resolver,
		Resolved:        resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0, bdText.ImageInputCost, 1e-9)
	require.InDelta(t, 0.03, bdText.ImageOutputCost, 1e-9)
	require.InDelta(t, 0.03, bdText.TotalCost, 1e-9)
	require.InDelta(t, 0.018, bdText.ActualCost, 1e-9)

	// 场景 3：历史旧图片定价（无 PerInputImagePrice）完全保持原行为
	legacyResolved := &ResolvedPricing{
		Mode:                   BillingModeImage,
		Source:                 PricingSourceChannel,
		DefaultPerRequestPrice: 0.05,
	}
	bdLegacy, err := billingSvc.CalculateCostUnified(CostInput{
		Model:           "gpt-image-2",
		RequestCount:    2,
		InputImageCount: 4,
		RateMultiplier:  0.5,
		Resolver:        resolver,
		Resolved:        legacyResolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.10, bdLegacy.TotalCost, 1e-9)
	require.InDelta(t, 0.05, bdLegacy.ActualCost, 1e-9)
}

func TestSeedreamPixelIntervalAndLayerDecompositionPerImageBilling(t *testing.T) {
	billingSvc := &BillingService{}
	perInput := 0.05
	freeInputs := 0
	defaultOut := 0.23
	p1 := 0.13
	p2 := 0.23
	p3 := 0.52
	max1 := 2_610_000
	max2 := 4_630_000
	max3 := 8_300_000

	chPricing := &ChannelModelPricing{
		Platform:            PlatformSeedream,
		Models:              []string{"doubao-seedream-5-5-261028"},
		BillingMode:         BillingModeImage,
		PerRequestPrice:     &defaultOut,
		PerInputImagePrice:  &perInput,
		FreeInputImageCount: &freeInputs,
		Intervals: []PricingInterval{
			{TierLabel: "1K/1.5K", MinTokens: 0, MaxTokens: &max1, PerRequestPrice: &p1},
			{TierLabel: "2K", MinTokens: max1, MaxTokens: &max2, PerRequestPrice: &p2},
			{TierLabel: "3K", MinTokens: max2, MaxTokens: &max3, PerRequestPrice: &p3},
		},
	}
	resolver := NewModelPricingResolver(nil, billingSvc)
	resolved := &ResolvedPricing{
		Mode:           BillingModeImage,
		Source:         PricingSourceChannel,
		channelPricing: chPricing,
	}
	resolver.applyRequestTierOverrides(chPricing, resolved)

	// 1. 图层拆分场景：1 张输入图（0.05）+ 4 张不同尺寸输出图层
	//    2048x2048 (4.19M -> 0.23) + 1500x1600 (2.40M -> 0.13) + 1200x400 (0.48M -> 0.13) + 600x600 (0.36M -> 0.13)
	//    合计：输入 0.05 + 输出 0.62 = 0.67，倍率 0.5 => 实扣 0.335
	bdLayer, err := billingSvc.CalculateCostUnified(CostInput{
		Model:            "doubao-seedream-5-5-261028",
		RequestCount:     4,
		InputImageCount:  1,
		OutputImageSizes: []string{"2048x2048", "1500x1600", "1200x400", "600x600"},
		SizeTier:         "2K",
		RateMultiplier:   0.5,
		Resolver:         resolver,
		Resolved:         resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.05, bdLayer.ImageInputCost, 1e-9)
	require.InDelta(t, 0.62, bdLayer.ImageOutputCost, 1e-9)
	require.InDelta(t, 0.67, bdLayer.TotalCost, 1e-9)
	require.InDelta(t, 0.335, bdLayer.ActualCost, 1e-9)

	// 2. 跨三档像素（含 3K 8.29M -> 0.52、2K 宽图 2496x1664 4.15M -> 0.23、1K 1024x1024 1.05M -> 0.13）
	bdMixed, err := billingSvc.CalculateCostUnified(CostInput{
		Model:            "doubao-seedream-5-5-261028",
		RequestCount:     3,
		InputImageCount:  0,
		OutputImageSizes: []string{"2880x2880", "2496x1664", "1024x1024"},
		RateMultiplier:   1.0,
		Resolver:         resolver,
		Resolved:         resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0, bdMixed.ImageInputCost, 1e-9)
	require.InDelta(t, 0.88, bdMixed.ImageOutputCost, 1e-9)
	require.InDelta(t, 0.88, bdMixed.TotalCost, 1e-9)

	// 3. 边界值校验：恰好 2,610,000 走 0.13；2,610,001 走 0.23；4,630,001 走 0.52
	bdExact1, err := billingSvc.CalculateCostUnified(CostInput{
		Model:            "doubao-seedream-5-5-261028",
		RequestCount:     1,
		OutputImageSizes: []string{"2610x1000"},
		RateMultiplier:   1.0,
		Resolver:         resolver,
		Resolved:         resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.13, bdExact1.TotalCost, 1e-9)

	bdOver1, err := billingSvc.CalculateCostUnified(CostInput{
		Model:            "doubao-seedream-5-5-261028",
		RequestCount:     1,
		OutputImageSizes: []string{"2611x1000"},
		RateMultiplier:   1.0,
		Resolver:         resolver,
		Resolved:         resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.23, bdOver1.TotalCost, 1e-9)

	bdOver2, err := billingSvc.CalculateCostUnified(CostInput{
		Model:            "doubao-seedream-5-5-261028",
		RequestCount:     1,
		OutputImageSizes: []string{"2560x2048"}, // 5.24M > 4.63M
		RateMultiplier:   1.0,
		Resolver:         resolver,
		Resolved:         resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.52, bdOver2.TotalCost, 1e-9)

	// 4. 请求前预估（仅有 SizeTier，无 OutputImageSizes）：1K/1.5K -> 0.13，2K -> 0.23，3K -> 0.52
	for _, tc := range []struct {
		tier string
		want float64
	}{
		{"1K", 0.13},
		{"1.5K", 0.13},
		{"2K", 0.23},
		{"3K", 0.52},
	} {
		bdPre, err := billingSvc.CalculateCostUnified(CostInput{
			Model:          "doubao-seedream-5-5-261028",
			RequestCount:   1,
			SizeTier:       tc.tier,
			RateMultiplier: 1.0,
			Resolver:       resolver,
			Resolved:       resolved,
		})
		require.NoError(t, err)
		require.InDelta(t, tc.want, bdPre.TotalCost, 1e-9, "tier=%s", tc.tier)
	}
}

func TestUsageModelRateCandidatesIsolatesCrossModelMappings(t *testing.T) {
	group := &Group{
		ID:             88,
		Platform:       PlatformOpenAI,
		RateMultiplier: 1.0,
		Hydrated:       true,
		ModelRateMultipliers: NormalizeGroupModelRateMultipliers(map[string]float64{
			"deepseek-chat":    0.5,
			"claude-opus-4-6":  3.0,
			"promo-alias":      0.2,
			"seedream-5-5":     0.6,
			"free-dated-model": 0.0,
		}),
	}

	// 1. requested 模式：gpt-5（默认 1.0x）被映射到 deepseek-chat（0.5x），结算必须保持 1.0x 不得滑落到 0.5x
	candsRequested := usageModelRateCandidates(
		"gpt-5",
		BillingModelSourceRequested,
		"gpt-5",
		"deepseek-chat",
		"deepseek-chat",
		"deepseek-chat",
		group,
	)
	_, ok := group.LookupModelRateMultiplier(candsRequested...)
	require.False(t, ok, "requested 计费来源下跨模型映射目标的低倍率不得污染请求模型")

	// 2. upstream 模式：claude-opus-4-6（3.0x）被账号映射到 glm-4.5（默认 1.0x），结算必须按实际转发模型 1.0x
	candsUpstream := usageModelRateCandidates(
		"glm-4.5",
		BillingModelSourceUpstream,
		"claude-opus-4-6",
		"claude-opus-4-6",
		"glm-4.5",
		"glm-4.5",
		group,
	)
	_, ok = group.LookupModelRateMultiplier(candsUpstream...)
	require.False(t, ok, "upstream 计费来源下原始请求模型的高倍率不得反向污染实际转发模型")

	// 3. channel_mapped 模式：promo-alias（0.2x）被渠道跨模型改名为 claude-sonnet-4-5（默认 1.0x），结算必须按 1.0x
	candsChannelMapped := usageModelRateCandidates(
		"claude-sonnet-4-5",
		BillingModelSourceChannelMapped,
		"promo-alias",
		"claude-sonnet-4-5",
		"claude-sonnet-4-5",
		"claude-sonnet-4-5",
		group,
	)
	_, ok = group.LookupModelRateMultiplier(candsChannelMapped...)
	require.False(t, ok, "channel_mapped 跨模型改名后原始别名的折扣倍率不得泄漏到目标模型")

	// 4. 火山方舟 ep-* 接入点在 upstream 模式下仍兼容回退 Seedream 型号倍率
	candsVolcesEP := usageModelRateCandidates(
		"ep-20261129-ark",
		BillingModelSourceUpstream,
		"seedream-5-5",
		"doubao-seedream-5-5-261028",
		"ep-20261129-ark",
		"doubao-seedream-5-5-261028",
		group,
	)
	ov, ok := group.LookupModelRateMultiplier(candsVolcesEP...)
	require.True(t, ok)
	require.InDelta(t, 0.6, ov, 1e-9)

	// 5. upstream 模式下短别名 seedream-5-5 正常归一化为完整型号 doubao-seedream-5-5-261028 时，仍保留同型号短别名折扣
	candsUpstreamAlias := usageModelRateCandidates(
		SeedreamDefaultModelID,
		BillingModelSourceUpstream,
		"seedream-5-5",
		"seedream-5-5",
		SeedreamDefaultModelID,
		"seedream-5-5",
		group,
	)
	ovAlias, okAlias := group.LookupModelRateMultiplier(candsUpstreamAlias...)
	require.True(t, okAlias, "upstream 模式下同型号短别名配置的独立倍率必须继续生效")
	require.InDelta(t, 0.6, ovAlias, 1e-9)
}

func TestResponseModelBillingAdoptableRejectsCostSpikeAndZeroFreeRide(t *testing.T) {
	baseline := &CostBreakdown{TotalCost: 1.0, ActualCost: 0.5}

	// 无渠道最低倍率规则（minRate == nil）时，响应带日期后缀模型命中更高独立倍率导致 ActualCost 暴涨也必须拒绝切换
	spiked := &CostBreakdown{TotalCost: 1.0, ActualCost: 2.0}
	require.False(t, responseModelBillingAdoptable(baseline, spiked, false, false))

	// 基线原本收费（ActualCost > 0）而响应模型命中 0 倍率变免费白嫖时必须拒绝切换
	zeroFreeRide := &CostBreakdown{TotalCost: 1.0, ActualCost: 0.0}
	require.False(t, responseModelBillingAdoptable(baseline, zeroFreeRide, false, false))

	// 响应模型正常计费且未超过基线预留上界时允许切换
	validLower := &CostBreakdown{TotalCost: 0.8, ActualCost: 0.4}
	require.True(t, responseModelBillingAdoptable(baseline, validLower, false, false))
}

func TestProfitControlRestoresBaseThresholdWhenUpstreamTargetHasNoOverride(t *testing.T) {
	groupID := int64(991)
	openAIGroup := &Group{
		ID:                   groupID,
		Platform:             PlatformOpenAI,
		Status:               StatusActive,
		Hydrated:             true,
		RateMultiplier:       1.0,
		ProfitControlEnabled: true,
		ProfitMinMargin:      0.20,
		ModelRateMultipliers: NormalizeGroupModelRateMultipliers(map[string]float64{
			"req-high": 3.0,
		}),
	}
	lossRate := 2.0
	safeRate := 0.7
	mappedLossAcc := &Account{
		ID:             901,
		Platform:       PlatformOpenAI,
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: &lossRate,
		Credentials: map[string]any{
			"model_mapping": map[string]any{
				"req-high": "target-default-rate",
			},
		},
	}
	mappedSafeAcc := &Account{
		ID:             902,
		Platform:       PlatformOpenAI,
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: &safeRate,
		Credentials: map[string]any{
			"model_mapping": map[string]any{
				"req-high": "target-default-rate",
			},
		},
	}

	// OpenAI 网关：装门阶段 req-high 命中 3.0x，但 upstream 映射目标无独立倍率（按基础 1.0x 结算，阈值 0.80），成本 2.0 必须拦截
	ctxOpenAI := context.WithValue(context.Background(), ctxkey.Group, openAIGroup)
	openAIGW := &OpenAIGatewayService{}
	ctxOpenAI = openAIGW.withOpenAIProfitControlGateForModel(ctxOpenAI, &groupID, "req-high")
	ctxOpenAI = withProfitControlChannelMappingProtection(ctxOpenAI, BillingModelSourceUpstream, "req-high", "req-high", false, nil, nil, &groupID)

	vetoed, reason := openAIProfitControlVetoReason(ctxOpenAI, mappedLossAcc)
	require.True(t, vetoed, "upstream 目标模型无独立倍率时必须恢复基础阈值 0.80 并否决成本 2.0 的亏损账号")
	require.NotEmpty(t, reason)

	safeVetoed, _ := openAIProfitControlVetoReason(ctxOpenAI, mappedSafeAcc)
	require.False(t, safeVetoed, "成本 0.7 <= 基础阈值 0.80 的账号应正常放行")

	// 通用网关同步验证
	anthGroup := *openAIGroup
	anthGroup.Platform = PlatformAnthropic
	anthLossAcc := *mappedLossAcc
	anthLossAcc.Platform = PlatformAnthropic
	ctxGW := context.WithValue(context.Background(), ctxkey.Group, &anthGroup)
	ctxGW, _ = WithGatewayTokenRequestPricing(ctxGW)
	gw := &GatewayService{}
	ctxGW = gw.withGatewayProfitControlGateForModel(ctxGW, &groupID, "req-high")
	ctxGW = withProfitControlChannelMappingProtection(ctxGW, BillingModelSourceUpstream, "req-high", "req-high", false, nil, nil, &groupID)
	gwVetoed, _ := openAIProfitControlVetoReason(ctxGW, &anthLossAcc)
	require.True(t, gwVetoed, "通用网关在 upstream 目标模型未命中独立倍率时同样必须恢复基础阈值")
}

func TestInflightReservationPricesHigherPricedDiscountedMappedModelAndBatches(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	groupID := int64(990)
	zeroIn := 0.0
	cheapOut := 0.000001 // $1 / MTok -> 1000 tokens = $0.001
	dearOut := 0.0001    // $100 / MTok -> 1000 tokens * 0.5x = $0.05
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:                 88,
			Status:             StatusActive,
			BillingModelSource: BillingModelSourceUpstream,
			GroupIDs:           []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:    PlatformOpenAI,
					Models:      []string{"cheap-req"},
					BillingMode: BillingModeToken,
					InputPrice:  &zeroIn,
					OutputPrice: &cheapOut,
				},
				{
					Platform:    PlatformOpenAI,
					Models:      []string{"expensive-target"},
					BillingMode: BillingModeToken,
					InputPrice:  &zeroIn,
					OutputPrice: &dearOut,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)

	group := &Group{
		ID:             groupID,
		Platform:       PlatformOpenAI,
		RateMultiplier: 1.0,
		Hydrated:       true,
		ModelRateMultipliers: NormalizeGroupModelRateMultipliers(map[string]float64{
			"expensive-target": 0.5,
		}),
	}
	deps := inflightEstimateDeps{
		cfg:            &config.Config{},
		billing:        billingSvc,
		resolver:       resolver,
		resolveMapping: chSvc.ResolveChannelMapping,
		accountMappedModels: func(_ context.Context, _ *APIKey, model string) []string {
			if model == "cheap-req" {
				return []string{"expensive-target"}
			}
			return nil
		},
	}
	apiKey := &APIKey{ID: 1, UserID: 2, GroupID: &groupID, Group: group, User: &User{ID: 2}}

	est, ok := deps.estimate(context.Background(), apiKey, InflightEstimateRequest{
		Model:     "cheap-req",
		Kind:      InflightEstimateToken,
		MaxTokens: 1000,
	})
	require.True(t, ok)
	require.InDelta(t, 0.05, est, 1e-9, "账号映射目标单价更高时，即使目标倍率较低(0.5x)也必须按真实费用上界 0.05 预留而非 0.001")

	// 未配置模型独立倍率的常规分组请求已定价文本模型时，仍保持 0 次快照读取
	plainSnapshotCalls := 0
	plainGroup := &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1.0, Hydrated: true}
	plainDeps := deps
	plainDeps.accountMappedModels = func(_ context.Context, _ *APIKey, _ string) []string {
		plainSnapshotCalls++
		return nil
	}
	plainKey := &APIKey{ID: 2, UserID: 2, GroupID: &groupID, Group: plainGroup, User: &User{ID: 2}}
	plainEst, plainOK := plainDeps.estimate(context.Background(), plainKey, InflightEstimateRequest{
		Model:     "cheap-req",
		Kind:      InflightEstimateToken,
		MaxTokens: 1000,
	})
	require.True(t, plainOK)
	require.InDelta(t, 0.001, plainEst, 1e-9)
	require.Equal(t, 0, plainSnapshotCalls, "未配置 ModelRateMultipliers 的常规文本分组在已定价模型上不读账号快照")

	// 验证批量快照查询对同一平台桶只拉取一次账号快照
	listCalls := 0
	batchFn := inflightAccountMappedModelsBatchFromSnapshot(
		func(_ context.Context, _ *int64, _ string, _ bool) ([]Account, error) {
			listCalls++
			return []Account{
				{
					ID:       10,
					Platform: PlatformSeedream,
					Status:   StatusActive,
					Credentials: map[string]any{
						"model_mapping": map[string]any{
							"seedream-5-5":               "ep-1",
							"doubao-seedream-5-5-261028": "ep-2",
						},
					},
				},
			}, nil
		},
		func(_ context.Context, _ *APIKey, _ string) (string, bool, bool) {
			return PlatformSeedream, false, true
		},
	)
	mapped := batchFn(context.Background(), apiKey, "seedream-5-5", "doubao-seedream-5-5-261028", "seedream-5-5")
	require.Equal(t, 1, listCalls, "同一 (platform, forced) 桶下多个候选模型最多读取一次调度器快照")
	require.Equal(t, []string{"ep-1", "ep-2"}, mapped)
}

func TestEstimateAsyncImageCostDoesNotLeakCrossModelPromoAliasDiscount(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	groupID := int64(992)
	unitPrice := 1.0
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:                 89,
			Status:             StatusActive,
			BillingModelSource: BillingModelSourceChannelMapped,
			GroupIDs:           []int64{groupID},
			ModelMapping: map[string]map[string]string{
				PlatformSeedream: {
					"promo-alias": SeedreamDefaultModelID,
				},
			},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &unitPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	gw := &OpenAIGatewayService{
		cfg:            &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}},
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       NewModelPricingResolver(chSvc, billingSvc),
	}
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
		Hydrated:       true,
		ModelRateMultipliers: NormalizeGroupModelRateMultipliers(map[string]float64{
			"promo-alias": 0.2,
		}),
	}
	user := &User{ID: 77}
	apiKey := &APIKey{ID: 78, UserID: 77, GroupID: &groupID, Group: group, User: user}

	asyncEst, err := gw.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, "promo-alias", "2048x2048", 1, 0)
	require.NoError(t, err)
	require.InDelta(t, 1.0, asyncEst, 1e-9, "channel_mapped 跨模型映射到无独立倍率目标时，异步预留必须按目标默认 1x 预留 1.0 而非回退别名折扣 0.2")
}
