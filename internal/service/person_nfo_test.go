package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// newLocalPeopleFixture 起一套只含内存库的人员服务。
//
// NFO 演员入库这条路不碰 TMDb，所以不注入 provider、不需要假 HTTP 服务；
// limiter 间隔置 0 只是防止后续用例混进 TMDb 调用时等 250ms。
func newLocalPeopleFixture(t *testing.T) (*PersonSyncService, *gorm.DB) {
	t.Helper()
	db := newServiceTestDB(t)
	svc := NewPersonSyncService(&config.Config{}, zap.NewNop(), repository.New(db))
	svc.limiter = newTMDbRateLimiter(0)
	return svc, db
}

// loadCastRelation 取一条 cast 关系行，取不到直接判定用例失败。
func loadCastRelation(t *testing.T, db *gorm.DB, mediaID string) model.MediaPerson {
	t.Helper()
	var rel model.MediaPerson
	if err := db.Where("media_id = ? AND kind = ?", mediaID, model.MediaPersonKindCast).First(&rel).Error; err != nil {
		t.Fatalf("load cast relation: %v", err)
	}
	return rel
}

// TestSyncLocalPeoplePersistsActors 覆盖「NFO 演员入库」：新建 source=local 的
// 人员行 + 带上中文角色名的 cast 关系行。
func TestSyncLocalPeoplePersistsActors(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	actors := []nfoActor{
		{Name: "张三", Role: "李四"},
		{Name: "王五", Role: "赵六"},
	}

	res, err := svc.SyncLocalPeople(context.Background(), "m-1", actors)
	if err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if res.Persons != 2 || res.Cast != 2 || res.Crew != 0 {
		t.Fatalf("result = %#v, want persons=2 cast=2 crew=0", res)
	}

	var persons []model.Person
	if err := db.Order("name ASC").Find(&persons).Error; err != nil {
		t.Fatalf("load persons: %v", err)
	}
	if len(persons) != 2 {
		t.Fatalf("persons = %d, want 2", len(persons))
	}
	for _, p := range persons {
		if p.Source != model.PersonSourceLocal {
			t.Fatalf("source = %q, want %q", p.Source, model.PersonSourceLocal)
		}
		if p.TMDBPersonID != 0 {
			t.Fatalf("tmdb_person_id = %d, want 0（NFO 行不该带 TMDb id）", p.TMDBPersonID)
		}
	}

	var rels []model.MediaPerson
	if err := db.Order("billing_order ASC").Find(&rels).Error; err != nil {
		t.Fatalf("load relations: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("media_people = %d, want 2", len(rels))
	}
	if rels[0].Role != "李四" || rels[0].Order != 0 {
		t.Fatalf("第一条关系 = %#v, want role=李四 order=0", rels[0])
	}
	if rels[1].Role != "赵六" || rels[1].Order != 1 {
		t.Fatalf("第二条关系 = %#v, want role=赵六 order=1", rels[1])
	}
}

// TestSyncLocalPeopleIdempotent 覆盖幂等：同一份 NFO 跑两次，人员行不增加、
// 关系行不重复。
func TestSyncLocalPeopleIdempotent(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	actors := []nfoActor{{Name: "张三", Role: "李四"}, {Name: "王五", Role: "赵六"}}

	for i := 0; i < 2; i++ {
		if _, err := svc.SyncLocalPeople(context.Background(), "m-1", actors); err != nil {
			t.Fatalf("sync local people #%d: %v", i+1, err)
		}
	}

	if got := countRows(t, db, &model.Person{}); got != 2 {
		t.Fatalf("persons = %d, want 2", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 2 {
		t.Fatalf("media_people = %d, want 2", got)
	}
}

// TestSyncLocalPeoplePrefersChineseRole 覆盖角色名的中文优先：
// 先有 TMDb 英文角色名再写 NFO 中文 → 变中文；反过来不覆盖中文。
func TestSyncLocalPeoplePrefersChineseRole(t *testing.T) {
	t.Run("英文先写中文后到", func(t *testing.T) {
		svc, db := newLocalPeopleFixture(t)
		// TMDb 采集出来的行：有 tmdb id，角色名是英文。
		stored, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
			Name: "姜武", TMDBPersonID: 101, Source: model.PersonSourceTMDB,
		})
		if err != nil {
			t.Fatalf("seed tmdb person: %v", err)
		}
		if err := svc.repo.UpsertMediaPerson(context.Background(), &model.MediaPerson{
			MediaID: "m-1", PersonID: stored.ID, Kind: model.MediaPersonKindCast,
			Role: "Wang Yongzhang", Order: 0, TMDBPersonID: 101,
		}); err != nil {
			t.Fatalf("seed tmdb relation: %v", err)
		}

		if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "姜武", Role: "王永章"}}); err != nil {
			t.Fatalf("sync local people: %v", err)
		}

		rel := loadCastRelation(t, db, "m-1")
		if rel.Role != "王永章" {
			t.Fatalf("role = %q, want 王永章（中文应覆盖英文）", rel.Role)
		}
	})

	t.Run("中文已有英文后到", func(t *testing.T) {
		svc, db := newLocalPeopleFixture(t)
		// NFO 先写入中文角色名。
		if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "姜武", Role: "王永章"}}); err != nil {
			t.Fatalf("sync local people: %v", err)
		}
		person, err := svc.repo.FindPersonByNameExact(context.Background(), "姜武")
		if err != nil || person == nil {
			t.Fatalf("find person: %v %#v", err, person)
		}

		// 模拟 TMDb 重抓：同名行被收养后写入英文角色名。
		if err := svc.repo.UpsertMediaPerson(context.Background(), &model.MediaPerson{
			MediaID: "m-1", PersonID: person.ID, Kind: model.MediaPersonKindCast,
			Role: preferCJK(loadCastRelation(t, db, "m-1").Role, "Wang Yongzhang"), Order: 0,
		}); err != nil {
			t.Fatalf("rewrite relation: %v", err)
		}

		rel := loadCastRelation(t, db, "m-1")
		if rel.Role != "王永章" {
			t.Fatalf("role = %q, want 王永章（英文不能覆盖中文）", rel.Role)
		}
	})
}

// TestSyncLocalPeopleReusesTMDBPerson 覆盖同名复用：TMDb 已有「姜武」时，
// NFO 里的「姜武」复用它，不新建行，关系行沿用它的 tmdb id。
func TestSyncLocalPeopleReusesTMDBPerson(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	tmdbPerson, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
		Name: "姜武", TMDBPersonID: 101, Source: model.PersonSourceTMDB,
	})
	if err != nil {
		t.Fatalf("seed tmdb person: %v", err)
	}

	res, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "姜武", Role: "杨芳"}})
	if err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if res.Cast != 1 {
		t.Fatalf("cast = %d, want 1", res.Cast)
	}

	if got := countRows(t, db, &model.Person{}); got != 1 {
		t.Fatalf("persons = %d, want 1（同名应复用，不新建）", got)
	}
	rel := loadCastRelation(t, db, "m-1")
	if rel.PersonID != tmdbPerson.ID {
		t.Fatalf("person_id = %q, want %q", rel.PersonID, tmdbPerson.ID)
	}
	if rel.TMDBPersonID != 101 {
		t.Fatalf("关系的 tmdb_person_id = %d, want 101", rel.TMDBPersonID)
	}
	if rel.Role != "杨芳" {
		t.Fatalf("role = %q, want 杨芳", rel.Role)
	}
}

// TestSyncLocalPeopleEmptyActorsNoop 覆盖空列表：不报错、不动已经写入的行。
func TestSyncLocalPeopleEmptyActorsNoop(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)

	res, err := svc.SyncLocalPeople(context.Background(), "m-1", nil)
	if err != nil {
		t.Fatalf("空列表不该报错: %v", err)
	}
	if res != (PersonSyncResult{}) {
		t.Fatalf("result = %#v, want zero", res)
	}
	if got := countRows(t, db, &model.Person{}); got != 0 {
		t.Fatalf("persons = %d, want 0", got)
	}

	// 已有本地关系时再传空列表，同样不能清空。
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "张三", Role: "李四"}}); err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{}); err != nil {
		t.Fatalf("空列表不该报错: %v", err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 1 {
		t.Fatalf("media_people = %d, want 1（空列表不能清空关系）", got)
	}
}

// TestSyncLocalPeopleKeepsTMDBRelations 覆盖两条数据源共存：NFO 清理只删
// 「本地来源且本次列表里没有」的关系，TMDb 写入的行必须留着。
func TestSyncLocalPeopleKeepsTMDBRelations(t *testing.T) {
	svc, db := newLocalPeopleFixture(t)
	tmdbPerson, err := svc.repo.UpsertPerson(context.Background(), &model.Person{
		Name: "姜武", TMDBPersonID: 101, Source: model.PersonSourceTMDB,
	})
	if err != nil {
		t.Fatalf("seed tmdb person: %v", err)
	}
	if err := svc.repo.UpsertMediaPerson(context.Background(), &model.MediaPerson{
		MediaID: "m-1", PersonID: tmdbPerson.ID, Kind: model.MediaPersonKindCast,
		Role: "Wang Yongzhang", TMDBPersonID: 101,
	}); err != nil {
		t.Fatalf("seed tmdb relation: %v", err)
	}

	// 首轮 NFO 有两个本地演员。
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{
		{Name: "张三", Role: "李四"},
		{Name: "王五", Role: "赵六"},
	}); err != nil {
		t.Fatalf("sync local people: %v", err)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 3 {
		t.Fatalf("media_people = %d, want 3", got)
	}

	// NFO 改了演员表：只剩张三。
	if _, err := svc.SyncLocalPeople(context.Background(), "m-1", []nfoActor{{Name: "张三", Role: "李四"}}); err != nil {
		t.Fatalf("sync local people #2: %v", err)
	}

	var rels []model.MediaPerson
	if err := db.Order("person_id ASC").Find(&rels).Error; err != nil {
		t.Fatalf("load relations: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("media_people = %d, want 2（王五的本地关系应被清理）", len(rels))
	}
	kept := false
	for _, rel := range rels {
		if rel.PersonID == tmdbPerson.ID {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("TMDb 关系被 NFO 清理误删: %#v", rels)
	}
	// 被清掉的关系不留孤儿人员行（人员行本身不删，只删关系）。
	if got := countRows(t, db, &model.Person{}); got != 3 {
		t.Fatalf("persons = %d, want 3（人员行不在清理范围内）", got)
	}
}

// newLocalPeopleBackfillFixture 起一套「扫描收尾补采」需要的服务：内存库 +
// 人员服务 + 挂在 scraper 上的补采入口。
//
// 库必须是 shared cache 的具名内存库并限成单连接：补采会并发 2 跑 goroutine，
// 默认的 :memory: 每条连接一份空库，后台任务会看到「no such table」。
// 补采只读本地 NFO、只写本地库，所以不注入 TMDb 假服务；provider 仍然塞一个空
// key 的实例，避免 scraper 内部别的方法在 nil 上解引用。
func newLocalPeopleBackfillFixture(t *testing.T) (*ScraperService, *PersonSyncService, *gorm.DB) {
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
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	repos := repository.New(db)
	log := zap.NewNop()
	cfg := &config.Config{}
	persons := NewPersonSyncService(cfg, log, repos)
	persons.limiter = newTMDbRateLimiter(0)
	scraper := NewScraperService(cfg, log, repos, NewTMDbProvider(cfg, log, nil), nil, nil, nil, NewHub(log)).
		SetPersonSync(persons)
	return scraper, persons, db
}

// seedBackfillMedia 建一条可用媒体行，返回落库后的整行。
func seedBackfillMedia(t *testing.T, db *gorm.DB, libID, path, title string) model.Media {
	t.Helper()
	media := model.Media{
		LibraryID:         libID,
		Title:             title,
		Path:              path,
		ScrapeStatus:      "matched",
		AvailabilityState: "available",
	}
	if err := db.Create(&media).Error; err != nil {
		t.Fatalf("create media %s: %v", title, err)
	}
	return media
}

// writeMovieNFOSidecar 在 mediaPath 旁边写一份同名 NFO（演员条目按 name/role 依次写入）。
//
// 文件名必须走 nfoPath：NFO 与视频共享词干（Target (2020).mkv → Target (2020).nfo），
// 不是「整段文件名 + .nfo」，写错名字就会落到 findMovieNFO 的 glob 兜底上。
func writeMovieNFOSidecar(t *testing.T, mediaPath string, actors [][2]string) {
	t.Helper()
	dir := filepath.Dir(mediaPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><movie><title>补采测试</title><year>2020</year>`
	for _, actor := range actors {
		body += "<actor><name>" + actor[0] + "</name><role>" + actor[1] + "</role></actor>"
	}
	body += "</movie>"
	if err := os.WriteFile(nfoPath(mediaPath), []byte(body), 0o644); err != nil {
		t.Fatalf("write nfo: %v", err)
	}
	// 媒体文件本身也要存在：真实库里 NFO 永远跟着一个视频文件，扫描的
	// findMovieNFO 也只在 NFO 与视频同目录时才认为它是 sidecar。
	if err := os.WriteFile(mediaPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("write media file: %v", err)
	}
}

// TestScanFinishSchedulesLocalPeopleBackfill 覆盖接线：扫描收尾必须真的排一次
// 老库补采（finishLocalLibraryScan → scheduleLocalPeopleBackfill →
// BackfillLocalPeople），而不是只有手动调用才能补。
func TestScanFinishSchedulesLocalPeopleBackfill(t *testing.T) {
	scraper, _, db := newLocalPeopleBackfillFixture(t)
	root := t.TempDir()
	log := zap.NewNop()
	scanner := NewScannerService(&config.Config{}, log, repository.New(db), NewHub(log), nil, scraper)

	lib := model.Library{Name: "电影", Path: root, Type: "movie", Enabled: true}
	if err := db.Create(&lib).Error; err != nil {
		t.Fatalf("create library: %v", err)
	}
	path := filepath.Join(root, "Legacy (2018)", "Legacy (2018).mkv")
	media := seedBackfillMedia(t, db, lib.ID, path, "Legacy")
	writeMovieNFOSidecar(t, path, [][2]string{{"姜武", "王永章"}})

	// 直接跑收尾逻辑：老库的行不会被 ingest 处理（文件没变），只能靠这一趟。
	scanner.finishLocalLibraryScan(context.Background(), &lib, &ScanResult{LibraryID: lib.ID}, false)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var rels int64
		if err := db.Model(&model.MediaPerson{}).Where("media_id = ?", media.ID).Count(&rels).Error; err != nil {
			t.Fatalf("count relations: %v", err)
		}
		if rels > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("扫描收尾没有触发老库补采（media_people 仍为 0）")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rel := loadCastRelation(t, db, media.ID); rel.Role != "王永章" {
		t.Fatalf("role = %q, want 王永章（中文角色名）", rel.Role)
	}
}

// TestBackfillLocalPeopleFillsOnlyNFORows 覆盖补采的筛选口径：已有本地关系的、
// 没有 NFO 的都不该被动，只有「有 NFO 但没有本地人员关系」的那条被补，
// 且角色名是 NFO 里的中文。
func TestBackfillLocalPeopleFillsOnlyNFORows(t *testing.T) {
	scraper, persons, db := newLocalPeopleBackfillFixture(t)
	root := t.TempDir()
	lib := model.Library{Name: "电影", Path: root, Type: "movie", Enabled: true}
	if err := db.Create(&lib).Error; err != nil {
		t.Fatalf("create library: %v", err)
	}

	// ① 已经有本地人员关系的行（模拟「这条通道上线后新扫进来的」）。
	alreadyPath := filepath.Join(root, "Already (2019)", "Already (2019).mkv")
	already := seedBackfillMedia(t, db, lib.ID, alreadyPath, "Already")
	if _, err := persons.SyncLocalPeople(context.Background(), already.ID, []nfoActor{{Name: "旧演员", Role: "旧角色"}}); err != nil {
		t.Fatalf("seed local people: %v", err)
	}

	// ② 没有 NFO 的行。
	noNFOPath := filepath.Join(root, "NoNFO (2021)", "NoNFO (2021).mkv")
	noNFO := seedBackfillMedia(t, db, lib.ID, noNFOPath, "NoNFO")

	// ③ 有 NFO、但一个本地关系都没有的行（老库的典型形态）。
	targetPath := filepath.Join(root, "Target (2020)", "Target (2020).mkv")
	target := seedBackfillMedia(t, db, lib.ID, targetPath, "Target")
	writeMovieNFOSidecar(t, targetPath, [][2]string{{"张三", "李四"}, {"王五", "赵六"}})

	filled, err := scraper.BackfillLocalPeople(context.Background(), 100)
	if err != nil {
		t.Fatalf("backfill local people: %v", err)
	}
	if filled != 1 {
		t.Fatalf("filled = %d, want 1（只补有 NFO 的那条）", filled)
	}

	// 目标媒体补到 2 条 cast，角色名是中文。
	var targetRels []model.MediaPerson
	if err := db.Where("media_id = ?", target.ID).Order("billing_order ASC").Find(&targetRels).Error; err != nil {
		t.Fatalf("load target relations: %v", err)
	}
	if len(targetRels) != 2 {
		t.Fatalf("target media_people = %d, want 2", len(targetRels))
	}
	if targetRels[0].Role != "李四" || targetRels[1].Role != "赵六" {
		t.Fatalf("角色名不是中文: %#v", targetRels)
	}

	// 另外两条一条关系都没多出来。
	for _, id := range []string{already.ID, noNFO.ID} {
		var n int64
		db.Model(&model.MediaPerson{}).Where("media_id = ?", id).Count(&n)
		want := int64(0)
		if id == already.ID {
			want = 1
		}
		if n != want {
			t.Fatalf("media %s 的关系行 = %d, want %d", id, n, want)
		}
	}
	// 人员行：旧演员 + 张三 + 王五。
	if got := countRows(t, db, &model.Person{}); got != 3 {
		t.Fatalf("persons = %d, want 3", got)
	}
}

// TestBackfillLocalPeopleRespectsLimit 覆盖单次上限：候选 5 条、limit=2 时
// 只处理 2 条，其余留到下一次扫描。
func TestBackfillLocalPeopleRespectsLimit(t *testing.T) {
	scraper, _, db := newLocalPeopleBackfillFixture(t)
	root := t.TempDir()
	lib := model.Library{Name: "电影", Path: root, Type: "movie", Enabled: true}
	if err := db.Create(&lib).Error; err != nil {
		t.Fatalf("create library: %v", err)
	}
	for i := 0; i < 5; i++ {
		path := filepath.Join(root, "Candidate", "candidate-"+string(rune('a'+i))+".mkv")
		seedBackfillMedia(t, db, lib.ID, path, "candidate-"+string(rune('a'+i)))
		writeMovieNFOSidecar(t, path, [][2]string{{"张三", "李四"}})
	}

	filled, err := scraper.BackfillLocalPeople(context.Background(), 2)
	if err != nil {
		t.Fatalf("backfill local people: %v", err)
	}
	if filled != 2 {
		t.Fatalf("filled = %d, want 2（limit 生效）", filled)
	}
	var withPeople int64
	if err := db.Model(&model.MediaPerson{}).
		Distinct("media_id").Count(&withPeople).Error; err != nil {
		t.Fatalf("count media with relations: %v", err)
	}
	if withPeople != 2 {
		t.Fatalf("有人员关系的媒体 = %d, want 2", withPeople)
	}

	// 下一次扫描再补剩下的 3 条，总数到 5。
	filled, err = scraper.BackfillLocalPeople(context.Background(), 2)
	if err != nil {
		t.Fatalf("backfill local people #2: %v", err)
	}
	if filled != 2 {
		t.Fatalf("filled #2 = %d, want 2", filled)
	}
}

// TestBackfillLocalPeopleIdempotent 覆盖幂等：同一批媒体补两次，人员行与关系行
// 都不增加。
func TestBackfillLocalPeopleIdempotent(t *testing.T) {
	scraper, _, db := newLocalPeopleBackfillFixture(t)
	root := t.TempDir()
	lib := model.Library{Name: "电影", Path: root, Type: "movie", Enabled: true}
	if err := db.Create(&lib).Error; err != nil {
		t.Fatalf("create library: %v", err)
	}
	path := filepath.Join(root, "Once (2020)", "Once (2020).mkv")
	seedBackfillMedia(t, db, lib.ID, path, "Once")
	writeMovieNFOSidecar(t, path, [][2]string{{"张三", "李四"}, {"王五", "赵六"}})

	for i := 0; i < 2; i++ {
		if _, err := scraper.BackfillLocalPeople(context.Background(), 100); err != nil {
			t.Fatalf("backfill local people #%d: %v", i+1, err)
		}
	}

	if got := countRows(t, db, &model.Person{}); got != 2 {
		t.Fatalf("persons = %d, want 2（补过的行不该重复补）", got)
	}
	if got := countRows(t, db, &model.MediaPerson{}); got != 2 {
		t.Fatalf("media_people = %d, want 2", got)
	}
}

// TestMetadataFromDocCarriesActors 覆盖「LocalMetadata 不丢演员」：
// NFO 解析出来的 <actor> 必须原样带到扫描入库那一步。
func TestMetadataFromDocCarriesActors(t *testing.T) {
	doc := &nfoDocument{
		Title:  "测试影片",
		Actors: []nfoActor{{Name: "张三", Role: "李四"}, {Name: "王五", Role: "赵六"}},
	}
	meta := metadataFromDoc(doc, "", false)
	if meta == nil {
		t.Fatal("metadataFromDoc 返回 nil")
	}
	if len(meta.Actors) != 2 {
		t.Fatalf("actors = %d, want 2", len(meta.Actors))
	}
	if meta.Actors[0].Name != "张三" || meta.Actors[0].Role != "李四" {
		t.Fatalf("actors[0] = %#v, want 张三/李四", meta.Actors[0])
	}
}
