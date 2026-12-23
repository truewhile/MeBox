package model

import "time"

// EmbyCollapseIndex 是 Emby 列表「折叠顺序表」的持久化副本。
//
// 为什么落库：顺序表必须扫全库按版本键分组才能算出来（4201 行的库约 1.4 秒）。
// 只放内存时，进程重启、或 2 分钟 TTL 过期之后，**每个库的第一次打开**都要再付
// 一次这份代价，表现为「进库卡一下」。落库之后同样的顺序表可以按 position 直接
// 读回（几千行、几十毫秒），扫库时整体清空即可保证不会出现「新片迟迟不出现」。
//
// 只存媒体 ID 与该 ID 在顺序表中的下标，不存任何 DTO：卡片里的图片地址是按
// 请求 Host 动态生成的，缓存整份响应会让换网络后拿到指向旧地址的链接。
type EmbyCollapseIndex struct {
	// ScopeKey 是「库 + 用户 + 搜索词 + 过滤 + 条目类型 + 排序 + 季度」的哈希，
	// 刻意不含分页参数：同一次浏览的所有分页共享同一份顺序表。
	ScopeKey string `gorm:"primaryKey;size:64" json:"-"`
	// Position 是卡片在顺序表中的下标，从 0 开始连续。
	Position int    `gorm:"primaryKey" json:"-"`
	MediaID  string `gorm:"size:36;not null" json:"-"`
	// LibraryID 只用于按库排查与清理，不参与唯一性。
	LibraryID string `gorm:"index;size:64;not null" json:"-"`
	// BuiltAt 用于过期清理：搜索/过滤组合会产生很多 scope，不清理会把表撑大。
	BuiltAt time.Time `gorm:"index" json:"-"`
}

// TableName 固定表名，避免 GORM 复数化规则变化导致迁移出第二张表。
func (EmbyCollapseIndex) TableName() string { return "emby_collapse_index" }
