package main

// 核心逻辑单元测试。
// 覆盖那些「写错了不会编译失败、只会悄悄产生错误行为」的纯函数：
// 版本比较、维护窗口时间判定、健康评分、输入清洗、Token 比较。

import (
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
		now          time.Time
		start, end   string
		want         bool
	}{
		{mk(3, 0), "02:00", "04:00", true},
		{mk(1, 0), "02:00", "04:00", false},
		{mk(4, 0), "02:00", "04:00", false}, // 结束时刻不含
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
