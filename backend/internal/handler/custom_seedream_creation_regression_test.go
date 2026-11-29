package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type captureCreationRepo struct {
	mu      sync.Mutex
	created []service.MediaCreationRecord
	updates []service.MediaCreationUpdatePatch
}

func (r *captureCreationRepo) Create(_ context.Context, rec *service.MediaCreationRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.created = append(r.created, *rec)
	return nil
}

func (r *captureCreationRepo) UpdateByTaskID(_ context.Context, patch service.MediaCreationUpdatePatch) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, patch)
	return nil
}

func (r *captureCreationRepo) ListByUser(_ context.Context, _ service.MediaCreationListFilter) (*service.MediaCreationListResult, error) {
	return &service.MediaCreationListResult{}, nil
}

func (r *captureCreationRepo) GetByIDForUser(_ context.Context, _, _ int64) (*service.MediaCreationRecord, error) {
	return nil, service.ErrMediaCreationNotFound
}

func (r *captureCreationRepo) DeleteByIDForUser(_ context.Context, _, _ int64) error {
	return service.ErrMediaCreationNotFound
}

func (r *captureCreationRepo) DeleteOlderThan(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

func TestAsyncImageCreationRecordFollowsFailedTaskStatusOnStorageFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
	// 模拟动态对象存储被关闭：Complete() 内部会调用 Fail() 并返回 (true, nil)
	taskSvc := service.NewImageTaskServiceWithResolver(store, func() (*service.ImageResultUploader, bool) {
		return nil, false
	}, 0, 0)
	creationRepo := &captureCreationRepo{}
	creationSvc := service.NewMediaCreationService(creationRepo)

	h := NewAsyncImageHandler(taskSvc, nil)
	h.SetCreationService(creationSvc)
	h.execute = func(_ string, c *gin.Context) {
		c.Data(http.StatusOK, "application/json", []byte(`{"data":[{"b64_json":"iVBORw0KGgo="}]}`))
	}

	owner := service.ImageTaskOwner{UserID: 42, APIKeyID: 7}
	task, err := taskSvc.Create(context.Background(), owner)
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", nil).WithContext(ctx)

	h.run(task.ID, service.PlatformSeedream, c, rec, cancel, nil)
	creationSvc.Stop()

	savedTask, getErr := taskSvc.Get(context.Background(), owner, task.ID)
	require.NoError(t, getErr)
	require.Equal(t, service.ImageTaskStatusFailed, savedTask.Status)

	require.Len(t, creationRepo.updates, 1)
	require.Equal(t, service.MediaCreationStatusFailed, creationRepo.updates[0].Status)
	require.NotNil(t, creationRepo.updates[0].Progress)
	require.Equal(t, 0, *creationRepo.updates[0].Progress)
	require.Contains(t, creationRepo.updates[0].ErrorMessage, "object storage")
}

func TestAsyncImageParseSubmitRequestPreservesSeedreamInputImagesForEstimate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := `{"model":"doubao-seedream-5-5-261028","prompt":"edit","size":"2K","image":["https://a.com/1.png","https://a.com/2.png","https://a.com/3.png"]}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits/async", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	h := &AsyncImageHandler{}
	parsed, err := h.parseSubmitRequest(c, service.PlatformSeedream, []byte(body))
	require.NoError(t, err)
	require.Equal(t, 3, parsed.inputImages)
	require.Equal(t, 3, parsed.estimate.inputImageCount)
	require.Equal(t, 1, parsed.estimate.imageCount)
	require.Equal(t, "2K", parsed.estimate.sizeTier)
}

func TestAsyncImageCreationRecordMarksFailedOnZeroOutputModerationResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
	// 无对象存储改写器时 Complete 直接保存上游响应体
	taskSvc := service.NewImageTaskService(store)
	creationRepo := &captureCreationRepo{}
	creationSvc := service.NewMediaCreationService(creationRepo)

	h := NewAsyncImageHandler(taskSvc, nil)
	h.SetCreationService(creationSvc)
	h.execute = func(_ string, c *gin.Context) {
		c.Data(http.StatusOK, "application/json", []byte(`{"data":[{"error":{"code":"ContentFilter","message":"prompt blocked by moderation"}}],"usage":{"generated_images":0,"input_images":1}}`))
	}

	owner := service.ImageTaskOwner{UserID: 42, APIKeyID: 7}
	task, err := taskSvc.Create(context.Background(), owner)
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", nil).WithContext(ctx)

	h.run(task.ID, service.PlatformSeedream, c, rec, cancel, nil)
	creationSvc.Stop()

	require.Len(t, creationRepo.updates, 1)
	require.Equal(t, service.MediaCreationStatusFailed, creationRepo.updates[0].Status)
	require.NotNil(t, creationRepo.updates[0].Progress)
	require.Equal(t, 0, *creationRepo.updates[0].Progress)
	require.Equal(t, "prompt blocked by moderation", creationRepo.updates[0].ErrorMessage)
}

func TestGatewayDefaultModelIDsForSeedreamUsesMediaCatalog(t *testing.T) {
	ids := defaultModelIDsForPlatform(service.PlatformSeedream)
	require.Contains(t, ids, service.SeedreamDefaultModelID)
	for _, id := range ids {
		require.False(t, strings.HasPrefix(id, "claude-"), "Seedream /v1/models 回退列表不应包含 Claude 模型: %s", id)
	}
}

type seedreamSingleAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
}

func (r seedreamSingleAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			acc := r.accounts[i]
			return &acc, nil
		}
	}
	return nil, service.ErrNoAvailableAccounts
}

func (r seedreamSingleAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]service.Account, error) {
	out := make([]service.Account, 0, len(r.accounts))
	for _, acc := range r.accounts {
		if acc.Platform == platform {
			out = append(out, acc)
		}
	}
	return out, nil
}

func (r seedreamSingleAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(context.Background(), 0, platform)
}

func (r seedreamSingleAccountRepo) ListSchedulableUngroupedByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(context.Background(), 0, platform)
}

type seedreamStaticHTTPUpstream struct {
	service.HTTPUpstream
	status int
	body   string
}

func (u *seedreamStaticHTTPUpstream) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return &http.Response{
		StatusCode: u.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(u.body)),
	}, nil
}

func (u *seedreamStaticHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func TestSeedreamHandlerPreservesLastUpstream429WhenSingleAccountExhausted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: config.RunModeSimple,
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{
				AllowInsecureHTTP: true,
				AllowPrivateHosts: true,
			},
		},
	}
	groupID := int64(501)
	repo := seedreamSingleAccountRepo{
		accounts: []service.Account{
			{
				ID:          7001,
				Name:        "seedream-only-1",
				Platform:    service.PlatformSeedream,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Concurrency: 2,
				Credentials: map[string]any{
					"api_key":  "ark-key",
					"base_url": "https://ark.cn-beijing.volces.com/api/v3",
				},
			},
		},
	}
	upstreamBody := `{"error":{"code":"RateLimitExceeded","message":"seedream rpm exceeded"}}`
	upstream := &seedreamStaticHTTPUpstream{
		status: http.StatusTooManyRequests,
		body:   upstreamBody,
	}
	deferred := service.NewDeferredService(repo, nil, time.Minute)
	gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, upstream, deferred, nil, nil, nil, nil, nil, nil, nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)

	creationRepo := &captureCreationRepo{}
	creationSvc := service.NewMediaCreationService(creationRepo)

	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.creationService = creationSvc

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"doubao-seedream-5-5-261028","prompt":"a sunset poster","size":"2K"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      11,
		UserID:  42,
		GroupID: &groupID,
		Group: &service.Group{
			ID:                   groupID,
			Platform:             service.PlatformSeedream,
			AllowImageGeneration: true,
			RateMultiplier:       1.0,
		},
		User: &service.User{ID: 42, Balance: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 42})

	h.SeedreamImages(c)
	creationSvc.Stop()

	require.Equal(t, http.StatusTooManyRequests, rec.Code, "单账号遇到可重试 429 耗尽后应保留真实上游 429 而非本地 503")
	require.Contains(t, rec.Body.String(), "RateLimitExceeded")
	require.Contains(t, rec.Body.String(), "seedream rpm exceeded")
	require.Len(t, creationRepo.created, 1, "账号池耗尽后应写入失败创作记录")
	require.Equal(t, service.MediaCreationStatusFailed, creationRepo.created[0].Status)
	require.NotEmpty(t, creationRepo.created[0].ErrorMessage)
}

func TestCreationRecordRateSnapshotRespectsImageRateIndependent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(502)
	group := &service.Group{
		ID:                   groupID,
		Platform:             service.PlatformSeedream,
		RateMultiplier:       1.0,
		ImageRateIndependent: true,
		ImageRateMultiplier:  0.4,
		AllowImageGeneration: true,
	}
	apiKey := &service.APIKey{
		ID:      21,
		UserID:  88,
		GroupID: &groupID,
		Group:   group,
		User:    &service.User{ID: 88, Balance: 100},
	}

	// 1. 同步 Seedream 创作记录：未配置模型独立倍率时必须采用 ImageRateMultiplier=0.4 而非分组默认 1.0
	creationRepo := &captureCreationRepo{}
	creationSvc := service.NewMediaCreationService(creationRepo)
	h := &OpenAIGatewayHandler{creationService: creationSvc}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", nil)
	h.recordSyncSeedreamCreationSuccess(
		c,
		apiKey,
		nil,
		&service.SeedreamParsedRequest{Model: service.SeedreamDefaultModelID, Prompt: "cat", Size: "2K"},
		service.ChannelUsageFields{OriginalModel: service.SeedreamDefaultModelID, ChannelMappedModel: service.SeedreamDefaultModelID},
		service.SeedreamDefaultModelID,
		&service.OpenAIForwardResult{
			Model:         service.SeedreamDefaultModelID,
			UpstreamModel: service.SeedreamDefaultModelID,
			ImageCount:    1,
			ImageSize:     "2K",
			MediaAssets:   []service.MediaCreationAsset{{URL: "https://example.com/a.png", Source: service.MediaCreationAssetSourceUpstreamURL}},
		},
	)
	creationSvc.Stop()
	require.Len(t, creationRepo.created, 1)
	require.InDelta(t, 0.4, creationRepo.created[0].RateMultiplier, 1e-9, "开启 ImageRateIndependent 时创作记录快照应记录 0.4 而非 1.0")

	// 2. 模型独立倍率优先级高于 ImageRateIndependent：若模型覆盖为 0.25，则快照应记录 0.25
	group.ModelRateMultipliers = map[string]float64{service.SeedreamDefaultModelID: 0.25}
	require.InDelta(t, 0.25, service.ResolveEffectiveImageRateMultiplier(group, 1.0, service.SeedreamDefaultModelID), 1e-9)
	require.InDelta(t, 0.4, service.ResolveEffectiveImageRateMultiplier(group, 1.0, "other-model"), 1e-9)

	// 3. 请求模型与账号映射接入点分别配置不同独立倍率时，创作记录快照严格对齐 BillingModelSource 结算顺序
	group.ModelRateMultipliers = map[string]float64{
		service.SeedreamDefaultModelID: 0.4,
		"ep-seedream-261028":           10.0,
	}
	repoRequested := &captureCreationRepo{}
	svcRequested := service.NewMediaCreationService(repoRequested)
	hRequested := &OpenAIGatewayHandler{creationService: svcRequested}
	hRequested.recordSyncSeedreamCreationSuccess(
		c,
		apiKey,
		nil,
		&service.SeedreamParsedRequest{Model: service.SeedreamDefaultModelID, Prompt: "cat", Size: "2K"},
		service.ChannelUsageFields{
			OriginalModel:      service.SeedreamDefaultModelID,
			ChannelMappedModel: service.SeedreamDefaultModelID,
			BillingModelSource: service.BillingModelSourceRequested,
		},
		service.SeedreamDefaultModelID,
		&service.OpenAIForwardResult{
			Model:         service.SeedreamDefaultModelID,
			UpstreamModel: "ep-seedream-261028",
			ImageCount:    1,
			ImageSize:     "2K",
			MediaAssets:   []service.MediaCreationAsset{{URL: "https://example.com/a.png", Source: service.MediaCreationAssetSourceUpstreamURL}},
		},
	)
	svcRequested.Stop()
	require.Len(t, repoRequested.created, 1)
	require.InDelta(t, 0.4, repoRequested.created[0].RateMultiplier, 1e-9, "requested 计费来源下应采用请求模型倍率 0.4x 而非 ep-* 的 10x")

	repoUpstream := &captureCreationRepo{}
	svcUpstream := service.NewMediaCreationService(repoUpstream)
	hUpstream := &OpenAIGatewayHandler{creationService: svcUpstream}
	hUpstream.recordSyncSeedreamCreationSuccess(
		c,
		apiKey,
		nil,
		&service.SeedreamParsedRequest{Model: service.SeedreamDefaultModelID, Prompt: "cat", Size: "2K"},
		service.ChannelUsageFields{
			OriginalModel:      service.SeedreamDefaultModelID,
			ChannelMappedModel: service.SeedreamDefaultModelID,
			BillingModelSource: service.BillingModelSourceUpstream,
		},
		service.SeedreamDefaultModelID,
		&service.OpenAIForwardResult{
			Model:         service.SeedreamDefaultModelID,
			UpstreamModel: "ep-seedream-261028",
			ImageCount:    1,
			ImageSize:     "2K",
			MediaAssets:   []service.MediaCreationAsset{{URL: "https://example.com/a.png", Source: service.MediaCreationAssetSourceUpstreamURL}},
		},
	)
	svcUpstream.Stop()
	require.Len(t, repoUpstream.created, 1)
	require.InDelta(t, 10.0, repoUpstream.created[0].RateMultiplier, 1e-9, "upstream 计费来源下应采用上游 ep-* 模型倍率 10x")
}

func TestAsyncImageParseSubmitRequestPopulatesPromptAndInputImagesForOpenAIAndGrok(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gw := &service.OpenAIGatewayService{}
	openAIHandler := &OpenAIGatewayHandler{gatewayService: gw}
	h := &AsyncImageHandler{openAI: openAIHandler}

	// 1. OpenAI JSON 生成请求填充 prompt 与 inputImages
	openAIBody := `{"model":"gpt-image-1","prompt":"draw a red cup","size":"1024x1024","n":2}`
	rec1 := httptest.NewRecorder()
	c1, _ := gin.CreateTestContext(rec1)
	c1.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(openAIBody))
	c1.Request.Header.Set("Content-Type", "application/json")
	parsed1, err := h.parseSubmitRequest(c1, service.PlatformOpenAI, []byte(openAIBody))
	require.NoError(t, err)
	require.Equal(t, "draw a red cup", parsed1.prompt)
	require.Equal(t, 0, parsed1.inputImages)
	require.Equal(t, 2, parsed1.estimate.imageCount)

	// 2. OpenAI JSON 编辑请求（带参考图 URL）填充 prompt、inputImages 与 estimate.inputImageCount
	openAIEditBody := `{"model":"gpt-image-1","prompt":"make it blue","images":[{"image_url":"https://example.com/cup.png"}]}`
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits/async", strings.NewReader(openAIEditBody))
	c2.Request.Header.Set("Content-Type", "application/json")
	parsed2, err := h.parseSubmitRequest(c2, service.PlatformOpenAI, []byte(openAIEditBody))
	require.NoError(t, err)
	require.Equal(t, "make it blue", parsed2.prompt)
	require.Equal(t, 1, parsed2.inputImages)
	require.Equal(t, 1, parsed2.estimate.inputImageCount)

	// 3. Grok 编辑请求填充 prompt、inputImages 与 estimate.inputImageCount
	grokBody := `{"model":"grok-imagine-image","prompt":"watercolor cup","images":[{"url":"https://example.com/1.png"},{"url":"https://example.com/2.png"}]}`
	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits/async", strings.NewReader(grokBody))
	c3.Request.Header.Set("Content-Type", "application/json")
	parsed3, err := h.parseSubmitRequest(c3, service.PlatformGrok, []byte(grokBody))
	require.NoError(t, err)
	require.Equal(t, "watercolor cup", parsed3.prompt)
	require.Equal(t, 2, parsed3.inputImages)
	require.Equal(t, 2, parsed3.estimate.inputImageCount)
}

type seedreamMutableAccountRepo struct {
	service.AccountRepository
	mu        sync.Mutex
	accounts  []service.Account
	setErrors map[int64]string
}

func (r *seedreamMutableAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			acc := r.accounts[i]
			return &acc, nil
		}
	}
	return nil, service.ErrNoAvailableAccounts
}

func (r *seedreamMutableAccountRepo) SetError(_ context.Context, id int64, msg string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.setErrors == nil {
		r.setErrors = map[int64]string{}
	}
	r.setErrors[id] = msg
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			r.accounts[i].Status = service.StatusError
		}
	}
	return nil
}

func (r *seedreamMutableAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]service.Account, 0, len(r.accounts))
	for _, acc := range r.accounts {
		if acc.Platform == platform && acc.Status == service.StatusActive && acc.Schedulable {
			out = append(out, acc)
		}
	}
	return out, nil
}

func (r *seedreamMutableAccountRepo) ListSchedulableByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(ctx, 0, platform)
}

func (r *seedreamMutableAccountRepo) ListSchedulableUngroupedByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(ctx, 0, platform)
}

type seedreamDispatchHTTPUpstream struct {
	service.HTTPUpstream
	mu        sync.Mutex
	calledIDs []int64
	fn        func(req *http.Request, accountID int64) (*http.Response, error)
}

func (u *seedreamDispatchHTTPUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.calledIDs = append(u.calledIDs, accountID)
	u.mu.Unlock()
	return u.fn(req, accountID)
}

func (u *seedreamDispatchHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

type seedreamCaptureUsageLogRepo struct {
	service.UsageLogRepository
	mu   sync.Mutex
	logs []*service.UsageLog
}

func (r *seedreamCaptureUsageLogRepo) Create(_ context.Context, log *service.UsageLog) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, log)
	return true, nil
}

func TestSeedreamHandlerFailoverOn401AndDisablesBadAccountForNextRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: config.RunModeSimple,
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
		},
	}
	groupID := int64(601)
	repo := &seedreamMutableAccountRepo{
		accounts: []service.Account{
			{
				ID:          8101,
				Name:        "seedream-bad-prio1",
				Platform:    service.PlatformSeedream,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Priority:    1,
				Concurrency: 2,
				Credentials: map[string]any{"api_key": "bad-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
			},
			{
				ID:          8102,
				Name:        "seedream-good-prio2",
				Platform:    service.PlatformSeedream,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Priority:    2,
				Concurrency: 2,
				Credentials: map[string]any{"api_key": "good-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
			},
		},
	}
	upstream := &seedreamDispatchHTTPUpstream{
		fn: func(_ *http.Request, accountID int64) (*http.Response, error) {
			if accountID == 8101 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"AuthenticationError","message":"invalid key"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"req-ok-2"}},
				Body:       io.NopCloser(strings.NewReader(`{"model":"doubao-seedream-5-5-261028","data":[{"url":"https://ark.example.com/ok.png","size":"2048x2048"}],"usage":{"generated_images":1}}`)),
			}, nil
		},
	}
	usageRepo := &seedreamCaptureUsageLogRepo{}
	rateLimitSvc := service.NewRateLimitService(repo, nil, cfg, nil, nil)
	deferred := service.NewDeferredService(repo, nil, time.Minute)
	gateway := service.NewOpenAIGatewayService(repo, usageRepo, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), rateLimitSvc, nil, upstream, deferred, nil, nil, nil, nil, nil, nil, nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)

	creationRepo := &captureCreationRepo{}
	creationSvc := service.NewMediaCreationService(creationRepo)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.creationService = creationSvc

	newCtx := func() (*httptest.ResponseRecorder, *gin.Context) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", strings.NewReader(`{"model":"doubao-seedream-5-5-261028","prompt":"city skyline","size":"2K"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
			ID:      31,
			UserID:  77,
			GroupID: &groupID,
			Group: &service.Group{
				ID:                   groupID,
				Platform:             service.PlatformSeedream,
				AllowImageGeneration: true,
				RateMultiplier:       1.0,
			},
			User: &service.User{ID: 77, Balance: 100},
		})
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 77})
		return rec, c
	}

	// 第 1 次请求：高优先级坏账号 8101 返回 401 -> 自动换号至 8102 成功返回 200，并将 8101 标记为 error
	rec1, c1 := newCtx()
	h.SeedreamImages(c1)
	require.Equal(t, http.StatusOK, rec1.Code)
	require.Contains(t, rec1.Body.String(), "https://ark.example.com/ok.png")
	require.Equal(t, []int64{8101, 8102}, upstream.calledIDs)
	require.NotEmpty(t, repo.setErrors[8101], "失效账号应被更新为 error 状态")

	// 第 2 次全新请求：应直接命中健康账号 8102，不再打坏账号 8101
	upstream.calledIDs = nil
	rec2, c2 := newCtx()
	h.SeedreamImages(c2)
	creationSvc.Stop()

	require.Equal(t, http.StatusOK, rec2.Code)
	require.Equal(t, []int64{8102}, upstream.calledIDs)
	require.Len(t, creationRepo.created, 2)
	require.Equal(t, service.MediaCreationStatusSucceeded, creationRepo.created[0].Status)
	require.Equal(t, service.MediaCreationStatusSucceeded, creationRepo.created[1].Status)
}

func TestSeedreamHandlerDetachedContextBillsAndRecordsOnClientDisconnect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: config.RunModeSimple,
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
		},
	}
	groupID := int64(602)
	repo := &seedreamMutableAccountRepo{
		accounts: []service.Account{
			{
				ID:          8201,
				Name:        "seedream-detach-1",
				Platform:    service.PlatformSeedream,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Concurrency: 2,
				Credentials: map[string]any{"api_key": "ark-key", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
			},
		},
	}

	clientCtx, cancelClient := context.WithCancel(context.Background())
	var upstreamCtxErr error
	upstream := &seedreamDispatchHTTPUpstream{
		fn: func(req *http.Request, _ int64) (*http.Response, error) {
			// 上游已受理后模拟客户端超时/断开
			cancelClient()
			time.Sleep(10 * time.Millisecond)
			upstreamCtxErr = req.Context().Err()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"req-client-gone"}},
				Body:       io.NopCloser(strings.NewReader(`{"model":"doubao-seedream-5-5-261028","data":[{"url":"https://ark.example.com/billed.png","size":"2048x2048"}],"usage":{"generated_images":1}}`)),
			}, nil
		},
	}
	usageRepo := &seedreamCaptureUsageLogRepo{}
	deferred := service.NewDeferredService(repo, nil, time.Minute)
	gateway := service.NewOpenAIGatewayService(repo, usageRepo, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, upstream, deferred, nil, nil, nil, nil, nil, nil, nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)

	creationRepo := &captureCreationRepo{}
	creationSvc := service.NewMediaCreationService(creationRepo)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.creationService = creationSvc

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", strings.NewReader(`{"model":"doubao-seedream-5-5-261028","prompt":"neon rain","size":"2K"}`)).WithContext(clientCtx)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      32,
		UserID:  78,
		GroupID: &groupID,
		Group: &service.Group{
			ID:                   groupID,
			Platform:             service.PlatformSeedream,
			AllowImageGeneration: true,
			RateMultiplier:       1.0,
		},
		User: &service.User{ID: 78, Balance: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 78})

	h.SeedreamImages(c)
	creationSvc.Stop()

	require.NoError(t, upstreamCtxErr, "上游请求必须与客户端取消信号脱钩")
	require.Len(t, usageRepo.logs, 1, "客户端中途断开后仍必须提交并完成记账，不得逃单")
	require.Equal(t, 1, usageRepo.logs[0].ImageCount)
	require.Greater(t, usageRepo.logs[0].ActualCost, 0.0)
	require.Len(t, creationRepo.created, 1)
	require.Equal(t, service.MediaCreationStatusSucceeded, creationRepo.created[0].Status)
}

func TestSeedreamHandlerResource403PreservesHealthyAccountPool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: config.RunModeSimple,
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
		},
	}
	groupID := int64(603)
	repo := &seedreamMutableAccountRepo{
		accounts: []service.Account{
			{
				ID:          8301,
				Name:        "seedream-healthy-1",
				Platform:    service.PlatformSeedream,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Priority:    1,
				Concurrency: 2,
				Credentials: map[string]any{"api_key": "k1", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
			},
			{
				ID:          8302,
				Name:        "seedream-healthy-2",
				Platform:    service.PlatformSeedream,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Schedulable: true,
				Priority:    2,
				Concurrency: 2,
				Credentials: map[string]any{"api_key": "k2", "base_url": "https://ark.cn-beijing.volces.com/api/v3"},
			},
		},
	}
	upstream := &seedreamDispatchHTTPUpstream{
		fn: func(req *http.Request, _ int64) (*http.Response, error) {
			reqBytes, _ := io.ReadAll(req.Body)
			if strings.Contains(string(reqBytes), "ep-no-access") {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"AccessDenied","message":"no permission for endpoint ep-no-access"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"req-normal-ok"}},
				Body:       io.NopCloser(strings.NewReader(`{"model":"doubao-seedream-5-5-261028","data":[{"url":"https://ark.example.com/ok.png","size":"2048x2048"}],"usage":{"generated_images":1}}`)),
			}, nil
		},
	}
	rateLimitSvc := service.NewRateLimitService(repo, nil, cfg, nil, nil)
	deferred := service.NewDeferredService(repo, nil, time.Minute)
	gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), rateLimitSvc, nil, upstream, deferred, nil, nil, nil, nil, nil, nil, nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)

	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	call := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v3/images/generations", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
			ID:      33,
			UserID:  79,
			GroupID: &groupID,
			Group: &service.Group{
				ID:                   groupID,
				Platform:             service.PlatformSeedream,
				AllowImageGeneration: true,
				RateMultiplier:       1.0,
			},
			User: &service.User{ID: 79, Balance: 100},
		})
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 79})
		h.SeedreamImages(c)
		return rec
	}

	// 1. 请求无权限模型：双账号依次尝试均遇资源级 403，透传 403 且账号池零账号被禁用
	rec403 := call(`{"model":"ep-no-access","prompt":"test","size":"2K"}`)
	require.Equal(t, http.StatusForbidden, rec403.Code)
	require.Contains(t, rec403.Body.String(), "AccessDenied")
	require.Empty(t, repo.setErrors, "资源级 403 不得把健康账号池永久置 error")

	// 2. 紧接着请求正常模型：高优先级账号 8301 仍完好无损并立即返回 200
	upstream.calledIDs = nil
	recOK := call(`{"model":"doubao-seedream-5-5-261028","prompt":"normal","size":"2K"}`)
	require.Equal(t, http.StatusOK, recOK.Code)
	require.Equal(t, []int64{8301}, upstream.calledIDs)
}

func TestAsyncImageParseSubmitRequestUsesLayerDecompositionAndSequentialUpperBounds(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &AsyncImageHandler{}

	cases := []struct {
		name     string
		body     string
		expected int
	}{
		{
			name:     "layer_decomposition default 30",
			body:     `{"model":"doubao-seedream-5-5-261028","image":"https://example.com/a.png","layer_decomposition":true}`,
			expected: 30,
		},
		{
			name:     "layer_decomposition explicit 100",
			body:     `{"model":"doubao-seedream-5-5-261028","image":"https://example.com/a.png","layer_decomposition":true,"layer_decomposition_options":{"max_images":100}}`,
			expected: 100,
		},
		{
			name:     "sequential auto default 15",
			body:     `{"model":"doubao-seedream-4-5-251128","prompt":"series","sequential_image_generation":"auto"}`,
			expected: 15,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			parsed, err := h.parseSubmitRequest(c, service.PlatformSeedream, []byte(tc.body))
			require.NoError(t, err)
			require.Equal(t, tc.expected, parsed.estimate.imageCount)
		})
	}
}

func TestRejectSystemOneOnlyPlatformBlocksSeedreamOnTextEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	groupID := int64(701)
	apiKey := &service.APIKey{
		ID:      51,
		UserID:  91,
		GroupID: &groupID,
		Group:   &service.Group{ID: groupID, Platform: service.PlatformSeedream},
	}
	var gotStatus int
	blocked := rejectSystemOneOnlyPlatform(c, apiKey, func(_ *gin.Context, status int, _, _ string) {
		gotStatus = status
	})
	require.True(t, blocked, "Seedream 分组必须在文本端点入口被拦截，严禁进入 Anthropic 转发器")
	require.Equal(t, http.StatusNotFound, gotStatus)
}

func TestWrapReleaseOnceKeepsSlotHeldOnClientCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	released := 0
	fn := wrapReleaseOnce(func() { released++ })
	cancel()
	<-ctx.Done()
	time.Sleep(10 * time.Millisecond)
	require.Equal(t, 0, released, "脱钩生图槽位在客户端取消后不得提前释放")
	fn()
	fn()
	require.Equal(t, 1, released, "显式 defer 释放应且仅应执行一次")
}

func TestAsyncImageSubmitSharesInflightBalanceReservationWithSyncRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := newHandlerInflightCache(1.0)
	cfg := &config.Config{}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
	billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)

	store := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
	tasks := service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute)
	openAIHandler := &OpenAIGatewayHandler{billingCacheService: billing, cfg: cfg}
	h := NewAsyncImageHandler(tasks, openAIHandler)
	h.estimateCost = func(context.Context, *service.APIKey, asyncImageEstimateInput) (float64, error) { return 0.8, nil }

	groupID := int64(9001)
	group := &service.Group{ID: groupID, Platform: service.PlatformSeedream, AllowImageGeneration: true}
	user := &service.User{ID: 901, Concurrency: 4}
	apiKey := &service.APIKey{ID: 91, UserID: user.ID, GroupID: &groupID, Group: group, User: user}

	router := gin.New()
	router.POST("/v1/images/generations/async", func(c *gin.Context) {
		c.Set(string(middleware2.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: user.ID, Concurrency: user.Concurrency})
		h.Submit(c)
	})
	submitSeedream := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations/async",
			strings.NewReader(`{"model":"doubao-seedream-5-5-261028","prompt":"a cat","size":"2K"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 同步请求已在 billing:inflight:* 预留 0.8（余额 1.0），此时估价 0.8 的异步 Seedream 必须被拒绝（402）。
	syncRes, err := billing.ReserveInflight(context.Background(), user, group, nil, 0.8)
	require.NoError(t, err)
	var executed atomic.Bool
	h.execute = func(string, *gin.Context) { executed.Store(true) }

	recBlocked := submitSeedream()
	require.Equal(t, http.StatusPaymentRequired, recBlocked.Code)
	require.False(t, executed.Load(), "同步在途预留占满剩余余额时，异步提交不得执行")
	syncRes.Release()
	require.Zero(t, cache.count())

	// 2. 异步任务提交成功后应占用 billing:inflight:*，并发同步请求必须感知并被拦截；
	//    且后台执行阶段复用 ctx 中已有预留（不再二次占额），完成后自动释放。
	started := make(chan struct{})
	finish := make(chan struct{})
	h.execute = func(_ string, c *gin.Context) {
		require.NotNil(t, service.InflightReservationFromContext(c.Request.Context()), "异步执行 ctx 应携带 Submit 登记的共享预留")
		// 模拟后台路径调用 reserveInflightBalance：应直接复用，不新增第二条预留记录
		done, rErr := reserveInflightBalance(c, billing, &countingEstimator{cost: 0.8, priced: true}, apiKey, nil, service.InflightEstimateRequest{Model: service.SeedreamDefaultModelID})
		require.NoError(t, rErr)
		defer done()
		require.Equal(t, 1, cache.count(), "后台执行不得在 billing:inflight:* 中重复记账")
		close(started)
		<-finish
		c.Data(http.StatusOK, "application/json", []byte(`{"data":[{"url":"https://ark.example.com/ok.png"}]}`))
	}

	recOK := submitSeedream()
	require.Equal(t, http.StatusAccepted, recOK.Code)
	<-started

	// 异步执行期间，同步请求估价 0.8 必须看到共享在途预留而被拒绝
	_, syncErr := billing.ReserveInflight(context.Background(), user, group, nil, 0.8)
	require.ErrorIs(t, syncErr, service.ErrInsufficientBalance)

	close(finish)
	require.Eventually(t, func() bool { return cache.count() == 0 }, time.Second, 10*time.Millisecond, "异步任务结束后必须释放共享在途预留")

	// 3. 若异步任务在 Complete 阶段因对象存储关闭失败而跳过 runCollectedUsage，
	//    已在 collector 中 Acquire 的预留引用必须通过 discard() 立即释放，不得泄漏。
	failStore := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
	failTasks := service.NewImageTaskServiceWithResolver(failStore, func() (*service.ImageResultUploader, bool) {
		return nil, false
	}, time.Hour, time.Minute)
	hFail := NewAsyncImageHandler(failTasks, openAIHandler)
	var usageRan atomic.Bool
	hFail.execute = func(_ string, c *gin.Context) {
		openAIHandler.submitMandatoryUsageRecordTask(c.Request.Context(), func(context.Context) {
			usageRan.Store(true)
		})
		c.Data(http.StatusOK, "application/json", []byte(`{"data":[{"b64_json":"iVBORw0KGgo="}]}`))
	}
	failTask, err := failTasks.Create(context.Background(), service.ImageTaskOwner{UserID: user.ID, APIKeyID: apiKey.ID})
	require.NoError(t, err)
	res3, err := billing.ReserveInflight(context.Background(), user, group, nil, 0.8)
	require.NoError(t, err)
	require.Equal(t, 1, cache.count())

	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	ctx3, cancel3 := context.WithCancel(context.Background())
	ctx3, collector3 := withAsyncImageUsageCollector(ctx3)
	ctx3 = service.WithInflightReservation(ctx3, res3)
	c3.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", nil).WithContext(ctx3)

	hFail.run(failTask.ID, service.PlatformSeedream, c3, rec3, cancel3, collector3)
	require.False(t, usageRan.Load(), "对象存储失败转 failed 时不应执行扣费")
	require.Zero(t, cache.count(), "跳过扣费后仍必须立即释放已 Acquire 的共享预留，避免泄漏")
}

func TestSeedreamSyncInflightPreservesRawPixelSizeAndAsyncBackfillsFinalRate(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. 同步生图请求解析 2300x2000 时，传入预留估算的 SizeTier 必须保留原始 "2300x2000" 而非归一化 "2K"
	parsed, err := service.ParseSeedreamRequest("application/json", []byte(`{"model":"doubao-seedream-5-5-261028","prompt":"cat","size":"2300x2000"}`))
	require.NoError(t, err)
	require.Equal(t, "2300x2000", parsed.Size)
	require.Equal(t, "2K", parsed.SizeTier)
	explicitSizeTier := ""
	if service.IsExplicitImageSizeHint(parsed.Size) {
		explicitSizeTier = strings.TrimSpace(parsed.Size)
	}
	require.Equal(t, "2300x2000", explicitSizeTier)

	// 2. 异步任务提交时基准倍率为 0.4，执行后账号映射为 ep-final（独立倍率 10x），终态补丁必须回填 10x
	groupID := int64(801)
	group := &service.Group{
		ID:                   groupID,
		Platform:             service.PlatformSeedream,
		RateMultiplier:       0.4,
		AllowImageGeneration: true,
		ModelRateMultipliers: map[string]float64{
			"ep-final": 10.0,
		},
	}
	user := &service.User{ID: 91, Balance: 100}
	apiKey := &service.APIKey{ID: 55, UserID: user.ID, GroupID: &groupID, Group: group, User: user}

	memStore := &asyncImageMemoryStore{tasks: map[string]*service.ImageTaskRecord{}}
	tasks := service.NewImageTaskServiceWithUploader(memStore, nil, time.Hour, time.Minute)
	creationRepo := &captureCreationRepo{}
	creationSvc := service.NewMediaCreationService(creationRepo)
	openAIHandler := &OpenAIGatewayHandler{creationService: creationSvc}
	h := NewAsyncImageHandler(tasks, openAIHandler)
	h.SetCreationService(creationSvc)
	h.estimateCost = func(context.Context, *service.APIKey, asyncImageEstimateInput) (float64, error) { return 0.1, nil }
	h.execute = func(_ string, c *gin.Context) {
		c.Data(http.StatusOK, "application/json", []byte(`{"model":"ep-final","data":[{"url":"https://ark.example.com/final.png","size":"2048x2048"}]}`))
	}

	reqBody := `{"model":"doubao-seedream-5-5-261028","prompt":"mountain","size":"2048x2048"}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware2.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: user.ID, Concurrency: 5})

	h.Submit(c)
	require.Equal(t, http.StatusAccepted, rec.Code)

	require.Eventually(t, func() bool {
		creationRepo.mu.Lock()
		defer creationRepo.mu.Unlock()
		return len(creationRepo.updates) >= 1
	}, 2*time.Second, 10*time.Millisecond)
	creationSvc.Stop()

	require.Len(t, creationRepo.created, 1)
	require.InDelta(t, 0.4, creationRepo.created[0].RateMultiplier, 1e-9, "提交时初始记录为基准倍率 0.4")
	require.Len(t, creationRepo.updates, 1)
	require.NotNil(t, creationRepo.updates[0].RateMultiplier, "终态更新必须回填实际计费倍率")
	require.InDelta(t, 10.0, *creationRepo.updates[0].RateMultiplier, 1e-9, "终态记录必须回填账号映射后 ep-final 的 10x 倍率")
}

func TestFormatSeedreamCreationFailureMessageExtractsVolcesErrorDetail(t *testing.T) {
	upstreamErr := &service.SeedreamUpstreamError{
		StatusCode: http.StatusBadRequest,
		Body:       []byte(`{"error":{"code":"InvalidParameter","message":"the parameter stream is not supported by the current model"}}`),
	}
	got := formatSeedreamCreationFailureMessage(upstreamErr, upstreamErr)
	require.Equal(t, "HTTP 400 (InvalidParameter): the parameter stream is not supported by the current model", got)

	nonJSONErr := &service.SeedreamUpstreamError{
		StatusCode: http.StatusBadGateway,
		Body:       []byte("bad gateway"),
	}
	require.Equal(t, nonJSONErr.Error(), formatSeedreamCreationFailureMessage(nonJSONErr, nonJSONErr))
}

func TestAsyncSeedreamFastPreFlightRejectsInvalidCombinationsAndResolvesAliasAndAspectRatio(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &AsyncImageHandler{}

	// 1. 合法请求：短别名 seedream-5-5 保留原始模型名供显式渠道/账号映射优先匹配，同时换算 16:9 + 2K 为 2560x1440
	validBody := `{"model":"seedream-5-5","prompt":"blend","image_urls":["https://example.com/1.png","https://example.com/2.png"],"size":"16:9","resolution":"2K"}`
	recOK := httptest.NewRecorder()
	cOK, _ := gin.CreateTestContext(recOK)
	cOK.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(validBody))
	cOK.Request.Header.Set("Content-Type", "application/json")
	parsedOK, err := h.parseSubmitRequest(cOK, service.PlatformSeedream, []byte(validBody))
	require.NoError(t, err)
	require.Equal(t, "seedream-5-5", parsedOK.model)
	require.Equal(t, "2560x1440", parsedOK.estimate.sizeTier)
	require.Equal(t, 2, parsedOK.inputImages)

	// 2. 非法必败组合：在进入安全审计与异步队列准入前立即返回错误
	invalidBodies := []string{
		`{"model":"seedream-5-5","prompt":"sticker","background":"transparent","output_format":"jpeg"}`,
		`{"model":"seedream-5-5","image":"https://example.com/p.png","layer_decomposition":true,"background":"opaque"}`,
		`{"model":"seedream-5-5","prompt":"no-image","layer_decomposition":true}`,
	}
	for _, bad := range invalidBodies {
		recBad := httptest.NewRecorder()
		cBad, _ := gin.CreateTestContext(recBad)
		cBad.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(bad))
		cBad.Request.Header.Set("Content-Type", "application/json")
		_, badErr := h.parseSubmitRequest(cBad, service.PlatformSeedream, []byte(bad))
		require.Error(t, badErr, "expected fast pre-flight rejection for %s", bad)
	}
}

func TestSeedreamHandlerPreservesExplicitAliasMappingBeforeBuiltinFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: config.RunModeSimple,
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true, AllowPrivateHosts: true},
		},
	}
	groupID := int64(609)

	// 账号严格仅允许 "seedream-5-5" 并将其显式映射至火山接入点 "ep-2026-explicit-alias"，
	// 不支持完整型号 "doubao-seedream-5-5-261028"。
	strictAliasAcc := service.Account{
		ID:          8901,
		Name:        "seedream-strict-alias-ep",
		Platform:    service.PlatformSeedream,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Priority:    1,
		Concurrency: 2,
		Credentials: map[string]any{
			"api_key":              "ark-key",
			"base_url":             "https://ark.cn-beijing.volces.com/api/v3",
			"model_mapping":        map[string]any{"seedream-5-5": "ep-2026-explicit-alias"},
			"model_mapping_strict": true,
		},
	}
	require.True(t, strictAliasAcc.IsModelSupported("seedream-5-5"))
	require.False(t, strictAliasAcc.IsModelSupported(service.SeedreamDefaultModelID))

	repo := &seedreamMutableAccountRepo{accounts: []service.Account{strictAliasAcc}}
	var capturedUpstreamModel string
	upstream := &seedreamDispatchHTTPUpstream{
		fn: func(req *http.Request, _ int64) (*http.Response, error) {
			reqBytes, _ := io.ReadAll(req.Body)
			var payload map[string]any
			_ = json.Unmarshal(reqBytes, &payload)
			capturedUpstreamModel, _ = payload["model"].(string)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"model":"ep-2026-explicit-alias","data":[{"url":"https://ark.example.com/ep.png","size":"2048x2048"}],"usage":{"generated_images":1}}`)),
			}, nil
		},
	}

	usageRepo := &seedreamCaptureUsageLogRepo{}
	gateway := service.NewOpenAIGatewayService(
		repo, usageRepo, nil, nil, nil, nil, nil, cfg, nil, nil,
		service.NewBillingService(cfg, nil),
		service.NewRateLimitService(repo, nil, cfg, nil, nil),
		nil, upstream, service.NewDeferredService(repo, nil, time.Minute),
		nil, nil, nil, nil, nil, nil, nil,
	)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)

	h := NewOpenAIGatewayHandler(
		gateway,
		service.NewConcurrencyService(nil),
		billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, nil, cfg,
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"seedream-5-5","prompt":"tea cup","size":"2K"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      39,
		UserID:  79,
		GroupID: &groupID,
		Group: &service.Group{
			ID:                   groupID,
			Platform:             service.PlatformSeedream,
			AllowImageGeneration: true,
			RateMultiplier:       1.0,
		},
		User: &service.User{ID: 79, Balance: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 79})

	h.SeedreamImages(c)
	require.Equal(t, http.StatusOK, rec.Code, "显式配置 seedream-5-5 -> ep-* 的受限账号不得因过早别名替换而失败: %s", rec.Body.String())
	require.Equal(t, "ep-2026-explicit-alias", capturedUpstreamModel)
}
