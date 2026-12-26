package model

import (
	"strings"
	"time"
)

// Person 是一位人员（演员 / 导演 / 编剧 / 制片）。
//
// 主键用 UUID 而不是来源站点的 id：同一部片子可能先由本地 NFO 写入、之后才被
// TMDb 补全，UUID 让「先有行、后补 tmdb_person_id」也能成立；TMDBPersonID 单独
// 建唯一索引，采集时以它为幂等键（0 表示这行不来自 TMDb）。
//
// Source 标明数据来源：tmdb / metatable / local。模型刻意不只为 TMDb 服务，
// MetaTube 的演员与 NFO 的 Directors/Actors 后续都能落进同一张表。
type Person struct {
	ID           string `gorm:"primaryKey;type:varchar(36)" json:"id"`
	Name         string `gorm:"size:255;not null;index" json:"name"`
	OriginalName string `gorm:"size:255" json:"original_name,omitempty"`
	Source       string `gorm:"size:16;not null;default:tmdb;index" json:"source"`
	TMDBPersonID int64  `gorm:"column:tmdb_person_id;uniqueIndex" json:"tmdb_person_id"`
	ProfileURL   string `gorm:"size:1024" json:"profile_url,omitempty"`
	// AvatarPath 是下载到本机的头像绝对路径，空串表示还没下载过。
	//
	// ProfileURL 仍然是「来源地址」（TMDb 的 https 链接），这里是「本地副本」：
	// 出图时优先用本地文件，远程地址只作兜底。两者并存才能做到「断网也能看头像」，
	// 同时在源头换图时保留重新下载的线索。
	AvatarPath   string    `gorm:"size:1024" json:"avatar_path,omitempty"`
	Overview     string    `gorm:"type:text" json:"overview,omitempty"`
	Birthday     string    `gorm:"size:32" json:"birthday,omitempty"`
	Deathday     string    `gorm:"size:32" json:"deathday,omitempty"`
	PlaceOfBirth string    `gorm:"size:255" json:"place_of_birth,omitempty"`
	Gender       int       `gorm:"default:0" json:"gender"`
	Popularity   float64   `gorm:"default:0" json:"popularity"`
	KnownFor     string    `gorm:"size:64" json:"known_for,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// TableName 固定表名，避免 GORM 复数化规则变化导致迁移目标漂移。
func (Person) TableName() string { return "persons" }

// 人员来源取值。
const (
	PersonSourceTMDB     = "tmdb"
	PersonSourceMetaTube = "metatube"
	PersonSourceLocal    = "local"
)

// MediaPerson 是「某条媒体 → 某位人员」的关系行。
//
// Kind 区分演职员：cast 只有 Role（角色名）与 Order（片尾排序）；
// crew 只有 Job / Department（Director / Writer / Screenplay / Producer）。
type MediaPerson struct {
	ID           string    `gorm:"primaryKey;type:varchar(36)" json:"id"`
	MediaID      string    `gorm:"index;size:128;not null;uniqueIndex:idx_media_people_identity,priority:1" json:"media_id"`
	PersonID     string    `gorm:"index;size:36;not null;uniqueIndex:idx_media_people_identity,priority:2" json:"person_id"`
	Kind         string    `gorm:"size:16;not null;default:cast;uniqueIndex:idx_media_people_identity,priority:3" json:"kind"` // cast / crew
	Role         string    `gorm:"size:255" json:"role,omitempty"`                                                             // 角色名（cast）
	Job          string    `gorm:"size:64;uniqueIndex:idx_media_people_identity,priority:4" json:"job,omitempty"`              // 职务（crew）
	Department   string    `gorm:"size:64" json:"department,omitempty"`
	Order        int       `gorm:"column:billing_order;default:0" json:"order"` // 演职员表顺序（cast 用 TMDb 的 order）
	TMDBPersonID int64     `gorm:"index" json:"tmdb_person_id"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// TableName 固定表名。
func (MediaPerson) TableName() string { return "media_people" }

// 关系行的 Kind 取值。
const (
	MediaPersonKindCast = "cast"
	MediaPersonKindCrew = "crew"
)

// Key 返回关系行的幂等键，与联合唯一索引
// (media_id, person_id, kind, job) 去掉 media_id 后一一对应。
//
// 唯一键里带 kind + job 是必须的：同一个人在同一部片里可能既是演员又是导演，
// crew 里也可能同时挂 Director 与 Writer；只用 (media_id, person_id) 会把
// 其中一条关系覆盖掉，角色/职务直接丢失。
func (m MediaPerson) Key() string {
	return m.PersonID + "|" + strings.ToLower(strings.TrimSpace(m.Kind)) + "|" + strings.ToLower(strings.TrimSpace(m.Job))
}
