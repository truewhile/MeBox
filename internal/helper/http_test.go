package helper

import (
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// 本文件：压缩相关的回归测试。
//
// 背景：预设头里曾显式写 `Accept-Encoding: gzip, deflate, br`，导致 net/http
// 不再自动解压（它只在调用方没设置该头时才解压），压缩字节直接进入规则层。

// TestHeaderPresetsAcceptIsWildcard 预设 Accept 不得首选 text/html。
//
// 背景：DRF（Django REST framework）等会做内容协商的后端，在 Accept 首选
// text/html 时返回「可浏览 HTML 页面」而不是 JSON，书源 JSONPath 因此永远
// 解析出 0 条（拷贝轻小说源在 MeBox 搜不到、在阅读 App 能搜到的根因）。
func TestHeaderPresetsAcceptIsWildcard(t *testing.T) {
	got := HTTPHeaderPresets()["Accept"]
	if got != "*/*" {
		t.Fatalf("Accept 预设应为 */*（对齐 legado/OkHttp），实际 %q", got)
	}
}

// TestHeaderPresetsDoNotSetAcceptEncoding 预设头不得设置 Accept-Encoding。
// 一旦设置，net/http 的透明解压就失效，压缩响应会以原始字节交给上层。
func TestHeaderPresetsDoNotSetAcceptEncoding(t *testing.T) {
	for k := range HTTPHeaderPresets() {
		if http.CanonicalHeaderKey(k) == "Accept-Encoding" {
			t.Fatal("HTTPHeaderPresets 不应设置 Accept-Encoding（会让 net/http 放弃自动解压）")
		}
	}
}

// TestStripAcceptEncoding 任何来源带来的 Accept-Encoding 都应被清掉。
func TestStripAcceptEncoding(t *testing.T) {
	h := http.Header{}
	h.Set("Accept-Encoding", "br, gzip")
	StripAcceptEncoding(h)
	if got := h.Get("Accept-Encoding"); got != "" {
		t.Fatalf("Accept-Encoding 未清理: %q", got)
	}
}

// TestDecompressBody gzip / deflate 响应体应被还原成明文。
func TestDecompressBody(t *testing.T) {
	payload := `{"version":"20260926"}`

	t.Run("gzip", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, _ = gz.Write([]byte(payload))
		_ = gz.Close()

		resp := &http.Response{Header: http.Header{}}
		resp.Header.Set("Content-Encoding", "gzip")
		if got := string(DecompressBody(resp, buf.Bytes())); got != payload {
			t.Fatalf("gzip 解压 = %q", got)
		}
	})

	t.Run("未压缩原样返回", func(t *testing.T) {
		resp := &http.Response{Header: http.Header{}}
		if got := string(DecompressBody(resp, []byte(payload))); got != payload {
			t.Fatalf("未压缩响应被改动: %q", got)
		}
	})

	t.Run("坏数据不 panic", func(t *testing.T) {
		resp := &http.Response{Header: http.Header{}}
		resp.Header.Set("Content-Encoding", "gzip")
		raw := []byte("not-gzip")
		if got := string(DecompressBody(resp, raw)); got != "not-gzip" {
			t.Fatalf("解压失败时应原样返回，实际 %q", got)
		}
	})

	t.Run("nil resp", func(t *testing.T) {
		if got := string(DecompressBody(nil, []byte(payload))); got != payload {
			t.Fatalf("nil resp 应原样返回，实际 %q", got)
		}
	})
}

// TestMediaChunkHTTPClientKeepsConnectionsAlive 分块媒体客户端必须复用连接。
//
// 背景：B 站 CDN 只认有界 Range，一章拆成十几个 1MiB 分块顺序取。
// NewMediaHTTPClient 为规避腾讯边缘 keep-alive RST 关了连接复用，直接用在
// 分块链路上会让每块都重做 TCP+TLS 握手并从初始拥塞窗口慢启动，跨境高 RTT
// 下带宽吃不满。分块客户端保留 HTTP/1.1 + 无整体超时，但必须 keep-alive。
func TestMediaChunkHTTPClientKeepsConnectionsAlive(t *testing.T) {
	client := NewMediaChunkHTTPClient(false)
	if client.Timeout != 0 {
		t.Fatalf("分块媒体 client 的整体 Timeout = %v，必须为 0", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport 类型 = %T", client.Transport)
	}
	if tr.DisableKeepAlives {
		t.Fatal("分块媒体 client 必须启用 keep-alive")
	}
	if tr.ForceAttemptHTTP2 || len(tr.TLSNextProto) != 0 {
		t.Fatal("分块媒体 client 必须关闭 HTTP/2")
	}

	if conns := rangeRequestConnections(t, client, 3); conns != 1 {
		t.Fatalf("3 次分块请求建了 %d 条连接，期望复用同一条（1）", conns)
	}
	// 旧的媒体客户端保持「不复用连接」：腾讯 CDN 边缘同连接取第二个大对象会 RST。
	if conns := rangeRequestConnections(t, NewMediaHTTPClient(false), 3); conns != 3 {
		t.Fatalf("旧媒体客户端 3 次请求建了 %d 条连接，期望 3（保持不变）", conns)
	}
}

func rangeRequestConnections(t *testing.T, client *http.Client, n int) int32 {
	t.Helper()
	var conns int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/16")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("abcd"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(&conns, 1)
		}
	}
	srv.Start()
	defer srv.Close()
	for range n {
		req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		req.Header.Set("Range", "bytes=0-3")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatalf("读响应失败: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("关闭响应失败: %v", err)
		}
	}
	return atomic.LoadInt32(&conns)
}
