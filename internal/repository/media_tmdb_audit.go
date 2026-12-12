package repository

import "context"

// SharedTMDbIDGroup 是「同一个 tm_db_id 被多条影片共用」的一组统计，
// 用来排查一次错匹配把整片行刷成同一个 id 的事故。
type SharedTMDbIDGroup struct {
	TMDbID      int    `json:"tmdb_id"`
	MediaCount  int64  `json:"media_count"`
	SampleTitle string `json:"sample_title,omitempty"`
}

// SharedTMDbIDGroups 列出「同一 tm_db_id 被超过 minMedia 条电影引用」的组。
//
// 只读审计查询，不接任何路由，也不参与刮削流程：出事时（例如 151 条 media
// 共用同一个 tm_db_id）用它出清单，再决定哪几行需要手动重匹配。
// 电影口径与刮削一致：所在媒体库类型为 movie，且不带季 / 集号。
func (c *Container) SharedTMDbIDGroups(ctx context.Context, minMedia int) ([]SharedTMDbIDGroup, error) {
	if c == nil || c.DB == nil {
		return nil, nil
	}
	if minMedia < 1 {
		minMedia = 1
	}
	var rows []SharedTMDbIDGroup
	err := c.DB.WithContext(ctx).
		Table("media").
		Select("media.tm_db_id AS tmdb_id, COUNT(*) AS media_count, MIN(media.title) AS sample_title").
		Joins("JOIN libraries ON libraries.id = media.library_id").
		Where("media.tm_db_id > 0").
		Where("libraries.type = ?", "movie").
		Where("COALESCE(media.season_num, 0) = 0 AND COALESCE(media.episode_num, 0) = 0").
		Group("media.tm_db_id").
		Having("COUNT(*) > ?", minMedia).
		Order("media_count DESC, media.tm_db_id ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}
