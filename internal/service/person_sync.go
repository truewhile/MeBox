package service

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// PersonSyncService 把 TMDb 的演职员数据落到 persons / media_people。
//
// 只负责采集与持久化，不暴露任何 HTTP 语义；后续 Emby 兼容接口与前端人员页
// 直接读这两张表。所有写入都是幂等的：同一部片重抓 N 次，行数不变。
type PersonSyncService struct {
	cfg     *config.Config
	log     *zap.Logger
	repo    *repository.PersonRepository
	tmdb    *TMDbProvider
	limiter *tmdbRateLimiter
}

// PersonSyncResult 是一次采集的落库统计，便于调用方打日志或断言。
type PersonSyncResult struct {
	Persons int // 本次涉及的人员数（含重复出现）
	Cast    int // 写入/更新的演员关系行数
	Crew    int // 写入/更新的主创关系行数
}

// NewPersonSyncService 构造采集服务。tmdb 由 SetTMDbProvider 注入，
// 与 NewEmbyService().SetTMDbProvider() 的装配方式保持一致。
// repos 或 tmdb 为空时所有方法安全空转，测试与未配置 TMDb 的部署都不需要额外判空。
func NewPersonSyncService(cfg *config.Config, log *zap.Logger, repos *repository.Container) *PersonSyncService {
	if log == nil {
		log = zap.NewNop()
	}
	var personRepo *repository.PersonRepository
	if repos != nil {
		personRepo = repos.Person
	}
	return &PersonSyncService{
		cfg:     cfg,
		log:     log,
		repo:    personRepo,
		limiter: newTMDbRateLimiter(tmdbPersonRequestInterval),
	}
}

// SetTMDbProvider 注入 TMDb 提供者，返回自身以支持链式装配。
func (s *PersonSyncService) SetTMDbProvider(tmdb *TMDbProvider) *PersonSyncService {
	if s != nil {
		s.tmdb = tmdb
	}
	return s
}

// tmdbMainCrewJobSet 是允许进入 media_people 的主创职务（小写比较）。
//
// 只收这四类：导演、编剧、剧本、制片。摄影、配乐、剪辑等先不入库——人员页
// 首屏只需要「谁导的、谁写的、谁演的」，全收会让关系表膨胀十倍。
var tmdbMainCrewJobSet = map[string]struct{}{
	"director":   {},
	"writer":     {},
	"screenplay": {},
	"producer":   {},
}

// SyncMediaCredits 拉取一条媒体的演职员并写入人员与关系行。
//
// 数据来源是 GetDetails 的 append_to_response=credits,aggregate_credits，
// 和刮削元数据共用一次请求。mediaID 是 MeBox 自己的媒体主键（含虚拟 Emby id，
// 所以是字符串）；tmdbID + mediaType 决定请求哪个端点。返回的 error 只代表
// 网络/数据库失败，空 credits 属于正常情况（新片、纪录片），不报错。
func (s *PersonSyncService) SyncMediaCredits(ctx context.Context, mediaID string, tmdbID int, mediaType string) (PersonSyncResult, error) {
	var res PersonSyncResult
	if s == nil || s.repo == nil || s.tmdb == nil {
		return res, nil
	}
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" || tmdbID <= 0 {
		return res, nil
	}
	// 没配 key 是正常部署状态：静默跳过，不向上层抛错。
	if !s.tmdb.hasTMDbKey(ctx) {
		return res, nil
	}
	if err := s.limiter.wait(ctx); err != nil {
		return res, fmt.Errorf("wait tmdb rate limiter: %w", err)
	}
	details, err := s.tmdb.GetDetails(ctx, tmdbID, mediaType)
	if err != nil {
		return res, fmt.Errorf("fetch tmdb details %d: %w", tmdbID, err)
	}

	keep := make(map[string]struct{}, 32)
	credits := details.Credits
	if credits != nil {
		for _, cast := range credits.Cast {
			if cast.ID <= 0 || strings.TrimSpace(cast.Name) == "" {
				continue
			}
			person := s.personFromCredit(int64(cast.ID), cast.Name, cast.ProfilePath, cast.KnownForDepartment, cast.Gender, cast.Popularity)
			role := strings.TrimSpace(cast.Character)
			if role == "" {
				// tv 的 aggregate_credits 把角色名放在 roles[] 里。
				for _, item := range cast.Roles {
					if role = strings.TrimSpace(item.Character); role != "" {
						break
					}
				}
			}
			if err := s.upsertRelation(ctx, mediaID, person, model.MediaPersonKindCast, role, "", "", cast.Order, keep); err != nil {
				return res, err
			}
			res.Persons++
			res.Cast++
		}

		for _, crew := range credits.Crew {
			if crew.ID <= 0 || strings.TrimSpace(crew.Name) == "" {
				continue
			}
			jobs := mainCrewJobs(crew)
			if len(jobs) == 0 {
				continue
			}
			person := s.personFromCredit(int64(crew.ID), crew.Name, crew.ProfilePath, crew.KnownForDepartment, crew.Gender, crew.Popularity)
			for _, job := range jobs {
				if err := s.upsertRelation(ctx, mediaID, person, model.MediaPersonKindCrew, "", job, strings.TrimSpace(crew.Department), 0, keep); err != nil {
					return res, err
				}
				res.Crew++
			}
			res.Persons++
		}
	}

	// 重抓后演职员可能变短（换角、TMDb 修数据），清掉不在 keep 里的旧关系。
	if err := s.repo.PruneMediaPeople(ctx, mediaID, keep); err != nil {
		return res, err
	}
	s.log.Debug("同步演职员完成",
		zap.String("media_id", mediaID),
		zap.Int("tmdb_id", tmdbID),
		zap.Int("cast", res.Cast),
		zap.Int("crew", res.Crew),
	)
	return res, nil
}

// upsertRelation 先按 tmdb_person_id upsert 人员行，再写关系行，并把幂等键
// 记进 keep 供 PruneMediaPeople 清理旧关系。
//
// 角色名走中文优先合并：关系行里旧值有中文、新值（TMDb 的 character）是英文时
// 保留旧值，避免重抓把 Emby / NFO 写进来的「王永章」换成「Wang Yongzhang」。
func (s *PersonSyncService) upsertRelation(
	ctx context.Context,
	mediaID string,
	person *model.Person,
	kind, role, job, department string,
	order int,
	keep map[string]struct{},
) error {
	stored, err := s.upsertPerson(ctx, person)
	if err != nil {
		return fmt.Errorf("upsert person %d: %w", person.TMDBPersonID, err)
	}
	job = strings.TrimSpace(job)
	mergedRole := strings.TrimSpace(role)
	if mergedRole != "" {
		existing, err := s.repo.GetMediaPerson(ctx, mediaID, stored.ID, kind, job)
		if err != nil {
			return err
		}
		if existing != nil {
			mergedRole = preferCJK(existing.Role, mergedRole)
		}
	}
	rel := &model.MediaPerson{
		MediaID:      mediaID,
		PersonID:     stored.ID,
		Kind:         kind,
		Role:         mergedRole,
		Job:          job,
		Department:   strings.TrimSpace(department),
		Order:        order,
		TMDBPersonID: stored.TMDBPersonID,
	}
	if err := s.repo.UpsertMediaPerson(ctx, rel); err != nil {
		return fmt.Errorf("upsert media person (media %s): %w", mediaID, err)
	}
	keep[rel.Key()] = struct{}{}
	return nil
}

// upsertPerson 落库人员行，并在必要时把同名的本地行「收养」为这个 TMDb id。
//
// 库里同一演员常常有两行：一行来自 Emby / NFO（tmdb_person_id 为空，名字是中文），
// 一行来自 TMDb 采集（有 tmdb id）。不收养就会永久重复，人员页出现两个姜武。
// 规则：
//   - 已有同 tmdb id 的行 → 照常 upsert，字段合并口径不变；
//   - 精确同名、且那行没有 tmdb id → 收养（合并成一行）；
//   - 精确同名、但那行已有别的 tmdb id → 不合并，按新行插入（可能是同名不同人）。
func (s *PersonSyncService) upsertPerson(ctx context.Context, person *model.Person) (*model.Person, error) {
	stored, err := s.repo.GetPersonByTMDBID(ctx, person.TMDBPersonID)
	if err != nil {
		return nil, err
	}
	if stored != nil {
		return s.repo.UpsertPerson(ctx, person)
	}
	local, err := s.repo.FindPersonByNameExact(ctx, person.Name)
	if err != nil {
		return nil, err
	}
	if local == nil || local.TMDBPersonID != 0 {
		return s.repo.UpsertPerson(ctx, person)
	}
	return s.adoptLocalPerson(ctx, local, person)
}

// adoptLocalPerson 把命中同名的本地人员行认领为当前 TMDb 人员。
//
// 合并口径是中文优先：人名取 preferCJK，原名 / 简介 / 知名作品只在本地为空时
// 才用 TMDb 的值，头像、性别、热度同理只补空——本地那行往往是 Emby 灌进来的
// 完整中文数据，不能被 TMDb 在 zh-CN 下的空字段清掉。
func (s *PersonSyncService) adoptLocalPerson(ctx context.Context, local, incoming *model.Person) (*model.Person, error) {
	patch := repository.PersonAdoptPatch{
		TMDBPersonID: incoming.TMDBPersonID,
		Source:       incoming.Source,
		Name:         preferCJK(local.Name, incoming.Name),
		OriginalName: preferCJKIfEmpty(local.OriginalName, incoming.OriginalName),
		Overview:     preferCJKIfEmpty(local.Overview, incoming.Overview),
		ProfileURL:   strings.TrimSpace(local.ProfileURL),
		KnownFor:     preferCJKIfEmpty(local.KnownFor, incoming.KnownFor),
		Gender:       local.Gender,
		Popularity:   local.Popularity,
	}
	if patch.Name == "" {
		// name 是 not null 列，精确匹配命中的行理论上一定有值，这里只做兜底。
		patch.Name = strings.TrimSpace(incoming.Name)
	}
	if patch.ProfileURL == "" {
		patch.ProfileURL = strings.TrimSpace(incoming.ProfileURL)
	}
	if patch.Gender <= 0 {
		patch.Gender = incoming.Gender
	}
	if patch.Popularity <= 0 {
		patch.Popularity = incoming.Popularity
	}
	stored, err := s.repo.AdoptPersonTMDBID(ctx, local.ID, patch)
	if err != nil {
		return nil, fmt.Errorf("adopt person %s: %w", local.ID, err)
	}
	s.log.Debug("收养同名本地人员行",
		zap.String("person_id", local.ID),
		zap.Int64("tmdb_person_id", incoming.TMDBPersonID),
	)
	return stored, nil
}

// personFromCredit 把 credits 成员转成人员行。credits 能给的字段只有这些，
// biography / 生日等由 EnrichPerson 走 /person/{id} 补。
func (s *PersonSyncService) personFromCredit(id int64, name, profilePath, knownFor string, gender int, popularity float64) *model.Person {
	profilePath = strings.TrimSpace(profilePath)
	return &model.Person{
		Name:         strings.TrimSpace(name),
		TMDBPersonID: id,
		Source:       model.PersonSourceTMDB,
		ProfileURL:   s.tmdb.ProfileImageURL(profilePath),
		KnownFor:     strings.TrimSpace(knownFor),
		Gender:       gender,
		Popularity:   popularity,
	}
}

// mainCrewJobs 返回该 crew 成员命中的主创职务；没有命中返回 nil。
//
// movie 的 credits 用顶层 job，tv 的 aggregate_credits 用 jobs[]；两处合并去重
// 后只保留 Director/Writer/Screenplay/Producer，其余职务一律不入库。
func mainCrewJobs(crew TMDbCreditCrew) []string {
	raw := make([]string, 0, 1+len(crew.Jobs))
	if job := strings.TrimSpace(crew.Job); job != "" {
		raw = append(raw, job)
	}
	for _, item := range crew.Jobs {
		if job := strings.TrimSpace(item.Job); job != "" {
			raw = append(raw, job)
		}
	}
	raw = deduplicateNonEmpty(raw)

	jobs := make([]string, 0, len(raw))
	for _, job := range raw {
		if _, ok := tmdbMainCrewJobSet[strings.ToLower(job)]; ok {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

// CountMediaPeople 返回一条媒体已入库的关系行数，采集前判空用。
//
// 用独立的 count 查询而不是 ListMediaPeople：批量补采时只想知道「有没有」，
// 把几十行带 role / job 的关系行整行拉出来纯属浪费。
func (s *PersonSyncService) CountMediaPeople(ctx context.Context, mediaID string) (int64, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	return s.repo.CountMediaPeople(ctx, mediaID)
}

// EnrichPerson 用 /person/{id} 补全人员详情，只填空字段。
//
// TMDb 的 zh-CN biography 经常为空，重复采集不能把之前补好的内容清掉；
// 需要整段覆盖时先清该行的对应字段再补（或走独立的刷新流程）。
func (s *PersonSyncService) EnrichPerson(ctx context.Context, tmdbPersonID int64) (*model.Person, error) {
	if s == nil || s.repo == nil || s.tmdb == nil || tmdbPersonID <= 0 {
		return nil, nil
	}
	if err := s.limiter.wait(ctx); err != nil {
		return nil, fmt.Errorf("wait tmdb rate limiter: %w", err)
	}
	detail, err := s.tmdb.fetchPersonDetail(ctx, tmdbPersonID)
	if err != nil {
		return nil, fmt.Errorf("fetch tmdb person %d: %w", tmdbPersonID, err)
	}
	if detail == nil {
		return nil, nil
	}
	profilePath := strings.TrimSpace(detail.ProfilePath)
	patch := repository.PersonDetailPatch{
		Name:         detail.Name,
		ProfileURL:   s.tmdb.ProfileImageURL(profilePath),
		Overview:     detail.Biography,
		Birthday:     detail.Birthday,
		Deathday:     detail.Deathday,
		PlaceOfBirth: detail.PlaceOfBirth,
		Gender:       detail.Gender,
		Popularity:   detail.Popularity,
	}
	person, err := s.repo.FillPersonDetails(ctx, tmdbPersonID, patch)
	if err != nil {
		return nil, fmt.Errorf("fill person details %d: %w", tmdbPersonID, err)
	}
	return person, nil
}

// EnrichMediaPeople 为一条媒体的演职员批量补全详情，limit<=0 表示不限。
//
// 简介和生日都已有值的人直接跳过：补全是可选的锦上添花，不值得为每个演员
// 都发一次请求。单个失败只记日志，不中断整批。
func (s *PersonSyncService) EnrichMediaPeople(ctx context.Context, mediaID string, limit int) (int, error) {
	if s == nil || s.repo == nil || s.tmdb == nil {
		return 0, nil
	}
	mediaID = strings.TrimSpace(mediaID)
	rows, err := s.repo.ListMediaPeople(ctx, mediaID)
	if err != nil {
		return 0, fmt.Errorf("list media people %s: %w", mediaID, err)
	}
	seen := make(map[int64]struct{}, len(rows))
	enriched := 0
	for _, row := range rows {
		if limit > 0 && enriched >= limit {
			break
		}
		id := row.TMDBPersonID
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		person, err := s.repo.GetPersonByTMDBID(ctx, id)
		if err != nil {
			return enriched, err
		}
		if person != nil && strings.TrimSpace(person.Overview) != "" && strings.TrimSpace(person.Birthday) != "" {
			continue
		}
		if _, err := s.EnrichPerson(ctx, id); err != nil {
			s.log.Warn("补全人员详情失败",
				zap.String("media_id", mediaID),
				zap.Int64("tmdb_person_id", id),
				zap.Error(err),
			)
			continue
		}
		enriched++
	}
	return enriched, nil
}
