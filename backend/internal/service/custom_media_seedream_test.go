//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func withProfitControlUnknownModelProtection(
	ctx context.Context,
	source string,
	routingModel string,
	resolver *ModelPricingResolver,
	channelService *ChannelService,
	groupID *int64,
) context.Context {
	return withProfitControlChannelMappingProtection(ctx, source, "", routingModel, false, resolver, channelService, groupID)
}

func TestSeedreamProviderRegisteredAndParsesRequests(t *testing.T) {
	provider, ok := LookupMediaProvider(PlatformSeedream)
	require.True(t, ok)
	require.Equal(t, domain.PlatformCategoryImage, provider.Category())
	require.True(t, provider.PrefersUpstreamURL())
	require.True(t, provider.SupportsEndpoint(MediaEndpointImagesGenerations))
	require.True(t, provider.SupportsEndpoint(MediaEndpointImagesEdits))
	require.True(t, provider.SupportsEndpoint(MediaEndpointImagesGenerationsAsync))

	detected, ok := DetectModelPlatform("doubao-seedream-5-5-261028")
	require.True(t, ok)
	require.Equal(t, PlatformSeedream, detected)

	// 1. JSON 多图参考 + 组图 + 透明背景参数保留
	rawJSON := []byte(`{
		"model": "doubao-seedream-5-5-261028",
		"prompt": "poster with transparent background",
		"image": ["https://example.com/a.png", "https://example.com/b.png"],
		"size": "2K",
		"output_format": "png",
		"background": "transparent",
		"watermark": false,
		"sequential_image_generation": "auto",
		"sequential_image_generation_options": {"max_images": 3}
	}`)
	parsed, err := ParseSeedreamRequest("application/json", rawJSON)
	require.NoError(t, err)
	require.Equal(t, "doubao-seedream-5-5-261028", parsed.Model)
	require.Equal(t, 2, parsed.InputImages)
	require.Equal(t, 3, parsed.ExpectedOutput)
	require.Equal(t, "2K", parsed.SizeTier)
	require.False(t, parsed.Multipart)

	// 2. OpenAI multipart/form-data /v1/images/edits 自动转换为火山 JSON + DataURL
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("model", "doubao-seedream-5-5-261028"))
	require.NoError(t, mw.WriteField("prompt", "turn apple green"))
	require.NoError(t, mw.WriteField("size", "2K"))
	part, err := mw.CreateFormFile("image", "apple.png")
	require.NoError(t, err)
	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	_, err = part.Write(pngHeader)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	mpParsed, err := ParseSeedreamRequest(mw.FormDataContentType(), buf.Bytes())
	require.NoError(t, err)
	require.True(t, mpParsed.Multipart)
	require.Equal(t, 1, mpParsed.InputImages)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(mpParsed.JSONBody, &decoded))
	imgStr, ok := decoded["image"].(string)
	require.True(t, ok)
	require.Contains(t, imgStr, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pngHeader))
}

func TestSeedreamResponseAndURLExpiryParsing(t *testing.T) {
	realResp := []byte(`{"model":"doubao-seedream-5-5-261028","created":1795802927,"data":[{"url":"https://ark-acg-cn-beijing.tos-cn-beijing.volces.com/test.png?X-Tos-Date=20261127T180846Z&X-Tos-Expires=86400","size":"2496x1664","output_format":"png","background":"opaque"}],"usage":{"input_images":2,"generated_images":1,"output_tokens":16224,"total_tokens":16224}}`)
	headers := http.Header{}
	headers.Set("X-Request-Id", "req-seedream-001")
	parsed := &SeedreamParsedRequest{Model: "seedream-5.5", SizeTier: "2K", InputImages: 1}

	res := parseSeedreamForwardResult(realResp, headers, parsed, "doubao-seedream-5-5-261028", 1200*time.Millisecond)
	require.Equal(t, "req-seedream-001", res.RequestID)
	require.Equal(t, 2, res.ImageInputCount) // 以官方 usage.input_images 为准
	require.Equal(t, 1, res.ImageCount)
	require.Equal(t, "2K", res.ImageSize)
	require.Equal(t, "2496x1664", res.ImageOutputSize)
	require.Equal(t, []string{"2496x1664"}, res.ImageOutputSizes)
	require.Len(t, res.MediaAssets, 1)
	require.Equal(t, MediaCreationAssetSourceUpstreamURL, res.MediaAssets[0].Source)
	require.NotNil(t, res.MediaAssets[0].ExpiresAt)
	expectedExp, _ := time.Parse("20060102T150405Z", "20261127T180846Z")
	require.Equal(t, expectedExp.Add(24*time.Hour).UTC(), *res.MediaAssets[0].ExpiresAt)

	// 2. 图层拆分多尺寸响应：逐张保留 ImageOutputSizes，且 2496x1664 保持 2K（不被 OpenAI maxEdge 误标为 4K）
	layerResp := []byte(`{"model":"doubao-seedream-5-5-261028","created":1795802927,"data":[{"url":"https://ark.example.com/base.png","size":"2496x1664"},{"url":"https://ark.example.com/l1.png","size":"1500x1600"},{"url":"https://ark.example.com/l2.png","size":"600x600"}],"usage":{"input_images":1,"generated_images":3}}`)
	layerRes := parseSeedreamForwardResult(layerResp, headers, parsed, "doubao-seedream-5-5-261028", 800*time.Millisecond)
	require.Equal(t, []string{"2496x1664", "1500x1600", "600x600"}, layerRes.ImageOutputSizes)
	require.Equal(t, "2K", layerRes.ImageSize)
	require.Equal(t, map[string]int{"2K": 1, "1.5K": 1, "1K": 1}, layerRes.ImageSizeBreakdown)
	require.Equal(t, "3K", NormalizeSeedreamSizeTier("2560x2048"))
}

type fakeMediaStorage struct {
	savedKeys []string
}

func (f *fakeMediaStorage) HeadBucket(context.Context) error { return nil }
func (f *fakeMediaStorage) Save(_ context.Context, key, _ string, _ []byte) (string, error) {
	f.savedKeys = append(f.savedKeys, key)
	return "https://cdn.example.com/" + key, nil
}

func TestImageResultUploaderPreferUpstreamURLAndVideoPrefix(t *testing.T) {
	store := &fakeMediaStorage{}
	uploader := NewImageResultUploader(store, "images/", 0, nil)
	uploader.ConfigureMediaPrefixes("videos/", "audio/", 0)
	uploader.SetPreferUpstreamURL(true)

	// 1. 上游返回官方 URL 时：零下载、零 R2 写入
	upstreamResult := json.RawMessage(`{"data":[{"url":"https://ark.example.com/temp.png"}]}`)
	rewritten, err := uploader.Rewrite(context.Background(), "task_1", upstreamResult)
	require.NoError(t, err)
	require.Empty(t, store.savedKeys)
	require.Contains(t, string(rewritten), "https://ark.example.com/temp.png")

	// 2. 上游仅返回 b64_json 时：按需上传 R2（images/ 前缀）
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	b64Result := json.RawMessage(`{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(pngBytes) + `"}]}`)
	rewrittenB64, err := uploader.Rewrite(context.Background(), "task_2", b64Result)
	require.NoError(t, err)
	require.Equal(t, []string{"images/task_2-0.png"}, store.savedKeys)
	require.Contains(t, string(rewrittenB64), "https://cdn.example.com/images/task_2-0.png")
	require.NotContains(t, string(rewrittenB64), "b64_json")

	// 3. 预留视频前缀上传：走 videos/ 前缀
	vidURL, err := uploader.UploadMediaBytes(context.Background(), domain.PlatformCategoryVideo, "vid_1", 0, "video/mp4", []byte("mp4data"))
	require.NoError(t, err)
	require.Equal(t, "https://cdn.example.com/videos/vid_1-0.mp4", vidURL)
}

func TestSeedreamSchedulerIsolatesPlatformWithoutOpenAINormalization(t *testing.T) {
	groupID := int64(88)
	repo := schedulerTestOpenAIAccountRepo{
		accounts: []Account{
			{
				ID:          101,
				Name:        "openai-only",
				Platform:    PlatformOpenAI,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 5,
				Priority:    1,
			},
			{
				ID:          202,
				Name:        "seedream-pool-a",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 5,
				Priority:    10,
				Credentials: map[string]any{"api_key": "ark-unit-test"},
			},
		},
	}
	gw := &OpenAIGatewayService{accountRepo: repo}
	sel, decision, err := gw.SelectAccountWithSchedulerForSeedream(
		context.Background(), &groupID, "", SeedreamDefaultModelID, nil,
	)
	require.NoError(t, err)
	require.NotNil(t, sel)
	require.NotNil(t, sel.Account)
	require.Equal(t, int64(202), sel.Account.ID)
	require.Equal(t, PlatformSeedream, sel.Account.Platform)
	require.Equal(t, int64(202), decision.SelectedAccountID)
}

type failingAfterChunkReader struct {
	chunks [][]byte
	idx    int
	err    error
}

func (r *failingAfterChunkReader) Read(p []byte) (int, error) {
	if r.idx < len(r.chunks) {
		n := copy(p, r.chunks[r.idx])
		r.idx++
		return n, nil
	}
	return 0, r.err
}
func (r *failingAfterChunkReader) Close() error { return nil }

func TestSeedreamStreamDisconnectPreservesDeliveredImages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)

	streamResp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"req-sse-partial"},
		},
		Body: &failingAfterChunkReader{
			chunks: [][]byte{
				[]byte("data: {\"url\":\"https://ark.example.com/delivered.png\",\"size\":\"2496x1664\",\"output_format\":\"png\"}\n\n"),
			},
			err: io.ErrUnexpectedEOF,
		},
	}
	gw := &OpenAIGatewayService{
		httpUpstream: &httpUpstreamStub{resp: streamResp},
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true}}},
	}
	account := &Account{
		ID:          1,
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	parsed := &SeedreamParsedRequest{
		Model:       SeedreamDefaultModelID,
		Size:        "2K",
		SizeTier:    "2K",
		InputImages: 1,
		Stream:      true,
		JSONBody:    []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"hi","stream":true}`),
	}

	res, err := gw.ForwardSeedream(context.Background(), c, account, parsed, "")
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotNil(t, res)
	require.Equal(t, 1, res.ImageCount)
	require.Equal(t, 1, res.ImageInputCount)
	require.Equal(t, "2K", res.ImageSize)
	require.Len(t, res.MediaAssets, 1)
	require.Equal(t, "https://ark.example.com/delivered.png", res.MediaAssets[0].URL)
}

func TestSeedreamUpstream503DefersWriteForFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)

	resp503 := &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(`{"error":{"message":"overloaded"}}`)),
	}
	gw := &OpenAIGatewayService{
		httpUpstream: &httpUpstreamStub{resp: resp503},
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true}}},
	}
	account := &Account{
		ID:          1,
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	parsed := &SeedreamParsedRequest{
		Model:    SeedreamDefaultModelID,
		SizeTier: "2K",
		JSONBody: []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"hi"}`),
	}

	res, err := gw.ForwardSeedream(context.Background(), c, account, parsed, "")
	require.Nil(t, res)
	require.Error(t, err)
	var upErr *SeedreamUpstreamError
	require.ErrorAs(t, err, &upErr)
	require.Equal(t, http.StatusServiceUnavailable, upErr.StatusCode)
	require.True(t, upErr.Retryable)
	require.False(t, c.Writer.Written(), "503 重试判定前不得提前写入响应")
	require.Equal(t, 0, rec.Body.Len())

	// 最终失败时调用 WriteSeedreamUpstreamError 才把上游原错误写给客户端
	gw.WriteSeedreamUpstreamError(c, upErr)
	require.True(t, c.Writer.Written())
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "overloaded")
}

func TestSeedreamResponseZeroGeneratedImagesAndErrorItems(t *testing.T) {
	parsed := &SeedreamParsedRequest{Model: SeedreamDefaultModelID, SizeTier: "2K", InputImages: 1}

	// 1. 显式返回 usage.generated_images = 0 + data 中只有 error 项
	respWithZeroUsage := []byte(`{"model":"doubao-seedream-5-5-261028","data":[{"error":{"code":"ContentFilter","message":"blocked"}}],"usage":{"input_images":1,"generated_images":0}}`)
	res1 := parseSeedreamForwardResult(respWithZeroUsage, http.Header{}, parsed, SeedreamDefaultModelID, 100*time.Millisecond)
	require.Equal(t, 0, res1.ImageCount)
	require.Empty(t, res1.MediaAssets)
	require.Empty(t, res1.ImageOutputSizes)

	// 2. 缺失 usage 且 data 中只有 error 项 -> 同样计为 0 张，不误按 len(data) 收费
	respNoUsage := []byte(`{"model":"doubao-seedream-5-5-261028","data":[{"error":{"code":"ContentFilter"}}]}`)
	res2 := parseSeedreamForwardResult(respNoUsage, http.Header{}, parsed, SeedreamDefaultModelID, 100*time.Millisecond)
	require.Equal(t, 0, res2.ImageCount)
	require.Empty(t, res2.MediaAssets)
}

func TestTokenBilledImageModelAppliesModelRateMultiplier(t *testing.T) {
	billingSvc := &BillingService{}
	inPrice := 0.00001  // $10 / MTok
	outPrice := 0.00004 // $40 / MTok
	groupID := int64(77)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformOpenAI,
		RateMultiplier: 0.8,
		ModelRateMultipliers: map[string]float64{
			"gpt-image-1": 0.4,
		},
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       1,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:    PlatformOpenAI,
					Models:      []string{"gpt-image-1"},
					BillingMode: BillingModeToken,
					InputPrice:  &inPrice,
					OutputPrice: &outPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	gw := &OpenAIGatewayService{
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       resolver,
	}

	user := &User{ID: 9, Balance: 100}
	apiKey := &APIKey{ID: 3, UserID: user.ID, GroupID: &groupID, Group: group, User: user}
	account := &Account{ID: 5, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	result := &OpenAIForwardResult{
		Model:         "gpt-image-1",
		UpstreamModel: "gpt-image-1",
		ImageEndpoint: true,
		ImageCount:    1,
		Usage:         OpenAIUsage{InputTokens: 1000, OutputTokens: 1000},
	}

	pricing, err := gw.resolveOpenAIUsagePricing(context.Background(), &OpenAIRecordUsageInput{
		Result:  result,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	}, account)
	require.NoError(t, err)
	require.NotNil(t, pricing)
	require.InDelta(t, 0.4, pricing.Multiplier, 1e-9, "token 模式图片模型应使用模型独立倍率 0.4 而非分组默认 0.8")
	// 原价 = 1000*0.00001 + 1000*0.00004 = 0.05，实扣 = 0.05 * 0.4 = 0.02
	require.InDelta(t, 0.05, pricing.Cost.TotalCost, 1e-9)
	require.InDelta(t, 0.02, pricing.Cost.ActualCost, 1e-9)
}

func TestImageStorageSettingServiceDefaultPreferUpstreamURLFromConfig(t *testing.T) {
	store := &fakeMediaStorage{}
	cfg := config.ImageStorageConfig{
		Enabled:         true,
		Bucket:          "media-bucket",
		Endpoint:        "https://r2.example.com",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		Prefix:          "images/",
		// PreferUpstreamURL 故意留 nil（仅 config.yaml 配置且未显式声明）
	}
	svc := NewImageStorageSettingService(newStubSettingRepo(), reversibleEncryptor{}, nil, func(context.Context, *config.ImageStorageConfig) (ImageStorage, error) {
		return store, nil
	}, cfg)

	settings, err := svc.Get(context.Background())
	require.NoError(t, err)
	require.NotNil(t, settings.PreferUpstreamURL)
	require.True(t, *settings.PreferUpstreamURL)

	uploader, ok := svc.Resolver()()
	require.True(t, ok)
	require.NotNil(t, uploader)
	// 运行时必须与 UI 一致：默认开启上游 URL 优先，不下载不上传 R2
	rewritten, err := uploader.Rewrite(context.Background(), "task_cfg_default", json.RawMessage(`{"data":[{"url":"https://ark.example.com/direct.png"}]}`))
	require.NoError(t, err)
	require.Empty(t, store.savedKeys)
	require.Contains(t, string(rewritten), "https://ark.example.com/direct.png")
}

func TestBuildSeedreamUpstreamModelsRequest(t *testing.T) {
	svc := &AccountTestService{
		cfg: &config.Config{
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
			},
		},
	}
	req, err := svc.buildUpstreamModelsRequest(context.Background(), &Account{
		ID:       10,
		Platform: PlatformSeedream,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "ark-sync-key",
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.MethodGet, req.Method)
	require.Equal(t, "https://ark.cn-beijing.volces.com/api/v3/models", req.URL.String())
	require.Equal(t, "Bearer ark-sync-key", req.Header.Get("Authorization"))
}

func TestNonSeedreamOpenAIImageOutputSizesPreserveLegacy2KRule(t *testing.T) {
	billingSvc := &BillingService{}
	p1k := 0.10
	p2k := 0.20
	defaultPrice := 0.20
	chPricing := &ChannelModelPricing{
		Platform:        PlatformOpenAI,
		Models:          []string{"gpt-image-1"},
		BillingMode:     BillingModeImage,
		PerRequestPrice: &defaultPrice,
		Intervals: []PricingInterval{
			{TierLabel: "1K", PerRequestPrice: &p1k},
			{TierLabel: "2K", PerRequestPrice: &p2k},
		},
	}
	resolver := NewModelPricingResolver(nil, billingSvc)
	resolved := &ResolvedPricing{
		Mode:           BillingModeImage,
		Source:         PricingSourceChannel,
		channelPricing: chPricing,
	}
	resolver.applyRequestTierOverrides(chPricing, resolved)

	// OpenAI 1536x1024 原本按最长边 (1536 <= 2048) 属于 2K (0.20)，绝不能走 Seedream 1.5K -> 1K 降价为 0.10。
	bd, err := billingSvc.CalculateCostUnified(CostInput{
		Model:            "gpt-image-1",
		Group:            &Group{ID: 1, Platform: PlatformOpenAI},
		RequestCount:     1,
		OutputImageSizes: []string{"1536x1024"},
		SizeTier:         "2K",
		RateMultiplier:   1.0,
		Resolver:         resolver,
		Resolved:         resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.20, bd.TotalCost, 1e-9)
	require.InDelta(t, 0.20, bd.ActualCost, 1e-9)
}

func TestModelRateMultiplierAppliesToTokenImageModel(t *testing.T) {
	billingSvc := &BillingService{}
	inPrice := 0.001 // $1000/MTok => 1000 tokens = $1.00 方便验算
	groupID := int64(89)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformOpenAI,
		RateMultiplier: 0.8,
		ModelRateMultipliers: map[string]float64{
			"gpt-image-1": 0.4,
		},
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       1,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:    PlatformOpenAI,
					Models:      []string{"gpt-image-1"},
					BillingMode: BillingModeToken,
					InputPrice:  &inPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	gw := &OpenAIGatewayService{
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       resolver,
	}

	user := &User{ID: 10, Balance: 100}
	apiKey := &APIKey{ID: 4, UserID: user.ID, GroupID: &groupID, Group: group, User: user}
	account := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	result := &OpenAIForwardResult{
		Model:         "gpt-image-1",
		UpstreamModel: "gpt-image-1",
		ImageEndpoint: true,
		ImageCount:    1,
		Usage:         OpenAIUsage{InputTokens: 1000},
	}

	pricing, err := gw.resolveOpenAIUsagePricing(context.Background(), &OpenAIRecordUsageInput{
		Result:  result,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	}, account)
	require.NoError(t, err)
	require.InDelta(t, 1.0, pricing.Cost.TotalCost, 1e-9)
	require.InDelta(t, 0.4, pricing.Cost.ActualCost, 1e-9)
}

func TestEstimateAsyncImageCostIncludesInputImages(t *testing.T) {
	billingSvc := &BillingService{}
	perInput := 0.05
	freeInputs := 0
	defaultOut := 0.23
	groupID := int64(90)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       2,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:            PlatformSeedream,
					Models:              []string{SeedreamDefaultModelID},
					BillingMode:         BillingModeImage,
					PerRequestPrice:     &defaultOut,
					PerInputImagePrice:  &perInput,
					FreeInputImageCount: &freeInputs,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	gw := &OpenAIGatewayService{
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       resolver,
	}
	apiKey := &APIKey{ID: 5, UserID: 11, GroupID: &groupID, Group: group, User: &User{ID: 11}}

	// 14 张输入参考图 * 0.05 + 1 张输出图 * 0.23 = 0.93
	estimated, err := gw.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, SeedreamDefaultModelID, "2K", 1, 14)
	require.NoError(t, err)
	require.InDelta(t, 0.93, estimated, 1e-9)
}

func TestGatewayServiceAppliesModelRateMultiplierForGeminiImage(t *testing.T) {
	billingSvc := &BillingService{}
	price2K := 0.20
	groupID := int64(91)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformGemini,
		RateMultiplier: 1.0,
		ImagePrice2K:   &price2K,
		ModelRateMultipliers: map[string]float64{
			"gemini-3-pro-image": 0.4,
		},
	}
	gw := &GatewayService{
		billingService: billingSvc,
	}
	user := &User{ID: 12, Balance: 100}
	apiKey := &APIKey{ID: 6, UserID: user.ID, GroupID: &groupID, Group: group, User: user}
	account := &Account{ID: 7, Platform: PlatformGemini, Type: AccountTypeAPIKey}
	result := &ForwardResult{
		Model:         "gemini-3-pro-image",
		UpstreamModel: "gemini-3-pro-image",
		ImageCount:    1,
		ImageSize:     "2K",
	}

	pricing := gw.resolveGatewayUsagePricing(context.Background(), &recordUsageCoreInput{
		Result:  result,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	})
	require.NotNil(t, pricing)
	require.InDelta(t, 0.4, pricing.ImageMultiplier, 1e-9)
	require.InDelta(t, 0.20, pricing.Cost.TotalCost, 1e-9)
	require.InDelta(t, 0.08, pricing.Cost.ActualCost, 1e-9)
}

func TestSeedreamStreamDisconnectPreservesDeliveredBase64Image(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)

	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	streamResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: &failingAfterChunkReader{
			chunks: [][]byte{
				[]byte("data: {\"b64_json\":\"" + b64 + "\",\"size\":\"2048x2048\",\"output_format\":\"png\"}\n\n"),
			},
			err: io.ErrUnexpectedEOF,
		},
	}
	gw := &OpenAIGatewayService{
		httpUpstream: &httpUpstreamStub{resp: streamResp},
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true}}},
	}
	account := &Account{
		ID:          1,
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	parsed := &SeedreamParsedRequest{
		Model:    SeedreamDefaultModelID,
		SizeTier: "2K",
		Stream:   true,
		JSONBody: []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"hi","stream":true}`),
	}

	res, err := gw.ForwardSeedream(context.Background(), c, account, parsed, "")
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotNil(t, res)
	require.Equal(t, 1, res.ImageCount)
	require.Equal(t, []string{"2048x2048"}, res.ImageOutputSizes)
	require.Len(t, res.MediaAssets, 1)
	require.Equal(t, MediaCreationAssetSourceInlineOmitted, res.MediaAssets[0].Source)
}

func TestImageResultUploaderPreservesPerItemErrorInMixedBatch(t *testing.T) {
	store := &fakeMediaStorage{}
	uploader := NewImageResultUploader(store, "images/", 0, nil)
	uploader.SetPreferUpstreamURL(true)

	mixed := json.RawMessage(`{"data":[{"url":"https://ark.example.com/ok.png"},{"error":{"code":"ContentFilter","message":"blocked"}}]}`)
	rewritten, err := uploader.Rewrite(context.Background(), "task_mixed", mixed)
	require.NoError(t, err)
	require.Contains(t, string(rewritten), "https://ark.example.com/ok.png")
	require.Contains(t, string(rewritten), "ContentFilter")
	require.Empty(t, store.savedKeys)
}

func TestInflightReservationAppliesModelRateMultiplier(t *testing.T) {
	billingSvc := &BillingService{}
	reqPrice := 1.0
	groupID := int64(92)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			SeedreamDefaultModelID: 10.0,
		},
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       3,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &reqPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	apiKey := &APIKey{ID: 7, UserID: 21, GroupID: &groupID, Group: group, User: &User{ID: 21}}
	req := InflightEstimateRequest{
		Model: SeedreamDefaultModelID,
		Kind:  InflightEstimateImage,
		Units: 1,
	}

	openAIGW := &OpenAIGatewayService{billingService: billingSvc, channelService: chSvc, resolver: resolver}
	est1, ok1 := openAIGW.EstimateInflightReservation(context.Background(), apiKey, req)
	require.True(t, ok1)
	require.InDelta(t, 10.0, est1, 1e-9, "OpenAI/Seedream 网关在途预留必须套用模型独立倍率 10x")

	gw := &GatewayService{billingService: billingSvc, channelService: chSvc, resolver: resolver}
	est2, ok2 := gw.EstimateInflightReservation(context.Background(), apiKey, req)
	require.True(t, ok2)
	require.InDelta(t, 10.0, est2, 1e-9, "通用网关在途预留必须套用模型独立倍率 10x")
}

func TestSeedreamSchedulerAppliesChannelMappingAndRequestedBillingSource(t *testing.T) {
	groupID := int64(93)
	price := 0.23

	// 1. 渠道将 seedream-alias 映射为真实模型 ID，账号白名单仅允许真实模型 ID -> 必须命中该账号
	chRepoAlias := schedulerTestChannelRepo{
		channel: Channel{
			ID:             4,
			Status:         StatusActive,
			RestrictModels: true,
			GroupIDs:       []int64{groupID},
			ModelMapping: map[string]map[string]string{
				PlatformSeedream: {"seedream-alias": SeedreamDefaultModelID},
			},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &price,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	accRepoAlias := schedulerTestOpenAIAccountRepo{
		accounts: []Account{
			{
				ID:          301,
				Name:        "seedream-mapped",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 5,
				Credentials: map[string]any{
					"api_key":       "ark-k",
					"model_mapping": map[string]any{SeedreamDefaultModelID: SeedreamDefaultModelID},
				},
			},
		},
	}
	gwAlias := &OpenAIGatewayService{
		accountRepo:    accRepoAlias,
		channelService: NewChannelService(chRepoAlias, nil, nil, nil, nil),
	}
	sel, _, err := gwAlias.SelectAccountWithSchedulerForSeedream(context.Background(), &groupID, "", "seedream-alias", nil)
	require.NoError(t, err)
	require.Equal(t, int64(301), sel.Account.ID)

	// 2. 渠道开启 RestrictModels 且 billing_model_source=requested，账号将公开模型映射为火山 ep-* 接入点 -> 必须放行
	chRepoRequested := schedulerTestChannelRepo{
		channel: Channel{
			ID:                 5,
			Status:             StatusActive,
			RestrictModels:     true,
			BillingModelSource: BillingModelSourceRequested,
			GroupIDs:           []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &price,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	accRepoEP := schedulerTestOpenAIAccountRepo{
		accounts: []Account{
			{
				ID:          302,
				Name:        "seedream-ep",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 5,
				Credentials: map[string]any{
					"api_key":       "ark-k",
					"model_mapping": map[string]any{SeedreamDefaultModelID: "ep-20261128-volces"},
				},
			},
		},
	}
	gwRequested := &OpenAIGatewayService{
		accountRepo:    accRepoEP,
		channelService: NewChannelService(chRepoRequested, nil, nil, nil, nil),
	}
	selEP, _, err := gwRequested.SelectAccountWithSchedulerForSeedream(context.Background(), &groupID, "", SeedreamDefaultModelID, nil)
	require.NoError(t, err)
	require.Equal(t, int64(302), selEP.Account.ID)
}

func TestSeedreamSSEHandlesLargeBase64LineOver8MiB(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)

	// 构造 9 MiB 的单行 base64 SSE 事件（超过旧 bufio.Scanner 8 MiB 限制）
	largeB64 := strings.Repeat("A", 9*1024*1024)
	payload := "data: {\"b64_json\":\"" + largeB64 + "\",\"size\":\"2048x2048\",\"output_format\":\"png\"}\n\n" +
		"data: {\"usage\":{\"generated_images\":1,\"input_images\":0}}\n\n" +
		"data: [DONE]\n\n"
	streamResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(payload)),
	}
	gw := &OpenAIGatewayService{
		httpUpstream: &httpUpstreamStub{resp: streamResp},
		cfg: &config.Config{
			Gateway:  config.GatewayConfig{UpstreamResponseReadMaxBytes: 32 * 1024 * 1024},
			Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true}},
		},
	}
	account := &Account{
		ID:          1,
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "test-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	parsed := &SeedreamParsedRequest{
		Model:    SeedreamDefaultModelID,
		SizeTier: "2K",
		Stream:   true,
		JSONBody: []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"hi","stream":true,"response_format":"b64_json"}`),
	}

	res, err := gw.ForwardSeedream(context.Background(), c, account, parsed, "")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 1, res.ImageCount)
	require.Len(t, res.MediaAssets, 1)
	require.Greater(t, rec.Body.Len(), 9*1024*1024)
}

func TestAudioBillingAppliesModelRateMultiplier(t *testing.T) {
	billingSvc := &BillingService{}
	unitPrice := 1.0
	groupID := int64(94)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformGrok,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"grok-audio-tts": 0.4,
		},
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       6,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformGrok,
					Models:          []string{"grok-audio-tts"},
					BillingMode:     BillingModePerRequest,
					PerRequestPrice: &unitPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformGrok},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	gw := &OpenAIGatewayService{
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       resolver,
	}
	user := &User{ID: 30, Balance: 100}
	apiKey := &APIKey{ID: 8, UserID: user.ID, GroupID: &groupID, Group: group, User: user}
	account := &Account{ID: 9, Platform: PlatformGrok, Type: AccountTypeAPIKey}
	result := &OpenAIForwardResult{
		Model:         "grok-audio-tts",
		UpstreamModel: "grok-audio-tts",
		AudioUsage:    &AudioUsage{Mode: "tts", DurationOrUnits: 1},
	}

	pricing, err := gw.resolveOpenAIUsagePricing(context.Background(), &OpenAIRecordUsageInput{
		Result:  result,
		APIKey:  apiKey,
		User:    user,
		Account: account,
	}, account)
	require.NoError(t, err)
	require.InDelta(t, 0.4, pricing.Multiplier, 1e-9)
	require.InDelta(t, 1.0, pricing.Cost.TotalCost, 1e-9)
	require.InDelta(t, 0.4, pricing.Cost.ActualCost, 1e-9, "音频计费必须套用模型独立倍率 0.4 而非分组默认 1.0")
}

func TestSeedreamDefaultModelCandidatesUseMediaCatalogNotClaude(t *testing.T) {
	ids := defaultModelsListCandidateIDs(PlatformSeedream)
	require.Contains(t, ids, SeedreamDefaultModelID)
	for _, id := range ids {
		require.False(t, strings.HasPrefix(id, "claude-"), "Seedream 默认候选列表不应回退到 Claude 模型: %s", id)
	}
}

func TestInflightReservationIncludesInputImageCostWithFreeAllowance(t *testing.T) {
	billingSvc := &BillingService{}
	outPrice := 0.23
	inPrice := 0.25
	freeInputs := 2
	groupID := int64(95)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       7,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:            PlatformSeedream,
					Models:              []string{SeedreamDefaultModelID},
					BillingMode:         BillingModeImage,
					PerRequestPrice:     &outPrice,
					PerInputImagePrice:  &inPrice,
					FreeInputImageCount: &freeInputs,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	apiKey := &APIKey{ID: 9, UserID: 31, GroupID: &groupID, Group: group, User: &User{ID: 31}}
	openAIGW := &OpenAIGatewayService{billingService: billingSvc, channelService: chSvc, resolver: resolver}
	gw := &GatewayService{billingService: billingSvc, channelService: chSvc, resolver: resolver}

	// 14 张参考图 - 2 张免费 = 12 张收费 × 0.25 = 3.00，加 1 张输出 0.23 = 3.23
	req14 := InflightEstimateRequest{
		Model:           SeedreamDefaultModelID,
		Kind:            InflightEstimateImage,
		Units:           1,
		InputImageCount: 14,
	}
	est1, ok1 := openAIGW.EstimateInflightReservation(context.Background(), apiKey, req14)
	require.True(t, ok1)
	require.InDelta(t, 3.23, est1, 1e-9)

	est2, ok2 := gw.EstimateInflightReservation(context.Background(), apiKey, req14)
	require.True(t, ok2)
	require.InDelta(t, 3.23, est2, 1e-9)

	// 仅 2 张参考图（完全被免费额度抵扣）：未叠加输入图费，精确按渠道配置的输出价 0.23 预留（不再被硬编码 0.268 覆盖）
	req2 := InflightEstimateRequest{
		Model:           SeedreamDefaultModelID,
		Kind:            InflightEstimateImage,
		Units:           1,
		InputImageCount: 2,
	}
	estFree, okFree := openAIGW.EstimateInflightReservation(context.Background(), apiKey, req2)
	require.True(t, okFree)
	require.InDelta(t, 0.23, estFree, 1e-9)

	// 3 张参考图（抵扣 2 张免费后仅 1 张收费）：0.23 + 1 × 0.25 = 0.48
	req3 := InflightEstimateRequest{
		Model:           SeedreamDefaultModelID,
		Kind:            InflightEstimateImage,
		Units:           1,
		InputImageCount: 3,
	}
	estOneBillable, okOne := openAIGW.EstimateInflightReservation(context.Background(), apiKey, req3)
	require.True(t, okOne)
	require.InDelta(t, 0.48, estOneBillable, 1e-9)

	// 叠加模型独立倍率 2.0：3.23 × 2.0 = 6.46
	group.ModelRateMultipliers = map[string]float64{SeedreamDefaultModelID: 2.0}
	estMult, okMult := openAIGW.EstimateInflightReservation(context.Background(), apiKey, req14)
	require.True(t, okMult)
	require.InDelta(t, 6.46, estMult, 1e-9)
}

func TestLegacyGroupThreeTierImagePricingMapsSeedreamExtendedSizes(t *testing.T) {
	billingSvc := &BillingService{}
	p1k := 0.13
	p2k := 0.23
	p4k := 0.52
	groupID := int64(96)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
		ImagePrice1K:   &p1k,
		ImagePrice2K:   &p2k,
		ImagePrice4K:   &p4k,
	}
	apiKey := &APIKey{ID: 10, UserID: 32, GroupID: &groupID, Group: group, User: &User{ID: 32}}
	gw := &OpenAIGatewayService{billingService: billingSvc}

	cases := []struct {
		size string
		want float64
	}{
		{size: "1K", want: 0.13},
		{size: "1.5K", want: 0.13},
		{size: "2K", want: 0.23},
		{size: "3K", want: 0.52},
		{size: "4K", want: 0.52},
		// 非 Seedream 原始尺寸 1536x1024 仍保留原 2K 规则
		{size: "1536x1024", want: 0.23},
	}
	for _, tc := range cases {
		cost := gw.calculateOpenAIImageCost(context.Background(), SeedreamDefaultModelID, apiKey, &OpenAIForwardResult{
			ImageCount: 1,
			ImageSize:  tc.size,
		}, 1.0)
		require.NotNil(t, cost, "size=%s", tc.size)
		require.InDelta(t, tc.want, cost.ActualCost, 1e-9, "size=%s 传统分组三档价映射错误", tc.size)
	}
}

func TestResponseModelSwitchRecomputesModelRateMultiplier(t *testing.T) {
	billingSvc := &BillingService{}
	baseInPrice := 0.0002  // 1000 tokens -> $0.20
	cheapInPrice := 0.0001 // 1000 tokens -> $0.10
	groupID := int64(97)
	user := &User{ID: 33, Balance: 100}

	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       8,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:    PlatformOpenAI,
					Models:      []string{"resp-base-model"},
					BillingMode: BillingModeToken,
					InputPrice:  &baseInPrice,
				},
				{
					Platform:    PlatformOpenAI,
					Models:      []string{"resp-cheap-model"},
					BillingMode: BillingModeToken,
					InputPrice:  &cheapInPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)

	// 1. OpenAI 网关：采纳更便宜响应模型时必须按响应模型的独立倍率 0.2 计费（$0.10 × 0.2 = $0.02）
	group := &Group{
		ID:             groupID,
		Platform:       PlatformOpenAI,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"resp-cheap-model": 0.2,
		},
	}
	apiKey := &APIKey{ID: 11, UserID: user.ID, GroupID: &groupID, Group: group, User: user}
	account := &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	openAIGW := &OpenAIGatewayService{billingService: billingSvc, channelService: chSvc, resolver: resolver}

	pricing, err := openAIGW.resolveOpenAIUsagePricing(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			Model:                 "resp-base-model",
			UpstreamModel:         "resp-base-model",
			UpstreamResponseModel: "resp-cheap-model",
			Usage:                 OpenAIUsage{InputTokens: 1000},
		},
		APIKey:  apiKey,
		User:    user,
		Account: account,
		ChannelUsageFields: ChannelUsageFields{
			OriginalModel:      "resp-base-model",
			ChannelMappedModel: "resp-base-model",
			BillingModelSource: BillingModelSourceResponse,
		},
	}, account)
	require.NoError(t, err)
	require.InDelta(t, 0.2, pricing.Multiplier, 1e-9)
	require.InDelta(t, 0.10, pricing.Cost.TotalCost, 1e-9)
	require.InDelta(t, 0.02, pricing.Cost.ActualCost, 1e-9)

	// 2. 通用 GatewayService：采纳响应模型时重算倍率（0.2 -> $0.02），且不把原模型独立倍率泄漏到未配置的响应模型
	gw := &GatewayService{billingService: billingSvc, channelService: chSvc, resolver: resolver}
	gwPricing := gw.resolveGatewayUsagePricing(context.Background(), &recordUsageCoreInput{
		Result: &ForwardResult{
			Model:                 "resp-base-model",
			UpstreamModel:         "resp-base-model",
			UpstreamResponseModel: "resp-cheap-model",
			Usage:                 ClaudeUsage{InputTokens: 1000},
		},
		APIKey:  apiKey,
		User:    user,
		Account: account,
		ChannelUsageFields: ChannelUsageFields{
			OriginalModel:      "resp-base-model",
			ChannelMappedModel: "resp-base-model",
			BillingModelSource: BillingModelSourceResponse,
		},
	})
	require.NotNil(t, gwPricing)
	require.InDelta(t, 0.2, gwPricing.Multiplier, 1e-9)
	require.InDelta(t, 0.02, gwPricing.Cost.ActualCost, 1e-9)

	// 原模型有 0.8 覆盖、响应模型无覆盖 -> 切到响应模型后应回到分组默认倍率 1.0（$0.10）
	groupNoRespOverride := &Group{
		ID:             groupID,
		Platform:       PlatformOpenAI,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"resp-base-model": 0.8,
		},
	}
	apiKeyNoResp := &APIKey{ID: 12, UserID: user.ID, GroupID: &groupID, Group: groupNoRespOverride, User: user}
	gwPricingFallback := gw.resolveGatewayUsagePricing(context.Background(), &recordUsageCoreInput{
		Result: &ForwardResult{
			Model:                 "resp-base-model",
			UpstreamModel:         "resp-base-model",
			UpstreamResponseModel: "resp-cheap-model",
			Usage:                 ClaudeUsage{InputTokens: 1000},
		},
		APIKey:  apiKeyNoResp,
		User:    user,
		Account: account,
		ChannelUsageFields: ChannelUsageFields{
			OriginalModel:      "resp-base-model",
			ChannelMappedModel: "resp-base-model",
			BillingModelSource: BillingModelSourceResponse,
		},
	})
	require.NotNil(t, gwPricingFallback)
	require.InDelta(t, 1.0, gwPricingFallback.Multiplier, 1e-9)
	require.InDelta(t, 0.10, gwPricingFallback.Cost.ActualCost, 1e-9)
}

func TestParseSeedreamMultipartDecodesStructuredJSONAndExpectedOutput(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("model", SeedreamDefaultModelID))
	require.NoError(t, mw.WriteField("prompt", "{keep braces as literal prompt}"))
	require.NoError(t, mw.WriteField("sequential_image_generation", "auto"))
	require.NoError(t, mw.WriteField("sequential_image_generation_options", `{"max_images":4}`))
	require.NoError(t, mw.WriteField("tools", `[{"type":"web_search"}]`))
	require.NoError(t, mw.WriteField("optimize_prompt_options", `{"mode":"standard"}`))
	require.NoError(t, mw.WriteField("seed", "42"))
	fw, err := mw.CreateFormFile("image", "ref.png")
	require.NoError(t, err)
	_, err = fw.Write([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	parsed, err := ParseSeedreamRequest(mw.FormDataContentType(), buf.Bytes())
	require.NoError(t, err)
	require.Equal(t, 4, parsed.ExpectedOutput, "应从 sequential_image_generation_options.max_images 提取预期输出张数")
	require.Equal(t, 1, parsed.InputImages)

	seqOpts := gjson.GetBytes(parsed.JSONBody, "sequential_image_generation_options")
	require.True(t, seqOpts.IsObject(), "sequential_image_generation_options 必须是 JSON 对象而非字符串")
	require.Equal(t, int64(4), seqOpts.Get("max_images").Int())

	tools := gjson.GetBytes(parsed.JSONBody, "tools")
	require.True(t, tools.IsArray(), "tools 必须是 JSON 数组而非字符串")
	require.Equal(t, "web_search", tools.Get("0.type").String())

	optPrompt := gjson.GetBytes(parsed.JSONBody, "optimize_prompt_options")
	require.True(t, optPrompt.IsObject(), "optimize_prompt_options 必须是 JSON 对象而非字符串")
	require.Equal(t, "standard", optPrompt.Get("mode").String())

	promptField := gjson.GetBytes(parsed.JSONBody, "prompt")
	require.Equal(t, gjson.String, promptField.Type, "prompt 即使带花括号也必须保留字符串类型")
	require.Equal(t, "{keep braces as literal prompt}", promptField.String())

	seedField := gjson.GetBytes(parsed.JSONBody, "seed")
	require.Equal(t, gjson.Number, seedField.Type)
	require.Equal(t, int64(42), seedField.Int())
}

func TestProfitControlGateAppliesModelRateMultiplier(t *testing.T) {
	groupID := int64(98)
	// 默认倍率 1.0，最低利润率 30%，模型独立倍率 0.1（且不叠高峰）-> 阈值应为 0.1 × 0.7 = 0.07
	openAIGroup := &Group{
		ID:                   groupID,
		Platform:             PlatformOpenAI,
		Status:               StatusActive,
		Hydrated:             true,
		RateMultiplier:       1.0,
		ProfitControlEnabled: true,
		ProfitMinMargin:      0.30,
		PeakRateEnabled:      true,
		PeakRateMultiplier:   2.0,
		PeakStart:            "00:00",
		PeakEnd:              "23:59",
		ModelRateMultipliers: map[string]float64{
			"low-margin-model": 0.1,
		},
	}
	lossRate := 0.5
	lossAccount := &Account{
		ID:             801,
		Platform:       PlatformOpenAI,
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: &lossRate,
	}

	ctxOpenAI := context.WithValue(context.Background(), ctxkey.Group, openAIGroup)
	openAIGW := &OpenAIGatewayService{}
	gate := openAIGW.resolveOpenAIProfitControlGateForModel(ctxOpenAI, &groupID, "low-margin-model")
	require.NotNil(t, gate)
	require.InDelta(t, 0.1, gate.groupRate, 1e-9)
	require.InDelta(t, 1.0, gate.peakRate, 1e-9, "模型独立倍率不叠加高峰倍率")
	require.InDelta(t, 0.07, gate.threshold, 1e-9)
	gateCtx := context.WithValue(ctxOpenAI, openAIProfitControlGateCtxKey{}, gate)
	vetoed, vetoReason := openAIProfitControlVetoReason(gateCtx, lossAccount)
	require.True(t, vetoed, "0.5 倍率亏损账号必须被 0.07 利润门否决")
	require.NotEmpty(t, vetoReason)

	// 通用 GatewayService（Anthropic/Gemini 等）同样必须同步模型独立倍率
	anthGroup := *openAIGroup
	anthGroup.Platform = PlatformAnthropic
	anthLossAccount := *lossAccount
	anthLossAccount.Platform = PlatformAnthropic
	ctxGW := context.WithValue(context.Background(), ctxkey.Group, &anthGroup)
	ctxGW, _ = WithGatewayTokenRequestPricing(ctxGW)
	gw := &GatewayService{}
	ctxGW = gw.withGatewayProfitControlGateForModel(ctxGW, &groupID, "low-margin-model")
	gwGate, ok := ctxGW.Value(openAIProfitControlGateCtxKey{}).(*openAIProfitControlGate)
	require.True(t, ok)
	require.NotNil(t, gwGate)
	require.InDelta(t, 0.1, gwGate.groupRate, 1e-9)
	require.InDelta(t, 1.0, gwGate.peakRate, 1e-9)
	require.InDelta(t, 0.07, gwGate.threshold, 1e-9)
	gwVetoed, gwReason := openAIProfitControlVetoReason(ctxGW, &anthLossAccount)
	require.True(t, gwVetoed, "通用网关 0.5 倍率亏损账号必须被否决")
	require.NotEmpty(t, gwReason)
}

func TestInflightReservationIncludesAccountMappedHigherModelRate(t *testing.T) {
	billingSvc := &BillingService{}
	reqPrice := 1.0
	groupID := int64(99)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformOpenAI,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"high-mult-target": 10.0,
		},
	}

	// 场景 1：请求别名和账号映射目标均有定价，但仅映射目标配置了 10x 模型独立倍率 -> 预留必须为 10.0 而非 1.0
	chRepoBothPriced := schedulerTestChannelRepo{
		channel: Channel{
			ID:       9,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformOpenAI,
					Models:          []string{"alias-model", "high-mult-target"},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &reqPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc1 := NewChannelService(chRepoBothPriced, nil, nil, nil, nil)
	deps1 := inflightEstimateDeps{
		billing:  billingSvc,
		resolver: NewModelPricingResolver(chSvc1, billingSvc),
		accountMappedModels: func(_ context.Context, _ *APIKey, model string) []string {
			if model == "alias-model" {
				return []string{"high-mult-target"}
			}
			return nil
		},
	}
	apiKey := &APIKey{ID: 15, UserID: 41, GroupID: &groupID, Group: group, User: &User{ID: 41}}
	req := InflightEstimateRequest{Model: "alias-model", Kind: InflightEstimateImage, Units: 1}
	est1, ok1 := deps1.estimate(context.Background(), apiKey, req)
	require.True(t, ok1)
	require.InDelta(t, 10.0, est1, 1e-9, "账号映射到 10x 独立倍率模型时在途预留必须为 10.0")

	// 场景 2：仅请求别名有定价，映射目标本身无单独定价但命中 10x 模型倍率（结算候选链包含 UpstreamModel）-> 预留同样必须为 10.0
	chRepoAliasOnly := schedulerTestChannelRepo{
		channel: Channel{
			ID:       10,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformOpenAI,
					Models:          []string{"alias-model"},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &reqPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc2 := NewChannelService(chRepoAliasOnly, nil, nil, nil, nil)
	deps2 := inflightEstimateDeps{
		billing:  billingSvc,
		resolver: NewModelPricingResolver(chSvc2, billingSvc),
		accountMappedModels: func(_ context.Context, _ *APIKey, model string) []string {
			if model == "alias-model" {
				return []string{"high-mult-target"}
			}
			return nil
		},
	}
	est2, ok2 := deps2.estimate(context.Background(), apiKey, req)
	require.True(t, ok2)
	require.InDelta(t, 10.0, est2, 1e-9, "映射目标无单独定价但命中 10x 独立倍率时，在途预留仍必须为 10.0")
}

type batchImagePricingGroupRepoStub struct {
	GroupRepository
	group *Group
}

func (r batchImagePricingGroupRepoStub) GetByIDLite(_ context.Context, id int64) (*Group, error) {
	if r.group != nil && r.group.ID == id {
		cp := *r.group
		return &cp, nil
	}
	return nil, ErrGroupNotFound
}

func TestBatchImagePricingSnapshotAppliesModelRateMultiplier(t *testing.T) {
	groupID := int64(100)
	price2K := 0.20
	group := &Group{
		ID:                           groupID,
		Platform:                     PlatformGemini,
		AllowBatchImageGeneration:    true,
		RateMultiplier:               1.0,
		ImagePrice2K:                 &price2K,
		BatchImageDiscountMultiplier: 0.5,
		BatchImageHoldMultiplier:     0.6,
		ModelRateMultipliers: map[string]float64{
			"gemini-3-pro-image": 0.4,
		},
	}
	svc := &BatchImagePublicService{
		GroupRepo: batchImagePricingGroupRepoStub{group: group},
	}
	snap, err := svc.resolvePricingSnapshot(
		context.Background(),
		BatchImageOwner{UserID: 55, GroupID: &groupID},
		BatchImageSubmitRequest{
			Model:     "gemini-3-pro-image",
			ImageSize: "2K",
			Items:     make([]BatchImageSubmitItem, 2),
		},
		PlatformGemini,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.InDelta(t, 0.4, snap.GroupRateMultiplier, 1e-9, "批量生图快照必须应用模型独立倍率 0.4")
	// 0.20 × 0.4 × 0.5 = 0.04；Hold: 0.20 × 0.4 × 0.6 × 2 = 0.096
	require.InDelta(t, 0.04, snap.BillableUnitPrice, 1e-9)
	require.InDelta(t, 0.096, snap.HoldAmount, 1e-9)
}

func TestSeedreamSchedulerSkipsModelRateLimitedAccount(t *testing.T) {
	groupID := int64(101)
	accRepo := schedulerTestOpenAIAccountRepo{
		accounts: []Account{
			{
				ID:          401,
				Name:        "seedream-model-cooled",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Priority:    1,
				Concurrency: 5,
				Credentials: map[string]any{"api_key": "ark-1"},
				Extra: map[string]any{
					"model_rate_limits": map[string]any{
						SeedreamDefaultModelID: map[string]any{
							"rate_limit_reset_at": time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
						},
					},
				},
			},
			{
				ID:          402,
				Name:        "seedream-healthy",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Priority:    2,
				Concurrency: 5,
				Credentials: map[string]any{"api_key": "ark-2"},
			},
		},
	}
	gw := &OpenAIGatewayService{accountRepo: accRepo}

	// 目标模型处于冷却期：即使账号级 IsSchedulable() 为 true 且优先级更高，也必须跳过 401 选中 402
	require.True(t, accRepo.accounts[0].IsSchedulable())
	require.False(t, accRepo.accounts[0].IsSchedulableForModel(SeedreamDefaultModelID))
	sel, _, err := gw.SelectAccountWithSchedulerForSeedream(context.Background(), &groupID, "", SeedreamDefaultModelID, nil)
	require.NoError(t, err)
	require.NotNil(t, sel)
	require.Equal(t, int64(402), sel.Account.ID, "处于模型级限流冷却中的 Seedream 账号必须被跳过")

	// 传入短别名 seedream-5-5 时同样按实际转发的完整型号检查冷却，避免绕过限流状态命中 401
	selAlias, _, err := gw.SelectAccountWithSchedulerForSeedream(context.Background(), &groupID, "", "seedream-5-5", nil)
	require.NoError(t, err)
	require.NotNil(t, selAlias)
	require.Equal(t, int64(402), selAlias.Account.ID, "短别名请求必须同步命中实际转发模型的限流冷却状态")

	// 同一账号的其他未冷却模型仍可优先调度 401
	selOther, _, err := gw.SelectAccountWithSchedulerForSeedream(context.Background(), &groupID, "", "doubao-seedream-5-0-260128", nil)
	require.NoError(t, err)
	require.NotNil(t, selOther)
	require.Equal(t, int64(401), selOther.Account.ID)
}

type orphanReconcileCreationRepo struct {
	mu      sync.Mutex
	records []MediaCreationRecord
	updates []MediaCreationUpdatePatch
}

func (r *orphanReconcileCreationRepo) Create(_ context.Context, rec *MediaCreationRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, *rec)
	return nil
}

func (r *orphanReconcileCreationRepo) UpdateByTaskID(_ context.Context, patch MediaCreationUpdatePatch) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, patch)
	return nil
}

func (r *orphanReconcileCreationRepo) ListByUser(_ context.Context, filter MediaCreationListFilter) (*MediaCreationListResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := make([]MediaCreationRecord, len(r.records))
	copy(items, r.records)
	return &MediaCreationListResult{Items: items, Total: int64(len(items)), Page: 1, PageSize: 20, Pages: 1}, nil
}

func (r *orphanReconcileCreationRepo) GetByIDForUser(_ context.Context, userID, id int64) (*MediaCreationRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.records {
		if r.records[i].ID == id && r.records[i].UserID == userID {
			cp := r.records[i]
			return &cp, nil
		}
	}
	return nil, ErrMediaCreationNotFound
}

func (r *orphanReconcileCreationRepo) DeleteByIDForUser(_ context.Context, _, _ int64) error {
	return nil
}

func (r *orphanReconcileCreationRepo) DeleteOlderThan(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

type orphanImageTaskStoreStub struct {
	mu       sync.Mutex
	tasks    map[string]*ImageTaskRecord
	getCalls int
}

func (s *orphanImageTaskStoreStub) Save(_ context.Context, task *ImageTaskRecord, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *task
	s.tasks[task.ID] = &cp
	return nil
}

func (s *orphanImageTaskStoreStub) Get(_ context.Context, id string) (*ImageTaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getCalls++
	t, ok := s.tasks[id]
	if !ok {
		return nil, ErrImageTaskNotFound
	}
	cp := *t
	return &cp, nil
}

func TestMediaCreationServiceReconcilesOrphanedAsyncTasksOnQuery(t *testing.T) {
	now := time.Now().UTC()
	store := &orphanImageTaskStoreStub{
		tasks: map[string]*ImageTaskRecord{
			"task_dead_lease": {
				ID:       "task_dead_lease",
				UserID:   77,
				APIKeyID: 12,
				Status:   string(MediaCreationStatusIndeterminate),
				Error:    json.RawMessage(`{"message":"task execution was interrupted before completion could be confirmed"}`),
			},
		},
	}
	taskSvc := NewImageTaskService(store)
	repo := &orphanReconcileCreationRepo{
		records: []MediaCreationRecord{
			{
				ID:        1,
				UserID:    77,
				APIKeyID:  12,
				Platform:  PlatformSeedream,
				Mode:      "async",
				TaskID:    "task_dead_lease",
				Status:    MediaCreationStatusProcessing,
				Progress:  10,
				CreatedAt: now.Add(-1 * time.Minute),
			},
			{
				ID:        2,
				UserID:    77,
				APIKeyID:  12,
				Platform:  PlatformSeedream,
				Mode:      "async",
				TaskID:    "task_redis_expired",
				Status:    MediaCreationStatusProcessing,
				Progress:  10,
				CreatedAt: now.Add(-10 * time.Minute),
			},
			{
				ID:        3,
				UserID:    77,
				APIKeyID:  12,
				Platform:  PlatformSeedream,
				Mode:      "async",
				TaskID:    "task_already_done",
				Status:    MediaCreationStatusSucceeded,
				Progress:  100,
				CreatedAt: now.Add(-5 * time.Minute),
			},
		},
	}
	creationSvc := ProvideMediaCreationService(repo, taskSvc)

	res, err := creationSvc.ListByUser(context.Background(), MediaCreationListFilter{UserID: 77})
	require.NoError(t, err)
	require.Len(t, res.Items, 3)

	// 1. 租约失效任务立即校准为 indeterminate 并推送持久化补丁
	require.Equal(t, MediaCreationStatusIndeterminate, res.Items[0].Status)
	require.Equal(t, 0, res.Items[0].Progress)
	require.NotEmpty(t, res.Items[0].ErrorMessage)

	// 2. Redis 中已消失且超过宽限期的任务校准为 indeterminate
	require.Equal(t, MediaCreationStatusIndeterminate, res.Items[1].Status)
	require.NotEmpty(t, res.Items[1].ErrorMessage)

	// 3. 已终态记录保持原状且不额外触发 Redis Get（仅前 2 条未终态记录调用 Get）
	require.Equal(t, MediaCreationStatusSucceeded, res.Items[2].Status)
	require.Equal(t, 2, store.getCalls, "已完成创作记录不得触发额外 Redis 查询")

	creationSvc.Stop()
	require.Len(t, repo.updates, 2, "两条失联异步记录都应异步回写数据库终态")
	require.Equal(t, "task_dead_lease", repo.updates[0].TaskID)
	require.Equal(t, MediaCreationStatusIndeterminate, repo.updates[0].Status)
	require.Equal(t, "task_redis_expired", repo.updates[1].TaskID)
	require.Equal(t, MediaCreationStatusIndeterminate, repo.updates[1].Status)
}

func TestSeedreamModerationBodyIncludesReferenceImages(t *testing.T) {
	// 1. JSON 单图 + 额外图
	jsonBody := []byte(`{
		"model": "doubao-seedream-5-5-261028",
		"prompt": "edit background",
		"image": "https://example.com/ref1.png",
		"additional_images": ["https://example.com/ref2.png"]
	}`)
	parsedJSON, err := ParseSeedreamRequest("application/json", jsonBody)
	require.NoError(t, err)
	require.Equal(t, 2, parsedJSON.InputImages)
	modJSON := ExtractContentModerationInput(ContentModerationProtocolOpenAIImages, parsedJSON.ModerationBody)
	require.Equal(t, "edit background", modJSON.Text)
	require.Len(t, modJSON.Images, 2, "JSON 参考图必须纳入内容审核输入")

	// 2. 空 prompt 纯图编辑仍需触发图片审核
	imgOnlyBody := []byte(`{"model":"doubao-seedream-5-5-261028","image":"https://example.com/only.png"}`)
	parsedImgOnly, err := ParseSeedreamRequest("application/json", imgOnlyBody)
	require.NoError(t, err)
	require.NotEmpty(t, parsedImgOnly.ModerationBody)
	modImgOnly := ExtractContentModerationInput(ContentModerationProtocolOpenAIImages, parsedImgOnly.ModerationBody)
	require.Len(t, modImgOnly.Images, 1, "空 prompt 纯图编辑同样必须纳入图片审核")

	// 3. Multipart 上传参考图同样必须纳入审核
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("model", SeedreamDefaultModelID))
	require.NoError(t, mw.WriteField("prompt", "recolor shirt"))
	fw, err := mw.CreateFormFile("image", "shirt.png")
	require.NoError(t, err)
	_, err = fw.Write([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	parsedMP, err := ParseSeedreamRequest(mw.FormDataContentType(), buf.Bytes())
	require.NoError(t, err)
	modMP := ExtractContentModerationInput(ContentModerationProtocolOpenAIImages, parsedMP.ModerationBody)
	require.Equal(t, "recolor shirt", modMP.Text)
	require.Len(t, modMP.Images, 1, "Multipart 参考图必须以 data URL 纳入图片审核")
}

func TestProfitControlVetoUsesAccountMappedModelRateMultiplier(t *testing.T) {
	groupID := int64(102)
	// 默认倍率 1.0，最低利润率 30% -> 常规阈值 0.7；
	// 账号映射后的目标模型配置了 0.1 倍率 -> 映射该模型的账号阈值应降为 0.07。
	openAIGroup := &Group{
		ID:                   groupID,
		Platform:             PlatformOpenAI,
		Status:               StatusActive,
		Hydrated:             true,
		RateMultiplier:       1.0,
		ProfitControlEnabled: true,
		ProfitMinMargin:      0.30,
		ModelRateMultipliers: map[string]float64{
			"mapped-low-model": 0.1,
		},
	}
	accRate := 0.5
	mappedLossAcc := &Account{
		ID:             811,
		Platform:       PlatformOpenAI,
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: &accRate,
		Credentials: map[string]any{
			"model_mapping": map[string]any{
				"public-alias": "mapped-low-model",
			},
		},
	}
	unmappedSafeAcc := &Account{
		ID:             812,
		Platform:       PlatformOpenAI,
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: &accRate,
	}

	// OpenAI 网关
	ctxOpenAI := context.WithValue(context.Background(), ctxkey.Group, openAIGroup)
	openAIGW := &OpenAIGatewayService{}
	ctxOpenAI = openAIGW.withOpenAIProfitControlGateForModel(ctxOpenAI, &groupID, "public-alias")
	ctxOpenAI = withProfitControlUnknownModelProtection(ctxOpenAI, BillingModelSourceUpstream, "public-alias", nil, nil, &groupID)

	vetoed, reason := openAIProfitControlVetoReason(ctxOpenAI, mappedLossAcc)
	require.True(t, vetoed, "映射到 0.1 低倍率模型的 0.5 成本账号必须被利润门否决")
	require.NotEmpty(t, reason)

	safeVetoed, _ := openAIProfitControlVetoReason(ctxOpenAI, unmappedSafeAcc)
	require.False(t, safeVetoed, "未映射到低倍率模型的 0.5 成本账号应按 0.7 阈值正常放行")

	// 通用 GatewayService（Anthropic/Gemini）
	anthGroup := *openAIGroup
	anthGroup.Platform = PlatformAnthropic
	anthLossAcc := *mappedLossAcc
	anthLossAcc.Platform = PlatformAnthropic
	ctxGW := context.WithValue(context.Background(), ctxkey.Group, &anthGroup)
	ctxGW, _ = WithGatewayTokenRequestPricing(ctxGW)
	gw := &GatewayService{}
	ctxGW = gw.withGatewayProfitControlGateForModel(ctxGW, &groupID, "public-alias")
	ctxGW = withProfitControlUnknownModelProtection(ctxGW, BillingModelSourceUpstream, "public-alias", nil, nil, &groupID)
	gwVetoed, gwReason := openAIProfitControlVetoReason(ctxGW, &anthLossAcc)
	require.True(t, gwVetoed, "通用网关映射到低倍率模型的亏损账号同样必须被否决")
	require.NotEmpty(t, gwReason)
}

type seedreamSnapshotAccountRepo struct {
	AccountRepository
	accounts       []Account
	queriedBuckets [][]string
}

func (r *seedreamSnapshotAccountRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, platforms []string, _ bool) ([]Account, error) {
	r.queriedBuckets = append(r.queriedBuckets, append([]string(nil), platforms...))
	want := make(map[string]struct{}, len(platforms))
	for _, p := range platforms {
		want[p] = struct{}{}
	}
	out := make([]Account, 0, len(r.accounts))
	for _, acc := range r.accounts {
		if _, ok := want[acc.Platform]; ok {
			out = append(out, acc)
		}
	}
	return out, nil
}

func TestSeedreamInflightReservationReadsSeedreamSnapshotBucketForMappedModel(t *testing.T) {
	billingSvc := &BillingService{}
	reqPrice := 1.0
	groupID := int64(103)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"seedream-10x-target": 10.0,
		},
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       11,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{"seedream-alias", "seedream-10x-target"},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &reqPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	accRepo := &seedreamSnapshotAccountRepo{
		accounts: []Account{
			{
				ID:          411,
				Name:        "seedream-mapped-10x",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 5,
				Credentials: map[string]any{
					"api_key":       "ark-key",
					"model_mapping": map[string]any{"seedream-alias": "seedream-10x-target"},
				},
			},
		},
	}
	snapSvc := NewSchedulerSnapshotService(nil, nil, accRepo, nil, nil)
	t.Cleanup(snapSvc.Stop)
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	gw := &OpenAIGatewayService{
		billingService:    billingSvc,
		channelService:    chSvc,
		resolver:          NewModelPricingResolver(chSvc, billingSvc),
		schedulerSnapshot: snapSvc,
	}
	apiKey := &APIKey{ID: 18, UserID: 44, GroupID: &groupID, Group: group, User: &User{ID: 44}}
	est, ok := gw.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
		Model: "seedream-alias",
		Kind:  InflightEstimateImage,
		Units: 1,
	})
	require.True(t, ok)
	require.NotEmpty(t, accRepo.queriedBuckets)
	require.Equal(t, []string{PlatformSeedream}, accRepo.queriedBuckets[0], "必须查询 seedream 快照桶而非 openai 桶")
	require.InDelta(t, 10.0, est, 1e-9, "Seedream 在途预留必须从 seedream 快照桶读取账号映射并预留 10.0")
}

func TestOpenAIAndGrokImageInputCountParsing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// 1. OpenAI multipart 编辑带 2 张参考图
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("model", "gpt-image-1"))
	require.NoError(t, mw.WriteField("prompt", "merge two cats"))
	for _, fn := range []string{"a.png", "b.png"} {
		fw, err := mw.CreateFormFile("image[]", fn)
		require.NoError(t, err)
		_, err = fw.Write([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(buf.Bytes()))
	c.Request.Header.Set("Content-Type", mw.FormDataContentType())
	gw := &OpenAIGatewayService{}
	parsedOpenAI, err := gw.ParseOpenAIImagesRequest(c, buf.Bytes())
	require.NoError(t, err)
	require.Equal(t, 2, parsedOpenAI.InputImageCount())

	// 2. Grok JSON 编辑带 2 张参考图
	grokBody := []byte(`{"model":"grok-imagine-image","prompt":"stylize","images":[{"url":"https://a.com/1.png"},{"url":"https://a.com/2.png"}]}`)
	parsedGrok := ParseGrokMediaRequest("application/json", grokBody)
	require.Equal(t, "stylize", parsedGrok.Prompt)
	require.Equal(t, 2, parsedGrok.InputImageCount())
}

func TestAccountStatsPricingIncludesInputImagesWithFreeAllowance(t *testing.T) {
	groupID := int64(104)
	outPrice := 0.23
	inPrice := 0.05
	freeZero := 0
	freeOne := 1

	makeCS := func(free *int) *ChannelService {
		chRepo := schedulerTestChannelRepo{
			channel: Channel{
				ID:       12,
				Status:   StatusActive,
				GroupIDs: []int64{groupID},
				AccountStatsPricingRules: []AccountStatsPricingRule{
					{
						Name:     "seedream-stats",
						GroupIDs: []int64{groupID},
						Pricing: []ChannelModelPricing{
							{
								Platform:            PlatformSeedream,
								Models:              []string{SeedreamDefaultModelID},
								BillingMode:         BillingModeImage,
								PerRequestPrice:     &outPrice,
								PerInputImagePrice:  &inPrice,
								FreeInputImageCount: free,
							},
						},
					},
				},
			},
			groupPlatforms: map[int64]string{groupID: PlatformSeedream},
		}
		return NewChannelService(chRepo, nil, nil, nil, nil)
	}

	// 3 张参考图 × 0.05 + 1 张输出 0.23 = 0.38
	log1 := &UsageLog{ImageCount: 1}
	applyAccountStatsCostWithImageInput(
		context.Background(), log1, makeCS(&freeZero), nil,
		901, groupID, SeedreamDefaultModelID, SeedreamDefaultModelID,
		UsageTokens{}, 0.38, time.Now(), "", 3,
	)
	require.NotNil(t, log1.AccountStatsCost)
	require.InDelta(t, 0.38, *log1.AccountStatsCost, 1e-9, "账号统计自定义规则必须计入参考图费用 3×0.05+0.23=0.38")

	// 抵扣 1 张免费图：2 × 0.05 + 0.23 = 0.33
	log2 := &UsageLog{ImageCount: 1}
	applyAccountStatsCostWithImageInput(
		context.Background(), log2, makeCS(&freeOne), nil,
		901, groupID, SeedreamDefaultModelID, SeedreamDefaultModelID,
		UsageTokens{}, 0.33, time.Now(), "", 3,
	)
	require.NotNil(t, log2.AccountStatsCost)
	require.InDelta(t, 0.33, *log2.AccountStatsCost, 1e-9)
}

type multiBatchCleanupRepo struct {
	orphanReconcileCreationRepo
	remaining int64
	calls     int
}

func (r *multiBatchCleanupRepo) DeleteOlderThan(_ context.Context, _ time.Time, limit int) (int64, error) {
	r.calls++
	if r.remaining <= 0 {
		return 0, nil
	}
	del := int64(limit)
	if r.remaining < del {
		del = r.remaining
	}
	r.remaining -= del
	return del, nil
}

func TestMediaCreationCleanupCycleDrainsMultipleBatches(t *testing.T) {
	repo := &multiBatchCleanupRepo{remaining: 5500}
	svc := NewMediaCreationService(repo)
	t.Cleanup(svc.Stop)

	deleted := svc.runCleanupCycle()
	require.Equal(t, int64(5500), deleted, "单清理周期应连续分批删空 5500 条过期记录")
	require.Equal(t, 3, repo.calls, "5500 条按 2000/批 应执行 3 批（2000+2000+1500）")
	require.Equal(t, int64(0), repo.remaining)
}

type seedreamFnHTTPUpstream struct {
	HTTPUpstream
	fn func(req *http.Request, accountID int64) (*http.Response, error)
}

func (u *seedreamFnHTTPUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	return u.fn(req, accountID)
}

func (u *seedreamFnHTTPUpstream) DoWithTLS(req *http.Request, _ string, accountID int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.fn(req, accountID)
}

type seedreamFailingDownstreamWriter struct {
	gin.ResponseWriter
	writeCalls int
}

func (w *seedreamFailingDownstreamWriter) Write(_ []byte) (int, error) {
	w.writeCalls++
	return 0, errors.New("broken pipe")
}

func TestSeedreamForwardDetachesUpstreamContextOnClientCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		Gateway: config.GatewayConfig{ImageStreamDataIntervalTimeout: 2},
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
		},
	}
	account := &Account{
		ID:          9101,
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "ark-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	parsed := &SeedreamParsedRequest{
		Model:       SeedreamDefaultModelID,
		Size:        "2K",
		SizeTier:    "2K",
		InputImages: 1,
		JSONBody:    []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"a mountain lake"}`),
	}

	// 1. 非流式：客户端请求进入上游后立刻 cancel，脱钩上下文不应被立即取消，并具备有界 drain 上限
	clientCtx, cancelClient := context.WithCancel(context.Background())
	var sawUpstreamCtxErr error
	var drainAliveBeforeTimeout bool
	upstream := &seedreamFnHTTPUpstream{
		fn: func(req *http.Request, _ int64) (*http.Response, error) {
			attemptCtx, release := pkghttputil.NewUpstreamAttemptContext(req.Context(), 50*time.Millisecond)
			defer release()
			cancelClient()
			time.Sleep(15 * time.Millisecond)
			sawUpstreamCtxErr = req.Context().Err()
			drainAliveBeforeTimeout = attemptCtx.Err() == nil
			body := `{"model":"doubao-seedream-5-5-261028","data":[{"url":"https://ark.example.com/out.png","size":"2048x2048"}],"usage":{"generated_images":1,"input_images":1}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"req-detach-1"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		},
	}
	gw := &OpenAIGatewayService{httpUpstream: upstream, cfg: cfg}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil).WithContext(clientCtx)

	res, err := gw.ForwardSeedream(clientCtx, c, account, parsed, "")
	require.NoError(t, err, "客户端提前取消后应继续读完上游生图结果以完成记账")
	require.NoError(t, sawUpstreamCtxErr)
	require.True(t, drainAliveBeforeTimeout, "有界 drain 窗口内尝试上下文应保持存活")
	require.NotNil(t, res)
	require.Equal(t, 1, res.ImageCount)
	require.Len(t, res.MediaAssets, 1)

	// 2. 流式 SSE：下游写入失败模拟客户端断连后，仍继续排空读取全部 SSE 事件并精确计数
	ssePayload := strings.Join([]string{
		`data: {"url":"https://ark.example.com/s1.png","size":"2048x2048"}`,
		``,
		`data: {"url":"https://ark.example.com/s2.png","size":"2048x2048","usage":{"generated_images":2,"input_images":1}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	sseUpstream := &seedreamFnHTTPUpstream{
		fn: func(_ *http.Request, _ int64) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(ssePayload)),
			}, nil
		},
	}
	gwSSE := &OpenAIGatewayService{httpUpstream: sseUpstream, cfg: cfg}
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)
	failWriter := &seedreamFailingDownstreamWriter{ResponseWriter: c2.Writer}
	c2.Writer = failWriter
	parsedSSE := *parsed
	parsedSSE.Stream = true

	sseRes, sseErr := gwSSE.ForwardSeedream(context.Background(), c2, account, &parsedSSE, "")
	require.NoError(t, sseErr)
	require.NotNil(t, sseRes)
	require.Equal(t, 2, sseRes.ImageCount, "流式断连后应排空读完后续事件并计满 2 张图")
	require.Len(t, sseRes.MediaAssets, 2)
	require.Equal(t, 1, failWriter.writeCalls, "检测到下游断连后应停止重复向客户端写入")
}

type seedreamAuthStateRepo struct {
	AccountRepository
	mu        sync.Mutex
	accounts  []Account
	setErrors map[int64]string
}

func (r *seedreamAuthStateRepo) SetError(_ context.Context, id int64, msg string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.setErrors == nil {
		r.setErrors = map[int64]string{}
	}
	r.setErrors[id] = msg
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			r.accounts[i].Status = StatusError
		}
	}
	return nil
}

func (r *seedreamAuthStateRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Account, 0, len(r.accounts))
	for _, acc := range r.accounts {
		if acc.Platform == platform {
			out = append(out, acc)
		}
	}
	return out, nil
}

func (r *seedreamAuthStateRepo) ListSchedulableByPlatform(ctx context.Context, platform string) ([]Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(ctx, 0, platform)
}

func TestSeedreamForward401DisablesAccountAndBlocksScheduling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: config.RunModeSimple,
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
		},
	}
	accBad := Account{
		ID:          9201,
		Name:        "seedream-bad-401",
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    1,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "expired-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	accGood := Account{
		ID:          9202,
		Name:        "seedream-good",
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    10,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "good-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	repo := &seedreamAuthStateRepo{accounts: []Account{accBad, accGood}}
	rateLimitSvc := NewRateLimitService(repo, nil, cfg, nil, nil)
	statusCode := http.StatusUnauthorized
	upstream := &seedreamFnHTTPUpstream{
		fn: func(_ *http.Request, _ int64) (*http.Response, error) {
			return &http.Response{
				StatusCode: statusCode,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"AuthenticationError","message":"invalid api key"}}`)),
			}, nil
		},
	}
	gw := &OpenAIGatewayService{
		accountRepo:      repo,
		rateLimitService: rateLimitSvc,
		httpUpstream:     upstream,
		cfg:              cfg,
	}
	parsed := &SeedreamParsedRequest{
		Model:    SeedreamDefaultModelID,
		Size:     "2K",
		SizeTier: "2K",
		JSONBody: []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"test"}`),
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)

	// 1. 401 鉴权失败应标记 Retryable=true、写库 SetError、并立即生效内存级运行时熔断
	_, err := gw.ForwardSeedream(context.Background(), c, &accBad, parsed, "")
	var upErr *SeedreamUpstreamError
	require.ErrorAs(t, err, &upErr)
	require.Equal(t, http.StatusUnauthorized, upErr.StatusCode)
	require.True(t, upErr.Retryable, "401 鉴权失败必须纳入换号重试")
	require.Contains(t, repo.setErrors[accBad.ID], "Authentication failed (401)")
	require.True(t, gw.isOpenAIAccountRuntimeBlocked(&accBad), "Seedream 失效账号应立即进入内存级调度阻断")

	// 2. 即使静态快照里 accBad 尚未刷新出活跃状态，选号器也应凭借内存熔断跳过 accBad 命中 accGood
	repo.accounts[0].Status = StatusActive
	sel, _, selErr := gw.SelectAccountWithSchedulerForSeedream(context.Background(), nil, "", SeedreamDefaultModelID, nil)
	require.NoError(t, selErr)
	require.Equal(t, accGood.ID, sel.Account.ID)

	// 3. 400 请求/审核错误仍保持不可重试，且不处罚健康账号
	statusCode = http.StatusBadRequest
	_, err400 := gw.ForwardSeedream(context.Background(), c, &accGood, parsed, "")
	var upErr400 *SeedreamUpstreamError
	require.ErrorAs(t, err400, &upErr400)
	require.False(t, upErr400.Retryable)
	require.Empty(t, repo.setErrors[accGood.ID])
	require.False(t, gw.isOpenAIAccountRuntimeBlocked(&accGood))
}

func TestSeedreamExpectedOutputForLayerDecompositionAndSequentialDefaults(t *testing.T) {
	// 1. 图层拆分默认上限 30、显式 100、超上限裁剪至 100
	pDefaultLayer, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","image":"https://example.com/a.png","layer_decomposition":true}`))
	require.NoError(t, err)
	require.Equal(t, 30, pDefaultLayer.ExpectedOutput, "layer_decomposition 省略 max_images 时应按官方默认 30 张预留")

	pMaxLayer, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","image":"https://example.com/a.png","layer_decomposition":true,"layer_decomposition_options":{"max_images":100}}`))
	require.NoError(t, err)
	require.Equal(t, 100, pMaxLayer.ExpectedOutput)

	pClampedLayer, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","image":"https://example.com/a.png","layer_decomposition":true,"layer_decomposition_options":{"max_images":180}}`))
	require.NoError(t, err)
	require.Equal(t, 100, pClampedLayer.ExpectedOutput)

	// 2. 组图模式 auto 省略 max_images 默认 15，显式值优先，disabled 忽略组图选项
	pSeqDefault, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-4-5-251128","prompt":"storyboards","sequential_image_generation":"auto"}`))
	require.NoError(t, err)
	require.Equal(t, 15, pSeqDefault.ExpectedOutput, "sequential_image_generation=auto 省略 max_images 时应按默认 15 张预留")

	pSeqExplicit, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-4-5-251128","prompt":"storyboards","sequential_image_generation":"auto","sequential_image_generation_options":{"max_images":6}}`))
	require.NoError(t, err)
	require.Equal(t, 6, pSeqExplicit.ExpectedOutput)

	pSeqDisabled, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-4-5-251128","prompt":"single","sequential_image_generation":"disabled","sequential_image_generation_options":{"max_images":8}}`))
	require.NoError(t, err)
	require.Equal(t, 1, pSeqDisabled.ExpectedOutput)

	// 3. multipart 入口同样解码 layer_decomposition 布尔值与选项并计算预留上限
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("model", SeedreamDefaultModelID))
	require.NoError(t, mw.WriteField("layer_decomposition", "true"))
	require.NoError(t, mw.WriteField("layer_decomposition_options", `{"max_images":48}`))
	part, err := mw.CreateFormFile("image", "src.png")
	require.NoError(t, err)
	_, err = part.Write([]byte("\x89PNG\r\n\x1a\n"))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	pMultipart, err := ParseSeedreamRequest(mw.FormDataContentType(), buf.Bytes())
	require.NoError(t, err)
	require.Equal(t, gjson.True, gjson.GetBytes(pMultipart.JSONBody, "layer_decomposition").Type)
	require.Equal(t, 48, pMultipart.ExpectedOutput)
}

func TestSeedreamForwardDistinguishesResource403FromAccountOverdue403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: config.RunModeSimple,
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
		},
	}
	acc1 := Account{
		ID:          9301,
		Name:        "seedream-res403",
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    1,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "k1", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	acc2 := Account{
		ID:          9302,
		Name:        "seedream-overdue403",
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    2,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "k2", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	repo := &seedreamAuthStateRepo{accounts: []Account{acc1, acc2}}
	rateLimitSvc := NewRateLimitService(repo, nil, cfg, nil, nil)
	respBody := `{"error":{"code":"AccessDenied","message":"The account does not have permission to access endpoint ep-restricted"}}`
	upstream := &seedreamFnHTTPUpstream{
		fn: func(_ *http.Request, _ int64) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respBody)),
			}, nil
		},
	}
	gw := &OpenAIGatewayService{
		accountRepo:      repo,
		rateLimitService: rateLimitSvc,
		httpUpstream:     upstream,
		cfg:              cfg,
	}
	parsed := &SeedreamParsedRequest{
		Model:    "ep-restricted",
		Size:     "2K",
		SizeTier: "2K",
		JSONBody: []byte(`{"model":"ep-restricted","prompt":"test"}`),
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)

	// 1. 资源级 403 AccessDenied：允许本次换号，但绝不永久禁用或内存熔断健康账号
	_, err := gw.ForwardSeedream(context.Background(), c, &acc1, parsed, "")
	var upErr *SeedreamUpstreamError
	require.ErrorAs(t, err, &upErr)
	require.Equal(t, http.StatusForbidden, upErr.StatusCode)
	require.True(t, upErr.Retryable)
	require.Empty(t, repo.setErrors[acc1.ID], "资源级 403 AccessDenied 不得永久禁用账号")
	require.False(t, gw.isOpenAIAccountRuntimeBlocked(&acc1))

	// 2. HTML 403 边缘拦截页：同样不处罚账号
	respBody = `<html><body>403 Forbidden</body></html>`
	_, errHTML := gw.ForwardSeedream(context.Background(), c, &acc1, parsed, "")
	require.Error(t, errHTML)
	require.Empty(t, repo.setErrors[acc1.ID])
	require.False(t, gw.isOpenAIAccountRuntimeBlocked(&acc1))

	// 3. 明确账号级欠费 403 AccountOverdueError：触发 SetError 与内存即时阻断
	respBody = `{"error":{"code":"AccountOverdueError","message":"Your account has an overdue balance"}}`
	_, errOverdue := gw.ForwardSeedream(context.Background(), c, &acc2, parsed, "")
	require.ErrorAs(t, errOverdue, &upErr)
	require.True(t, upErr.Retryable)
	require.NotEmpty(t, repo.setErrors[acc2.ID], "AccountOverdueError 应标记账号不可调度")
	require.True(t, gw.isOpenAIAccountRuntimeBlocked(&acc2))
}

func TestSeedreamMediaPlatformRejectedOnAnthropicTextChain(t *testing.T) {
	seedreamAcc := &Account{ID: 1, Platform: PlatformSeedream, Type: AccountTypeAPIKey}
	require.False(t, anthropicMessagesCredentialAllowed(seedreamAcc), "媒体平台 API Key 账号严禁经 Anthropic 文本协议出站")

	gw := &GatewayService{}
	_, _, err := gw.resolvePlatform(context.Background(), nil, &Group{ID: 10, Platform: PlatformSeedream}, SeedreamDefaultModelID)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
}

func TestSeedreamEndpointIDMappingPreservesTwoStagePixelPricing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	max1 := 2610000
	max2 := 4630000
	p1, p2, p3, inPrice := 0.13, 0.23, 0.52, 0.05
	groupID := int64(950)
	group := &Group{
		ID:                   groupID,
		Platform:             PlatformSeedream,
		RateMultiplier:       1.0,
		AllowImageGeneration: true,
		Status:               StatusActive,
		Hydrated:             true,
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       95,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{{
				Platform:           PlatformSeedream,
				Models:             []string{SeedreamDefaultModelID},
				BillingMode:        BillingModeImage,
				PerRequestPrice:    &p2,
				PerInputImagePrice: &inPrice,
				Intervals: []PricingInterval{
					{TierLabel: "1.5K", MinTokens: 0, MaxTokens: &max1, PerRequestPrice: &p1},
					{TierLabel: "2K", MinTokens: max1, MaxTokens: &max2, PerRequestPrice: &p2},
					{TierLabel: "3K", MinTokens: max2, MaxTokens: nil, PerRequestPrice: &p3},
				},
			}},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	billingSvc := &BillingService{}
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	gw := &OpenAIGatewayService{
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       resolver,
		cfg: &config.Config{
			Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true}},
		},
		httpUpstream: &seedreamFnHTTPUpstream{
			fn: func(_ *http.Request, _ int64) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"model":"ep-20261128-seedream","data":[{"url":"https://ark.example.com/a.png","size":"2048x2048"}],"usage":{"generated_images":1,"input_images":2}}`)),
				}, nil
			},
		},
	}
	acc := &Account{
		ID:          9501,
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Concurrency: 2,
		Credentials: map[string]any{
			"api_key":       "ark-key",
			"base_url":      "https://ark.cn-beijing.volces.com/api/v3",
			"model_mapping": map[string]any{SeedreamDefaultModelID: "ep-20261128-seedream"},
		},
	}
	parsed, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"edit","image":["https://example.com/1.png","https://example.com/2.png"]}`))
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)
	res, err := gw.ForwardSeedream(context.Background(), c, acc, parsed, "")
	require.NoError(t, err)
	require.Empty(t, res.BillingModel, "ForwardSeedream 不应硬写账号映射后的 ep-* 作为 BillingModel")
	require.Equal(t, "ep-20261128-seedream", res.UpstreamModel)

	apiKey := &APIKey{ID: 1, UserID: 1, GroupID: &groupID, Group: group}
	cost, err := gw.calculateOpenAIRecordUsageCost(
		context.Background(), res, apiKey, []string{"ep-20261128-seedream", SeedreamDefaultModelID},
		1.0, 1.0, 1.0, 1.0, UsageTokens{}, "", nil, false, time.Now(),
	)
	require.NoError(t, err)
	require.InDelta(t, 0.10, cost.ImageInputCost, 1e-9, "账号走 ep-* 映射时仍应命中渠道价卡收取 2 张输入图 0.10")
	require.InDelta(t, 0.23, cost.ImageOutputCost, 1e-9)
	require.InDelta(t, 0.33, cost.ActualCost, 1e-9)
}

func TestSeedreamPixelPricingBoundsOverflowAndInputNullSafety(t *testing.T) {
	// 1. 超过有限像素上界（4K > 8.30M）应兜底最高档 0.52 而非倒挂 0.23
	max1, max2, max3 := 2610000, 4630000, 8300000
	p1, p2, p3 := 0.13, 0.23, 0.52
	tiers := []PricingInterval{
		{TierLabel: "1.5K", MinTokens: 0, MaxTokens: &max1, PerRequestPrice: &p1},
		{TierLabel: "2K", MinTokens: max1, MaxTokens: &max2, PerRequestPrice: &p2},
		{TierLabel: "3K", MinTokens: max2, MaxTokens: &max3, PerRequestPrice: &p3},
	}
	got4K, ok := matchImagePixelTierPrice(tiers, 4096*4096)
	require.True(t, ok)
	require.InDelta(t, 0.52, got4K, 1e-9)

	// 2. image 像素区间重叠应被 ValidateIntervals 拒绝
	overlapMax := 3000000
	err := ValidateIntervals([]PricingInterval{
		{MinTokens: 0, MaxTokens: &overlapMax, PerRequestPrice: &p1},
		{MinTokens: max1, MaxTokens: &max2, PerRequestPrice: &p2},
	}, BillingModeImage)
	require.Error(t, err)

	// 3. usage.input_images: null 不得清零原本 parsed.InputImages
	parsed := &SeedreamParsedRequest{Model: SeedreamDefaultModelID, Size: "2K", SizeTier: "2K", InputImages: 3}
	res := parseSeedreamForwardResult(
		[]byte(`{"model":"doubao-seedream-5-5-261028","data":[{"url":"https://ark.example.com/1.png","size":"2048x2048"}],"usage":{"generated_images":1,"input_images":null}}`),
		http.Header{}, parsed, SeedreamDefaultModelID, time.Second,
	)
	require.Equal(t, 3, res.ImageInputCount)

	// 4. model_rate_multipliers 校验大小写冲突、通配符和倍率上限
	require.Error(t, ValidateGroupModelRateMultipliers(map[string]float64{"Seedream": 1.0, "seedream": 2.0}))
	require.Error(t, ValidateGroupModelRateMultipliers(map[string]float64{"seedream-*": 1.0}))
	require.Error(t, ValidateGroupModelRateMultipliers(map[string]float64{"seedream": 1e308}))
	norm := NormalizeGroupModelRateMultipliers(map[string]float64{"Doubao-Seedream-5-5": 0.6})
	require.Equal(t, 0.6, norm["doubao-seedream-5-5"])
}

func TestSeedreamOpenAICompatAdapterAndBase64LowercaseAndStorageHardening(t *testing.T) {
	// 1. OpenAI JSON /v1/images/edits 的 images:[{image_url}] 转为火山原生 image，拒 file_id
	parsed, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"recolor","images":[{"image_url":"https://example.com/a.png"}],"size":"auto","user":"u-123","quality":"high","n":1}`))
	require.NoError(t, err)
	require.Equal(t, 1, parsed.InputImages)
	require.Equal(t, "https://example.com/a.png", gjson.GetBytes(parsed.JSONBody, "image").String())
	require.False(t, gjson.GetBytes(parsed.JSONBody, "images").Exists())

	require.NoError(t, AdaptSeedreamForOpenAICompat(parsed))
	require.False(t, gjson.GetBytes(parsed.JSONBody, "size").Exists(), "非拆层模式 size=auto 应被移除")
	require.False(t, gjson.GetBytes(parsed.JSONBody, "quality").Exists())
	require.False(t, gjson.GetBytes(parsed.JSONBody, "n").Exists())
	require.Equal(t, "u-123", gjson.GetBytes(parsed.JSONBody, "safety_identifier").String())

	_, errFileID := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","images":[{"file_id":"file-abc"}]}`))
	require.Error(t, errFileID)

	// 2. Multipart 拒绝 mask，且把大写带参 MIME 清洗为小写 data:image/jpeg;base64,...
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("model", SeedreamDefaultModelID))
	h := make(map[string][]string)
	h["Content-Disposition"] = []string{`form-data; name="image"; filename="pic.jpg"`}
	h["Content-Type"] = []string{"IMAGE/JPG; charset=utf-8"}
	part, err := mw.CreatePart(h)
	require.NoError(t, err)
	_, err = part.Write([]byte{0xff, 0xd8, 0xff, 0xe0})
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	pMP, err := ParseSeedreamRequest(mw.FormDataContentType(), buf.Bytes())
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(gjson.GetBytes(pMP.JSONBody, "image").String(), "data:image/jpeg;base64,"))

	var maskBuf bytes.Buffer
	mw2 := multipart.NewWriter(&maskBuf)
	require.NoError(t, mw2.WriteField("model", SeedreamDefaultModelID))
	mp, err := mw2.CreateFormFile("mask", "m.png")
	require.NoError(t, err)
	_, _ = mp.Write([]byte("\x89PNG\r\n\x1a\n"))
	require.NoError(t, mw2.Close())
	_, errMask := ParseSeedreamRequest(mw2.FormDataContentType(), maskBuf.Bytes())
	require.Error(t, errMask)

	// 3. R2 路径穿越防护 + 作品 URL 拒绝 javascript: URI
	require.Equal(t, "images/", normalizeStoragePrefix("../backups/", "images/"))
	require.Equal(t, "task_123", sanitizeStorageTaskID("../../task_123"))
	cleaned := sanitizeMediaCreationAssets([]MediaCreationAsset{
		{URL: "javascript:alert(1)", Source: MediaCreationAssetSourceUpstreamURL},
		{URL: "https://cdn.example.com/ok.png", Source: MediaCreationAssetSourceUpstreamURL},
	})
	require.Empty(t, cleaned[0].URL)
	require.Equal(t, MediaCreationAssetSourceInlineOmitted, cleaned[0].Source)
	require.Equal(t, "https://cdn.example.com/ok.png", cleaned[1].URL)
}

func TestAccountTestServiceSeedreamImageGenerationAndNeverLeaksToClaude(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. 缺少 api_key 时本地直接拦截，不发出任何外部请求
	missingKeyAcc := &Account{
		ID:       5501,
		Name:     "seedream-missing-key",
		Platform: PlatformSeedream,
		Type:     AccountTypeAPIKey,
		Status:   StatusActive,
	}
	repoMissing := &mockAccountRepoForGemini{accountsByID: map[int64]*Account{missingKeyAcc.ID: missingKeyAcc}}
	upMissing := &httpUpstreamRecorder{}
	svcMissing := &AccountTestService{accountRepo: repoMissing, httpUpstream: upMissing, cfg: &config.Config{}}
	recMissing := httptest.NewRecorder()
	cMissing, _ := gin.CreateTestContext(recMissing)
	cMissing.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/5501/test", nil)
	err := svcMissing.TestAccountConnection(cMissing, missingKeyAcc.ID, SeedreamDefaultModelID, "", "")
	require.Error(t, err)
	require.Nil(t, upMissing.lastReq)
	require.Contains(t, recMissing.Body.String(), "no API key")

	// 2. 正常生图测试：发往火山 /api/v3/images/generations（绝不落入 Claude），应用账号模型映射、指定尺寸与格式
	watermark := false
	account := &Account{
		ID:       5502,
		Name:     "seedream-key",
		Platform: PlatformSeedream,
		Type:     AccountTypeAPIKey,
		Status:   StatusActive,
		Credentials: map[string]any{
			"api_key": "ark-secret-key",
			"model_mapping": map[string]any{
				SeedreamDefaultModelID: "ep-seedream-test",
			},
		},
	}
	repo := &mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}}
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"model":"ep-seedream-test","data":[{"url":"https://tos.example.com/gen.png","size":"2496x1664","output_format":"png"}],"usage":{"generated_images":1,"output_tokens":16384}}`,
			)),
		},
	}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: &config.Config{}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/5502/test", nil)

	err = svc.TestAccountConnection(c, account.ID, SeedreamDefaultModelID, "一只橘猫", "", AccountTestOptions{
		ImageSize:      "2496x1664",
		OutputFormat:   "png",
		ResponseFormat: "url",
		Watermark:      &watermark,
	})
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, "https://ark.cn-beijing.volces.com/api/v3/images/generations", upstream.lastReq.URL.String())
	require.Equal(t, "Bearer ark-secret-key", upstream.lastReq.Header.Get("Authorization"))

	var sentPayload map[string]any
	require.NoError(t, json.Unmarshal(upstream.lastBody, &sentPayload))
	require.Equal(t, "ep-seedream-test", sentPayload["model"])
	require.Equal(t, "一只橘猫", sentPayload["prompt"])
	require.Equal(t, "2496x1664", sentPayload["size"])
	require.Equal(t, "png", sentPayload["output_format"])
	require.Equal(t, false, sentPayload["watermark"])

	sseOut := rec.Body.String()
	require.Contains(t, sseOut, "doubao-seedream-5-5-261028 → ep-seedream-test")
	require.Contains(t, sseOut, "https://tos.example.com/gen.png")
	require.Contains(t, sseOut, "image/png · 2496x1664 (2K)")
	require.Contains(t, sseOut, `"success":true`)
}

func TestEstimateAsyncImageCostIncludesAccountMappedModelRateMultiplier(t *testing.T) {
	billingSvc := &BillingService{}
	unitPrice := 0.10
	groupID := int64(5601)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"ep-high-rate": 10.0,
		},
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       56,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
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
	accRepo := &seedreamSnapshotAccountRepo{
		accounts: []Account{
			{
				ID:          5611,
				Name:        "seedream-ep",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 4,
				Credentials: map[string]any{
					"api_key":       "ark-key",
					"model_mapping": map[string]any{SeedreamDefaultModelID: "ep-high-rate"},
				},
			},
		},
	}
	snapSvc := NewSchedulerSnapshotService(nil, nil, accRepo, nil, nil)
	t.Cleanup(snapSvc.Stop)
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	gw := &OpenAIGatewayService{
		billingService:    billingSvc,
		channelService:    chSvc,
		resolver:          NewModelPricingResolver(chSvc, billingSvc),
		schedulerSnapshot: snapSvc,
		cfg:               &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}},
	}
	apiKey := &APIKey{ID: 56, UserID: 560, GroupID: &groupID, Group: group, User: &User{ID: 560}}

	est, err := gw.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, SeedreamDefaultModelID, "2K", 1, 0)
	require.NoError(t, err)
	require.InDelta(t, 1.0, est, 1e-9, "异步估算必须纳入账号映射目标 ep-high-rate 的 10x 独立倍率，避免低估")

	// 请求使用短别名 seedream-5-5（无显式别名价卡）且账号映射配置在完整型号上时，同样命中 10x 倍率
	estShortToCanonMap, err := gw.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, "seedream-5-5", "2K", 1, 0)
	require.NoError(t, err)
	require.InDelta(t, 1.0, estShortToCanonMap, 1e-9)

	// 请求使用短别名 seedream-5-5（无显式别名价卡）且账号直接配置 seedream-5-5 -> ep-high-rate 映射时，保留原始路由别名查找映射
	accRepoAliasMap := &seedreamSnapshotAccountRepo{
		accounts: []Account{
			{
				ID:          5612,
				Name:        "seedream-short-alias-ep",
				Platform:    PlatformSeedream,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 4,
				Credentials: map[string]any{
					"api_key":       "ark-key",
					"model_mapping": map[string]any{"seedream-5-5": "ep-high-rate"},
				},
			},
		},
	}
	snapAliasSvc := NewSchedulerSnapshotService(nil, nil, accRepoAliasMap, nil, nil)
	t.Cleanup(snapAliasSvc.Stop)
	gwAlias := &OpenAIGatewayService{
		billingService:    billingSvc,
		channelService:    chSvc,
		resolver:          NewModelPricingResolver(chSvc, billingSvc),
		schedulerSnapshot: snapAliasSvc,
		cfg:               &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}},
	}
	estShortDirectMap, err := gwAlias.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, "seedream-5-5", "2K", 1, 0)
	require.NoError(t, err)
	require.InDelta(t, 1.0, estShortDirectMap, 1e-9, "短别名无独立价卡回退完整型号计价时仍须保留短别名的账号映射倍率")
}

func TestSeedreamCreationRateCandidatesIncludeCanonicalAliasFallback(t *testing.T) {
	groupID := int64(5701)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			SeedreamDefaultModelID: 0.6,
		},
	}
	apiKey := &APIKey{ID: 57, UserID: 570, GroupID: &groupID, Group: group, User: &User{ID: 570}}
	account := &Account{
		ID:       5711,
		Platform: PlatformSeedream,
		Credentials: map[string]any{
			"model_mapping": map[string]any{SeedreamDefaultModelID: "ep-20261129-prod"},
		},
	}
	fields := ChannelUsageFields{
		OriginalModel:      "seedream-5-5",
		BillingModelSource: BillingModelSourceUpstream,
	}
	result := &OpenAIForwardResult{
		Model:         "seedream-5-5",
		UpstreamModel: "ep-20261129-prod",
	}

	candidates := UsageBillingModelCandidatesForResult(fields, result)
	require.Contains(t, candidates, SeedreamDefaultModelID, "创作记录候选列表必须包含短别名归一化后的官方型号")

	gw := &OpenAIGatewayService{}
	rate := gw.ResolveImageUsageRateMultiplier(context.Background(), apiKey, account, fields, result)
	require.InDelta(t, 0.6, rate, 1e-9, "创作记录有效倍率必须与账单结算同源命中完整型号独立倍率 0.6")
}

func TestForwardOpenAIImagesOAuthPopulatesImageInputCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	require.NoError(t, mw.WriteField("model", "gpt-image-1"))
	require.NoError(t, mw.WriteField("prompt", "merge two icons"))
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\x0aIDATx\x9cc\x00\x01\x00\x00\x05\x00\x01\r\n-\xb4\x00\x00\x00\x00IEND\xaeB`\x82")
	for _, fname := range []string{"a.png", "b.png"} {
		part, err := mw.CreateFormFile("image[]", fname)
		require.NoError(t, err)
		_, err = part.Write(pngBytes)
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set("api_key", &APIKey{ID: 77})

	encoded := encodeOpenAIImageTestPNG(t, 512, 512)
	upstreamBody := "data: {\"type\":\"response.created\",\"response\":{\"created_at\":1710000000,\"tools\":[{\"type\":\"image_generation\",\"model\":\"gpt-image-1\",\"size\":\"auto\",\"quality\":\"auto\",\"output_format\":\"png\"}]}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"created_at\":1710000000,\"tools\":[{\"type\":\"image_generation\",\"model\":\"gpt-image-1\",\"size\":\"auto\",\"quality\":\"auto\",\"output_format\":\"png\"}],\"output\":[{\"id\":\"ig_edit\",\"type\":\"image_generation_call\",\"result\":\"" + encoded + "\"}]}}\n\n" +
		"data: [DONE]\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req_oauth_edit"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{httpUpstream: upstream}
	parsed, err := svc.ParseOpenAIImagesRequest(c, body.Bytes())
	require.NoError(t, err)
	require.Equal(t, 2, parsed.InputImageCount())

	account := &Account{
		ID:       77,
		Name:     "openai-oauth-edit",
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":       "token-oauth",
			"chatgpt_account_id": "acct-oauth",
		},
	}
	res, err := svc.ForwardImages(context.Background(), c, account, body.Bytes(), parsed, "")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 2, res.ImageInputCount, "OAuth 图片编辑返回结果必须回填 ImageInputCount")
}

func TestUsageLogImageSizeCheckConstraintAnd1_5K3KDisplayRestore(t *testing.T) {
	allowedDBValues := map[string]bool{"1K": true, "2K": true, "4K": true, "mixed": true}

	// 1. 1.5K 仅请求指定尺寸（无逐图 output breakdown）时落库满足 CHECK 约束且 API 还原为 1.5K
	persisted15, bd15 := PersistableUsageLogImageSize("1.5K", nil, 2)
	require.NotNil(t, persisted15)
	require.True(t, allowedDBValues[*persisted15], "持久化 image_size 必须满足 PostgreSQL CHECK 约束")
	require.Equal(t, 2, bd15["1.5K"])
	bd15["image_cache_read_tokens"] = 128
	restored15 := RestoreUsageLogDisplayImageSize(persisted15, bd15)
	require.NotNil(t, restored15)
	require.Equal(t, "1.5K", *restored15, "费用记录查询必须无损还原 1.5K")

	// 2. 3K 输出像素解析后落库满足 CHECK 约束且 API 还原为 3K
	persisted3K, bd3K := PersistableUsageLogImageSize("3K", map[string]int{"3K": 1}, 1)
	require.NotNil(t, persisted3K)
	require.True(t, allowedDBValues[*persisted3K])
	restored3K := RestoreUsageLogDisplayImageSize(persisted3K, bd3K)
	require.NotNil(t, restored3K)
	require.Equal(t, "3K", *restored3K, "费用记录查询必须无损还原 3K")

	// 3. 多档图层拆分混合落库为 mixed
	persistedMix, bdMix := PersistableUsageLogImageSize("3K", map[string]int{"1.5K": 1, "3K": 2}, 3)
	require.NotNil(t, persistedMix)
	require.Equal(t, "mixed", *persistedMix)
	restoredMix := RestoreUsageLogDisplayImageSize(persistedMix, bdMix)
	require.NotNil(t, restoredMix)
	require.Equal(t, "mixed", *restoredMix)
}

func TestSeedreamFourTierIndependentPricing1Kvs1_5Kvs2Kvs3K(t *testing.T) {
	p1K := 0.08
	p15K := 0.13
	p2K := 0.23
	p3K := 0.52
	max1K := int(SeedreamPixels1KMax)
	max15K := int(SeedreamPixels1_5KMax)
	max2K := int(SeedreamPixels2KMax)

	resolved := &ResolvedPricing{
		Mode:                   BillingModeImage,
		DefaultPerRequestPrice: p2K,
		RequestTiers: []PricingInterval{
			{TierLabel: "1K", MinTokens: 0, MaxTokens: &max1K, PerRequestPrice: &p1K},
			{TierLabel: "1.5K", MinTokens: max1K, MaxTokens: &max15K, PerRequestPrice: &p15K},
			{TierLabel: "2K", MinTokens: max15K, MaxTokens: &max2K, PerRequestPrice: &p2K},
			{TierLabel: "3K", MinTokens: max2K, MaxTokens: nil, PerRequestPrice: &p3K},
		},
		channelPricing: &ChannelModelPricing{Platform: PlatformSeedream},
	}
	group := &Group{ID: 1, Platform: PlatformSeedream}
	resolver := &ModelPricingResolver{}

	got := calculateTwoStageImageCost(resolved, CostInput{
		Group:            group,
		Resolver:         resolver,
		RateMultiplier:   1.0,
		OutputImageSizes: []string{"1024x1024", "2048x1152", "2496x1664", "3840x2160"},
	}, p2K, 4)
	require.NotNil(t, got)
	require.InDelta(t, 0.08+0.13+0.23+0.52, got.ActualCost, 1e-9, "1K/1.5K/2K/3K 四档必须独立精准区别计价")
}

func TestSeedreamSSEWithoutEventStreamHeaderAndPartialUsageStillBillsAllAssets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ssePayload := "data: {\"usage\":{\"generated_images\":1},\"url\":\"https://tos.volces.com/img1.png\",\"size\":\"2048x2048\"}\n\n" +
		"data: {\n" +
		"data: \"url\":\"https://tos.volces.com/img2.png\",\"size\":\"3840x2160\"\n" +
		"data: }\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/plain"}, "X-Request-Id": []string{"req_sse_fallback"}},
		Body:       io.NopCloser(strings.NewReader(ssePayload)),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	parsed, err := ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"two cats","stream":true}`))
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)

	account := &Account{
		ID:          88,
		Name:        "seedream-sse",
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "ark-test"},
	}
	res, err := svc.ForwardSeedream(context.Background(), c, account, parsed, "")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 2, res.ImageCount, "缺失 text/event-stream 头及阶段性 usage=1 后继续交付第 2 张图时必须按 2 张计费")
	require.Equal(t, []string{"2048x2048", "3840x2160"}, res.ImageOutputSizes)
}

func TestFilterSeedreamImageModelIDsExcludesTextLLMs(t *testing.T) {
	rawBody := []byte(`{"data":[
		{"id":"doubao-seedream-5-5-261028","domain":"CV"},
		{"id":"doubao-pro-256k","domain":"LLM"},
		{"id":"deepseek-v3-250324","domain":"LLM"},
		{"id":"custom-vision-model","task_type":"text_to_image"}
	]}`)
	in := []string{"doubao-seedream-5-5-261028", "doubao-pro-256k", "deepseek-v3-250324", "custom-vision-model"}
	got := filterSeedreamImageModelIDs(in, rawBody)
	require.Equal(t, []string{"doubao-seedream-5-5-261028", "custom-vision-model"}, got)
}

func TestInflightReservationPreservesMappedOverrideWhenAliasAlsoHasLowerOverride(t *testing.T) {
	billingSvc := &BillingService{}
	aliasPrice := 5.0
	groupID := int64(199)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"doubao-seedream-5-5": 1.0,
			"ep-high-mult":        10.0,
		},
	}
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:                 19,
			Status:             StatusActive,
			BillingModelSource: BillingModelSourceUpstream,
			GroupIDs:           []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{"doubao-seedream-5-5"},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &aliasPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	deps := inflightEstimateDeps{
		billing:  billingSvc,
		resolver: NewModelPricingResolver(chSvc, billingSvc),
		accountMappedModels: func(_ context.Context, _ *APIKey, model string) []string {
			if model == "doubao-seedream-5-5" {
				return []string{"ep-high-mult"}
			}
			return nil
		},
	}
	apiKey := &APIKey{ID: 31, UserID: 41, GroupID: &groupID, Group: group, User: &User{ID: 41}}
	est, ok := deps.estimate(context.Background(), apiKey, InflightEstimateRequest{
		Model: "doubao-seedream-5-5",
		Kind:  InflightEstimateImage,
		Units: 1,
	})
	require.True(t, ok)
	require.InDelta(t, 50.0, est, 1e-9, "别名倍率=1、账号映射目标倍率=10 且仅别名有单价 5 时必须保守预留 50 而非 5")
}

func TestInflightReservationGroupImagePriceOverridesChannelPricing(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	groupID := int64(905)
	channelPrice := 0.1
	group2KPrice := 1.0
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       20,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformOpenAI,
					Models:          []string{"gpt-image-1"},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &channelPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	deps := inflightEstimateDeps{
		billing:  billingSvc,
		resolver: NewModelPricingResolver(chSvc, billingSvc),
	}

	// 1. 分组显式配置 image_price_2k=1.0 时优先于渠道单价 0.1（与 calculateOpenAIImageCost 一致）
	groupWithExplicit := &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1.0, ImagePrice2K: &group2KPrice}
	keyWithExplicit := &APIKey{ID: 1, UserID: 2, GroupID: &groupID, Group: groupWithExplicit, User: &User{ID: 2}}

	estExplicit2K, ok := deps.estimate(context.Background(), keyWithExplicit, InflightEstimateRequest{
		Model:    "gpt-image-1",
		Kind:     InflightEstimateImage,
		SizeTier: "2K",
		Units:    1,
	})
	require.True(t, ok)
	require.InDelta(t, 1.0, estExplicit2K, 1e-9, "显式 2K 应按分组价格 1.0 预留而非渠道价 0.1")

	estUnknownSize, ok := deps.estimate(context.Background(), keyWithExplicit, InflightEstimateRequest{
		Model: "gpt-image-1",
		Kind:  InflightEstimateImage,
		Units: 1,
	})
	require.True(t, ok)
	require.InDelta(t, 1.0, estUnknownSize, 1e-9, "未指定尺寸时也应保守纳入显式分组价格 1.0")

	// 2. 分组未配置显式图片价格时必须采用渠道单价 0.1，不得被系统默认 4K 兜底价覆盖
	groupNoExplicit := &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1.0}
	keyNoExplicit := &APIKey{ID: 3, UserID: 2, GroupID: &groupID, Group: groupNoExplicit, User: &User{ID: 2}}
	estChannelOnly, ok := deps.estimate(context.Background(), keyNoExplicit, InflightEstimateRequest{
		Model: "gpt-image-1",
		Kind:  InflightEstimateImage,
		Units: 1,
	})
	require.True(t, ok)
	require.InDelta(t, 0.1, estChannelOnly, 1e-9, "无显式分组图片价时应采用渠道单价 0.1")
}

func TestInflightReservationTextUsesCompositePublicModelFromContext(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	groupID := int64(906)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformComposite,
		RateMultiplier: 1.0,
		ModelRateMultipliers: map[string]float64{
			"public-alias":      10.0,
			"claude-sonnet-4-5": 1.0,
		},
	}
	deps := inflightEstimateDeps{
		cfg:     &config.Config{},
		billing: billingSvc,
	}
	apiKey := &APIKey{ID: 5, UserID: 6, GroupID: &groupID, Group: group, User: &User{ID: 6}}

	baseEst, ok := deps.estimate(context.Background(), apiKey, InflightEstimateRequest{
		Model:     "claude-sonnet-4-5",
		Kind:      InflightEstimateToken,
		MaxTokens: 1000,
	})
	require.True(t, ok)
	require.Greater(t, baseEst, 0.0)

	ctxWithPublic := context.WithValue(context.Background(), ctxkey.RequestedPublicModel, "public-alias")
	compositeEst, ok := deps.estimate(ctxWithPublic, apiKey, InflightEstimateRequest{
		Model:     "claude-sonnet-4-5",
		Kind:      InflightEstimateToken,
		MaxTokens: 1000,
	})
	require.True(t, ok)
	require.InDelta(t, baseEst*10.0, compositeEst, 1e-9, "Composite 文本预留应从请求上下文补回公开别名并命中 10x 倍率")
}

func TestGroupAllowsImageGenerationAlwaysAllowsImageCategoryPlatforms(t *testing.T) {
	require.True(t, GroupAllowsImageGeneration(nil))
	require.True(t, GroupAllowsImageGeneration(&Group{
		ID:                   35,
		Platform:             PlatformSeedream,
		AllowImageGeneration: false,
	}), "纯图片类目平台即使历史字段为 false 也必须放行生图")
	require.False(t, GroupAllowsImageGeneration(&Group{
		ID:                   36,
		Platform:             PlatformOpenAI,
		AllowImageGeneration: false,
	}), "文本类目平台关闭开关时仍应拦截生图")
	require.True(t, GroupAllowsImageGeneration(&Group{
		ID:                   37,
		Platform:             PlatformOpenAI,
		AllowImageGeneration: true,
	}))
}

func TestEstimateAsyncImageCostUsesTokenBillingModeWhenConfigured(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	groupID := int64(921)
	zeroPrice := 0.0
	imgOutPerToken := 0.001 // $1000 / MTok -> 1000 output tokens = $1.00, 8192 default max tokens = $8.192
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       31,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:         PlatformOpenAI,
					Models:           []string{"gpt-image-1"},
					BillingMode:      BillingModeToken,
					InputPrice:       &zeroPrice,
					OutputPrice:      &zeroPrice,
					ImageOutputPrice: &imgOutPerToken,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	svc := &OpenAIGatewayService{
		cfg:            &config.Config{},
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       resolver,
	}

	group := &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1.0}
	user := &User{ID: 11, Balance: 20}
	apiKey := &APIKey{ID: 21, UserID: user.ID, GroupID: &groupID, Group: group, User: user}

	reqBody := []byte(`{"model":"gpt-image-1","prompt":"draw a cat"}`)
	syncEst, priced := svc.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
		Model:     "gpt-image-1",
		BodyBytes: len(reqBody),
		Kind:      InflightEstimateImage,
		Units:     1,
	})
	require.True(t, priced)
	require.InDelta(t, 8.192, syncEst, 1e-9)

	asyncEst, err := svc.EstimateAsyncImageCostWithRequest(context.Background(), apiKey, AsyncImageEstimateParams{
		Model:      "gpt-image-1",
		ImageCount: 1,
		BodyBytes:  len(reqBody),
	})
	require.NoError(t, err)
	require.InDelta(t, syncEst, asyncEst, 1e-9, "Token 价卡异步生图预留必须与同步 Token 估算一致，不能退回 $0.201 按张兜底")
}

func TestEstimateAsyncImageCostAdaptiveTraversesAllCustomPixelIntervals(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	groupID := int64(922)
	lowPrice := 0.1
	highPrice := 1.0
	maxLow := 1500000
	maxMid := 2000000
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:       32,
			Status:   StatusActive,
			GroupIDs: []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &lowPrice,
					Intervals: []PricingInterval{
						{TierLabel: "low", MinTokens: 0, MaxTokens: &maxLow, PerRequestPrice: &lowPrice},
						{TierLabel: "custom-mid", MinTokens: maxLow, MaxTokens: &maxMid, PerRequestPrice: &highPrice},
						{TierLabel: "high", MinTokens: maxMid, MaxTokens: nil, PerRequestPrice: &lowPrice},
					},
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)
	svc := &OpenAIGatewayService{
		cfg:            &config.Config{},
		billingService: billingSvc,
		channelService: chSvc,
		resolver:       resolver,
	}

	group := &Group{ID: groupID, Platform: PlatformSeedream, RateMultiplier: 1.0}
	user := &User{ID: 12, Balance: 20}
	apiKey := &APIKey{ID: 22, UserID: user.ID, GroupID: &groupID, Group: group, User: user}

	for _, hint := range []string{"", "adaptive"} {
		est, err := svc.EstimateAsyncImageCost(context.Background(), apiKey, SeedreamDefaultModelID, hint, 1)
		require.NoError(t, err)
		require.InDelta(t, 1.0, est, 1e-9, "size=%q 自适应尺寸必须覆盖自定义像素区间最高价 $1.0", hint)
	}

	settled := svc.calculateOpenAIImageCost(context.Background(), SeedreamDefaultModelID, apiKey, &OpenAIForwardResult{
		ImageCount:       1,
		ImageSize:        "1.5K",
		ImageOutputSizes: []string{"1536x1024"},
	}, 1.0)
	require.NotNil(t, settled)
	require.InDelta(t, 1.0, settled.ActualCost, 1e-9)
}

func TestProfitControlChannelMappedPreservesChannelModelRateOverAccountMapping(t *testing.T) {
	groupID := int64(923)
	minMargin := 0.30
	accRate := 0.50
	inputPrice := 1e-6
	chRepo := schedulerTestChannelRepo{
		channel: Channel{
			ID:                 33,
			Status:             StatusActive,
			GroupIDs:           []int64{groupID},
			BillingModelSource: BillingModelSourceChannelMapped,
			ModelPricing: []ChannelModelPricing{
				{
					Platform:   PlatformOpenAI,
					Models:     []string{"channel-model"},
					InputPrice: &inputPrice,
				},
				{
					Platform:   PlatformAnthropic,
					Models:     []string{"channel-model"},
					InputPrice: &inputPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}
	billingSvc := NewBillingService(&config.Config{}, nil)
	chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
	resolver := NewModelPricingResolver(chSvc, billingSvc)

	openAIGroup := &Group{
		ID:                   groupID,
		Platform:             PlatformOpenAI,
		Status:               StatusActive,
		Hydrated:             true,
		RateMultiplier:       1.0,
		ProfitControlEnabled: true,
		ProfitMinMargin:      minMargin,
		ModelRateMultipliers: map[string]float64{
			"channel-model": 1.0,
			"ep-target":     0.1,
		},
	}
	account := &Account{
		ID:             831,
		Platform:       PlatformOpenAI,
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: &accRate,
		Credentials: map[string]any{
			"model_mapping": map[string]any{
				"channel-model": "ep-target",
			},
		},
	}

	// 1. 渠道发生改名（public-alias -> channel-model）且计费来源为 channel_mapped：
	// 最终按 channel-model(1.0x) 计费，阈值 1.0 * (1 - 0.30) = 0.70 >= 0.50，不应误拒账号。
	ctxOpenAI := context.WithValue(context.Background(), ctxkey.Group, openAIGroup)
	openAIGW := &OpenAIGatewayService{resolver: resolver, channelService: chSvc}
	billingModel := profitControlBillingModel(BillingModelSourceChannelMapped, "public-alias", "channel-model")
	ctxOpenAI = openAIGW.withOpenAIProfitControlGateForModel(ctxOpenAI, &groupID, billingModel)
	ctxOpenAI = withProfitControlChannelMappingProtection(ctxOpenAI, BillingModelSourceChannelMapped, "public-alias", "channel-model", true, resolver, chSvc, &groupID)
	vetoed, reason := openAIProfitControlVetoReason(ctxOpenAI, account)
	require.False(t, vetoed, "渠道映射模型 1.0x 优先计费盈利充足，不应按账号映射 0.1x 误拒: reason=%s", reason)

	// 2. 通用网关渠道显式改名且渠道模型有价：同样按 1.0x 放行。
	anthGroup := *openAIGroup
	anthGroup.Platform = PlatformAnthropic
	anthAcc := *account
	anthAcc.Platform = PlatformAnthropic
	ctxGW := context.WithValue(context.Background(), ctxkey.Group, &anthGroup)
	ctxGW, _ = WithGatewayTokenRequestPricing(ctxGW)
	gw := &GatewayService{resolver: resolver, channelService: chSvc}
	ctxGW = gw.withGatewayProfitControlGateForModel(ctxGW, &groupID, billingModel)
	ctxGW = withProfitControlChannelMappingProtection(ctxGW, BillingModelSourceChannelMapped, "public-alias", "channel-model", true, resolver, chSvc, &groupID)
	gwVetoed, gwReason := openAIProfitControlVetoReason(ctxGW, &anthAcc)
	require.False(t, gwVetoed, "通用网关渠道显式改名有价模型同样应按 1.0x 放行: reason=%s", gwReason)

	// 3. 对照：渠道未发生改名（客户端直接请求 channel-model）时，OpenAI 网关按账号映射 ep-target(0.1x) 结算，仍须保守拦截亏损。
	ctxUnmappedChannel := context.WithValue(context.Background(), ctxkey.Group, openAIGroup)
	ctxUnmappedChannel = openAIGW.withOpenAIProfitControlGateForModel(ctxUnmappedChannel, &groupID, "channel-model")
	ctxUnmappedChannel = withProfitControlChannelMappingProtection(ctxUnmappedChannel, BillingModelSourceChannelMapped, "channel-model", "channel-model", false, resolver, chSvc, &groupID)
	unmappedVetoed, _ := openAIProfitControlVetoReason(ctxUnmappedChannel, account)
	require.True(t, unmappedVetoed, "渠道未改名仅账号映射时 OpenAI 网关按 ep-target(0.1x) 结算，必须继续拦截亏损账号")
}

func TestSeedreamAliasesImageURLsAspectRatioValidationAndLayerAssets(t *testing.T) {
	// 1. 短别名解析
	require.Equal(t, SeedreamDefaultModelID, ResolveSeedreamModelAlias("seedream-5-5"))
	require.Equal(t, SeedreamDefaultModelID, ResolveSeedreamModelAlias("seedream-5.5"))
	require.Equal(t, "doubao-seedream-5-0-pro-260628", ResolveSeedreamModelAlias("seedream-5-0-pro"))
	require.Equal(t, "doubao-seedream-5-0-flash-260915", ResolveSeedreamModelAlias("seedream-5.0-flash"))
	require.Equal(t, "ep-20261129-custom", ResolveSeedreamModelAlias("ep-20261129-custom"))

	// 2. image_urls / image_url 兼容归一为 image 并移除冗余键
	pURLs, err := ParseSeedreamRequest("application/json", []byte(`{"model":"seedream-5-5","prompt":"blend","image_urls":["https://example.com/1.png","https://example.com/2.png"],"size":"16:9","resolution":"2K"}`))
	require.NoError(t, err)
	require.Equal(t, 2, pURLs.InputImages)
	require.Equal(t, 2, len(gjson.GetBytes(pURLs.JSONBody, "image").Array()))
	require.False(t, gjson.GetBytes(pURLs.JSONBody, "image_urls").Exists())

	// 3. /v1 画幅比例 + 分辨率档位语法糖换算为合规偶数像素并清理 resolution
	require.NoError(t, AdaptSeedreamForOpenAICompat(pURLs))
	require.Equal(t, "2560x1440", pURLs.Size)
	require.Equal(t, "2K", pURLs.SizeTier)
	require.Equal(t, "2560x1440", gjson.GetBytes(pURLs.JSONBody, "size").String())
	require.False(t, gjson.GetBytes(pURLs.JSONBody, "resolution").Exists())
	require.NoError(t, ValidateSeedreamRequest(pURLs))

	p4K, err := ParseSeedreamRequest("application/json", []byte(`{"model":"seedream-5-5","prompt":"cinema","size":"16x9","resolution":"3K"}`))
	require.NoError(t, err)
	require.NoError(t, AdaptSeedreamForOpenAICompat(p4K))
	require.Equal(t, "3840x2160", p4K.Size)
	require.Equal(t, "3K", p4K.SizeTier)
	require.NoError(t, ValidateSeedreamRequest(p4K))

	pSplitRes, err := ParseSeedreamRequest("application/json", []byte(`{"model":"seedream-5-5","image_url":"https://example.com/poster.png","layer_decomposition":true,"resolution":"1.5K"}`))
	require.NoError(t, err)
	require.NoError(t, AdaptSeedreamForOpenAICompat(pSplitRes))
	require.Equal(t, "1.5K", gjson.GetBytes(pSplitRes.JSONBody, "size").String())
	require.False(t, gjson.GetBytes(pSplitRes.JSONBody, "resolution").Exists())
	require.NoError(t, ValidateSeedreamRequest(pSplitRes))

	// 4. 必败参数组合前置拦截
	badCases := []string{
		`{"model":"seedream-5-5","prompt":"cat","background":"transparent","output_format":"jpeg"}`,
		`{"model":"seedream-5-5","image":"https://example.com/p.png","layer_decomposition":true,"background":"auto"}`,
		`{"model":"seedream-5-5","image":["https://example.com/1.png","https://example.com/2.png"],"layer_decomposition":true}`,
		`{"model":"seedream-5-5","image":"https://example.com/p.png","layer_decomposition":true,"size":"2048x1152"}`,
		`{"model":"seedream-5-5","image":"https://example.com/p.png","layer_decomposition":true,"layer_decomposition_options":{"max_images":150}}`,
		`{"model":"seedream-5-5","prompt":"cat","layer_decomposition_options":{"max_images":5}}`,
		`{"model":"seedream-5-5","prompt":"cat","optimize_prompt_options":{"mode":"fast"}}`,
		`{"model":"seedream-5-5","prompt":"cat","size":"512x512"}`,
		`{"model":"seedream-5-5","image":"https://example.com/only.png"}`,
		`{"model":"seedream-5-5","prompt":"many","image":["https://a/1.png","https://a/2.png","https://a/3.png","https://a/4.png","https://a/5.png","https://a/6.png","https://a/7.png","https://a/8.png","https://a/9.png","https://a/10.png","https://a/11.png"]}`,
	}
	for _, raw := range badCases {
		pBad, parseErr := ParseSeedreamRequest("application/json", []byte(raw))
		require.NoError(t, parseErr, "raw=%s", raw)
		require.Error(t, ValidateSeedreamRequest(pBad), "expected validation error for raw=%s", raw)
	}

	// 5. 图层元数据（z_index / name / background）同步与异步提取一致
	rawLayerResp := []byte(`{"created":1795880000,"model":"doubao-seedream-5-5-261028","data":[{"url":"https://ark.example.com/base.png","size":"1778x998","output_format":"png","background":"opaque","z_index":0},{"url":"https://ark.example.com/l1.png","size":"1166x899","output_format":"png","background":"transparent","z_index":1,"name":"Headline"}]}`)
	syncRes := parseSeedreamForwardResult(rawLayerResp, nil, pURLs, SeedreamDefaultModelID, 500*time.Millisecond)
	require.Empty(t, syncRes.BillingModel, "转发结果不得强行覆盖 BillingModel，保留短别名显式价卡优先级")
	require.Equal(t, SeedreamDefaultModelID, syncRes.UpstreamModel)
	require.Len(t, syncRes.MediaAssets, 2)
	require.NotNil(t, syncRes.MediaAssets[0].ZIndex)
	require.Equal(t, 0, *syncRes.MediaAssets[0].ZIndex)
	require.Equal(t, "opaque", syncRes.MediaAssets[0].Background)
	require.NotNil(t, syncRes.MediaAssets[1].ZIndex)
	require.Equal(t, 1, *syncRes.MediaAssets[1].ZIndex)
	require.Equal(t, "transparent", syncRes.MediaAssets[1].Background)
	require.Equal(t, "Headline", syncRes.MediaAssets[1].Name)

	asyncAssets := ExtractMediaCreationAssetsFromResponse(rawLayerResp, 24*time.Hour)
	require.Len(t, asyncAssets, 2)
	require.NotNil(t, asyncAssets[1].ZIndex)
	require.Equal(t, 1, *asyncAssets[1].ZIndex)
	require.Equal(t, "transparent", asyncAssets[1].Background)
	require.Equal(t, "Headline", asyncAssets[1].Name)

	// 6. 默认关闭水印（未传或传 false 均为 false，仅显式传 true 为 true）
	pNoWM, err := ParseSeedreamRequest("application/json", []byte(`{"model":"seedream-5-5","prompt":"clean icon"}`))
	require.NoError(t, err)
	require.Equal(t, gjson.False, gjson.GetBytes(pNoWM.JSONBody, "watermark").Type)

	pExplicitTrue, err := ParseSeedreamRequest("application/json", []byte(`{"model":"seedream-5-5","prompt":"watermarked","watermark":true}`))
	require.NoError(t, err)
	require.Equal(t, gjson.True, gjson.GetBytes(pExplicitTrue.JSONBody, "watermark").Type)

	// 7. 第三方现成生图客户端兼容（512x512 自动等比放大至 1024x1024、webp->png、裸 Base64 补头、空白 mask 与冗余字段剥离、省略 model 默认补齐）
	omittedModelBody := EnsureSeedreamDefaultModelOnOpenAICompat("application/json", []byte(`{"prompt":"hello from legacy client","size":"512x768","output_format":"webp","response_format":"b64","mask":"","input_fidelity":"high","negative_prompt":"blurry","nsfw_check":true,"num_images":1,"image_url":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}`))
	pThirdParty, err := ParseSeedreamRequest("application/json", omittedModelBody)
	require.NoError(t, err)
	require.Equal(t, SeedreamDefaultModelID, pThirdParty.Model)
	require.Equal(t, "b64_json", pThirdParty.ResponseFormat)
	require.True(t, strings.HasPrefix(gjson.GetBytes(pThirdParty.JSONBody, "image").String(), "data:image/png;base64,iVBORw0KGgo"))
	require.NoError(t, AdaptSeedreamForOpenAICompat(pThirdParty))
	require.NoError(t, ValidateSeedreamRequest(pThirdParty))
	require.Equal(t, "784x1176", pThirdParty.Size)
	require.Equal(t, "1K", pThirdParty.SizeTier)
	require.Equal(t, "png", gjson.GetBytes(pThirdParty.JSONBody, "output_format").String())
	require.Equal(t, gjson.False, gjson.GetBytes(pThirdParty.JSONBody, "watermark").Type)
	require.False(t, gjson.GetBytes(pThirdParty.JSONBody, "mask").Exists())
	require.False(t, gjson.GetBytes(pThirdParty.JSONBody, "input_fidelity").Exists())
	require.False(t, gjson.GetBytes(pThirdParty.JSONBody, "negative_prompt").Exists())

	// 8. /v1/images/* OpenAI 兼容入口传入 stream=true（如 /docs/api-scripts 与生图 skill 脚本）：
	// 自动剥离发往火山方舟的 stream 字段以避免 400，并将返回的 JSON 包装为标准 image_generation.completed SSE 事件。
	pCompatStream, err := ParseSeedreamRequest("application/json", []byte(`{"model":"seedream-5-5","prompt":"space cat","n":1,"size":"1024x1024","quality":"auto","stream":true,"response_format":"b64_json"}`))
	require.NoError(t, err)
	require.True(t, pCompatStream.Stream)
	require.NoError(t, AdaptSeedreamForOpenAICompat(pCompatStream))
	require.True(t, pCompatStream.OpenAICompat)
	require.True(t, pCompatStream.CompatSSEWrap)
	require.False(t, gjson.GetBytes(pCompatStream.JSONBody, "stream").Exists(), "发往火山上游的 JSONBody 必须移除 stream=true")

	var capturedAccept string
	var capturedBody []byte
	compatUpstream := &seedreamFnHTTPUpstream{
		fn: func(req *http.Request, _ int64) (*http.Response, error) {
			capturedAccept = req.Header.Get("Accept")
			capturedBody, _ = io.ReadAll(req.Body)
			respJSON := "{\n  \"created\": 1795890000,\n  \"model\": \"doubao-seedream-5-5-261028\",\n  \"data\": [\n    {\"b64_json\": \"aVZCT1J3MEtHZ28=\", \"size\": \"1024x1024\", \"output_format\": \"png\"}\n  ],\n  \"usage\": {\"generated_images\": 1, \"input_images\": 0, \"output_tokens\": 4096}\n}"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"req-compat-sse"}},
				Body:       io.NopCloser(strings.NewReader(respJSON)),
			}, nil
		},
	}
	gwCompat := &OpenAIGatewayService{
		httpUpstream: compatUpstream,
		cfg: &config.Config{
			Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true}},
		},
	}
	compatAcc := &Account{
		ID:          9501,
		Platform:    PlatformSeedream,
		Type:        AccountTypeAPIKey,
		Concurrency: 2,
		Credentials: map[string]any{"api_key": "ark-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
	}
	gin.SetMode(gin.TestMode)
	recCompat := httptest.NewRecorder()
	cCompat, _ := gin.CreateTestContext(recCompat)
	cCompat.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)

	resCompat, fwdErr := gwCompat.ForwardSeedream(context.Background(), cCompat, compatAcc, pCompatStream, "")
	require.NoError(t, fwdErr)
	require.Equal(t, "application/json", capturedAccept)
	require.Equal(t, SeedreamDefaultModelID, gjson.GetBytes(capturedBody, "model").String())
	require.False(t, gjson.GetBytes(capturedBody, "stream").Exists())
	require.Equal(t, gjson.False, gjson.GetBytes(capturedBody, "watermark").Type)
	require.Contains(t, recCompat.Header().Get("Content-Type"), "text/event-stream")
	sseOut := recCompat.Body.String()
	require.Contains(t, sseOut, "event: image_generation.completed\n")
	require.Contains(t, sseOut, "\n\ndata: [DONE]\n\n")
	for _, line := range strings.Split(sseOut, "\n") {
		if strings.HasPrefix(line, "data: ") && line != "data: [DONE]" {
			frameJSON := strings.TrimPrefix(line, "data: ")
			require.Equal(t, "image_generation.completed", gjson.Get(frameJSON, "type").String())
			require.Equal(t, "aVZCT1J3MEtHZ28=", gjson.Get(frameJSON, "b64_json").String())
			require.Equal(t, "aVZCT1J3MEtHZ28=", gjson.Get(frameJSON, "data.0.b64_json").String())
			require.Equal(t, "1024x1024", gjson.Get(frameJSON, "size").String())
		}
	}
	require.NotNil(t, resCompat)
	require.Equal(t, 1, resCompat.ImageCount)
	require.Equal(t, "1K", resCompat.ImageSize)
	require.Empty(t, resCompat.BillingModel)
	require.Equal(t, SeedreamDefaultModelID, resCompat.UpstreamModel)
}

func TestSeedream55DefaultTwoStageFallbackPricingWithoutChannelCard(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	resolver := NewModelPricingResolver(nil, billingSvc)
	gw := &OpenAIGatewayService{
		cfg:            &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}},
		billingService: billingSvc,
		resolver:       resolver,
	}
	groupID := int64(9601)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 0.8,
	}
	apiKey := &APIKey{
		ID:      96,
		UserID:  960,
		GroupID: &groupID,
		Group:   group,
		User:    &User{ID: 960, Balance: 50},
	}

	// 1. 未配置任何渠道/分组价卡，且账号映射到了火山 ep-* 接入点：
	//    2 张输入参考图 (2*0.05=0.10) + 4 张混合分层输出 (2K 0.23 + 1.5K 0.18 + 1K 0.13 + 3K 0.52 = 1.06)
	bd := gw.calculateOpenAIImageCost(context.Background(), "ep-20261129-raw", apiKey, &OpenAIForwardResult{
		Model:            "seedream-5-5",
		UpstreamModel:    "ep-20261129-raw",
		ImageEndpoint:    true,
		ImageCount:       4,
		ImageInputCount:  2,
		ImageSize:        "3K",
		ImageOutputSizes: []string{"2496x1664", "1920x1080", "800x600", "3840x2160"},
	}, 0.8)
	require.NotNil(t, bd)
	require.Equal(t, string(BillingModeImage), bd.BillingMode)
	require.InDelta(t, 0.10, bd.ImageInputCost, 1e-9, "默认兜底不得漏算 0.05 元/张的输入参考图费")
	require.InDelta(t, 1.06, bd.ImageOutputCost, 1e-9, "多图层输出应逐张按像素面积归入 2K/1.5K/1K/3K 累加")
	require.InDelta(t, 1.16, bd.TotalCost, 1e-9)
	require.InDelta(t, 0.928, bd.ActualCost, 1e-9)

	// 2. 同步在途预留与异步余额预留在无渠道价卡时同样按内置两段式价卡估算（含输入参考图费）
	syncExplicit, ok := gw.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
		Model:           "seedream-5-5",
		Kind:            InflightEstimateImage,
		SizeTier:        "2496x1664", // 2K = 0.23
		Units:           1,
		InputImageCount: 2, // 2 * 0.05 = 0.10
	})
	require.True(t, ok)
	require.InDelta(t, (0.23+0.10)*0.8, syncExplicit, 1e-9)

	asyncExplicit, err := gw.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, "seedream-5-5", "2496x1664", 1, 2)
	require.NoError(t, err)
	require.InDelta(t, syncExplicit, asyncExplicit, 1e-9)

	// 3. 未传固定尺寸（auto/空）时保守按最高档 3K (0.52) + 输入参考图费预留
	syncAuto, ok := gw.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
		Model:           "seedream-5-5",
		Kind:            InflightEstimateImage,
		Units:           1,
		InputImageCount: 1,
	})
	require.True(t, ok)
	require.InDelta(t, (0.52+0.05)*0.8, syncAuto, 1e-9)

	asyncAuto, err := gw.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, "seedream-5-5", "", 1, 1)
	require.NoError(t, err)
	require.InDelta(t, syncAuto, asyncAuto, 1e-9)
}

func TestSeedreamShortAliasExplicitPricingPriorityAndInflightCanonicalFallback(t *testing.T) {
	billingSvc := NewBillingService(&config.Config{}, nil)
	groupID := int64(9701)
	group := &Group{
		ID:             groupID,
		Platform:       PlatformSeedream,
		RateMultiplier: 1.0,
	}
	user := &User{ID: 970, Balance: 50}
	apiKey := &APIKey{ID: 97, UserID: user.ID, GroupID: &groupID, Group: group, User: user}
	account := &Account{ID: 9711, Platform: PlatformSeedream, Type: AccountTypeAPIKey}

	parsedReq, err := ParseSeedreamRequest("application/json", []byte(`{"model":"seedream-5-5","prompt":"cat","size":"2048x2048"}`))
	require.NoError(t, err)

	// 场景 1：短别名 seedream-5-5（0.1）与完整型号 doubao-seedream-5-5-261028（2.0）均有显式价卡，默认 channel_mapped
	// 同步预留、异步预留、非流式结算及 SSE 流式结算均须保持短别名显式价卡 0.1 优先，不得被完整型号 2.0 覆盖。
	aliasPrice := 0.1
	canonPrice := 2.0
	chRepoBoth := schedulerTestChannelRepo{
		channel: Channel{
			ID:                 97,
			Status:             StatusActive,
			BillingModelSource: BillingModelSourceChannelMapped,
			GroupIDs:           []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{"seedream-5-5"},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &aliasPrice,
				},
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &canonPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvcBoth := NewChannelService(chRepoBoth, nil, nil, nil, nil)
	gwBoth := &OpenAIGatewayService{
		cfg:            &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}},
		billingService: billingSvc,
		channelService: chSvcBoth,
		resolver:       NewModelPricingResolver(chSvcBoth, billingSvc),
	}

	syncBoth, ok := gwBoth.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
		Model:    "seedream-5-5",
		Kind:     InflightEstimateImage,
		SizeTier: "2048x2048",
		Units:    1,
	})
	require.True(t, ok)
	require.InDelta(t, 0.1, syncBoth, 1e-9, "同步预留应优先使用短别名显式价卡 0.1")

	asyncBoth, err := gwBoth.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, "seedream-5-5", "2048x2048", 1, 0)
	require.NoError(t, err)
	require.InDelta(t, 0.1, asyncBoth, 1e-9)

	nonStreamRes := parseSeedreamForwardResult(
		[]byte(`{"created":1795900000,"model":"doubao-seedream-5-5-261028","data":[{"url":"https://ark.example.com/1.png","size":"2048x2048"}],"usage":{"generated_images":1,"input_images":0}}`),
		nil, parsedReq, SeedreamDefaultModelID, 200*time.Millisecond,
	)
	settledNonStream, err := gwBoth.resolveOpenAIUsagePricing(context.Background(), &OpenAIRecordUsageInput{
		Result:  nonStreamRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
		ChannelUsageFields: ChannelUsageFields{
			OriginalModel:      "seedream-5-5",
			ChannelMappedModel: "seedream-5-5",
			BillingModelSource: BillingModelSourceChannelMapped,
		},
	}, account)
	require.NoError(t, err)
	require.InDelta(t, 0.1, settledNonStream.Cost.ActualCost, 1e-9, "非流式最终结算必须保留短别名显式价卡 0.1，不得被完整型号 2.0 覆盖")

	sseResp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
	sseBody := strings.NewReader("data: {\"model\":\"doubao-seedream-5-5-261028\",\"data\":[{\"url\":\"https://ark.example.com/1.png\",\"size\":\"2048x2048\"}],\"usage\":{\"generated_images\":1,\"input_images\":0}}\n\ndata: [DONE]\n\n")
	streamRes, err := gwBoth.forwardSeedreamSSE(nil, sseResp, sseBody, parsedReq, SeedreamDefaultModelID, time.Now())
	require.NoError(t, err)
	settledStream, err := gwBoth.resolveOpenAIUsagePricing(context.Background(), &OpenAIRecordUsageInput{
		Result:  streamRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
		ChannelUsageFields: ChannelUsageFields{
			OriginalModel:      "seedream-5-5",
			ChannelMappedModel: "seedream-5-5",
			BillingModelSource: BillingModelSourceChannelMapped,
		},
	}, account)
	require.NoError(t, err)
	require.InDelta(t, 0.1, settledStream.Cost.ActualCost, 1e-9, "SSE 流式最终结算同样必须保留短别名显式价卡 0.1")

	// 场景 2：仅为完整型号 doubao-seedream-5-5-261028 配置显式价卡 2.0，普通分组未设模型独立倍率
	// 同步预留不得被短别名内置默认兜底价 0.23 短路，必须先解析完整型号显式价卡 2.0 并与最终结算一致。
	chRepoCanonOnly := schedulerTestChannelRepo{
		channel: Channel{
			ID:                 98,
			Status:             StatusActive,
			BillingModelSource: BillingModelSourceChannelMapped,
			GroupIDs:           []int64{groupID},
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformSeedream,
					Models:          []string{SeedreamDefaultModelID},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &canonPrice,
				},
			},
		},
		groupPlatforms: map[int64]string{groupID: PlatformSeedream},
	}
	chSvcCanon := NewChannelService(chRepoCanonOnly, nil, nil, nil, nil)
	gwCanon := &OpenAIGatewayService{
		cfg:            &config.Config{Default: config.DefaultConfig{RateMultiplier: 1.0}},
		billingService: billingSvc,
		channelService: chSvcCanon,
		resolver:       NewModelPricingResolver(chSvcCanon, billingSvc),
	}

	syncCanon, ok := gwCanon.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
		Model:    "seedream-5-5",
		Kind:     InflightEstimateImage,
		SizeTier: "2048x2048",
		Units:    1,
	})
	require.True(t, ok)
	require.InDelta(t, 2.0, syncCanon, 1e-9, "短别名无显式价卡时同步预留必须命中完整型号渠道价卡 2.0，不得被内置兜底价 0.23 短路")

	asyncCanon, err := gwCanon.EstimateAsyncImageCostWithInputs(context.Background(), apiKey, "seedream-5-5", "2048x2048", 1, 0)
	require.NoError(t, err)
	require.InDelta(t, 2.0, asyncCanon, 1e-9)

	settledCanon, err := gwCanon.resolveOpenAIUsagePricing(context.Background(), &OpenAIRecordUsageInput{
		Result:  nonStreamRes,
		APIKey:  apiKey,
		User:    user,
		Account: account,
		ChannelUsageFields: ChannelUsageFields{
			OriginalModel:      "seedream-5-5",
			ChannelMappedModel: "seedream-5-5",
			BillingModelSource: BillingModelSourceChannelMapped,
		},
	}, account)
	require.NoError(t, err)
	require.InDelta(t, 2.0, settledCanon.Cost.ActualCost, 1e-9)
}

func TestSeedreamSSEIgnoresPartialFramesAndDeduplicatesCompletedSummary(t *testing.T) {
	gw := &OpenAIGatewayService{cfg: &config.Config{}}
	parsedReq := &SeedreamParsedRequest{
		Model:       "seedream-5-5",
		Size:        "2048x2048",
		SizeTier:    "2K",
		InputImages: 2,
		Stream:      true,
	}
	ssePayload := strings.Join([]string{
		`data: {"type":"image_generation.partial_image","partial_image_index":0,"b64_json":"cGFydGlhbF8w","size":"2048x2048"}`,
		"",
		`data: {"type":"image_generation.partial_failed","error":{"code":"ContentFilter","message":"blocked"},"b64_json":"ZmFpbGVk"}`,
		"",
		`data: {"type":"image_generation.partial_succeeded","b64_json":"ZmluYWxfaW1hZ2VfMQ==","size":"2048x2048"}`,
		"",
		`data: {"type":"image_generation.completed","data":[{"b64_json":"ZmluYWxfaW1hZ2VfMQ==","size":"2048x2048"}],"usage":{"generated_images":1,"input_images":0,"output_tokens":512}}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")

	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
	res, err := gw.forwardSeedreamSSE(nil, resp, strings.NewReader(ssePayload), parsedReq, SeedreamDefaultModelID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 1, res.ImageCount, "中间预览帧、失败帧与 completed 重复汇总帧不得重复计入交付张数")
	require.Len(t, res.MediaAssets, 1)
	require.Len(t, res.ImageOutputSizes, 1)
	require.Equal(t, 2, res.ImageInputCount, "上游 usage.input_images=0 不得清空请求实际传入的参考图张数")
}

func TestParseSeedreamForwardResultZeroUsageDoesNotZeroDeliveredImagesOrInputs(t *testing.T) {
	parsedReq := &SeedreamParsedRequest{
		Model:       "seedream-5-5",
		Size:        "2048x2048",
		SizeTier:    "2K",
		InputImages: 3,
	}
	bodyWithImagesButZeroUsage := []byte(`{
		"created": 1795900000,
		"model": "doubao-seedream-5-5-261028",
		"data": [
			{"url": "https://ark.example.com/1.png", "size": "2048x2048"},
			{"url": "https://ark.example.com/2.png", "size": "2048x2048"}
		],
		"usage": {"generated_images": 0, "input_images": 0}
	}`)
	res := parseSeedreamForwardResult(bodyWithImagesButZeroUsage, nil, parsedReq, SeedreamDefaultModelID, 150*time.Millisecond)
	require.Equal(t, 2, res.ImageCount, "实际返回有效图片资产时不得因兼容代理返回 generated_images=0 而白送零计费")
	require.Equal(t, 3, res.ImageInputCount, "实际传入参考图时不得被 input_images=0 抹零")

	bodyAllFailedZeroUsage := []byte(`{
		"created": 1795900000,
		"model": "doubao-seedream-5-5-261028",
		"data": [{"error": {"code": "SafetyBlocked", "message": "blocked"}}],
		"usage": {"generated_images": 0, "input_images": 0}
	}`)
	resZero := parseSeedreamForwardResult(bodyAllFailedZeroUsage, nil, parsedReq, SeedreamDefaultModelID, 150*time.Millisecond)
	require.Equal(t, 0, resZero.ImageCount, "0 张有效图片资产且 generated_images=0 时仍保持 0 张不扣输出图费")
}

type testResolvedUsagePricing struct {
	Cost            *CostBreakdown
	Multiplier      float64
	ImageMultiplier float64
	VideoMultiplier float64
}

type schedulerTestChannelRepo struct {
	ChannelRepository
	channel        Channel
	groupPlatforms map[int64]string
}

func (r schedulerTestChannelRepo) ListAll(context.Context) ([]Channel, error) {
	return []Channel{r.channel}, nil
}

func (r schedulerTestChannelRepo) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return r.groupPlatforms, nil
}

func (s *OpenAIGatewayService) resolveOpenAIUsagePricing(
	ctx context.Context,
	input *OpenAIRecordUsageInput,
	billingAccount *Account,
) (*testResolvedUsagePricing, error) {
	result := input.Result
	apiKey := input.APIKey
	user := input.User
	account := input.Account
	if !isGrokVideoUsageResult(result, nil) {
		if billingAccount != nil && billingAccount.Platform == PlatformSeedream {
			ApplySeedreamImageBillingResolution(result)
		} else {
			ApplyOpenAIImageBillingResolution(result)
		}
	}
	tokens := result.Usage.billingUsageTokens()
	baseMultiplier := 1.0
	if s.cfg != nil {
		baseMultiplier = s.cfg.Default.RateMultiplier
	}
	if apiKey.GroupID != nil && apiKey.Group != nil {
		baseMultiplier = s.ResolveUserGroupRateMultiplier(ctx, user.ID, *apiKey.GroupID, apiKey.Group.RateMultiplier)
	}
	pricingAt := openAIUsagePricingAt(input)
	baseTextMultiplier, baseImageMultiplier := computePeakAwareMultipliers(apiKey, baseMultiplier, pricingAt)
	baseVideoMultiplier := resolveVideoRateMultiplier(apiKey, baseMultiplier)

	billingModel := forwardResultBillingModel(result.Model, result.UpstreamModel)
	if result.BillingModel != "" {
		billingModel = strings.TrimSpace(result.BillingModel)
	}
	if input.BillingModelSource == BillingModelSourceUpstream && strings.TrimSpace(result.UpstreamModel) != "" {
		billingModel = strings.TrimSpace(result.UpstreamModel)
	}
	if input.BillingModelSource == BillingModelSourceChannelMapped && input.ChannelMappedModel != "" && input.ChannelMappedModel != input.OriginalModel {
		billingModel = input.ChannelMappedModel
	}
	if input.BillingModelSource == BillingModelSourceRequested && input.OriginalModel != "" {
		billingModel = input.OriginalModel
	}
	billingModels := usageBillingModelCandidates(
		billingModel,
		result.BillingModel,
		input.ChannelMappedModel,
		input.OriginalModel,
		result.UpstreamModel,
		result.Model,
		ResolveSeedreamModelAlias(result.Model),
		ResolveSeedreamModelAlias(input.OriginalModel),
	)
	billingModels = s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, billingModels)
	resolveRatesForModel := func(effectiveModel string) (context.Context, float64, float64, float64, []string) {
		cands := usageModelRateCandidates(
			effectiveModel,
			input.BillingModelSource,
			input.OriginalModel,
			input.ChannelMappedModel,
			result.UpstreamModel,
			result.Model,
			apiKey.Group,
		)
		rCtx, rText, rImg, rVid := resolveGroupModelUsageMultipliers(
			ctx, apiKey.Group, baseTextMultiplier, baseImageMultiplier, baseVideoMultiplier, cands...,
		)
		return rCtx, rText, rImg, rVid, cands
	}
	pricingCtx, multiplier, imageMultiplier, videoMultiplier, _ := resolveRatesForModel(firstUsageBillingModel(billingModels))
	serviceTier := ""
	if result.ServiceTier != nil {
		serviceTier = strings.TrimSpace(*result.ServiceTier)
	}
	longContextBillingGate := openAILongContextBillingGate(billingAccount)
	modelLongContextExempt := openAISubscriptionLongContextExempt(billingAccount, result)
	cost, matchedBillingModel, err := s.calculateOpenAIRecordUsageCostWithRateResolver(
		pricingCtx, result, apiKey, billingModels, multiplier, imageMultiplier, videoMultiplier,
		baseMultiplier, tokens, serviceTier, longContextBillingGate, modelLongContextExempt, pricingAt,
		resolveRatesForModel,
	)
	if matchedBillingModel != "" {
		_, multiplier, imageMultiplier, videoMultiplier, _ = resolveRatesForModel(matchedBillingModel)
	}
	if err != nil {
		return nil, err
	}
	baselineBillingModel := firstUsageBillingModel(billingModels)
	if matchedBillingModel != "" {
		baselineBillingModel = matchedBillingModel
	}
	if responseModel := responseModelBillingDeclaration(
		input.BillingModelSource,
		result.UpstreamResponseModel,
		result.UpstreamResponseModelConflict,
		result.ImageCount > 0 || result.VideoCount > 0 || result.WebSearchCalls > 0 ||
			result.AudioUsage != nil || result.SearchCount > 0,
	); responseModel != "" && !strings.EqualFold(responseModel, baselineBillingModel) {
		if identified, responseChannelPriced := s.hasIdentifiedOpenAIResponsePricing(ctx, responseModel, apiKey); identified {
			responseModels := s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, usageBillingModelCandidates(responseModel))
			responseRateCands := usageBillingModelCandidates(responseModel, ResolveSeedreamModelAlias(responseModel))
			responsePricingCtx, responseMultiplier, responseImageMultiplier, responseVideoMultiplier := resolveGroupModelUsageMultipliers(
				ctx, apiKey.Group, baseTextMultiplier, baseImageMultiplier, baseVideoMultiplier, responseRateCands...,
			)
			responseCost, responseErr := s.calculateOpenAIRecordUsageCost(
				responsePricingCtx, result, apiKey, responseModels, responseMultiplier, responseImageMultiplier,
				responseVideoMultiplier, baseMultiplier, tokens, serviceTier, longContextBillingGate, modelLongContextExempt, pricingAt,
			)
			baselineChannelPriced := s.resolveOpenAIChannelPricing(ctx, baselineBillingModel, apiKey) != nil
			if responseErr == nil && responseModelBillingAdoptable(cost, responseCost, baselineChannelPriced, responseChannelPriced) {
				cost = responseCost
				multiplier = responseMultiplier
				imageMultiplier = responseImageMultiplier
				videoMultiplier = responseVideoMultiplier
			}
		}
	}
	return &testResolvedUsagePricing{
		Cost:            cost,
		Multiplier:      multiplier,
		ImageMultiplier: imageMultiplier,
		VideoMultiplier: videoMultiplier,
	}, nil
}

func (s *GatewayService) resolveGatewayUsagePricing(ctx context.Context, input *recordUsageCoreInput) *testResolvedUsagePricing {
	result := input.Result
	apiKey := input.APIKey
	user := input.User
	baseTextMultiplier, baseImageMultiplier, pricingAt := s.recordUsageMultipliers(ctx, apiKey, user, input.PricingAt)
	billingModel := s.recordUsageBillingModel(ctx, apiKey, result, input.ChannelUsageFields)
	rateCandidates := usageModelRateCandidates(
		billingModel,
		input.BillingModelSource,
		input.OriginalModel,
		input.ChannelMappedModel,
		result.UpstreamModel,
		result.Model,
		apiKey.Group,
	)
	_, multiplier, imageMultiplier, _ := resolveGroupModelUsageMultipliers(
		ctx, apiKey.Group, baseTextMultiplier, baseImageMultiplier, baseImageMultiplier, rateCandidates...,
	)
	cost := s.calculateRecordUsageCost(ctx, result, apiKey, billingModel, multiplier, imageMultiplier, pricingAt)
	if responseModel := responseModelBillingDeclaration(
		input.BillingModelSource,
		result.UpstreamResponseModel,
		result.UpstreamResponseModelConflict,
		result.ImageCount > 0 || result.AudioUsage != nil || result.SearchCount > 0 || result.CacheStorageTokenHours > 0,
	); responseModel != "" && !strings.EqualFold(responseModel, strings.TrimSpace(billingModel)) {
		if identified, responseChannelPriced := s.hasIdentifiedResponseModelPricing(ctx, responseModel, apiKey); identified {
			_, responseMultiplier, responseImageMultiplier, _ := resolveGroupModelUsageMultipliers(
				ctx, apiKey.Group, baseTextMultiplier, baseImageMultiplier, baseImageMultiplier,
				responseModel, ResolveSeedreamModelAlias(responseModel),
			)
			responseCost := s.calculateRecordUsageCost(ctx, result, apiKey, responseModel, responseMultiplier, responseImageMultiplier, pricingAt)
			baselineChannelPriced := s.resolveChannelPricing(ctx, billingModel, apiKey) != nil
			if responseModelBillingAdoptable(cost, responseCost, baselineChannelPriced, responseChannelPriced) {
				cost = responseCost
				multiplier = responseMultiplier
				imageMultiplier = responseImageMultiplier
			}
		}
	}
	return &testResolvedUsagePricing{
		Cost:            cost,
		Multiplier:      multiplier,
		ImageMultiplier: imageMultiplier,
	}
}
