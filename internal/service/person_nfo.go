// 本文件是「NFO → 人员库」的入库通道：把 sidecar 里的 <actor>（中文姓名 +
// 中文角色名）写进 persons / media_people。
//
// 为什么需要单独一条通道：TMDb 请求已经带 language=zh-CN，人名是中文（姜武），
// 但 character（角色名）只给英文（Wang Yongzhang）；中文角色名只存在于
// Emby / NFO 灌进来的数据里。两条数据源共用同一张关系表，所以本文件的写入
// 必须同时满足两点：
//   - 幂等：同一份 NFO 扫 N 次，人员行与关系行都不增加；
//   - 不互相清空：绝不用 PruneMediaPeople（它按整媒体的 keep 集合物理删除，
//     会把 TMDb 采集刚写进去的关系一起带走），清理只针对 person.source='local'
//     且本次 NFO 列表里没有的行。
package service

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// SyncLocalPeople 把一条媒体 NFO 里的演员写进 persons / media_people。
//
// actors 是 NFO <actor> 的原样列表（Name 是演员名，Role 是角色名，都可能为空）。
// 写入规则：
//   - NFO 带 <tmdbid> 时先按 TMDb id 查重，再把「按姓名命中或新建」的本地行认领
//     到这个 id，并把 <thumb> 写进 profile_url（见 localPersonForActor）；
//   - 没有 <tmdbid> 时按姓名精确匹配已有人员行就复用（TMDb 采过的姜武、之前 NFO
//     灌过的姜武都算），没命中才新建一行 source='local'、tmdb_person_id 为 NULL
//     的本地人员；
//   - 关系行按 (media_id, person_id, kind=cast, job 为空) 幂等 upsert，
//     Role 走中文优先合并：旧值有中文、新值（NFO 里只写了英文别名）是英文时
//     保留旧值，重扫不会把中文角色名换成英文；
//   - 只新增/更新本次列表里的人，不删除 TMDb 写入的关系；本次列表里已经不存在
//     的本地人员关系另行清理（见函数末尾）。
//
// 返回值的语义与 SyncMediaCredits 一致：Persons 是本轮涉及的演员数（同一人
// 重复出现只算一次），Cast 是写入/更新的 cast 关系行数，Crew 恒为 0——
// NFO 的 <director> / <credits> 不属于本次改动范围。
func (s *PersonSyncService) SyncLocalPeople(ctx context.Context, mediaID string, actors []nfoActor) (PersonSyncResult, error) {
	var res PersonSyncResult
	if s == nil || s.repo == nil {
		return res, nil
	}
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return res, nil
	}
	// 空列表直接空转：没有 NFO 演职员信息不等于「演职员被清空」，此时清理会
	// 把上次写入的本地关系甚至 TMDb 关系一起删掉。
	if len(actors) == 0 {
		return res, nil
	}

	keep := make(map[string]struct{}, len(actors))
	seen := make(map[string]struct{}, len(actors))
	for i, actor := range actors {
		name := strings.TrimSpace(actor.Name)
		if name == "" {
			// 只有 <role> 没有 <name> 的条目在 Kodi NFO 里很常见，没有姓名就
			// 没有人员可落，直接跳过。
			continue
		}
		// 同一份 NFO 偶尔会把同一个人写两遍（不同别名条目）。一个媒体下同一个人
		// 只能有一条 cast 关系，重复条目取先出现的那条，避免后者的空角色名把
		// 前面写好的中文角色名覆盖掉。
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}

		person, err := s.localPersonForActor(ctx, actor)
		if err != nil {
			return res, err
		}
		if err := s.upsertLocalCastRelation(ctx, mediaID, person, strings.TrimSpace(actor.Role), i, keep); err != nil {
			return res, err
		}
		res.Persons++
		res.Cast++
	}

	// NFO 换了演员表（改挂其他片子、删条目）时清掉幽灵关系，但只清本地来源的行：
	// TMDb 采集写入的关系、以及已经被 TMDb 收养（source 改成 tmdb）的行都保留，
	// 两条数据源互不覆盖。
	if _, err := s.repo.DeleteLocalMediaPeopleExcept(ctx, mediaID, keep); err != nil {
		return res, err
	}
	s.log.Debug("同步 NFO 演员完成",
		zap.String("media_id", mediaID),
		zap.Int("persons", res.Persons),
		zap.Int("cast", res.Cast),
	)
	return res, nil
}

// localPeopleBackfillRow 是补采需要的最小媒体字段。
//
// 只取这几列而不是整行 Media：补采要的是「NFO 在哪、按什么规则读」，
// 海报简介这些大字段留在库里。
type localPeopleBackfillRow struct {
	ID            string
	Path          string
	LibraryID     string
	LibraryRootID string
	SeasonNum     int
	EpisodeNum    int
}

// BackfillLocalPeople 给「老库」补本地人员：挑出没有任何 source='local' 关系的
// 可用媒体，重新读一遍 NFO 把 <actor> 灌进 persons / media_people。
//
// 为什么需要它：扫描对「文件没变」的行整条跳过（localMediaScanState），而 NFO
// 演员的入库挂在写库之后的 after 回调上，所以这条通道上线之前就扫完的库一条都
// 补不到，人也不会自己冒出来。这里只负责补一次——补过的行因为已经有本地关系
// 自然落选候选，同一部片不会被重复写。
//
// limit<=0 用默认 100；单次跑完这批就停，不循环到候选清空，避免一次扫描把整库
// 的 NFO 全读一遍。并发固定 2，失败逐条 warn 不中断整批。返回本次真正补到人的
// 媒体条数。
func (s *ScraperService) BackfillLocalPeople(ctx context.Context, limit int) (int, error) {
	if s == nil || s.persons == nil || s.repo == nil || s.repo.Person == nil || s.repo.DB == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = personLocalBackfillLimit
	}
	ids, err := s.repo.Person.ListMediaIDsWithoutLocalPeople(ctx, limit)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	rows := make([]localPeopleBackfillRow, 0, len(ids))
	if err := s.repo.DB.WithContext(ctx).Model(&model.Media{}).
		Select("id, path, library_id, library_root_id, season_num, episode_num").
		Where("id IN ?", ids).
		Find(&rows).Error; err != nil {
		return 0, fmt.Errorf("load media for local people backfill: %w", err)
	}

	sem := make(chan struct{}, personLocalBackfillConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	filled := 0
	for _, row := range rows {
		row := row
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			ok, err := s.backfillLocalPeopleForMedia(ctx, row)
			if err != nil {
				s.log.Warn("补采 NFO 演员失败",
					zap.String("media_id", row.ID),
					zap.String("path", row.Path),
					zap.Error(err))
				return
			}
			if !ok {
				return
			}
			mu.Lock()
			filled++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return filled, nil
}

// backfillLocalPeopleForMedia 读一条媒体的 NFO 并入库，报告是否真的补到了人。
//
// 路径与 seriesLike 的判定必须和扫描器一致（readLocalScanMetadata）：库根优先
// 用 media 自己挂的 library_root，没有就退回 library.Path；剧场版强制按电影读，
// 否则带「(2020)」这类片名的 movie 会被当成剧集去找 tvshow.nfo，永远读不到。
func (s *ScraperService) backfillLocalPeopleForMedia(ctx context.Context, row localPeopleBackfillRow) (bool, error) {
	lib, err := s.repo.Library.FindByID(ctx, row.LibraryID)
	if err != nil {
		return false, fmt.Errorf("find library %s: %w", row.LibraryID, err)
	}
	if lib == nil {
		return false, nil
	}
	rootPath := strings.TrimSpace(lib.Path)
	if row.LibraryRootID != "" {
		root, err := s.repo.Library.FindRootByID(ctx, row.LibraryID, row.LibraryRootID)
		if err != nil {
			return false, fmt.Errorf("find library root %s: %w", row.LibraryRootID, err)
		}
		if root != nil && strings.TrimSpace(root.Path) != "" {
			rootPath = root.Path
		}
	}
	seriesLike := librarySupportsSeasons(lib) || row.SeasonNum > 0 || row.EpisodeNum > 0
	if mediaLooksLikeTheatricalFeature(&model.Media{Path: row.Path}) {
		seriesLike = false
	}
	meta, err := ReadLocalMetadata(row.Path, rootPath, seriesLike)
	if err != nil {
		return false, fmt.Errorf("read local metadata %s: %w", row.Path, err)
	}
	// 没有 NFO（或 NFO 里没有 <actor>）属于正常情况：这条片子就不该有本地人员，
	// 静默跳过，下次扫描它还是候选，最多多读一次文件。
	if meta == nil || len(meta.Actors) == 0 {
		return false, nil
	}
	res, err := s.persons.SyncLocalPeople(ctx, row.ID, meta.Actors)
	if err != nil {
		return false, err
	}
	return res.Cast > 0, nil
}

// localPersonByName 取（或建）一位 NFO 演员对应的人员行。//
// 先按姓名精确匹配：TMDb 已经采过的演员（有 tmdb_person_id）必须复用，否则库里
// 会出现「TMDb 一行 + NFO 一行」两个姜武；同名但没有 TMDb id 的本地行同样复用，
// 这等价于「本地行先建、TMDb 之后收养」的另一半流程。只有完全没命中才新建。
func (s *PersonSyncService) localPersonByName(ctx context.Context, name string) (*model.Person, error) {
	existing, err := s.repo.FindPersonByNameExact(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("find person by name %q: %w", name, err)
	}
	if existing != nil {
		return existing, nil
	}
	created, err := s.repo.CreateLocalPerson(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("create local person %q: %w", name, err)
	}
	return created, nil
}

// localPersonForActor 取（或建）一位 NFO 演员对应的人员行，并尽量绑上 NFO 里的
// <tmdbid> 与 <thumb>。
//
// 没有 <tmdbid> 的老 NFO 走原来那条纯按姓名的路径，行为完全不变。带 <tmdbid>
// 时分三种情况：
//   - 这个 TMDb id 已经有行（上次 NFO 认领的、或 TMDb 采集写入的）→ 直接复用，
//     NFO 的数据不覆盖它；
//   - 名字命中一行「已绑到别的 TMDb id」的本地行 → 可能是同名不同人，不动它，
//     退化为按姓名复用（与老行为一致）；
//   - 其余情况 → 认领到这个 id 并写入头像。
//
// 认领失败（唯一索引被别的行占用、写库报错）不覆盖任何既有绑定，记 debug 后退化
// 为本地人员，绝不中断整批入库。
func (s *PersonSyncService) localPersonForActor(ctx context.Context, actor nfoActor) (*model.Person, error) {
	name := strings.TrimSpace(actor.Name)
	tmdbID := int64(actor.TMDbID)
	if tmdbID <= 0 {
		return s.localPersonByName(ctx, name)
	}
	owner, err := s.repo.GetPersonByTMDBID(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	if owner != nil {
		return owner, nil
	}
	local, err := s.repo.FindPersonByNameExact(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("find person by name %q: %w", name, err)
	}
	switch {
	case local == nil:
		if local, err = s.repo.CreateLocalPerson(ctx, name); err != nil {
			return nil, err
		}
	case local.TMDBPersonID > 0:
		s.log.Debug("NFO 演员同名但已绑定其他 TMDb id，保留原行",
			zap.String("person_id", local.ID),
			zap.Int64("existing_tmdb_person_id", local.TMDBPersonID),
			zap.Int64("nfo_tmdb_person_id", tmdbID))
		return local, nil
	}
	adopted, err := s.adoptActorToTMDB(ctx, local, tmdbID, actor.Thumb)
	if err != nil {
		s.log.Debug("NFO 演员认领 TMDb id 失败，退化为本地人员",
			zap.String("person_id", local.ID),
			zap.Int64("tmdb_person_id", tmdbID),
			zap.Error(err))
		return local, nil
	}
	return adopted, nil
}

// adoptActorToTMDB 把一行 NFO 建的人员认领到 <tmdbid>，并写入 <thumb> 头像。
//
// source 刻意保持 local：这行仍然是「NFO 建的行」，只是补上了身份与头像。
// 补采候选（BackfillMediaPeople）要求「没有任何一行 source='tmdb'」，把 source
// 改成 tmdb 会让还没跑过 TMDb credits 的媒体被当成「已采过」而永远拿不到 crew；
// 等 TMDb credits 真正跑完、写入了 source='tmdb' 的 crew 关系，那部片才落选。
//
// 头像只在 NFO 给了 <thumb> 时写；没给就保留旧值，避免重扫把已有头像清空。
func (s *PersonSyncService) adoptActorToTMDB(ctx context.Context, local *model.Person, tmdbID int64, thumb string) (*model.Person, error) {
	profileURL := s.actorProfileURL(thumb)
	if profileURL == "" {
		profileURL = strings.TrimSpace(local.ProfileURL)
	}
	patch := repository.PersonAdoptPatch{
		TMDBPersonID: tmdbID,
		Source:       model.PersonSourceLocal,
		Name:         local.Name,
		OriginalName: local.OriginalName,
		ProfileURL:   profileURL,
		Overview:     local.Overview,
		KnownFor:     local.KnownFor,
		Gender:       local.Gender,
		Popularity:   local.Popularity,
	}
	stored, err := s.repo.AdoptPersonTMDBID(ctx, local.ID, patch)
	if err != nil {
		return nil, fmt.Errorf("adopt nfo person %s -> tmdb %d: %w", local.ID, tmdbID, err)
	}
	return stored, nil
}

// actorProfileURL 把 NFO <thumb> 归一成可直接下发的头像地址。
//
// 完整 http(s) 地址原样使用；TMDb 的 /abc.jpg 相对路径按仓库既有规则拼图片前缀
// （TMDbProvider.ProfileImageURL）；其他相对路径（例如 ./actor.jpg，指向 NFO
// 同目录的本地图片）无法直接下发，留空交给 TMDb 详情补全。
func (s *PersonSyncService) actorProfileURL(thumb string) string {
	thumb = strings.TrimSpace(thumb)
	if thumb == "" {
		return ""
	}
	lower := strings.ToLower(thumb)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return thumb
	}
	if s.tmdb != nil {
		return strings.TrimSpace(s.tmdb.ProfileImageURL(thumb))
	}
	return ""
}

// upsertLocalCastRelation 写一条 cast 关系行，角色名走中文优先合并并记进 keep。
//
// 写入前读旧行是必须的：TMDb 先写过英文角色名（Wang Yongzhang），NFO 再来写
// 「王永章」时要换成中文；反过来 NFO 写了中文之后 TMDb 重抓写英文，也不能把
// 中文顶掉——这一侧的合并发生在 person_sync.go 的 upsertRelation 里，两处共用
// preferCJK，口径一致。
func (s *PersonSyncService) upsertLocalCastRelation(
	ctx context.Context,
	mediaID string,
	person *model.Person,
	role string,
	order int,
	keep map[string]struct{},
) error {
	job := ""
	mergedRole := role
	existing, err := s.repo.GetMediaPerson(ctx, mediaID, person.ID, model.MediaPersonKindCast, job)
	if err != nil {
		return err
	}
	if existing != nil {
		mergedRole = preferCJK(existing.Role, role)
	}
	rel := &model.MediaPerson{
		MediaID:      mediaID,
		PersonID:     person.ID,
		Kind:         model.MediaPersonKindCast,
		Role:         mergedRole,
		Job:          job,
		Order:        order,
		TMDBPersonID: person.TMDBPersonID,
	}
	if err := s.repo.UpsertMediaPerson(ctx, rel); err != nil {
		return fmt.Errorf("upsert media person (media %s): %w", mediaID, err)
	}
	keep[rel.Key()] = struct{}{}
	return nil
}
