// 本文件给「演职员补采」加一层失败退避与空结果冷却。
//
// 背景：BackfillMediaPeople 每轮扫描都挑「已匹配、但没有 media_people 的行」。
// 拉 credits 失败只记 warn、TMDb 条目本身就是 0 演职员时也不留任何痕迹，这两类行
// 永远满足挑选条件，于是每轮扫描重复打同一个 TMDb id（一部剧几十集共用一个条目时
// 更夸张：几十条候选行各发一次请求），白占限流配额，还把同一批里的正常条目挤出去。
//
// 取舍：状态放内存，不落库。
//   - 它只是「省配额」的提示，不是数据正确性的一部分：进程重启后每部失败的剧最多
//     重打一次，代价有界；补采条件仍然是 NOT EXISTS(media_people)，「补过的不重复补」
//     完全不受影响。
//   - 落 settings 表要么每部剧一个 key（把管理端设置页刷满），要么整表一个 JSON
//     （Get + Set 不是原子操作，多批并发会互相覆盖），两者都比内存态更差。
//   - key 用 (tmdbID, mediaType) 而不是 media_id：真正被限流的是「一次 TMDb 请求」，
//     一部剧的所有集共用同一个条目，按条目记录才能一次挡住整部剧。
//
// 冷却到期后记录自动失效（ready 返回 true），该条目重新进入补采候选。
package service

import (
	"sync"
	"time"
)

const (
	// personCreditsFailureBase 是首次失败后的退避时长，之后按 2 倍递增。
	// 拉 credits 失败多半是超时 / 上游抖动，10 分钟足够让一次抖动过去。
	personCreditsFailureBase = 10 * time.Minute
	// personCreditsFailureMax 是退避上限：连续失败也不会超过这个间隔。
	personCreditsFailureMax = 6 * time.Hour
	// personCreditsEmptyCooldown 是「TMDb 条目演职员为空」的冷却时长。
	// 空结果多半长期为空，但新片补数据和 TMDb 修数据都发生过，所以只冷却、不拉黑。
	personCreditsEmptyCooldown = 24 * time.Hour
	// personCreditsAttemptTTL 是「一次采集正在跑」的占用时长：同一部剧的多集落进
	// 同一批候选时只发一次请求；进程被 kill 也不会占住太久。
	personCreditsAttemptTTL = 5 * time.Minute
	// personCreditsBackoffRetain 之后清掉早已过期的记录：条目的媒体被删库后
	// 内存里不该永久留着它。
	personCreditsBackoffRetain = 7 * 24 * time.Hour
)

// personCreditsKey 是退避/冷却的最小单位：一次 TMDb 演职员请求。
type personCreditsKey struct {
	tmdbID    int
	mediaType string
}

// personCreditsBackoffEntry 是一条记录的当前状态。
//
// failures 只统计「请求失败」：空结果走独立的固定冷却，不参与指数递增。
type personCreditsBackoffEntry struct {
	failures int
	nextTry  time.Time
}

// personCreditsBackoff 记录「最近失败 / 最近空结果」的 TMDb 条目，避免重复打同一个 id。
//
// 所有方法都允许 nil 接收者（返回「可以试」），这样未装配该状态的实例行为与改动前一致。
type personCreditsBackoff struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[personCreditsKey]personCreditsBackoffEntry
}

// newPersonCreditsBackoff 构造空的退避表。
func newPersonCreditsBackoff() *personCreditsBackoff {
	return &personCreditsBackoff{now: time.Now, entries: make(map[personCreditsKey]personCreditsBackoffEntry)}
}

// ready 报告该条目当前是否可以重试（没有记录、或冷却已到期）。
func (b *personCreditsBackoff) ready(key personCreditsKey) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entry, ok := b.entries[key]
	if !ok {
		return true
	}
	return !b.now().Before(entry.nextTry)
}

// claim 是 ready 的「占位」版本：可以试时顺手写下「正在跑」的占用，返回 true。
//
// 批量补采靠它去重：同一部剧的多条候选行里，第一条占位成功，其余几条直接落选。
func (b *personCreditsBackoff) claim(key personCreditsKey) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	entry := b.entries[key]
	if now.Before(entry.nextTry) {
		return false
	}
	entry.nextTry = now.Add(personCreditsAttemptTTL)
	b.entries[key] = entry
	return true
}

// recordFailure 记一次请求失败，返回本次的退避时长（调用方打日志用）。
func (b *personCreditsBackoff) recordFailure(key personCreditsKey) time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entry := b.entries[key]
	entry.failures++
	delay := failureBackoffLocked(entry.failures)
	entry.nextTry = b.now().Add(delay)
	b.entries[key] = entry
	return delay
}

// recordEmpty 记一次「TMDb 条目没有演职员」，进入固定冷却。
func (b *personCreditsBackoff) recordEmpty(key personCreditsKey) time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries[key] = personCreditsBackoffEntry{nextTry: b.now().Add(personCreditsEmptyCooldown)}
	return personCreditsEmptyCooldown
}

// recordSuccess 清掉记录：采到人了就不再需要退避。
func (b *personCreditsBackoff) recordSuccess(key personCreditsKey) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.entries, key)
}

// prune 清掉过期很久的记录，避免删库后内存里留垃圾。
func (b *personCreditsBackoff) prune() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for key, entry := range b.entries {
		if now.Sub(entry.nextTry) > personCreditsBackoffRetain {
			delete(b.entries, key)
		}
	}
}

// failureBackoffLocked 按连续失败次数算退避：base、2×base、4×base…… 封顶 max。
func failureBackoffLocked(failures int) time.Duration {
	delay := personCreditsFailureBase
	for i := 1; i < failures && delay < personCreditsFailureMax; i++ {
		delay *= 2
	}
	if delay > personCreditsFailureMax {
		delay = personCreditsFailureMax
	}
	return delay
}
