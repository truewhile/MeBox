package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

func newAuthSessionTestEnv(t *testing.T) (*AuthSessionService, *TokenService, *repository.Container) {
	t.Helper()
	db := newServiceTestDB(t, &model.AuthSession{}, &model.RefreshToken{}, &model.User{}, &model.Setting{})
	repos := repository.New(db)
	sessions := NewAuthSessionService(zap.NewNop(), repos)
	cfg := &config.Config{}
	cfg.Secrets.JWTSecret = "test-secret"
	tokens := NewTokenService(cfg, zap.NewNop(), repos)
	tokens.SetSessionValidator(func(ctx context.Context, sessionID, userID string) error {
		_, err := sessions.Validate(ctx, sessionID, userID)
		return err
	})
	tokens.SetSessionActivity(func(ctx context.Context, sessionID, userID string) error {
		return sessions.Touch(ctx, sessionID)
	})
	return sessions, tokens, repos
}

func seedSessionUser(t *testing.T, repos *repository.Container) *model.User {
	t.Helper()
	u := &model.User{Username: "mobile", PasswordHash: "x", Role: "user", Tier: "free", IsActive: true}
	if err := repos.User.Create(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestAuthSessionLifecycle(t *testing.T) {
	sessions, tokens, repos := newAuthSessionTestEnv(t)
	ctx := context.Background()
	user := seedSessionUser(t, repos)

	session, err := sessions.Create(ctx, CreateAuthSessionInput{
		UserID:     user.ID,
		DeviceID:   "device-abc",
		DeviceName: "Pixel",
		ClientName: "MeBox Android",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if session.ID == "" || session.ExpiresAt.IsZero() {
		t.Fatal("session missing id or expiry")
	}
	if _, err := sessions.Validate(ctx, session.ID, user.ID); err != nil {
		t.Fatalf("validate active session: %v", err)
	}
	if _, err := sessions.Validate(ctx, session.ID, "other-user"); !errors.Is(err, ErrAuthSessionRevoked) {
		t.Fatalf("cross-user validate err = %v, want ErrAuthSessionRevoked", err)
	}

	pair, err := tokens.IssuePairForSession(ctx, user.ID, user.Role, user.Tier, session.ID)
	if err != nil {
		t.Fatalf("issue pair: %v", err)
	}
	claims, err := tokens.ValidateAccessToken(pair.AccessToken)
	if err != nil {
		t.Fatalf("validate access token: %v", err)
	}
	if claims.Sid != session.ID {
		t.Fatalf("access token sid = %q, want %q", claims.Sid, session.ID)
	}
	rt, err := repos.RefreshToken.FindByHash(ctx, repository.HashToken(pair.RefreshToken))
	if err != nil || rt == nil {
		t.Fatalf("refresh token row = %v, err = %v", rt, err)
	}
	if rt.AuthSessionID != session.ID {
		t.Fatalf("refresh token session = %q, want %q", rt.AuthSessionID, session.ID)
	}

	if err := sessions.Revoke(ctx, session.ID); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	if _, err := sessions.Validate(ctx, session.ID, user.ID); !errors.Is(err, ErrAuthSessionRevoked) {
		t.Fatalf("validate revoked err = %v, want ErrAuthSessionRevoked", err)
	}
	rt, err = repos.RefreshToken.FindByHash(ctx, repository.HashToken(pair.RefreshToken))
	if err != nil || rt == nil {
		t.Fatalf("reload refresh token: %v", err)
	}
	if !rt.Revoked {
		t.Fatal("refresh token should be revoked with the session")
	}

	// 幂等：重复撤销不报错。
	if err := sessions.Revoke(ctx, session.ID); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
}

func TestRefreshRejectsRevokedSession(t *testing.T) {
	sessions, tokens, repos := newAuthSessionTestEnv(t)
	ctx := context.Background()
	user := seedSessionUser(t, repos)

	session, err := sessions.Create(ctx, CreateAuthSessionInput{UserID: user.ID, DeviceID: "device-1"})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tokens.IssuePairForSession(ctx, user.ID, user.Role, user.Tier, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.Revoke(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tokens.Refresh(ctx, pair.RefreshToken); !errors.Is(err, ErrAuthSessionRevoked) {
		t.Fatalf("refresh revoked session err = %v, want ErrAuthSessionRevoked", err)
	}
}

func TestRefreshKeepsSessionAssociation(t *testing.T) {
	sessions, tokens, repos := newAuthSessionTestEnv(t)
	ctx := context.Background()
	user := seedSessionUser(t, repos)

	session, err := sessions.Create(ctx, CreateAuthSessionInput{UserID: user.ID, DeviceID: "device-2"})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tokens.IssuePairForSession(ctx, user.ID, user.Role, user.Tier, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := tokens.Refresh(ctx, pair.RefreshToken)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	claims, err := tokens.ValidateAccessToken(rotated.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Sid != session.ID {
		t.Fatalf("rotated access sid = %q, want %q", claims.Sid, session.ID)
	}
	// 刷新路径使用 best-effort 落库；轮换结果可能稍后才写入。
	var rt *model.RefreshToken
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rt, err = repos.RefreshToken.FindByHash(ctx, repository.HashToken(rotated.RefreshToken))
		if err == nil && rt != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || rt == nil {
		t.Fatalf("rotated refresh row: %v err=%v", rt, err)
	}
	if rt.AuthSessionID != session.ID {
		t.Fatalf("rotated refresh session = %q, want %q", rt.AuthSessionID, session.ID)
	}
}

// TestMobileDeviceSessionsDoNotTrimEachOther 覆盖同一账号多设备登录：
// 每台设备有独立认证会话与刷新令牌，新设备登录或任一设备刷新都不应撤销
// 其他设备的刷新令牌。历史实现把「最大同时登录终端」直接作用在刷新令牌
// 上，第 N+1 台设备登录会把最早那台设备的刷新令牌标记为已撤销，那台设备
// 下一次刷新就会收到 SESSION_REVOKED，被强制退回登录页。
func TestMobileDeviceSessionsDoNotTrimEachOther(t *testing.T) {
	sessions, tokens, repos := newAuthSessionTestEnv(t)
	ctx := context.Background()
	user := seedSessionUser(t, repos)

	// 默认上限是 3，这里故意登录 4 台设备。
	const devices = 4
	pairs := make([]*TokenPair, 0, devices)
	for i := 0; i < devices; i++ {
		session, err := sessions.Create(ctx, CreateAuthSessionInput{
			UserID:     user.ID,
			DeviceID:   fmt.Sprintf("device-%02d", i),
			DeviceName: fmt.Sprintf("Phone %d", i+1),
		})
		if err != nil {
			t.Fatalf("create session %d: %v", i+1, err)
		}
		pair, err := tokens.IssuePairForSession(ctx, user.ID, user.Role, user.Tier, session.ID)
		if err != nil {
			t.Fatalf("issue pair %d: %v", i+1, err)
		}
		pairs = append(pairs, pair)
	}

	for i, pair := range pairs {
		row, err := repos.RefreshToken.FindByHash(ctx, repository.HashToken(pair.RefreshToken))
		if err != nil {
			t.Fatalf("load device %d token: %v", i+1, err)
		}
		if row == nil {
			t.Fatalf("device %d refresh token missing", i+1)
		}
		if row.Revoked {
			t.Fatalf("device %d refresh token was revoked by another device", i+1)
		}
		if _, err := tokens.Refresh(ctx, pair.RefreshToken); err != nil {
			t.Fatalf("device %d refresh failed: %v", i+1, err)
		}
	}
}

func TestServerIdentityPersistsAcrossInstances(t *testing.T) {
	db := newServiceTestDB(t, &model.Setting{})
	repos := repository.New(db)
	ctx := context.Background()

	first := NewServerIdentityService(repos, "MeBox-v1.2.3")
	id1, err := first.ServerID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id1 == "" {
		t.Fatal("empty server id")
	}

	// 独立服务实例（模拟重启）读到同一个持久身份。
	second := NewServerIdentityService(repos, "MeBox-v1.2.3")
	id2, err := second.ServerID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id2 != id1 {
		t.Fatalf("server id changed across instances: %q != %q", id2, id1)
	}

	info, err := second.Info(ctx, ServerCapabilities{DeviceSessions: true})
	if err != nil {
		t.Fatal(err)
	}
	if info.ServerID != id1 || info.ServerVersion != "MeBox-v1.2.3" || info.APIVersion != "v1" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if !info.Capabilities.DeviceSessions || info.Capabilities.PlaybackSessions {
		t.Fatalf("unexpected capabilities: %+v", info.Capabilities)
	}
}

func TestAuthSessionExpiry(t *testing.T) {
	sessions, _, repos := newAuthSessionTestEnv(t)
	user := seedSessionUser(t, repos)
	sessions.now = func() time.Time { return time.Now().Add(-40 * 24 * time.Hour) }
	session, err := sessions.Create(context.Background(), CreateAuthSessionInput{UserID: user.ID, DeviceID: "device-old"})
	if err != nil {
		t.Fatal(err)
	}
	sessions.now = time.Now
	if _, err := sessions.Validate(context.Background(), session.ID, user.ID); !errors.Is(err, ErrAuthSessionExpired) {
		t.Fatalf("expired validate err = %v, want ErrAuthSessionExpired", err)
	}
}

// TestAuthSessionSlidingExpiry 覆盖「持续使用就续期」：活动请求把会话
// 过期时间滑动到最近一次活动 + 30 天；超过 30 天没有活动则按空闲过期。
func TestAuthSessionSlidingExpiry(t *testing.T) {
	sessions, _, repos := newAuthSessionTestEnv(t)
	ctx := context.Background()
	user := seedSessionUser(t, repos)

	base := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	sessions.now = func() time.Time { return base }
	session, err := sessions.Create(ctx, CreateAuthSessionInput{
		UserID:   user.ID,
		DeviceID: "device-sliding",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if want := base.Add(RefreshTokenDuration); !session.ExpiresAt.Equal(want) {
		t.Fatalf("initial expires_at = %s, want %s", session.ExpiresAt, want)
	}

	// 第 10 天有活动：过期时间滑动到第 40 天。
	activeAt := base.Add(10 * 24 * time.Hour)
	sessions.now = func() time.Time { return activeAt }
	touched, err := sessions.ValidateAndTouch(ctx, session.ID, user.ID)
	if err != nil {
		t.Fatalf("validate and touch: %v", err)
	}
	if want := activeAt.Add(RefreshTokenDuration); !touched.ExpiresAt.Equal(want) {
		t.Fatalf("expires_at after touch = %s, want %s", touched.ExpiresAt, want)
	}
	stored, err := repos.AuthSession.FindByID(ctx, session.ID)
	if err != nil || stored == nil {
		t.Fatalf("load touched session: %v", err)
	}
	if stored.ExpiresAt.Unix() != touched.ExpiresAt.Unix() {
		t.Fatalf("stored expires_at = %s, want %s", stored.ExpiresAt, touched.ExpiresAt)
	}

	// 再第 29 天有活动：继续滑动到第 69 天。
	later := activeAt.Add(29 * 24 * time.Hour)
	sessions.now = func() time.Time { return later }
	touched, err = sessions.ValidateAndTouch(ctx, session.ID, user.ID)
	if err != nil {
		t.Fatalf("second validate and touch: %v", err)
	}
	if want := later.Add(RefreshTokenDuration); !touched.ExpiresAt.Equal(want) {
		t.Fatalf("expires_at after second touch = %s, want %s", touched.ExpiresAt, want)
	}

	// 从最后一次活动起空闲超过 30 天：会话过期，活动请求不能把它复活。
	sessions.now = func() time.Time { return later.Add(RefreshTokenDuration + time.Second) }
	if _, err := sessions.ValidateAndTouch(ctx, session.ID, user.ID); !errors.Is(err, ErrAuthSessionExpired) {
		t.Fatalf("idle validate err = %v, want ErrAuthSessionExpired", err)
	}
}

// TestRefreshExtendsAuthSessionExpiry 覆盖「只刷新、不访问其他接口」也算活动：
// 刷新令牌轮换成功后，会话过期时间同样滑动 30 天。
func TestRefreshExtendsAuthSessionExpiry(t *testing.T) {
	sessions, tokens, repos := newAuthSessionTestEnv(t)
	ctx := context.Background()
	user := seedSessionUser(t, repos)

	base := time.Now().Add(-10 * 24 * time.Hour)
	sessions.now = func() time.Time { return base }
	session, err := sessions.Create(ctx, CreateAuthSessionInput{UserID: user.ID, DeviceID: "device-refresh-slide"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	pair, err := tokens.IssuePairForSession(ctx, user.ID, user.Role, user.Tier, session.ID)
	if err != nil {
		t.Fatalf("issue pair: %v", err)
	}

	refreshAt := base.Add(10 * 24 * time.Hour)
	sessions.now = func() time.Time { return refreshAt }
	if _, err := tokens.Refresh(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	stored, err := repos.AuthSession.FindByID(ctx, session.ID)
	if err != nil || stored == nil {
		t.Fatalf("load session after refresh: %v", err)
	}
	if want := refreshAt.Add(RefreshTokenDuration); stored.ExpiresAt.Unix() != want.Unix() {
		t.Fatalf("session expires_at after refresh = %s, want %s", stored.ExpiresAt, want)
	}
}

// TestAuthSessionRenewsOncePerCalendarDay 覆盖续期写库频率：同一自然日
// 已经更新过就不再写库，跨自然日后的首次活动才再次续期。
func TestAuthSessionRenewsOncePerCalendarDay(t *testing.T) {
	sessions, _, repos := newAuthSessionTestEnv(t)
	ctx := context.Background()
	user := seedSessionUser(t, repos)

	base := time.Date(2025, 1, 2, 10, 0, 0, 0, time.Local)
	sessions.now = func() time.Time { return base }
	session, err := sessions.Create(ctx, CreateAuthSessionInput{UserID: user.ID, DeviceID: "device-daily"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	initialExpiry := session.ExpiresAt
	initialLastUsed := session.LastUsedAt

	// 当天稍后再次活动：不写库，过期时间保持不变。
	sessions.now = func() time.Time { return base.Add(2 * time.Hour) }
	if _, err := sessions.ValidateAndTouch(ctx, session.ID, user.ID); err != nil {
		t.Fatalf("same-day validate and touch: %v", err)
	}
	stored, err := repos.AuthSession.FindByID(ctx, session.ID)
	if err != nil || stored == nil {
		t.Fatalf("load same-day session: %v", err)
	}
	if stored.ExpiresAt.Unix() != initialExpiry.Unix() || stored.LastUsedAt.Unix() != initialLastUsed.Unix() {
		t.Fatalf("same-day activity should not renew: last_used=%s expires=%s", stored.LastUsedAt, stored.ExpiresAt)
	}

	// 跨到第二天：首次活动续期。
	nextDay := base.Add(26 * time.Hour)
	sessions.now = func() time.Time { return nextDay }
	if _, err := sessions.ValidateAndTouch(ctx, session.ID, user.ID); err != nil {
		t.Fatalf("next-day validate and touch: %v", err)
	}
	stored, err = repos.AuthSession.FindByID(ctx, session.ID)
	if err != nil || stored == nil {
		t.Fatalf("load next-day session: %v", err)
	}
	if want := nextDay.Add(RefreshTokenDuration); stored.ExpiresAt.Unix() != want.Unix() {
		t.Fatalf("next-day expires_at = %s, want %s", stored.ExpiresAt, want)
	}
}
