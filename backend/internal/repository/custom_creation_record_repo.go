package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type mediaCreationRepository struct {
	db *sql.DB
}

// NewMediaCreationRepository 构造创作记录 SQL 仓储。
func NewMediaCreationRepository(db *sql.DB) service.MediaCreationRepository {
	return &mediaCreationRepository{db: db}
}

func (r *mediaCreationRepository) Create(ctx context.Context, record *service.MediaCreationRecord) error {
	if r == nil || r.db == nil || record == nil {
		return nil
	}
	assetsJSON, err := json.Marshal(nonNilCreationAssets(record.Assets))
	if err != nil {
		return fmt.Errorf("marshal media creation assets: %w", err)
	}
	now := time.Now().UTC()
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	query := `
		INSERT INTO media_creation_records (
			user_id, api_key_id, group_id, platform, media_type, mode,
			task_id, request_id, requested_model, upstream_model, prompt_summary,
			size, input_image_count, output_count, status, progress, assets,
			duration_ms, rate_multiplier, total_cost, actual_cost, error_message,
			created_at, updated_at, completed_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11,
			$12, $13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22,
			$23, $24, $25
		)
		RETURNING id`
	return r.db.QueryRowContext(
		ctx, query,
		record.UserID, record.APIKeyID, record.GroupID, record.Platform, record.MediaType, record.Mode,
		record.TaskID, record.RequestID, record.RequestedModel, record.UpstreamModel, record.PromptSummary,
		record.Size, record.InputImageCount, record.OutputCount, string(record.Status), record.Progress, assetsJSON,
		record.DurationMs, record.RateMultiplier, record.TotalCost, record.ActualCost, record.ErrorMessage,
		record.CreatedAt, record.UpdatedAt, record.CompletedAt,
	).Scan(&record.ID)
}

func (r *mediaCreationRepository) UpdateByTaskID(ctx context.Context, patch service.MediaCreationUpdatePatch) error {
	if r == nil || r.db == nil || strings.TrimSpace(patch.TaskID) == "" {
		return nil
	}
	setClauses := []string{"updated_at = NOW()"}
	args := make([]any, 0, 12)
	argPos := 1

	if patch.Status != "" {
		setClauses = append(setClauses, fmt.Sprintf("status = $%d", argPos))
		args = append(args, string(patch.Status))
		argPos++
	}
	if patch.Progress != nil {
		setClauses = append(setClauses, fmt.Sprintf("progress = $%d", argPos))
		args = append(args, *patch.Progress)
		argPos++
	}
	if patch.UpstreamModel != "" {
		setClauses = append(setClauses, fmt.Sprintf("upstream_model = $%d", argPos))
		args = append(args, patch.UpstreamModel)
		argPos++
	}
	if patch.OutputCount != nil {
		setClauses = append(setClauses, fmt.Sprintf("output_count = $%d", argPos))
		args = append(args, *patch.OutputCount)
		argPos++
	}
	if patch.InputImageCount != nil {
		setClauses = append(setClauses, fmt.Sprintf("input_image_count = $%d", argPos))
		args = append(args, *patch.InputImageCount)
		argPos++
	}
	if patch.Size != "" {
		setClauses = append(setClauses, fmt.Sprintf("size = $%d", argPos))
		args = append(args, patch.Size)
		argPos++
	}
	if patch.Assets != nil {
		assetsJSON, err := json.Marshal(nonNilCreationAssets(patch.Assets))
		if err != nil {
			return fmt.Errorf("marshal media creation assets: %w", err)
		}
		setClauses = append(setClauses, fmt.Sprintf("assets = $%d", argPos))
		args = append(args, assetsJSON)
		argPos++
	}
	if patch.DurationMs != nil {
		setClauses = append(setClauses, fmt.Sprintf("duration_ms = $%d", argPos))
		args = append(args, *patch.DurationMs)
		argPos++
	}
	if patch.RateMultiplier != nil {
		setClauses = append(setClauses, fmt.Sprintf("rate_multiplier = $%d", argPos))
		args = append(args, *patch.RateMultiplier)
		argPos++
	}
	if patch.TotalCost != nil {
		setClauses = append(setClauses, fmt.Sprintf("total_cost = $%d", argPos))
		args = append(args, *patch.TotalCost)
		argPos++
	}
	if patch.ActualCost != nil {
		setClauses = append(setClauses, fmt.Sprintf("actual_cost = $%d", argPos))
		args = append(args, *patch.ActualCost)
		argPos++
	}
	if patch.ErrorMessage != "" {
		setClauses = append(setClauses, fmt.Sprintf("error_message = $%d", argPos))
		args = append(args, patch.ErrorMessage)
		argPos++
	}
	if patch.CompletedAt != nil {
		setClauses = append(setClauses, fmt.Sprintf("completed_at = $%d", argPos))
		args = append(args, *patch.CompletedAt)
		argPos++
	}

	args = append(args, strings.TrimSpace(patch.TaskID))
	// 终态守卫：仅允许处于 queued/processing 的进行中任务迁移状态，防止晚到并发补丁回退已终态记录。
	query := fmt.Sprintf("UPDATE media_creation_records SET %s WHERE task_id = $%d AND status IN ('queued', 'processing')", strings.Join(setClauses, ", "), argPos)
	_, err := r.db.ExecContext(ctx, query, args...)
	return err
}

func (r *mediaCreationRepository) ListByUser(ctx context.Context, filter service.MediaCreationListFilter) (*service.MediaCreationListResult, error) {
	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	where := []string{"user_id = $1"}
	args := []any{filter.UserID}
	argPos := 2

	if v := strings.TrimSpace(filter.MediaType); v != "" {
		where = append(where, fmt.Sprintf("media_type = $%d", argPos))
		args = append(args, v)
		argPos++
	}
	if v := strings.TrimSpace(filter.Mode); v != "" {
		where = append(where, fmt.Sprintf("mode = $%d", argPos))
		args = append(args, v)
		argPos++
	}
	if v := strings.TrimSpace(filter.Status); v != "" {
		where = append(where, fmt.Sprintf("status = $%d", argPos))
		args = append(args, v)
		argPos++
	}
	if v := strings.TrimSpace(filter.Model); v != "" {
		escaped := escapeCreationILIKE(v)
		where = append(where, fmt.Sprintf("(requested_model ILIKE $%d ESCAPE '\\' OR upstream_model ILIKE $%d ESCAPE '\\')", argPos, argPos))
		args = append(args, "%"+escaped+"%")
		argPos++
	}
	if filter.StartTime != nil {
		where = append(where, fmt.Sprintf("created_at >= $%d", argPos))
		args = append(args, *filter.StartTime)
		argPos++
	}
	if filter.EndTime != nil {
		where = append(where, fmt.Sprintf("created_at <= $%d", argPos))
		args = append(args, *filter.EndTime)
		argPos++
	}

	whereSQL := strings.Join(where, " AND ")
	var total int64
	if err := r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM media_creation_records WHERE "+whereSQL, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count media creation records: %w", err)
	}

	pages := int((total + int64(pageSize) - 1) / int64(pageSize))
	if total == 0 || int64(page-1) >= int64(pages) {
		return &service.MediaCreationListResult{
			Items:    []service.MediaCreationRecord{},
			Total:    total,
			Page:     page,
			PageSize: pageSize,
			Pages:    pages,
		}, nil
	}

	offset := int64(page-1) * int64(pageSize)
	listArgs := append(append([]any(nil), args...), pageSize, offset)
	query := fmt.Sprintf(`
		SELECT id, user_id, api_key_id, group_id, platform, media_type, mode,
		       task_id, request_id, requested_model, upstream_model, prompt_summary,
		       size, input_image_count, output_count, status, progress, assets,
		       duration_ms, rate_multiplier, total_cost, actual_cost, error_message,
		       created_at, updated_at, completed_at
		  FROM media_creation_records
		 WHERE %s
		 ORDER BY created_at DESC, id DESC
		 LIMIT $%d OFFSET $%d`, whereSQL, argPos, argPos+1)
	rows, err := r.db.QueryContext(ctx, query, listArgs...)
	if err != nil {
		return nil, fmt.Errorf("list media creation records: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.MediaCreationRecord, 0, pageSize)
	for rows.Next() {
		rec, scanErr := scanMediaCreationRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if total > 0 {
		pages = int(math.Ceil(float64(total) / float64(pageSize)))
	}
	return &service.MediaCreationListResult{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Pages:    pages,
	}, nil
}

func (r *mediaCreationRepository) GetByIDForUser(ctx context.Context, userID, id int64) (*service.MediaCreationRecord, error) {
	query := `
		SELECT id, user_id, api_key_id, group_id, platform, media_type, mode,
		       task_id, request_id, requested_model, upstream_model, prompt_summary,
		       size, input_image_count, output_count, status, progress, assets,
		       duration_ms, rate_multiplier, total_cost, actual_cost, error_message,
		       created_at, updated_at, completed_at
		  FROM media_creation_records
		 WHERE id = $1 AND user_id = $2`
	row := r.db.QueryRowContext(ctx, query, id, userID)
	rec, err := scanMediaCreationRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrMediaCreationNotFound
		}
		return nil, err
	}
	return &rec, nil
}

func (r *mediaCreationRepository) DeleteByIDForUser(ctx context.Context, userID, id int64) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM media_creation_records WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return service.ErrMediaCreationNotFound
	}
	return nil
}

func (r *mediaCreationRepository) DeleteOlderThan(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 1000
	}
	res, err := r.db.ExecContext(ctx, `
		DELETE FROM media_creation_records
		 WHERE id IN (
			SELECT id FROM media_creation_records
			 WHERE created_at < $1
			 ORDER BY created_at ASC
			 LIMIT $2
		 )`, cutoff, limit)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

type creationRowScanner interface {
	Scan(dest ...any) error
}

func scanMediaCreationRow(scanner creationRowScanner) (service.MediaCreationRecord, error) {
	var (
		rec        service.MediaCreationRecord
		statusStr  string
		assetsJSON []byte
	)
	err := scanner.Scan(
		&rec.ID, &rec.UserID, &rec.APIKeyID, &rec.GroupID, &rec.Platform, &rec.MediaType, &rec.Mode,
		&rec.TaskID, &rec.RequestID, &rec.RequestedModel, &rec.UpstreamModel, &rec.PromptSummary,
		&rec.Size, &rec.InputImageCount, &rec.OutputCount, &statusStr, &rec.Progress, &assetsJSON,
		&rec.DurationMs, &rec.RateMultiplier, &rec.TotalCost, &rec.ActualCost, &rec.ErrorMessage,
		&rec.CreatedAt, &rec.UpdatedAt, &rec.CompletedAt,
	)
	if err != nil {
		return service.MediaCreationRecord{}, err
	}
	rec.Status = service.MediaCreationStatus(statusStr)
	if len(assetsJSON) > 0 {
		if unmarshalErr := json.Unmarshal(assetsJSON, &rec.Assets); unmarshalErr != nil {
			rec.Assets = []service.MediaCreationAsset{}
		}
	}
	if rec.Assets == nil {
		rec.Assets = []service.MediaCreationAsset{}
	}
	return rec, nil
}

func nonNilCreationAssets(in []service.MediaCreationAsset) []service.MediaCreationAsset {
	if in == nil {
		return []service.MediaCreationAsset{}
	}
	return in
}

func escapeCreationILIKE(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
