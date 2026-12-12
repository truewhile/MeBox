// Package service — authentication / user management.
package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/helper"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

type temporaryPasswordEntry struct {
	userID    string
	username  string
	expiresAt time.Time
}

// AuthService handles registration, login, and JWT issuance.
type AuthService struct {
	cfg           *config.Config
	log           *zap.Logger
	repo          *repository.Container
	tokenSvc      *TokenService
	permissionSvc *PermissionService
	sessionSvc    *AuthSessionService

	tempPassMu    sync.RWMutex
	tempPasswords map[string]temporaryPasswordEntry
}

// NewAuthService is the constructor.
func NewAuthService(cfg *config.Config, log *zap.Logger, repo *repository.Container, tokenSvc *TokenService, permissionSvc *PermissionService) *AuthService {
	return &AuthService{
		cfg:           cfg,
		log:           log,
		repo:          repo,
		tokenSvc:      tokenSvc,
		permissionSvc: permissionSvc,
		tempPasswords: make(map[string]temporaryPasswordEntry),
	}
}

// SetAuthSessionService 注入设备会话服务；旧登出路径会同时撤销全部会话。
func (s *AuthService) SetAuthSessionService(sessions *AuthSessionService) {
	s.sessionSvc = sessions
}

// LoginSessionDeviceID 是网页 / Emby 兼容层等「没有独立设备标识」的登录创建
// 认证会话时使用的设备标识。移动端登录使用 App 自己生成的 device_id。
const LoginSessionDeviceID = "web"

// sessionService 返回会话服务；构建器没有注入时按当前仓储临时构造一个。
// 会话服务无状态，临时构造与注入的实例行为一致。
func (s *AuthService) sessionService() *AuthSessionService {
	if s == nil {
		return nil
	}
	if s.sessionSvc != nil {
		return s.sessionSvc
	}
	if s.repo == nil {
		return nil
	}
	return NewAuthSessionService(s.log, s.repo)
}

// issueLoginTokens 先为这次登录创建认证会话，再把刷新令牌绑定到该会话。
//
// 次序很重要：令牌必须先有会话再签发，否则刷新令牌的 auth_session_id 为空，
// 「按设备 / 按会话批量登出」就无从下手（历史数据正是这个状态）。
// 会话创建失败不阻断登录——SQLite 写锁期间登录必须可用；此时退回没有会话
// 关联的令牌，与历史兼容路径一致，只记一条 warn。
func (s *AuthService) issueLoginTokens(ctx context.Context, u *model.User, bestEffort bool) (*TokenPair, error) {
	sessionID := ""
	sessions := s.sessionService()
	if sessions != nil {
		session, err := sessions.Create(ctx, CreateAuthSessionInput{
			UserID:     u.ID,
			DeviceID:   LoginSessionDeviceID,
			ClientName: "Web",
		})
		if err != nil {
			if s.log != nil {
				s.log.Warn("create login auth session failed; issuing token without session",
					zap.String("user_id", u.ID), zap.Error(err))
			}
		} else {
			sessionID = session.ID
			// 「最大同时登录终端」按设备标识裁剪；网页登录共用同一个标识，
			// 与历史口径一致（移动端每台设备各自独立，不受影响）。
			if err := sessions.EnforceDeviceLimit(ctx, u.ID, LoginSessionDeviceID, maxActiveLoginClients(ctx, s.repo), session.ID); err != nil && s.log != nil {
				s.log.Warn("enforce login session limit failed", zap.String("user_id", u.ID), zap.Error(err))
			}
		}
	}

	var (
		pair *TokenPair
		err  error
	)
	if bestEffort {
		pair, err = s.tokenSvc.IssuePairBestEffortForSession(ctx, u.ID, u.Role, u.Tier, sessionID)
	} else {
		pair, err = s.tokenSvc.IssuePairForSession(ctx, u.ID, u.Role, u.Tier, sessionID)
	}
	if err != nil && sessionID != "" && sessions != nil {
		// 令牌签发失败时回收会话，避免留下永远无法使用的会话记录。
		_ = sessions.Revoke(ctx, sessionID)
	}
	return pair, err
}

// IssueEmbyTokenWithSession 为 Emby/Jellyfin 客户端登录创建独立设备会话，
// 并签发带 sid 的长期 token。
//
// 与 AuthService.Login 的区别：不签发 refresh token（Emby 协议不用），会话
// 使用请求里的真实 DeviceId/Client，不再占用网页登录共用的 "web" 设备名额。
// 会话创建失败时返回错误，由调用方决定是否退回无 sid 的旧 token。
func (s *AuthService) IssueEmbyTokenWithSession(ctx context.Context, u *model.User, in CreateAuthSessionInput) (string, error) {
	if s == nil || u == nil {
		return "", errors.New("user required")
	}
	if s.tokenSvc == nil {
		return "", errors.New("token service unavailable")
	}
	sessions := s.sessionService()
	if sessions == nil {
		// 没有会话仓储时保留旧行为，至少让客户端能登录。
		return s.IssueEmbyToken(u)
	}
	in.UserID = u.ID
	in.DeviceID = strings.TrimSpace(in.DeviceID)
	if len(in.DeviceID) > 128 || !validDeviceID(in.DeviceID) {
		in.DeviceID = "emby"
	}
	if strings.TrimSpace(in.ClientName) == "" {
		in.ClientName = "Emby"
	}
	session, err := sessions.Create(ctx, in)
	if err != nil {
		return "", err
	}
	if err := sessions.EnforceDeviceLimit(ctx, u.ID, in.DeviceID, maxActiveLoginClients(ctx, s.repo), session.ID); err != nil && s.log != nil {
		s.log.Warn("enforce emby session limit failed", zap.String("user_id", u.ID), zap.Error(err))
	}
	token, err := s.tokenSvc.IssueEmbyTokenForSession(u.ID, u.Role, u.Tier, session.ID)
	if err != nil {
		_ = sessions.Revoke(ctx, session.ID)
		return "", err
	}
	return token, nil
}

// Common service-level errors.
var (
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrUsernameTaken      = errors.New("username already taken")
	ErrUserInactive       = errors.New("user account is inactive")
	ErrUserLimitReached   = errors.New("user limit reached")
	ErrUserExpired        = errors.New("user account has expired")
)

// MaxUsers is kept for tests that seed up to the default cap.
const MaxUsers = DefaultMaxUsers

// SeedAdmin makes sure at least one admin user exists. It mirrors the
// legacy default behaviour: if no admin row is found we create
// `admin / admin123` (overridable through ADMIN_INITIAL_PASSWORD) and warn.
func (s *AuthService) SeedAdmin(ctx context.Context) error {
	n, err := s.repo.User.CountAdmins(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	pwd := os.Getenv("ADMIN_INITIAL_PASSWORD")
	if pwd == "" {
		pwd = "admin123"
	}
	hash, err := hashPassword(pwd)
	if err != nil {
		return err
	}
	user := &model.User{
		Username:           "admin",
		PasswordHash:       hash,
		Role:               "admin",
		Tier:               "plus",
		HideAdult:          true,
		ForcePasswordReset: pwd == "admin123",
	}
	if err := s.repo.User.Create(ctx, user); err != nil {
		return err
	}
	// 确保管理员有权限记录
	_, _ = s.permissionSvc.EnsureForUser(ctx, user.ID)
	s.log.Warn("default admin created — change the password after first login",
		zap.String("username", "admin"),
		zap.String("password_source", "ADMIN_INITIAL_PASSWORD or admin123"),
	)
	return nil
}

// Register creates a new user. The first registered user is auto-promoted to
// admin to support fresh installs that did not run SeedAdmin.
func (s *AuthService) Register(ctx context.Context, username, password string) (*model.User, *TokenPair, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return nil, nil, fmt.Errorf("username and password required")
	}
	if existing, err := s.repo.User.FindByUsername(ctx, username); err != nil {
		return nil, nil, err
	} else if existing != nil {
		return nil, nil, ErrUsernameTaken
	}
	if err := s.repo.User.ReleaseDeletedUsername(ctx, username); err != nil {
		return nil, nil, err
	}
	limit, err := LoadMaxUsers(ctx, s.repo)
	if err != nil {
		return nil, nil, err
	}
	if n, err := s.repo.User.Count(ctx); err != nil {
		return nil, nil, err
	} else if n >= int64(limit) {
		return nil, nil, ErrUserLimitReached
	}
	hash, err := hashPassword(password)
	if err != nil {
		return nil, nil, err
	}
	role := "user"
	if n, err := s.repo.User.CountAdmins(ctx); err == nil && n == 0 {
		role = "admin"
	}
	u := &model.User{
		Username:     username,
		PasswordHash: hash,
		Role:         role,
		Tier:         "free",
		HideAdult:    true,
	}
	if err := s.repo.User.Create(ctx, u); err != nil {
		return nil, nil, err
	}
	// 自动为新用户创建默认权限
	_, _ = s.permissionSvc.EnsureForUser(ctx, u.ID)
	// 签发令牌对（先建会话，刷新令牌归属这次注册登录）
	tokens, err := s.issueLoginTokens(ctx, u, false)
	if err != nil {
		return u, nil, nil // 用户已创建，令牌签发失败不影响注册成功
	}
	return u, tokens, nil
}

// LoginResponse 登录响应结构。
type LoginResponse struct {
	User   *model.User `json:"user"`
	Tokens *TokenPair  `json:"tokens"`
}

// Login validates credentials and returns the user + a fresh JWT token pair.
func (s *AuthService) Login(ctx context.Context, username, password string) (*LoginResponse, error) {
	u, err := s.Authenticate(ctx, username, password)
	if err != nil {
		return nil, err
	}
	// 签发令牌对：先建认证会话，刷新令牌绑定到这次登录
	tokens, err := s.issueLoginTokens(ctx, u, true)
	if err != nil {
		return nil, err
	}
	s.touchLoginBestEffort(u.ID)
	return &LoginResponse{User: u, Tokens: tokens}, nil
}

// Authenticate 只校验账号与密码，不签发任何令牌。
// 移动端 v1 登录需要先确认账号有效，再创建设备会话并签发带 sid 的令牌；
// 分离这一步可以避免先签发一对无会话的令牌再作废。
func (s *AuthService) Authenticate(ctx context.Context, username, password string) (*model.User, error) {
	u, err := s.repo.User.FindByUsername(ctx, username)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrInvalidCredentials
	}
	// 检查用户是否激活
	if !u.IsActive {
		return nil, ErrUserInactive
	}
	// 账号到期则停用登录，直到管理员或兑换码续期。
	if u.ExpiredAt != nil && time.Now().After(*u.ExpiredAt) {
		return nil, ErrUserExpired
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
		return nil, ErrInvalidCredentials
	}
	return u, nil
}

func (s *AuthService) touchLoginBestEffort(userID string) {
	if s == nil || s.repo == nil || s.repo.User == nil || strings.TrimSpace(userID) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		helper.Run(s.log, "auth.touchLogin", func() {
			if err := s.repo.User.TouchLogin(ctx, userID); err != nil && s.log != nil {
				s.log.Debug("touch login delayed", zap.String("user_id", userID), zap.Error(err))
			}
		})
	}()
}

// ChangePassword updates the user password if the old one matches.
//
// 改密成功后，该用户其他登录会话与名下刷新令牌全部撤销（keepSessionID 保留，
// 通常是正在执行改密的这次登录）。密码变了，用旧密码换来的令牌就不该继续
// 有效。
func (s *AuthService) ChangePassword(ctx context.Context, userID, keepSessionID, oldPwd, newPwd string) error {
	if strings.TrimSpace(newPwd) == "" || len(newPwd) < 6 {
		return errors.New("new password must be at least 6 characters")
	}
	u, err := s.repo.User.FindByID(ctx, userID)
	if err != nil {
		return err
	}
	if u == nil {
		return ErrInvalidCredentials
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(oldPwd)); err != nil {
		return ErrInvalidCredentials
	}
	hash, err := hashPassword(newPwd)
	if err != nil {
		return err
	}
	if err := s.repo.User.UpdatePassword(ctx, userID, hash); err != nil {
		return err
	}
	return s.revokeSessionsExcept(ctx, userID, keepSessionID)
}

// ResetPassword lets an administrator set a new password without knowing the
// user's old password.
func (s *AuthService) ResetPassword(ctx context.Context, userID, newPwd string) error {
	if strings.TrimSpace(userID) == "" {
		return errors.New("missing user id")
	}
	if strings.TrimSpace(newPwd) == "" || len(newPwd) < 6 {
		return errors.New("new password must be at least 6 characters")
	}
	u, err := s.repo.User.FindByID(ctx, userID)
	if err != nil {
		return err
	}
	if u == nil {
		return errors.New("user not found")
	}
	hash, err := hashPassword(newPwd)
	if err != nil {
		return err
	}
	if err := s.repo.User.UpdatePassword(ctx, userID, hash); err != nil {
		return err
	}
	// 管理员重置密码等于吊销该用户的登录凭证：全部会话与刷新令牌作废。
	return s.revokeSessionsExcept(ctx, userID, "")
}

// revokeSessionsExcept 撤销该用户除 keepSessionID 以外的全部认证会话；
// 会话撤销时其名下的刷新令牌一并作废（见 AuthSessionService.Revoke）。
// keepSessionID 为空表示全部撤销。
func (s *AuthService) revokeSessionsExcept(ctx context.Context, userID, keepSessionID string) error {
	sessions := s.sessionService()
	if sessions == nil {
		return nil
	}
	return sessions.RevokeByUserExcept(ctx, userID, keepSessionID)
}

// VerifyPassword checks a user's current password without mutating account
// state. It is used for sensitive self-service actions such as hiding adult
// libraries or deleting play profiles.
func (s *AuthService) VerifyPassword(ctx context.Context, userID, password string) error {
	u, err := s.repo.User.FindByID(ctx, userID)
	if err != nil {
		return err
	}
	if u == nil || strings.TrimSpace(password) == "" {
		return ErrInvalidCredentials
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
		return ErrInvalidCredentials
	}
	return nil
}

func hashPassword(p string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

const temporaryPasswordTTL = 5 * time.Minute

// CreateTemporaryPassword 为指定用户生成一个 6 位数字的临时登录密码（有效期 5 分钟），
// 供 Emby 电视端/客户端进行无键盘或快速输入登录。
func (s *AuthService) CreateTemporaryPassword(ctx context.Context, userID string) (string, int, error) {
	if s == nil || s.repo == nil {
		return "", 0, errors.New("auth service unavailable")
	}
	user, err := s.repo.User.FindByID(ctx, userID)
	if err != nil || user == nil {
		return "", 0, ErrInvalidCredentials
	}
	if !user.IsActive {
		return "", 0, ErrUserInactive
	}
	if user.ExpiredAt != nil && time.Now().After(*user.ExpiredAt) {
		return "", 0, ErrUserExpired
	}

	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return "", 0, err
	}
	code := fmt.Sprintf("%06d", n.Int64()+100000)

	s.tempPassMu.Lock()
	defer s.tempPassMu.Unlock()
	now := time.Now()
	for k, v := range s.tempPasswords {
		if now.After(v.expiresAt) {
			delete(s.tempPasswords, k)
		}
	}
	s.tempPasswords[code] = temporaryPasswordEntry{
		userID:    user.ID,
		username:  user.Username,
		expiresAt: now.Add(temporaryPasswordTTL),
	}

	return code, int(temporaryPasswordTTL.Seconds()), nil
}

// VerifyAndConsumeTemporaryPassword 校验并消费临时登录密码（阅后即焚）。
func (s *AuthService) VerifyAndConsumeTemporaryPassword(ctx context.Context, username, code string) (*model.User, bool) {
	if s == nil || s.repo == nil {
		return nil, false
	}
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return nil, false
	}
	s.tempPassMu.Lock()
	entry, ok := s.tempPasswords[code]
	if ok {
		delete(s.tempPasswords, code)
	}
	s.tempPassMu.Unlock()

	if !ok || time.Now().After(entry.expiresAt) {
		return nil, false
	}

	if strings.TrimSpace(username) != "" && !strings.EqualFold(strings.TrimSpace(username), entry.username) {
		return nil, false
	}

	user, err := s.repo.User.FindByID(ctx, entry.userID)
	if err != nil || user == nil || !user.IsActive {
		return nil, false
	}
	if user.ExpiredAt != nil && time.Now().After(*user.ExpiredAt) {
		return nil, false
	}
	return user, true
}

// LoginWithTemporaryPassword 尝试使用 6 位数字临时登录密码 (OTP) 进行登录。
func (s *AuthService) LoginWithTemporaryPassword(ctx context.Context, username, code string) (*LoginResponse, error) {
	user, ok := s.VerifyAndConsumeTemporaryPassword(ctx, username, code)
	if !ok || user == nil {
		return nil, ErrInvalidCredentials
	}
	if s.tokenSvc == nil {
		return nil, errors.New("token service unavailable")
	}
	tokens, err := s.issueLoginTokens(ctx, user, false)
	if err != nil {
		return nil, err
	}
	return &LoginResponse{
		User:   user,
		Tokens: tokens,
	}, nil
}
