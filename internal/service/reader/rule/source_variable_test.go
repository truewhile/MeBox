package rule

import (
	"encoding/json"
	"strings"
	"testing"
)

// 回归：光遇聚合把「云端配置」「更多设置」等嵌套对象和「线路」这类字符串
// 存在同一份源变量里。目录规则里的 java.put('book_id', ...) 只应写入这一个键，
// 旧实现按 map[string]string 解码后整体写回，会把嵌套对象清空，用户刚保存的
// 搜索模式（听书）随即丢失，搜索退回默认小说。
func TestSourceVariablePutPreservesNestedValues(t *testing.T) {
	const raw = `{"线路":"https://v1.example.com","云端配置":{"hosts":["https://v1.example.com"],"version":"20260926"},"更多设置":{"搜索模式":"听书","显示图片":"true"}}`

	updated := SourceVariablePut(raw, "book_id", "MjI2")

	var parsed map[string]any
	if err := json.Unmarshal([]byte(updated), &parsed); err != nil {
		t.Fatalf("写回结果不是合法 JSON: %v (%s)", err, updated)
	}
	if got := parsed["book_id"]; got != "MjI2" {
		t.Fatalf("book_id = %#v，期望 MjI2", got)
	}
	if got := parsed["线路"]; got != "https://v1.example.com" {
		t.Fatalf("线路 = %#v", got)
	}
	settings, ok := parsed["更多设置"].(map[string]any)
	if !ok {
		t.Fatalf("更多设置 被破坏: %#v", parsed["更多设置"])
	}
	if got := settings["搜索模式"]; got != "听书" {
		t.Fatalf("搜索模式 = %#v，期望 听书", got)
	}
	cloud, ok := parsed["云端配置"].(map[string]any)
	if !ok || cloud["version"] != "20260926" {
		t.Fatalf("云端配置 被破坏: %#v", parsed["云端配置"])
	}

	if got := SourceVariableGet(updated, "更多设置"); !strings.Contains(got, `"搜索模式":"听书"`) {
		t.Fatalf("按键读取嵌套对象 = %q", got)
	}
	if got := SourceVariableGet(updated, "book_id"); got != "MjI2" {
		t.Fatalf("按键读取字符串 = %q", got)
	}
	if got := SourceVariableGet(updated, "missing"); got != "" {
		t.Fatalf("缺失键 = %q，期望空串", got)
	}
}
