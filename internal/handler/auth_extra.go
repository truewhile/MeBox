// Package handler — auth surface beyond /login + /register:
//
//	POST /auth/refresh   — issue a fresh JWT for the current user
//	POST /auth/logout    — best-effort no-op (kept for parity)
//	PATCH /auth/profile  — alias for /me
package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/middleware"
	"github.com/truewhile/MeBox/internal/service"
)

// refreshHandler returns a fresh token signed for the current user.
// Because we don't track refresh tokens server-side, the caller's
// existing access token is sufficient — it must already pass the
// AuthRequired middleware.
func refreshHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, _ := c.Get(middleware.CtxUserID)
		u, err := svc.Repo.User.FindByID(c.Request.Context(), toString(uid))
		if err != nil || u == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid session"})
			return
		}
		token, err := svc.Auth.IssueToken(u)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"token": token, "user": u})
	}
}

// logoutHandler 撤销当前登录会话并清掉浏览器 cookie。
//
// 访问令牌带 sid 时只撤销这一次登录（其他设备 / 其他浏览器的会话保留）；
// 历史令牌没有 sid，退回「撤销该用户全部刷新令牌与会话」的旧口径。
// 撤销失败只记日志，仍然返回 204：登出必须让客户端能离开。
func logoutHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		clearAccessTokenCookie(c)
		if svc != nil && svc.Auth != nil {
			userID := c.GetString(middleware.CtxUserID)
			sessionID := c.GetString(middleware.CtxAuthSessionID)
			if userID != "" {
				var err error
				if sessionID != "" {
					err = svc.Auth.LogoutSession(c.Request.Context(), userID, sessionID)
				} else {
					err = svc.Auth.Logout(c.Request.Context(), userID)
				}
				if err != nil && svc.Log != nil {
					svc.Log.Warn("logout revoke failed", zap.String("user_id", userID), zap.Error(err))
				}
			}
		}
		c.Status(http.StatusNoContent)
	}
}
