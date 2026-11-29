//go:build unit

package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type memMediaCreationRepo struct {
	mu      sync.Mutex
	created []MediaCreationRecord
	updates []MediaCreationUpdatePatch
}

func (m *memMediaCreationRepo) Create(_ context.Context, record *MediaCreationRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	record.ID = int64(len(m.created) + 1)
	m.created = append(m.created, *record)
	return nil
}

func (m *memMediaCreationRepo) UpdateByTaskID(_ context.Context, patch MediaCreationUpdatePatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updates = append(m.updates, patch)
	return nil
}

func (m *memMediaCreationRepo) ListByUser(_ context.Context, _ MediaCreationListFilter) (*MediaCreationListResult, error) {
	return &MediaCreationListResult{Items: m.created, Total: int64(len(m.created)), Page: 1, PageSize: 20, Pages: 1}, nil
}

func (m *memMediaCreationRepo) GetByIDForUser(_ context.Context, userID, id int64) (*MediaCreationRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.created {
		if m.created[i].ID == id && m.created[i].UserID == userID {
			cp := m.created[i]
			return &cp, nil
		}
	}
	return nil, ErrMediaCreationNotFound
}

func (m *memMediaCreationRepo) DeleteByIDForUser(_ context.Context, userID, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.created {
		if m.created[i].ID == id && m.created[i].UserID == userID {
			m.created = append(m.created[:i], m.created[i+1:]...)
			return nil
		}
	}
	return ErrMediaCreationNotFound
}

func (m *memMediaCreationRepo) DeleteOlderThan(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

func TestMediaCreationServiceAsyncQueueAndSanitization(t *testing.T) {
	repo := &memMediaCreationRepo{}
	svc := NewMediaCreationService(repo)

	longPrompt := strings.Repeat("画", 1500)
	svc.EnqueueCreate(&MediaCreationRecord{
		UserID:         42,
		APIKeyID:       7,
		Platform:       PlatformSeedream,
		MediaType:      "image",
		Mode:           "sync",
		RequestedModel: "doubao-seedream-5-5-261028",
		PromptSummary:  longPrompt,
		Status:         MediaCreationStatusSucceeded,
		Progress:       100,
		Assets: []MediaCreationAsset{
			{URL: "https://ark.example.com/ok.png", Source: MediaCreationAssetSourceUpstreamURL},
			{URL: "data:image/png;base64,AAAA", Source: MediaCreationAssetSourceUpstreamURL},
		},
	})
	progress := 100
	svc.EnqueueUpdate(MediaCreationUpdatePatch{
		TaskID:   "imgtask_abc",
		Status:   MediaCreationStatusSucceeded,
		Progress: &progress,
	})
	svc.Stop()

	require.Len(t, repo.created, 1)
	require.Len(t, []rune(repo.created[0].PromptSummary), defaultMediaCreationMaxPromptLen)
	require.Len(t, repo.created[0].Assets, 2)
	require.Equal(t, "https://ark.example.com/ok.png", repo.created[0].Assets[0].URL)
	// data:image base64 绝不能落库
	require.Empty(t, repo.created[0].Assets[1].URL)
	require.Equal(t, MediaCreationAssetSourceInlineOmitted, repo.created[0].Assets[1].Source)

	require.Len(t, repo.updates, 1)
	require.Equal(t, "imgtask_abc", repo.updates[0].TaskID)

	// 用户归属隔离校验
	_, err := svc.GetByIDForUser(context.Background(), 999, 1)
	require.ErrorIs(t, err, ErrMediaCreationNotFound)
	got, err := svc.GetByIDForUser(context.Background(), 42, 1)
	require.NoError(t, err)
	require.Equal(t, int64(42), got.UserID)
}

func TestExtractMediaCreationAssetsURLExpiry(t *testing.T) {
	// 1. R2 72 小时 S3 预签名链接：解析 X-Amz-Date + X-Amz-Expires=259200，不得被强写成 24h
	r2Presigned := `{"created":1795802927,"data":[{"url":"https://bucket.r2.cloudflarestorage.com/images/task-0.png?X-Amz-Date=20261127T180000Z&X-Amz-Expires=259200&X-Amz-Signature=abc"}]}`
	assetsR2 := ExtractMediaCreationAssetsFromResponse([]byte(r2Presigned), 24*time.Hour)
	require.Len(t, assetsR2, 1)
	require.Equal(t, MediaCreationAssetSourceR2, assetsR2[0].Source)
	require.NotNil(t, assetsR2[0].ExpiresAt)
	amzStart, _ := time.Parse("20060102T150405Z", "20261127T180000Z")
	require.Equal(t, amzStart.Add(72*time.Hour).UTC(), *assetsR2[0].ExpiresAt)

	// 2. 无签名参数的 R2 公共 CDN 链接：ExpiresAt 应为 nil（不虚构 24h 过期）
	r2Public := `{"created":1795802927,"data":[{"url":"https://cdn.example.com/images/task-1.png"}]}`
	assetsPublic := ExtractMediaCreationAssetsFromResponse([]byte(r2Public), 24*time.Hour)
	require.Len(t, assetsPublic, 1)
	require.Equal(t, MediaCreationAssetSourceR2, assetsPublic[0].Source)
	require.Nil(t, assetsPublic[0].ExpiresAt)

	// 3. 火山 TOS 预签名链接：保留 24h 解析且 source 为 upstream_url
	tosURL := `{"created":1795802927,"data":[{"url":"https://ark-acg-cn-beijing.tos-cn-beijing.volces.com/images/a.png?X-Tos-Date=20261127T180000Z&X-Tos-Expires=86400"}]}`
	assetsTOS := ExtractMediaCreationAssetsFromResponse([]byte(tosURL), 72*time.Hour)
	require.Len(t, assetsTOS, 1)
	require.Equal(t, MediaCreationAssetSourceUpstreamURL, assetsTOS[0].Source)
	require.NotNil(t, assetsTOS[0].ExpiresAt)
	require.Equal(t, amzStart.Add(24*time.Hour).UTC(), *assetsTOS[0].ExpiresAt)
}

func TestMediaCreationServiceStopConcurrentEnqueueNoDrop(t *testing.T) {
	for iter := 0; iter < 10; iter++ {
		repo := &memMediaCreationRepo{}
		svc := NewMediaCreationService(repo)

		const workers = 64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				svc.EnqueueCreate(&MediaCreationRecord{
					UserID:         int64(idx + 1),
					APIKeyID:       1,
					Platform:       PlatformSeedream,
					MediaType:      "image",
					Mode:           "sync",
					RequestedModel: SeedreamDefaultModelID,
					Status:         MediaCreationStatusSucceeded,
				})
				svc.EnqueueUpdate(MediaCreationUpdatePatch{
					TaskID: "task_concurrent",
					Status: MediaCreationStatusSucceeded,
				})
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			svc.Stop()
		}()
		close(start)
		wg.Wait()
		svc.Stop()

		require.Len(t, repo.created, workers, "并发停机不得丢失任何创作记录新建请求")
		require.Len(t, repo.updates, workers, "并发停机不得丢失任何创作记录更新请求")
	}
}

type orderedCreationRepo struct {
	memMediaCreationRepo
	createEntered     chan struct{}
	allowCreateCommit chan struct{}
	enterOnce         sync.Once
}

func (r *orderedCreationRepo) Create(ctx context.Context, record *MediaCreationRecord) error {
	r.enterOnce.Do(func() {
		close(r.createEntered)
	})
	<-r.allowCreateCommit
	return r.memMediaCreationRepo.Create(ctx, record)
}

func (r *orderedCreationRepo) UpdateByTaskID(ctx context.Context, patch MediaCreationUpdatePatch) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, patch)
	for i := range r.created {
		if r.created[i].TaskID == patch.TaskID {
			r.created[i].Status = patch.Status
		}
	}
	return nil
}

func TestMediaCreationServiceStopDrainsPendingCreateBeforeFallbackUpdate(t *testing.T) {
	repo := &orderedCreationRepo{
		createEntered:     make(chan struct{}),
		allowCreateCommit: make(chan struct{}),
	}
	svc := NewMediaCreationService(repo)

	svc.EnqueueCreate(&MediaCreationRecord{
		UserID:         1,
		APIKeyID:       1,
		Platform:       PlatformSeedream,
		MediaType:      "image",
		Mode:           "async",
		TaskID:         "task_ordered_shutdown",
		RequestedModel: SeedreamDefaultModelID,
		Status:         MediaCreationStatusQueued,
	})
	<-repo.createEntered

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		svc.Stop()
	}()
	// 等待 Stop() 置位 stopped，使后续 EnqueueUpdate 命中停机同步回退分支
	require.Eventually(t, func() bool {
		return svc.stopped.Load()
	}, time.Second, time.Millisecond)

	go func() {
		defer wg.Done()
		svc.EnqueueUpdate(MediaCreationUpdatePatch{
			TaskID: "task_ordered_shutdown",
			Status: MediaCreationStatusSucceeded,
		})
	}()

	time.Sleep(15 * time.Millisecond)
	close(repo.allowCreateCommit)
	wg.Wait()

	require.Len(t, repo.created, 1)
	require.Equal(t, MediaCreationStatusSucceeded, repo.created[0].Status, "停机回退更新必须等待队列中挂起的创建记录完成 INSERT 后再执行")
}
