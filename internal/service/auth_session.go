// Package service — 设备认证会话。
package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// 认证会话错误。middleware 与 handler 依据这些错误区分「重新登录」和
// 「临时基础设施故障」。
var (
	ErrAuthSessionRequired = errors.New("auth session required")
	ErrAuthSessionRevoked  = errors.New("auth session revoked")
	ErrAuthSessionExpired  = errors.New("auth session expired")
)

// AuthSessionService 管理设备会话的创建、校验和撤销。
type AuthSessionService struct {
	log  *zap.Logger
	repo *repository.Container
	now  func() time.Time
}

// NewAuthSessionService 创建会话服务。
func NewAuthSessionService(log *zap.Logger, repo *repository.Container) *AuthSessionService {
	return &AuthSessionService{log: log, repo: repo, now: time.Now}
}

// CreateAuthSessionInput 是创建会话所需的最小设备信息。
type CreateAuthSessionInput struct {
	UserID        string
	DeviceID      string
	DeviceName    string
	ClientName    string
	ClientVersion string
}

// Create 创建一次登录对应的认证会话。
//
// 设备 ID 由 App 安装随机生成，不接收 IMEI/MAC 等硬件标识；这里只做长度
// 与字符白名单校验，避免任意字符串进入索引和日志。
func (s *AuthSessionService) Create(ctx context.Context, in CreateAuthSessionInput) (*model.AuthSession, error) {
	userID := strings.TrimSpace(in.UserID)
	deviceID := strings.TrimSpace(in.DeviceID)
	if userID == "" || deviceID == "" {
		return nil, errors.New("user id and device id required")
	}
	if len(deviceID) > 128 || !validDeviceID(deviceID) {
		return nil, errors.New("invalid device id")
	}
	now := s.currentTime()
	session := &model.AuthSession{
		UserID:        userID,
		DeviceID:      deviceID,
		DeviceName:    truncateRunes(strings.TrimSpace(in.DeviceName), 128),
		ClientName:    truncateRunes(strings.TrimSpace(in.ClientName), 64),
		ClientVersion: truncateRunes(strings.TrimSpace(in.ClientVersion), 64),
		LastUsedAt:    now,
		ExpiresAt:     now.Add(RefreshTokenDuration),
	}
	if err := s.repo.AuthSession.Create(ctx, session); err != nil {
		return nil, err
	}
	return session, nil
}

// Validate 校验会话仍可用于给定用户。
//
// 未找到的会话按「已撤销」处理：App 收到 SESSION_REVOKED 后应重新登录，
// 而不是无限刷新。数据库错误保持原样返回，由上层映射成可重试的 503。
func (s *AuthSessionService) Validate(ctx context.Context, sessionID, userID string) (*model.AuthSession, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, ErrAuthSessionRequired
	}
	session, err := s.repo.AuthSession.FindByID(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if session == nil || session.UserID != userID {
		return nil, ErrAuthSessionRevoked
	}
	if session.Revoked {
		return nil, ErrAuthSessionRevoked
	}
	if session.IsExpiredAt(s.currentTime()) {
		return nil, ErrAuthSessionExpired
	}
	return session, nil
}

// authSessionExpiryRenewWindow 是临近过期时的强制续期窗口。
//
// 正常情况下每个自然日只写一次续期；如果会话已经逼近过期（例如历史数据
// 的 last_used_at 曾被更新、但 expires_at 没有同步延长），则不再等待下一天，
// 直接强制续期，避免活跃会话在窗口内过期。
const authSessionExpiryRenewWindow = 24 * time.Hour

// sameCalendarDay 判断两个时间是否落在同一个自然日（按 now 的时区）。
func sameCalendarDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// ValidateAndTouch 校验会话，并在请求构成有效活动时滑动续期。
//
// 续期规则：最近一次活动时间 + RefreshTokenDuration（30 天）。
// 只有会话仍然有效时才会续期；超过 30 天没有任何请求的会话会先返回
// ErrAuthSessionExpired，不会被活动续期复活。
func (s *AuthSessionService) ValidateAndTouch(ctx context.Context, sessionID, userID string) (*model.AuthSession, error) {
	session, err := s.Validate(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if err := s.touchSession(ctx, session); err != nil && s.log != nil {
		s.log.Debug("touch auth session failed", zap.String("session_id", session.ID), zap.Error(err))
	}
	return session, nil
}

// Touch 记录一次会话活动并滑动续期（幂等）。
//
// 供刷新令牌轮换成功后调用：刷新本身也是一次使用，不能因为只刷新不访问
// 其他接口而让会话在旧时间点过期。
func (s *AuthSessionService) Touch(ctx context.Context, sessionID string) error {
	if s == nil || sessionID == "" {
		return nil
	}
	session, err := s.repo.AuthSession.FindByID(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return err
	}
	if session == nil || session.Revoked || session.IsExpiredAt(s.currentTime()) {
		return nil
	}
	return s.touchSession(ctx, session)
}

func (s *AuthSessionService) touchSession(ctx context.Context, session *model.AuthSession) error {
	if s == nil || session == nil {
		return nil
	}
	now := s.currentTime()
	if !session.LastUsedAt.IsZero() {
		lastUsed := session.LastUsedAt.In(now.Location())
		// 同一个自然日已经更新过就不再写库；临近过期时例外，强制续期。
		if sameCalendarDay(lastUsed, now) && session.ExpiresAt.Sub(now) > authSessionExpiryRenewWindow {
			return nil
		}
	}
	expiresAt := now.Add(RefreshTokenDuration)
	if err := s.repo.AuthSession.TouchActivity(ctx, session.ID, now, expiresAt); err != nil {
		return err
	}
	session.LastUsedAt = now
	session.ExpiresAt = expiresAt
	return nil
}

// Revoke 撤销单个会话及其名下刷新令牌（幂等）。
func (s *AuthSessionService) Revoke(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	if err := s.repo.AuthSession.Revoke(ctx, sessionID, s.currentTime()); err != nil {
		return err
	}
	return s.repo.RefreshToken.RevokeByAuthSessionID(ctx, sessionID)
}

// RevokeByUser 撤销某用户的全部会话（幂等）。
func (s *AuthSessionService) RevokeByUser(ctx context.Context, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil
	}
	sessions, err := s.repo.AuthSession.ListActiveByUser(ctx, userID)
	if err != nil {
		return err
	}
	for i := range sessions {
		if err := s.Revoke(ctx, sessions[i].ID); err != nil {
			return err
		}
	}
	return nil
}

// RevokeByUserExcept 撤销某用户除 keepSessionID 以外的全部会话（幂等）。
//
// 用于凭据变更（改密 / 管理员重置密码）：其他设备上的登录必须立即失效，
// 正在执行改密的这次登录（keepSessionID）保留，用户不必被迫立刻重新登录。
// keepSessionID 为空表示全部撤销。
func (s *AuthSessionService) RevokeByUserExcept(ctx context.Context, userID, keepSessionID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil
	}
	keepSessionID = strings.TrimSpace(keepSessionID)
	sessions, err := s.repo.AuthSession.ListActiveByUser(ctx, userID)
	if err != nil {
		return err
	}
	for i := range sessions {
		if keepSessionID != "" && sessions[i].ID == keepSessionID {
			continue
		}
		if err := s.Revoke(ctx, sessions[i].ID); err != nil {
			return err
		}
	}
	return nil
}

// EnforceDeviceLimit 撤销同一用户、同一设备标识下最早创建的会话，只保留最新
// 的 limit 个（含刚创建的那个）。
//
// 网页登录共用一个 "web" 设备标识，因此「最大同时登录终端」仍按旧口径约束
// 这类登录；移动端和 Emby 客户端各自使用请求里的 device_id，互不影响。
// keepSessionID 用来保证刚创建的会话不会被时间戳精度问题误删。
func (s *AuthSessionService) EnforceDeviceLimit(ctx context.Context, userID, deviceID string, limit int, keepSessionID ...string) error {
	userID = strings.TrimSpace(userID)
	deviceID = strings.TrimSpace(deviceID)
	if userID == "" || deviceID == "" || limit < 1 {
		return nil
	}
	keep := ""
	if len(keepSessionID) > 0 {
		keep = strings.TrimSpace(keepSessionID[0])
	}
	sessions, err := s.repo.AuthSession.ListByDevice(ctx, userID, deviceID)
	if err != nil {
		return err
	}
	active := make([]model.AuthSession, 0, len(sessions))
	for i := range sessions {
		if sessions[i].IsValid() {
			active = append(active, sessions[i])
		}
	}
	if len(active) <= limit {
		return nil
	}
	sort.Slice(active, func(i, j int) bool {
		if !active[i].CreatedAt.Equal(active[j].CreatedAt) {
			return active[i].CreatedAt.After(active[j].CreatedAt)
		}
		if !active[i].LastUsedAt.Equal(active[j].LastUsedAt) {
			return active[i].LastUsedAt.After(active[j].LastUsedAt)
		}
		return active[i].ID > active[j].ID
	})
	// keep 明确指定「刚创建的这次会话」时，即使时间戳精度不足以区分先后，
	// 也绝不把它踢掉；否则登录响应会立刻带一个已撤销的 sid。
	remaining := len(active)
	for i := len(active) - 1; i >= 0 && remaining > limit; i-- {
		if keep != "" && active[i].ID == keep {
			continue
		}
		if err := s.Revoke(ctx, active[i].ID); err != nil {
			return err
		}
		remaining--
	}
	return nil
}

// RevokeDevice 撤销某用户某设备的全部会话（幂等）。
func (s *AuthSessionService) RevokeDevice(ctx context.Context, userID, deviceID string) error {
	userID = strings.TrimSpace(userID)
	deviceID = strings.TrimSpace(deviceID)
	if userID == "" || deviceID == "" {
		return nil
	}
	sessions, err := s.repo.AuthSession.ListByDevice(ctx, userID, deviceID)
	if err != nil {
		return err
	}
	for i := range sessions {
		if sessions[i].Revoked {
			continue
		}
		if err := s.Revoke(ctx, sessions[i].ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *AuthSessionService) currentTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now()
	}
	return s.now()
}

func validDeviceID(id string) bool {
	for _, r := range id {
		if r > unicode.MaxASCII || !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' || r == ':') {
			return false
		}
	}
	return true
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
