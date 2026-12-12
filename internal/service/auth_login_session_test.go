package service

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// newAuthChainTestEnv 构建带会话校验的完整登录链路：AuthService 建会话并签发
// 绑定会话的刷新令牌，TokenService 刷新时校验会话。
func newAuthChainTestEnv(t *testing.T) (*Container, *AuthService, *AuthSessionService, *TokenService, *repository.Container) {
	t.Helper()
	db := newServiceTestDB(t, &model.User{}, &model.RefreshToken{}, &model.AuthSession{}, &model.Setting{})
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	repos := repository.New(db)
	cfg := &config.Config{}
	cfg.Secrets.JWTSecret = "test-secret"
	log := zap.NewNop()
	sessions := NewAuthSessionService(log, repos)
	tokens := NewTokenService(cfg, log, repos)
	tokens.SetSessionValidator(func(ctx context.Context, sessionID, userID string) error {
		_, err := sessions.Validate(ctx, sessionID, userID)
		return err
	})
	tokens.SetSessionActivity(func(ctx context.Context, sessionID, userID string) error {
		return sessions.Touch(ctx, sessionID)
	})
	auth := NewAuthService(cfg, log, repos, tokens, NewPermissionService(log, repos))
	auth.SetAuthSessionService(sessions)
	return &Container{Repo: repos, Log: log}, auth, sessions, tokens, repos
}

// seedLoginUser 建一个可登录账号；示例账号统一用占位域名。
func seedLoginUser(t *testing.T, repos *repository.Container, username, password string) *model.User {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	u := &model.User{
		Username:     username,
		PasswordHash: string(hash),
		Role:         "user",
		Tier:         "free",
		IsActive:     true,
	}
	if err := repos.User.Create(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

// waitRefreshTokenRow 等待刷新令牌落库：登录与轮换走 best-effort 写入，
// 行可能晚于响应出现。
func waitRefreshTokenRow(t *testing.T, repos *repository.Container, raw string) *model.RefreshToken {
	t.Helper()
	hash := repository.HashToken(raw)
	deadline := time.Now().Add(3 * time.Second)
	for {
		row, err := repos.RefreshToken.FindByHash(t.Context(), hash)
		if err != nil {
			t.Fatalf("find refresh token: %v", err)
		}
		if row != nil {
			return row
		}
		if time.Now().After(deadline) {
			t.Fatalf("refresh token row never appeared")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestLoginCreatesAuthSessionForRefreshToken ①：登录先建会话，签发出来的刷新
// 令牌必须挂在这次登录的会话上（历史实现这里为空，导致无法按会话登出）。
func TestLoginCreatesAuthSessionForRefreshToken(t *testing.T) {
	ctx := context.Background()
	_, auth, _, tokens, repos := newAuthChainTestEnv(t)
	user := seedLoginUser(t, repos, "user@example.com", "password")

	resp, err := auth.Login(ctx, "user@example.com", "password")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if resp.Tokens == nil || resp.Tokens.RefreshToken == "" {
		t.Fatal("login returned no refresh token")
	}

	var sessions []model.AuthSession
	if err := repos.DB.WithContext(ctx).Where("user_id = ?", user.ID).Find(&sessions).Error; err != nil {
		t.Fatalf("load auth sessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("auth_sessions rows = %d, want 1", len(sessions))
	}
	if sessions[0].Revoked {
		t.Fatal("fresh login session must not be revoked")
	}

	row := waitRefreshTokenRow(t, repos, resp.Tokens.RefreshToken)
	if row.AuthSessionID == "" {
		t.Fatal("refresh token auth_session_id must not be empty")
	}
	if row.AuthSessionID != sessions[0].ID {
		t.Fatalf("refresh token session = %q, want %q", row.AuthSessionID, sessions[0].ID)
	}

	claims, err := tokens.ValidateAccessToken(resp.Tokens.AccessToken)
	if err != nil {
		t.Fatalf("validate access token: %v", err)
	}
	if claims.Sid != sessions[0].ID {
		t.Fatalf("access token sid = %q, want %q", claims.Sid, sessions[0].ID)
	}
}

// TestEmbyTokenBoundToSession ③：Emby 登录不能只发一个无 sid 的长期 token；
// 会话被撤销后，Emby token 必须立即失效。
func TestEmbyTokenBoundToSession(t *testing.T) {
	ctx := context.Background()
	_, auth, sessions, tokens, repos := newAuthChainTestEnv(t)
	user := seedLoginUser(t, repos, "emby@example.com", "password")

	token, err := auth.IssueEmbyTokenWithSession(ctx, user, CreateAuthSessionInput{
		DeviceID:   "emby-device-1",
		DeviceName: "Living Room TV",
		ClientName: "Infuse",
	})
	if err != nil {
		t.Fatalf("issue emby token: %v", err)
	}
	claims, err := tokens.ValidateAccessToken(token)
	if err != nil {
		t.Fatalf("validate emby token: %v", err)
	}
	if claims.Sid == "" {
		t.Fatal("emby token missing sid")
	}
	if claims.ExpiresAt == nil {
		t.Fatal("emby token missing expiry")
	}
	if ttl := time.Until(claims.ExpiresAt.Time); ttl < EmbyTokenDuration-time.Hour {
		t.Fatalf("emby session token ttl %v shorter than expected ~%v", ttl, EmbyTokenDuration)
	}
	session, err := sessions.Validate(ctx, claims.Sid, user.ID)
	if err != nil || session == nil {
		t.Fatalf("session validate: %v", err)
	}
	if session.DeviceID != "emby-device-1" || session.ClientName != "Infuse" {
		t.Fatalf("session = %#v, want real device info", session)
	}
	if err := sessions.Revoke(ctx, claims.Sid); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := sessions.Validate(ctx, claims.Sid, user.ID); err == nil {
		t.Fatal("revoked emby session still validates")
	}
}

// TestLogoutSessionRevokesOnlyThatSession ②：按会话撤销时，该会话名下所有令牌
// 都变成 revoked，同账号另一次登录不受影响。
func TestLogoutSessionRevokesOnlyThatSession(t *testing.T) {
	ctx := context.Background()
	_, auth, _, _, repos := newAuthChainTestEnv(t)
	user := seedLoginUser(t, repos, "user@example.com", "password")

	first, err := auth.Login(ctx, "user@example.com", "password")
	if err != nil {
		t.Fatalf("first login: %v", err)
	}
	second, err := auth.Login(ctx, "user@example.com", "password")
	if err != nil {
		t.Fatalf("second login: %v", err)
	}
	firstRow := waitRefreshTokenRow(t, repos, first.Tokens.RefreshToken)
	secondRow := waitRefreshTokenRow(t, repos, second.Tokens.RefreshToken)
	if firstRow.AuthSessionID == secondRow.AuthSessionID {
		t.Fatal("each login must own a distinct auth session")
	}

	if err := auth.LogoutSession(ctx, user.ID, firstRow.AuthSessionID); err != nil {
		t.Fatalf("logout session: %v", err)
	}

	firstRow = waitRefreshTokenRow(t, repos, first.Tokens.RefreshToken)
	if !firstRow.Revoked {
		t.Fatal("refresh token of the logged-out session must be revoked")
	}
	secondRow = waitRefreshTokenRow(t, repos, second.Tokens.RefreshToken)
	if secondRow.Revoked {
		t.Fatal("other session's refresh token must stay active")
	}

	// 重复登出必须幂等，且不能因为会话已撤销而报错。
	if err := auth.LogoutSession(ctx, user.ID, firstRow.AuthSessionID); err != nil {
		t.Fatalf("repeated logout session: %v", err)
	}
	// 已撤销会话不能再换出新令牌。
	if _, err := auth.RefreshTokens(ctx, first.Tokens.RefreshToken); err == nil {
		t.Fatal("refresh after session logout must fail")
	}
	// 另一会话仍然可以刷新。
	if _, err := auth.RefreshTokens(ctx, second.Tokens.RefreshToken); err != nil {
		t.Fatalf("refresh on untouched session: %v", err)
	}
}

// TestRefreshKeepsLoginSessionID ③：轮换后的刷新令牌继续归属登录时创建的会话。
func TestRefreshKeepsLoginSessionID(t *testing.T) {
	ctx := context.Background()
	_, auth, _, tokens, repos := newAuthChainTestEnv(t)
	seedLoginUser(t, repos, "user@example.com", "password")

	resp, err := auth.Login(ctx, "user@example.com", "password")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	loginRow := waitRefreshTokenRow(t, repos, resp.Tokens.RefreshToken)

	rotated, err := auth.RefreshTokens(ctx, resp.Tokens.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	claims, err := tokens.ValidateAccessToken(rotated.AccessToken)
	if err != nil {
		t.Fatalf("validate rotated access token: %v", err)
	}
	if claims.Sid != loginRow.AuthSessionID {
		t.Fatalf("rotated access sid = %q, want %q", claims.Sid, loginRow.AuthSessionID)
	}
	rotatedRow := waitRefreshTokenRow(t, repos, rotated.RefreshToken)
	if rotatedRow.AuthSessionID != loginRow.AuthSessionID {
		t.Fatalf("rotated refresh session = %q, want %q", rotatedRow.AuthSessionID, loginRow.AuthSessionID)
	}
}

// TestBackfillRefreshTokenAuthSessionsIdempotent ④：历史无会话令牌回填后各自
// 拥有一个会话，时间字段沿用令牌自己的时间，已撤销令牌不会被复活；
// 第二次调用返回 0（幂等）。
func TestBackfillRefreshTokenAuthSessionsIdempotent(t *testing.T) {
	ctx := context.Background()
	container, _, _, _, repos := newAuthChainTestEnv(t)
	user := seedLoginUser(t, repos, "user@example.com", "password")

	created := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	activeToken := &model.RefreshToken{
		UserID:    user.ID,
		TokenHash: repository.HashToken("legacy-active"),
		ExpiresAt: created.Add(RefreshTokenDuration),
		CreatedAt: created,
	}
	revokedToken := &model.RefreshToken{
		UserID:    user.ID,
		TokenHash: repository.HashToken("legacy-revoked"),
		ExpiresAt: created.Add(RefreshTokenDuration),
		CreatedAt: created.Add(time.Minute),
		Revoked:   true,
	}
	for _, tok := range []*model.RefreshToken{activeToken, revokedToken} {
		if err := repos.RefreshToken.Create(ctx, tok); err != nil {
			t.Fatalf("seed legacy refresh token: %v", err)
		}
	}

	bound, err := container.BackfillRefreshTokenAuthSessions(ctx)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if bound != 2 {
		t.Fatalf("backfilled = %d, want 2", bound)
	}

	active := waitRefreshTokenRow(t, repos, "legacy-active")
	revoked := waitRefreshTokenRow(t, repos, "legacy-revoked")
	if active.AuthSessionID == "" || revoked.AuthSessionID == "" {
		t.Fatal("legacy tokens must be bound to a session")
	}
	if active.AuthSessionID == revoked.AuthSessionID {
		t.Fatal("each legacy token gets its own session row")
	}

	activeSession, err := repos.AuthSession.FindByID(ctx, active.AuthSessionID)
	if err != nil || activeSession == nil {
		t.Fatalf("load backfilled session: %v", err)
	}
	if activeSession.UserID != user.ID {
		t.Fatalf("session user = %q, want %q", activeSession.UserID, user.ID)
	}
	if activeSession.CreatedAt.Unix() != created.Unix() {
		t.Fatalf("session created_at = %s, want %s", activeSession.CreatedAt, created)
	}
	if activeSession.ExpiresAt.Unix() != active.ExpiresAt.Unix() {
		t.Fatalf("session expires_at = %s, want %s", activeSession.ExpiresAt, active.ExpiresAt)
	}
	if activeSession.Revoked {
		t.Fatal("session of an active token must not be revoked")
	}

	revokedSession, err := repos.AuthSession.FindByID(ctx, revoked.AuthSessionID)
	if err != nil || revokedSession == nil {
		t.Fatalf("load revoked backfilled session: %v", err)
	}
	if !revokedSession.Revoked {
		t.Fatal("session of a revoked token must stay revoked")
	}

	// 幂等：第二次返回 0，且不会重复建会话。
	again, err := container.BackfillRefreshTokenAuthSessions(ctx)
	if err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if again != 0 {
		t.Fatalf("second backfill = %d, want 0", again)
	}
	var sessionCount int64
	if err := repos.DB.WithContext(ctx).Model(&model.AuthSession{}).Where("user_id = ?", user.ID).Count(&sessionCount).Error; err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessionCount != 2 {
		t.Fatalf("auth session rows = %d, want 2", sessionCount)
	}
}
