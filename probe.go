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
	"strings"
	"time"
)

// probeTarget 按目标类型执行一次探测
func probeTarget(t PingTargetConfig) (int64, string) {
	t = normalizePingTarget(t)
	timeout := time.Duration(t.Timeout) * time.Second
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = 2 * time.Second
	}

	switch t.Type {
	case "http", "https":
		return probeHTTP(t.Target, timeout, t.Expect, t.Insecure)
	case "tcp":
		start := time.Now()
		addr := t.Target
		if !strings.Contains(addr, ":") {
			addr += ":80"
		}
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
