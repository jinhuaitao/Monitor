package main

// 本轮重构（安全与工程化）新增的单元测试：
// 每节点 Token 判定、版本只升不降、私网地址拦截（含整数/十六/八进制写法）、
// 配置密钥加解密与明文迁移语义。

import (
	"strings"
	"testing"
)

func TestHasUpdateNoDowngrade(t *testing.T) {
	cases := []struct {
		local, remote string
		want          bool
	}{
		{"v1.0.1", "v1.0.0", false},                 // 降级不触发
		{"2026.11.30-aaa", "2026.11.29-bbb", false}, // 日期版降级不触发
		{"2026.11.29-aaa", "2026.11.30-bbb", true},  // 日期版升级
		{"2026.11.30-aaa", "2026.11.30-bbb", false}, // 同日同版，哈希不同不算更新
		{"v2.0.0", "v1.9.9", false},
		{"v1.9.9", "v2.0.0", true},
	}
	for _, c := range cases {
		if got := hasUpdate(c.local, c.remote); got != c.want {
			t.Errorf("hasUpdate(%q,%q) = %v, want %v", c.local, c.remote, got, c.want)
		}
	}
}

func TestNodeTokenAuthorized(t *testing.T) {
	nodeHash := hashNodeToken("node-secret-token")
	global := "global-token-123"

	// 已迁移节点：只认自己的 Token
	if !nodeTokenAuthorized(nodeHash, global, "node-secret-token") {
		t.Error("节点 Token 应通过")
	}
	if nodeTokenAuthorized(nodeHash, global, global) {
		t.Error("已迁移节点不应再接受全局 Token")
	}
	if nodeTokenAuthorized(nodeHash, global, "wrong") {
		t.Error("错误 Token 不应通过")
	}
	if nodeTokenAuthorized(nodeHash, global, "") {
		t.Error("空 Token 不应通过")
	}
	// 老节点（无哈希）：回退全局 Token
	if !nodeTokenAuthorized("", global, global) {
		t.Error("老节点应接受全局 Token")
	}
	if nodeTokenAuthorized("", global, "node-secret-token") {
		t.Error("老节点不应接受任意 Token")
	}
}

func TestGenerateNodeToken(t *testing.T) {
	a, b := generateNodeToken(), generateNodeToken()
	if len(a) < 32 {
		t.Errorf("节点 Token 应至少 32 字符, got %d", len(a))
	}
	if a == b {
		t.Error("两次生成的 Token 不应相同")
	}
}

func TestIsPrivateHost(t *testing.T) {
	private := []string{
		"127.0.0.1", "10.0.0.5", "192.168.1.1", "172.16.0.1", "172.31.255.255",
		"169.254.169.254", "::1", "fe80::1", "fd00::1", "localhost", "0.0.0.0",
		"2130706433", // 127.0.0.1 的十进制整数写法
		"0x7f000001", // 十六进制写法
		"0177.0.0.1", // 八进制写法
		"[::1]",      // 带括号的 IPv6
	}
	for _, h := range private {
		if !isPrivateHost(h) {
			t.Errorf("isPrivateHost(%q) 应为 true", h)
		}
	}
	public := []string{
		"8.8.8.8", "1.1.1.1", "172.15.0.1", "172.32.0.1", "11.0.0.1",
		"example.com", "dns.google", "2606:4700:4700::1111",
	}
	for _, h := range public {
		if isPrivateHost(h) {
			t.Errorf("isPrivateHost(%q) 应为 false", h)
		}
	}
	if !isPrivateURLHost("http://169.254.169.254/latest/meta-data") {
		t.Error("元数据 URL 应判定为私网")
	}
	if isPrivateURLHost("https://hooks.example.com/abc") {
		t.Error("公网 Webhook 不应判定为私网")
	}
}

func TestProbeTargetBlocksPrivate(t *testing.T) {
	// 测试环境默认未开启私网放行：私网 TCP 目标应被拦截而不是真的去拨号
	ms, detail := probeTarget(PingTargetConfig{Target: "127.0.0.1:22", Type: "tcp", Enabled: true, Timeout: 2})
	if ms != -1 || !strings.Contains(detail, "拦截") {
		t.Errorf("私网目标应被拦截, got ms=%d detail=%q", ms, detail)
	}
}

func TestSecretRoundTrip(t *testing.T) {
	secretKeyForTest = make([]byte, 32)
	for i := range secretKeyForTest {
		secretKeyForTest[i] = byte(i + 1)
	}
	defer func() { secretKeyForTest = nil }()

	enc := encryptSecretValue("tg-token-abc123")
	if !isEncryptedValue(enc) {
		t.Fatalf("加密结果应带 enc:v1: 前缀, got %q", enc)
	}
	if strings.Contains(enc, "tg-token-abc123") {
		t.Error("密文不应包含明文")
	}
	dec, err := decryptSecretValue(enc)
	if err != nil || dec != "tg-token-abc123" {
		t.Errorf("解密应还原明文, got %q err=%v", dec, err)
	}
	// 明文老值：原样返回（迁移逻辑据此识别）
	if v, err := decryptSecretValue("plain-old-value"); err != nil || v != "plain-old-value" {
		t.Errorf("明文老值应原样返回, got %q err=%v", v, err)
	}
	// 篡改密文：必须报错，调用方按空值处理
	if _, err := decryptSecretValue(enc[:len(enc)-2] + "xx"); err == nil {
		t.Error("被篡改的密文应解密失败")
	}
	// 空值不加密
	if encryptSecretValue("") != "" {
		t.Error("空值应原样返回")
	}
}
