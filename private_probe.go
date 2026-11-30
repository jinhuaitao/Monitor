package main

// ================= 私网 / 保留地址拦截 =================
//
// 探测目标与 Webhook 若可任意填内网地址，面板的「连通性测试」与
// Agent 就成了打内网与云元数据（169.254.169.254）的跳板。
// 默认拦截：环回、RFC1918、链路本地、ULA、未指定地址，
// 并覆盖十进制整数、十六进制、八进制这些 inet_aton 风格的写法
// （2130706433 / 0x7f000001 / 0177.0.0.1 都等于 127.0.0.1）。
//
// 但监控内网机器本身是正当用途，所以留了一个管理员开关
// allow_private_probes（默认关）：打开后私网目标放行，
// 开关经心跳响应下发给 Agent，面板与 Agent 口径一致。
// 注意：这里只判定字面 IP / localhost，域名解析后的重绑定不在此列。

import (
	"net"
	"strconv"
	"strings"
	"sync/atomic"
)

// agentAllowPrivate Agent 进程内的私网放行标记，由服务端心跳响应下发
var agentAllowPrivate atomic.Bool

func allowPrivateProbes() bool {
	globalConfig.RLock()
	v := globalConfig.AllowPrivateProbes
	globalConfig.RUnlock()
	if v {
		return true
	}
	return agentAllowPrivate.Load()
}

// parseLooseIPv4 解析 inet_aton 风格的 IPv4 写法（普通点分 / 整数 / 十六 / 八进制）
func parseLooseIPv4(s string) (net.IP, bool) {
	if ip := net.ParseIP(s); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4, true
		}
		return nil, false
	}
	parsePart := func(part string) (uint64, bool) {
		if part == "" {
			return 0, false
		}
		base := 10
		digits := part
		switch {
		case len(part) > 2 && (part[:2] == "0x" || part[:2] == "0X"):
			base, digits = 16, part[2:]
		case len(part) > 1 && part[0] == '0':
			base, digits = 8, part[1:]
		}
		n, err := strconv.ParseUint(digits, base, 32)
		return n, err == nil
	}
	parts := strings.Split(s, ".")
	if len(parts) == 1 {
		n, ok := parsePart(parts[0])
		if !ok || n > 0xFFFFFFFF {
			return nil, false
		}
		return net.IPv4(byte(n>>24), byte(n>>16), byte(n>>8), byte(n)), true
	}
	if len(parts) != 4 {
		return nil, false
	}
	b := make([]byte, 4)
	for i, part := range parts {
		n, ok := parsePart(part)
		if !ok || n > 255 {
			return nil, false
		}
		b[i] = byte(n)
	}
	return net.IPv4(b[0], b[1], b[2], b[3]), true
}

// isPrivateHost 判断主机字面量是否为私网 / 保留地址（域名返回 false）
func isPrivateHost(host string) bool {
	h := strings.TrimSpace(strings.Trim(strings.ToLower(host), "[]"))
	if h == "" {
		return false
	}
	if h == "localhost" {
		return true
	}
	if ip, ok := parseLooseIPv4(h); ok {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified()
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified()
	}
	return false
}

// isPrivateURLHost 提取 URL 的主机并做私网判定（Webhook 校验用）
func isPrivateURLHost(rawURL string) bool {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return false
	}
	host := u
	if i := strings.Index(u, "://"); i >= 0 {
		host = u[i+3:]
	}
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return isPrivateHost(host)
}
