package repository

import (
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/database"
	"github.com/truewhile/MeBox/internal/model"
)

func newReaderTestRepo(t *testing.T) *ReaderRepository {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(db).Reader
}

// TestSourceStateRoundTrip 验证会话状态按书源 URL 存取。
func TestSourceStateRoundTrip(t *testing.T) {
	repo := newReaderTestRepo(t)
	ctx := t.Context()

	// 不存在时返回 (nil, nil)，调用方据此走默认值
	got, err := repo.GetSourceState(ctx, "https://a.example.com")
	if err != nil || got != nil {
		t.Fatalf("首次读取应为空: got=%v err=%v", got, err)
	}

	st := &model.ReaderSourceState{
		SourceURL:   "https://a.example.com",
		Variable:    `{"线路":"v1"}`,
		LoginInfo:   `{"邮箱":"u@e.com"}`,
		LoginHeader: `{"X-Token":"t"}`,
		Cookies:     `{"example.com":"qttoken=abc"}`,
	}
	if err := repo.SaveSourceState(ctx, st); err != nil {
		t.Fatal(err)
	}
	got, err = repo.GetSourceState(ctx, "https://a.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.LoginInfo != st.LoginInfo || got.Variable != st.Variable {
		t.Fatalf("读回不一致: %+v", got)
	}

	// 再次保存应为更新而非插入（同 URL 唯一）
	st.LoginInfo = `{"邮箱":"new@e.com"}`
	if err := repo.SaveSourceState(ctx, st); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := repo.db.Model(&model.ReaderSourceState{}).
		Where("source_url = ?", "https://a.example.com").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("同一书源应只有一行状态，实际 %d", count)
	}
	got, _ = repo.GetSourceState(ctx, "https://a.example.com")
	if got.LoginInfo != `{"邮箱":"new@e.com"}` {
		t.Fatalf("更新未生效: %+v", got)
	}
}

// TestDeleteSourceAlsoClearsState 删除书源应连带清理登录态。
func TestDeleteSourceAlsoClearsState(t *testing.T) {
	repo := newReaderTestRepo(t)
	ctx := t.Context()

	src := &model.ReaderBookSource{Name: "源", SourceURL: "https://b.example.com", Enabled: true}
	if err := repo.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: "https://b.example.com", LoginInfo: `{"a":"b"}`,
	}); err != nil {
		t.Fatal(err)
	}

	if err := repo.DeleteSource(ctx, src.ID); err != nil {
		t.Fatal(err)
	}
	st, err := repo.GetSourceState(ctx, "https://b.example.com")
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal(err)
	}
	if st != nil {
		t.Fatalf("书源删除后登录态应一并清理，实际仍在: %+v", st)
	}
}

// TestSaveSourceStateAfterSourceDeleted 回归：书源删除后，同一 source_url 的状态必须还能存。
//
// source_url 上的唯一索引覆盖软删行，而 DeleteSource 曾经只做软删：
// 之后 SaveSourceState 的 First（默认排除软删行）查不到 → Create 撞唯一约束，
// 表现为「保存书源会话状态失败: UNIQUE constraint failed」，
// cookie / 登录态从此永远存不进去（删过或重导入过的书源必现）。
func TestSaveSourceStateAfterSourceDeleted(t *testing.T) {
	repo := newReaderTestRepo(t)
	ctx := t.Context()
	const url = "https://d.example.com"

	src := &model.ReaderBookSource{Name: "源", SourceURL: url, Enabled: true}
	if err := repo.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: url, Cookies: `{"example.com":"a=1"}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSource(ctx, src.ID); err != nil {
		t.Fatal(err)
	}

	// 重新导入同 URL 的书源，再存一次状态
	again := &model.ReaderBookSource{Name: "源", SourceURL: url, Enabled: true}
	if err := repo.CreateSource(ctx, again); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: url, Cookies: `{"example.com":"a=2"}`,
	}); err != nil {
		t.Fatalf("书源删除/重导入后状态必须还能保存: %v", err)
	}
	st, err := repo.GetSourceState(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if st == nil || st.Cookies != `{"example.com":"a=2"}` {
		t.Fatalf("状态未写入: %+v", st)
	}
}

// TestSaveSourceStateRevivesSoftDeletedRow 回归：老数据里已被软删的状态行要能复活。
//
// 修复前 DeleteSource 是软删，历史库里可能已经躺着软删行；
// 保存时必须把它救活，不能去 INSERT 撞唯一约束。
func TestSaveSourceStateRevivesSoftDeletedRow(t *testing.T) {
	repo := newReaderTestRepo(t)
	ctx := t.Context()
	const url = "https://e.example.com"

	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: url, Cookies: `{"example.com":"old=1"}`,
	}); err != nil {
		t.Fatal(err)
	}
	// 造出老版本 DeleteSource 留下的样子：行还在但被软删
	if err := repo.db.Exec(
		"update reader_source_states set deleted_at = ? where source_url = ?",
		time.Now(), url).Error; err != nil {
		t.Fatal(err)
	}

	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: url, Cookies: `{"example.com":"new=2"}`,
	}); err != nil {
		t.Fatalf("软删过的历史行应被复活，而不是撞唯一约束: %v", err)
	}
	st, err := repo.GetSourceState(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if st == nil || st.Cookies != `{"example.com":"new=2"}` {
		t.Fatalf("复活后状态未写入: %+v", st)
	}
}

// TestUpdateSourceStateFieldsPartial 按字段更新不能碰其它列。
//
// 回归背景：会话状态原先只有整行覆盖写，阅读链路里随便一个请求（Cookie 有
// 变化就会 flush）结束都可能把设置页刚保存的源变量覆盖回旧快照，
// 表现为「设置生效过，重启后又是默认」。
func TestUpdateSourceStateFieldsPartial(t *testing.T) {
	repo := newReaderTestRepo(t)
	ctx := t.Context()
	const url = "https://partial.example.com"

	// 行不存在时返回 found=false，由调用方决定是否新建
	if found, err := repo.UpdateSourceStateFields(ctx, url, map[string]any{
		"cookies": `{"example.com":"a=1"}`,
	}); err != nil || found {
		t.Fatalf("缺失行应返回 found=false: found=%v err=%v", found, err)
	}
	if st, _ := repo.GetSourceState(ctx, url); st != nil {
		t.Fatalf("缺失行不应被隐式创建: %+v", st)
	}

	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: url,
		Variable:  `{"线路":"https://v1.example.com"}`,
		LoginInfo: `{"邮箱":"u@e.com"}`,
	}); err != nil {
		t.Fatal(err)
	}

	// 只更新 Cookie：变量与登录信息必须原样保留
	found, err := repo.UpdateSourceStateFields(ctx, url, map[string]any{
		"cookies": `{"example.com":"a=2"}`,
	})
	if err != nil || !found {
		t.Fatalf("更新失败: found=%v err=%v", found, err)
	}
	st, err := repo.GetSourceState(ctx, url)
	if err != nil || st == nil {
		t.Fatalf("读回失败: %v", err)
	}
	if st.Cookies != `{"example.com":"a=2"}` {
		t.Fatalf("Cookie 未更新: %q", st.Cookies)
	}
	if st.Variable != `{"线路":"https://v1.example.com"}` {
		t.Fatalf("部分更新不应改动源变量: %q", st.Variable)
	}
	if st.LoginInfo != `{"邮箱":"u@e.com"}` {
		t.Fatalf("部分更新不应改动登录信息: %q", st.LoginInfo)
	}
}

// TestUpdateSourceStateFieldsRevivesSoftDeletedRow 部分更新同样要能复活软删行。
func TestUpdateSourceStateFieldsRevivesSoftDeletedRow(t *testing.T) {
	repo := newReaderTestRepo(t)
	ctx := t.Context()
	const url = "https://partial-deleted.example.com"

	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: url, Variable: `{"线路":"old"}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.Exec(
		"update reader_source_states set deleted_at = ? where source_url = ?",
		time.Now(), url).Error; err != nil {
		t.Fatal(err)
	}

	if found, err := repo.UpdateSourceStateFields(ctx, url, map[string]any{
		"variable": `{"线路":"new"}`,
	}); err != nil || !found {
		t.Fatalf("软删行更新失败: found=%v err=%v", found, err)
	}
	st, err := repo.GetSourceState(ctx, url)
	if err != nil || st == nil {
		t.Fatalf("软删行应被复活: %v", err)
	}
	if st.Variable != `{"线路":"new"}` {
		t.Fatalf("更新未生效: %q", st.Variable)
	}
}

// TestImportUpdateKeepsSourceState 重新导入书源（更新 RawJSON）不应丢失登录态。
func TestImportUpdateKeepsSourceState(t *testing.T) {
	repo := newReaderTestRepo(t)
	ctx := t.Context()

	src := &model.ReaderBookSource{Name: "源", SourceURL: "https://c.example.com", RawJSON: `{"v":1}`}
	if err := repo.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSourceState(ctx, &model.ReaderSourceState{
		SourceURL: "https://c.example.com", LoginInfo: `{"k":"keep"}`,
	}); err != nil {
		t.Fatal(err)
	}

	// 模拟导入更新：只改书源自身字段
	src.RawJSON = `{"v":2}`
	if err := repo.UpdateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	st, err := repo.GetSourceState(ctx, "https://c.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if st == nil || st.LoginInfo != `{"k":"keep"}` {
		t.Fatalf("更新书源后登录态丢失: %+v", st)
	}
}
