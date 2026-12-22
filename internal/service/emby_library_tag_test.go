package service

import (
	"path/filepath"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
)

// TestLibraryPrimaryImageTagSharedWithViews：/Library/VirtualFolders（老式
// Views 端点）与 /Views 用同一套「库 ID + 成员海报指纹」，不再是恒定库 ID。
func TestLibraryPrimaryImageTagSharedWithViews(t *testing.T) {
	svc := newTestEmbyService(t)
	lib := model.Library{Name: "电影", Path: "/media/movies", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	poster := writeCoverTestImage(t, filepath.Join(t.TempDir(), "big", "poster.jpg"), 1000, 1500)
	newTaggedMedia(t, svc, lib, "tag-lib-media", poster)

	views, err := svc.Views(t.Context(), "user-1")
	if err != nil {
		t.Fatalf("views: %v", err)
	}
	var viewTag string
	for _, item := range views["Items"].([]map[string]any) {
		if item["Id"] == lib.ID {
			viewTag, _ = item["ImageTags"].(map[string]string)["Primary"]
		}
	}
	if !hasContentFingerprint(viewTag, lib.ID) {
		t.Fatalf("library view ImageTags.Primary = %q, want %q + content fingerprint", viewTag, lib.ID)
	}
	if got := svc.LibraryPrimaryImageTag(t.Context(), lib.ID); got != viewTag {
		t.Fatalf("VirtualFolders tag = %q, want the same tag as /Views %q", got, viewTag)
	}
}
