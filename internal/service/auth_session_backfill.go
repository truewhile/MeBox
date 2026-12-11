// Package service — one-time backfill that binds refresh tokens issued by
// older versions to an auth session, so that "sign out this login" works for
// legacy tokens too (previously auth_session_id was always empty).
package service

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// authSessionBackfillSettingKey marks that the one-time backfill has run.
const authSessionBackfillSettingKey = "auth.refresh_token_session_backfill_v1_done"

// legacyAuthSessionDeviceID 是回填给历史登录令牌的会话设备标识。
//
// 历史刷新令牌没有设备信息可用（签发时没有创建会话），因此这里只做一个
// 可审计的标记，不伪造设备名。每个无会话令牌各补一个会话行：令牌之间没
// 有可信的「同一次登录」证据，只能按 1 令牌 = 1 会话 回填。
const legacyAuthSessionDeviceID = "legacy"

// BackfillRefreshTokenAuthSessions 给历史刷新令牌补建认证会话。
//
// 老版本只在移动端登录时创建 auth_sessions，网页 / Emby 兼容层登录签发的
// 刷新令牌 auth_session_id 一直为空，后果：
//
//   - 无法按「一次登录」批量登出，只能逐条按 token_hash 撤销；
//   - 无法审计某条令牌属于哪次登录；
//   - idx_refresh_tokens_auth_session_id 索引全部落在空值上。
//
// 处理方式：给每条 auth_session_id 为空的令牌建一个会话行（时间字段取令牌
// 自己的创建时间 / 过期时间），再把令牌指向它。不删除任何令牌；已撤销的
// 令牌对应已撤销的会话，不会因为回填变得可用。
//
// 幂等：完成后写入 setting 标记；第二次调用直接返回 0。
func (c *Container) BackfillRefreshTokenAuthSessions(ctx context.Context) (int, error) {
	if c == nil || c.Repo == nil || c.Repo.DB == nil {
		return 0, nil
	}
	if c.Repo.Setting != nil {
		if v, err := c.Repo.Setting.Get(ctx, authSessionBackfillSettingKey); err == nil && strings.TrimSpace(v) == "true" {
			return 0, nil
		}
	}

	db := c.Repo.DB.WithContext(ctx)
	backfilled := 0
	// 每批都重新查「仍然没有会话」的令牌，处理完即从结果集消失，避免游标。
	const batchSize = 200
	for {
		var rows []model.RefreshToken
		if err := db.Model(&model.RefreshToken{}).
			Select("id, user_id, expires_at, created_at, revoked").
			Where("auth_session_id IS NULL OR auth_session_id = ''").
			Order("created_at asc, id asc").
			Limit(batchSize).
			Find(&rows).Error; err != nil {
			return backfilled, err
		}
		if len(rows) == 0 {
			break
		}
		progress := 0
		for i := range rows {
			row := rows[i]
			if strings.TrimSpace(row.UserID) == "" {
				// 没有归属用户的令牌无法建会话；跳过，靠下面的 progress 兜底避免死循环。
				continue
			}
			createdAt := row.CreatedAt
			if createdAt.IsZero() {
				createdAt = row.ExpiresAt.Add(-RefreshTokenDuration)
			}
			session := &model.AuthSession{
				UserID:     row.UserID,
				DeviceID:   legacyAuthSessionDeviceID,
				DeviceName: "Legacy client",
				ClientName: "Legacy client",
				Revoked:    row.Revoked,
				LastUsedAt: createdAt,
				ExpiresAt:  row.ExpiresAt,
				CreatedAt:  createdAt,
				UpdatedAt:  createdAt,
				RevokedAt:  revokedAtForLegacyToken(row.Revoked, createdAt),
			}
			if err := db.Create(session).Error; err != nil {
				return backfilled, err
			}
			res := db.Model(&model.RefreshToken{}).
				Where("id = ? AND (auth_session_id IS NULL OR auth_session_id = '')", row.ID).
				Update("auth_session_id", session.ID)
			if res.Error != nil {
				return backfilled, res.Error
			}
			backfilled += int(res.RowsAffected)
			progress += int(res.RowsAffected)
		}
		if progress == 0 {
			// 本批一行都没绑定上（例如全部缺少 user_id）：再查还是同一批，
			// 直接收尾，避免无限循环。
			if c.Log != nil {
				c.Log.Warn("refresh token session backfill made no progress", zap.Int("rows", len(rows)))
			}
			break
		}
	}

	if c.Repo.Setting != nil {
		if err := c.Repo.Setting.Set(ctx, authSessionBackfillSettingKey, "true"); err != nil && c.Log != nil {
			c.Log.Warn("mark refresh token session backfill done failed", zap.Error(err))
		}
	}
	if backfilled > 0 && c.Log != nil {
		c.Log.Info("refresh tokens bound to auth sessions", zap.Int("tokens", backfilled))
	}
	return backfilled, nil
}

// revokedAtForLegacyToken 让已撤销令牌补出来的会话也带上撤销时间；
// 未撤销的令牌返回 nil。撤销时间只知道「不晚于令牌创建之后」，这里取令牌
// 创建时间，只用于审计展示，不参与任何鉴权判断。
func revokedAtForLegacyToken(revoked bool, createdAt time.Time) *time.Time {
	if !revoked {
		return nil
	}
	at := createdAt
	return &at
}
