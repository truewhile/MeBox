package reader

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestSourceStatePartialFlush 回归：请求结束只落库自己改过的字段。
//
// 修复前每次 flush 都整行覆盖：阅读链路里的慢请求（章节预取、听书、搜索、
// 目录刷新）只要 Cookie 有变化就会把开始时的旧快照整行写回，把设置页刚保存
// 的源变量覆盖掉——用户看到的就是「设置本次生效，重启后又是默认」。
func TestSourceStatePartialFlush(t *testing.T) {
	svc, _ := newLoginTestService(t)
	ctx := t.Context()
	const url = "https://stale.example.com"

	// 一次慢请求开始时的快照（源变量为空），一直活到设置页保存之后。
	stale := svc.newSourceState(ctx, url)

	// 设置页保存新变量（另一次请求）。
	fresh := svc.newSourceState(ctx, url)
	fresh.SetVariable(`{"线路":"https://v2.example.com","段评设置":{"段评开关":"true"}}`)
	fresh.flush()

	// 慢请求结束，只带回了 Cookie。
	stale.SetCookie(url, "qttoken=abc")
	stale.flush()

	got := svc.newSourceState(ctx, url)
	if v := got.GetVariable(); !strings.Contains(v, "v2.example.com") {
		t.Fatalf("慢请求不应把源变量覆盖回旧快照: %q", v)
	}
	if ck := got.GetCookie(url); !strings.Contains(ck, "qttoken=abc") {
		t.Fatalf("Cookie 未落库: %q", ck)
	}
}

// TestSourceStateFlushIgnoresCancelledRequest 请求被客户端取消后状态仍要落库。
//
// 设置页的保存发生在登录请求的尾段：用户点「完成」后马上关面板/切页，
// App 会取消请求（closeSourceLogin 会 cancel 登录任务），用原 context
// 落库只会失败并留一条 warn，设置被静默丢弃。
func TestSourceStateFlushIgnoresCancelledRequest(t *testing.T) {
	svc, _ := newLoginTestService(t)
	ctx := t.Context()
	const url = "https://cancel.example.com"

	reqCtx, cancel := context.WithCancel(ctx)
	st := svc.newSourceState(reqCtx, url)
	cancel() // 模拟客户端断开：此时请求 context 已不可用

	st.SetVariable(`{"线路":"https://v3.example.com"}`)
	st.flush()

	got := svc.newSourceState(ctx, url).GetVariable()
	if !strings.Contains(got, "v3.example.com") {
		t.Fatalf("取消请求后状态仍应落库: %q", got)
	}
}

// TestSourceStateKeyWritePreservesNestedSettings 回归：目录规则 java.put 写
// book_id 时，不能把源变量里的嵌套「更多设置」等对象清空，否则用户保存的
// 搜索模式（听书）会退回默认小说。
func TestSourceStateKeyWritePreservesNestedSettings(t *testing.T) {
	svc, _ := newLoginTestService(t)
	ctx := t.Context()
	const url = "https://guangyu.example.com"

	st := svc.newSourceState(ctx, url)
	st.SetVariable(`{"线路":"https://v1.example.com","云端配置":{"hosts":["https://v1.example.com"]},"更多设置":{"搜索模式":"听书","显示图片":"true"}}`)
	st.SetVariableKey("book_id", "MjI2")
	st.flush()

	saved := svc.newSourceState(ctx, url)
	if got := saved.GetVariableKey("book_id"); got != "MjI2" {
		t.Fatalf("book_id = %q", got)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(saved.GetVariable()), &parsed); err != nil {
		t.Fatalf("源变量不是合法 JSON: %v", err)
	}
	settings, ok := parsed["更多设置"].(map[string]any)
	if !ok || settings["搜索模式"] != "听书" {
		t.Fatalf("写 book_id 后搜索模式丢失: %#v", parsed["更多设置"])
	}
	cloud, ok := parsed["云端配置"].(map[string]any)
	if !ok || cloud["hosts"] == nil {
		t.Fatalf("写 book_id 后云端配置丢失: %#v", parsed["云端配置"])
	}
}
