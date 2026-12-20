package reader

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// AudioBlockPrefetchConcurrency 有界分块预取窗口：后台同时预取的后续分块数。
//
// 为什么需要：只认有界 Range 的 CDN（B 站 upos 镜像族）一个请求最多取一块
// （默认 1MiB），下载循环又是「取完一块再取下一块」的串行节奏。跨境链路
// RTT 高、丢包时单连接吞吐受拥塞窗口限制，即使服务器端口很大也吃不满；
// 首块之后并行预取几块，用多条连接同时拉，服务端仍按顺序写文件/下发客户端。
const AudioBlockPrefetchConcurrency = 4

type prefetchBlock struct {
	start, end    int64 // 实际响应区间（end 以 Content-Range 为准）
	plannedEnd    int64 // 调度时按总长和块长算出的结尾
	expectedTotal int64
	header        http.Header
	data          []byte
	err           error
	done          chan struct{}
}

// PrefetchAudioBlocks 给按固定块长串行取数的 AudioBlockFetcher 加上后台并发预取。
//
// 约定与现有调用方（DownloadRemoteAudioBlocks、streamBoundedReaderAudio）一致：
// 调用方按 [start, start+chunk-1] 逐块向后取，下一块起点 = 上一块 Content-Range
// 声明的结尾 + 1。首个整块请求原样实时返回（保留首播直通的首块边下边发），
// 从它的 Content-Range 拿到总长后立刻在后台并发预取后续最多 concurrency 块；
// 调用方下一次取块时命中缓存，直接拿到一个 206 响应。探测请求（长度不等于
// chunk）、非 206 响应与不合法 Content-Range 都原样透传、不启用预取。
//
// 预取失败的错误延迟到调用方取那一块时返回，语义与串行时一致；调用方换了
// 起点（拖动/重试）会丢弃预取状态重新开始。返回的 fetcher 只允许串行调用。
func PrefetchAudioBlocks(base AudioBlockFetcher, chunk int64, concurrency int) AudioBlockFetcher {
	if base == nil || chunk <= 0 {
		return base
	}
	if concurrency <= 0 {
		concurrency = AudioBlockPrefetchConcurrency
	}
	p := &audioBlockPrefetcher{
		base:        base,
		chunk:       chunk,
		concurrency: concurrency,
		entries:     map[int64]*prefetchBlock{},
	}
	return p.fetch
}

type audioBlockPrefetcher struct {
	base        AudioBlockFetcher
	chunk       int64
	concurrency int

	mu        sync.Mutex
	active    bool
	total     int64
	nextStart int64 // 下一个待调度的分块起点
	chainNext int64 // 调用方下一次应请求的起点
	slots     int   // 已调度但尚未被调用方取走的块数（在途 + 已缓存）
	entries   map[int64]*prefetchBlock
}

func (p *audioBlockPrefetcher) fetch(start, end int64) (*http.Response, error) {
	length := end - start + 1
	p.mu.Lock()
	if entry, ok := p.entries[start]; ok {
		delete(p.entries, start)
		p.mu.Unlock()
		<-entry.done
		return p.finishPrefetched(start, entry)
	}
	// 没有命中预取块：之前的预取链（如果有）与本次请求的起点不再连续，整条作废。
	p.resetLocked()
	p.mu.Unlock()

	resp, err := p.base(start, end)
	if err != nil || resp == nil {
		return resp, err
	}
	if length != p.chunk || resp.StatusCode != http.StatusPartialContent {
		return resp, nil
	}
	crStart, crEnd, total, ok := parseBoundedRangeSpan(resp.Header.Get("Content-Range"))
	if !ok || crStart != start || crEnd < start || crEnd > end || total <= 0 || crEnd >= total {
		return resp, nil
	}
	p.mu.Lock()
	p.startChainLocked(crEnd+1, total)
	p.mu.Unlock()
	return resp, nil
}

// finishPrefetched 把等待完成的后台分块转成调用方需要的 206 响应。
func (p *audioBlockPrefetcher) finishPrefetched(start int64, entry *prefetchBlock) (*http.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry.err != nil {
		p.resetLocked()
		return nil, entry.err
	}
	// 服务端把块切短属于异常响应：本次照实返回（Content-Range 以响应头为准），
	// 但按固定块长衔接的后续计划作废，下一次调用重新实时取。
	if p.active && start == p.chainNext && entry.end == entry.plannedEnd {
		p.slots--
		if p.slots < 0 {
			p.slots = 0
		}
		p.chainNext = entry.end + 1
		p.scheduleLocked()
	} else {
		p.resetLocked()
	}
	header := entry.header.Clone()
	header.Set("Content-Length", strconv.Itoa(len(entry.data)))
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", http.StatusPartialContent, http.StatusText(http.StatusPartialContent)),
		StatusCode:    http.StatusPartialContent,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(entry.data)),
		ContentLength: int64(len(entry.data)),
	}, nil
}

func (p *audioBlockPrefetcher) resetLocked() {
	p.active = false
	p.total = 0
	p.nextStart = 0
	p.chainNext = 0
	p.slots = 0
	p.entries = map[int64]*prefetchBlock{}
}

func (p *audioBlockPrefetcher) startChainLocked(nextStart, total int64) {
	p.active = true
	p.total = total
	p.nextStart = nextStart
	p.chainNext = nextStart
	p.slots = 0
	p.entries = map[int64]*prefetchBlock{}
	p.scheduleLocked()
}

// scheduleLocked 在窗口未满时继续调度后续分块。调用方持有 p.mu。
func (p *audioBlockPrefetcher) scheduleLocked() {
	if !p.active {
		return
	}
	for p.slots < p.concurrency && p.nextStart < p.total {
		start := p.nextStart
		end := start + p.chunk - 1
		if end >= p.total {
			end = p.total - 1
		}
		if end < start {
			break
		}
		entry := &prefetchBlock{
			start:         start,
			end:           end,
			plannedEnd:    end,
			expectedTotal: p.total,
			done:          make(chan struct{}),
		}
		p.entries[start] = entry
		p.nextStart = end + 1
		p.slots++
		go p.runWorker(entry)
	}
}

// runWorker 后台拉完一块进内存。只写自己持有的 entry，不触碰 prefetcher 状态。
func (p *audioBlockPrefetcher) runWorker(entry *prefetchBlock) {
	defer close(entry.done)
	resp, err := p.base(entry.start, entry.end)
	if err != nil {
		entry.err = err
		return
	}
	if resp == nil || resp.Body == nil {
		entry.err = fmt.Errorf("音源响应为空")
		return
	}
	if resp.StatusCode != http.StatusPartialContent {
		drainAndClose(resp.Body)
		entry.err = fmt.Errorf("音源返回 %d", resp.StatusCode)
		return
	}
	start, end, total, ok := parseBoundedRangeSpan(resp.Header.Get("Content-Range"))
	if !ok || start != entry.start || end < start || end > entry.end || total != entry.expectedTotal {
		drainAndClose(resp.Body)
		entry.err = fmt.Errorf("音源分块区间不可用（%q）", resp.Header.Get("Content-Range"))
		return
	}
	want := end - start + 1
	buf := make([]byte, want)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		drainAndClose(resp.Body)
		entry.err = fmt.Errorf("音频分块不完整（%d-%d）: %w", start, end, err)
		return
	}
	// 读到 EOF 再关闭，让连接回到 keep-alive 池给后面的分块复用。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	entry.end = end
	entry.header = resp.Header.Clone()
	entry.data = buf
}

// parseBoundedRangeSpan 解析 "bytes start-end/total"（只接受明确总长）。
func parseBoundedRangeSpan(v string) (start, end, total int64, ok bool) {
	v = strings.TrimSpace(v)
	const prefix = "bytes "
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return 0, 0, 0, false
	}
	v = strings.TrimSpace(v[len(prefix):])
	slash := strings.IndexByte(v, '/')
	if slash < 0 {
		return 0, 0, 0, false
	}
	span, size := strings.TrimSpace(v[:slash]), strings.TrimSpace(v[slash+1:])
	dash := strings.IndexByte(span, '-')
	if dash <= 0 || dash == len(span)-1 {
		return 0, 0, 0, false
	}
	start, errStart := strconv.ParseInt(strings.TrimSpace(span[:dash]), 10, 64)
	end, errEnd := strconv.ParseInt(strings.TrimSpace(span[dash+1:]), 10, 64)
	total, errTotal := strconv.ParseInt(size, 10, 64)
	if errStart != nil || errEnd != nil || errTotal != nil || start < 0 || end < start || total <= 0 || end >= total {
		return 0, 0, 0, false
	}
	return start, end, total, true
}
