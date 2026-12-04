package handler

// TMDb IP 名单管理接口：自动发现、手动选取、清空。
//
// 背景见 internal/netx/discovery.go 与 internal/service/netx_admin.go：国内 DoH
// 会给污染答案，所以这里允许管理员手动贴 CloudFront 边缘 IP，或者让服务从
// AWS 官方网段里抽样自证后落库。所有写操作都会立即作用到共享候选池。
//
//	GET    /api/admin/netx/tmdb/status
//	POST   /api/admin/netx/tmdb/refresh   {"sample":20,"apply":false}
//	PUT    /api/admin/netx/tmdb/ips       {"ips":["1.2.3.4", ...]}
//	DELETE /api/admin/netx/tmdb/ips

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/truewhile/MeBox/internal/service"
)

// netxRefreshReq 是刷新请求体：sample 省略时用服务端默认值，apply 默认 false
// （先看扫到什么，再决定是否写库）。
type netxRefreshReq struct {
	Sample int  `json:"sample"`
	Apply  bool `json:"apply"`
}

// netxApplyReq 是手动选取请求体。
type netxApplyReq struct {
	IPs []string `json:"ips"`
}

func netxTMDbStatusHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		status, err := svc.NetxAdmin.Status(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, status)
	}
}

func netxTMDbRefreshHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req netxRefreshReq
		// 允许空 body：等价于 sample 默认、只看不写。
		_ = c.ShouldBindJSON(&req)
		results, err := svc.NetxAdmin.Refresh(c.Request.Context(), req.Sample, req.Apply)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"applied": req.Apply,
			"count":   len(results),
			"ips":     results,
		})
	}
}

func netxTMDbApplyHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req netxApplyReq
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		result, err := svc.NetxAdmin.Apply(c.Request.Context(), req.IPs)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, result)
	}
}

func netxTMDbClearHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := svc.NetxAdmin.Clear(c.Request.Context()); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.Status(http.StatusNoContent)
	}
}
