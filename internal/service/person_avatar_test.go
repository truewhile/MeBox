package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/truewhile/MeBox/internal/config"
	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

// newPersonAvatarTestService 起一个内存库 + 临时 DataDir 的采集服务。
//
// DataDir 用 t.TempDir()：头像落盘必须真的写文件，不能 mock 文件系统——
// 「本地文件存在才用本地」这条逻辑靠 os.Stat 判定，mock 掉就测不出真实行为。
func newPersonAvatarTestService(t *testing.T) (*PersonSyncService, *gorm.DB, string) {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	db, err := gorm.Open(sqlite.Open("file:"+name+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Person{}, &model.MediaPerson{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	dataDir := t.TempDir()
	cfg := &config.Config{App: config.AppConfig{DataDir: dataDir}}
	svc := NewPersonSyncService(cfg, zap.NewNop(), repository.New(db))
	return svc, db, dataDir
}

// fakeAvatarBytes 返回一段大于 personAvatarMinBytes 的伪图片数据。
func fakeAvatarBytes(n int) []byte {
	return []byte(strings.Repeat("J", n))
}

// TestPersonAvatarDownloadAndIdempotent 验证：下载成功 → 文件落在 <DataDir>\people\<id>.jpg
// → avatar_path 写回库 → 第二次调用不再发请求。
func TestPersonAvatarDownloadAndIdempotent(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "image/jpeg; charset=binary")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(fakeAvatarBytes(4096))
	}))
	defer server.Close()

	svc, db, dataDir := newPersonAvatarTestService(t)
	person := model.Person{
		ID:         "person-avatar-jpg",
		Name:       "有头像的演员",
		Source:     model.PersonSourceTMDB,
		ProfileURL: server.URL + "/abc.jpg",
	}
	if err := db.Create(&person).Error; err != nil {
		t.Fatalf("create person: %v", err)
	}

	got, err := svc.DownloadPersonAvatar(context.Background(), &person)
	if err != nil {
		t.Fatalf("DownloadPersonAvatar: %v", err)
	}
	want := filepath.Join(dataDir, "people", "person-avatar-jpg.jpg")
	if got != want {
		t.Fatalf("落盘路径 = %q，want %q", got, want)
	}
	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("stat avatar: %v", err)
	}
	if info.Size() != 4096 {
		t.Fatalf("头像体积 = %d，want 4096", info.Size())
	}

	var stored model.Person
	if err := db.First(&stored, "id = ?", person.ID).Error; err != nil {
		t.Fatalf("reload person: %v", err)
	}
	if stored.AvatarPath != want {
		t.Fatalf("avatar_path 未写回库：%q，want %q", stored.AvatarPath, want)
	}

	// 第二次调用必须幂等：文件已存在就不再请求上游。
	again, err := svc.DownloadPersonAvatar(context.Background(), &stored)
	if err != nil {
		t.Fatalf("second DownloadPersonAvatar: %v", err)
	}
	if again != want {
		t.Fatalf("第二次返回 %q，want %q", again, want)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("上游被请求 %d 次，want 1（幂等失效）", n)
	}
}

// TestPersonAvatarPNGExtension 验证 Content-Type 到扩展名的映射（image/png → .png）。
func TestPersonAvatarPNGExtension(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(fakeAvatarBytes(2048))
	}))
	defer server.Close()

	svc, db, dataDir := newPersonAvatarTestService(t)
	person := model.Person{ID: "person-avatar-png", Name: "PNG 演员", ProfileURL: server.URL + "/x.png"}
	if err := db.Create(&person).Error; err != nil {
		t.Fatalf("create person: %v", err)
	}
	got, err := svc.DownloadPersonAvatar(context.Background(), &person)
	if err != nil {
		t.Fatalf("DownloadPersonAvatar: %v", err)
	}
	if want := filepath.Join(dataDir, "people", "person-avatar-png.png"); got != want {
		t.Fatalf("落盘路径 = %q，want %q", got, want)
	}
}

// TestPersonAvatarNotFoundDoesNotPersist 验证 404 时既不落文件、也不写 avatar_path。
func TestPersonAvatarNotFoundDoesNotPersist(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	svc, db, dataDir := newPersonAvatarTestService(t)
	person := model.Person{ID: "person-avatar-404", Name: "没图的演员", ProfileURL: server.URL + "/missing.jpg"}
	if err := db.Create(&person).Error; err != nil {
		t.Fatalf("create person: %v", err)
	}
	if _, err := svc.DownloadPersonAvatar(context.Background(), &person); err == nil {
		t.Fatal("404 时应当返回 error")
	}

	var stored model.Person
	if err := db.First(&stored, "id = ?", person.ID).Error; err != nil {
		t.Fatalf("reload person: %v", err)
	}
	if stored.AvatarPath != "" {
		t.Fatalf("404 后 avatar_path 不该有值，实际 %q", stored.AvatarPath)
	}
	entries, _ := os.ReadDir(filepath.Join(dataDir, "people"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), person.ID) {
			t.Fatalf("404 后目录里不该有文件，实际 %s", e.Name())
		}
	}
}

// TestPersonAvatarTooSmallIsRejected 验证过小的响应（占位图 / 空 body）不落盘。
func TestPersonAvatarTooSmallIsRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("tiny"))
	}))
	defer server.Close()

	svc, db, _ := newPersonAvatarTestService(t)
	person := model.Person{ID: "person-avatar-tiny", Name: "占位图", ProfileURL: server.URL + "/tiny.jpg"}
	if err := db.Create(&person).Error; err != nil {
		t.Fatalf("create person: %v", err)
	}
	if _, err := svc.DownloadPersonAvatar(context.Background(), &person); err == nil {
		t.Fatal("过小的响应应当被拒绝")
	}
}

// TestPersonImageSourcePrefersLocalAvatar 验证出图入口：本地文件存在就用本地路径，
// 文件被手工删掉则回退到远程地址（不能返回死路径）。
func TestPersonImageSourcePrefersLocalAvatar(t *testing.T) {
	svc, _, dataDir := newPersonAvatarTestService(t)
	if err := os.MkdirAll(filepath.Join(dataDir, "people"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	local := filepath.Join(dataDir, "people", "person-source.jpg")
	if err := os.WriteFile(local, fakeAvatarBytes(2048), 0o644); err != nil {
		t.Fatalf("write avatar: %v", err)
	}

	query := &PersonQueryService{cfg: svc.cfg, log: zap.NewNop(), repo: svc.repo}
	row := &model.Person{ID: "person-source", ProfileURL: "https://image.example/t/p/w300/x.jpg", AvatarPath: local}
	if got := query.personImageSource(row); got != local {
		t.Fatalf("本地文件存在时应返回本地路径，实际 %q", got)
	}

	// 文件被删掉之后必须回退远程，而不是继续返回一个 404 的本地路径。
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove avatar: %v", err)
	}
	if got := query.personImageSource(row); got != row.ProfileURL {
		t.Fatalf("本地文件缺失时应回退远程地址，实际 %q", got)
	}
}

// TestPersonAvatarContentTypeExt 验证 Content-Type 归一化规则。
func TestPersonAvatarContentTypeExt(t *testing.T) {
	cases := map[string]string{
		"image/jpeg":            ".jpg",
		"image/jpeg; charset=u": ".jpg",
		"image/png":             ".png",
		"IMAGE/WEBP":            ".webp",
		"":                      ".jpg",
		"application/octet":     ".jpg",
	}
	for ct, want := range cases {
		if got := avatarExtFromContentType(ct); got != want {
			t.Fatalf("avatarExtFromContentType(%q) = %q，want %q", ct, got, want)
		}
	}
}

// TestPersonAvatarDirIsAbsolute 验证 DataDir 配成相对路径时，头像目录仍然是绝对路径。
//
// 这条不是洁癖：图片代理的白名单用 filepath.Abs(cfg.App.DataDir) 比对，
// 库里存相对路径的话本地头像一律被判越权、出不了图（线上首次探测就是这样翻车的）。
func TestPersonAvatarDirIsAbsolute(t *testing.T) {
	cfg := &config.Config{App: config.AppConfig{DataDir: filepath.Join(".", "data")}}
	svc := NewPersonSyncService(cfg, zap.NewNop(), nil)
	dir := svc.PersonAvatarDir()
	if dir == "" {
		t.Fatal("PersonAvatarDir 不该返回空串")
	}
	if !filepath.IsAbs(dir) {
		t.Fatalf("头像目录必须是绝对路径，实际 %q", dir)
	}
	if filepath.Base(dir) != personAvatarDirName {
		t.Fatalf("头像目录末级应为 %q，实际 %q", personAvatarDirName, dir)
	}
}

// TestPersonAvatarLegacyRelativePathRewritten 验证库里存着相对路径的历史行会被归一成
// 绝对路径并回写，避免相对路径永久留在库中（换启动方式后 stat 全部失效）。
func TestPersonAvatarLegacyRelativePathRewritten(t *testing.T) {
	svc, db, _ := newPersonAvatarTestService(t)
	// 相对路径必须与工作目录同卷才能构造，t.TempDir() 常落在 C: 而仓库在 D:，
	// 所以这里在仓库目录下临时建一个目录，用例结束删掉。
	wd := mustGetwd(t)
	root, err := os.MkdirTemp(wd, "avatar-legacy-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	// 用同一个临时根当 DataDir，保证通配兜底与 normalize 走同一套路径。
	svc.cfg.App.DataDir = root

	peopleDir := filepath.Join(root, "people")
	if err := os.MkdirAll(peopleDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	id := "person-avatar-legacy"
	abs := filepath.Join(peopleDir, id+".jpg")
	if err := os.WriteFile(abs, fakeAvatarBytes(2048), 0o644); err != nil {
		t.Fatalf("write avatar: %v", err)
	}
	rel, err := filepath.Rel(wd, abs)
	if err != nil {
		t.Fatalf("rel: %v", err)
	}
	person := model.Person{ID: id, Name: "历史相对路径", AvatarPath: rel}
	if err := db.Create(&person).Error; err != nil {
		t.Fatalf("create person: %v", err)
	}

	got, err := svc.DownloadPersonAvatar(context.Background(), &person)
	if err != nil {
		t.Fatalf("DownloadPersonAvatar: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("返回路径应归一成绝对路径，实际 %q", got)
	}
	if got != abs {
		t.Fatalf("返回路径 = %q，want %q", got, abs)
	}

	var stored model.Person
	if err := db.First(&stored, "id = ?", id).Error; err != nil {
		t.Fatalf("reload person: %v", err)
	}
	if stored.AvatarPath != abs {
		t.Fatalf("相对路径应被回写成绝对路径，实际 %q，want %q", stored.AvatarPath, abs)
	}
}

// mustGetwd 取进程工作目录，取不到直接 fail（相对路径用例必需）。
func mustGetwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return wd
}

// TestPersonAvatarConcurrentSamePersonKeepsFileIntact 验证同一人被两条后台路径
// 同时下载时不会互相踩文件。
//
// 触发场景：刮削后按媒体下载（scheduleCastAvatarDownloads）与扫描后全库补采
// （scheduleMediaPeopleBackfill）可能同时处理同一位演员。临时文件若用固定名
// "<id>.part"，两个 goroutine 会写同一个文件、先后 rename 互相抢文件。
func TestPersonAvatarConcurrentSamePersonKeepsFileIntact(t *testing.T) {
	payload := fakeAvatarBytes(8192)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload[:4096])
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-release
		_, _ = w.Write(payload[4096:])
	}))
	defer server.Close()

	svc, db, dataDir := newPersonAvatarTestService(t)
	person := model.Person{
		ID:         "person-avatar-concurrent",
		Name:       "并发下载",
		Source:     model.PersonSourceTMDB,
		ProfileURL: server.URL + "/abc.jpg",
	}
	if err := db.Create(&person).Error; err != nil {
		t.Fatalf("create person: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := person
			if _, err := svc.DownloadPersonAvatar(context.Background(), &local); err != nil {
				// 并发下写库失败只记 warn、不影响文件，这里不把库错误判成用例失败。
				t.Logf("并发下载返回错误（允许）：%v", err)
			}
		}()
	}
	time.Sleep(120 * time.Millisecond)
	close(release)
	wg.Wait()

	final := filepath.Join(dataDir, "people", person.ID+".jpg")
	info, err := os.Stat(final)
	if err != nil {
		t.Fatalf("stat avatar: %v", err)
	}
	if info.Size() != int64(len(payload)) {
		t.Fatalf("头像体积 = %d，want %d（并发写坏了文件）", info.Size(), len(payload))
	}
	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("read avatar: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("头像内容被并发写坏")
	}
	leftovers, err := filepath.Glob(filepath.Join(dataDir, "people", person.ID+".*.part"))
	if err != nil {
		t.Fatalf("glob part: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("临时文件残留 %d 个：%v", len(leftovers), leftovers)
	}
}

// TestDownloadAvatarBatchSkipsPersonsWithoutProfileURL 验证「没有远程地址」既不算
// 成功也不算失败：把它算进 ok 会让日志里 ok=20 而实际一张图都没下。
func TestDownloadAvatarBatchSkipsPersonsWithoutProfileURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(fakeAvatarBytes(4096))
	}))
	defer server.Close()

	svc, _, _ := newPersonAvatarTestService(t)
	persons := []model.Person{
		{ID: "batch-has-url", Name: "有地址", ProfileURL: server.URL + "/a.jpg"},
		{ID: "batch-no-url", Name: "没有地址"},
	}
	ok, failed := svc.downloadAvatarBatch(context.Background(), persons)
	if ok != 1 || failed != 0 {
		t.Fatalf("ok=%d failed=%d，want ok=1 failed=0（无 URL 的那条应被跳过，不计入任何一项）", ok, failed)
	}
}
