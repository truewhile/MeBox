package service

import (
	"os"
	"path/filepath"
	"testing"
)

func writePhotoTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestMediaPhotoFilesReturnsEmptyWhenDirectoryMissing 守住「目录不存在 → 空数组，
// 不报错」这条：剧照缺失不能让详情页 500。
func TestMediaPhotoFilesReturnsEmptyWhenDirectoryMissing(t *testing.T) {
	dir := t.TempDir()
	photos := MediaPhotoFiles(filepath.Join(dir, "Movie.mkv"))
	if len(photos) != 0 {
		t.Fatalf("photos = %d, want 0", len(photos))
	}
	if photos == nil {
		t.Fatal("photos must be an empty slice, not nil")
	}
}

// TestMediaPhotoFilesOrdersSiblingFirstThenNaturalFanart 覆盖两件事：
// 同目录 <stem>-fanart.jpg 排最前；extrafanart 按自然序（fanart2 在 fanart10 前）。
func TestMediaPhotoFilesOrdersSiblingFirstThenNaturalFanart(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "Movie.2024.mkv")
	if err := os.WriteFile(mediaPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePhotoTestFile(t, filepath.Join(dir, "Movie.2024-fanart.jpg"))
	for _, name := range []string{"fanart10.jpg", "fanart2.jpg", "fanart1.jpg", "notes.txt"} {
		writePhotoTestFile(t, filepath.Join(dir, "extrafanart", name))
	}

	photos := MediaPhotoFiles(mediaPath)
	names := make([]string, 0, len(photos))
	for _, photo := range photos {
		names = append(names, photo.Name)
	}
	want := []string{"Movie.2024-fanart.jpg", "fanart1.jpg", "fanart2.jpg", "fanart10.jpg"}
	if len(names) != len(want) {
		t.Fatalf("photo names = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("photo names = %v, want %v", names, want)
		}
	}
	// 路径必须落在媒体目录内的 extrafanart 下，供路由按下标取字节。
	if filepath.Base(filepath.Dir(photos[1].Path)) != "extrafanart" {
		t.Fatalf("photo path = %q, want inside extrafanart", photos[1].Path)
	}
}

// TestMediaPhotoFilesIgnoresNonJpgEntries 只收 *.jpg（大小写不敏感），子目录与
// 其它格式一律跳过。
func TestMediaPhotoFilesIgnoresNonJpgEntries(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "Show-E01.mkv")
	if err := os.WriteFile(mediaPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePhotoTestFile(t, filepath.Join(dir, "extrafanart", "FANART1.JPG"))
	writePhotoTestFile(t, filepath.Join(dir, "extrafanart", "fanart2.png"))
	if err := os.MkdirAll(filepath.Join(dir, "extrafanart", "nested.jpg"), 0o755); err != nil {
		t.Fatal(err)
	}

	photos := MediaPhotoFiles(mediaPath)
	if len(photos) != 1 || photos[0].Name != "FANART1.JPG" {
		t.Fatalf("photos = %#v, want only FANART1.JPG", photos)
	}
}
