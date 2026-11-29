package handler

import (
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// CreationRecordHandler 处理用户侧「创作记录」查询与删除接口（严格按 user_id 隔离）。
type CreationRecordHandler struct {
	creationService *service.MediaCreationService
}

func NewCreationRecordHandler(creationService *service.MediaCreationService) *CreationRecordHandler {
	return &CreationRecordHandler{creationService: creationService}
}

func (h *CreationRecordHandler) List(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	filter := service.MediaCreationListFilter{
		UserID:    subject.UserID,
		MediaType: strings.TrimSpace(c.Query("media_type")),
		Mode:      strings.TrimSpace(c.Query("mode")),
		Status:    strings.TrimSpace(c.Query("status")),
		Model:     strings.TrimSpace(c.Query("model")),
		Page:      page,
		PageSize:  pageSize,
	}
	if startRaw := strings.TrimSpace(c.Query("start_date")); startRaw != "" {
		if t, err := parseCreationTimeParam(startRaw, false); err == nil {
			filter.StartTime = &t
		}
	}
	if endRaw := strings.TrimSpace(c.Query("end_date")); endRaw != "" {
		if t, err := parseCreationTimeParam(endRaw, true); err == nil {
			filter.EndTime = &t
		}
	}

	result, err := h.creationService.ListByUser(c.Request.Context(), filter)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{
		"items":          result.Items,
		"total":          result.Total,
		"page":           result.Page,
		"page_size":      result.PageSize,
		"pages":          result.Pages,
		"retention_days": h.creationService.RetentionDays(),
	})
}

func (h *CreationRecordHandler) GetByID(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid creation record ID")
		return
	}
	record, err := h.creationService.GetByIDForUser(c.Request.Context(), subject.UserID, id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, record)
}

func (h *CreationRecordHandler) Delete(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid creation record ID")
		return
	}
	if err := h.creationService.DeleteByIDForUser(c.Request.Context(), subject.UserID, id); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"deleted": true})
}

func parseCreationTimeParam(raw string, endOfDay bool) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, err
	}
	if endOfDay {
		return t.Add(24*time.Hour - time.Nanosecond), nil
	}
	return t, nil
}
