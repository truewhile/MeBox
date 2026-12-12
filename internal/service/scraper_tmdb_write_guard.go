package service

import (
	"context"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// strictTMDbWriteSettingKey 是匹配写入守卫的运行时开关。
//
// 走 settings 表（与 scrape.delay_min_ms / scrape.auto_on_scan 同一套机制），
// 改完即时生效、不用重启；缺失、空值或无法解析时按 true 处理，
// 也就是默认开启守卫。设成 false 就是回到「匹配结果整块无条件写库」的老行为，
// 出问题时就靠它一键回退。
const strictTMDbWriteSettingKey = "scraper.strict_tmdb_write"

// tmdbWriteDecision 是一次匹配写入判定的结果。
type tmdbWriteDecision struct {
	// Allow 为 true 表示允许应用整块 match 更新。
	Allow bool
	// Reason 是拒绝原因：空串 / "first_match_untrusted" /
	// "title_untrusted" / "year_mismatch"。
	Reason string
	// Scope 标出被拒场景："first_match_untrusted"（这行原本没有 id，
	// 首次匹配就不可信）或 "existing_id_protected"（已有 id，拒绝覆盖）。
	Scope string
	// YearsKnown 表示比年份时两方都有值；false 说明是「一方缺年份」放行。
	YearsKnown bool
	// YearDelta 是媒体年份与匹配年份的绝对差（YearsKnown 为 false 时无意义）。
	YearDelta int
}

// strictTMDbWriteEnabled 读取运行时开关，默认 true。
//
// 读不到设置（表缺失 / 查询失败）一律当成开启：这条守卫是用来兜「一次错匹配
// 污染一整片行」的，宁可多拦一次，也不要在读配置失败时静默放开。
func (s *ScraperService) strictTMDbWriteEnabled(ctx context.Context) bool {
	if s == nil || s.repo == nil || s.repo.Setting == nil {
		return true
	}
	value, err := s.repo.Setting.Get(ctx, strictTMDbWriteSettingKey)
	if err != nil {
		if s.log != nil {
			s.log.Debug("read strict tmdb write setting failed; keeping guard enabled", zap.Error(err))
		}
		return true
	}
	if strings.TrimSpace(value) == "" {
		return true
	}
	return parseBoolSetting(value, true)
}

// evaluateMatchApply 判定是否可以应用整块 match 更新。
//
// 判据借鉴 MoviePilot 的识别思路（不复用其代码）：标题归一化后必须对得上，
// 年份最多差 1 年；对不上就整条匹配放弃，让这行等人来处理。
//
// 放行的两种情况：
//   - 新旧 id 相同（本来就不用改 id，标题更新只是同一部片的信息刷新）；
//   - 标题可信（automaticMetadataTitleTrusted）且年份差 ≤ 1，或一方缺年份。
//
// 拒绝分两种场景，日志里用 Scope 区分：
//   - first_match_untrusted：这行原本没有 tm_db_id，首次匹配就不可信 ——
//     写进去就是一个新的错误源头，所以一行都不写、状态也不动；
//   - existing_id_protected：已有 tm_db_id，新匹配不可信 —— 保留旧 id 与旧元数据。
func evaluateMatchApply(oldID int, query string, mediaYear int, match *Match) tmdbWriteDecision {
	if match == nil || match.TMDbID <= 0 {
		return tmdbWriteDecision{Allow: true}
	}
	if oldID == match.TMDbID {
		return tmdbWriteDecision{Allow: true}
	}
	firstMatch := oldID <= 0
	reject := func(reason string) tmdbWriteDecision {
		decision := tmdbWriteDecision{Allow: false, Reason: reason}
		if firstMatch {
			decision.Scope = "first_match_untrusted"
			decision.Reason = "first_match_untrusted"
		} else {
			decision.Scope = "existing_id_protected"
		}
		return decision
	}
	if !automaticMetadataTitleTrusted(query, match) {
		return reject("title_untrusted")
	}
	decision := tmdbWriteDecision{Allow: true}
	if mediaYear > 0 && match.Year > 0 {
		delta := mediaYear - match.Year
		if delta < 0 {
			delta = -delta
		}
		decision.YearsKnown = true
		decision.YearDelta = delta
		if delta > 1 {
			return reject("year_mismatch")
		}
	}
	return decision
}

// matchGuardQuery 取出触发本次匹配的搜索词，用来判断标题可信度。
//
// 自动刮削路径会把候选标题写进 ScrapeOptions.MatchQuery；手动 / 老调用方没填
// 时回落到 media 自己的原名与标题，宁可判定更严。
func matchGuardQuery(options ScrapeOptions, m *model.Media) string {
	if query := strings.TrimSpace(options.MatchQuery); query != "" {
		return query
	}
	if m == nil {
		return ""
	}
	return firstText(strings.TrimSpace(m.OriginalName), strings.TrimSpace(m.Title))
}

// allowMatchApply 是 applyProviderMatchWithOptions 用的守卫：判定 + 打日志。
//
// 这是「宁可不刮，也不写错」的取舍：被拒时不写任何字段、不改 scrape_status、
// 不预取海报，只留一条 info 日志。只拦 tm_db_id 而放行标题/海报会留下
// 「旧 id + 新标题」的自相矛盾行，比完全不拦更难排查，所以整块跳过。
//
// 手动重匹配 / 强制刮削（ScrapeOptions.ForceRematch，入口
// ApplyManualMatch / ApplyManualMatchWithOptions）不经过这里：那是用户显式
// 指定的匹配，也是脏行唯一的兜底修复手段，必须保持原样整块写库。
func (s *ScraperService) allowMatchApply(ctx context.Context, m *model.Media, match *Match, options ScrapeOptions) bool {
	if s == nil || options.ForceRematch {
		return true
	}
	if !s.strictTMDbWriteEnabled(ctx) {
		return true
	}
	mediaID := ""
	oldID := 0
	if m != nil {
		mediaID = m.ID
		oldID = m.TMDbID
	}
	query := matchGuardQuery(options, m)
	mediaYear := mediaYearHint(m)
	decision := evaluateMatchApply(oldID, query, mediaYear, match)
	if decision.Allow {
		if oldID > 0 && oldID != match.TMDbID && !decision.YearsKnown && s.log != nil {
			s.log.Debug("tmdb match accepted without year comparison",
				zap.String("media_id", mediaID),
				zap.String("query", query),
				zap.Int("old_tmdb_id", oldID),
				zap.Int("new_tmdb_id", match.TMDbID))
		}
		return true
	}
	if s.log != nil {
		s.log.Info("tmdb match rejected",
			zap.String("media_id", mediaID),
			zap.Int("old_tmdb_id", oldID),
			zap.Int("new_tmdb_id", match.TMDbID),
			zap.String("reason", decision.Reason),
			zap.String("scope", decision.Scope),
			zap.String("query", query),
			zap.Int("media_year", mediaYear),
			zap.Int("match_year", match.Year))
	}
	return false
}
