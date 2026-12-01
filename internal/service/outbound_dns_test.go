package service

// 回归测试：系统没有 /etc/resolv.conf（Android/Termux、distroless 容器）时，
// 外网请求必须走 MEBOX_DNS 兜底解析器，而不是打到 localhost:53 上失败。
//
// 用一个本机 UDP DNS 桩服务验证真实解析链路，不依赖外网。

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// startDNSStub 起一个最小 UDP DNS 服务：A 查询一律回固定 IPv4，AAAA 回空。
func startDNSStub(t *testing.T, answer net.IP) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动 DNS 桩失败: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			q := buf[:n]
			// 定位问题段结束位置
			off := 12
			for off < n && q[off] != 0 {
				off += int(q[off]) + 1
			}
			off++ // 跳过结尾 0
			if off+4 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(q[off : off+2])
			questionEnd := off + 4

			resp := make([]byte, 12, 12+questionEnd-12+16)
			copy(resp[0:2], q[0:2]) // ID
			resp[2] = 0x81          // QR=1 RD=1
			resp[3] = 0x80          // RA=1, RCODE=0
			binary.BigEndian.PutUint16(resp[4:6], 1) // QDCOUNT
			if qtype == 1 {                          // A
				binary.BigEndian.PutUint16(resp[6:8], 1) // ANCOUNT
			}
			resp = append(resp, q[12:questionEnd]...)
			if qtype == 1 {
				resp = append(resp, 0xC0, 0x0C) // 指向问题段的名字
				resp = append(resp, 0x00, 0x01) // TYPE A
				resp = append(resp, 0x00, 0x01) // CLASS IN
				resp = append(resp, 0x00, 0x00, 0x00, 0x3C)
				resp = append(resp, 0x00, 0x04)
				resp = append(resp, answer.To4()...)
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return pc.LocalAddr().String()
}

func TestResolvConfUsable(t *testing.T) {
	dir := t.TempDir()

	missing := filepath.Join(dir, "nope.conf")
	if resolvConfUsable(missing) {
		t.Errorf("文件不存在应视为不可用")
	}

	empty := filepath.Join(dir, "empty.conf")
	if err := os.WriteFile(empty, []byte("# no nameserver here\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resolvConfUsable(empty) {
		t.Errorf("只有注释应视为不可用")
	}

	ok := filepath.Join(dir, "ok.conf")
	if err := os.WriteFile(ok, []byte("search lan\nnameserver 192.168.1.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !resolvConfUsable(ok) {
		t.Errorf("含 nameserver 应视为可用")
	}
	if r := outboundResolver(ok); r != nil {
		t.Errorf("系统配置可用时不应覆盖默认解析器")
	}
}

func TestOutboundResolverFallsBackToConfiguredDNS(t *testing.T) {
	stub := startDNSStub(t, net.IPv4(10, 1, 2, 3))
	t.Setenv("MEBOX_DNS", stub)

	missing := filepath.Join(t.TempDir(), "nope.conf")
	resolver := outboundResolver(missing)
	if resolver == nil {
		t.Fatalf("系统无 resolv.conf 时必须给出兜底解析器")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := resolver.LookupHost(ctx, "meta.example.test")
	if err != nil {
		t.Fatalf("兜底解析失败: %v", err)
	}
	if len(addrs) == 0 || addrs[0] != "10.1.2.3" {
		t.Fatalf("解析结果不符: %v", addrs)
	}
}

func TestOutboundDNSServer(t *testing.T) {
	t.Setenv("MEBOX_DNS", "")
	if got, tcp := outboundDNSServer(); got != defaultOutboundDNS || tcp {
		t.Errorf("默认应为 %s/udp，实得 %s/tcp=%v", defaultOutboundDNS, got, tcp)
	}
	t.Setenv("MEBOX_DNS", "192.168.1.1")
	if got, _ := outboundDNSServer(); got != "192.168.1.1:53" {
		t.Errorf("省略端口应补 :53，实得 %s", got)
	}
	t.Setenv("MEBOX_DNS", "192.168.1.1:5353")
	if got, _ := outboundDNSServer(); got != "192.168.1.1:5353" {
		t.Errorf("带端口应原样保留，实得 %s", got)
	}
	t.Setenv("MEBOX_DNS", "tcp://1.1.1.1")
	if got, tcp := outboundDNSServer(); got != "1.1.1.1:53" || !tcp {
		t.Errorf("tcp:// 前缀应生效，实得 %s/tcp=%v", got, tcp)
	}
	t.Setenv("MEBOX_DNS", "1.1.1.1,8.8.8.8")
	if got, _ := outboundDNSServer(); got != "1.1.1.1:53" {
		t.Errorf("多值应取第一个，实得 %s", got)
	}
	// 配成域名会依赖解析器自举，必须回退默认
	t.Setenv("MEBOX_DNS", "dns.alidns.com")
	if got, _ := outboundDNSServer(); got != defaultOutboundDNS {
		t.Errorf("非 IP 应回退默认，实得 %s", got)
	}
}

// 只有 loopback nameserver 的 resolv.conf 在 Termux 上很常见，必须判为不可用。
func TestResolvConfLoopbackIsUnusable(t *testing.T) {
	dir := t.TempDir()
	loop := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(loop, []byte("nameserver ::1\nnameserver 127.0.0.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resolvConfUsable(loop) {
		t.Fatalf("只有 loopback nameserver 应判为不可用")
	}
	good := filepath.Join(dir, "good.conf")
	if err := os.WriteFile(good, []byte("nameserver ::1\nnameserver 223.5.5.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !resolvConfUsable(good) {
		t.Fatalf("含一个可用 nameserver 应判为可用")
	}
}

// MEBOX_DNS 显式配置必须优先于「存在但没有用」的 resolv.conf。
func TestExplicitDNSOverridesBadResolvConf(t *testing.T) {
	dir := t.TempDir()
	loop := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(loop, []byte("nameserver ::1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEBOX_DNS", "223.5.5.5")
	if r := outboundResolver(loop); r == nil {
		t.Fatalf("resolv.conf 只有 ::1 且配有 MEBOX_DNS 时应启用兜底解析器")
	}
	t.Setenv("MEBOX_DNS", "")
	good := filepath.Join(dir, "good.conf")
	if err := os.WriteFile(good, []byte("nameserver 8.8.8.8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := outboundResolver(good); r != nil {
		t.Fatalf("系统配置可用且未显式指定时不应覆盖")
	}
}
