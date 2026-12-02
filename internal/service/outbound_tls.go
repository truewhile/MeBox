package service

// 与 outbound_dns.go 同一类问题：纯 Go 静态二进制（CGO_ENABLED=0）在 Android /
// Termux、distroless 这类没有 /etc/ssl/certs 的环境里，SystemCertPool 返回空池，
// 任何 HTTPS 请求都会失败：
//
//	Get "https://...cjjd19.com/...": tls: failed to verify certificate:
//	x509: certificate signed by unknown authority
//
// 这里在系统根证书不可用时，从常见位置（Termux $PREFIX、Android 系统 CA 目录、
// 各发行版 bundle）补一份；系统证书正常时返回 nil，行为与官方二进制一致。
//
// 也可以用 SSL_CERT_FILE / SSL_CERT_DIR 显式指定，此时不做任何兜底。

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
)

// defaultCACandidates 是系统根证书的常见位置（文件或目录）。
var defaultCACandidates = []string{
	// Termux（$PREFIX 通常为 /data/data/com.termux/files/usr）
	"/data/data/com.termux/files/usr/etc/tls/cert.pem",
	"/data/data/com.termux/files/usr/etc/ca-certificates/cacert.pem",
	// 主流发行版
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/ssl/cert.pem",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	// Android 系统 CA（目录，文件名为哈希）
	"/system/etc/security/cacerts",
	"/apex/com.android.conscrypt/cacerts",
	"/etc/security/cacerts",
}

// caCandidates 返回候选路径，$PREFIX 存在时排最前（Termux 场景）。
func caCandidates() []string {
	out := make([]string, 0, len(defaultCACandidates)+1)
	if p := strings.TrimSpace(os.Getenv("PREFIX")); p != "" {
		out = append(out, filepath.Join(p, "etc/tls/cert.pem"))
	}
	return append(out, defaultCACandidates...)
}

// outboundTLSConfig 返回带兜底根证书的 TLS 配置；系统根证书可用时返回 nil。
func outboundTLSConfig() *tls.Config {
	// 用户显式指定根证书位置时，交给 Go 默认逻辑，不覆盖。
	if strings.TrimSpace(os.Getenv("SSL_CERT_FILE")) != "" || strings.TrimSpace(os.Getenv("SSL_CERT_DIR")) != "" {
		return nil
	}
	// 注意：Linux 上 crypto/x509 的 loadOnDiskRoots 在「一个证书文件都不存在」时
	// 返回的仍是**非空指针的空池**（roots.len()==0 但 firstErr==nil），
	// 所以不能用 pool != nil 判断，必须判断池里到底有没有证书。
	pool, err := x509.SystemCertPool()
	if !needsCAFallback(pool, err) {
		return nil
	}
	fallback := loadRootCAs(caCandidates())
	if fallback == nil {
		return nil
	}
	return &tls.Config{RootCAs: fallback}
}

// needsCAFallback 判断系统根证书是否「不可用」，需要兜底。
func needsCAFallback(pool *x509.CertPool, err error) bool {
	return err != nil || certPoolEmpty(pool)
}

// certPoolEmpty 判断根证书池是否一张证书都没有。
//
// Windows / macOS 的 SystemCertPool 是「系统托管 + 懒加载」，池内看不到条目，
// 但它是可用的；x509.CertPool.Equal 会把 systemPool 标志不同的两个池判为不相等，
// 正好可以用来区分「系统托管池」和「读了目录但什么都没读到的空池」。
func certPoolEmpty(pool *x509.CertPool) bool {
	if pool == nil {
		return true
	}
	return pool.Equal(x509.NewCertPool())
}

// loadRootCAs 依次读取候选文件/目录里的 PEM 证书；一个都没读到返回 nil。
func loadRootCAs(paths []string) *x509.CertPool {
	pool := x509.NewCertPool()
	added := false
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if addPEMFile(pool, p) {
				added = true
			}
			continue
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if addPEMFile(pool, filepath.Join(p, e.Name())) {
				added = true
			}
		}
	}
	if !added {
		return nil
	}
	return pool
}

// addPEMFile 把单个文件里的 PEM 证书追加进池，返回是否至少追加了一张。
func addPEMFile(pool *x509.CertPool, path string) bool {
	data, err := os.ReadFile(path) // #nosec G304 -- 路径来自固定候选列表或测试临时目录
	if err != nil || len(data) == 0 {
		return false
	}
	return pool.AppendCertsFromPEM(data)
}
