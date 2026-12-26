package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/truewhile/MeBox/internal/model"
)

// PersonRepository 持久化人员（persons）与「媒体 → 人员」关系（media_people）。
//
// 两个表都只由采集层写入，所以 upsert 刻意拆成两套赋值规则：
//   - credits 只带 name / profile_url / popularity 这类基础字段，新值非空才覆盖；
//   - /person/{id} 详情只补空字段，旧值非空一律保留。
//
// 所有写入都走 ON CONFLICT，重抓 N 次行数不变。
type PersonRepository struct{ db *gorm.DB }

// PersonDetailPatch 是 /person/{id} 能补全的详情字段。
//
// 用独立结构体而不是直接传 model.Person：补全时只允许写白名单字段，
// 避免调用方顺手把 tmdb_person_id、created_at 之类的身份字段带进来。
type PersonDetailPatch struct {
	Name         string
	OriginalName string
	ProfileURL   string
	Overview     string
	Birthday     string
	Deathday     string
	PlaceOfBirth string
	Gender       int
	Popularity   float64
}

// personCreditAssignments 是 credits 写入的冲突处理：新值非空才覆盖，空值保留旧值。
//
// TMDb 在 zh-CN 下经常把 profile_path 返回成空串，直接覆盖会把已经拼好的
// 头像地址清空。详情字段（overview / 生日 / 出生地）不在这里出现，credits
// 根本没有这些数据，写进去只会把旧内容清掉。
func personCreditAssignments() map[string]any {
	preferIncoming := func(column string) any {
		return gorm.Expr("CASE WHEN excluded." + column + " <> '' THEN excluded." + column + " ELSE " + column + " END")
	}
	return map[string]any{
		"name":          preferIncoming("name"),
		"original_name": preferIncoming("original_name"),
		"profile_url":   preferIncoming("profile_url"),
		"known_for":     preferIncoming("known_for"),
		"gender":        gorm.Expr("CASE WHEN excluded.gender > 0 THEN excluded.gender ELSE gender END"),
		"popularity":    gorm.Expr("CASE WHEN excluded.popularity > 0 THEN excluded.popularity ELSE popularity END"),
		"updated_at":    gorm.Expr("excluded.updated_at"),
	}
}

// PersonAdoptPatch 是「收养」本地人员行时允许改的字段。
//
// 收养＝把一行 tmdb_person_id 为空的本地数据（Emby / NFO 灌进来的中文人员）
// 认领到某个 TMDb id 上。和 PersonDetailPatch 一样用白名单结构体，避免调用方
// 顺手把 created_at 之类的字段带进来。
type PersonAdoptPatch struct {
	TMDBPersonID int64
	Source       string
	Name         string
	OriginalName string
	ProfileURL   string
	Overview     string
	KnownFor     string
	Gender       int
	Popularity   float64
}

// personDetailAssignments 是详情补全的冲突处理：旧值非空一律保留，只补空字段。
//
// CASE 的条件看旧列（persons.<column>），命中就保留旧值。这样 zh-CN 返回空
// biography 时不会把之前补好的简介清掉。
func personDetailAssignments() map[string]any {
	fillIfEmpty := func(column string) any {
		return gorm.Expr("CASE WHEN " + column + " <> '' THEN " + column + " ELSE excluded." + column + " END")
	}
	return map[string]any{
		"name":           fillIfEmpty("name"),
		"original_name":  fillIfEmpty("original_name"),
		"profile_url":    fillIfEmpty("profile_url"),
		"known_for":      fillIfEmpty("known_for"),
		"overview":       fillIfEmpty("overview"),
		"birthday":       fillIfEmpty("birthday"),
		"deathday":       fillIfEmpty("deathday"),
		"place_of_birth": fillIfEmpty("place_of_birth"),
		"gender":         gorm.Expr("CASE WHEN gender > 0 THEN gender ELSE excluded.gender END"),
		"popularity":     gorm.Expr("CASE WHEN popularity > 0 THEN popularity ELSE excluded.popularity END"),
		"updated_at":     gorm.Expr("excluded.updated_at"),
	}
}

// UpsertPerson 按 tmdb_person_id 幂等写入 credits 能提供的基础字段，返回落库后的整行。
func (r *PersonRepository) UpsertPerson(ctx context.Context, p *model.Person) (*model.Person, error) {
	if p == nil || p.TMDBPersonID <= 0 {
		return nil, errors.New("person: tmdb_person_id 必须大于 0")
	}
	if strings.TrimSpace(p.ID) == "" {
		p.ID = uuid.NewString()
	}
	if strings.TrimSpace(p.Source) == "" {
		p.Source = model.PersonSourceTMDB
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "tmdb_person_id"}},
		DoUpdates: clause.Assignments(personCreditAssignments()),
	}).Create(p).Error; err != nil {
		return nil, fmt.Errorf("upsert person: %w", err)
	}
	stored, err := r.GetPersonByTMDBID(ctx, p.TMDBPersonID)
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// CreateLocalPerson 新建一行「还没有 TMDb id」的本地人员（NFO / Emby 灌进来的
// 中文演员）。返回落库后的整行。
//
// tmdb_person_id 上建了唯一索引，而 0 是真实值、不参与「NULL 互不冲突」的豁免：
// 用 model.Person{TMDBPersonID: 0} 直接 Create，第二行本地人员就会撞
// UNIQUE constraint failed: persons.tmdb_person_id。所以这里走 map 写入、把该列
// 显式置成 NULL——本地人员可以有很多行，等 TMDb 采集收养（AdoptPersonTMDBID）
// 时再把真实 id 填回去。
func (r *PersonRepository) CreateLocalPerson(ctx context.Context, name string) (*model.Person, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("person: name 必填")
	}
	id := uuid.NewString()
	now := time.Now()
	row := map[string]any{
		"id":         id,
		"name":       name,
		"source":     model.PersonSourceLocal,
		"created_at": now,
		"updated_at": now,
	}
	if err := r.db.WithContext(ctx).Table("persons").Create(row).Error; err != nil {
		return nil, fmt.Errorf("create local person: %w", err)
	}
	return r.GetPersonByID(ctx, id)
}

// AdoptPersonTMDBID 把一行本地人员（tmdb_person_id 为空或 0）认领到指定 TMDb id。
//
// 只写 patch 给出的字段，名字 / 简介的中文优先合并在 service 层算好再传进来；
// 这里不重算，保持仓储层只做持久化。调用方必须先按 tmdb id 查过：库里没有
// 别的行占用它，否则会撞 persons.tmdb_person_id 的唯一索引。
func (r *PersonRepository) AdoptPersonTMDBID(ctx context.Context, personID string, patch PersonAdoptPatch) (*model.Person, error) {
	personID = strings.TrimSpace(personID)
	if personID == "" {
		return nil, errors.New("person: id 必填")
	}
	if patch.TMDBPersonID <= 0 {
		return nil, errors.New("person: tmdb_person_id 必须大于 0")
	}
	source := strings.TrimSpace(patch.Source)
	if source == "" {
		source = model.PersonSourceTMDB
	}
	updates := map[string]any{
		"tmdb_person_id": patch.TMDBPersonID,
		"source":         source,
		"name":           strings.TrimSpace(patch.Name),
		"original_name":  strings.TrimSpace(patch.OriginalName),
		"profile_url":    strings.TrimSpace(patch.ProfileURL),
		"overview":       strings.TrimSpace(patch.Overview),
		"known_for":      strings.TrimSpace(patch.KnownFor),
		"gender":         patch.Gender,
		"popularity":     patch.Popularity,
	}
	if err := r.db.WithContext(ctx).Model(&model.Person{}).
		Where("id = ?", personID).
		Updates(updates).Error; err != nil {
		return nil, fmt.Errorf("adopt person %s: %w", personID, err)
	}
	// 关系行也要跟着回填：media_people 在人员还没有 tmdb id 时就已经写入，
	// 此后收养 TMDb id 只更新 persons，会让关系行的 tmdb_person_id 永远停在 0，
	// 依赖该字段的去重/跳转/缓存全部静默失效。
	if err := r.db.WithContext(ctx).Model(&model.MediaPerson{}).
		Where("person_id = ?", personID).
		Where("tmdb_person_id IS NULL OR tmdb_person_id <> ?", patch.TMDBPersonID).
		Update("tmdb_person_id", patch.TMDBPersonID).Error; err != nil {
		return nil, fmt.Errorf("adopt person %s: sync media_people: %w", personID, err)
	}
	return r.GetPersonByID(ctx, personID)
}

// UpsertMediaPerson 按 (media_id, person_id, kind, job) 幂等写入关系行。
func (r *PersonRepository) UpsertMediaPerson(ctx context.Context, mp *model.MediaPerson) error {
	if mp == nil || strings.TrimSpace(mp.MediaID) == "" || strings.TrimSpace(mp.PersonID) == "" {
		return errors.New("media_person: media_id 与 person_id 必填")
	}
	if strings.TrimSpace(mp.ID) == "" {
		mp.ID = uuid.NewString()
	}
	if strings.TrimSpace(mp.Kind) == "" {
		mp.Kind = model.MediaPersonKindCast
	}
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "media_id"},
			{Name: "person_id"},
			{Name: "kind"},
			{Name: "job"},
		},
		DoUpdates: clause.Assignments(map[string]any{
			"role":           gorm.Expr("excluded.role"),
			"department":     gorm.Expr("excluded.department"),
			"billing_order":  gorm.Expr("excluded.billing_order"),
			"tmdb_person_id": gorm.Expr("excluded.tmdb_person_id"),
			"updated_at":     gorm.Expr("excluded.updated_at"),
		}),
	}).Create(mp).Error
	if err != nil {
		return fmt.Errorf("upsert media person: %w", err)
	}
	return nil
}

// GetMediaPerson 按幂等键 (media_id, person_id, kind, job) 取一条关系行，
// 未找到返回 (nil, nil)。
//
// 写入前读旧值用：角色名是「中文优先」合并，英文不能覆盖已有的中文角色名。
func (r *PersonRepository) GetMediaPerson(ctx context.Context, mediaID, personID, kind, job string) (*model.MediaPerson, error) {
	mediaID = strings.TrimSpace(mediaID)
	personID = strings.TrimSpace(personID)
	kind = strings.TrimSpace(kind)
	job = strings.TrimSpace(job)
	if mediaID == "" || personID == "" {
		return nil, nil
	}
	var row model.MediaPerson
	err := r.db.WithContext(ctx).
		Where("media_id = ? AND person_id = ? AND kind = ? AND job = ?", mediaID, personID, kind, job).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get media person: %w", err)
	}
	return &row, nil
}

// ListMediaPeople 返回一条媒体的全部关系行，按 cast 在前、order 升序排列。
func (r *PersonRepository) ListMediaPeople(ctx context.Context, mediaID string) ([]model.MediaPerson, error) {
	rows := make([]model.MediaPerson, 0, 16)
	err := r.db.WithContext(ctx).
		Where("media_id = ?", mediaID).
		Order(clause.OrderBy{Columns: []clause.OrderByColumn{
			{Column: clause.Column{Name: "kind"}},
			{Column: clause.Column{Name: "billing_order"}},
			{Column: clause.Column{Name: "job"}},
		}}).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list media people: %w", err)
	}
	return rows, nil
}

// CountMediaPeople 返回一条媒体的关系行数，采集前判空用。
//
// 只取 count：调用方只关心「有没有演职员」，把关系行整行读出来再数长度会
// 让批量补采时的判空变成几十倍的数据读取。
func (r *PersonRepository) CountMediaPeople(ctx context.Context, mediaID string) (int64, error) {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return 0, nil
	}
	var count int64
	if err := r.db.WithContext(ctx).Model(&model.MediaPerson{}).
		Where("media_id = ?", mediaID).
		Count(&count).Error; err != nil {
		return 0, fmt.Errorf("count media people: %w", err)
	}
	return count, nil
}

// PruneMediaPeople 删除该媒体下「来源是 TMDb、且幂等键不在 keep 里」的关系行。
//
// 重抓时演职员表可能变短（换角、TMDb 修数据），只 upsert 不清理会留下幽灵
// 关系。关系行没有软删除语义，直接物理删除；keep 为 nil 时清空该媒体全部
// TMDb 来源的关系，对应「重新抓取后演职员为空」的情况。
//
// 只清 persons.source='tmdb' 是硬要求：NFO / Emby 灌进来的 local 关系是另一条
// 数据源，两条谁也别清谁。TMDb 换个译名就会新建人员行，按整媒体的 keep 集合
// 物理删除会把同名 local 行的关系当垃圾删掉（审计实测：14 部带 NFO 的片里
// 222 条 NFO 演员关系消失 28 条，其中 4 条是 TMDb 根本没有的真缺失）。
// 已被 NFO 认领、补了 tmdb_person_id 但 source 仍是 local 的行同样保留。
func (r *PersonRepository) PruneMediaPeople(ctx context.Context, mediaID string, keep map[string]struct{}) error {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return nil
	}
	type tmdbRelation struct {
		ID       string
		PersonID string `gorm:"column:person_id"`
		Kind     string
		Job      string
	}
	rows := make([]tmdbRelation, 0, 32)
	err := r.db.WithContext(ctx).
		Table("media_people AS mp").
		Select("mp.id AS id, mp.person_id AS person_id, mp.kind AS kind, mp.job AS job").
		Joins("JOIN persons AS p ON p.id = mp.person_id").
		Where("mp.media_id = ? AND p.source = ?", mediaID, model.PersonSourceTMDB).
		Find(&rows).Error
	if err != nil {
		return fmt.Errorf("list tmdb media people: %w", err)
	}
	stale := make([]string, 0, 4)
	for _, row := range rows {
		key := (model.MediaPerson{PersonID: row.PersonID, Kind: row.Kind, Job: row.Job}).Key()
		if _, ok := keep[key]; ok {
			continue
		}
		stale = append(stale, row.ID)
	}
	if len(stale) == 0 {
		return nil
	}
	if err := r.db.WithContext(ctx).Where("id IN ?", stale).Delete(&model.MediaPerson{}).Error; err != nil {
		return fmt.Errorf("prune media people: %w", err)
	}
	return nil
}

// DeleteLocalMediaPeopleExcept 删除该媒体下「人员来源仍是 local、且幂等键不在
// keep 里」的关系行，返回删除行数。
//
// 和 PruneMediaPeople 分开是必须的：PruneMediaPeople 负责清 TMDb 来源的行，
// 这里负责清本地来源的行，两个方向互不覆盖。TMDb 采集（SyncMediaCredits）与
// NFO 采集（SyncLocalPeople）是两条独立的数据源，谁跑谁就会把对方的行清空。
// 这里只碰 person.source = 'local' 的行——TMDb 写入的、以及已被 TMDb 收养
// （source 改成 tmdb）的行一律不动。
func (r *PersonRepository) DeleteLocalMediaPeopleExcept(ctx context.Context, mediaID string, keep map[string]struct{}) (int64, error) {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return 0, nil
	}
	type localRelation struct {
		ID       string
		PersonID string `gorm:"column:person_id"`
		Kind     string
		Job      string
	}
	rows := make([]localRelation, 0, 8)
	err := r.db.WithContext(ctx).
		Table("media_people AS mp").
		Select("mp.id AS id, mp.person_id AS person_id, mp.kind AS kind, mp.job AS job").
		Joins("JOIN persons AS p ON p.id = mp.person_id").
		Where("mp.media_id = ? AND p.source = ?", mediaID, model.PersonSourceLocal).
		Find(&rows).Error
	if err != nil {
		return 0, fmt.Errorf("list local media people: %w", err)
	}
	stale := make([]string, 0, len(rows))
	for _, row := range rows {
		key := (model.MediaPerson{PersonID: row.PersonID, Kind: row.Kind, Job: row.Job}).Key()
		if _, ok := keep[key]; ok {
			continue
		}
		stale = append(stale, row.ID)
	}
	if len(stale) == 0 {
		return 0, nil
	}
	result := r.db.WithContext(ctx).Where("id IN ?", stale).Delete(&model.MediaPerson{})
	if result.Error != nil {
		return 0, fmt.Errorf("delete local media people: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// ListMediaIDsWithoutLocalPeople 返回「没有任何 person.source='local' 关系」的
// 可用媒体 id，按 updated_at 倒序取 limit 条。
//
// 给扫描收尾的补采用：老库在这条通道上线之前就扫完了，文件没变、扫描会整条
// 跳过，于是 NFO 里的演员永远进不了人员库。这个查询只挑「一个本地人员关系都
// 没有」的媒体，补过的行因为已经有 source='local' 的关系自然落选，所以同一部
// 片不会被重复补。
//
// 刻意不 JOIN media_people 再 GROUP BY：NOT EXISTS 走 media_people(media_id)
// 索引逐行探测，比先聚合再关联省内存；只取 id 是因为调用方还要自己读 NFO。
func (r *PersonRepository) ListMediaIDsWithoutLocalPeople(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	ids := make([]string, 0, limit)
	err := r.db.WithContext(ctx).Model(&model.Media{}).
		Where("availability_state = ?", "available").
		Where(`NOT EXISTS (
			SELECT 1 FROM media_people AS mp
			JOIN persons AS p ON p.id = mp.person_id
			WHERE mp.media_id = media.id AND p.source = ?
		)`, model.PersonSourceLocal).
		Order("updated_at DESC").
		Limit(limit).
		Pluck("id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list media without local people: %w", err)
	}
	return ids, nil
}

// PersonCredit 是「人员 → 作品」的读模型，供人员详情页的作品表使用。
//
// 它不是表结构：字段由 media_people JOIN media / libraries 现场拼出来，
// 用独立结构体而不是 model.Media，是因为作品表只需要海报、年份、类型、
// 角色名这几个展示字段，把整行 Media 带出来会让响应体里塞满播放路径。
type PersonCredit struct {
	MediaID   string `gorm:"column:media_id" json:"media_id"`
	Title     string `gorm:"column:title" json:"title"`
	PosterURL string `gorm:"column:poster_url" json:"poster_url,omitempty"`
	Year      int    `gorm:"column:year" json:"year"`
	Type      string `gorm:"column:media_type" json:"type"`
	Character string `gorm:"column:character_name" json:"character,omitempty"`
	Job       string `gorm:"column:job" json:"job,omitempty"`
	Kind      string `gorm:"column:kind" json:"kind,omitempty"`
	Order     int    `gorm:"column:billing_order" json:"order"`
}

// SearchPersons 按名称模糊搜索人员，返回当前页与总数。
//
// query 为空时按热门度列出全部人员（前端「浏览演员」入口）；匹配用
// likeOperator + escapeLike，SQLite 与 PostgreSQL 的大小写/通配符行为保持一致。
// 排序固定为 popularity desc, name asc：热门度一样时按名字排，避免分页漂移。
func (r *PersonRepository) SearchPersons(ctx context.Context, query string, offset, limit int) ([]model.Person, int64, error) {
	if limit <= 0 {
		limit = 24
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	query = strings.TrimSpace(query)
	// GORM 的 Count 会改写同一条链上的 SELECT，Count 与 Find 必须各建一条链，
	// 否则列表会退化成 "SELECT count(*)" 的扫描结果。
	base := func() *gorm.DB {
		q := r.db.WithContext(ctx).Model(&model.Person{})
		if query != "" {
			likeOp := likeOperator(r.db)
			like := "%" + escapeLike(query) + "%"
			q = q.Where("(name "+likeOp+" ? ESCAPE '\\' OR original_name "+likeOp+" ? ESCAPE '\\')", like, like)
		}
		return q
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count persons: %w", err)
	}
	rows := make([]model.Person, 0, limit)
	if err := base().
		Order("popularity desc").
		Order("name asc").
		Offset(offset).
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("search persons: %w", err)
	}
	return rows, total, nil
}

// ListPersonCredits 返回某位人员的作品表，按媒体年份倒序。
//
// 一次 JOIN 取完：media_people 提供角色/职务与排序，media 提供标题/海报/年份，
// libraries 提供媒体类型（movie / tv / anime）。同一部片里既是演员又是导演会
// 出现两行——这在演职员表里是两条不同的事实，不在这里合并。
func (r *PersonRepository) ListPersonCredits(ctx context.Context, personID string, limit int) ([]PersonCredit, error) {
	personID = strings.TrimSpace(personID)
	if personID == "" {
		return []PersonCredit{}, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows := make([]PersonCredit, 0, 16)
	err := r.db.WithContext(ctx).
		Table("media_people AS mp").
		Select(`mp.media_id AS media_id,
			m.title AS title,
			m.poster_url AS poster_url,
			m.year AS year,
			COALESCE(l.type, '') AS media_type,
			mp.role AS character_name,
			mp.job AS job,
			mp.kind AS kind,
			mp.billing_order AS billing_order`).
		Joins("JOIN media AS m ON m.id = mp.media_id").
		Joins("LEFT JOIN libraries AS l ON l.id = m.library_id").
		Where("mp.person_id = ?", personID).
		Where("m.deleted_at IS NULL").
		Order("m.year DESC").
		Order("m.title ASC").
		Order("mp.kind ASC").
		Order("mp.billing_order ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list person credits: %w", err)
	}
	return rows, nil
}

// GetPersonsByIDs 按主键批量取人员行，用于把关系行一次性补成带名字的视图。
//
// 单条查询而不是逐行 GetPersonByID：一条媒体的演职员常有几十人，逐行查会
// 把详情页变成 N+1 次数据库往返。
func (r *PersonRepository) GetPersonsByIDs(ctx context.Context, ids []string) ([]model.Person, error) {
	cleaned := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			cleaned = append(cleaned, id)
		}
	}
	if len(cleaned) == 0 {
		return []model.Person{}, nil
	}
	rows := make([]model.Person, 0, len(cleaned))
	if err := r.db.WithContext(ctx).Where("id IN ?", cleaned).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("get persons by ids: %w", err)
	}
	return rows, nil
}

// FindPersonByName 按名字取一个人：精确 → 前缀 → 包含，逐级放宽。
//
// Emby 的 /Persons/{Name} 与 /Persons/{Name}/Images 把显示名称放在路径里，
// 客户端不会带 id。同名时取 popularity 最高的一行；全部未命中返回 (nil, nil)。
func (r *PersonRepository) FindPersonByName(ctx context.Context, name string) (*model.Person, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	likeOp := likeOperator(r.db)
	pattern := escapeLike(name)
	attempts := []struct {
		where string
		args  []any
	}{
		{"name = ? OR original_name = ?", []any{name, name}},
		{"name " + likeOp + " ? ESCAPE '\\' OR original_name " + likeOp + " ? ESCAPE '\\'", []any{pattern + "%", pattern + "%"}},
		{"name " + likeOp + " ? ESCAPE '\\' OR original_name " + likeOp + " ? ESCAPE '\\'", []any{"%" + pattern + "%", "%" + pattern + "%"}},
	}
	for _, attempt := range attempts {
		var row model.Person
		err := r.db.WithContext(ctx).
			Where(attempt.where, attempt.args...).
			Order("popularity desc").
			Order("name asc").
			First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("find person by name: %w", err)
		}
		return &row, nil
	}
	return nil, nil
}

// FindPersonByNameExact 按名字精确匹配一行人员，用于把本地（Emby / NFO）
// 人员行认领到 TMDb id。
//
// 排序固定为「已有 tmdb id 的行优先、再按 updated_at 倒序」：同一演员在库里
// 可能同时在多行同名人员上出现，调用方拿到的第一行就是最该被当成正主的那个。
// 只做 name = ?，不做模糊匹配——同名不同人（两个「张伟」）不能靠模糊匹配合并。
// 未命中返回 (nil, nil)。
func (r *PersonRepository) FindPersonByNameExact(ctx context.Context, name string) (*model.Person, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	var row model.Person
	err := r.db.WithContext(ctx).
		Where("name = ?", name).
		Order("CASE WHEN tmdb_person_id IS NULL OR tmdb_person_id = 0 THEN 1 ELSE 0 END").
		Order("updated_at desc").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find person by name exact: %w", err)
	}
	return &row, nil
}

// GetPersonByTMDBID 按 TMDb id 查人员行，未找到返回 (nil, nil)。
func (r *PersonRepository) GetPersonByTMDBID(ctx context.Context, tmdbID int64) (*model.Person, error) {
	var row model.Person
	err := r.db.WithContext(ctx).Where("tmdb_person_id = ?", tmdbID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get person by tmdb id: %w", err)
	}
	return &row, nil
}

// GetPersonByID 按主键查人员行，未找到返回 (nil, nil)。
func (r *PersonRepository) GetPersonByID(ctx context.Context, id string) (*model.Person, error) {
	if strings.TrimSpace(id) == "" {
		return nil, nil
	}
	var row model.Person
	err := r.db.WithContext(ctx).Where("id = ?", id).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get person by id: %w", err)
	}
	return &row, nil
}

// FillPersonDetails 把详情接口的结果写进 persons，只补空字段。
//
// 已有值一律保留：详情接口在 zh-CN 下经常返回空 biography，若每次整行覆盖，
// 之前补好的内容就没了。人员行不存在时按 patch 新建一行，空字段保持为空。
func (r *PersonRepository) FillPersonDetails(ctx context.Context, tmdbID int64, patch PersonDetailPatch) (*model.Person, error) {
	if tmdbID <= 0 {
		return nil, errors.New("person: tmdb_person_id 必须大于 0")
	}
	row := &model.Person{
		ID:           uuid.NewString(),
		Name:         strings.TrimSpace(patch.Name),
		OriginalName: strings.TrimSpace(patch.OriginalName),
		TMDBPersonID: tmdbID,
		Source:       model.PersonSourceTMDB,
		ProfileURL:   strings.TrimSpace(patch.ProfileURL),
		Overview:     strings.TrimSpace(patch.Overview),
		Birthday:     strings.TrimSpace(patch.Birthday),
		Deathday:     strings.TrimSpace(patch.Deathday),
		PlaceOfBirth: strings.TrimSpace(patch.PlaceOfBirth),
		Gender:       patch.Gender,
		Popularity:   patch.Popularity,
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "tmdb_person_id"}},
		DoUpdates: clause.Assignments(personDetailAssignments()),
	}).Create(row).Error; err != nil {
		return nil, fmt.Errorf("fill person details: %w", err)
	}
	stored, err := r.GetPersonByTMDBID(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// SetPersonAvatarPath 只回填 avatar_path 一列。
//
// 刻意不用 Save / Updates 整行写：头像下载是后台任务，和简介补全、采集 upsert
// 同时跑，整行更新会把别人刚写进去的 overview / birthday 覆盖回旧值。
func (r *PersonRepository) SetPersonAvatarPath(ctx context.Context, personID, avatarPath string) error {
	personID = strings.TrimSpace(personID)
	if r == nil || r.db == nil || personID == "" {
		return nil
	}
	return r.db.WithContext(ctx).
		Model(&model.Person{}).
		Where("id = ?", personID).
		UpdateColumn("avatar_path", strings.TrimSpace(avatarPath)).Error
}

// ListPersonsMissingAvatar 取「有远程地址但本地还没下载」的人，按热门度降序。
//
// popularity 为 0 的人是 NFO 来源的本地演员（没有 TMDb 数据），排在最后：
// 他们没有 profile_url，本来就不会被这个查询选中。
func (r *PersonRepository) ListPersonsMissingAvatar(ctx context.Context, limit int) ([]model.Person, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	var rows []model.Person
	err := r.db.WithContext(ctx).
		Where("(avatar_path IS NULL OR avatar_path = '') AND profile_url <> ''").
		Order("popularity DESC, updated_at DESC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list persons missing avatar: %w", err)
	}
	return rows, nil
}

// ListMediaCastPersons 取一条媒体 cast 涉及的人员行，按片尾字幕顺序、最多 limit 条。
//
// 刮削写完演职员后用它给这批人下载头像：只处理这一条媒体的人，
// 不做全库扫描（14k 人的全库批量交给 ListPersonsMissingAvatar 分批推进）。
//
// 只取有 profile_url 的人：库里 82% 的人员没有远程地址，带着他们占名额会让
// limit=20 的批次整批空转（实测一部 137 位 cast 的片子只有 9 位有头像地址，
// 前 20 位恰好一个都没有时就一张图都下不到）。
func (r *PersonRepository) ListMediaCastPersons(ctx context.Context, mediaID string, limit int) ([]model.Person, error) {
	mediaID = strings.TrimSpace(mediaID)
	if r == nil || r.db == nil || mediaID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var rows []model.Person
	err := r.db.WithContext(ctx).
		Model(&model.Person{}).
		Joins("JOIN media_people AS mp ON mp.person_id = persons.id").
		Where("mp.media_id = ? AND mp.kind = ?", mediaID, model.MediaPersonKindCast).
		Where("persons.profile_url <> ''").
		Order("mp.billing_order ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list media cast persons: %w", err)
	}
	return rows, nil
}
