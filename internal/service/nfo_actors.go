// Package service — 把本地库里的演员表写进 NFO 的 <actor>。
//
// 数据来源只有一处：扫描 / 刮削时落库的 media_people（kind='cast'）join persons。
// 这里不联网、不查 TMDb，导出 NFO 也不该因为网络失败而写不出文件。
//
// 调用链：
//
//	NFOService.ExportOne            -> loadNFOActors -> WriteMediaNFOWithActors
//	ScraperService.writeMediaNFOAfterScrape -> loadNFOActors -> WriteMediaNFOWithActors
//
// 关键设计：
//   - 输出结构与读入结构分开（nfoActorOut vs nfoActor）：读入侧字段没有 omitempty，
//     直接拿来输出会写出 <role></role> / <tmdbid>0</tmdbid> 这种空标签；
//   - 任何查询错误只降级为空演员表，绝不把写 NFO 拖失败；
//   - 条数上限与采集侧 personCreditsEnrichLimit 对齐，避免写出成百上千行只填空名。
package service

import (
	"context"
	"strings"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// nfoActorLimit 单条 NFO 最多写多少位演员。
//
// 与 personCreditsEnrichLimit（20）取同一个数：采集侧最多补这么多个人的资料，
// 导出侧写更多只会得到一堆没有头像、没有 TMDb id 的空行。
const nfoActorLimit = 20

// nfoActorOut 是写进 NFO <actor> 的一条记录（输出侧）。
//
// 字段序按 Kodi / Jellyfin 读的顺序：name / role / order / tmdbid / thumb。
// 除 name 外全部 omitempty：没有角色名、没有头像的演员只输出 <name>，不写空标签。
type nfoActorOut struct {
	Name   string `xml:"name"`
	Role   string `xml:"role,omitempty"`
	Order  int    `xml:"order,omitempty"`
	TMDbID int64  `xml:"tmdbid,omitempty"`
	Thumb  string `xml:"thumb,omitempty"`
}

// sanitizeNFOActors 去掉没有名字的行并裁剪空白，返回 nil 表示「不写任何 <actor>」。
//
// 空 name 的 <actor> 对 Kodi 无意义，写进去反而会把「演员表为空」变成「有若干无名演员」。
func sanitizeNFOActors(actors []nfoActorOut) []nfoActorOut {
	if len(actors) == 0 {
		return nil
	}
	out := make([]nfoActorOut, 0, len(actors))
	for _, actor := range actors {
		actor.Name = strings.TrimSpace(actor.Name)
		if actor.Name == "" {
			continue
		}
		actor.Role = strings.TrimSpace(actor.Role)
		actor.Thumb = strings.TrimSpace(actor.Thumb)
		out = append(out, actor)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// loadNFOActors 读一条媒体的演员表，按 billing_order 升序，最多 nfoActorLimit 条。
//
// 查询失败（表未迁移、库被锁、ctx 取消）不是导出失败的理由：NFO 少一块演员表仍然可用，
// 记一条 warn 后返回 nil，让调用方照常写文件。
//
// thumb 直接取 persons.profile_url（扫描时已存完整 URL）；没有头像的演员不写 <thumb>。
func loadNFOActors(ctx context.Context, db *gorm.DB, mediaID string) []nfoActorOut {
	mediaID = strings.TrimSpace(mediaID)
	if db == nil || mediaID == "" {
		return nil
	}

	var rows []struct {
		Name         string `gorm:"column:name"`
		Role         string `gorm:"column:role"`
		BillingOrder int    `gorm:"column:billing_order"`
		TMDBPersonID int64  `gorm:"column:tmdb_person_id"`
		ProfileURL   string `gorm:"column:profile_url"`
	}
	err := db.WithContext(ctx).
		Table("media_people AS mp").
		Select("p.name AS name, mp.role AS role, mp.billing_order AS billing_order, "+
			"p.tmdb_person_id AS tmdb_person_id, p.profile_url AS profile_url").
		Joins("JOIN persons AS p ON p.id = mp.person_id").
		Where("mp.media_id = ? AND mp.kind = ?", mediaID, model.MediaPersonKindCast).
		Order("mp.billing_order ASC, p.name ASC").
		Limit(nfoActorLimit).
		Scan(&rows).Error
	if err != nil {
		zap.L().Warn("读取 NFO 演员失败，按无演员导出",
			zap.String("media_id", mediaID), zap.Error(err))
		return nil
	}
	if len(rows) == 0 {
		return nil
	}

	actors := make([]nfoActorOut, 0, len(rows))
	for _, row := range rows {
		name := strings.TrimSpace(row.Name)
		if name == "" {
			continue
		}
		actors = append(actors, nfoActorOut{
			Name:   name,
			Role:   strings.TrimSpace(row.Role),
			Order:  row.BillingOrder,
			TMDbID: row.TMDBPersonID,
			Thumb:  strings.TrimSpace(row.ProfileURL),
		})
	}
	return sanitizeNFOActors(actors)
}
