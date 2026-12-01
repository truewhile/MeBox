package cloud

// 回归测试：openListPathEscape 必须幂等。
//
// 背景：OpenList 的 File-Path 参数需要 URL 编码后的路径，原实现无条件对每段做
// url.PathEscape，导致上游已经编码过的路径被二次编码（%E7 → %25E7、%20 → %2520），
// 请求落到 SPA 首页而不是文件。
//
// 运行：go test ./internal/service/cloud -run TestOpenListPathEscapeIdempotent -v

import (
	"strings"
	"testing"
)

func TestOpenListPathEscapeIdempotent(t *testing.T) {
	const raw = "123yun/emby/电影/731 (2025)/poster.jpg"
	const want = "123yun/emby/%E7%94%B5%E5%BD%B1/731%20%282025%29/poster.jpg"

	if got := openListPathEscape(raw); got != want {
		t.Fatalf("编码结果不符: got=%q want=%q", got, want)
	}

	inputs := []string{
		"/" + raw,
		raw,
		want,
		"a/b#c?d",
	}
	for _, in := range inputs {
		once := openListPathEscape(in)
		twice := openListPathEscape(once)
		if once != twice {
			t.Errorf("非幂等: in=%q once=%q twice=%q", in, once, twice)
		}
		if strings.Contains(twice, "%25E7") || strings.Contains(twice, "%2520") {
			t.Errorf("出现二次编码: in=%q out=%q", in, twice)
		}
	}
}
