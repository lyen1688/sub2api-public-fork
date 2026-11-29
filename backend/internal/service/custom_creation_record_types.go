package service

import (
	"context"
	"time"
)

// MediaCreationStatus 描述一条创作记录（同步或异步）的生命周期状态。
type MediaCreationStatus string

const (
	MediaCreationStatusQueued        MediaCreationStatus = "queued"
	MediaCreationStatusProcessing    MediaCreationStatus = "processing"
	MediaCreationStatusSucceeded     MediaCreationStatus = "succeeded"
	MediaCreationStatusFailed        MediaCreationStatus = "failed"
	MediaCreationStatusIndeterminate MediaCreationStatus = "indeterminate"
)

// MediaCreationAssetSource 描述产出作品 URL 的存储来源。
type MediaCreationAssetSource string

const (
	MediaCreationAssetSourceUpstreamURL   MediaCreationAssetSource = "upstream_url"
	MediaCreationAssetSourceR2            MediaCreationAssetSource = "r2"
	MediaCreationAssetSourceInlineOmitted MediaCreationAssetSource = "inline_omitted"
)

// MediaCreationAsset 描述单条创作记录中的一个产出文件（图片或视频）。
type MediaCreationAsset struct {
	URL          string                   `json:"url,omitempty"`
	Source       MediaCreationAssetSource `json:"source"`
	Size         string                   `json:"size,omitempty"`
	OutputFormat string                   `json:"output_format,omitempty"`
	Background   string                   `json:"background,omitempty"`
	ZIndex       *int                     `json:"z_index,omitempty"`
	Name         string                   `json:"name,omitempty"`
	ExpiresAt    *time.Time               `json:"expires_at,omitempty"`
}

// MediaCreationRecord 独立于 usage_logs 的媒体创作记录实体。
type MediaCreationRecord struct {
	ID              int64                `json:"id"`
	UserID          int64                `json:"user_id"`
	APIKeyID        int64                `json:"api_key_id"`
	GroupID         *int64               `json:"group_id,omitempty"`
	Platform        string               `json:"platform"`
	MediaType       string               `json:"media_type"` // "image" | "video" | "audio"
	Mode            string               `json:"mode"`       // "sync" | "async"
	TaskID          string               `json:"task_id,omitempty"`
	RequestID       string               `json:"request_id,omitempty"`
	RequestedModel  string               `json:"requested_model"`
	UpstreamModel   string               `json:"upstream_model,omitempty"`
	PromptSummary   string               `json:"prompt_summary,omitempty"`
	Size            string               `json:"size,omitempty"`
	InputImageCount int                  `json:"input_image_count"`
	OutputCount     int                  `json:"output_count"`
	Status          MediaCreationStatus  `json:"status"`
	Progress        int                  `json:"progress"` // 0..100
	Assets          []MediaCreationAsset `json:"assets"`
	DurationMs      *int                 `json:"duration_ms,omitempty"`
	RateMultiplier  float64              `json:"rate_multiplier"`
	TotalCost       float64              `json:"total_cost"`
	ActualCost      float64              `json:"actual_cost"`
	ErrorMessage    string               `json:"error_message,omitempty"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
	CompletedAt     *time.Time           `json:"completed_at,omitempty"`
}

// MediaCreationListFilter 用户查询「创作记录」的筛选条件。
type MediaCreationListFilter struct {
	UserID    int64
	MediaType string
	Mode      string
	Status    string
	Model     string
	StartTime *time.Time
	EndTime   *time.Time
	Page      int
	PageSize  int
}

// MediaCreationListResult 分页结果。
type MediaCreationListResult struct {
	Items    []MediaCreationRecord `json:"items"`
	Total    int64                 `json:"total"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"page_size"`
	Pages    int                   `json:"pages"`
}

// MediaCreationUpdatePatch 异步任务推进/终态更新补丁。
type MediaCreationUpdatePatch struct {
	TaskID          string
	Status          MediaCreationStatus
	Progress        *int
	UpstreamModel   string
	OutputCount     *int
	InputImageCount *int
	Size            string
	Assets          []MediaCreationAsset
	DurationMs      *int
	RateMultiplier  *float64
	TotalCost       *float64
	ActualCost      *float64
	ErrorMessage    string
	CompletedAt     *time.Time
}

// MediaCreationRepository 持久化仓储接口。
type MediaCreationRepository interface {
	Create(ctx context.Context, record *MediaCreationRecord) error
	UpdateByTaskID(ctx context.Context, patch MediaCreationUpdatePatch) error
	ListByUser(ctx context.Context, filter MediaCreationListFilter) (*MediaCreationListResult, error)
	GetByIDForUser(ctx context.Context, userID, id int64) (*MediaCreationRecord, error)
	DeleteByIDForUser(ctx context.Context, userID, id int64) error
	DeleteOlderThan(ctx context.Context, cutoff time.Time, limit int) (int64, error)
}
