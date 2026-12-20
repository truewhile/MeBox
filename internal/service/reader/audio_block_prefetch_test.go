package reader

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRangeCDN 模拟只认有界 Range 的 B 站 CDN：按请求区间返回 206 + Content-Range，
// 绝不接受开放区间。可注入总长、最大块长、错误与后台并发栅栏。
type fakeRangeCDN struct {
	payload   []byte
	maxChunk  int64 // >0 时把响应区间压到不超过 maxChunk（模拟服务端把块切短）
	onRequest func(start, end int64, active int32)
	failStart int64
	failErr   error

	mu       sync.Mutex
	requests [][2]int64
	active   int32
}

func (f *fakeRangeCDN) fetcher() AudioBlockFetcher {
	return func(start, end int64) (*http.Response, error) {
		if start < 0 || end < start {
			return nil, fmt.Errorf("非法区间 %d-%d", start, end)
		}
		cur := atomic.AddInt32(&f.active, 1)
		defer atomic.AddInt32(&f.active, -1)
		f.mu.Lock()
		f.requests = append(f.requests, [2]int64{start, end})
		f.mu.Unlock()
		if f.onRequest != nil {
			f.onRequest(start, end, cur)
		}
		if f.failStart >= 0 && start == f.failStart {
			return nil, f.failErr
		}
		actualEnd := end
		if f.maxChunk > 0 && start+f.maxChunk-1 < actualEnd {
			actualEnd = start + f.maxChunk - 1
		}
		if actualEnd >= int64(len(f.payload)) {
			actualEnd = int64(len(f.payload)) - 1
		}
		if start > actualEnd {
			return nil, fmt.Errorf("416: 起点 %d 越过对象末尾", start)
		}
		body := append([]byte(nil), f.payload[start:actualEnd+1]...)
		header := make(http.Header)
		header.Set("Content-Type", "audio/mp4")
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, actualEnd, len(f.payload)))
		header.Set("Content-Length", strconv.Itoa(len(body)))
		return &http.Response{
			Status:        "206 Partial Content",
			StatusCode:    http.StatusPartialContent,
			Header:        header,
			Body:          io.NopCloser(bytes.NewReader(body)),
			ContentLength: int64(len(body)),
		}, nil
	}
}

func (f *fakeRangeCDN) requestRanges() [][2]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][2]int64, len(f.requests))
	copy(out, f.requests)
	return out
}

// consumeBlocks 按 DownloadRemoteAudioBlocks / streamBoundedReaderAudio 的节奏顺序消费。
func consumeBlocks(t *testing.T, fetch AudioBlockFetcher, chunk int64) []byte {
	t.Helper()
	var out bytes.Buffer
	var start, total int64
	for {
		if total > 0 && start >= total {
			break
		}
		end := start + chunk - 1
		if total > 0 && end >= total {
			end = total - 1
		}
		resp, err := fetch(start, end)
		if err != nil {
			t.Fatalf("取块 %d-%d 失败: %v", start, end, err)
		}
		crStart, crEnd, crTotal, ok := parseBoundedRangeSpan(resp.Header.Get("Content-Range"))
		if !ok || crStart != start {
			t.Fatalf("Content-Range 不可用: %q", resp.Header.Get("Content-Range"))
		}
		if total == 0 {
			total = crTotal
		}
		data, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("读块 %d-%d 失败: %v", start, end, err)
		}
		if int64(len(data)) != crEnd-crStart+1 {
			t.Fatalf("块 %d-%d 长度 %d，Content-Range 声明 %d", start, crEnd, len(data), crEnd-crStart+1)
		}
		out.Write(data)
		start = crEnd + 1
	}
	return out.Bytes()
}

// TestPrefetchAudioBlocksOverlapsAndPreservesBytes 后续分块必须并发预取，
// 且返回的字节与请求顺序、Content-Range 完全正确。
func TestPrefetchAudioBlocksOverlapsAndPreservesBytes(t *testing.T) {
	payload := []byte("0123456789abcdefghij") // 20 字节 = 5 块
	const chunk = int64(4)
	cdn := &fakeRangeCDN{payload: payload, failStart: -1}
	gate := make(chan struct{})
	var gateOnce sync.Once
	var maxActive int32
	cdn.onRequest = func(start, _ int64, active int32) {
		for {
			prev := atomic.LoadInt32(&maxActive)
			if active <= prev || atomic.CompareAndSwapInt32(&maxActive, prev, active) {
				break
			}
		}
		if start > 0 {
			if active >= 2 {
				gateOnce.Do(func() { close(gate) })
			}
			select {
			case <-gate:
			case <-time.After(2 * time.Second):
			}
		}
	}

	fetch := PrefetchAudioBlocks(cdn.fetcher(), chunk, 2)
	got := consumeBlocks(t, fetch, chunk)

	if !bytes.Equal(got, payload) {
		t.Fatalf("拼出的字节 = %q，期望 %q", got, payload)
	}
	if atomic.LoadInt32(&maxActive) < 2 {
		t.Fatalf("后台预取最大并发 = %d，期望 >= 2（分块仍是串行取）", atomic.LoadInt32(&maxActive))
	}
	want := [][2]int64{{0, 3}, {4, 7}, {8, 11}, {12, 15}, {16, 19}}
	gotRanges := cdn.requestRanges()
	// 后台预取并发发起，请求到达顺序不固定；按区间排序后比较集合与次数。
	sort.Slice(gotRanges, func(i, j int) bool {
		if gotRanges[i][0] != gotRanges[j][0] {
			return gotRanges[i][0] < gotRanges[j][0]
		}
		return gotRanges[i][1] < gotRanges[j][1]
	})
	if len(gotRanges) != len(want) {
		t.Fatalf("上游请求 = %v，期望每块只取一次 %v", gotRanges, want)
	}
	for i := range want {
		if gotRanges[i] != want[i] {
			t.Fatalf("第 %d 次上游请求 = %v，期望 %v（全部 %v）", i, gotRanges[i], want[i], gotRanges)
		}
	}
}

// TestPrefetchAudioBlocksFirstChunkStreamsLiveAndTailIsClamped 首块保持实时返回，
// 尾部按总长截断，后台预取不得越过对象末尾。
func TestPrefetchAudioBlocksFirstChunkStreamsLiveAndTailIsClamped(t *testing.T) {
	payload := []byte("0123456789") // 10 字节：块 0-3、4-7、8-9
	const chunk = int64(4)
	cdn := &fakeRangeCDN{payload: payload, failStart: -1}
	base := cdn.fetcher()

	liveFirst := make(chan *http.Response, 1)
	wrappedBase := func(start, end int64) (*http.Response, error) {
		resp, err := base(start, end)
		if start == 0 {
			liveFirst <- resp
		}
		return resp, err
	}
	fetch := PrefetchAudioBlocks(wrappedBase, chunk, 4)
	first, err := fetch(0, chunk-1)
	if err != nil {
		t.Fatalf("首块失败: %v", err)
	}
	select {
	case live := <-liveFirst:
		if first != live {
			t.Fatal("首块应原样返回上游响应（边下边发），不能被预取缓冲替换")
		}
	default:
		t.Fatal("未捕获首块上游响应")
	}
	_ = first.Body.Close()

	// 首块返回时后台应已开始预取 4-7 与 8-9（不能越界请求 12-15）。
	deadline := time.Now().Add(2 * time.Second)
	for {
		seen := map[[2]int64]bool{}
		for _, r := range cdn.requestRanges() {
			seen[r] = true
		}
		if seen[[2]int64{4, 7}] && seen[[2]int64{8, 9}] {
			if seen[[2]int64{8, 11}] || seen[[2]int64{12, 15}] {
				t.Fatalf("预取越过了对象末尾: %v", cdn.requestRanges())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台未预取后续分块，上游请求 = %v", cdn.requestRanges())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 模拟 streamBoundedReaderAudio：最后一块仍请求 start..start+chunk-1（越过总长）。
	second, err := fetch(4, 7)
	if err != nil {
		t.Fatalf("取第二块失败: %v", err)
	}
	if second.StatusCode != http.StatusPartialContent || second.Header.Get("Content-Length") != "4" {
		t.Fatalf("预取块响应头异常: status=%d headers=%v", second.StatusCode, second.Header)
	}
	body2, _ := io.ReadAll(second.Body)
	_ = second.Body.Close()
	third, err := fetch(8, 11)
	if err != nil {
		t.Fatalf("取尾块失败: %v", err)
	}
	body3, _ := io.ReadAll(third.Body)
	_ = third.Body.Close()
	if third.Header.Get("Content-Range") != "bytes 8-9/10" || third.Header.Get("Content-Length") != "2" {
		t.Fatalf("尾块响应头未按总长截断: %v", third.Header)
	}
	if got := string(body2) + string(body3); got != "456789" {
		t.Fatalf("后两块内容 = %q，期望 456789", got)
	}
}

// TestPrefetchAudioBlocksProbeAndSeekDoNotUseStaleEntries 探测请求不开启预取；
// 改起点（拖动）时丢弃旧预取链，新起点仍返回正确字节。
func TestPrefetchAudioBlocksProbeAndSeekDoNotUseStaleEntries(t *testing.T) {
	payload := []byte("0123456789abcdefghij") // 20 字节
	const chunk = int64(8)
	cdn := &fakeRangeCDN{payload: payload, failStart: -1}
	fetch := PrefetchAudioBlocks(cdn.fetcher(), chunk, 2)

	probe, err := fetch(0, 0)
	if err != nil {
		t.Fatalf("探测失败: %v", err)
	}
	probeBody, _ := io.ReadAll(probe.Body)
	_ = probe.Body.Close()
	if string(probeBody) != "0" {
		t.Fatalf("探测响应 = %q", probeBody)
	}
	time.Sleep(30 * time.Millisecond)
	if ranges := cdn.requestRanges(); len(ranges) != 1 {
		t.Fatalf("探测请求不应触发预取，上游请求 = %v", ranges)
	}

	// 正常起播首块后不消费预取的后续块，直接拖动到 4。
	first, err := fetch(0, 7)
	if err != nil {
		t.Fatalf("取首块失败: %v", err)
	}
	_ = first.Body.Close()
	seeked, err := fetch(4, 11)
	if err != nil {
		t.Fatalf("拖动取块失败: %v", err)
	}
	seekBody, _ := io.ReadAll(seeked.Body)
	_ = seeked.Body.Close()
	if string(seekBody) != "456789ab" {
		t.Fatalf("拖动后内容 = %q，期望 456789ab", seekBody)
	}
	// 拖动后的续块 12-19 应按新链预取或实时取，内容正确。
	rest, err := fetch(12, 19)
	if err != nil {
		t.Fatalf("拖动后续块失败: %v", err)
	}
	restBody, _ := io.ReadAll(rest.Body)
	_ = rest.Body.Close()
	if string(restBody) != "cdefghij" {
		t.Fatalf("拖动后续块内容 = %q，期望 cdefghij", restBody)
	}
}

// TestPrefetchAudioBlocksPropagatesErrorAndRecovers 后台块失败时错误原样延迟返回，
// 调用方重试同一起点会重新实时拉取。
func TestPrefetchAudioBlocksPropagatesErrorAndRecovers(t *testing.T) {
	payload := []byte("01234567")
	const chunk = int64(4)
	noRetry := &NoRetryError{Err: errors.New("ticket rejected")}
	cdn := &fakeRangeCDN{payload: payload, failStart: 4, failErr: noRetry}
	fetch := PrefetchAudioBlocks(cdn.fetcher(), chunk, 1)

	first, err := fetch(0, 3)
	if err != nil {
		t.Fatalf("首块失败: %v", err)
	}
	_ = first.Body.Close()

	_, err = fetch(4, 7)
	if !errors.As(err, &noRetry) {
		t.Fatalf("期望 NoRetryError，实际 %v", err)
	}

	// 重试同一起点：清掉失败状态，重新实时取并成功。
	cdn.mu.Lock()
	cdn.failStart = -1
	cdn.mu.Unlock()
	retry, err := fetch(4, 7)
	if err != nil {
		t.Fatalf("重试失败: %v", err)
	}
	body, _ := io.ReadAll(retry.Body)
	_ = retry.Body.Close()
	if string(body) != "4567" {
		t.Fatalf("重试内容 = %q，期望 4567", body)
	}
}

// TestPrefetchAudioBlocksShortServerChunkStillDeliversAllBytes 服务端把块切得比请求短时，
// 预取计划作废并回退实时取，最终字节流仍完整正确。
func TestPrefetchAudioBlocksShortServerChunkStillDeliversAllBytes(t *testing.T) {
	payload := []byte("0123456789") // 10 字节
	const chunk = int64(4)
	cdn := &fakeRangeCDN{payload: payload, maxChunk: 2, failStart: -1}
	fetch := PrefetchAudioBlocks(cdn.fetcher(), chunk, 2)

	if got := consumeBlocks(t, fetch, chunk); !bytes.Equal(got, payload) {
		t.Fatalf("拼出的字节 = %q，期望 %q", got, payload)
	}
}

func TestParseBoundedRangeSpan(t *testing.T) {
	start, end, total, ok := parseBoundedRangeSpan("bytes 20-29/100")
	if !ok || start != 20 || end != 29 || total != 100 {
		t.Fatalf("解析结果 = %d %d %d %v", start, end, total, ok)
	}
	if _, _, _, ok := parseBoundedRangeSpan("BYTES 0-9/10"); !ok {
		t.Fatal("prefix 应大小写不敏感")
	}
	for _, bad := range []string{
		"",
		"bytes 0-9/*",
		"bytes 0-9",
		"bytes 0-10/10",
		"bytes 9-8/10",
		"bytes */10",
		"items 0-9/10",
	} {
		if _, _, _, ok := parseBoundedRangeSpan(bad); ok {
			t.Errorf("parseBoundedRangeSpan(%q) 应失败", bad)
		}
	}
}
