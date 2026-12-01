package main

// 本轮加固的回归测试。
//
// 覆盖的都是「改错了不会编译失败、只会在某个边角场景悄悄失效」的点：
// 批量确认漏类型、退出心跳清空指标、反代下的 Cookie 属性、二进制体检、
// 配置写入失败、SLA 重启预热。这类问题的共同特征是线上表现极其含糊
//（「点了没反应」「机器显示在线但全是 0」），所以必须靠用例锁住。

import (
	"crypto/tls"
	"encoding/binary"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// ---------- 告警批量确认 ----------

func TestAlertKindMatches(t *testing.T) {
	cases := []struct {
		key, kind string
		want      bool
	}{
		{"offline", "", true},               // 空 kind = 全部类型
		{"load", "all", true},               // all = 全部类型
		{"load", "load", true},              // 精确匹配
		{"@8.8.8.8@target", "target", true}, // 目标告警按基础类型匹配
		{"@8.8.8.8@target", "cpu", false},
		{"cpu", "load", false},
	}
	for _, c := range cases {
		if got := alertKindMatches(c.key, c.kind); got != c.want {
			t.Errorf("alertKindMatches(%q,%q) = %v, want %v", c.key, c.kind, got, c.want)
		}
	}
}

func TestClearAlertStatesCoversEveryKind(t *testing.T) {
	alertStates.Lock()
	old := alertStates.m
	alertStates.m = map[string]*alertStateEntry{
		alertStateKey("n1", "offline"):         {active: true},
		alertStateKey("n1", "cpu"):             {active: true},
		alertStateKey("n1", "load"):            {active: true},  // 早期版本漏掉的就是这一类
		alertStateKey("n1", "@8.8.8.8@target"): {active: true},  // 目标告警同样会漏
		alertStateKey("n2", "cpu"):             {active: true},  // 其他节点不得被误清
		alertStateKey("n1", "mem"):             {active: false}, // 本就未激活，不计入
	}
	alertStates.Unlock()
	t.Cleanup(func() {
		alertStates.Lock()
		alertStates.m = old
		alertStates.Unlock()
	})

	if got := clearAlertStates([]string{"n1"}, "all"); got != 4 {
		t.Errorf("应清除 n1 的 4 条活跃告警, got %d", got)
	}
	alertStates.Lock()
	n1Active := 0
	for key, e := range alertStates.m {
		if strings.HasPrefix(key, "n1|") && e.active {
			n1Active++
		}
	}
	n2Active := alertStates.m[alertStateKey("n2", "cpu")].active
	alertStates.Unlock()
	if n1Active != 0 {
		t.Errorf("n1 不应残留活跃告警, got %d 条", n1Active)
	}
	if !n2Active {
		t.Error("其他节点的活跃状态不应被清除")
	}

	// 按类型确认：只清目标类
	alertStates.Lock()
	alertStates.m[alertStateKey("n2", "@1.1.1.1@target")] = &alertStateEntry{active: true}
	alertStates.Unlock()
	if got := clearAlertStates([]string{"n2"}, "target"); got != 1 {
		t.Errorf("按类型确认应只清除 1 条, got %d", got)
	}
	alertStates.Lock()
	stillCPU := alertStates.m[alertStateKey("n2", "cpu")].active
	alertStates.Unlock()
	if !stillCPU {
		t.Error("按 target 确认不应影响 CPU 告警")
	}

	// 全量确认
	if got := clearAllAlertStates(); got != 1 {
		t.Errorf("全量确认应清除剩余的 1 条, got %d", got)
	}
}

// ---------- 退出心跳 ----------

func TestMarkNodeShutdownKeepsMetrics(t *testing.T) {
	globalConfig.Lock()
	oldSec := globalConfig.AlertOfflineSec
	globalConfig.AlertOfflineSec = 30
	globalConfig.Unlock()
	t.Cleanup(func() {
		globalConfig.Lock()
		globalConfig.AlertOfflineSec = oldSec
		globalConfig.Unlock()
	})

	cacheMutex.Lock()
	oldCache := statusCache
	statusCache = map[string]SystemStatus{
		"n1": {AgentID: "n1", OS: "Debian 12", CPUUsage: 42, MemUsedPercent: 55,
			DiskUsedPercent: 61, LastUpdate: time.Now()},
	}
	cacheMutex.Unlock()
	t.Cleanup(func() {
		cacheMutex.Lock()
		statusCache = oldCache
		cacheMutex.Unlock()
	})

	markNodeShutdown("n1")

	cacheMutex.RLock()
	s := statusCache["n1"]
	cacheMutex.RUnlock()

	if s.CPUUsage != 42 || s.MemUsedPercent != 55 || s.DiskUsedPercent != 61 {
		t.Errorf("退出心跳不应清空指标: %+v", s)
	}
	if s.OS != "shutting-down" {
		t.Errorf("OS 应标记为 shutting-down, got %q", s.OS)
	}
	// 必须同时满足面板（onlineWindow）与告警引擎（AlertOfflineSec）的离线判定
	if time.Since(s.LastUpdate) <= onlineWindow {
		t.Errorf("面板应立即判定离线, 距最后更新 %v", time.Since(s.LastUpdate))
	}
	if time.Since(s.LastUpdate) <= time.Duration(30)*time.Second {
		t.Errorf("告警引擎应立即判定离线, 距最后更新 %v", time.Since(s.LastUpdate))
	}
}

func TestOfflineGraceCoversAlertThreshold(t *testing.T) {
	globalConfig.Lock()
	old := globalConfig.AlertOfflineSec
	globalConfig.Unlock()
	t.Cleanup(func() {
		globalConfig.Lock()
		globalConfig.AlertOfflineSec = old
		globalConfig.Unlock()
	})

	for _, sec := range []int{0, 30, 120, 3600} {
		globalConfig.Lock()
		globalConfig.AlertOfflineSec = sec
		globalConfig.Unlock()
		g := offlineGrace()
		want := time.Duration(sec) * time.Second
		if want < onlineWindow {
			want = onlineWindow
		}
		if g != want+time.Second {
			t.Errorf("AlertOfflineSec=%d 时 offlineGrace=%v, want %v", sec, g, want+time.Second)
		}
	}
}

// ---------- 会话 Cookie 的 Secure 判定 ----------

func TestIsHTTPSRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	run := func(withTLS bool, remote, proto string) bool {
		r := gin.New()
		got := false
		r.GET("/", func(c *gin.Context) { got = isHTTPSRequest(c) })
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = remote
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}
		if withTLS {
			req.TLS = &tls.ConnectionState{}
		}
		r.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}

	t.Setenv("TRUSTED_PROXIES", "10.0.0.0/8")
	if !run(true, "10.1.2.3:1234", "") {
		t.Error("TLS 直连应判定为 HTTPS")
	}
	if !run(false, "10.1.2.3:1234", "https") {
		t.Error("可信代理声明 https 时应判定为 HTTPS")
	}
	if run(false, "10.1.2.3:1234", "http") {
		t.Error("代理声明 http 时不应判定为 HTTPS")
	}
	// 直连客户端伪造头必须无效：否则任何人都能骗到带 Secure 的 Cookie
	if run(false, "203.0.113.9:1234", "https") {
		t.Error("非可信来源的 X-Forwarded-Proto 不得采信")
	}

	// 未配置可信代理时一律不采信该头（保持严格模式）
	t.Setenv("TRUSTED_PROXIES", "")
	if run(false, "10.1.2.3:1234", "https") {
		t.Error("未声明可信代理时不得采信 X-Forwarded-Proto")
	}
}

// ---------- 二进制体检 ----------

func makeELF(t *testing.T, size int, machine uint16, class byte) string {
	t.Helper()
	buf := make([]byte, size)
	if size >= 20 {
		buf[0], buf[1], buf[2], buf[3] = 0x7f, 'E', 'L', 'F'
		buf[4] = class
		binary.LittleEndian.PutUint16(buf[18:20], machine)
	}
	p := filepath.Join(t.TempDir(), "fake-bin")
	if err := os.WriteFile(p, buf, 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVerifyBinary(t *testing.T) {
	// 正常：amd64 / arm64 各一份
	if err := verifyBinary(makeELF(t, 1<<20+16, emX86_64, 2), "amd64"); err != nil {
		t.Errorf("合法 amd64 二进制应通过: %v", err)
	}
	if err := verifyBinary(makeELF(t, 1<<20+16, emAARCH64, 2), "arm64"); err != nil {
		t.Errorf("合法 arm64 二进制应通过: %v", err)
	}

	// 架构不符：把 amd64 的包发给 arm64 节点，必须挡住
	if err := verifyBinary(makeELF(t, 1<<20+16, emX86_64, 2), "arm64"); err == nil {
		t.Error("架构不匹配应报错")
	}
	// 截断文件（GitHub 错误页、断点续传中断）
	if err := verifyBinary(makeELF(t, 4096, emX86_64, 2), "amd64"); err == nil {
		t.Error("小于 1MB 的文件应报错")
	}
	// 根本不是 ELF
	p := filepath.Join(t.TempDir(), "page.html")
	os.WriteFile(p, []byte(strings.Repeat("<html>404</html>", 1<<17)), 0644)
	if err := verifyBinary(p, "amd64"); err == nil {
		t.Error("非 ELF 文件应报错")
	}
	// 32 位 ELF
	if err := verifyBinary(makeELF(t, 1<<20+16, emX86_64, 1), "amd64"); err == nil {
		t.Error("32 位 ELF 应报错")
	}
}

// ---------- 配置持久化 ----------

func TestSaveConfigsReportsFailure(t *testing.T) {
	old := db
	db = nil
	t.Cleanup(func() { db = old })

	if err := saveConfigs(map[string]string{"a": "1"}); err == nil {
		t.Fatal("数据库不可用时应返回错误")
	}
	if _, _, err := lastConfigWriteError(); err == nil {
		// db == nil 的早退分支不经过 configWriteState，这里只要求调用方拿到错误
		t.Log("数据库未初始化时不记录写入状态（符合预期）")
	}
}

func TestSaveConfigsPersists(t *testing.T) {
	setupTestDB(t)
	if err := saveConfigs(map[string]string{"k1": "v1", "k2": "v2"}); err != nil {
		t.Fatalf("正常写入不应报错: %v", err)
	}
	for k, want := range map[string]string{"k1": "v1", "k2": "v2"} {
		var c AppConfig
		if err := db.First(&c, "key = ?", k).Error; err != nil {
			t.Fatalf("读取 %s 失败: %v", k, err)
		}
		if c.Value != want {
			t.Errorf("%s = %q, want %q", k, c.Value, want)
		}
	}
	if _, _, err := lastConfigWriteError(); err != nil {
		t.Errorf("写入成功后不应残留错误状态: %v", err)
	}
}

// ---------- SLA 重启预热 ----------

func TestSampleOnlineStatusWarmup(t *testing.T) {
	setupTestDB(t)
	if err := db.Create(&Node{AgentID: "n-warm", Name: "预热节点"}).Error; err != nil {
		t.Fatal(err)
	}

	oldStart := panelStart
	t.Cleanup(func() { panelStart = oldStart })

	// 刚重启、缓存还是空的：宁可缺样本，也不能写一批假离线
	panelStart = time.Now()
	sampleOnlineStatus()
	var cnt int64
	db.Model(&NodeStatusSample{}).Where("agent_id = ?", "n-warm").Count(&cnt)
	if cnt != 0 {
		t.Errorf("预热期内不应写入样本, got %d", cnt)
	}

	// 预热结束后，缓存里没有的节点记为离线
	panelStart = time.Now().Add(-3 * time.Minute)
	sampleOnlineStatus()
	cnt = 0
	db.Model(&NodeStatusSample{}).Where("agent_id = ?", "n-warm").Count(&cnt)
	if cnt != 1 {
		t.Fatalf("预热结束后应记录 1 条样本, got %d", cnt)
	}
	var s NodeStatusSample
	db.Where("agent_id = ?", "n-warm").First(&s)
	if s.Online {
		t.Error("缓存里没有的节点应记为离线")
	}

	// 同一分钟内的重复调用必须去重（心跳采样与后台任务会撞车）
	sampleOnlineStatus()
	cnt = 0
	db.Model(&NodeStatusSample{}).Where("agent_id = ?", "n-warm").Count(&cnt)
	if cnt != 1 {
		t.Errorf("同一分钟应去重, got %d 条", cnt)
	}
}
