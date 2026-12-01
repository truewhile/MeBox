package service

// 回归测试：没有系统根证书时（Android/Termux、distroless），外网 HTTPS 必须能
// 用兜底证书池校验，而不是 x509: certificate signed by unknown authority。

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// makeSelfSignedPEM 生成一张自签证书，返回 PEM 与 tls.Certificate。
func makeSelfSignedPEM(t *testing.T) (pemBytes []byte, cert tls.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "meta.example.test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"meta.example.test"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发证书失败: %v", err)
	}
	pemBytes = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return pemBytes, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestLoadRootCAs(t *testing.T) {
	pemBytes, _ := makeSelfSignedPEM(t)

	dir := t.TempDir()
	file := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(file, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if pool := loadRootCAs([]string{file}); pool == nil {
		t.Fatalf("应能从 PEM 文件加载根证书")
	}

	// 目录形式（Android 系统 CA 就是哈希文件名放一个目录）
	caDir := filepath.Join(dir, "cacerts")
	if err := os.MkdirAll(caDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, "9aef356c.0"), pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if pool := loadRootCAs([]string{caDir}); pool == nil {
		t.Fatalf("应能从目录加载根证书")
	}

	if pool := loadRootCAs([]string{filepath.Join(dir, "missing.pem")}); pool != nil {
		t.Fatalf("没有任何证书时应返回 nil")
	}
	junk := filepath.Join(dir, "junk.pem")
	if err := os.WriteFile(junk, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pool := loadRootCAs([]string{junk}); pool != nil {
		t.Fatalf("非 PEM 内容应返回 nil")
	}
}

// TestFallbackRootCAsVerifyTLS 用兜底池完整跑一次 HTTPS 校验。
func TestFallbackRootCAsVerifyTLS(t *testing.T) {
	pemBytes, cert := makeSelfSignedPEM(t)

	dir := t.TempDir()
	file := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(file, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	pool := loadRootCAs([]string{file})
	if pool == nil {
		t.Fatalf("加载失败")
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	// httptest 的 srv.Client() 自带「信任本服务证书」的池，不能用它做反例；
	// 这里只验证兜底池能真正完成一次 TLS 握手 + 证书链校验。
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("兜底池应能校验通过: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 %d", resp.StatusCode)
	}
}

func TestCertPoolEmpty(t *testing.T) {
	if !certPoolEmpty(nil) {
		t.Errorf("nil 池应视为空")
	}
	if !certPoolEmpty(x509.NewCertPool()) {
		t.Errorf("新建的池应视为空")
	}
	pemBytes, _ := makeSelfSignedPEM(t)
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		t.Fatalf("追加证书失败")
	}
	if certPoolEmpty(pool) {
		t.Errorf("有证书的池不应判为空")
	}
}

// 关键回归：Linux 上没有 CA 文件时 SystemCertPool 返回的是「非 nil 的空池」，
// 必须触发兜底，而不是因为 pool != nil 就放行。
func TestNeedsCAFallbackOnEmptyPool(t *testing.T) {
	if !needsCAFallback(x509.NewCertPool(), nil) {
		t.Fatalf("空池必须触发兜底（这正是 Termux 上的真实情形）")
	}
	pemBytes, _ := makeSelfSignedPEM(t)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	if needsCAFallback(pool, nil) {
		t.Fatalf("非空池不应触发兜底")
	}
	if !needsCAFallback(nil, errors.New("boom")) {
		t.Fatalf("SystemCertPool 报错时应触发兜底")
	}
}

func TestOutboundTLSConfigRespectsExplicitEnv(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "/custom/ca.pem")
	if cfg := outboundTLSConfig(); cfg != nil {
		t.Fatalf("显式指定 SSL_CERT_FILE 时不应覆盖")
	}
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("SSL_CERT_DIR", "/custom/certs")
	if cfg := outboundTLSConfig(); cfg != nil {
		t.Fatalf("显式指定 SSL_CERT_DIR 时不应覆盖")
	}
}
