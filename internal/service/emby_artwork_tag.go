package service

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本地条目的图片标签（Emby ImageTag / PrimaryImageTag）。
//
// 客户端把图片按 (URL, ImageTag) 缓存：tag 不变就永远复用自己缓存的那张。
// 早先本地条目的 tag 直接用条目 ID（恒定值），于是海报文件换了客户端也不刷新，
// 用户必须手动清缓存。这里改成「内容指纹」：条目 ID + 海报源（绝对路径 +
// 文件修改时间 + 文件大小）的短哈希。同一张图 → tag 稳定；换图 → tag 变化。
//
// 远程（http(s) / 远端 Emby）条目没有本地文件元数据，一律退化为原来的标签
// （条目 ID 或远端 tag），既不引入网络请求，也不改变原有行为。
const (
	// artworkTagCacheTTL 缓存「海报文件 → 指纹」。列表一页 20~100 条，每条都要
	// 一个 tag；首次 stat 之后在这个窗口内直接命中缓存，热路径不碰磁盘。
	// 换图的生效延迟即这个窗口，2 分钟对图片缓存足够。
	artworkTagCacheTTL = 2 * time.Minute
	// artworkTagCacheLimit 超过就整体丢弃，避免长跑进程无界增长。
	// 4000 在「单库 3000+ 张卡 + 其它库」的规模下会被浏览一遍就撑满，
	// 于是整表清空、之后每张卡重新 os.Stat 一次（热页的磁盘开销在这里）。
	// 20000 条约 4 MB，够覆盖全部卡片，仍然有界。
	artworkTagCacheLimit = 20000
	// artworkTagHashLen 是十六进制指纹长度（8 位 = 32 bit），客户端只做字符串
	// 比较，够用且和 libraryCoverTag 的取值风格一致。
	artworkTagHashLen = 8
)

var artworkTagCache = struct {
	mu    sync.Mutex
	items map[string]artworkTagEntry
}{items: make(map[string]artworkTagEntry)}

// artworkTagEntry 是一条缓存：fingerprint 为空串表示「读不到本地元数据」，
// 同样缓存起来，避免对不存在/不可读的路径反复 stat。
type artworkTagEntry struct {
	fingerprint string
	expiresAt   time.Time
}

func cachedArtworkFingerprint(rawPath string) (string, bool) {
	artworkTagCache.mu.Lock()
	defer artworkTagCache.mu.Unlock()
	entry, ok := artworkTagCache.items[rawPath]
	if !ok || time.Now().After(entry.expiresAt) {
		if ok {
			delete(artworkTagCache.items, rawPath)
		}
		return "", false
	}
	return entry.fingerprint, true
}

func rememberArtworkFingerprint(rawPath, fingerprint string) {
	artworkTagCache.mu.Lock()
	defer artworkTagCache.mu.Unlock()
	if len(artworkTagCache.items) > artworkTagCacheLimit {
		artworkTagCache.items = make(map[string]artworkTagEntry)
	}
	artworkTagCache.items[rawPath] = artworkTagEntry{
		fingerprint: fingerprint,
		expiresAt:   time.Now().Add(artworkTagCacheTTL),
	}
}

// artworkContentTag 把「实际下发的海报源」编译成客户端缓存用的 ImageTag。
//
//	fallback —— 读不到本地文件元数据时原样返回的标签（通常是条目 ID 或远端 tag）
//	raw      —— ImageURL 会返回的那个值（本地绝对路径、http(s) 地址、cloud:// …）
//
// 规则：
//   - raw 为空 → 返回空串，调用方据此「不广告 ImageTags.Primary」；
//   - 本地图片文件 → fallback + "-" + 8 位十六进制内容指纹；
//   - 其它（远程地址、cloud://、文件读不到）→ fallback（保持旧行为，不发网络请求）。
func artworkContentTag(fallback, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	fingerprint, ok := artworkFileFingerprint(raw)
	if !ok || fingerprint == "" {
		return fallback
	}
	if fallback == "" {
		return fingerprint
	}
	return fallback + "-" + fingerprint
}

// artworkFileFingerprint 返回本地海报文件的内容指纹。
//
// 指纹输入是「绝对路径 + mtime（纳秒）+ size」：路径相同但文件被替换、被改时间
// 都会产生不同的值；同一个文件重复计算永远相同，所以客户端的缓存判断是可靠的。
// 非本地路径、stat 失败、目标是目录都返回 ok=false，调用方回退到 fallback。
//
// 缓存按「原始路径字符串」命中（库里存的路径每次一致），命中时连 filepath.Abs
// 都不用做，热路径只剩一次 map 查找。
func artworkFileFingerprint(raw string) (string, bool) {
	if !isLocalImagePath(raw) {
		return "", false
	}
	if fingerprint, ok := cachedArtworkFingerprint(raw); ok {
		return fingerprint, fingerprint != ""
	}
	absPath, err := filepath.Abs(filepath.Clean(raw))
	if err != nil {
		rememberArtworkFingerprint(raw, "")
		return "", false
	}
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		rememberArtworkFingerprint(raw, "")
		return "", false
	}
	sum := sha256.Sum256([]byte(absPath + "\x00" +
		strconv.FormatInt(info.ModTime().UnixNano(), 10) + "\x00" +
		strconv.FormatInt(info.Size(), 10)))
	fingerprint := hex.EncodeToString(sum[:])[:artworkTagHashLen]
	rememberArtworkFingerprint(raw, fingerprint)
	return fingerprint, true
}

// mediaArtworkTag 返回本地媒体条目的主图 ImageTag。
//
// artwork 传的是 mediaPrimaryArtwork 的结果（分集是剧照、电影是海报），保证 tag
// 跟着「真正下发的那张图」走。没有图时返回空串（不广告 Primary）。
func mediaArtworkTag(mediaID, artwork string) string {
	return artworkContentTag(mediaID, artwork)
}

// seriesArtworkTag 返回剧集分组主图的 ImageTag。
//
// fallback 保留原有的 embyVirtualImageTag 行为（虚拟 series ID 带 -p2 后缀），
// 这样「规则调整强制刷新」的老机制不变；海报是本地文件时再拼上内容指纹。
func seriesArtworkTag(group embySeriesGroup) string {
	if group.PosterURL == "" {
		return ""
	}
	return artworkContentTag(embyVirtualImageTag(group.ID, embyVirtualPrimaryTagSuffix), group.PosterURL)
}

// seasonArtworkTag 返回季主图的 ImageTag（海报与所属剧共用同一张）。
func seasonArtworkTag(season embySeasonGroup) string {
	if season.Series.PosterURL == "" {
		return ""
	}
	return artworkContentTag(embyVirtualImageTag(season.ID, embyVirtualPrimaryTagSuffix), season.Series.PosterURL)
}

// seasonSeriesArtworkTag 返回季 payload 里 SeriesPrimaryImageTag 用的值
// （指向所属剧的那张海报）。
func seasonSeriesArtworkTag(season embySeasonGroup) string {
	if season.Series.PosterURL == "" {
		return ""
	}
	return artworkContentTag(embyVirtualImageTag(season.Series.ID, embyVirtualPrimaryTagSuffix), season.Series.PosterURL)
}
