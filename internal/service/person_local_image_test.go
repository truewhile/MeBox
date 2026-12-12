package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// writeFolder 在 dir 下建一个带 folder.<ext> 的假头像目录，返回封面绝对路径。
func writeFolder(t *testing.T, dir, file string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	abs := filepath.Join(dir, file)
	if err := os.WriteFile(abs, []byte("img"), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
	return abs
}

// resetPersonLocalImageCaches 清掉路径缓存与 id 索引，让每次调用都重新构建，
// 用来验证「重复调用结果一致」而不是靠缓存蒙对。
func resetPersonLocalImageCaches() {
	personLocalImageCache.mu.Lock()
	personLocalImageCache.items = make(map[string]personLocalImageEntry)
	personLocalImageCache.mu.Unlock()

	personLocalAvatarIndexes.mu.Lock()
	personLocalAvatarIndexes.roots = make(map[string]personLocalAvatarIndex)
	personLocalAvatarIndexes.mu.Unlock()
}

func TestPersonLocalImagePathFindsFolderInBucket(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "洪", "洪天照-tmdb-62410")
	want := writeFolder(t, dir, "folder.jpg")

	got := PersonLocalImagePath(root, "洪天照", 0)
	if got != want {
		t.Fatalf("PersonLocalImagePath = %q, want %q", got, want)
	}
	if again := PersonLocalImagePath(root, "洪天照", 0); again != want {
		t.Fatalf("second call = %q, want cached %q", again, want)
	}
}

func TestPersonLocalImagePathDisabledWithoutRoot(t *testing.T) {
	if got := PersonLocalImagePath("", "洪天照", 0); got != "" {
		t.Fatalf("PersonLocalImagePath with empty root = %q, want empty", got)
	}
}

func TestPersonLocalImagePathReturnsEmptyWhenMissing(t *testing.T) {
	root := t.TempDir()
	if got := PersonLocalImagePath(root, "不存在的人", 0); got != "" {
		t.Fatalf("PersonLocalImagePath = %q, want empty", got)
	}
	if got := PersonLocalImagePath(root, "", 0); got != "" {
		t.Fatalf("empty name = %q, want empty", got)
	}
}

// ① 裸名字目录（没有 -tmdb- 后缀）能命中。
func TestPersonLocalImagePathBareNameDirectory(t *testing.T) {
	root := t.TempDir()
	want := writeFolder(t, filepath.Join(root, "示", "示例演员"), "folder.jpg")

	if got := PersonLocalImagePath(root, "示例演员", 0); got != want {
		t.Fatalf("bare dir = %q, want %q", got, want)
	}
}

// ② 裸目录没有 folder 时不命中：只有空壳目录 → 空串；同时存在 -tmdb- 目录 → 落到 tmdb 那份。
func TestPersonLocalImagePathBareDirectoryWithoutFolder(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "示", "示例演员"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if got := findPersonLocalImage(root, "示例演员"); got != "" {
		t.Fatalf("empty bare dir = %q, want empty", got)
	}

	tmdb := writeFolder(t, filepath.Join(root, "示", "示例演员-tmdb-9527"), "folder.png")
	if got := findPersonLocalImage(root, "示例演员"); got != tmdb {
		t.Fatalf("fallback to tmdb = %q, want %q", got, tmdb)
	}
}

// ③ 名字归一化命中：目录 AB C vs person 名 ａｂｃ（全角+大写+空格差异）。
func TestPersonLocalImagePathNormalizedNameMatch(t *testing.T) {
	root := t.TempDir()
	// 桶名仍取 person 名首字的原样/UPPER/lower（personBucketCandidates 未改），
	// 全角 ａ 的小写大写都是它自己，所以桶目录是 ａ。
	want := writeFolder(t, filepath.Join(root, "ａ", "AB C"), "folder.jpeg")

	if got := PersonLocalImagePath(root, "ａｂｃ", 0); got != want {
		t.Fatalf("normalized match = %q, want %q", got, want)
	}
}

// ④ 回归：-tmdb- 目录与裸目录同时存在时，仍优先取 -tmdb- 那份（既有命中集合不变）。
func TestPersonLocalImagePathPrefersTmdbDirectory(t *testing.T) {
	root := t.TempDir()
	writeFolder(t, filepath.Join(root, "示", "示例演员"), "folder.jpg")
	tmdb := writeFolder(t, filepath.Join(root, "示", "示例演员-tmdb-9527"), "folder.jpg")

	if got := PersonLocalImagePath(root, "示例演员", 0); got != tmdb {
		t.Fatalf("priority = %q, want tmdb %q", got, tmdb)
	}
}

// ⑤ 空名字 / 纯空白 / 零宽名字：不命中且不 panic。
func TestFindPersonLocalImageEmptyOrBlankName(t *testing.T) {
	root := t.TempDir()
	writeFolder(t, filepath.Join(root, "x", "x"), "folder.jpg")
	for _, name := range []string{"", "   ", "\u3000\t", "\u200b", "\u200b\u200b"} {
		if got := findPersonLocalImage(root, name); got != "" {
			t.Fatalf("findPersonLocalImage(%q) = %q, want empty", name, got)
		}
	}
	if got := PersonLocalImagePath(root, "   ", 0); got != "" {
		t.Fatalf("PersonLocalImagePath(blank) = %q, want empty", got)
	}
}

// 归一化键本身：全角转半角、丢空白与零宽、小写。
func TestPersonLocalNameKeyNormalizes(t *testing.T) {
	cases := map[string]string{
		"AB C":           "abc",
		"ａｂｃ":            "abc",
		"  张 三  ":        "张三",
		"张\u200b三":       "张三",
		"Ｊｏｈｎ\u3000Doe":  "johndoe",
		"":               "",
		" \u3000\u200b ": "",
	}
	for in, want := range cases {
		if got := personNameKey(in); got != want {
			t.Fatalf("personNameKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// ⑥ id 命中跨桶：目录名是拉丁原名（落在 T 桶），person 名是中文（本该找 汤 桶）。
// 这就是库里 1165 条「名字分桶和目录名对不上、结构上永远匹配不到」的场景。
func TestPersonLocalImagePathByTMDBIDAcrossBuckets(t *testing.T) {
	root := t.TempDir()
	want := writeFolder(t, filepath.Join(root, "T", "Tom Hanks-tmdb-31"), "folder.jpg")

	if got := PersonLocalImagePath(root, "汤姆·汉克斯", 31); got != want {
		t.Fatalf("id across buckets = %q, want %q", got, want)
	}
	// 没有 id 时按名字找：桶是「汤」，拉丁目录在 T 桶，结构上找不到——证明这条以前是漏图。
	resetPersonLocalImageCaches()
	if got := PersonLocalImagePath(root, "汤姆·汉克斯", 0); got != "" {
		t.Fatalf("name-only lookup = %q, want empty (bucket mismatch)", got)
	}
}

// ⑦ id 命中纠正错脸：名字命中的目录带的是另一个 tmdb id，必须落到 id 对应的目录。
func TestPersonLocalImagePathTMDBIDBeatsWrongNameMatch(t *testing.T) {
	root := t.TempDir()
	wrongFace := writeFolder(t, filepath.Join(root, "张", "张三-tmdb-999"), "folder.jpg")
	rightFace := writeFolder(t, filepath.Join(root, "Z", "Zhang San-tmdb-111"), "folder.jpg")

	// 不带 id 时按名字命中错脸——这就是要修的行为。
	if got := PersonLocalImagePath(root, "张三", 0); got != wrongFace {
		t.Fatalf("name-only = %q, want wrong face %q (legacy behaviour)", got, wrongFace)
	}
	resetPersonLocalImageCaches()
	if got := PersonLocalImagePath(root, "张三", 111, "Zhang San"); got != rightFace {
		t.Fatalf("id lookup = %q, want %q", got, rightFace)
	}
}

// ⑧ 同 id 多目录：优先主体与 person 名相等的那个，即使它字典序更靠后。
func TestPersonLocalImagePathTMDBIDPrefersMatchingNameBody(t *testing.T) {
	root := t.TempDir()
	writeFolder(t, filepath.Join(root, "W", "Wang Wu-tmdb-55"), "folder.jpg") // "W" < "王"
	want := writeFolder(t, filepath.Join(root, "王", "王五-tmdb-55"), "folder.jpg")

	if got := PersonLocalImagePath(root, "王五", 55, "Wang Wu"); got != want {
		t.Fatalf("prefer body match = %q, want %q", got, want)
	}
}

// ⑨ 同 id 多目录且主体都不等：按目录字典序取第一个，重复调用（每次重建索引）结果一致。
func TestPersonLocalImagePathTMDBIDDeterministicWhenNoNameBodyMatches(t *testing.T) {
	root := t.TempDir()
	// 故意先建 B 桶再建 A 桶：结果不能跟着创建顺序 / ReadDir 顺序走。
	writeFolder(t, filepath.Join(root, "B", "Bbb-tmdb-56"), "folder.jpg")
	want := writeFolder(t, filepath.Join(root, "A", "Aaa-tmdb-56"), "folder.jpg")

	for i := 0; i < 10; i++ {
		resetPersonLocalImageCaches()
		if got := PersonLocalImagePath(root, "无名氏", 56); got != want {
			t.Fatalf("iteration %d = %q, want stable %q", i, got, want)
		}
	}
}

// ⑩ 无 id（tmdbID=0）时行为与改动前完全一致：-tmdb- 前缀优先，再退裸名字。
func TestPersonLocalImagePathWithoutTMDBIDKeepsLegacyOrder(t *testing.T) {
	root := t.TempDir()
	writeFolder(t, filepath.Join(root, "示", "示例演员"), "folder.jpg")
	tmdb := writeFolder(t, filepath.Join(root, "示", "示例演员-tmdb-9527"), "folder.jpg")

	if got := PersonLocalImagePath(root, "示例演员", 0); got != tmdb {
		t.Fatalf("legacy priority = %q, want %q", got, tmdb)
	}
	resetPersonLocalImageCaches()
	root2 := t.TempDir()
	bare2 := writeFolder(t, filepath.Join(root2, "示", "示例演员"), "folder.jpg")
	if got := PersonLocalImagePath(root2, "示例演员", 0); got != bare2 {
		t.Fatalf("legacy bare = %q, want %q", got, bare2)
	}
}

// ⑪ 索引构建失败：退回名字逻辑仍能命中、不 panic，并且留下降级 debug 日志。
func TestPersonLocalImagePathIndexFailureFallsBackToName(t *testing.T) {
	original := personLocalAvatarIndexBuild
	t.Cleanup(func() { personLocalAvatarIndexBuild = original })

	root := t.TempDir()
	want := writeFolder(t, filepath.Join(root, "张", "张三-tmdb-111"), "folder.jpg")

	personLocalAvatarIndexBuild = func(string) personLocalAvatarIndex {
		return personLocalAvatarIndex{degraded: true, expiresAt: time.Now().Add(time.Minute)}
	}
	resetPersonLocalImageCaches()
	if got := PersonLocalImagePath(root, "张三", 111); got != want {
		t.Fatalf("degraded fallback = %q, want %q", got, want)
	}

	// 恢复真实构建器，再用不存在的根目录：降级、名字逻辑也找不到 → 空串且不 panic，
	// 并写一条 debug。
	personLocalAvatarIndexBuild = original
	core, logs := observer.New(zapcore.DebugLevel)
	previous := zap.L()
	zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(func() { zap.ReplaceGlobals(previous) })

	missing := filepath.Join(t.TempDir(), "不存在的根目录")
	resetPersonLocalImageCaches()
	if got := PersonLocalImagePath(missing, "张三", 111); got != "" {
		t.Fatalf("missing root = %q, want empty", got)
	}
	if n := logs.FilterMessage("person local image index degraded").Len(); n != 1 {
		t.Fatalf("degraded log count = %d, want 1", n)
	}
}
