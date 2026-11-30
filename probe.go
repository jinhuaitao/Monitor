package main

// ================= 探测原语 =================
//
// 面板的「连通性测试」与 Agent 的实际探测共用这里的实现，
// 保证「测试时通、下发后不通」这类口径漂移不会发生。
//
// 返回值语义与 ping 一致：> 0 为耗时毫秒，-1 为失败。

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// probeTarget 按目标类型执行一次探测
func probeTarget(t PingTargetConfig) (int64, string) {
	t = normalizePingTarget(t)
	timeout := time.Duration(t.Timeout) * time.Second
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = 2 * time.Second
	}

	// 私网/保留地址默认拦截（防经探测打内网与云元数据），
	// 管理员打开 allow_private_probes 后放行（见 private_probe.go）。
	if isPrivateHost(targetHost(t)) && !allowPrivateProbes() {
		return -1, "目标为私网/保留地址，已拦截（如需监控内网请在设置中开启「允许私网探测」）"
	}

	switch t.Type {
	case "http", "https":
		return probeHTTP(t.Target, timeout, t.Expect, t.Insecure)
	case "tcp":
		start := time.Now()
		addr := tcpDialAddr(t.Target)
		conn, err := net.DialTimeout("tcp", addr, timeout)
		if err != nil {
			return -1, "TCP 连接失败: " + err.Error()
		}
		ms := time.Since(start).Milliseconds()
		conn.Close()
		if ms <= 0 {
			ms = 1
		}
		return ms, fmt.Sprintf("TCP 连接成功 (%d ms)", ms)
	default: // icmp
		ms := execPing(t.Target, int(timeout/time.Second))
		if ms <= 0 {
			return -1, "ICMP Ping 失败（目标不可达或本机无 ping 权限）"
		}
		return ms, fmt.Sprintf("ICMP 响应 (%d ms)", ms)
	}
}

// probeHTTP 发起 HTTP(S) 请求，按期望状态码判定
func probeHTTP(rawURL string, timeout time.Duration, expect int, insecure bool) (int64, string) {
	url := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(strings.ToLower(url), "http://") && !strings.HasPrefix(strings.ToLower(url), "https://") {
		url = "http://" + url
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: timeout,
		DisableKeepAlives:   true,
	}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 — 用户显式选择跳过校验
	}
	client := &http.Client{Timeout: timeout, Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("重定向次数过多")
			}
			return nil
		}}

	start := time.Now()
	resp, err := client.Get(url)
	if err != nil {
		return -1, "HTTP 请求失败: " + err.Error()
	}
	defer resp.Body.Close()
	// 只读取少量响应体，避免目标返回超大内容拖慢探测；读完也便于连接复用（这里禁用了）
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	ms := time.Since(start).Milliseconds()
	if ms <= 0 {
		ms = 1
	}

	code := resp.StatusCode
	if expect > 0 {
		if code != expect {
			return -1, fmt.Sprintf("HTTP 状态码 %d，期望 %d（%d ms）", code, expect, ms)
		}
	} else if code >= 400 {
		return -1, fmt.Sprintf("HTTP 状态码 %d（%d ms）", code, ms)
	}
	return ms, fmt.Sprintf("HTTP %d · %d ms", code, ms)
}

// ================= IPv6 能力自动识别 =================
//
// 节点没有公网 IPv6 时，IPv6 目标（如 2606:4700:4700::1111）必然探测失败，
// 会持续产生「目标不可达」误报。这里统一提供识别与跳过逻辑：
//   - Agent 侧：无 IPv6 时直接跳过探测（不产生失败样本，延迟趋势自然缺线）
//   - 面板侧：无 IPv6 时跳过该目标的告警判定，并自动解除既有告警
//
// 判定口径：存在【全局单播】IPv6 地址（排除环回 ::1、链路本地 fe80::/10、
// ULA 私有段 fc00::/7）。链路本地地址无法访问互联网，不能算"有 IPv6"。

// targetHost 提取目标的主机部分（IP 字面量或域名）。
// icmp 为裸地址；tcp 为 host:port 或 [v6]:port；http(s) 解析 URL。
func targetHost(t PingTargetConfig) string {
	t = normalizePingTarget(t)
	switch t.Type {
	case "http", "https":
		if u, err := url.Parse(t.Target); err == nil {
			return u.Hostname()
		}
		return ""
	default: // icmp / tcp
		if h, _, err := net.SplitHostPort(t.Target); err == nil {
			return h
		}
		// 无端口且含冒号：裸 IPv6 地址（SplitHostPort 无法解析这种形态）
		return t.Target
	}
}

// tcpDialAddr 把目标补全成 net.DialTimeout 可接受的 host:port。
// 裸 IPv6 字面量含多个冒号，直接传给 DialTimeout 会报 missing port；
// 必须加方括号再补默认端口。
func tcpDialAddr(target string) string {
	if ip := net.ParseIP(target); ip != nil && ip.To4() == nil {
		return net.JoinHostPort(target, "80")
	}
	if !strings.Contains(target, ":") {
		return target + ":80"
	}
	return target
}

// isIPv6Target 判断目标是否为 IPv6 字面量地址。域名一律返回 false
// （域名是否可达由实际探测决定，无法静态预判）。
func isIPv6Target(t PingTargetConfig) bool {
	h := strings.Trim(targetHost(t), "[]")
	if h == "" || !strings.Contains(h, ":") {
		return false
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.To4() == nil
}

// stripIPPrefix 去掉 CIDR 前缀长度（gopsutil 上报的地址形如 "fe80::1/64"）。
func stripIPPrefix(a string) string {
	if i := strings.Index(a, "/"); i >= 0 {
		return a[:i]
	}
	return a
}

// isUsableGlobalIPv6 判断单个地址是否为可出公网的 IPv6 全局单播地址。
func isUsableGlobalIPv6(addr string) bool {
	ip := net.ParseIP(stripIPPrefix(addr))
	if ip == nil || ip.To4() != nil {
		return false // 解析失败或 IPv4/IPv4-mapped
	}
	// 环回、链路本地、ULA 私有段、组播/未指定均不可用于公网通信
	return ip.IsGlobalUnicast() && !ip.IsLoopback() &&
		!ip.IsLinkLocalUnicast() && !ip.IsPrivate()
}

// agentHasGlobalIPv6 检测本机当前是否具备公网 IPv6 地址（结果缓存 10 分钟）。
// 仅在 Agent 探测循环中调用；带 TTL 是为了在 IPv6 后续接入（如 DHCPv6/PD
// 下发）后能自动恢复监控，而不是永久跳过。
var (
	ipv6CapMu     sync.Mutex
	ipv6CapResult bool
	ipv6CapUntil  time.Time
)

func agentHasGlobalIPv6() bool {
	ipv6CapMu.Lock()
	defer ipv6CapMu.Unlock()
	if time.Now().Before(ipv6CapUntil) {
		return ipv6CapResult
	}
	result := false
	if ifaces, err := net.Interfaces(); err == nil {
		for _, ifc := range ifaces {
			if ifc.Flags&net.FlagUp == 0 {
				continue
			}
			addrs, err := ifc.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				if isUsableGlobalIPv6(a.String()) {
					result = true
					break
				}
			}
			if result {
				break
			}
		}
	}
	ipv6CapResult = result
	ipv6CapUntil = time.Now().Add(10 * time.Minute)
	return result
}

// hasGlobalIPv6FromInterfaces 基于已采集的网卡地址快照判断节点是否有公网 IPv6。
// 面板告警判定用 —— 直接复用 Agent 心跳里上报的 interfaces，无需二次探测。
func hasGlobalIPv6FromInterfaces(ifaces []NetworkInterface) bool {
	for _, ni := range ifaces {
		for _, a := range ni.Addresses {
			if isUsableGlobalIPv6(a) {
				return true
			}
		}
	}
	return false
}
