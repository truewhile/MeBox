package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPersonLocalImagePathFindsFolderInBucket(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "洪", "洪天照-tmdb-62410")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "folder.jpg"), []byte("jpg"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	oldRoots := personLocalImageRoots
	personLocalImageRoots = []string{root}
	personLocalImageCache.mu.Lock()
	personLocalImageCache.items = make(map[string]personLocalImageEntry)
	personLocalImageCache.mu.Unlock()
	t.Cleanup(func() {
		personLocalImageRoots = oldRoots
		personLocalImageCache.mu.Lock()
		personLocalImageCache.items = make(map[string]personLocalImageEntry)
		personLocalImageCache.mu.Unlock()
	})

	got := PersonLocalImagePath("洪天照")
	want := filepath.Join(dir, "folder.jpg")
	if got != want {
		t.Fatalf("PersonLocalImagePath = %q, want %q", got, want)
	}
	if again := PersonLocalImagePath("洪天照"); again != want {
		t.Fatalf("second call = %q, want cached %q", again, want)
	}
}

func TestPersonLocalImagePathReturnsEmptyWhenMissing(t *testing.T) {
	oldRoots := personLocalImageRoots
	personLocalImageRoots = []string{t.TempDir()}
	t.Cleanup(func() { personLocalImageRoots = oldRoots })

	if got := PersonLocalImagePath("不存在的人"); got != "" {
		t.Fatalf("PersonLocalImagePath = %q, want empty", got)
	}
	if got := PersonLocalImagePath(""); got != "" {
		t.Fatalf("empty name = %q, want empty", got)
	}
}
