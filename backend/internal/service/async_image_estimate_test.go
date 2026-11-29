//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestEstimateAsyncImageCostUsesCountSizeAndImageMultiplier(t *testing.T) {
	price2K := 0.25
	groupID := int64(8)
	svc := &OpenAIGatewayService{
		billingService: &BillingService{},
		cfg:            &config.Config{Default: config.DefaultConfig{RateMultiplier: 1}},
	}
	apiKey := &APIKey{
		UserID:  7,
		GroupID: &groupID,
		User:    &User{ID: 7},
		Group: &Group{
			ID:                   groupID,
			RateMultiplier:       2,
			ImageRateIndependent: true,
			ImageRateMultiplier:  0.5,
			ImagePrice2K:         &price2K,
		},
	}

	estimate, err := svc.EstimateAsyncImageCost(context.Background(), apiKey, "gpt-image-test", "2K", 3)
	require.NoError(t, err)
	require.InDelta(t, 0.375, estimate, 1e-12)
}

func TestEstimateAsyncImageCostUsesChannelMappedModel(t *testing.T) {
	pricing := NewPricingService(&config.Config{}, nil)
	pricing.pricingData["requested-image"] = &LiteLLMModelPricing{OutputCostPerImage: 0.1}
	pricing.pricingData["mapped-image"] = &LiteLLMModelPricing{OutputCostPerImage: 0.4}
	billing := &BillingService{pricingService: pricing}
	channelService := NewChannelService(nil, nil, nil, nil, nil)
	cache := newEmptyChannelCache()
	cache.loadedAt = time.Now()
	cache.channelByGroupID[5] = &Channel{ID: 12, Status: StatusActive, BillingModelSource: BillingModelSourceChannelMapped}
	cache.groupPlatform[5] = PlatformOpenAI
	cache.mappingByGroupModel[channelModelKey{groupID: 5, platform: PlatformOpenAI, model: "requested-image"}] = "mapped-image"
	channelService.cache.Store(cache)
	groupID := int64(5)
	svc := &OpenAIGatewayService{
		billingService: billing,
		channelService: channelService,
		cfg:            &config.Config{Default: config.DefaultConfig{RateMultiplier: 1}},
	}
	apiKey := &APIKey{
		UserID:  7,
		GroupID: &groupID,
		User:    &User{ID: 7},
		Group:   &Group{ID: groupID, RateMultiplier: 1},
	}

	estimate, err := svc.EstimateAsyncImageCost(context.Background(), apiKey, "requested-image", "1K", 1)
	require.NoError(t, err)
	require.InDelta(t, 0.4, estimate, 1e-12)
}

func TestEstimateAsyncImageCostRejectsUnavailableInputs(t *testing.T) {
	svc := &OpenAIGatewayService{}
	_, err := svc.EstimateAsyncImageCost(context.Background(), &APIKey{}, "gpt-image-test", "1K", 1)
	require.Error(t, err)

	svc.billingService = &BillingService{}
	_, err = svc.EstimateAsyncImageCost(context.Background(), nil, "gpt-image-test", "1K", 1)
	require.Error(t, err)
	_, err = svc.EstimateAsyncImageCost(context.Background(), &APIKey{User: &User{ID: 1}}, "", "1K", 1)
	require.Error(t, err)
	_, err = svc.EstimateAsyncImageCost(context.Background(), &APIKey{User: &User{ID: 1}}, "gpt-image-test", "1K", 0)
	require.Error(t, err)
}

func TestEstimateAsyncImageCostSeedream2496x1664UsesPixelTier2KNot4K(t *testing.T) {
	p1K, p15K, p2K, p3K := 0.08, 0.13, 0.23, 0.52
	max1K, max15K, max2K := 1400000, 2610000, 4630000
	groupID := int64(288)
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       28,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &p2K,
					Intervals: []PricingInterval{
						{MinTokens: 0, MaxTokens: &max1K, TierLabel: "1K", PerRequestPrice: &p1K},
						{MinTokens: max1K, MaxTokens: &max15K, TierLabel: "1.5K", PerRequestPrice: &p15K},
						{MinTokens: max15K, MaxTokens: &max2K, TierLabel: "2K", PerRequestPrice: &p2K},
						{MinTokens: max2K, MaxTokens: nil, TierLabel: "3K", PerRequestPrice: &p3K},
					},
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	billing := &BillingService{}
	channelSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(channelSvc, billing)
	svc := &OpenAIGatewayService{
		billingService: billing,
		channelService: channelSvc,
		resolver:       resolver,
		cfg:            &config.Config{Default: config.DefaultConfig{RateMultiplier: 1}},
	}
	apiKey := &APIKey{
		UserID:  9,
		GroupID: &groupID,
		User:    &User{ID: 9, Balance: 10},
		Group: &Group{
			ID:             groupID,
			Platform:       PlatformSeedream,
			RateMultiplier: 1.0,
		},
	}

	// 2496x1664 总像素 = 4,153,344 (<= 4.63M)，按总像素阶梯应为 2K 档 0.23，不能按 OpenAI 最长边误估为 3K/4K (0.52)
	est, err := svc.EstimateAsyncImageCostWithOriginalModel(
		context.Background(),
		apiKey,
		SeedreamDefaultModelID,
		SeedreamDefaultModelID,
		"2496x1664",
		1,
		0,
	)
	require.NoError(t, err)
	require.InDelta(t, 0.23, est, 1e-9)
}
