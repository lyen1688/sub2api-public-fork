package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/gin-gonic/gin"
)

// registerCustomCreationRecordRoutes 在用户认证路由组中挂载「创作记录」接口。
func registerCustomCreationRecordRoutes(authenticated *gin.RouterGroup, h *handler.Handlers) {
	if authenticated == nil || h == nil || h.CreationRecord == nil {
		return
	}
	creations := authenticated.Group("/creations")
	{
		creations.GET("", h.CreationRecord.List)
		creations.GET("/:id", h.CreationRecord.GetByID)
		creations.DELETE("/:id", h.CreationRecord.Delete)
	}
}
