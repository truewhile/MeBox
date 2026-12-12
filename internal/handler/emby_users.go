package handler

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/truewhile/MeBox/internal/service"
)

// ─── Users / Auth ────────────────────────────────────────────────────────────

// embyAuthByNameHandler 处理 POST /Users/AuthenticateByName。
//
// 这是 Emby 客户端登录的唯一入口（Infuse / Yamby / Hills 等都走这里）。
// 用户名+密码 → 调用我们已有的 AuthService.Login → 返回 AccessToken + User。
func embyAuthByNameHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		req, err := parseEmbyAuthByNameReq(c)
		if err != nil {
			embyError(c, http.StatusBadRequest, "invalid body")
			return
		}
		password := req.Pw
		if password == "" {
			password = req.Password
		}
		if strings.TrimSpace(req.Username) == "" || password == "" {
			if req.PasswordMd5 != "" || req.PasswordSha1 != "" {
				embyError(c, http.StatusBadRequest, "plain password required")
				return
			}
			embyError(c, http.StatusBadRequest, "missing username or password")
			return
		}
		clientInfo := embyClientInfoFromRequest(c)
		user, err := svc.Auth.Authenticate(c.Request.Context(), req.Username, password)
		if err != nil {
			// 支持电视端/客户端一次性 6 位临时密码登录 (OTP)。
			if tempUser, ok := svc.Auth.VerifyAndConsumeTemporaryPassword(c.Request.Context(), req.Username, password); ok {
				user = tempUser
				err = nil
			}
		}
		if err != nil {
			embyError(c, http.StatusUnauthorized, err.Error())
			return
		}
		// 记录登录设备会话并执行防共享检测（登录客户端数 / 设备指纹）。
		if svc.Sessions != nil {
			svc.Sessions.RecordLogin(c.Request.Context(), user.ID, user.Username,
				clientInfo.DeviceID,
				clientInfo.DeviceName,
				clientInfo.Client,
				c.ClientIP())
		}
		if svc.Device != nil {
			svc.Device.RecordLogin(c.Request.Context(), user.ID,
				clientInfo.DeviceID,
				clientInfo.DeviceName,
				clientInfo.Client,
				c.ClientIP())
		}
		userPayload, _ := svc.Emby.FindUser(c.Request.Context(), user.ID)
		// Emby/Jellyfin 客户端没有 refresh token 机制，签到的是长期 token。
		// 这里给 token 绑定真实设备会话；会话被踢/改密后 Emby 令牌也会失效。
		accessToken, err := svc.Auth.IssueEmbyTokenWithSession(c.Request.Context(), user, service.CreateAuthSessionInput{
			DeviceID:      clientInfo.DeviceID,
			DeviceName:    clientInfo.DeviceName,
			ClientName:    clientInfo.Client,
			ClientVersion: "",
		})
		if err != nil || accessToken == "" {
			// 会话仓储暂不可用时保留旧行为，至少不阻断登录。
			accessToken, err = svc.Auth.IssueEmbyToken(user)
		}
		if err != nil || accessToken == "" {
			embyError(c, http.StatusServiceUnavailable, "cannot issue access token")
			return
		}
		embyRememberCompatSession(c, accessToken)
		c.JSON(http.StatusOK, gin.H{
			"AccessToken": accessToken,
			"ServerId":    "mebox-001",
			"User":        userPayload,
			"SessionInfo": gin.H{
				"Id":         user.ID,
				"UserId":     user.ID,
				"UserName":   user.Username,
				"Client":     clientInfo.Client,
				"DeviceId":   clientInfo.DeviceID,
				"DeviceName": clientInfo.DeviceName,
			},
		})
	}
}

func embyPublicUsersHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 公开用户列表（Emby Web 客户端登录页拉这个，列出可见用户）。
		users, err := svc.Emby.ListUsers(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusOK, []any{})
			return
		}
		// 公开版本只暴露 Id + Name，不包含 Policy。
		out := make([]map[string]any, 0, len(users))
		for _, u := range users {
			out = append(out, map[string]any{
				"Id":          u["Id"],
				"Name":        u["Name"],
				"ServerId":    u["ServerId"],
				"HasPassword": true,
			})
		}
		c.JSON(http.StatusOK, out)
	}
}

func embyListUsersHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		users, err := svc.Emby.ListUsers(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, users)
	}
}

func embyMeHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid := embyUserID(c)
		if uid == "" {
			embyError(c, http.StatusUnauthorized, "not authenticated")
			return
		}
		u, err := svc.Emby.FindUser(c.Request.Context(), uid)
		if err != nil || u == nil {
			embyError(c, http.StatusNotFound, "user not found")
			return
		}
		c.JSON(http.StatusOK, u)
	}
}

func embyGetUserByIDHandler(svc *service.Container) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid := embyUserID(c)
		if uid == "" {
			embyError(c, http.StatusUnauthorized, "not authenticated")
			return
		}
		// 只返回调用者自己的用户对象：客户端误传其他 userId 时回退到
		// 调用者自身（保留旧行为的兼容语义），但绝不返回他人数据。
		u, err := svc.Emby.FindUser(c.Request.Context(), uid)
		if err == nil && u != nil {
			c.JSON(http.StatusOK, u)
			return
		}
		c.JSON(http.StatusOK, embyFallbackUser(uid))
	}
}

// embyFallbackUser 是查库失败时的最后兜底（保持客户端可渲染）。
// Policy 必须是最小权限：不声明管理员/删除内容/控制他人等能力，
// 实际权限始终由服务端各路由的校验决定。
func embyFallbackUser(id string) gin.H {
	if strings.TrimSpace(id) == "" {
		id = "mebox-user"
	}
	return gin.H{
		"Id":                        id,
		"Name":                      "MeBox",
		"ServerId":                  "mebox-001",
		"HasPassword":               true,
		"HasConfiguredPassword":     true,
		"HasConfiguredEasyPassword": false,
		"EnableAutoLogin":           false,
		"Policy": gin.H{
			"IsAdministrator":                 false,
			"EnableContentDeletion":           false,
			"EnableRemoteControlOfOtherUsers": false,
			"EnableSharedDeviceControl":       false,
			"EnableRemoteAccess":              true,
			"EnableAllDevices":                true,
			"EnableAllChannels":               true,
			"EnableAllFolders":                true,
		},
	}
}
