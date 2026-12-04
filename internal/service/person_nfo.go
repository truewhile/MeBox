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

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

// SyncLocalPeople 把一条媒体 NFO 里的演员写进 persons / media_people。
//
// actors 是 NFO <actor> 的原样列表（Name 是演员名，Role 是角色名，都可能为空）。
// 写入规则：
//   - 姓名精确匹配已有人员行就复用（TMDb 采过的姜武、之前 NFO 灌过的姜武都算），
//     没命中才新建一行 source='local'、tmdb_person_id 为 NULL 的本地人员；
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

		person, err := s.localPersonByName(ctx, name)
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

// localPersonByName 取（或建）一位 NFO 演员对应的人员行。
//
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
