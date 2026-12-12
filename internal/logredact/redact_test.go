package logredact

import (
	"errors"
	"strings"
	"testing"
)

// 任务书第 1 条：query 里的 api_key 打码，其它参数保留。
func TestRedactSecretsURLQuery(t *testing.T) {
	raw := "https://api.tmdb.org/3/tv/1?api_key=abcdef0123456789&append_to_response=credits"
	got := RedactSecrets(raw)

	if strings.Contains(got, "abcdef0123456789") {
		t.Fatalf("api_key 明文残留: %s", got)
	}
	if !strings.Contains(got, "api_key="+Placeholder) {
		t.Fatalf("键名或占位符丢失: %s", got)
	}
	if !strings.Contains(got, "append_to_response=credits") {
		t.Fatalf("非敏感参数被破坏: %s", got)
	}
}

// 任务书第 2 条：Authorization 头保留认证方案，只打码凭据。
func TestRedactSecretsAuthorizationBearer(t *testing.T) {
	got := RedactSecrets("Authorization: Bearer abc.def.ghi")

	if strings.Contains(got, "abc.def.ghi") {
		t.Fatalf("Bearer 凭据明文残留: %s", got)
	}
	if got != "Authorization: Bearer "+Placeholder {
		t.Fatalf("期望保留 Bearer 方案，实际: %q", got)
	}
}

// 任务书第 3 条：不含敏感键的文本原样返回（包括 URL、中文、JSON）。
func TestRedactSecretsLeavesCleanTextAlone(t *testing.T) {
	cases := []string{
		"",
		"补采媒体演职员失败",
		"https://api.themoviedb.org/3/tv/254750?language=zh-CN&append_to_response=credits",
		`{"media_id":"abc","tmdb_id":254750,"media_type":"tv"}`,
		"context deadline exceeded",
		"keyboard layout switched",
	}
	for _, raw := range cases {
		if got := RedactSecrets(raw); got != raw {
			t.Fatalf("无敏感内容却被改动:\n in: %q\nout: %q", raw, got)
		}
	}
}

// 任务书第 4 条：幂等。
func TestRedactSecretsIsIdempotent(t *testing.T) {
	raw := `Get "https://api.tmdb.org/3/tv/1?api_key=abcdef0123456789&append_to_response=credits": ` +
		"context deadline exceeded; Authorization: Bearer abc.def.ghi; Cookie: a=1; b=2"
	once := RedactSecrets(raw)
	twice := RedactSecrets(once)
	thrice := RedactSecrets(RedactSecrets(once))

	if once != twice || twice != thrice {
		t.Fatalf("非幂等:\n once=%q\ntwice=%q\ntrice=%q", once, twice, thrice)
	}
	for _, secret := range []string{"abcdef0123456789", "abc.def.ghi", "a=1"} {
		if strings.Contains(once, secret) {
			t.Fatalf("%q 未被打码: %s", secret, once)
		}
	}
}

// 生产样本：整条 *url.Error 带 query 进日志。
func TestRedactSecretsProductionSample(t *testing.T) {
	raw := `fetch tmdb details 254750: Get "https://api.tmdb.org/3/tv/254750?api_key=8f14e45fceea167a5a36dedd4bea2543&append_to_response=credits,aggregate_credits": context deadline exceeded`
	got := RedactSecrets(raw)

	if strings.Contains(got, "8f14e45fceea167a5a36dedd4bea2543") {
		t.Fatalf("生产样本里的 key 未打码: %s", got)
	}
	for _, keep := range []string{"254750", "append_to_response=credits,aggregate_credits", "context deadline exceeded"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("可排查信息 %q 丢失: %s", keep, got)
		}
	}
}

// 其余键名与形态：token/sign/cookie/password/userinfo/JSON。
func TestRedactSecretsCoversOtherShapes(t *testing.T) {
	cases := []struct{ name, raw, mustVanish, mustKeep string }{
		{"oauth access_token", "https://api.example/oauth?access_token=tok-123&uid=7", "tok-123", "uid=7"},
		{"sign", "https://cdn.example/f.mp4?sign=deadbeef&t=3", "deadbeef", "t=3"},
		{"cookie", "Cookie: SESSION=abc123; Path=/", "abc123", "Cookie:"},
		{"password json", `{"password":"p@ssw0rd","user":"bob"}`, "p@ssw0rd", `"user":"bob"`},
		{"userinfo", "https://bob:s3cret@emby.example/Items/1", "s3cret", "emby.example/Items/1"},
		{"basic auth", "Authorization: Basic dXNlcjpwYXNz", "dXNlcjpwYXNz", "Basic "},
		{"x-emby-token", "http://h/Items/1?X-Emby-Token=xyz789&Fields=Path", "xyz789", "Fields=Path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.raw)
			if strings.Contains(got, tc.mustVanish) {
				t.Fatalf("明文残留 %q: %s", tc.mustVanish, got)
			}
			if !strings.Contains(got, tc.mustKeep) {
				t.Fatalf("排查信息 %q 丢失: %s", tc.mustKeep, got)
			}
		})
	}
}

func TestRedactErrorKeepsErrorsIs(t *testing.T) {
	base := errors.New(`Get "https://x/y?token=plain-secret": context canceled`)
	wrapped := RedactError(errors.Join(base, errors.New("boom")))

	if strings.Contains(wrapped.Error(), "plain-secret") {
		t.Fatalf("错误文本泄漏: %s", wrapped.Error())
	}
	if !errors.Is(wrapped, base) {
		t.Fatal("RedactError 破坏了 errors.Is")
	}
	if RedactError(nil) != nil {
		t.Fatal("RedactError(nil) 应返回 nil")
	}
	// 重复包裹不应叠加变形
	if RedactError(wrapped).Error() != wrapped.Error() {
		t.Fatal("RedactError 非幂等")
	}
}
