package main

// 核心逻辑单元测试。
// 覆盖那些「写错了不会编译失败、只会悄悄产生错误行为」的纯函数：
// 版本比较、维护窗口时间判定、健康评分、输入清洗、Token 比较。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHasUpdate(t *testing.T) {
	cases := []struct {
		local, remote string
		want          bool
	}{
		{"v1.0.0", "v1.0.1", true},
		{"v1.0.1", "v1.0.1", false},
		{"dev", "v1.0.0", true},
		{"unknown", "v2.0.0", true},
		{"", "v1.0.0", true},
		{"v1.0.0", "", false},
	}
	for _, c := range cases {
		if got := hasUpdate(c.local, c.remote); got != c.want {
			t.Errorf("hasUpdate(%q,%q) = %v, want %v", c.local, c.remote, got, c.want)
		}
	}
}

func TestParseHHMM(t *testing.T) {
	valid := map[string]int{"00:00": 0, "02:30": 150, "23:59": 1439}
	for s, want := range valid {
		got, ok := parseHHMM(s)
		if !ok || got != want {
			t.Errorf("parseHHMM(%q) = %d,%v, want %d,true", s, got, ok, want)
		}
	}
	for _, s := range []string{"24:00", "12:60", "1:00", "abc", "", "12:00:00", "-1:00"} {
		if _, ok := parseHHMM(s); ok {
			t.Errorf("parseHHMM(%q) should fail", s)
		}
	}
}

func TestInDailyRange(t *testing.T) {
	mk := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, time.UTC) }
	cases := []struct {
		now        time.Time
		start, end string
		want       bool
	}{
		{mk(3, 0), "02:00", "04:00", true},
		{mk(1, 0), "02:00", "04:00", false},
		{mk(4, 0), "02:00", "04:00", false},  // 结束时刻不含
		{mk(23, 30), "23:00", "02:00", true}, // 跨午夜前半段
		{mk(1, 30), "23:00", "02:00", true},  // 跨午夜后半段
		{mk(12, 0), "23:00", "02:00", false},
	}
	for _, c := range cases {
		if got := inDailyRange(c.now, c.start, c.end); got != c.want {
			t.Errorf("inDailyRange(%s,%s,%s) = %v, want %v",
				c.now.Format("15:04"), c.start, c.end, got, c.want)
		}
	}
}

func TestWindowMatches(t *testing.T) {
	now := time.Date(2026, 1, 5, 3, 0, 0, 0, time.UTC) // 周一 03:00
	start := now.Add(-time.Hour)
	end := now.Add(time.Hour)
	once := MaintenanceWindow{Name: "一次性", Enabled: true, Kind: "once", StartAt: &start, EndAt: &end}
	if !windowMatches(once, "node-a", now) {
		t.Error("一次性窗口应命中")
	}
	once.Enabled = false
	if windowMatches(once, "node-a", now) {
		t.Error("停用窗口不应命中")
	}
	once.Enabled = true
	once.AgentID = "node-b"
	if windowMatches(once, "node-a", now) {
		t.Error("指定节点的窗口不应命中其它节点")
	}
	weekly := MaintenanceWindow{Enabled: true, Kind: "weekly", Weekdays: "0,1,2", TimeStart: "02:00", TimeEnd: "04:00"}
	if !windowMatches(weekly, "node-a", now) {
		t.Error("周一应命中 weekly 窗口（Go 中 Monday=1）")
	}
	weekly.Weekdays = "5,6"
	if windowMatches(weekly, "node-a", now) {
		t.Error("非指定星期不应命中")
	}
}

func TestNodeHealthScore(t *testing.T) {
	base := time.Now()
	mk := func(cpu, mem, disk float64) SystemStatus {
		return SystemStatus{CPUUsage: cpu, MemUsedPercent: mem, DiskUsedPercent: disk, LastUpdate: base}
	}
	if got := nodeHealthScore(mk(10, 20, 30), true); got != 100 {
		t.Errorf("健康节点应为 100, got %d", got)
	}
	if got := nodeHealthScore(mk(10, 20, 30), false); got != 0 {
		t.Errorf("离线节点应为 0, got %d", got)
	}
	high := nodeHealthScore(mk(100, 100, 100), true)
	if high < 25 || high > 35 {
		t.Errorf("满载节点健康分应显著下降, got %d", high)
	}
	if nodeHealthScore(mk(100, 100, 100), true) > nodeHealthScore(mk(50, 50, 50), true) {
		t.Error("高负载节点健康分不应高于低负载节点")
	}
}

func TestCleanField(t *testing.T) {
	if got := cleanField("  hello\x00world\n ", 20); got != "helloworld" {
		t.Errorf("cleanField 应剔除控制字符并 trim, got %q", got)
	}
	if got := cleanField("abcdef", 3); got != "abc" {
		t.Errorf("cleanField 应截断, got %q", got)
	}
	if got := cleanField("中文测试abc", 4); got != "中文测试" {
		t.Errorf("cleanField 应按 rune 截断, got %q", got)
	}
}

func TestTokenEqual(t *testing.T) {
	if !tokenEqual("abc123", "abc123") {
		t.Error("相同 token 应相等")
	}
	if tokenEqual("abc123", "abc124") {
		t.Error("不同 token 不应相等")
	}
	if tokenEqual("", "") {
		t.Error("空 token 不应视为有效匹配")
	}
}

func TestPasswordWeakness(t *testing.T) {
	if msg := passwordWeakness("admin", "12345678"); msg == "" {
		t.Error("弱口令黑名单应拦截")
	}
	if msg := passwordWeakness("admin", "Admin123!@#"); msg != "" {
		t.Errorf("强口令应通过, got %q", msg)
	}
	if msg := passwordWeakness("admin", "admin"); msg == "" {
		t.Error("与用户名相同应拦截")
	}
	if msg := passwordWeakness("admin", "abcdefgh"); msg == "" {
		t.Error("仅一类字符应拦截")
	}
}

func TestCSVFormulaInjection(t *testing.T) {
	for _, s := range []string{"=cmd", "+cmd", "-cmd", "@cmd", "\tcmd"} {
		if got := csvSafe(s); !strings.HasPrefix(got, "'") {
			t.Errorf("csvSafe(%q) 应前置单引号, got %q", s, got)
		}
	}
	if got := csvSafe("普通文本"); got != "普通文本" {
		t.Errorf("普通文本不应被改写, got %q", got)
	}
}

func TestShortHashAndHumanSize(t *testing.T) {
	if got := shortHash("12345678901234567890"); got != "123456789012" {
		t.Errorf("shortHash 截断错误: %q", got)
	}
	if got := shortHash("abc"); got != "abc" {
		t.Errorf("短串不应 panic, got %q", got)
	}
	if got := humanSize(2048); got != "2.0 KB" {
		t.Errorf("humanSize 错误: %q", got)
	}
}

func TestPingTargetBackwardCompat(t *testing.T) {
	// 老配置只有 target / alias：必须自动补 Enabled=true、Timeout=2、推断类型
	var old PingTargetConfig
	if err := json.Unmarshal([]byte(`{"target":"8.8.8.8","alias":"Google"}`), &old); err != nil {
		t.Fatal(err)
	}
	if !old.Enabled {
		t.Error("老配置应默认启用")
	}
	if old.Timeout != 2 {
		t.Errorf("老配置超时应为 2, got %d", old.Timeout)
	}
	if n := normalizePingTarget(old); n.Type != "icmp" {
		t.Errorf("无冒号目标应推断为 icmp, got %s", n.Type)
	}

	// 新配置显式 false / 自定义超时必须被尊重
	var neo PingTargetConfig
	if err := json.Unmarshal([]byte(`{"target":"1.1.1.1:53","alias":"CF","enabled":false,"timeout":5}`), &neo); err != nil {
		t.Fatal(err)
	}
	if neo.Enabled {
		t.Error("显式 enabled=false 不应被覆盖")
	}
	if neo.Timeout != 5 {
		t.Errorf("显式 timeout 应保留, got %d", neo.Timeout)
	}
	if n := normalizePingTarget(neo); n.Type != "tcp" {
		t.Errorf("带冒号目标应推断为 tcp, got %s", n.Type)
	}
}

func TestNormalizePingTarget(t *testing.T) {
	in := PingTargetConfig{Target: "  1.1.1.1  ", Alias: "  DNS ", Timeout: 99}
	out := normalizePingTarget(in)
	if out.Target != "1.1.1.1" || out.Alias != "DNS" {
		t.Errorf("应清洗空白, got %q %q", out.Target, out.Alias)
	}
	if out.Timeout != 2 {
		t.Errorf("非法超时应回落到 2, got %d", out.Timeout)
	}
	if out.Type != "icmp" {
		t.Errorf("默认应为 icmp, got %s", out.Type)
	}
}

func TestPercentile(t *testing.T) {
	sorted := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if got := percentile(sorted, 50); got != 5.5 {
		t.Errorf("P50 应为 5.5, got %v", got)
	}
	if got := percentile(sorted, 95); got < 9.5 || got > 9.6 {
		t.Errorf("P95 应约 9.55, got %v", got)
	}
	if got := percentile(nil, 95); got != 0 {
		t.Errorf("空样本应返回 0, got %v", got)
	}
	if got := percentile([]float64{7}, 95); got != 7 {
		t.Errorf("单样本应返回自身, got %v", got)
	}
}

func TestShouldRecordPingDedup(t *testing.T) {
	a, b := "agent-a", "8.8.8.8"
	pingSampleAt.Lock()
	pingSampleAt.m = make(map[string]time.Time)
	pingSampleAt.Unlock()
	if !shouldRecordPing(a, b) {
		t.Error("首次应允许记录")
	}
	if shouldRecordPing(a, b) {
		t.Error("15 秒内的重复心跳不应记录")
	}
	if !shouldRecordPing(a, "1.1.1.1") {
		t.Error("不同目标应独立记录")
	}
	if !shouldRecordPing("agent-b", b) {
		t.Error("不同节点应独立记录")
	}
}

func TestConsecutiveFails(t *testing.T) {
	targetConsecutiveFails.Lock()
	targetConsecutiveFails.m = make(map[string]int)
	targetConsecutiveFails.Unlock()

	if got := consecutiveFails("a", "8.8.8.8"); got != 0 {
		t.Errorf("初始应为 0, got %d", got)
	}
	// 直接模拟采样更新（recordPingSample 需要 db，这里测计数本身）
	k := pingKey("a", "8.8.8.8")
	for i := 1; i <= 3; i++ {
		targetConsecutiveFails.Lock()
		targetConsecutiveFails.m[k]++
		targetConsecutiveFails.Unlock()
		if got := consecutiveFails("a", "8.8.8.8"); got != i {
			t.Errorf("第 %d 次失败应为 %d, got %d", i, i, got)
		}
	}
	if got := consecutiveFails("b", "8.8.8.8"); got != 0 {
		t.Errorf("不同节点应独立计数, got %d", got)
	}
	targetConsecutiveFails.Lock()
	delete(targetConsecutiveFails.m, k)
	targetConsecutiveFails.Unlock()
	if got := consecutiveFails("a", "8.8.8.8"); got != 0 {
		t.Errorf("成功后应清零, got %d", got)
	}
}

func TestNormalizePingTargetTimeoutBounds(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{0, 2}, {-1, 2}, {31, 2}, {5, 5}, {30, 30}} {
		got := normalizePingTarget(PingTargetConfig{Target: "1.1.1.1", Timeout: tc.in}).Timeout
		if got != tc.want {
			t.Errorf("normalize timeout %d = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestAgentEnvFilePermission(t *testing.T) {
	p := "/tmp/hm-agent-env-test"
	os.Remove(p)
	defer os.Remove(p)
	if err := writeAgentEnvTo(p, "tok'123 abc"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0600 {
		t.Errorf("凭据文件权限应为 0600, got %v", st.Mode().Perm())
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "MONITOR_TOKEN=") {
		t.Errorf("应包含环境变量定义, got %q", b)
	}
	if !strings.Contains(string(b), `tok'\''123`) {
		t.Errorf("单引号应被转义, got %q", b)
	}
}

func TestSessionKeySources(t *testing.T) {
	// 环境变量：hex 形式
	os.Setenv("SESSION_KEY", strings.Repeat("ab", 32))
	os.Unsetenv("SESSION_KEY_FILE")
	got := loadOrCreateSessionKey()
	if len(got) != 32 {
		t.Errorf("hex 环境变量应解出 32 字节, got %d", len(got))
	}

	// 环境变量过短：应忽略（不 panic）
	os.Setenv("SESSION_KEY", "short")
	got = loadOrCreateSessionKey()
	if len(got) < 32 {
		t.Errorf("过短环境变量应被忽略并回落, got %d", len(got))
	}
	os.Unsetenv("SESSION_KEY")

	// 文件形式
	p := "/tmp/hm-session-key-test"
	os.WriteFile(p, []byte(strings.Repeat("cd", 32)+"\n"), 0600)
	defer os.Remove(p)
	os.Setenv("SESSION_KEY_FILE", p)
	got = loadOrCreateSessionKey()
	if len(got) != 32 {
		t.Errorf("文件密钥应解出 32 字节, got %d", len(got))
	}
	os.Unsetenv("SESSION_KEY_FILE")
}

func TestNormalizePingTargetHTTP(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://example.com/health", "https"},
		{"http://example.com", "http"},
		{"1.1.1.1:53", "tcp"},
		{"8.8.8.8", "icmp"},
		{"HTTPS://EXAMPLE.COM", "https"},
	}
	for _, c := range cases {
		got := normalizePingTarget(PingTargetConfig{Target: c.in}).Type
		if got != c.want {
			t.Errorf("normalize(%q).Type = %s, want %s", c.in, got, c.want)
		}
	}
	// 显式指定类型不能被推断覆盖
	if got := normalizePingTarget(PingTargetConfig{Target: "example.com:8080", Type: "http"}).Type; got != "http" {
		t.Errorf("显式 http 类型不应被覆盖, got %s", got)
	}
	// 非法状态码归零
	if got := normalizePingTarget(PingTargetConfig{Target: "x", Expect: 999}).Expect; got != 0 {
		t.Errorf("非法 expect 应归零, got %d", got)
	}
}

func TestSilenceMatches(t *testing.T) {
	now := time.Now()
	s := AlertSilence{AgentID: "node-a", Kind: "cpu", ExpiresAt: now.Add(time.Hour)}
	if !silenceMatches(s, "node-a", "cpu", "", now) {
		t.Error("应命中")
	}
	if silenceMatches(s, "node-b", "cpu", "", now) {
		t.Error("不同节点不应命中")
	}
	if silenceMatches(s, "node-a", "mem", "", now) {
		t.Error("不同告警类型不应命中")
	}
	if silenceMatches(s, "node-a", "cpu", "", now.Add(2*time.Hour)) {
		t.Error("过期静默不应命中")
	}
	// 全部类型
	s.Kind = "all"
	if !silenceMatches(s, "node-a", "disk", "", now) {
		t.Error("all 应命中任意类型")
	}
}

func TestAlertKeyHelpers(t *testing.T) {
	if got := baseAlertKind("@8.8.8.8@target"); got != "target" {
		t.Errorf("应为 target, got %s", got)
	}
	if got := baseAlertKind("cpu"); got != "cpu" {
		t.Errorf("应为 cpu, got %s", got)
	}
	if got := targetFromAlertKey("@8.8.8.8@target"); got != "8.8.8.8" {
		t.Errorf("目标提取错误: %s", got)
	}
	if got := targetFromAlertKey("cpu"); got != "" {
		t.Errorf("普通告警不应有目标, got %s", got)
	}
}

func TestMachineInfoBackwardCompat(t *testing.T) {
	// 老 Agent 上报不含新字段，反序列化后应为空而不是 panic
	var s SystemStatus
	if err := json.Unmarshal([]byte(`{"agent_id":"a","cpu_usage":10}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.Hostname != "" || s.Partitions != nil || s.TCPStats != nil {
		t.Errorf("老报文新字段应为空, got %+v", s)
	}
	// 新字段完整上报
	payload := `{"agent_id":"a","hostname":"node1","load1":2.5,"cpu_cores":4,"process_count":123,
		"partitions":[{"mount_point":"/","used_pct":55}],"interfaces":[{"name":"eth0"}],"tcp_stats":{"ESTABLISHED":10}}`
	if err := json.Unmarshal([]byte(payload), &s); err != nil {
		t.Fatal(err)
	}
	if s.Hostname != "node1" || s.Load1 != 2.5 || len(s.Partitions) != 1 || s.TCPStats["ESTABLISHED"] != 10 {
		t.Errorf("新字段解析错误: %+v", s)
	}
}

func TestLoadRatioLogic(t *testing.T) {
	// 4 核机器 load1=8 → 每核 2.0；1 核机器 load1=2 → 每核 2.0，应等价
	cases := []struct {
		load1 float64
		cores int
		want  float64
	}{
		{8, 4, 2}, {2, 1, 2}, {1.5, 0, 1.5}, // cores<=0 退化为 1
	}
	for _, c := range cases {
		n := c.cores
		if n <= 0 {
			n = 1
		}
		got := round1(c.load1 / float64(n))
		if got != c.want {
			t.Errorf("load1=%v cores=%d ratio=%v want %v", c.load1, c.cores, got, c.want)
		}
	}
}

func TestIsIPv6Target(t *testing.T) {
	cases := []struct {
		target, typ string
		want        bool
	}{
		{"2606:4700:4700::1111", "icmp", true},
		{"[2606:4700:4700::1111]:53", "tcp", true},
		{"2001:db8::1", "", true}, // 裸 IPv6（无端口）按形态推断为 icmp
		{"8.8.8.8:53", "tcp", false},
		{"1.1.1.1", "icmp", false},
		{"https://[2606:4700:4700::1111]/dns-query", "https", true},
		{"https://cloudflare-dns.com/dns-query", "https", false},
		{"dns.google", "icmp", false}, // 域名无法静态预判
	}
	for _, c := range cases {
		got := isIPv6Target(normalizePingTarget(PingTargetConfig{Target: c.target, Type: c.typ, Enabled: true}))
		if got != c.want {
			t.Errorf("isIPv6Target(%q, %q) = %v want %v", c.target, c.typ, got, c.want)
		}
	}
}

func TestHasGlobalIPv6FromInterfaces(t *testing.T) {
	cases := []struct {
		name   string
		ifaces []NetworkInterface
		want   bool
	}{
		{"无网卡", nil, false},
		{"仅 IPv4", []NetworkInterface{{Name: "eth0", Addresses: []string{"203.0.113.77/24"}}}, false},
		{"仅链路本地", []NetworkInterface{{Name: "eth0", Addresses: []string{"fe80::1/64"}}}, false},
		{"仅环回", []NetworkInterface{{Name: "lo", Addresses: []string{"::1/128"}}}, false},
		{"仅 ULA 私有段", []NetworkInterface{{Name: "eth0", Addresses: []string{"fd00::1/64"}}}, false},
		{"有全局 IPv6", []NetworkInterface{{Name: "eth0", Addresses: []string{"203.0.113.77/24", "2408:8207::1234/128"}}}, true},
		{"混杂地址含全局", []NetworkInterface{{Name: "eth0", Addresses: []string{"fe80::1/64", "2606:4700::6810:84e5/128"}}}, true},
	}
	for _, c := range cases {
		if got := hasGlobalIPv6FromInterfaces(c.ifaces); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestCheckTargetsSkipsIPv6WithoutCapability(t *testing.T) {
	v6Target := normalizePingTarget(PingTargetConfig{
		Target: "2606:4700:4700::1111", Alias: "CF IPv6", Type: "icmp", Enabled: true})
	noV6Ifaces := []NetworkInterface{{Name: "eth0", Addresses: []string{"203.0.113.77/24"}}}
	rule := AlertRule{TargetDown: true, TargetFails: 1, CooldownMin: 0}
	key := alertStateKey("v6test-node", "@"+v6Target.Target+"@target")

	// 节点无 IPv6：即使上报了失败样本，也不应触发告警
	checkTargets("v6test-node", "测试节点",
		map[string]int64{v6Target.Target: -1}, rule,
		[]PingTargetConfig{v6Target}, noV6Ifaces)

	alertStates.Lock()
	e := alertStates.m[key]
	active := e != nil && e.active
	alertStates.Unlock()
	if active {
		t.Error("无 IPv6 能力的节点不应触发 IPv6 目标告警")
	}

	// 有 IPv6 能力：失败样本正常告警（先播种连续失败计数，模拟真实上报链路）
	withV6 := []NetworkInterface{{Name: "eth0", Addresses: []string{"203.0.113.77/24", "2408:8207::1234/128"}}}
	targetConsecutiveFails.Lock()
	targetConsecutiveFails.m[pingKey("v6test-node", v6Target.Target)] = 1
	targetConsecutiveFails.Unlock()
	checkTargets("v6test-node", "测试节点",
		map[string]int64{v6Target.Target: -1}, rule,
		[]PingTargetConfig{v6Target}, withV6)
	alertStates.Lock()
	e = alertStates.m[key]
	active = e != nil && e.active
	alertStates.Unlock()
	if !active {
		t.Error("有 IPv6 能力的节点失败样本应正常触发告警")
	}
}

func TestSilenceTargetDoesNotSuppressNonTargetAlerts(t *testing.T) {
	now := time.Now()
	// 只静默某个目标：Kind 留空表示全部类型，但 Target 已指定时
	// 不能把离线/CPU 等 target="" 的告警一起静默掉。
	s := AlertSilence{Target: "8.8.8.8", ExpiresAt: now.Add(time.Hour)}
	if silenceMatches(s, "node-a", "offline", "", now) {
		t.Error("目标专属静默规则不应命中离线告警")
	}
	if silenceMatches(s, "node-a", "cpu", "", now) {
		t.Error("目标专属静默规则不应命中 CPU 告警")
	}
	if !silenceMatches(s, "node-a", "target", "8.8.8.8", now) {
		t.Error("目标专属静默规则应命中对应目标告警")
	}
}

func TestTCPDialAddrIPv6(t *testing.T) {
	cases := map[string]string{
		"2606:4700:4700::1111": "[2606:4700:4700::1111]:80", // 裸 IPv6 必须加方括号
		"8.8.8.8":              "8.8.8.8:80",
		"example.com:443":      "example.com:443",
		"[::1]:443":            "[::1]:443",
	}
	for in, want := range cases {
		if got := tcpDialAddr(in); got != want {
			t.Errorf("tcpDialAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
