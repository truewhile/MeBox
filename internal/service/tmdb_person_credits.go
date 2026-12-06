package service

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tmdbPersonRequestInterval 是采集人员数据时的最小请求间隔（串行 4 QPS）。
//
// TMDb 免费 key 的限制是 ~50 req/s，但 MeBox 可能在扫描后批量补全演职员，
// 单机 4 QPS 已经足够快，又不会把别人家的 key 打到 429。
const tmdbPersonRequestInterval = 250 * time.Millisecond

// tmdbPersonDetail 是 /person/{id} 的响应里我们关心的字段。
type tmdbPersonDetail struct {
	ID           int64   `json:"id"`
	Name         string  `json:"name"`
	Biography    string  `json:"biography"`
	Birthday     string  `json:"birthday"`
	Deathday     string  `json:"deathday"`
	PlaceOfBirth string  `json:"place_of_birth"`
	ProfilePath  string  `json:"profile_path"`
	Gender       int     `json:"gender"`
	Popularity   float64 `json:"popularity"`
}

// tmdbRateLimiter 用「上次请求时间 + 固定间隔」做最简单的串行限流。
//
// 持锁期间 sleep，所以同一时刻只有一个请求在飞——这正是我们想要的串行语义：
// 批量补全时不会瞬间并发几十个请求，也就不会撞 TMDb 的 429。
type tmdbRateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	last     time.Time
}

func newTMDbRateLimiter(interval time.Duration) *tmdbRateLimiter {
	return &tmdbRateLimiter{interval: interval}
}

// wait 阻塞到允许发下一个请求，ctx 取消时返回错误。
func (l *tmdbRateLimiter) wait(ctx context.Context) error {
	if l == nil || l.interval <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() {
		if delay := l.interval - time.Since(l.last); delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	l.last = time.Now()
	return nil
}

// fetchPersonDetail 拉取 /person/{id}，用于补全 biography / 生日 / 出生地。
//
// 未配置 API key 时返回 (nil, nil)：采集是可选增强，缺 key 不该让上层失败。
func (t *TMDbProvider) fetchPersonDetail(ctx context.Context, tmdbPersonID int64) (*tmdbPersonDetail, error) {
	if t == nil || t.cfg == nil || tmdbPersonID <= 0 {
		return nil, nil
	}
	apiKey := strings.TrimSpace(t.resolveAPIKey(ctx))
	if apiKey == "" {
		return nil, nil
	}
	q := url.Values{}
	q.Set("api_key", apiKey)
	q.Set("language", "zh-CN")
	var out tmdbPersonDetail
	u := t.resolveBaseURL(ctx) + "/person/" + strconv.FormatInt(tmdbPersonID, 10) + "?" + q.Encode()
	if err := t.getJSON(ctx, u, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
