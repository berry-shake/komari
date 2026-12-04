package admin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/pkg/frontend"
	"github.com/komari-monitor/komari/web/api"
)

// RegisterFrontendRoutes exposes the web interface update controls below the
// administrator guard.
func RegisterFrontendRoutes(group *gin.RouterGroup, m *frontend.Manager) {
	g := group.Group("/frontend")
	g.GET("", func(c *gin.Context) { api.RespondSuccess(c, m.Status()) })
	g.POST("/check", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), time.Minute)
		defer cancel()
		_, err := m.Check(ctx)
		frontendRespond(c, m.Status(), err)
	})
	g.POST("/update", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Minute)
		defer cancel()
		st, err := m.Install(ctx)
		if err == nil {
			frontendAudit(c, "update frontend to "+st.Version)
		}
		frontendRespond(c, st, err)
	})
	g.POST("/rollback", func(c *gin.Context) {
		st, err := m.Rollback()
		if err == nil {
			frontendAudit(c, "revert frontend to embedded "+st.Version)
		}
		frontendRespond(c, st, err)
	})
	g.PUT("/settings", func(c *gin.Context) {
		var in struct {
			AutoUpdate *bool `json:"auto_update"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.AutoUpdate == nil {
			api.RespondError(c, http.StatusBadRequest, "auto_update 必须为布尔值")
			return
		}
		st, err := m.SetAutoUpdate(*in.AutoUpdate)
		if err == nil {
			state := "off"
			if *in.AutoUpdate {
				state = "on"
			}
			frontendAudit(c, "frontend auto update "+state)
		}
		frontendRespond(c, st, err)
	})
}

func frontendAudit(c *gin.Context, message string) {
	uuid, _ := c.Get("uuid")
	user, _ := uuid.(string)
	auditlog.Log(c.ClientIP(), user, message, "info")
}

func frontendRespond(c *gin.Context, st frontend.Status, err error) {
	switch {
	case err == nil:
		api.RespondSuccess(c, st)
	case errors.Is(err, frontend.ErrBusy), errors.Is(err, frontend.ErrNoUpdate):
		api.RespondError(c, http.StatusConflict, err.Error())
	default:
		// Network, checksum and package problems come from the release side.
		api.RespondError(c, http.StatusBadGateway, err.Error())
	}
}
