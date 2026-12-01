package main

// 核心逻辑单元测试。
// 覆盖那些「写错了不会编译失败、只会悄悄产生错误行为」的纯函数：
// 版本比较、维护窗口时间判定、健康评分、输入清洗、Token 比较。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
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
		// 远端更旧必须拒绝更新，防止错误更新源把全站降级
		{"v1.0.1", "v1.0.0", false},
		{"2026.12.01-abc1234", "2026.11.30-def5678", false},
		{"2026.11.30-abc1234", "2026.12.01-def5678", true},
		{"2026.11.30-abc1234", "2026.11.30-def5678", true}, // 同日不同构建
		{"v1.0.0", "2026.11.30-abc1234", true},             // 跨格式按数字核心比较
	}
	for _, c := range cases {
		if got := hasUpdate(c.local, c.remote); got != c.want {
			t.Errorf("hasUpdate(%q,%q) = %v, want %v", c.local, c.remote, got, c.want)
		}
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

func TestUpdateTaskLock(t *testing.T) {
	if !beginUpdateTask() {
		t.Fatal("首次应能获取任务锁")
	}
	if beginUpdateTask() {
		t.Error("任务进行中不得重复获取锁")
	}
	failUpdateState("模拟失败")
	st := getUpdateState()
	if st.Busy || !st.Done || st.Error != "模拟失败" || st.Stage != "失败" {
		t.Errorf("失败状态不正确: %+v", st)
	}
	if !beginUpdateTask() {
		t.Error("失败后应释放锁")
	}
	doneUpdateState("模拟成功")
	st = getUpdateState()
	if st.Busy || !st.Done || st.Error != "" || st.Message != "模拟成功" || st.Percent != 100 {
		t.Errorf("成功状态应清空上一次错误: %+v", st)
	}
	if !beginUpdateTask() {
		t.Error("成功后应释放锁")
	}
	releaseUpdateTask()
}

// P0 回归：游客开关必须在数据接口层生效，不能只靠页面模板隐藏入口。
func TestGuestNodeDataGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	globalConfig.Lock()
	old := globalConfig.GuestNodes
	globalConfig.GuestNodes = false
	globalConfig.Unlock()
	defer func() {
		globalConfig.Lock()
		globalConfig.GuestNodes = old
		globalConfig.Unlock()
	}()

	r := gin.New()
	r.Use(sessions.Sessions("hm_test", cookie.NewStore([]byte("0123456789abcdef0123456789abcdef"))))
	api := r.Group("/api")
	api.Use(guestNodeDataGuard())
	ok := func(c *gin.Context) { c.String(200, "ok") }
	api.GET("/stats", ok)
	api.GET("/sla", ok)
	api.GET("/sla/uptime", ok)
	api.GET("/history/full", ok)
	api.GET("/targets/health", ok)
	api.GET("/overview", ok)
	api.GET("/history/overview", ok)
	api.POST("/report", ok)

	for _, path := range []string{"/api/stats", "/api/sla", "/api/sla/uptime", "/api/history/full", "/api/targets/health"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 403 {
			t.Errorf("游客关闭时 %s 应返回 403，实际 %d", path, w.Code)
		}
	}
	for _, path := range []string{"/api/overview", "/api/history/overview"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Errorf("聚合接口 %s 应始终公开，实际 %d", path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/api/report", nil))
	if w.Code != 200 {
		t.Errorf("Agent 上报接口应始终放行，实际 %d", w.Code)
	}

	// 打开游客开关后所有节点接口恢复
	globalConfig.Lock()
	globalConfig.GuestNodes = true
	globalConfig.Unlock()
	for _, path := range []string{"/api/stats", "/api/sla", "/api/history/full", "/api/targets/health"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Errorf("游客开启时 %s 应返回 200，实际 %d", path, w.Code)
		}
	}
}

// P0 回归：离线环境下地理查询失败时不得每 5 秒重复起请求。
func TestLookupCountryBackoff(t *testing.T) {
	var n int32
	done := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	old := geoEndpoint
	geoEndpoint = srv.URL + "/json/"
	defer func() { geoEndpoint = old }()
	geoState.Lock()
	geoState.lastTry = make(map[string]time.Time)
	geoState.inFlight = make(map[string]bool)
	geoState.Unlock()

	lookupCountryForNode("node-backoff", "8.8.8.8")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("首次查询未执行")
	}
	lookupCountryForNode("node-backoff", "8.8.8.8")
	lookupCountryForNode("node-backoff", "8.8.8.8")
	time.Sleep(100 * time.Millisecond)
	if got := atomic.LoadInt32(&n); got != 1 {
		t.Errorf("6 小时退避期内应只请求 1 次，实际 %d", got)
	}

	// 私网地址不应发起任何查询
	lookupCountryForNode("node-private", "10.0.0.1")
	time.Sleep(100 * time.Millisecond)
	if got := atomic.LoadInt32(&n); got != 1 {
		t.Errorf("私网 IP 不应查询，实际请求数 %d", got)
	}
}

// P0 回归：安装/更新地址必须阻止公网明文 HTTP（root 级更新通道）。
func TestValidateServerURL(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://monitor.example.com", true},
		{"https://monitor.example.com:8443/", true},
		{"http://localhost:8080", true},
		{"http://127.0.0.1:8080", true},
		{"http://192.168.1.10:8080", true},
		{"http://10.0.0.5:8080", true},
		{"http://monitor.example.com", false},
		{"http://8.8.8.8:8080", false},
		{"ftp://monitor.example.com", false},
		{"https://user@monitor.example.com", false},
		{"https://monitor.example.com/path", false},
		{"", false},
	}
	for _, c := range cases {
		err := validateServerURL(c.url)
		if (err == nil) != c.want {
			t.Errorf("validateServerURL(%q) err=%v, want valid=%v", c.url, err, c.want)
		}
	}
}

func TestInstallCommandEscaping(t *testing.T) {
	cmd, err := installCommand("https://monitor.example.com", "tok'en", "id'1")
	if err != nil {
		t.Fatalf("合法地址应生成命令: %v", err)
	}
	if !strings.Contains(cmd, `tok'\''en`) || !strings.Contains(cmd, `id'\''1`) {
		t.Errorf("Token/ID 中的单引号未转义: %s", cmd)
	}
	if _, err := installCommand("http://monitor.example.com", "t", "i"); err == nil {
		t.Error("公网 HTTP 地址必须被拒绝")
	}
}

// P1 回归：必须启用 WAL，读写不再互相阻塞；外键约束同时开启。
func TestOpenDatabaseWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal.db")
	d, err := openDatabase(path)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	sqlDB, _ := d.DB()
	defer sqlDB.Close()
	var mode, fk string
	if err := d.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	if err := d.Raw("PRAGMA foreign_keys").Scan(&fk).Error; err != nil {
		t.Fatal(err)
	}
	if fk != "1" {
		t.Errorf("foreign_keys = %q, want 1", fk)
	}
	if got := sqlDB.Stats().MaxOpenConnections; got != 4 {
		t.Errorf("MaxOpenConnections = %d, want 4", got)
	}
}

// P1 回归：快照必须是深拷贝，脱敏不能写回全局缓存（竞态 + 缓存污染）。
func TestSnapshotStatusCacheDeepCopy(t *testing.T) {
	cacheMutex.Lock()
	old := statusCache
	statusCache = map[string]SystemStatus{
		"n1": {
			AgentID:     "n1",
			IP:          "1.2.3.4",
			Interfaces:  []NetworkInterface{{Name: "eth0", MAC: "aa:bb:cc:dd", Addresses: []string{"1.2.3.4"}}},
			Partitions:  []DiskPartition{{MountPoint: "/", Device: "/dev/sda1"}},
			PingResults: map[string]int64{"8.8.8.8": 12},
		},
	}
	cacheMutex.Unlock()
	defer func() {
		cacheMutex.Lock()
		statusCache = old
		cacheMutex.Unlock()
	}()

	snap := snapshotStatusCache()
	v := snap["n1"]
	v.IP = "Hidden"
	v.Interfaces[0].MAC = ""
	v.Interfaces[0].Addresses = nil
	v.Partitions[0].Device = ""
	v.PingResults["8.8.8.8"] = -1

	cacheMutex.RLock()
	orig := statusCache["n1"]
	cacheMutex.RUnlock()
	if orig.IP != "1.2.3.4" || orig.Interfaces[0].MAC != "aa:bb:cc:dd" ||
		len(orig.Interfaces[0].Addresses) != 1 || orig.Interfaces[0].Addresses[0] != "1.2.3.4" ||
		orig.Partitions[0].Device != "/dev/sda1" || orig.PingResults["8.8.8.8"] != 12 {
		t.Errorf("脱敏污染了全局缓存: %+v", orig)
	}
}
