package repository

import (
	"context"
	"strings"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// MediaPartRow 是归组计算需要的最小列集合（含 part_* 三列）。
//
// 只选这几列：一台大库有几万行，把整行（简介 / 海报 URL / 演职员外键）读出来
// 只为算一个分组键纯属浪费内存。
type MediaPartRow struct {
	ID           string
	Path         string
	RelativePath string
	PartGroup    string
	PartIndex    int
	IsPrimary    bool
	// Year / TMDbID 用来区分「同一部片的分段」和「同名续集」。
	// 例如 Deathly Hallows Part 1/Part 2 文件名只差段号，但 TMDb id 不同。
	Year   int `gorm:"column:year"`
	TMDbID int `gorm:"column:tm_db_id"`
}

// MediaPartUpdate 是一条「归组字段应该改成这样」的指令。
type MediaPartUpdate struct {
	ID        string
	PartGroup string
	PartIndex int
	IsPrimary bool
}

const mediaPartRowColumns = "id, path, relative_path, part_group, part_index, is_primary, year, tm_db_id"

// ListPartRows returns every live media row of a library in the shape needed by
// the part-grouping pass.
func (r *MediaRepository) ListPartRows(ctx context.Context, libraryID string) ([]MediaPartRow, error) {
	rows := make([]MediaPartRow, 0)
	if r == nil || r.db == nil || strings.TrimSpace(libraryID) == "" {
		return rows, nil
	}
	err := r.db.WithContext(ctx).
		Model(&model.Media{}).
		Select(mediaPartRowColumns).
		Where("library_id = ?", libraryID).
		Find(&rows).Error
	return rows, err
}

// ListPartRowsInDirectory returns the live media rows of a library whose path
// starts with the given directory prefix. Used by the incremental ingest path:
// a single new file only needs its own directory regrouped, not the whole
// library.
func (r *MediaRepository) ListPartRowsInDirectory(ctx context.Context, libraryID, dirPrefix string) ([]MediaPartRow, error) {
	rows := make([]MediaPartRow, 0)
	dirPrefix = strings.TrimSpace(dirPrefix)
	if r == nil || r.db == nil || strings.TrimSpace(libraryID) == "" || dirPrefix == "" {
		return rows, nil
	}
	err := r.db.WithContext(ctx).
		Model(&model.Media{}).
		Select(mediaPartRowColumns).
		Where("library_id = ? AND path LIKE ? ESCAPE '\\'", libraryID, escapeLike(dirPrefix)+"%").
		Find(&rows).Error
	return rows, err
}

// ListByPartGroup returns every live row sharing a part group, ordered by the
// on-disk segment number so the detail page lists cd1 → cd2 → cd3.
func (r *MediaRepository) ListByPartGroup(ctx context.Context, libraryID, partGroup string) ([]model.Media, error) {
	rows := make([]model.Media, 0)
	partGroup = strings.TrimSpace(partGroup)
	if r == nil || r.db == nil || partGroup == "" {
		return rows, nil
	}
	q := r.db.WithContext(ctx).Where("part_group = ?", partGroup)
	if strings.TrimSpace(libraryID) != "" {
		q = q.Where("library_id = ?", libraryID)
	}
	err := q.Order("part_index asc, path asc").Find(&rows).Error
	return rows, err
}

// ApplyPartUpdates writes the recomputed grouping fields.
//
// 用 map 更新而不是结构体更新：is_primary=false 是「零值」，结构体更新会把它
// 当成「没设置」跳过，分段就永远留在主段状态。整批放在一个事务里，扫描收尾
// 只提交一次（fsync 一次）。
//
// 用 UpdateColumns 而不是 Updates：归组是纯派生字段的回填，不该顺手把
// updated_at 全库刷新一遍 —— 列表有按 updated_at 排序的口径，一次升级不该
// 让整个库的顺序重排。也不触发钩子（这里没有需要跑的钩子）。
func (r *MediaRepository) ApplyPartUpdates(ctx context.Context, updates []MediaPartUpdate) (int, error) {
	if r == nil || r.db == nil || len(updates) == 0 {
		return 0, nil
	}
	applied := 0
	err := withSQLiteBusyRetry(ctx, func() error {
		applied = 0
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, update := range updates {
				if strings.TrimSpace(update.ID) == "" {
					continue
				}
				if err := tx.Model(&model.Media{}).
					Where("id = ?", update.ID).
					UpdateColumns(map[string]any{
						"part_group": update.PartGroup,
						"part_index": update.PartIndex,
						"is_primary": update.IsPrimary,
					}).Error; err != nil {
					return err
				}
				applied++
			}
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	return applied, nil
}
