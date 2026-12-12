package service

import "gorm.io/gorm"

// embyPrimaryMediaOnly 让 Emby 兼容层的列表/计数/搜索只看主段。
//
// 与 Web 的 repository.MediaQueryFilter.PrimaryOnly 保持同一口径：cd2 / Part2
// 仍是独立 media 行、仍可按 id 播放，但不应作为独立卡片出现在 Emby 客户端，
// 也不应计入 TotalRecordCount。详情/播放按 id 查询不经过这里。
func embyPrimaryMediaOnly(q *gorm.DB) *gorm.DB {
	if q == nil {
		return nil
	}
	return q.Where("media.is_primary = ?", true)
}
