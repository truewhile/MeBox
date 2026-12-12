// Package service — authentication token issuance helpers.
package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/truewhile/MeBox/internal/model"
)

// IssueToken signs a JWT for the given user (60min validity, includes tier).
func (s *AuthService) IssueToken(u *model.User) (string, error) {
	claims := Claims{
		UserID: u.ID,
		Role:   u.Role,
		Tier:   u.Tier,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(60 * time.Minute)),
			Issuer:    "mebox",
			Subject:   u.ID,
		},
	}
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return t.SignedString([]byte(s.cfg.Secrets.JWTSecret))
}

const (
	ExternalPlaybackTokenPurpose         = "external_play"
	ExternalPlaybackTokenMinDuration     = 15 * time.Minute
	ExternalPlaybackTokenGraceDuration   = 30 * time.Minute
	ExternalPlaybackTokenUnknownDuration = 6 * time.Hour
	ExternalPlaybackTokenMaxDuration     = 24 * time.Hour
)

func ExternalPlaybackTokenDurationForMedia(durationSec int) time.Duration {
	if durationSec <= 0 {
		return ExternalPlaybackTokenUnknownDuration
	}
	duration := time.Duration(durationSec)*time.Second + ExternalPlaybackTokenGraceDuration
	if duration < ExternalPlaybackTokenMinDuration {
		return ExternalPlaybackTokenMinDuration
	}
	if duration > ExternalPlaybackTokenMaxDuration {
		return ExternalPlaybackTokenMaxDuration
	}
	return duration
}

// IssueExternalPlaybackToken signs a short-lived, media-scoped JWT for URLs
// that are handed to third-party players. It must not be accepted as a
// reusable account/session token for arbitrary media playback.
func (s *AuthService) IssueExternalPlaybackToken(u *model.User, mediaID string, durationSec int) (string, error) {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return "", errors.New("media id required")
	}
	claims := Claims{
		UserID:  u.ID,
		Role:    u.Role,
		Tier:    u.Tier,
		Purpose: ExternalPlaybackTokenPurpose,
		MediaID: mediaID,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(ExternalPlaybackTokenDurationForMedia(durationSec))),
			Issuer:    "mebox",
			Subject:   u.ID,
		},
	}
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return t.SignedString([]byte(s.cfg.Secrets.JWTSecret))
}

// EmbyTokenDuration 是绑定设备会话的 Emby/Jellyfin 访问令牌有效期。
//
// Emby 协议没有 refresh token 机制——客户端登录一次后把 AccessToken
// 长期保存并反复使用，直到用户主动登出。若给它们签发 60 分钟的普通
// access token，客户端每小时就会掉登录；30 天固定有效期也会让持续使用
// 的客户端每月重新登录一次。
//
// 因此这里签发足够长的 JWT，让「持续使用」不受固定天数限制；真正的
// 空闲过期由 auth_sessions 的 30 天滑动会话控制：连续有请求就续期，
// 30 天没有任何请求才会失效。
const EmbyTokenDuration = 10 * 365 * 24 * time.Hour

// EmbyFallbackTokenDuration 是会话仓储不可用时签发的无 sid 兜底令牌。
// 这种令牌没有会话可以撤销，也不参与滑动过期，因此保持较短有效期。
const EmbyFallbackTokenDuration = 30 * 24 * time.Hour

// IssueEmbyToken 为第三方客户端（Emby/Jellyfin 兼容层）签发一个兜底
// JWT。它不带 sid，只用于会话仓储不可用或生成播放重定向地址的场景；
// 正常登录应使用 IssueEmbyTokenWithSession 签发绑定会话的令牌。
func (s *AuthService) IssueEmbyToken(u *model.User) (string, error) {
	claims := Claims{
		UserID: u.ID,
		Role:   u.Role,
		Tier:   u.Tier,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(EmbyFallbackTokenDuration)),
			Issuer:    "mebox",
			Subject:   u.ID,
		},
	}
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return t.SignedString([]byte(s.cfg.Secrets.JWTSecret))
}

// RefreshTokens 使用刷新令牌获取新的令牌对。
func (s *AuthService) RefreshTokens(ctx context.Context, refreshToken string) (*TokenPair, error) {
	return s.tokenSvc.Refresh(ctx, refreshToken)
}

// Logout 撤销用户的所有刷新令牌与认证会话。
func (s *AuthService) Logout(ctx context.Context, userID string) error {
	if err := s.tokenSvc.RevokeAll(ctx, userID); err != nil {
		return err
	}
	if s.sessionSvc != nil {
		return s.sessionSvc.RevokeByUser(ctx, userID)
	}
	return nil
}

// LogoutSession 撤销一次登录会话及其名下全部刷新令牌，同账号的其他设备 /
// 其他标签页不受影响。
//
// sessionID 来自访问令牌的 sid；校验会话属于该用户后才撤销，避免拿别人的
// 会话 ID 登出他人。会话不存在 / 已撤销 / 已过期时按幂等成功处理（重复
// 登出不该报错）。
func (s *AuthService) LogoutSession(ctx context.Context, userID, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	sessions := s.sessionService()
	if sessions == nil {
		// 没有会话服务可用时退回「撤销该用户全部令牌」的旧行为，绝不放行。
		return s.Logout(ctx, userID)
	}
	if _, err := sessions.Validate(ctx, sessionID, strings.TrimSpace(userID)); err != nil {
		switch {
		case errors.Is(err, ErrAuthSessionRequired),
			errors.Is(err, ErrAuthSessionRevoked),
			errors.Is(err, ErrAuthSessionExpired):
			return nil
		default:
			return err
		}
	}
	if err := sessions.Revoke(ctx, sessionID); err != nil {
		return err
	}
	// 内存复用表按会话清理：否则登出后宽限期内旧刷新令牌仍能换回一对令牌。
	if s.tokenSvc != nil {
		s.tokenSvc.forgetRotationsForSession(sessionID)
	}
	return nil
}
