package service

import (
	"os"
	"path/filepath"
	"testing"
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

func TestPersonLocalImagePathFindsFolderInBucket(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "洪", "洪天照-tmdb-62410")
	want := writeFolder(t, dir, "folder.jpg")

	got := PersonLocalImagePath(root, "洪天照")
	if got != want {
		t.Fatalf("PersonLocalImagePath = %q, want %q", got, want)
	}
	if again := PersonLocalImagePath(root, "洪天照"); again != want {
		t.Fatalf("second call = %q, want cached %q", again, want)
	}
}

func TestPersonLocalImagePathDisabledWithoutRoot(t *testing.T) {
	if got := PersonLocalImagePath("", "洪天照"); got != "" {
		t.Fatalf("PersonLocalImagePath with empty root = %q, want empty", got)
	}
}

func TestPersonLocalImagePathReturnsEmptyWhenMissing(t *testing.T) {
	root := t.TempDir()
	if got := PersonLocalImagePath(root, "不存在的人"); got != "" {
		t.Fatalf("PersonLocalImagePath = %q, want empty", got)
	}
	if got := PersonLocalImagePath(root, ""); got != "" {
		t.Fatalf("empty name = %q, want empty", got)
	}
}

// ① 裸名字目录（没有 -tmdb- 后缀）能命中。
func TestPersonLocalImagePathBareNameDirectory(t *testing.T) {
	root := t.TempDir()
	want := writeFolder(t, filepath.Join(root, "示", "示例演员"), "folder.jpg")

	if got := PersonLocalImagePath(root, "示例演员"); got != want {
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

	if got := PersonLocalImagePath(root, "ａｂｃ"); got != want {
		t.Fatalf("normalized match = %q, want %q", got, want)
	}
}

// ④ 回归：-tmdb- 目录与裸目录同时存在时，仍优先取 -tmdb- 那份（既有命中集合不变）。
func TestPersonLocalImagePathPrefersTmdbDirectory(t *testing.T) {
	root := t.TempDir()
	writeFolder(t, filepath.Join(root, "示", "示例演员"), "folder.jpg")
	tmdb := writeFolder(t, filepath.Join(root, "示", "示例演员-tmdb-9527"), "folder.jpg")

	if got := PersonLocalImagePath(root, "示例演员"); got != tmdb {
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
	if got := PersonLocalImagePath(root, "   "); got != "" {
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
