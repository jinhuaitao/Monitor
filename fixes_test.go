package main

// 本轮修复的回归测试。
// 覆盖的都是「写错了不会编译失败、只会悄悄退化成错误行为」的点：
// 反代下的真实来源、每节点凭据的身份绑定、游客脱敏、上报字段上限、
// SQL 聚合分桶、静态资源压缩。

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// setupTestDB 把全局 db 指向一个临时库，测试结束后恢复。
// 这些函数都直接读写全局 db，因此测试之间必须串行（Go 同包测试默认串行）。
func setupTestDB(t *testing.T) {
	t.Helper()
	old := db
	d, err := openDatabase(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := d.AutoMigrate(&Node{}, &MonitorHistory{}, &NodeStatusSample{}, &AlertEvent{}, &AppConfig{}); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	ensureIndexes(d)
	db = d
	t.Cleanup(func() {
		if sqlDB, err := d.DB(); err == nil {
			sqlDB.Close()
		}
		db = old
	})
}

func TestTrustedProxiesParsing(t *testing.T) {
	os.Setenv("TRUSTED_PROXIES", " 127.0.0.1 , 10.0.0.0/8 ,")
	got := trustedProxies()
	if len(got) != 2 || got[0] != "127.0.0.1" || got[1] != "10.0.0.0/8" {
		t.Fatalf("解析结果错误: %#v", got)
	}

	os.Setenv("TRUSTED_PROXIES", " , ")
	if got := trustedProxies(); got != nil {
		t.Fatalf("全空配置应返回 nil, got %#v", got)
	}
	os.Unsetenv("TRUSTED_PROXIES")
	if got := trustedProxies(); got != nil {
		t.Fatalf("未配置应返回 nil, got %#v", got)
	}
}

// P0 回归：只有声明了可信代理才采信 X-Forwarded-For，
// 否则反代后所有人共用一个来源、一人失败全员被锁。
func TestClientIPHonorsTrustedProxies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(proxies []string) string {
		r := gin.New()
		if err := r.SetTrustedProxies(proxies); err != nil {
			t.Fatalf("SetTrustedProxies: %v", err)
		}
		got := ""
		r.GET("/", func(c *gin.Context) { got = clientIP(c) })
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		r.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}

	if got := run(nil); got != "10.1.2.3" {
		t.Errorf("未信任代理时应取 TCP 对端, got %q", got)
	}
	if got := run([]string{"10.0.0.0/8"}); got != "203.0.113.9" {
		t.Errorf("信任代理后应取 XFF 中的真实来源, got %q", got)
	}
	if got := run([]string{"192.168.0.0/16"}); got != "10.1.2.3" {
		t.Errorf("对端不在可信网段时不得采信 XFF, got %q", got)
	}
}

// P0 回归：身份必须由 Token 决定，请求体里的 agent_id 只用于一致性校验。
func TestAuthorizeReport(t *testing.T) {
	setupTestDB(t)

	globalConfig.Lock()
	oldToken := globalConfig.Token
	globalConfig.Token = "global-token"
	globalConfig.Unlock()
	t.Cleanup(func() {
		globalConfig.Lock()
		globalConfig.Token = oldToken
		globalConfig.Unlock()
	})

	if err := db.Create(&Node{AgentID: "n1", Name: "受保护节点", Token: "node-token-1"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&Node{AgentID: "legacy", Name: "历史节点"}).Error; err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		token    string
		bodyID   string
		wantCode int
		wantID   string
	}{
		{"独立凭据 + 匹配 ID", "node-token-1", "n1", 200, "n1"},
		{"独立凭据 + 空 ID（以 Token 为准）", "node-token-1", "", 200, "n1"},
		{"独立凭据冒用其他节点", "node-token-1", "legacy", 403, ""},
		{"全局凭据兼容历史节点", "global-token", "legacy", 200, "legacy"},
		{"全局凭据不得冒用已保护节点", "global-token", "n1", 403, ""},
		{"全局凭据 + 空 ID", "global-token", "", 400, ""},
		{"未知凭据", "nope", "n1", 401, ""},
		{"空凭据", "", "n1", 401, ""},
	}
	for _, c := range cases {
		id, _, code := authorizeReport(c.token, c.bodyID)
		if code != c.wantCode || id != c.wantID {
			t.Errorf("%s: got (id=%q, code=%d), want (id=%q, code=%d)",
				c.name, id, code, c.wantID, c.wantCode)
		}
	}
}

// P2 回归：游客脱敏不能只改 IP —— 目标地址、设备名、主机名同样是资产信息。
func TestMaskGuestStatus(t *testing.T) {
	s := SystemStatus{
		AgentID: "n1", Name: "节点", Group: "生产", IP: "1.2.3.4",
		Hostname: "db-01", Kernel: "6.1.0", OSRelease: "Debian 12",
		Partitions:    []DiskPartition{{MountPoint: "/", Device: "/dev/sda1"}},
		Interfaces:    []NetworkInterface{{Name: "eth0", MAC: "aa:bb", Addresses: []string{"1.2.3.4"}}},
		PingResults:   map[string]int64{"10.0.0.9:5432": 12},
		TCPStats:      map[string]uint64{"ESTABLISHED": 30},
		PendingUpdate: "v2",
	}
	maskGuestStatus(&s)

	if s.IP != "Hidden" {
		t.Errorf("IP 应脱敏, got %q", s.IP)
	}
	if s.Hostname != "" || s.Kernel != "" || s.OSRelease != "" {
		t.Errorf("主机名/内核/发行版应清空: %+v", s)
	}
	if s.Partitions != nil || s.Interfaces != nil || s.PingResults != nil || s.TCPStats != nil {
		t.Errorf("分区/网卡/目标/连接数应清空: %+v", s)
	}
	if s.PendingUpdate != "" {
		t.Errorf("待更新版本应清空, got %q", s.PendingUpdate)
	}
	// 节点标识与分组要保留：游客页靠它们渲染列表
	if s.AgentID != "n1" || s.Name != "节点" || s.Group != "生产" {
		t.Errorf("不应清空节点标识/名称/分组: %+v", s)
	}
}

// P2 回归：上报集合字段必须限长限条数，否则一条心跳就能把库/内存撑大。
func TestSanitizeReportCaps(t *testing.T) {
	s := SystemStatus{CPUUsage: 150, MemUsedPercent: -3, Load1: 1e9, ProcessCount: -1}
	s.PingResults = make(map[string]int64, 200)
	for i := 0; i < 200; i++ {
		s.PingResults[strings.Repeat("x", 300)+string(rune('a'+i%26))] = 1
	}
	for i := 0; i < 100; i++ {
		s.Partitions = append(s.Partitions, DiskPartition{Device: "/dev/sda"})
		s.Interfaces = append(s.Interfaces, NetworkInterface{
			Name: "eth0", Addresses: []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4",
				"5.5.5.5", "6.6.6.6", "7.7.7.7", "8.8.8.8", "9.9.9.9"},
		})
	}
	sanitizeReport(&s)

	if s.CPUUsage != 100 || s.MemUsedPercent != 0 || s.Load1 != 1e6 || s.ProcessCount != 0 {
		t.Errorf("数值未收敛: cpu=%v mem=%v load=%v procs=%v",
			s.CPUUsage, s.MemUsedPercent, s.Load1, s.ProcessCount)
	}
	if len(s.PingResults) > maxPingTargets {
		t.Errorf("目标数应 <= %d, got %d", maxPingTargets, len(s.PingResults))
	}
	for k := range s.PingResults {
		if utf8.RuneCountInString(k) > 128 {
			t.Errorf("目标键未截断: %d 字符", utf8.RuneCountInString(k))
		}
	}
	if len(s.Partitions) > maxPartitions {
		t.Errorf("分区数应 <= %d, got %d", maxPartitions, len(s.Partitions))
	}
	if len(s.Interfaces) > maxInterfaces {
		t.Errorf("网卡数应 <= %d, got %d", maxInterfaces, len(s.Interfaces))
	}
	for _, ni := range s.Interfaces {
		if len(ni.Addresses) > maxAddrsPerIf {
			t.Errorf("网卡地址数应 <= %d, got %d", maxAddrsPerIf, len(ni.Addresses))
		}
	}
}

// P1 回归：历史聚合必须由 SQL 分桶，返回行数只与分钟数相关。
func TestOverviewBucketsAggregatesInSQL(t *testing.T) {
	setupTestDB(t)

	now := time.Now()
	rows := []MonitorHistory{
		{AgentID: "a", Type: "cpu", Value: 10, CreatedAt: now},
		{AgentID: "b", Type: "cpu", Value: 20, CreatedAt: now},
		{AgentID: "a", Type: "mem", Value: 50, CreatedAt: now},
		{AgentID: "a", Type: "net_in", Value: 1024, CreatedAt: now},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}

	overviewCache.Lock()
	overviewCache.items = nil
	overviewCache.Unlock()

	items := overviewBuckets(60)
	if len(items) != 1 {
		t.Fatalf("同一分钟应聚合为 1 个桶, got %d", len(items))
	}
	if items[0].CPU != 15 {
		t.Errorf("CPU 均值应为 15, got %v", items[0].CPU)
	}
	if items[0].Mem != 50 {
		t.Errorf("内存均值应为 50, got %v", items[0].Mem)
	}
	if items[0].NetIn != 1024 {
		t.Errorf("入站流量应为 1024, got %v", items[0].NetIn)
	}
	// 没有 ping 样本时不应出现假 0 线（保持 0 由前端跳过）
	if items[0].Ping != 0 {
		t.Errorf("无 ping 样本时应为 0, got %v", items[0].Ping)
	}

	// 第二次调用应命中缓存：清空数据后仍返回上一份结果
	if err := db.Where("1 = 1").Delete(&MonitorHistory{}).Error; err != nil {
		t.Fatal(err)
	}
	if again := overviewBuckets(60); len(again) != 1 || again[0].CPU != 15 {
		t.Errorf("5 秒内应命中缓存, got %+v", again)
	}
}

func TestGzipBytesRoundTrip(t *testing.T) {
	raw := []byte(strings.Repeat("hub-monitor ", 500))
	gz := gzipBytes(raw)
	if len(gz) == 0 || len(gz) >= len(raw) {
		t.Fatalf("压缩结果异常: raw=%d gz=%d", len(raw), len(gz))
	}
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(raw) {
		t.Error("解压结果与原文不一致")
	}
}

// P2 回归：老库（auto_vacuum=NONE）上 incremental_vacuum 是空操作，
// 维护任务不能假装「已压缩」，也不能因此报错。
func TestCompactDatabaseDoesNotFailOnLegacyDB(t *testing.T) {
	setupTestDB(t)
	compactDatabase()
}

// P2 回归：用新 DSN 打开老库不能失败，且不能悄悄改掉它的 auto_vacuum 模式
// （只有 VACUUM 才能改变既有库的模式，这里只保证不报错、不误判）。
func TestOpenLegacyDatabaseKeepsAutoVacuumMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")

	legacy, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Exec("CREATE TABLE monitor_histories (id integer primary key, agent_id text)").Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := legacy.DB(); err == nil {
		sqlDB.Close()
	}

	old := db
	d, err := openDatabase(path)
	if err != nil {
		t.Fatalf("用新 DSN 打开老库失败: %v", err)
	}
	db = d
	t.Cleanup(func() {
		if sqlDB, err := d.DB(); err == nil {
			sqlDB.Close()
		}
		db = old
	})

	var mode int
	if err := d.Raw("PRAGMA auto_vacuum").Scan(&mode).Error; err != nil {
		t.Fatalf("读取 auto_vacuum 失败: %v", err)
	}
	if mode != 0 {
		t.Errorf("老库模式应保持 NONE(0), got %d", mode)
	}
	// 这条路径在老库上必须安全（不能因为 auto_vacuum=0 就报错）
	compactDatabase()
}

// ---------- 静态资源缓存：升级后不能继续跑旧脚本 ----------
//
// 事故复盘：/assets/app.js 的 URL 是固定的，响应头却写着 max-age=3600。
// 升级二进制后浏览器仍用旧 app.js 跑新 HTML，旧脚本去绑定一个已删除的元素，
// init 抛 TypeError，整页白屏且普通刷新无效。这里锁住三件事：
//   ① 带版本号的 URL 可以长缓存（URL 变即内容变）
//   ② 不带版本号的 URL 必须回源校验
//   ③ ETag 区分 gzip / 原始字节，且 If-None-Match 命中时返回 304

func TestAssetCacheHeaderDependsOnVersion(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.GET("/asset", func(c *gin.Context) {
		assetCacheHeader(c)
		c.Status(200)
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/asset?v=2026.12.01-abc", nil))
	if got := w.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Errorf("带版本号应长缓存, got %q", got)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/asset", nil))
	if got := w.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("不带版本号必须 no-cache, got %q", got)
	}
}

func TestAssetETagDiffersByEncoding(t *testing.T) {
	raw := []byte("var a=1;")
	gz := gzipBytes(raw)
	if len(gz) == 0 {
		t.Fatal("gzip 失败")
	}
	if assetETag("app.js", false, raw) == assetETag("app.js", true, gz) {
		t.Error("同一 URL 的两种编码必须给出不同 ETag")
	}
	if assetETag("app.js", false, raw) != assetETag("app.js", false, raw) {
		t.Error("ETag 必须稳定")
	}
}

func TestEtagMatches(t *testing.T) {
	tag := `"app.js-abc"`
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"*", true},
		{tag, true},
		{`"other", ` + tag, true},
		{`"other"`, false},
		{tag + " ", true},
	}
	for _, c := range cases {
		if got := etagMatches(c.header, tag); got != c.want {
			t.Errorf("etagMatches(%q) = %v, want %v", c.header, got, c.want)
		}
	}
}

func TestServeAssetReturns304OnMatch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.GET("/assets/app.js", func(c *gin.Context) {
		assetCacheHeader(c)
		serveAsset(c, "application/javascript; charset=utf-8", "app.js")
	})

	// 首次请求拿到 ETag
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/assets/app.js", nil))
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("首次响应必须带 ETag")
	}
	if w.Code != 200 || w.Body.Len() == 0 {
		t.Fatalf("首次响应异常: code=%d len=%d", w.Code, w.Body.Len())
	}

	// 带 If-None-Match 再来一次，必须是 304 且无正文
	req := httptest.NewRequest("GET", "/assets/app.js", nil)
	req.Header.Set("If-None-Match", etag)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req)
	if w2.Code != 304 {
		t.Errorf("命中 ETag 应返回 304, got %d", w2.Code)
	}
	if w2.Body.Len() != 0 {
		t.Errorf("304 不应带正文, got %d 字节", w2.Body.Len())
	}

	// gzip 请求的 ETag 必须与原始请求不同，否则协商会串味
	reqGz := httptest.NewRequest("GET", "/assets/app.js", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip")
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, reqGz)
	if w3.Header().Get("ETag") == etag {
		t.Error("gzip 响应的 ETag 不应与原始响应相同")
	}
}
