package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type cleanupDrainCreationRepo struct {
	mu      sync.Mutex
	created int
}

func (r *cleanupDrainCreationRepo) Create(_ context.Context, _ *service.MediaCreationRecord) error {
	r.mu.Lock()
	r.created++
	r.mu.Unlock()
	return nil
}

func (r *cleanupDrainCreationRepo) UpdateByTaskID(_ context.Context, _ service.MediaCreationUpdatePatch) error {
	return nil
}

func (r *cleanupDrainCreationRepo) ListByUser(_ context.Context, _ service.MediaCreationListFilter) (*service.MediaCreationListResult, error) {
	return &service.MediaCreationListResult{}, nil
}

func (r *cleanupDrainCreationRepo) GetByIDForUser(_ context.Context, _, _ int64) (*service.MediaCreationRecord, error) {
	return nil, service.ErrMediaCreationNotFound
}

func (r *cleanupDrainCreationRepo) DeleteByIDForUser(_ context.Context, _, _ int64) error {
	return service.ErrMediaCreationNotFound
}

func (r *cleanupDrainCreationRepo) DeleteOlderThan(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

func TestProvideServiceBuildInfo(t *testing.T) {
	in := handler.BuildInfo{
		Version:   "v-test",
		BuildType: "release",
	}
	out := provideServiceBuildInfo(in)
	require.Equal(t, in.Version, out.Version)
	require.Equal(t, in.BuildType, out.BuildType)
}

func TestProvideCleanup_WithMinimalDependencies_NoPanic(t *testing.T) {
	cfg := &config.Config{}

	oauthSvc := service.NewOAuthService(nil, nil)
	openAIOAuthSvc := service.NewOpenAIOAuthService(nil, nil)
	geminiOAuthSvc := service.NewGeminiOAuthService(nil, nil, nil, nil, cfg)
	antigravityOAuthSvc := service.NewAntigravityOAuthService(nil)

	tokenRefreshSvc := service.NewTokenRefreshService(
		nil,
		oauthSvc,
		openAIOAuthSvc,
		geminiOAuthSvc,
		antigravityOAuthSvc,
		nil,
		nil,
		cfg,
		nil,
	)
	accountExpirySvc := service.NewAccountExpiryService(nil, time.Second)
	codexVersionSyncSvc := service.NewOpenAICodexVersionSyncService(nil, nil, nil, time.Second)
	claudeCodeVersionSyncSvc := service.NewClaudeCodeVersionSyncService(nil, nil, nil, time.Second)
	proxyExpirySvc := service.NewProxyExpiryService(nil, time.Second)
	subscriptionExpirySvc := service.NewSubscriptionExpiryService(nil, time.Second)
	pricingSvc := service.NewPricingService(cfg, nil)
	emailQueueSvc := service.NewEmailQueueService(nil, 1)
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	idempotencyCleanupSvc := service.NewIdempotencyCleanupService(nil, cfg)
	schedulerSnapshotSvc := service.NewSchedulerSnapshotService(nil, nil, nil, nil, cfg)
	opsSystemLogSinkSvc := service.NewOpsSystemLogSink(nil)
	creationRepo := &cleanupDrainCreationRepo{}
	mediaCreationSvc := service.NewMediaCreationService(creationRepo)
	mediaCreationSvc.EnqueueCreate(&service.MediaCreationRecord{
		UserID:         1,
		Platform:       service.PlatformSeedream,
		MediaType:      "image",
		Mode:           "sync",
		RequestedModel: service.SeedreamDefaultModelID,
		Status:         service.MediaCreationStatusSucceeded,
	})

	cleanup := provideCleanup(
		nil, // entClient
		nil, // redis
		&service.OpsMetricsCollector{},
		&service.OpsAggregationService{},
		&service.OpsAlertEvaluatorService{},
		&service.OpsCleanupService{},
		&service.OpsScheduledReportService{},
		opsSystemLogSinkSvc,
		nil, // opsService
		nil, // opsIngressRejectAggregator
		nil, // apiKeyService
		nil, // authCacheInvalidationWorker
		schedulerSnapshotSvc,
		tokenRefreshSvc,
		accountExpirySvc,
		nil, // cnProviderBalanceCheck
		codexVersionSyncSvc,
		claudeCodeVersionSyncSvc,
		proxyExpirySvc,
		subscriptionExpirySvc,
		&service.UsageCleanupService{},
		idempotencyCleanupSvc,
		service.NewGeminiCachedContentService(nil, nil, cfg),
		&service.BatchImageCleanupService{},
		nil, // batchImageWorker
		pricingSvc,
		emailQueueSvc,
		billingCacheSvc,
		&service.UsageRecordWorkerPool{},
		nil, // usageBillingLanes
		service.ProvideBalanceNotifyService(nil, nil, nil, nil),
		service.NewDigestSessionStore(),
		&service.SubscriptionService{},
		oauthSvc,
		openAIOAuthSvc,
		geminiOAuthSvc,
		antigravityOAuthSvc,
		nil,              // grokOAuth
		nil,              // openAIGateway
		nil,              // scheduledTestRunner
		nil,              // backupSvc
		nil,              // paymentOrderExpiry
		nil,              // channelMonitorRunner
		nil,              // channelMonitorV2Aggregator
		nil,              // quotaFlusher
		nil,              // upstreamBillingProbe
		nil,              // ollamaCloudUsage
		nil,              // opencodeGoUsage
		nil,              // auditLog
		mediaCreationSvc, // mediaCreation
		nil,              // openAIAutoReset
		nil,              // promptAudit
		nil,              // pluginManager
	)

	require.NotPanics(t, func() {
		cleanup()
	})
	creationRepo.mu.Lock()
	created := creationRepo.created
	creationRepo.mu.Unlock()
	require.Equal(t, 1, created, "应用退出清理必须停止并排空 MediaCreationService 待写记录")
}
