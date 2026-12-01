package service

// 回归测试：元数据下载（STRM 同步的 nfo/图片/字幕）不得把 HTTP 错误页当成文件落盘。
//
// 背景：downloadToFile 原来只看状态码，2xx 就把响应体直接写进目标文件，导致
// OpenList / CloudDrive2 返回的 SPA 首页（200 + text/html）被当作 poster.jpg 保存；
// 空 body 也会生成 0 字节文件；同时 .tmp 在失败时不清理。
//
// 运行：go test ./internal/service -run TestDownloadToFileRejectsNonMetaContent -v

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/truewhile/MeBox/internal/service/cloud"
)

func TestDownloadToFileRejectsNonMetaContent(t *testing.T) {
	spaHTML := []byte("<!doctype html><html><head><title>OpenList</title></head><body>spa</body></html>")
	jpegHead := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46, 0x49, 0x46, 0x00, 0x01}

	cases := []struct {
		name        string
		status      int
		contentType string
		body        []byte
		wantErr     bool
	}{
		{"200 合法 JPEG", http.StatusOK, "image/jpeg", jpegHead, false},
		{"200 HTML 错误页", http.StatusOK, "text/html; charset=utf-8", spaHTML, true},
		{"200 XHTML 错误页", http.StatusOK, "application/xhtml+xml", spaHTML, true},
		{"200 空 body", http.StatusOK, "image/jpeg", nil, true},
		{"500 错误页", http.StatusInternalServerError, "text/html", spaHTML, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()

			dir := t.TempDir()
			target := filepath.Join(dir, "poster.jpg")
			link := &cloud.DirectLink{URL: srv.URL}

			err := downloadToFile(context.Background(), link, target, srv.Client())
			if tc.wantErr && err == nil {
				t.Fatalf("期望返回错误，实际成功落盘")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("期望成功，实际报错: %v", err)
			}

			if _, statErr := os.Stat(target); statErr == nil {
				if tc.wantErr {
					t.Fatalf("失败任务不应留下目标文件")
				}
				got, readErr := os.ReadFile(target)
				if readErr != nil {
					t.Fatalf("读取落盘文件失败: %v", readErr)
				}
				if !bytes.Equal(got, tc.body) {
					t.Fatalf("落盘内容与响应不一致: got=% x want=% x", got, tc.body)
				}
			} else if !tc.wantErr {
				t.Fatalf("成功任务没有生成目标文件: %v", statErr)
			}

			if _, statErr := os.Stat(target + ".tmp"); statErr == nil {
				t.Fatalf("残留临时文件 %s.tmp", target)
			}
		})
	}
}
