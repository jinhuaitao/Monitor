package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"

	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var dbPath = "monitor.db"

var (
	statusCache = make(map[string]SystemStatus)
	cacheMutex  sync.RWMutex
	db          *gorm.DB

	globalConfig struct {
		sync.RWMutex
		Token      string
		ServerURL  string
		TGToken    string
		TGChatID   string
		WebhookURL string
		// WebhookFormat 决定推给 Webhook 的 JSON 结构（钉钉 / 飞书 / Discord / Slack 各不相同）
		WebhookFormat string
		// === 外观配置 ===
		SiteTheme   string
		BgType      string
		BgCustomURL string
		BgBlur      int
		CardOpacity float64
		CardPadding int
		// 外观扩展：强调色 / 卡片圆角 / 壁纸遮罩浓度
		AccentColor   string  // 预设色板 key（indigo/blue/green/orange/rose/purple/cyan），空=跟随主题默认
		CardRadius    int     // 卡片圆角 px（--r-lg）
		WallpaperVeil float64 // 壁纸模式下的遮罩浓度 0-1（0=用 CSS 内置默认）
		// ===============
		PingTargets []PingTargetConfig
		// === 更新配置 ===
		UpdateRepo         string // GitHub 仓库 owner/repo
		UpdateProxy        string // 下载加速镜像前缀
		RestartCmd         string // 更新后重启命令（留空自动检测）
		AgentBundleVersion string // 面板已缓存的客户端版本
		HeartbeatSec       int    // Agent 心跳间隔（秒）
		PingSec            int    // Agent 探测间隔（秒）
		// === 访客可见性 ===
		GuestNodes bool // 游客（未登录）是否可见"节点"导航与列表；IP 始终脱敏
		// === 私网探测 ===
		AllowPrivateProbes bool // 是否放行私网/保留地址探测与 Webhook（默认关，见 private_probe.go）
		// === 分组 ===
		CustomGroups []string // 管理员手动创建的分组（含空分组）；与节点派生分组合并展示
		// === 告警规则（详见 alert.go）===
		AlertEnabled     bool
		AlertOffline     bool
		AlertOfflineSec  int
		AlertCooldownMin int
		AlertCPU         float64
		AlertMem         float64
		AlertDisk        float64
		AlertTargetDown  bool    // 目标连续失败告警
		AlertTargetFails int     // 连续失败次数阈值
		AlertLoad        float64 // 负载阈值（每核负载比，0=关闭）
		AlertKeepDays    int
		// === 数据保留 ===
		HistoryKeepHours int
		AuditKeepDays    int
		// SLA 在线状态采样保留天数：与操作日志保留期无关，默认 90
		StatusKeepDays int
		// === 会话版本：改密码后自增，旧 Cookie 立即失效 ===
		SessionEpoch string
		// === Cookie 签名密钥：首次运行随机生成后持久化，重启后登录态不丢 ===
		SessionKey string
	}
)

// errSetupClosed 表示面板已完成初始化，/setup 的建号入口必须关闭
var errSetupClosed = errors.New("setup already completed")

// ================= 数据库模型 =================
func randomToken() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("tok-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func randomEpoch() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(b)
}

// tokenEqual 以常量时间比较通信 Token。
// Token 是 Agent 身份的唯一凭据，!= 会在首个不匹配字节短路，
// 理论上留下计时侧信道；正确写法的成本为零，就没理由不用它。
func tokenEqual(a, b string) bool {
	// subtle.ConstantTimeCompare 对两个空切片返回 1 —— 若 Token 因异常为空，
	// 空凭据就会通过鉴权。必须先显式拒绝空值。
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// loadOrCreateSessionKey 取 Cookie 签名密钥：
// 环境变量优先（多实例部署可统一），否则读库，首次运行随机生成并持久化。
// 必须持久化：密钥一换，所有已登录会话立即失效，
// 而面板自更新本来就是「替换二进制 + 重启」，管理员不该每次更新都被踢下线。
// loadOrCreateSessionKey 取 Cookie 签名密钥，优先级：
//
//	① SESSION_KEY 环境变量（容器编排注入，需在下方校验长度）
//	② SESSION_KEY_FILE 指向的文件（Docker/K8s secret 挂载）
//	③ 数据库中的持久化值
//	④ 首次运行随机生成并落库
//
// 会话密钥一旦变化，全部已登录 Cookie 立即失效 —— 这正是「重启后被迫重新登录」
// 的根因。因此除了落库，还提供环境变量/文件两条外部注入路径：
// 即使数据库因未挂载卷而重建，只要注入同一个密钥，登录态依然保持。
func loadOrCreateSessionKey() []byte {
	// ① 环境变量
	if envKey := strings.TrimSpace(os.Getenv("SESSION_KEY")); envKey != "" {
		if k, err := hex.DecodeString(envKey); err == nil && len(k) >= 32 {
			return k
		}
		// 非 hex 也接受原始字符串，但必须够长（cookie store 要求 >= 32 字节）
		if len(envKey) >= 32 {
			return []byte(envKey)
		}
		log.Printf("[session] SESSION_KEY 过短（需 32 字节以上），已忽略，改用持久化密钥")
	}
	// ② 文件（secret 挂载）
	if path := strings.TrimSpace(os.Getenv("SESSION_KEY_FILE")); path != "" {
		if b, err := os.ReadFile(path); err == nil {
			v := strings.TrimSpace(string(b))
			if k, err := hex.DecodeString(v); err == nil && len(k) >= 32 {
				return k
			}
			if len(v) >= 32 {
				return []byte(v)
			}
			log.Printf("[session] SESSION_KEY_FILE 内容过短，已忽略")
		} else {
			log.Printf("[session] 读取 SESSION_KEY_FILE 失败: %v", err)
		}
	}
	// ③ 数据库
	globalConfig.RLock()
	stored := globalConfig.SessionKey
	globalConfig.RUnlock()
	if k, err := hex.DecodeString(stored); err == nil && len(k) >= 32 {
		return k
	}
	// ④ 生成并落库
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		log.Fatalf("无法生成会话密钥: %v", err)
	}
	encoded := hex.EncodeToString(k)
	// db 未初始化时（如单元测试）只返回内存密钥，不落库
	if db != nil {
		saveConfig("session_key", encoded)
	}
	globalConfig.Lock()
	globalConfig.SessionKey = encoded
	globalConfig.Unlock()
	return k
}

func loadGlobalConfig() {
	var cfgs []AppConfig
	db.Find(&cfgs)

	// 先全部置为「代码内置默认值」，再用数据库里已有的值覆盖。
	// 这样新增配置项时，老库不需要迁移脚本也能拿到合理默认值。
	globalConfig.Token = ""
	globalConfig.BgType = "default"
	globalConfig.CardOpacity = 0.9   // 默认值
	globalConfig.CardPadding = 10    // 默认值
	globalConfig.SiteTheme = "light" // 默认亮色
	globalConfig.AccentColor = ""    // 空=跟随主题内置强调色
	globalConfig.CardRadius = 12
	globalConfig.WallpaperVeil = 0
	// 告警规则默认值：离线告警开、资源阈值开，冷却 0 表示「只在状态翻转时通知一次」
	globalConfig.AlertEnabled = true
	globalConfig.AlertOffline = true
	globalConfig.AlertOfflineSec = 30
	globalConfig.AlertCooldownMin = 0
	globalConfig.AlertCPU = 90
	globalConfig.AlertMem = 90
	globalConfig.AlertDisk = 90
	globalConfig.AlertTargetDown = true
	globalConfig.AlertTargetFails = 3
	globalConfig.AlertLoad = 0
	globalConfig.AlertKeepDays = 30
	// 游客默认可见节点页（IP 已在 /api/stats 脱敏）；可在设置中关闭
	globalConfig.GuestNodes = true
	globalConfig.HistoryKeepHours = 24
	globalConfig.AuditKeepDays = 90
	globalConfig.StatusKeepDays = 90
	globalConfig.HeartbeatSec = 5
	globalConfig.PingSec = 20
	globalConfig.AllowPrivateProbes = false
	globalConfig.SessionEpoch = ""
	defaultTargets := []PingTargetConfig{
		{Target: "8.8.8.8:53", Alias: "Google DNS", Type: "tcp", Enabled: true, Timeout: 2, Group: "公网 DNS"},
		{Target: "1.1.1.1:53", Alias: "Cloudflare DNS", Type: "tcp", Enabled: true, Timeout: 2, Group: "公网 DNS"},
	}

	// 预扫一遍先把 session_key 就位：配置密钥的解密密钥由它派生（见 secrets.go），
	// 若等主循环按行顺序处理，tg_token 等行排在 session_key 前面时会解不开。
	for _, c := range cfgs {
		if c.Key == "session_key" {
			globalConfig.SessionKey = c.Value
		}
	}

	seen := make(map[string]bool, len(cfgs))
	plaintextSecrets := make(map[string]string)
	for _, c := range cfgs {
		seen[c.Key] = true
		switch c.Key {
		case "token":
			globalConfig.Token = decryptConfigSecret(c.Key, c.Value)
			if c.Value != "" && !isEncryptedValue(c.Value) {
				plaintextSecrets["token"] = globalConfig.Token
			}
		case "server_url":
			globalConfig.ServerURL = c.Value
		case "tg_token":
			globalConfig.TGToken = decryptConfigSecret(c.Key, c.Value)
			if c.Value != "" && !isEncryptedValue(c.Value) {
				plaintextSecrets["tg_token"] = globalConfig.TGToken
			}
		case "tg_chat":
			globalConfig.TGChatID = c.Value
		case "webhook_url":
			globalConfig.WebhookURL = decryptConfigSecret(c.Key, c.Value)
			if c.Value != "" && !isEncryptedValue(c.Value) {
				plaintextSecrets["webhook_url"] = globalConfig.WebhookURL
			}
		case "webhook_format":
			globalConfig.WebhookFormat = c.Value
		case "site_theme":
			globalConfig.SiteTheme = c.Value
		case "bg_type":
			globalConfig.BgType = c.Value
		case "bg_custom_url":
			globalConfig.BgCustomURL = c.Value
		case "bg_blur":
			globalConfig.BgBlur, _ = strconv.Atoi(c.Value)
		case "card_opacity":
			globalConfig.CardOpacity, _ = strconv.ParseFloat(c.Value, 64)
		case "card_padding":
			globalConfig.CardPadding, _ = strconv.Atoi(c.Value)
		case "accent_color":
			globalConfig.AccentColor = c.Value
		case "card_radius":
			globalConfig.CardRadius, _ = strconv.Atoi(c.Value)
		case "wallpaper_veil":
			globalConfig.WallpaperVeil, _ = strconv.ParseFloat(c.Value, 64)
		case "sys_ping_targets":
			json.Unmarshal([]byte(c.Value), &globalConfig.PingTargets)
		case "sys_groups":
			json.Unmarshal([]byte(c.Value), &globalConfig.CustomGroups)
		// === 更新模块 ===
		case "update_repo":
			globalConfig.UpdateRepo = c.Value
		case "update_proxy":
			globalConfig.UpdateProxy = c.Value
		case "restart_cmd":
			globalConfig.RestartCmd = c.Value
		case "agent_bundle_version":
			globalConfig.AgentBundleVersion = c.Value
		case "heartbeat_sec":
			globalConfig.HeartbeatSec, _ = strconv.Atoi(c.Value)
		case "ping_sec":
			globalConfig.PingSec, _ = strconv.Atoi(c.Value)
		// === 告警规则 ===
		case "alert_enabled":
			globalConfig.AlertEnabled, _ = strconv.ParseBool(c.Value)
		case "alert_offline":
			globalConfig.AlertOffline, _ = strconv.ParseBool(c.Value)
		case "alert_offline_sec":
			globalConfig.AlertOfflineSec, _ = strconv.Atoi(c.Value)
		case "alert_cooldown_min":
			globalConfig.AlertCooldownMin, _ = strconv.Atoi(c.Value)
		case "alert_cpu":
			globalConfig.AlertCPU, _ = strconv.ParseFloat(c.Value, 64)
		case "alert_mem":
			globalConfig.AlertMem, _ = strconv.ParseFloat(c.Value, 64)
		case "alert_disk":
			globalConfig.AlertDisk, _ = strconv.ParseFloat(c.Value, 64)
		case "alert_target_down":
			globalConfig.AlertTargetDown, _ = strconv.ParseBool(c.Value)
		case "alert_target_fails":
			globalConfig.AlertTargetFails, _ = strconv.Atoi(c.Value)
		case "alert_load":
			globalConfig.AlertLoad, _ = strconv.ParseFloat(c.Value, 64)
		case "alert_keep_days":
			globalConfig.AlertKeepDays, _ = strconv.Atoi(c.Value)
		// === 数据保留 ===
		case "history_keep_hours":
			globalConfig.HistoryKeepHours, _ = strconv.Atoi(c.Value)
		case "audit_keep_days":
			globalConfig.AuditKeepDays, _ = strconv.Atoi(c.Value)
		case "status_keep_days":
			globalConfig.StatusKeepDays, _ = strconv.Atoi(c.Value)
			if globalConfig.StatusKeepDays < 30 {
				globalConfig.StatusKeepDays = 90 // 太短会让 30 天 SLA 失真
			}
		// === 访客可见性 ===
		case "guest_nodes":
			globalConfig.GuestNodes = c.Value == "1"
		case "allow_private_probes":
			globalConfig.AllowPrivateProbes = c.Value == "1"
		// === 会话版本 ===
		case "session_epoch":
			globalConfig.SessionEpoch = c.Value
		case "session_key":
			globalConfig.SessionKey = c.Value
		}
	}

	if len(globalConfig.PingTargets) == 0 {
		globalConfig.PingTargets = defaultTargets
	}
	// Token 缺失时立刻生成并落库。
	// 注意不能只写在内存里：否则每次重启都会换一个 Token，全部 Agent 一起掉线。
	if globalConfig.Token == "" {
		globalConfig.Token = randomToken()
		saveConfig("token", globalConfig.Token)
	}
	if globalConfig.SessionEpoch == "" {
		globalConfig.SessionEpoch = randomEpoch()
		saveConfig("session_epoch", globalConfig.SessionEpoch)
	}
	if !seen["sys_ping_targets"] {
		if b, err := json.Marshal(globalConfig.PingTargets); err == nil {
			saveConfig("sys_ping_targets", string(b))
		}
	}
	// 把内置默认值写进库，让「系统管理」里的表单能读到与实际生效一致的值
	defaults := map[string]string{
		"alert_enabled":      strconv.FormatBool(globalConfig.AlertEnabled),
		"alert_offline":      strconv.FormatBool(globalConfig.AlertOffline),
		"alert_offline_sec":  strconv.Itoa(globalConfig.AlertOfflineSec),
		"alert_cooldown_min": strconv.Itoa(globalConfig.AlertCooldownMin),
		"alert_cpu":          strconv.FormatFloat(globalConfig.AlertCPU, 'f', -1, 64),
		"alert_mem":          strconv.FormatFloat(globalConfig.AlertMem, 'f', -1, 64),
		"alert_disk":         strconv.FormatFloat(globalConfig.AlertDisk, 'f', -1, 64),
		"alert_target_down":  strconv.FormatBool(globalConfig.AlertTargetDown),
		"alert_target_fails": strconv.Itoa(globalConfig.AlertTargetFails),
		"alert_load":         strconv.FormatFloat(globalConfig.AlertLoad, 'f', -1, 64),
		"alert_keep_days":    strconv.Itoa(globalConfig.AlertKeepDays),
		"history_keep_hours": strconv.Itoa(globalConfig.HistoryKeepHours),
		"audit_keep_days":    strconv.Itoa(globalConfig.AuditKeepDays),
		"status_keep_days":   strconv.Itoa(globalConfig.StatusKeepDays),
		"heartbeat_sec":      strconv.Itoa(globalConfig.HeartbeatSec),
		"ping_sec":           strconv.Itoa(globalConfig.PingSec),
	}
	for k, v := range defaults {
		if !seen[k] {
			saveConfig(k, v)
		}
	}
	// 老库明文密钥自动迁移：saveConfig 会把这三个键加密后回写（见 secrets.go）
	for k, v := range plaintextSecrets {
		if v != "" {
			saveConfig(k, v)
		}
	}
}

func saveConfig(k, v string) error {
	// 之前静默丢弃错误：配置「内存生效、重启回退」时用户完全无感知。
	// 返回 error 供关键接口向上汇报，普通调用也可忽略返回值（Go 允许）。
	if db == nil {
		return errors.New("数据库未初始化")
	}
	// 密钥类配置加密存储（TG Token / Webhook / 全局 Token，见 secrets.go）
	if secretConfigKeys[k] {
		v = encryptSecretValue(v)
	}
	res := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&AppConfig{Key: k, Value: v})
	if res.Error != nil {
		log.Printf("保存配置 %s 失败: %v", k, res.Error)
	}
	return res.Error
}
