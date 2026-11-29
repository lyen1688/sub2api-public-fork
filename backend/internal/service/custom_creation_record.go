package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

const (
	defaultMediaCreationQueueSize         = 1024
	defaultMediaCreationRetentionDays     = 30
	defaultMediaCreationMaxPromptLen      = 1000
	defaultMediaCreationCleanupEvery      = 6 * time.Hour
	defaultMediaCreationCleanupBatchSize  = 2000
	defaultMediaCreationCleanupMaxBatches = 50
	reconcileWriteThrottleWindow          = 30 * time.Second
	maxSignedURLExpirySeconds             = 10 * 365 * 24 * 3600
)

var (
	ErrMediaCreationNotFound = infraerrors.New(http.StatusNotFound, "MEDIA_CREATION_NOT_FOUND", "creation record not found")
)

type mediaCreationOp struct {
	create *MediaCreationRecord
	update *MediaCreationUpdatePatch
}

const orphanAsyncCreationGracePeriod = 2 * time.Minute

// MediaCreationService 负责「创作记录」的异步非阻塞写入、用户隔离查询与自动过期清理。
// 采用有界队列，写库压力绝不阻塞或反压网关转发热路径。
type MediaCreationService struct {
	repo          MediaCreationRepository
	imageTasks    *ImageTaskService
	retentionDays int
	mu            sync.RWMutex
	queue         chan mediaCreationOp
	stopCh        chan struct{}
	drainedCh     chan struct{}
	stopOnce      sync.Once
	stopped       atomic.Bool
	reconcileAt   sync.Map
	wg            sync.WaitGroup
}

func NewMediaCreationService(repo MediaCreationRepository) *MediaCreationService {
	svc := &MediaCreationService{
		repo:          repo,
		retentionDays: defaultMediaCreationRetentionDays,
		queue:         make(chan mediaCreationOp, defaultMediaCreationQueueSize),
		stopCh:        make(chan struct{}),
		drainedCh:     make(chan struct{}),
	}
	if repo != nil {
		svc.wg.Add(2)
		go svc.workerLoop()
		go svc.cleanupLoop()
	} else {
		close(svc.drainedCh)
	}
	return svc
}

// ProvideMediaCreationService 为 Wire 装配入口，附带注入 ImageTaskService 以便查询时自动校准失联异步任务终态。
func ProvideMediaCreationService(repo MediaCreationRepository, imageTasks *ImageTaskService) *MediaCreationService {
	svc := NewMediaCreationService(repo)
	svc.SetImageTaskService(imageTasks)
	return svc
}

// SetImageTaskService 绑定异步图片任务服务，用于查询未完成异步创作记录时与 Redis 租约状态对账。
func (s *MediaCreationService) SetImageTaskService(imageTasks *ImageTaskService) {
	if s == nil {
		return
	}
	s.imageTasks = imageTasks
}

// Stop 优雅关闭后台协程。
// 先在写锁下置位 stopped 并关闭 stopCh，待后台 worker 完整排空停机前已入队操作后再关闭 drainedCh，
// 确保停机期间到达的同步回退写入严格排在队列既有创建操作之后执行。
func (s *MediaCreationService) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped.Store(true)
		close(s.stopCh)
		s.mu.Unlock()
		s.wg.Wait()
		if s.drainedCh != nil {
			close(s.drainedCh)
		}
	})
	if s.drainedCh != nil {
		<-s.drainedCh
	}
}

func (s *MediaCreationService) waitQueueDrained(ctx context.Context) {
	if s == nil || s.drainedCh == nil {
		return
	}
	select {
	case <-s.drainedCh:
	case <-ctx.Done():
	}
}

// EnqueueCreate 非阻塞提交新建创作记录任务；队列满时告警丢弃，绝不阻塞网关。
// 若服务已进入停机尾声（worker 正在排空或已退出、DB 尚未关闭），先等待既有队列排空再降级执行带短超时的同步写入。
func (s *MediaCreationService) EnqueueCreate(record *MediaCreationRecord) {
	if s == nil || s.repo == nil || record == nil {
		return
	}
	sanitized := sanitizeMediaCreationRecord(*record)
	s.mu.RLock()
	if s.stopped.Load() {
		s.mu.RUnlock()
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.waitQueueDrained(drainCtx)
		drainCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.repo.Create(ctx, &sanitized); err != nil {
			logger.L().Warn("media_creation.shutdown_fallback_create_failed", zap.Error(err))
		}
		return
	}
	select {
	case s.queue <- mediaCreationOp{create: &sanitized}:
	default:
		logger.L().Warn("media_creation.queue_full_drop_create",
			zap.Int64("user_id", record.UserID),
			zap.String("platform", record.Platform),
			zap.String("task_id", record.TaskID),
		)
	}
	s.mu.RUnlock()
}

// EnqueueUpdate 非阻塞提交异步任务进度/终态更新。
func (s *MediaCreationService) EnqueueUpdate(patch MediaCreationUpdatePatch) {
	if s == nil || s.repo == nil || strings.TrimSpace(patch.TaskID) == "" {
		return
	}
	patch.Assets = sanitizeMediaCreationAssets(patch.Assets)
	patch.ErrorMessage = truncateUTF8Runes(strings.TrimSpace(patch.ErrorMessage), 500)
	s.mu.RLock()
	if s.stopped.Load() {
		s.mu.RUnlock()
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.waitQueueDrained(drainCtx)
		drainCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.repo.UpdateByTaskID(ctx, patch); err != nil {
			logger.L().Warn("media_creation.shutdown_fallback_update_failed", zap.String("task_id", patch.TaskID), zap.Error(err))
		}
		return
	}
	select {
	case s.queue <- mediaCreationOp{update: &patch}:
	default:
		logger.L().Warn("media_creation.queue_full_drop_update",
			zap.String("task_id", patch.TaskID),
			zap.String("status", string(patch.Status)),
		)
	}
	s.mu.RUnlock()
}

func (s *MediaCreationService) ListByUser(ctx context.Context, filter MediaCreationListFilter) (*MediaCreationListResult, error) {
	if s == nil || s.repo == nil {
		return &MediaCreationListResult{Items: []MediaCreationRecord{}, Page: 1, PageSize: 20}, nil
	}
	res, err := s.repo.ListByUser(ctx, filter)
	if err != nil || res == nil {
		return res, err
	}
	for i := range res.Items {
		s.reconcileAsyncRecord(ctx, &res.Items[i])
	}
	return res, nil
}

func (s *MediaCreationService) GetByIDForUser(ctx context.Context, userID, id int64) (*MediaCreationRecord, error) {
	if s == nil || s.repo == nil {
		return nil, ErrMediaCreationNotFound
	}
	rec, err := s.repo.GetByIDForUser(ctx, userID, id)
	if err != nil || rec == nil {
		return rec, err
	}
	s.reconcileAsyncRecord(ctx, rec)
	return rec, nil
}

// reconcileAsyncRecord 仅对仍处于 queued/processing 的异步创作记录按需与 ImageTaskService 对账：
// 进程重启或崩溃导致异步执行协程失联后，及时将租约失效/已终态/过期的任务校准并异步回写，
// 避免页面长期停留“生成中”并持续轮询；已完成记录零额外查询开销。
func (s *MediaCreationService) reconcileAsyncRecord(ctx context.Context, rec *MediaCreationRecord) {
	if s == nil || s.imageTasks == nil || rec == nil {
		return
	}
	if rec.Mode != "async" || strings.TrimSpace(rec.TaskID) == "" {
		return
	}
	if rec.Status != MediaCreationStatusProcessing && rec.Status != MediaCreationStatusQueued {
		return
	}
	owner := ImageTaskOwner{UserID: rec.UserID, APIKeyID: rec.APIKeyID}
	task, err := s.imageTasks.Get(ctx, owner, rec.TaskID)
	if err != nil {
		if errors.Is(err, ErrImageTaskNotFound) && !rec.CreatedAt.IsZero() && time.Since(rec.CreatedAt) >= orphanAsyncCreationGracePeriod {
			zero := 0
			s.applyReconciledPatch(rec, MediaCreationStatusIndeterminate, 0, "", "", nil, &zero, nil, "task execution was interrupted or expired", time.Now().UTC())
		}
		return
	}
	if task == nil || task.Status == ImageTaskStatusProcessing {
		return
	}
	completedAt := time.Now().UTC()
	if task.CompletedAt != nil && *task.CompletedAt > 0 {
		completedAt = time.Unix(*task.CompletedAt, 0).UTC()
	}
	var durPtr *int
	if !rec.CreatedAt.IsZero() && completedAt.After(rec.CreatedAt) {
		ms := int(completedAt.Sub(rec.CreatedAt).Milliseconds())
		durPtr = &ms
	}
	switch task.Status {
	case ImageTaskStatusCompleted:
		var respMeta struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(task.Result, &respMeta)
		upstreamModel := strings.TrimSpace(respMeta.Model)
		assets := ExtractMediaCreationAssetsFromResponse(task.Result, 24*time.Hour)
		outCount := len(assets)
		firstSize := ""
		for _, a := range assets {
			if sz := strings.TrimSpace(a.Size); sz != "" {
				firstSize = sz
				break
			}
		}
		if outCount == 0 {
			s.applyReconciledPatch(rec, MediaCreationStatusFailed, 0, upstreamModel, firstSize, durPtr, &outCount, nil, extractCreationResultZeroOutputError(task.Result), completedAt)
		} else {
			s.applyReconciledPatch(rec, MediaCreationStatusSucceeded, 100, upstreamModel, firstSize, durPtr, &outCount, assets, "", completedAt)
		}
	case ImageTaskStatusFailed:
		zero := 0
		errMsg := extractCreationTaskErrorJSON(task.Error)
		if errMsg == "" {
			errMsg = "image generation failed"
		}
		s.applyReconciledPatch(rec, MediaCreationStatusFailed, 0, "", "", durPtr, &zero, nil, errMsg, completedAt)
	case string(MediaCreationStatusIndeterminate):
		zero := 0
		errMsg := extractCreationTaskErrorJSON(task.Error)
		if errMsg == "" {
			errMsg = "task execution was interrupted before completion could be confirmed"
		}
		s.applyReconciledPatch(rec, MediaCreationStatusIndeterminate, 0, "", "", durPtr, &zero, nil, errMsg, completedAt)
	}
}

func (s *MediaCreationService) applyReconciledPatch(
	rec *MediaCreationRecord,
	status MediaCreationStatus,
	progress int,
	upstreamModel string,
	size string,
	durMs *int,
	outCount *int,
	assets []MediaCreationAsset,
	errMsg string,
	completedAt time.Time,
) {
	sanitizedAssets := sanitizeMediaCreationAssets(assets)
	sanitizedErr := truncateUTF8Runes(strings.TrimSpace(errMsg), 500)
	rec.Status = status
	rec.Progress = progress
	if upstreamModel != "" {
		rec.UpstreamModel = upstreamModel
	}
	if size != "" && rec.Size == "" {
		rec.Size = size
	}
	if durMs != nil && rec.DurationMs == nil {
		rec.DurationMs = durMs
	}
	if outCount != nil {
		rec.OutputCount = *outCount
	}
	if len(sanitizedAssets) > 0 {
		rec.Assets = sanitizedAssets
	}
	rec.ErrorMessage = sanitizedErr
	rec.CompletedAt = clampJSONSafeTimePtr(completedAt)
	rec.UpdatedAt = completedAt

	// 按 task_id 施加短期节流，防止 DB 繁忙窗口内多标签高频轮询重复塞满异步通道。
	now := time.Now()
	if prev, ok := s.reconcileAt.Load(rec.TaskID); ok {
		if prevTime, ok := prev.(time.Time); ok && now.Sub(prevTime) < reconcileWriteThrottleWindow {
			return
		}
	}
	s.reconcileAt.Store(rec.TaskID, now)

	p := progress
	s.EnqueueUpdate(MediaCreationUpdatePatch{
		TaskID:        rec.TaskID,
		Status:        status,
		Progress:      &p,
		UpstreamModel: upstreamModel,
		Size:          size,
		DurationMs:    durMs,
		OutputCount:   outCount,
		Assets:        sanitizedAssets,
		ErrorMessage:  sanitizedErr,
		CompletedAt:   rec.CompletedAt,
	})
}

func extractCreationTaskErrorJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil {
		if msg := strings.TrimSpace(envelope.Error.Message); msg != "" {
			return msg
		}
		if msg := strings.TrimSpace(envelope.Message); msg != "" {
			return msg
		}
	}
	return strings.TrimSpace(string(raw))
}

func extractCreationResultZeroOutputError(raw json.RawMessage) string {
	var payload struct {
		Data []struct {
			Error struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			} `json:"error"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil {
		for _, item := range payload.Data {
			if msg := strings.TrimSpace(item.Error.Message); msg != "" {
				return msg
			}
			if code := strings.TrimSpace(item.Error.Code); code != "" {
				return code
			}
		}
	}
	return "upstream returned 0 generated images"
}

func (s *MediaCreationService) DeleteByIDForUser(ctx context.Context, userID, id int64) error {
	if s == nil || s.repo == nil {
		return ErrMediaCreationNotFound
	}
	return s.repo.DeleteByIDForUser(ctx, userID, id)
}

// RetentionDays 返回历史创作记录自动保留天数，便于前端展示提示。
func (s *MediaCreationService) RetentionDays() int {
	if s == nil || s.retentionDays <= 0 {
		return defaultMediaCreationRetentionDays
	}
	return s.retentionDays
}

func (s *MediaCreationService) workerLoop() {
	defer s.wg.Done()
	for {
		select {
		case op := <-s.queue:
			s.executeOp(op)
		case <-s.stopCh:
			for {
				select {
				case op := <-s.queue:
					s.executeOp(op)
				default:
					return
				}
			}
		}
	}
}

func (s *MediaCreationService) executeOp(op mediaCreationOp) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if op.create != nil {
		if err := s.repo.Create(ctx, op.create); err != nil {
			logger.L().Warn("media_creation.create_failed",
				zap.Int64("user_id", op.create.UserID),
				zap.String("platform", op.create.Platform),
				zap.String("task_id", op.create.TaskID),
				zap.Error(err),
			)
		}
		return
	}
	if op.update != nil {
		if err := s.repo.UpdateByTaskID(ctx, *op.update); err != nil {
			logger.L().Warn("media_creation.update_failed",
				zap.String("task_id", op.update.TaskID),
				zap.String("status", string(op.update.Status)),
				zap.Error(err),
			)
		}
	}
}

func (s *MediaCreationService) cleanupLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(defaultMediaCreationCleanupEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.runCleanupCycle()
		case <-s.stopCh:
			return
		}
	}
}

// runCleanupCycle 在单个清理周期内有界地分批删除过期创作记录，避免高流量场景下每周期只删一批导致持续积压。
func (s *MediaCreationService) runCleanupCycle() int64 {
	if s == nil || s.repo == nil {
		return 0
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -s.RetentionDays())
	var totalDeleted int64
	for i := 0; i < defaultMediaCreationCleanupMaxBatches; i++ {
		select {
		case <-s.stopCh:
			return totalDeleted
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		deleted, err := s.repo.DeleteOlderThan(ctx, cutoff, defaultMediaCreationCleanupBatchSize)
		cancel()
		if err != nil {
			logger.L().Warn("media_creation.cleanup_failed", zap.Error(err), zap.Int64("deleted_so_far", totalDeleted))
			return totalDeleted
		}
		totalDeleted += deleted
		if deleted < defaultMediaCreationCleanupBatchSize {
			break
		}
	}
	if totalDeleted > 0 {
		logger.L().Info("media_creation.cleanup_completed", zap.Int64("deleted", totalDeleted))
	}
	return totalDeleted
}

// ExtractMediaCreationAssetsFromResponse 从异步/同步生图响应 JSON 中提取资产列表，绝不落库大 base64。
func ExtractMediaCreationAssetsFromResponse(result json.RawMessage, defaultExpiry time.Duration) []MediaCreationAsset {
	if len(result) == 0 || !json.Valid(result) {
		return nil
	}
	var payload struct {
		Created int64 `json:"created"`
		Data    []struct {
			URL          string `json:"url"`
			B64JSON      string `json:"b64_json"`
			Size         string `json:"size"`
			OutputFormat string `json:"output_format"`
			Background   string `json:"background"`
			ZIndex       *int   `json:"z_index"`
			Name         string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result, &payload); err != nil || len(payload.Data) == 0 {
		return nil
	}
	baseTime := time.Now().UTC()
	if payload.Created > 0 {
		baseTime = time.Unix(payload.Created, 0).UTC()
	}
	if defaultExpiry <= 0 {
		defaultExpiry = 24 * time.Hour
	}
	assets := make([]MediaCreationAsset, 0, len(payload.Data))
	for _, item := range payload.Data {
		rawURL := strings.TrimSpace(item.URL)
		bg := truncateUTF8Runes(strings.TrimSpace(item.Background), 32)
		layerName := truncateUTF8Runes(strings.TrimSpace(item.Name), 80)
		var zIdx *int
		if item.ZIndex != nil {
			v := *item.ZIndex
			zIdx = &v
		}
		if isDirectUpstreamHTTPURL(rawURL) {
			source := detectMediaAssetSource(rawURL)
			exp := parseMediaAssetURLExpiry(rawURL, baseTime, defaultExpiry, source == MediaCreationAssetSourceR2)
			assets = append(assets, MediaCreationAsset{
				URL:          rawURL,
				Source:       source,
				Size:         strings.TrimSpace(item.Size),
				OutputFormat: strings.TrimSpace(item.OutputFormat),
				Background:   bg,
				ZIndex:       zIdx,
				Name:         layerName,
				ExpiresAt:    exp,
			})
		} else if strings.TrimSpace(item.B64JSON) != "" {
			assets = append(assets, MediaCreationAsset{
				Source:       MediaCreationAssetSourceInlineOmitted,
				Size:         strings.TrimSpace(item.Size),
				OutputFormat: strings.TrimSpace(item.OutputFormat),
				Background:   bg,
				ZIndex:       zIdx,
				Name:         layerName,
			})
		}
	}
	return assets
}

func detectMediaAssetSource(rawURL string) MediaCreationAssetSource {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if strings.Contains(lower, "x-tos-expires=") || strings.Contains(lower, "volces.com") {
		return MediaCreationAssetSourceUpstreamURL
	}
	if strings.Contains(lower, "x-amz-expires=") ||
		strings.Contains(lower, "r2.cloudflarestorage.com") ||
		strings.Contains(lower, "aliyuncs.com") ||
		strings.Contains(lower, "amazonaws.com") {
		return MediaCreationAssetSourceR2
	}
	hasTempQuery := false
	pathLower := lower
	if parsed, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		pathLower = strings.ToLower(parsed.Path)
		for k := range parsed.Query() {
			kl := strings.ToLower(k)
			if kl == "expires" || kl == "token" || kl == "sig" || kl == "signature" || strings.HasPrefix(kl, "x-tos-") {
				hasTempQuery = true
				break
			}
		}
	}
	if !hasTempQuery && (strings.Contains(pathLower, "/images/") ||
		strings.Contains(pathLower, "/videos/") ||
		strings.Contains(pathLower, "/audio/") ||
		looksLikeStoredMediaObjectKey(pathLower)) {
		return MediaCreationAssetSourceR2
	}
	return MediaCreationAssetSourceUpstreamURL
}

func looksLikeStoredMediaObjectKey(pathLower string) bool {
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".webp", ".gif", ".mp4", ".webm", ".mp3", ".wav"} {
		if strings.HasSuffix(pathLower, ext) {
			stem := strings.TrimSuffix(pathLower, ext)
			if idx := strings.LastIndexByte(stem, '_'); idx > 0 && idx < len(stem)-1 {
				allDigits := true
				for i := idx + 1; i < len(stem); i++ {
					if stem[i] < '0' || stem[i] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					return true
				}
			}
		}
	}
	return false
}

func queryGetFold(q url.Values, targetKey string) string {
	if v := strings.TrimSpace(q.Get(targetKey)); v != "" {
		return v
	}
	for k, vals := range q {
		if strings.EqualFold(k, targetKey) && len(vals) > 0 {
			if v := strings.TrimSpace(vals[0]); v != "" {
				return v
			}
		}
	}
	return ""
}

func clampJSONSafeTimePtr(t time.Time) *time.Time {
	t = t.UTC()
	if y := t.Year(); y < 1970 || y > 9999 {
		return nil
	}
	return &t
}

// parseMediaAssetURLExpiry 按实际存储链接解析过期时间（大小写不敏感，带 Duration 溢出与 JSON 年份范围保护）：
//   - 火山 TOS 预签名链接：解析 X-Tos-Date + X-Tos-Expires；
//   - S3/R2 预签名链接：解析 X-Amz-Date + X-Amz-Expires（如 72h）；
//   - 带 Unix Expires 参数的签名链接：兼容秒与毫秒时间戳；
//   - 无签名参数的 R2 公共 CDN 链接：视为永久可访问，返回 nil，不虚构 24h 过期；
//   - 其他上游直链：按 defaultExpiry 回退。
func parseMediaAssetURLExpiry(rawURL string, baseTime time.Time, defaultExpiry time.Duration, isR2 bool) *time.Time {
	if baseTime.IsZero() {
		baseTime = time.Now().UTC()
	}
	if parsed, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		q := parsed.Query()
		if exp := parseSignedDurationExpiry(q, "X-Tos-Date", "X-Tos-Expires", baseTime); exp != nil {
			return exp
		}
		if exp := parseSignedDurationExpiry(q, "X-Amz-Date", "X-Amz-Expires", baseTime); exp != nil {
			return exp
		}
		if expStr := queryGetFold(q, "Expires"); expStr != "" {
			if unixVal, convErr := strconv.ParseInt(expStr, 10, 64); convErr == nil && unixVal > 1_000_000_000 {
				if unixVal > 100_000_000_000 {
					unixVal /= 1000
				}
				if clamped := clampJSONSafeTimePtr(time.Unix(unixVal, 0)); clamped != nil {
					return clamped
				}
			}
		}
	}
	if isR2 {
		return nil
	}
	if defaultExpiry <= 0 {
		defaultExpiry = 24 * time.Hour
	}
	return clampJSONSafeTimePtr(baseTime.Add(defaultExpiry))
}

func parseSignedDurationExpiry(q url.Values, dateKey, expiresKey string, fallbackBase time.Time) *time.Time {
	expStr := queryGetFold(q, expiresKey)
	if expStr == "" {
		return nil
	}
	expSec, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || expSec <= 0 {
		return nil
	}
	if expSec > maxSignedURLExpirySeconds {
		expSec = maxSignedURLExpirySeconds
	}
	start := fallbackBase
	if dateStr := queryGetFold(q, dateKey); dateStr != "" {
		if t, parseErr := time.Parse("20060102T150405Z", dateStr); parseErr == nil {
			start = t
		}
	}
	return clampJSONSafeTimePtr(start.Add(time.Duration(expSec) * time.Second))
}

func sanitizeMediaCreationRecord(rec MediaCreationRecord) MediaCreationRecord {
	if rec.MediaType == "" {
		rec.MediaType = string(PlatformCategoryImage)
	}
	if rec.Mode == "" {
		rec.Mode = "sync"
	}
	rec.PromptSummary = truncateUTF8Runes(strings.TrimSpace(rec.PromptSummary), defaultMediaCreationMaxPromptLen)
	rec.ErrorMessage = truncateUTF8Runes(strings.TrimSpace(rec.ErrorMessage), 500)
	rec.Assets = sanitizeMediaCreationAssets(rec.Assets)
	if rec.Progress < 0 {
		rec.Progress = 0
	} else if rec.Progress > 100 {
		rec.Progress = 100
	}
	return rec
}

func sanitizeMediaCreationAssets(in []MediaCreationAsset) []MediaCreationAsset {
	if len(in) == 0 {
		return nil
	}
	out := make([]MediaCreationAsset, 0, len(in))
	for _, item := range in {
		rawURL := strings.TrimSpace(item.URL)
		// 严禁把 data:image/...;base64,...、javascript: 等非 http(s) 危险 URI 或超长链接写入数据库。
		if rawURL == "" {
			item.URL = ""
		} else if !isDirectUpstreamHTTPURL(rawURL) || len(rawURL) > 4096 {
			item.URL = ""
			item.Source = MediaCreationAssetSourceInlineOmitted
		} else {
			item.URL = rawURL
		}
		item.Background = truncateUTF8Runes(strings.TrimSpace(item.Background), 32)
		item.Name = truncateUTF8Runes(strings.TrimSpace(item.Name), 80)
		out = append(out, item)
	}
	return out
}

func truncateUTF8Runes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}
