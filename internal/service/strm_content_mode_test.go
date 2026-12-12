package service

import (
	"context"
	"strings"
	"testing"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/service/cloud"
)

// strmTestState 构造只依赖 p / cfg 的同步状态，用于直接单测 strmContent。
func strmTestState(provider, baseURL, server, mode string) *strmSyncState {
	return &strmSyncState{
		p: &model.StrmSyncPath{
			Provider:  provider,
			AccountID: "acct-openlist",
		},
		cfg: &strmPathConfig{
			BaseURL:        baseURL,
			OpenListServer: server,
			ContentMode:    mode,
			AddPath:        1,
		},
	}
}

// mebox_play 模式（默认）保持历史行为：输出指向本服务的播放端点。
func TestStrmContentModeMeboxPlay(t *testing.T) {
	st := strmTestState(model.StrmProviderOpenList, "http://mebox.local:8080", "http://openlist.local:5244", StrmContentModeMeboxPlay)
	got, err := st.strmContent(cloud.FileEntry{ID: "/media/library/某电影/a.mkv"}, "某电影/a.mkv", ".mkv")
	if err != nil {
		t.Fatalf("strmContent: %v", err)
	}
	if !strings.HasPrefix(got, "http://mebox.local:8080/api/strm/play/openlist/video.mkv?") {
		t.Fatalf("unexpected mebox_play url: %s", got)
	}
	if !strings.Contains(got, "acct=acct-openlist") || !strings.Contains(got, "ref=") {
		t.Fatalf("missing acct/ref params: %s", got)
	}
}

// openlist_direct 模式：输出 OpenList /d 直链，且编码口径与现场多数派一致。
func TestStrmContentModeOpenListDirect(t *testing.T) {
	st := strmTestState(model.StrmProviderOpenList, "http://mebox.local:8080", "http://openlist.local:5244/", StrmContentModeOpenListDirect)
	got, err := st.strmContent(cloud.FileEntry{ID: "/media/library/某电影 (2025)/某电影 (2025) - 2160p.mkv"}, "某电影 (2025)/某电影 (2025) - 2160p.mkv", ".mkv")
	if err != nil {
		t.Fatalf("strmContent: %v", err)
	}
	want := "http://openlist.local:5244/d/media/library/%E6%9F%90%E7%94%B5%E5%BD%B1%20%282025%29/%E6%9F%90%E7%94%B5%E5%BD%B1%20%282025%29%20-%202160p.mkv"
	if got != want {
		t.Fatalf("openlist_direct url mismatch\n got: %s\nwant: %s", got, want)
	}
}

// 空 content_mode 视为 mebox_play（兼容老数据）。
func TestStrmContentModeEmptyDefaultsToMeboxPlay(t *testing.T) {
	if got := normalizeStrmContentMode(""); got != StrmContentModeMeboxPlay {
		t.Fatalf("normalize empty = %q, want %q", got, StrmContentModeMeboxPlay)
	}
	svc := testStrmService(t)
	ctx := context.Background()
	acct, err := svc.CreateStrmAccount(ctx, "openlist", model.StrmProviderOpenList, map[string]string{
		"server": "http://openlist.local:5244",
		"token":  "tok",
	})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	// 显式把 content_mode 存成空串，模拟老数据
	if err := svc.repo.Setting.Set(ctx, StrmSettingContentMode, ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := svc.strmEffectiveConfig(ctx, &model.StrmSyncPath{
		Provider:  model.StrmProviderOpenList,
		AccountID: acct.ID,
		AddPath:   1,
	})
	if err != nil {
		t.Fatalf("strmEffectiveConfig: %v", err)
	}
	if cfg.ContentMode != StrmContentModeMeboxPlay {
		t.Fatalf("content mode = %q, want %q", cfg.ContentMode, StrmContentModeMeboxPlay)
	}
}

// 编码口径：保留 / 与 RFC3986 unreserved，其余按 UTF-8 字节 percent-encode。
func TestStrmEscapeOpenListPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"中文", "%E4%B8%AD%E6%96%87"},
		{"a b", "a%20b"},
		{"(2024)", "%282024%29"},
		{"[组]", "%5B%E7%BB%84%5D"},
		{"a&b@c", "a%26b%40c"},
		{"a-b_c.d~e", "a-b_c.d~e"},
		{"/a/b", "/a/b"},
		{"某动漫/某作品 (2024)/第 8 集.mkv", "%E6%9F%90%E5%8A%A8%E6%BC%AB/%E6%9F%90%E4%BD%9C%E5%93%81%20%282024%29/%E7%AC%AC%208%20%E9%9B%86.mkv"},
	}
	for _, c := range cases {
		if got := strmEscapeOpenListPath(c.in); got != c.want {
			t.Fatalf("escape(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// openlist_direct 模式下非 OpenList 同步源（如 115）应回落 mebox_play，不报错。
func TestStrmContentModeDirectFallsBackForNonOpenList(t *testing.T) {
	svc := testStrmService(t)
	ctx := context.Background()
	if err := svc.repo.Setting.Set(ctx, StrmSettingContentMode, StrmContentModeOpenListDirect); err != nil {
		t.Fatal(err)
	}
	cfg, err := svc.strmEffectiveConfig(ctx, &model.StrmSyncPath{
		Provider:  model.StrmProvider115,
		AccountID: "acct-115",
		AddPath:   1,
	})
	if err != nil {
		t.Fatalf("strmEffectiveConfig: %v", err)
	}
	if cfg.ContentMode != StrmContentModeMeboxPlay {
		t.Fatalf("content mode = %q, want fallback %q", cfg.ContentMode, StrmContentModeMeboxPlay)
	}
}

// strmBaseURL 与 OpenList server 的 host:port 相同时拒绝保存；
// 同主机不同端口（OpenList 5244 vs MeBox 8080）必须放行。
func TestValidateStrmPlayBaseURLConflictsWithOpenList(t *testing.T) {
	svc := testStrmService(t)
	ctx := context.Background()
	acct, err := svc.CreateStrmAccount(ctx, "openlist", model.StrmProviderOpenList, map[string]string{
		"server": "http://localhost:5244",
		"token":  "tok",
	})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	// 冲突：与 OpenList server 完全相同 → 拒绝
	if err := svc.validateStrmPlayBaseURL(ctx, "http://localhost:5244/"); err == nil {
		t.Fatal("expected conflict error for OpenList server address")
	} else if !strings.Contains(err.Error(), "OpenList 服务地址") {
		t.Fatalf("unexpected error: %v", err)
	}
	// 不冲突：同主机不同端口
	if err := svc.validateStrmPlayBaseURL(ctx, "http://localhost:8080"); err != nil {
		t.Fatalf("unexpected error for different port: %v", err)
	}
	// 不冲突：不同主机
	if err := svc.validateStrmPlayBaseURL(ctx, "http://mebox.local:5244"); err != nil {
		t.Fatalf("unexpected error for different host: %v", err)
	}

	// 保存同步目录时同样拦截（目录级 base_url 覆盖成 OpenList 地址）
	p := &model.StrmSyncPath{
		Provider:    model.StrmProviderOpenList,
		AccountID:   acct.ID,
		RemotePath:  "/media/library",
		LocalPath:   t.TempDir(),
		StrmBaseURL: "http://localhost:5244",
		AddPath:     1,
	}
	if err := svc.validateSyncPath(ctx, p); err == nil {
		t.Fatal("expected validateSyncPath to reject OpenList base url")
	}
}

// 保存全局设置时：mebox_play 模式下把 base_url 填成 OpenList 地址应被拒。
// 切到 openlist_direct 后同一个地址不再校验（该模式不用 base_url）。
func TestUpdateStrmSettingsRejectsOpenListBaseURL(t *testing.T) {
	svc := testStrmService(t)
	ctx := context.Background()
	if _, err := svc.CreateStrmAccount(ctx, "openlist", model.StrmProviderOpenList, map[string]string{
		"server": "http://localhost:5244",
		"token":  "tok",
	}); err != nil {
		t.Fatalf("create account: %v", err)
	}

	if err := svc.UpdateStrmSettings(ctx, map[string]string{
		StrmSettingContentMode: StrmContentModeMeboxPlay,
		StrmSettingBaseURL:     "http://localhost:5244",
	}); err == nil {
		t.Fatal("expected update to reject OpenList base url in mebox_play mode")
	}

	if err := svc.UpdateStrmSettings(ctx, map[string]string{
		StrmSettingContentMode: StrmContentModeOpenListDirect,
		StrmSettingBaseURL:     "http://localhost:5244",
	}); err != nil {
		t.Fatalf("openlist_direct should not validate base url: %v", err)
	}
}

// 非 OpenList 同步源不得使用 openlist_direct 的 /d 直链（回落 mebox_play）。
func TestStrmOpenListDirectURL(t *testing.T) {
	got := strmOpenListDirectURL("http://openlist.local:5244/", "/media/library/a b/c.mkv")
	want := "http://openlist.local:5244/d/media/library/a%20b/c.mkv"
	if got != want {
		t.Fatalf("direct url = %q, want %q", got, want)
	}
	if got := strmOpenListDirectURL("http://h:5244", "media/library/a.mkv"); got != "http://h:5244/d/media/library/a.mkv" {
		t.Fatalf("missing leading slash not fixed: %s", got)
	}
}

// host:port 归一化：缺省端口按 scheme 补 80/443，比较才可靠。
func TestStrmHostPortNormalization(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://localhost", "localhost:80"},
		{"http://localhost:5244/", "localhost:5244"},
		{"https://openlist.example.com", "openlist.example.com:443"},
		{"https://OpenList.Example.com:443/path", "openlist.example.com:443"},
		{"localhost:5244", "localhost:5244"},
	}
	for _, c := range cases {
		if got := strmHostPort(c.in); got != c.want {
			t.Fatalf("strmHostPort(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// 默认端口归一化后仍能识别「同一服务」：OpenList server 无端口 vs base 显式 :80。
func TestStrmBaseURLDefaultPortConflict(t *testing.T) {
	svc := testStrmService(t)
	ctx := context.Background()
	if _, err := svc.CreateStrmAccount(ctx, "openlist", model.StrmProviderOpenList, map[string]string{
		"server": "http://openlist.local",
		"token":  "tok",
	}); err != nil {
		t.Fatalf("create account: %v", err)
	}
	if err := svc.validateStrmPlayBaseURL(ctx, "http://openlist.local:80"); err == nil {
		t.Fatal("expected conflict after default-port normalization")
	}
	// 不同 scheme 默认端口不同（443 vs 80）→ 不冲突
	if err := svc.validateStrmPlayBaseURL(ctx, "https://openlist.local"); err != nil {
		t.Fatalf("unexpected error for https default port: %v", err)
	}
}

// 目录级 content_mode 覆盖全局：全局 mebox_play，目录 openlist_direct → 产出 /d 直链。
func TestStrmContentModeDirectoryOverride(t *testing.T) {
	svc := testStrmService(t)
	ctx := context.Background()
	acct, err := svc.CreateStrmAccount(ctx, "openlist", model.StrmProviderOpenList, map[string]string{
		"server": "http://openlist.local:5244",
		"token":  "tok",
	})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	// 全局保持默认 mebox_play
	if err := svc.repo.Setting.Set(ctx, StrmSettingContentMode, StrmContentModeMeboxPlay); err != nil {
		t.Fatal(err)
	}
	cfg, err := svc.strmEffectiveConfig(ctx, &model.StrmSyncPath{
		Provider:    model.StrmProviderOpenList,
		AccountID:   acct.ID,
		ContentMode: StrmContentModeOpenListDirect,
		AddPath:     1,
	})
	if err != nil {
		t.Fatalf("strmEffectiveConfig: %v", err)
	}
	if cfg.ContentMode != StrmContentModeOpenListDirect {
		t.Fatalf("content mode = %q, want %q", cfg.ContentMode, StrmContentModeOpenListDirect)
	}
	if cfg.OpenListServer != "http://openlist.local:5244" {
		t.Fatalf("openlist server = %q", cfg.OpenListServer)
	}
	st := &strmSyncState{p: &model.StrmSyncPath{Provider: model.StrmProviderOpenList}, cfg: cfg}
	got, err := st.strmContent(cloud.FileEntry{ID: "/media/library/某电影/movie.mkv"}, "某电影/movie.mkv", ".mkv")
	if err != nil {
		t.Fatalf("strmContent: %v", err)
	}
	if !strings.HasPrefix(got, "http://openlist.local:5244/d/media/library/") {
		t.Fatalf("expected /d/ direct url, got %s", got)
	}
}
