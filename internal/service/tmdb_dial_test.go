package service

// 校验钉选开关与上游既有入口的优先级：
// 配置了 secrets.tmdb_api_proxy 时不能动 Transport，避免破坏反代。

import (
	"net/http"
	"testing"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
)

func TestTMDbPinEligible(t *testing.T) {
	cases := []struct {
		base string
		want bool
	}{
		{"", true},
		{"https://api.themoviedb.org/3", true},
		{"https://api.tmdb.org/3", true},
		{"http://api.themoviedb.org:8080/3", true},
		{"https://tmdb.example.com/3", false},
		{"http://127.0.0.1:8080/3", false},
		{"://bad", false},
	}
	for _, tc := range cases {
		if got := tmdbPinEligible(tc.base); got != tc.want {
			t.Errorf("tmdbPinEligible(%q) = %v，期望 %v", tc.base, got, tc.want)
		}
	}
}

func TestShouldPinTMDbRespectsProxyConfig(t *testing.T) {
	t.Setenv("MEBOX_TMDB_DOH", "")

	if !shouldPinTMDb(&config.Config{}) {
		t.Fatalf("默认配置应启用钉选")
	}
	withProxy := &config.Config{Secrets: config.SecretsConfig{TMDbAPIProxy: "https://tmdb.my-proxy.test/3"}}
	if shouldPinTMDb(withProxy) {
		t.Fatalf("配置了反代时不应启用钉选")
	}
	if shouldPinTMDb(nil) {
		t.Fatalf("nil 配置不应启用钉选")
	}
}

func TestShouldPinTMDbRespectsKillSwitch(t *testing.T) {
	t.Setenv("MEBOX_TMDB_DOH", "0")
	if shouldPinTMDb(&config.Config{}) {
		t.Fatalf("MEBOX_TMDB_DOH=0 时应关闭钉选")
	}
}

func TestWithTMDBDirectDialInjectsDialContext(t *testing.T) {
	base := &http.Transport{}
	wrapped, ok := withTMDBDirectDial(base, zap.NewNop()).(*http.Transport)
	if !ok {
		t.Fatalf("应返回 *http.Transport")
	}
	if wrapped == base {
		t.Fatalf("必须克隆，不能改动调用方传入的 Transport")
	}
	if wrapped.DialContext == nil {
		t.Fatalf("克隆后的 Transport 应带钉选 DialContext")
	}
	if base.DialContext != nil {
		t.Fatalf("原 Transport 不应被改动")
	}
}

func TestWithTMDBDirectDialPassesThroughUnknownTransport(t *testing.T) {
	base := &passthroughTransport{base: http.DefaultTransport}
	wrapped := withTMDBDirectDial(base, zap.NewNop())
	if _, ok := wrapped.(passthroughTransport); !ok {
		t.Fatalf("无法注入 DialContext 时应原样包一层透传，实得 %T", wrapped)
	}
}
