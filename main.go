package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite" // 纯 Go SQLite 驱动：无需 CGO，可静态编译
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/mem"
	gonet "github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ================= 全局配置 =================

type PingTargetConfig struct {
	Target   string `json:"target"`
	Alias    string `json:"alias"`
	Enabled  bool   `json:"enabled"`  // 默认 true，老配置反序列化时自动补齐
	Type     string `json:"type"`     // icmp / tcp / http / https
	Group    string `json:"group"`    // 目标分组，便于归类
	Timeout  int    `json:"timeout"`  // 单次探测超时（秒），默认 2
	Expect   int    `json:"expect"`   // HTTP 期望状态码（0 = 接受任意 2xx/3xx）
	Insecure bool   `json:"insecure"` // HTTP(S) 是否跳过 TLS 证书校验
}

// UnmarshalJSON 兼容老配置：早期只有 target / alias 两个字段，
// 直接反序列化会让 Enabled=false、Timeout=0，导致升级后全部目标被误判为停用。
// 用指针字段检测「字段是否真的出现过」，缺失时填默认值。
func (p *PingTargetConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		Target   string `json:"target"`
		Alias    string `json:"alias"`
		Enabled  *bool  `json:"enabled"`
		Type     string `json:"type"`
		Group    string `json:"group"`
		Timeout  *int   `json:"timeout"`
		Expect   int    `json:"expect"`
		Insecure bool   `json:"insecure"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Target, p.Alias = raw.Target, raw.Alias
	p.Type, p.Group = raw.Type, raw.Group
	p.Expect, p.Insecure = raw.Expect, raw.Insecure
	p.Enabled = raw.Enabled == nil || *raw.Enabled
	p.Timeout = 2
	if raw.Timeout != nil && *raw.Timeout > 0 {
		p.Timeout = *raw.Timeout
	}
	return nil
}

// normalizePingTarget 归一化单个目标：推断类型、修正超时、清洗文本
func normalizePingTarget(t PingTargetConfig) PingTargetConfig {
	t.Target = cleanField(t.Target, 128)
	t.Alias = cleanField(t.Alias, 32)
	t.Group = cleanField(t.Group, 32)
	if t.Timeout <= 0 || t.Timeout > 30 {
		t.Timeout = 2
	}
	switch t.Type {
	case "icmp", "tcp", "http", "https":
	default:
		// 按 target 形态推断：URL 走 http(s)，带冒号走 tcp，其余 icmp
		low := strings.ToLower(t.Target)
		if strings.HasPrefix(low, "https://") {
			t.Type = "https"
		} else if strings.HasPrefix(low, "http://") {
			t.Type = "http"
		} else if strings.Contains(t.Target, ":") {
			t.Type = "tcp"
		} else {
			t.Type = "icmp"
		}
	}
	if t.Expect < 0 || t.Expect > 599 {
		t.Expect = 0
	}
	return t
}

// dbPath 面板数据库文件位置。放在变量里而不是到处硬编码 "monitor.db"：
// 系统信息页要显示真实路径，数据备份也要按它去找文件。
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
		// ===============
		PingTargets []PingTargetConfig
		// === 更新配置 ===
		UpdateRepo         string // GitHub 仓库 owner/repo
		UpdateProxy        string // 下载加速镜像前缀
		RestartCmd         string // 更新后重启命令（留空自动检测）
		AgentBundleVersion string // 面板已缓存的客户端版本
		HeartbeatSec       int    // Agent 心跳间隔（秒）
		PingSec            int    // Agent 探测间隔（秒）
		// === 邮件通知（详见 notify.go）===
		SMTPHost    string // SMTP 服务器地址
		SMTPPort    int    // 465 走隐式 TLS，其余走 STARTTLS
		SMTPUser    string // 认证用户名
		SMTPPass    string // 授权码（配置接口不回传）
		SMTPFrom    string // 发件人（留空取 SMTPUser）
		SMTPTo      string // 收件人
		MailEnabled bool   // 邮件通知开关（与 host/to 一起决定通道是否生效）
		// === 访客可见性 ===
		GuestNodes bool // 游客（未登录）是否可见"节点"导航与列表；IP 始终脱敏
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
		// === 会话版本：改密码后自增，旧 Cookie 立即失效 ===
		SessionEpoch string
		// === Cookie 签名密钥：首次运行随机生成后持久化，重启后登录态不丢 ===
		SessionKey string
	}
)

// errSetupClosed 表示面板已完成初始化，/setup 的建号入口必须关闭
var errSetupClosed = errors.New("setup already completed")

// ================= 数据库模型 =================

type User struct {
	ID       uint   `gorm:"primaryKey"`
	Username string `gorm:"unique"`
	Password string // 格式: salt$hash
}

type AppConfig struct {
	Key   string `gorm:"primaryKey"`
	Value string
}

type Node struct {
	AgentID       string `gorm:"primaryKey"`
	Name          string
	HideID        bool `gorm:"default:true"`
	SortOrder     int  `gorm:"default:0"`
	Denied        bool `gorm:"default:false"`
	CountryCode   string
	Arch          string    // 客户端 CPU 架构 (amd64/arm64)
	AgentVersion  string    // 客户端上报的程序版本
	PendingUpdate string    // 待下发的客户端版本号
	CreatedAt     time.Time // [新增] 用于记录添加时间
	Group         string    `gorm:"default:''"`    // [新增] 分组，用于节点多时的归类与筛选
	Maintenance   bool      `gorm:"default:false"` // [新增] 维护模式：期间不触发任何告警
	AlertMuted    bool      `gorm:"default:false"` // [新增] 仅静音告警，但节点仍正常显示
}

type MonitorHistory struct {
	ID        uint   `gorm:"primaryKey"`
	AgentID   string `gorm:"index"`
	Type      string `gorm:"index"`
	Target    string
	Value     float64
	CreatedAt time.Time `gorm:"index"`
}

// ================= 传输模型 =================

type SystemStatus struct {
	AgentID         string             `json:"agent_id"`
	Name            string             `json:"name"`
	HideID          bool               `json:"hide_id"`
	SortOrder       int                `json:"sort_order"`
	CountryCode     string             `json:"country_code"`
	PingTargets     []PingTargetConfig `json:"ping_targets"`
	OS              string             `json:"os"`
	IP              string             `json:"ip"`
	Uptime          uint64             `json:"uptime"`
	CPUUsage        float64            `json:"cpu_usage"`
	MemUsedPercent  float64            `json:"mem_used_percent"`
	DiskUsedPercent float64            `json:"disk_used_percent"`
	CPUModel        string             `json:"cpu_model"`  // [新增] CPU 型号
	MemTotal        uint64             `json:"mem_total"`  // [新增] 物理内存总量（字节）
	DiskTotal       uint64             `json:"disk_total"` // [新增] 根分区总容量（字节）
	NetInSpeed      uint64             `json:"net_in_speed"`
	NetOutSpeed     uint64             `json:"net_out_speed"`
	NetTotalIn      uint64             `json:"net_total_in"`
	NetTotalOut     uint64             `json:"net_total_out"`
	PingResults     map[string]int64   `json:"ping_results"`
	LastUpdate      time.Time          `json:"last_update"`
	InstallTime     int64              `json:"install_time"`   // [新增] 用于前端排序
	Version         string             `json:"version"`        // [新增] 客户端/面板程序版本
	Arch            string             `json:"arch"`           // [新增] CPU 架构
	PendingUpdate   string             `json:"pending_update"` // [新增] 待更新版本（仅管理员可见）
	Group           string             `json:"group"`          // [新增] 节点分组
	Maintenance     bool               `json:"maintenance"`    // [新增] 维护模式
	AlertMuted      bool               `json:"alert_muted"`    // [新增] 告警静音

	// === 机器深度信息（老版本 Agent 不上报，字段可缺省） ===
	Hostname     string             `json:"hostname,omitempty"`
	Kernel       string             `json:"kernel,omitempty"`
	OSRelease    string             `json:"os_release,omitempty"`
	BootTime     uint64             `json:"boot_time,omitempty"`
	Timezone     string             `json:"timezone,omitempty"`
	Load1        float64            `json:"load1,omitempty"`
	Load5        float64            `json:"load5,omitempty"`
	Load15       float64            `json:"load15,omitempty"`
	ProcessCount int                `json:"process_count,omitempty"`
	CPUCores     int                `json:"cpu_cores,omitempty"`
	Partitions   []DiskPartition    `json:"partitions,omitempty"`
	Interfaces   []NetworkInterface `json:"interfaces,omitempty"`
	TCPStats     map[string]uint64  `json:"tcp_stats,omitempty"`
	AgentUpSec   uint64             `json:"agent_up_sec,omitempty"`
}

// DiskPartition 磁盘分区使用情况
type DiskPartition struct {
	MountPoint string  `json:"mount_point"`
	Device     string  `json:"device"`
	FSType     string  `json:"fs_type"`
	Total      uint64  `json:"total"`
	Used       uint64  `json:"used"`
	Free       uint64  `json:"free"`
	UsedPct    float64 `json:"used_pct"`
}

// NetworkInterface 网卡信息
type NetworkInterface struct {
	Name      string   `json:"name"`
	MAC       string   `json:"mac"`
	Addresses []string `json:"addresses"`
	BytesRecv uint64   `json:"bytes_recv"`
	BytesSent uint64   `json:"bytes_sent"`
}

// UpdateCommand 下发给 Agent 的自更新指令
type UpdateCommand struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
}

type AgentResponse struct {
	Status       string             `json:"status"`
	PingTargets  []PingTargetConfig `json:"ping_targets"`
	Update       *UpdateCommand     `json:"update,omitempty"`
	HeartbeatSec int                `json:"heartbeat_sec,omitempty"` // 心跳间隔（秒）
	PingSec      int                `json:"ping_sec,omitempty"`      // 探测间隔（秒）
}

// ================= HTML 模版 =================

// ================= 主程序 =================

func main() {
	mode := flag.String("mode", "server", "Mode")
	port := flag.String("port", "8080", "Port")
	sAddr := flag.String("server", "http://localhost:8080", "Agent Server")
	tkn := flag.String("token", "", "Agent Token")
	aid := flag.String("id", "", "Agent ID")

	flag.Parse()

	if *mode == "agent" {
		// 优先用命令行参数；安装脚本改为通过 0600 凭据文件注入环境变量，
		// 避免 Token 出现在 ps / systemd 服务文件里
		if *tkn == "" {
			*tkn = strings.TrimSpace(os.Getenv("MONITOR_TOKEN"))
		}
		if *tkn == "" || *aid == "" {
			panic("Agent need -token and -id (or MONITOR_TOKEN)")
		}
		runAgent(*sAddr, *tkn, *aid)
	} else if *mode == "install" {
		installAgent(*sAddr, *tkn, *aid)
	} else if *mode == "version" || *mode == "-v" {
		fmt.Printf("Hub Monitor %s\ncommit: %s\nbuilt:  %s\nplatform: %s/%s\n",
			displayVersion(), BuildCommit, BuildTime, runtime.GOOS, runtime.GOARCH)
	} else {
		runServer(*port)
	}
}

// ================= 安装逻辑 =================

func installAgent(server, token, id string) {
	fmt.Println(">> 正在安装监控 Agent...")
	binPath := selfPath()
	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		installOpenRC(binPath, server, token, id)
	} else {
		installSystemd(binPath, server, token, id)
	}
}

// agentEnvPath Agent 凭据文件：只放 Token，权限 0600。
// 早期版本把 Token 明文写进 /etc/systemd/system/monitor.service（0644，
// 任何本地用户都能读到），等于把节点身份凭据公开。现在服务文件只引用它。
const agentEnvPath = "/etc/monitor-agent.env"

func writeAgentEnvTo(path, token string) error {
	// 引号包裹并对单引号做 shell 转义，避免 token 中的特殊字符破坏解析
	escaped := strings.ReplaceAll(token, "'", `'\''`)
	content := "MONITOR_TOKEN='" + escaped + "'\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

func writeAgentEnv(token string) error { return writeAgentEnvTo(agentEnvPath, token) }

func removeAgentEnv() {
	if err := os.Remove(agentEnvPath); err == nil {
		fmt.Println("✅ Agent 凭据文件已删除")
	}
}

func installSystemd(binPath, server, token, id string) {
	fmt.Println("-> 检测到 Systemd 系统")
	if err := writeAgentEnv(token); err != nil {
		fmt.Println("❌ 写入凭据文件失败（需要 root 权限）:", err)
		return
	}
	// 服务文件本身保持 0644（systemd 要求可读），但不再包含任何凭据
	serviceContent := fmt.Sprintf(`[Unit]
Description=VPS Monitor Agent
After=network.target
[Service]
Type=simple
EnvironmentFile=-%s
ExecStart=%s -mode agent -server %s -id %s
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
`, agentEnvPath, binPath, server, id)
	if err := os.WriteFile("/etc/systemd/system/monitor.service", []byte(serviceContent), 0644); err != nil {
		fmt.Println("❌ 写入服务文件失败（需要 root 权限）:", err)
		return
	}
	exec.Command("systemctl", "daemon-reload").Run()
	exec.Command("systemctl", "enable", "monitor").Run()
	exec.Command("systemctl", "restart", "monitor").Run()
	fmt.Println("✅ 安装成功! 服务已启动并设置开机自启。")
}

func installOpenRC(binPath, server, token, id string) {
	fmt.Println("-> 检测到 Alpine (OpenRC) 系统")
	if err := writeAgentEnv(token); err != nil {
		fmt.Println("❌ 写入凭据文件失败（需要 root 权限）:", err)
		return
	}
	scriptContent := fmt.Sprintf(`#!/sbin/openrc-run
name="monitor"
command="%s"
command_args="-mode agent -server %s -id %s"
command_background=true
pidfile="/run/monitor.pid"

start_pre() {
    [ -f %s ] && . %s
    export MONITOR_TOKEN
}
`, binPath, server, id, agentEnvPath, agentEnvPath)
	if err := os.WriteFile("/etc/init.d/monitor", []byte(scriptContent), 0755); err != nil {
		fmt.Println("❌ 写入服务脚本失败（需要 root 权限）:", err)
		return
	}
	exec.Command("rc-update", "add", "monitor").Run()
	exec.Command("rc-service", "monitor", "restart").Run()
	fmt.Println("✅ 安装成功! 服务已启动并设置开机自启。")
}

// ================= 安装命令生成 =================

// installCmdTmpl 是面板下发给用户的 Agent 安装命令模板。
// 占位符由 installCommand() 替换；前端也会拿到同一份模板（面板模板变量 InstallTmpl），
// 这样「新建节点」与「复制已有节点命令」两处永远生成同一条命令，不会各自漂移。
//
// 为什么要让命令自己探测架构：面板此刻只知道有个节点要装，
// 并不知道那台机器是 amd64 还是 arm64 —— 只有对方自己 uname -m 才准。
// 下发错误架构的二进制，对方得到的只是 "cannot execute binary file"。
const installCmdTmpl = `A=$(uname -m);case "$A" in x86_64|amd64)A=amd64;;aarch64|arm64)A=arm64;;*)echo "不支持的架构: $A (仅支持 x86_64 / aarch64)";exit 1;;esac;rm -f monitor;curl -fL -o monitor "__SERVER__/api/download?arch=$A" && chmod +x monitor && ./monitor -mode install -server '__SERVER__' -token '__TOKEN__' -id '__ID__'`

// installCommand 把模板渲染成可直接粘贴执行的一条命令
func installCommand(serverURL, token, id string) string {
	return strings.NewReplacer(
		"__SERVER__", strings.TrimRight(serverURL, "/"),
		"__TOKEN__", token,
		"__ID__", id,
	).Replace(installCmdTmpl)
}

// ================= 服务端 =================

func runServer(port string) {
	var err error
	dbPath = "monitor.db"
	db, err = gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		panic(err)
	}

	db.AutoMigrate(&User{}, &AppConfig{}, &Node{}, &MonitorHistory{}, &AuditLog{}, &AlertEvent{}, &NodeStatusSample{}, &MaintenanceWindow{}, &AlertSilence{}, &NotificationLog{})
	loadGlobalConfig()
	go monitorAlerts()
	go cleanupMaintenance()

	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()

	// 安全增强：不信任任何代理头。
	// gin 默认把 X-Forwarded-For 当作可信来源，于是 ClientIP() 可被请求方随意伪造 ——
	// 对「登录限流」这种按 IP 计数的防护来说，等于形同虚设。
	// 这里显式关掉信任代理，ClientIP()/RemoteIP() 一律回落到真实 TCP 对端。
	_ = r.SetTrustedProxies(nil)

	// 安全响应头。页面带有大量内联脚本/样式，上严格 CSP 会直接打挂界面；
	// 这里启用三项零副作用的：禁止内容嗅探、限制同源内嵌、不泄露来源地址。
	r.Use(func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "SAMEORIGIN")
		c.Header("Referrer-Policy", "no-referrer")
		c.Next()
	})

	// PWA：manifest / Service Worker / 运行时绘制的图标 / 离线页
	registerPWARoutes(r)

	// 会话密钥：优先用环境变量（容器编排场景注入），否则从数据库读取，
	// 首次运行随机生成并持久化 —— 纯随机意味着面板每次重启（含自更新重启）
	// 都会作废所有已登录会话，管理员会被反复踢下线。
	store := cookie.NewStore(loadOrCreateSessionKey())
	// 安全增强: Cookie 属性设置
	store.Options(sessions.Options{Path: "/", MaxAge: 3600 * 24, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	r.Use(sessions.Sessions("mysession", store))

	// 下载程序本体：按 ?arch= 分发对应架构的 Agent 二进制。
	// 不带 arch 参数时保持旧行为（分发面板自身二进制）。
	r.GET("/api/download", func(c *gin.Context) {
		raw := c.Query("arch")
		if raw == "" {
			c.File("./monitor")
			return
		}
		arch := normalizeArch(raw)
		if arch != "amd64" && arch != "arm64" {
			c.String(400, "不支持的架构: %s（仅支持 amd64 / arm64）\n", raw)
			return
		}
		// 优先分发面板已缓存的对应架构二进制
		if p := agentBinaryPath(arch); fileExists(p) {
			c.Header("X-Binary-Arch", arch)
			c.FileAttachment(p, "monitor")
			return
		}
		// 没缓存时，只有面板自身就是该架构，才可以拿自己顶上。
		// 否则宁可明确报错，也不能下发错误架构的二进制 —— 对方拿到的只会是
		// "cannot execute binary file"，比下载失败更难排查。
		if arch == runtime.GOARCH {
			c.Header("X-Binary-Arch", arch)
			c.File("./monitor")
			return
		}
		c.String(404, "面板尚未缓存 %s 架构的 Agent 二进制（面板自身为 %s）。\n"+
			"请先在面板「系统管理 → 版本更新」点击「同步最新版本」，再重新执行安装命令。\n",
			arch, runtime.GOARCH)
	})

	// Agent 自更新专用下载（需 Token）
	r.GET("/api/agent/binary", func(c *gin.Context) {
		globalConfig.RLock()
		t := globalConfig.Token
		globalConfig.RUnlock()
		clientToken := c.GetHeader("Authorization")
		if clientToken == "" {
			clientToken = c.Query("token")
		}
		if clientToken == "" || !tokenEqual(clientToken, t) {
			c.AbortWithStatus(401)
			return
		}

		arch := normalizeArch(c.Query("arch"))
		if arch != "amd64" && arch != "arm64" {
			c.AbortWithStatus(400)
			return
		}
		p := agentBinaryPath(arch)
		if !fileExists(p) {
			c.AbortWithStatus(404)
			return
		}
		c.FileAttachment(p, "monitor")
	})

	r.GET("/", func(c *gin.Context) {
		var cnt int64
		db.Model(&User{}).Count(&cnt)
		if cnt == 0 {
			c.Redirect(302, "/setup")
			return
		}
		dashboardHandler(c)
	})

	r.GET("/setup", func(c *gin.Context) {
		var cnt int64
		db.Model(&User{}).Count(&cnt)
		if cnt > 0 {
			c.Redirect(302, "/login")
			return
		}
		globalConfig.RLock()
		theme := globalConfig.SiteTheme
		bgType := globalConfig.BgType
		bgUrl := globalConfig.BgCustomURL
		bgBlur := globalConfig.BgBlur
		cardOp := globalConfig.CardOpacity
		globalConfig.RUnlock()
		t, _ := template.New("s").Parse(htmlLogin)
		t.Execute(c.Writer, map[string]interface{}{
			"Action":   "/setup",
			"Title":    "初始化设置",
			"Subtitle": "创建管理员账号",
			"BtnText":  "立即注册",
			"Theme":    theme,
			"BgType":   bgType, "BgCustomURL": bgUrl, "BgBlur": bgBlur, "CardOpacity": cardOp,
			"Version": displayVersion(),
			"Err":     c.Query("err"),
		})
	})
	r.POST("/setup", func(c *gin.Context) {
		// 安全修复：这里必须和 GET /setup 一样校验「面板是否已初始化」。
		// 早期版本只在 GET 里判断，POST 直接建号 —— 等于面板装好之后
		// 仍留着一个匿名可用的「创建管理员」后门，任何能访问面板的人
		// 都能拿到完整管理权限（含向全部节点下发更新）。
		u, p := c.PostForm("username"), c.PostForm("password")
		if u == "" || p == "" {
			c.Redirect(302, "/setup")
			return
		}
		// 初始管理员同样受密码强度约束：这是整条权限链的根，最不该被设成 123456
		if msg := passwordWeakness(u, p); msg != "" {
			c.Redirect(302, "/setup?err="+url.QueryEscape(msg))
			return
		}
		// 放进事务里做「计数 + 建号」：两个并发请求同时读到 cnt==0 时，
		// 单靠 Count 判断会双双建号成功，事务能把这层竞态关掉。
		err := db.Transaction(func(tx *gorm.DB) error {
			var cnt int64
			if err := tx.Model(&User{}).Count(&cnt).Error; err != nil {
				return err
			}
			if cnt > 0 {
				return errSetupClosed
			}
			return tx.Create(&User{Username: u, Password: hashPwd(p)}).Error
		})
		if err != nil {
			// 已初始化（或并发抢跑失败）一律回到登录页，不再泄露任何信息
			c.Redirect(302, "/login")
			return
		}
		auditAs(c, u, "setup", u, "创建管理员账号", true)
		c.Redirect(302, "/login")
	})
	r.GET("/login", func(c *gin.Context) {
		var cnt int64
		db.Model(&User{}).Count(&cnt)
		if cnt == 0 {
			c.Redirect(302, "/setup")
			return
		}
		if isAdminSession(c) {
			c.Redirect(302, "/")
			return
		}
		globalConfig.RLock()
		theme := globalConfig.SiteTheme
		bgType := globalConfig.BgType
		bgUrl := globalConfig.BgCustomURL
		bgBlur := globalConfig.BgBlur
		cardOp := globalConfig.CardOpacity
		globalConfig.RUnlock()
		t, _ := template.New("l").Parse(htmlLogin)
		t.Execute(c.Writer, map[string]interface{}{
			"Action":   "/login",
			"Title":    "登录",
			"Subtitle": "请登录以管理您的节点",
			"BtnText":  "登 录",
			"Theme":    theme,
			"BgType":   bgType, "BgCustomURL": bgUrl, "BgBlur": bgBlur, "CardOpacity": cardOp,
			"Version": displayVersion(),
			"Err":     c.Query("err"),
		})
	})
	r.POST("/login", func(c *gin.Context) {
		u, p := c.PostForm("username"), c.PostForm("password")

		// ① 先看这个来源是否已被限流。判定必须放在校验密码之前，
		//    否则爆破方每猜一次都还能拿到「密码对不对」的信息量。
		if wait, blocked := loginBlocked(c); blocked {
			auditAs(c, u, "login_blocked", u,
				fmt.Sprintf("来源连续失败次数超限，剩余锁定 %d 秒", wait), false)
			c.Redirect(302, "/login?err="+url.QueryEscape(
				fmt.Sprintf("失败次数过多，请在 %d 秒后重试", wait)))
			return
		}

		var user User
		// 安全增强: 校验加盐哈希（老库为 SHA-256，登录成功后自动升级为 bcrypt）
		if db.Where("username=?", u).First(&user).Error == nil {
			if ok, needUpgrade := checkPwdUpgrade(p, user.Password); ok {
				if needUpgrade {
					db.Model(&User{}).Where("id = ?", user.ID).
						Update("password", hashPwd(p))
				}
				loginSucceeded(c)
				s := sessions.Default(c)
				s.Set("user", u)
				s.Set("epoch", sessionEpoch())
				s.Save()
				auditAs(c, u, "login", u, "登录成功", true)
				c.Redirect(302, "/")
				return
			}
		} else {
			// 用户名不存在时同样跑一次 bcrypt，把两种失败路径的耗时拉平：
			// 否则「秒回」的必然是错误用户名，攻击者能靠计时差异枚举出管理员账号。
			checkPwdUpgrade(p, loginDummyHash())
		}

		// 失败：累计计数并告知剩余次数（对真正的管理员有用，对爆破方只是延迟）
		left := loginFailed(c, u)
		auditAs(c, u, "login", u, "用户名或密码错误", false)
		msg := "用户名或密码错误"
		if left > 0 {
			msg = fmt.Sprintf("用户名或密码错误，还可尝试 %d 次", left)
		} else {
			msg = "失败次数过多，账号已临时锁定，请稍后重试"
		}
		c.Redirect(302, "/login?err="+url.QueryEscape(msg))
	})
	r.GET("/logout", func(c *gin.Context) {
		audit(c, "logout", "", "退出登录", true)
		s := sessions.Default(c)
		s.Clear()
		s.Save()
		c.Redirect(302, "/")
	})

	api := r.Group("/api")
	{
		// 首页聚合数据：在线率 / 资源水位 / 告警态势（详见 api_extra.go）
		registerOverviewRoutes(api)
		registerAnalyticsRoutes(api)
		registerTargetRoutes(api)

		api.POST("/report", func(c *gin.Context) {
			globalConfig.RLock()
			t := globalConfig.Token
			targets := globalConfig.PingTargets
			globalConfig.RUnlock()
			// 安全增强: 优先从 Header 获取 Token
			clientToken := c.GetHeader("Authorization")
			if clientToken == "" {
				clientToken = c.Query("token")
			} // 兼容旧方式

			if !tokenEqual(clientToken, t) {
				c.AbortWithStatus(401)
				return
			}

			var s SystemStatus
			if err := c.ShouldBindJSON(&s); err == nil {
				// 先收敛不可信字段，再进入缓存 / 数据库 / 界面
				sanitizeReport(&s)
				s.LastUpdate = time.Now()
				if s.IP == "" {
					s.IP = c.ClientIP()
				}

				var node Node
				db.Clauses(clause.OnConflict{DoNothing: true}).Create(&Node{AgentID: s.AgentID})
				db.First(&node, "agent_id = ?", s.AgentID)

				if node.Denied {
					c.JSON(200, AgentResponse{Status: "stop"})
					return
				}

				if node.CountryCode == "" {
					go func(aid, ip string) {
						resp, err := http.Get("http://ip-api.com/json/" + ip)
						if err == nil {
							defer resp.Body.Close()
							var res struct {
								CountryCode string `json:"countryCode"`
							}
							if json.NewDecoder(resp.Body).Decode(&res) == nil && res.CountryCode != "" {
								db.Model(&Node{}).Where("agent_id=?", aid).Update("country_code", res.CountryCode)
							}
						}
					}(s.AgentID, s.IP)
				}

				// [新增] 同步客户端架构 / 版本，并处理更新回执
				if s.Arch != "" {
					node.Arch = normalizeArch(s.Arch)
				}
				if s.Version != "" {
					node.AgentVersion = s.Version
				}
				nodeUpdates := map[string]interface{}{}
				if s.Arch != "" {
					nodeUpdates["arch"] = normalizeArch(s.Arch)
				}
				if s.Version != "" {
					nodeUpdates["agent_version"] = s.Version
				}
				if node.PendingUpdate != "" && s.Version == node.PendingUpdate {
					nodeUpdates["pending_update"] = ""
					node.PendingUpdate = ""
				}
				if len(nodeUpdates) > 0 {
					db.Model(&Node{}).Where("agent_id = ?", s.AgentID).Updates(nodeUpdates)
				}

				// ping 成功与失败都落库；心跳 5s / ping 20s，内部做去重
				for target, delay := range s.PingResults {
					recordPingSample(s.AgentID, target, delay)
				}
				// 资源历史按节点限频采样（至少间隔 1 分钟）。
				// 旧实现判断「挂钟秒数 < 5」，同一分钟可能采两次、也可能一次不采，
				// 采到的时间点会规律性地偏斜，前端曲线因此失真。
				if shouldSampleResources(s.AgentID) {
					now := time.Now()
					db.Create(&MonitorHistory{AgentID: s.AgentID, Type: "cpu", Value: s.CPUUsage, CreatedAt: now})
					db.Create(&MonitorHistory{AgentID: s.AgentID, Type: "mem", Value: s.MemUsedPercent, CreatedAt: now})
					db.Create(&MonitorHistory{AgentID: s.AgentID, Type: "disk", Value: s.DiskUsedPercent, CreatedAt: now})
					// 网络速率历史：趋势图需要，早期只存了瞬时值
					db.Create(&MonitorHistory{AgentID: s.AgentID, Type: "net_in", Value: float64(s.NetInSpeed), CreatedAt: now})
					db.Create(&MonitorHistory{AgentID: s.AgentID, Type: "net_out", Value: float64(s.NetOutSpeed), CreatedAt: now})
					// 负载与进程数：机器容量规划最有用的两条长期曲线
					if s.Load1 > 0 {
						db.Create(&MonitorHistory{AgentID: s.AgentID, Type: "load1", Value: s.Load1, CreatedAt: now})
					}
					if s.ProcessCount > 0 {
						db.Create(&MonitorHistory{AgentID: s.AgentID, Type: "procs", Value: float64(s.ProcessCount), CreatedAt: now})
					}
					// 心跳到达即在线；离线状态由后台任务补记
					db.Create(&NodeStatusSample{AgentID: s.AgentID, Online: true, CreatedAt: now})
				}

				s.Name = node.Name
				s.HideID = node.HideID
				s.SortOrder = node.SortOrder
				s.CountryCode = node.CountryCode
				s.PingTargets = targets
				s.Arch = node.Arch
				s.PendingUpdate = ""

				// [新增] 如需更新，随心跳下发自更新指令
				upd := buildUpdateCommand(node)
				if upd != nil {
					s.PendingUpdate = upd.Version
				}

				cacheMutex.Lock()
				statusCache[s.AgentID] = s
				cacheMutex.Unlock()
				globalConfig.RLock()
				hbSec, pingSec := globalConfig.HeartbeatSec, globalConfig.PingSec
				globalConfig.RUnlock()
				c.JSON(200, AgentResponse{Status: "ok", PingTargets: targets, Update: upd,
					HeartbeatSec: hbSec, PingSec: pingSec})
			} else {
				// 静默吞掉解析错误会返回 200 空响应，Agent 侧的故障从此无从排查
				c.AbortWithStatus(400)
			}
		})

		api.GET("/stats", func(c *gin.Context) {
			isAdmin := isAdminSession(c)

			// 1. 获取所有数据库中的节点
			var nodes []Node
			db.Find(&nodes)

			// 先把缓存整份快照出来，再放开读锁。
			// 原实现把 RLock 一直 defer 到函数结束，而序列化上百个节点的 JSON
			// 根本不需要占着这把锁 —— 那期间所有 Agent 的心跳上报都会堵在
			// cacheMutex.Lock() 上，节点越多越明显。
			snapshot := make(map[string]SystemStatus, len(statusCache))
			cacheMutex.RLock()
			for k, v := range statusCache {
				snapshot[k] = v
			}
			cacheMutex.RUnlock()

			res := make(map[string]SystemStatus, len(nodes))
			for _, n := range nodes {
				if n.Denied {
					continue
				}

				// 2. 优先读取缓存中的实时数据
				if v, ok := snapshot[n.AgentID]; ok {
					if !isAdmin {
						// 游客可见节点列表与基础指标，但不得暴露任何网络身份信息。
						// IP 用哨兵值"Hidden"表意；网卡地址/MAC 直接清空，
						// 早期只改了 IP，游客仍能从 interfaces[].addresses 拿到真实 IP。
						v.IP = "Hidden"
						for i := range v.Interfaces {
							v.Interfaces[i].Addresses = nil
							v.Interfaces[i].MAC = ""
						}
					}
					// 确保 DB 中的名称同步
					v.Name = n.Name
					v.HideID = n.HideID
					v.SortOrder = n.SortOrder
					v.CountryCode = n.CountryCode
					v.InstallTime = n.CreatedAt.Unix() // [新增] 注入安装时间戳
					if n.Arch != "" {
						v.Arch = n.Arch
					}
					v.PendingUpdate = n.PendingUpdate
					if !isAdmin {
						v.PendingUpdate = ""
					}
					v.Group = n.Group
					v.Maintenance = n.Maintenance
					v.AlertMuted = n.AlertMuted
					res[n.AgentID] = v
				} else {
					// 3. 如果缓存没有（新建未连接），构造一个“待机”状态
					v := SystemStatus{
						AgentID:       n.AgentID,
						Name:          n.Name,
						HideID:        n.HideID,
						SortOrder:     n.SortOrder,
						CountryCode:   n.CountryCode,
						OS:            "等待接入...",
						LastUpdate:    time.Time{},        // 零值，前端判定为离线
						InstallTime:   n.CreatedAt.Unix(), // [新增] 注入安装时间戳
						Arch:          n.Arch,
						Version:       n.AgentVersion,
						PendingUpdate: n.PendingUpdate,
						Group:         n.Group,
						Maintenance:   n.Maintenance,
						AlertMuted:    n.AlertMuted,
					}
					if !isAdmin {
						v.PendingUpdate = ""
						v.IP = "Hidden"
						v.Interfaces = nil
					}
					res[n.AgentID] = v
				}
			}
			c.JSON(200, res)
		})

		api.GET("/history/ping", func(c *gin.Context) {
			id := c.Query("id")
			var history []MonitorHistory
			db.Where("agent_id = ? AND type = 'ping'", id).Order("created_at desc").Limit(100).Find(&history)
			// 初始化为空切片：无数据时序列化成 [] 而不是 null，前端无需判空
			res := make([]gin.H, 0, len(history))
			for i := len(history) - 1; i >= 0; i-- {
				res = append(res, gin.H{"time": history[i].CreatedAt, "delay": history[i].Value, "target": history[i].Target})
			}
			c.JSON(200, res)
		})

		api.GET("/history/full", func(c *gin.Context) {
			id := c.Query("id")
			var pings, cpus, mems, disks, loads []MonitorHistory
			db.Where("agent_id = ? AND type = 'ping'", id).Order("created_at desc").Limit(100).Find(&pings)
			db.Where("agent_id = ? AND type = 'cpu'", id).Order("created_at desc").Limit(50).Find(&cpus)
			db.Where("agent_id = ? AND type = 'mem'", id).Order("created_at desc").Limit(50).Find(&mems)
			db.Where("agent_id = ? AND type = 'disk'", id).Order("created_at desc").Limit(50).Find(&disks)
			db.Where("agent_id = ? AND type IN ?", id, []string{"load1", "procs"}).Order("created_at desc").Limit(100).Find(&loads)

			fmtData := func(list []MonitorHistory) []gin.H {
				// 初始化空切片，避免无数据时序列化成 null
				res := make([]gin.H, 0, len(list))
				for i := len(list) - 1; i >= 0; i-- {
					res = append(res, gin.H{"time": list[i].CreatedAt, "val": list[i].Value, "target": list[i].Target})
				}
				return res
			}

			// 负载与进程数混查后按 type 拆分（同一次查询，少一次库往返）
			loadData, procData := []gin.H{}, []gin.H{}
			for _, r := range loads {
				item := gin.H{"time": r.CreatedAt, "val": r.Value}
				if r.Type == "load1" {
					loadData = append([]gin.H{item}, loadData...)
				} else {
					procData = append([]gin.H{item}, procData...)
				}
			}
			c.JSON(200, gin.H{
				"ping": fmtData(pings), "cpu": fmtData(cpus),
				"mem": fmtData(mems), "disk": fmtData(disks),
				"load": loadData, "procs": procData,
			})
		})

		// Bing 壁纸代理
		api.GET("/bing", func(c *gin.Context) {
			// 1. 定义接口地址 (推荐使用 www 以获得更好的国际连通性，也可改回 cn)
			const bingBase = "https://www.bing.com"
			apiURL := bingBase + "/HPImageArchive.aspx?format=js&idx=0&n=1"

			// 2. 创建请求
			client := &http.Client{Timeout: 5 * time.Second}
			req, err := http.NewRequest("GET", apiURL, nil)
			if err != nil {
				c.Status(500)
				return
			}

			// 3. 关键：伪装 User-Agent，防止被 Bing 拦截
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")

			// 4. 发起请求
			resp, err := client.Do(req)
			if err != nil {
				c.Status(500)
				return
			}
			defer resp.Body.Close()

			// 5. 解析并重定向
			var res struct {
				Images []struct {
					Url string `json:"url"`
				} `json:"images"`
			}
			if json.NewDecoder(resp.Body).Decode(&res) == nil && len(res.Images) > 0 {
				// 拼接完整的图片地址并重定向
				c.Redirect(302, bingBase+res.Images[0].Url)
			} else {
				c.Status(500)
			}
		})

		auth := api.Group("/")
		auth.Use(authMiddleware())
		{
			// 系统管理扩展模块（审计 / 账号 / 系统信息 / 数据管理 / 节点批量操作）
			registerAdminRoutes(auth)
			// 告警规则与告警历史
			registerAlertRoutes(auth)
			// 系统健康诊断（详见 diagnostics.go）
			registerDiagnosticRoutes(auth)
			// 事件流与告警批量操作（详见 events.go）
			registerEventRoutes(auth)
			registerMaintenanceRoutes(auth)
			registerSilenceRoutes(auth)
			registerTargetAuthRoutes(auth)
			registerTargetProbeRoutes(auth)
			// 通知子系统：SMTP 配置 / 测试邮件 / 投递日志（详见 notify.go）
			registerNotifyRoutes(auth)

			auth.POST("/settings/create_node", func(c *gin.Context) {
				name := c.PostForm("name")
				if name == "" {
					c.JSON(400, gin.H{"status": "error"})
					return
				}

				b := make([]byte, 3)
				rand.Read(b)
				id := hex.EncodeToString(b)

				db.Create(&Node{AgentID: id, Name: name})

				globalConfig.RLock()
				serverURL := globalConfig.ServerURL
				if serverURL == "" {
					scheme := "http"
					if c.Request.TLS != nil {
						scheme = "https"
					}
					serverURL = scheme + "://" + c.Request.Host
				}
				token := globalConfig.Token
				globalConfig.RUnlock()

				// 命令内含 uname -m 探测，目标机器自行选择 amd64 / arm64 二进制
				cmd := installCommand(serverURL, token, id)

				audit(c, "node_create", id, "新建节点："+name, true)
				c.JSON(200, gin.H{
					"status": "ok",
					"id":     id,
					"cmd":    cmd,
				})
			})

			auth.POST("/settings/token", func(c *gin.Context) {
				t := c.PostForm("token")
				if len(t) < 8 {
					// 通信 Token 是 Agent 身份的唯一凭据，弱 Token 等于把
					// /api/report 直接开放给猜得到的人
					c.String(400, "Token 至少需要 8 位字符")
					return
				}
				saveConfig("token", t)
				globalConfig.Lock()
				globalConfig.Token = t
				globalConfig.Unlock()
				// 改 Token 会让全部已装 Agent 立刻掉线，属于高危动作，必须留痕
				audit(c, "token_change", "", "修改 Agent 通信 Token（全部节点将重新鉴权）", true)
				c.Status(200)
			})
			auth.POST("/settings/url", func(c *gin.Context) {
				u := c.PostForm("url")
				saveConfig("server_url", u)
				globalConfig.Lock()
				globalConfig.ServerURL = u
				globalConfig.Unlock()
				audit(c, "server_url", "", "修改面板公网地址："+u, true)
				c.Status(200)
			})
			auth.POST("/settings/alert", func(c *gin.Context) {
				tk, ch, wh := c.PostForm("token"), c.PostForm("chat"), c.PostForm("webhook")
				wf := c.PostForm("format")
				if wf == "" {
					wf = "generic"
				}
				saveConfig("tg_token", tk)
				saveConfig("tg_chat", ch)
				saveConfig("webhook_url", wh)
				saveConfig("webhook_format", wf)
				globalConfig.Lock()
				globalConfig.TGToken = tk
				globalConfig.TGChatID = ch
				globalConfig.WebhookURL = wh
				globalConfig.WebhookFormat = wf
				globalConfig.Unlock()
				audit(c, "alert_config", "", "更新告警通道配置（Webhook 格式："+wf+"）", true)
				c.Status(200)
			})
			auth.POST("/settings/test_alert", func(c *gin.Context) {
				if n := sendAlert("🔔 测试告警消息\nMonitor 配置成功！"); n == 0 {
					audit(c, "alert_test", "", "发送测试告警失败：未配置任何通知通道", false)
					c.String(400, "尚未配置任何通知通道，请先填写 Telegram 或 Webhook 地址")
					return
				}
				audit(c, "alert_test", "", "发送测试告警", true)
				c.Status(200)
			})
			// 访客可见性开关：退出登录后是否显示"节点"导航与列表。
			// IP 脱敏与该开关独立 —— 即使开着，游客也拿不到真实 IP。
			auth.POST("/settings/guest_nodes", func(c *gin.Context) {
				en := c.PostForm("enabled") == "1"
				saveConfig("guest_nodes", boolStr(en))
				globalConfig.Lock()
				globalConfig.GuestNodes = en
				globalConfig.Unlock()
				detail := "开启游客可见节点页（IP 脱敏不变）"
				if !en {
					detail = "关闭游客可见节点页（退出登录后仅显示概览与分析）"
				}
				audit(c, "guest_nodes", "", detail, true)
				c.Status(200)
			})
			auth.POST("/settings/update_node", func(c *gin.Context) {
				id := c.PostForm("id")
				name := cleanField(c.PostForm("name"), 64)
				sort, _ := strconv.Atoi(c.PostForm("sort"))
				upd := map[string]interface{}{"name": name, "sort_order": sort}
				// 分组也在这个入口一起提交；留空表示移出分组
				if _, ok := c.GetPostForm("group"); ok {
					upd["group"] = cleanField(c.PostForm("group"), 32)
				}
				db.Model(&Node{}).Where("agent_id=?", id).Updates(upd)
				audit(c, "node_update", id, "更新节点信息："+name, true)
				c.Status(200)
			})

			auth.POST("/settings/theme", func(c *gin.Context) {
				t := c.PostForm("theme")
				if t == "dark" || t == "light" {
					saveConfig("site_theme", t)
					globalConfig.Lock()
					globalConfig.SiteTheme = t
					globalConfig.Unlock()
					c.Status(200)
				} else {
					c.Status(400)
				}
			})

			// Agent 采集频率：注册表与持久化
			auth.GET("/settings/agent_interval", func(c *gin.Context) {
				globalConfig.RLock()
				hb, pg := globalConfig.HeartbeatSec, globalConfig.PingSec
				globalConfig.RUnlock()
				c.JSON(200, gin.H{"heartbeat_sec": hb, "ping_sec": pg})
			})
			auth.POST("/settings/agent_interval", func(c *gin.Context) {
				hb, e1 := strconv.Atoi(c.PostForm("heartbeat_sec"))
				pg, e2 := strconv.Atoi(c.PostForm("ping_sec"))
				if e1 != nil || e2 != nil {
					c.String(400, "参数格式不正确")
					return
				}
				if hb < 2 || hb > 300 || pg < 5 || pg > 3600 {
					c.String(400, "心跳间隔需 2~300 秒，探测间隔需 5~3600 秒")
					return
				}
				saveConfig("heartbeat_sec", strconv.Itoa(hb))
				saveConfig("ping_sec", strconv.Itoa(pg))
				globalConfig.Lock()
				globalConfig.HeartbeatSec, globalConfig.PingSec = hb, pg
				globalConfig.Unlock()
				audit(c, "agent_interval", "", fmt.Sprintf("采集频率：心跳 %ds / 探测 %ds", hb, pg), true)
				c.Status(200)
			})

			auth.GET("/settings/get_global_targets", func(c *gin.Context) {
				globalConfig.RLock()
				defer globalConfig.RUnlock()
				c.JSON(200, globalConfig.PingTargets)
			})

			auth.POST("/settings/save_global_targets", func(c *gin.Context) {
				var targets []PingTargetConfig
				if c.ShouldBindJSON(&targets) == nil {
					// 目标会被拼进 Agent 的 ping 命令，先收敛一下长度与非法字符
					for i := range targets {
						targets[i] = normalizePingTarget(targets[i])
					}
					b, _ := json.Marshal(targets)
					saveConfig("sys_ping_targets", string(b))
					globalConfig.Lock()
					globalConfig.PingTargets = targets
					globalConfig.Unlock()
					audit(c, "targets_save", "", fmt.Sprintf("保存监控目标，共 %d 项", len(targets)), true)
					c.Status(200)
				}
			})

			auth.POST("/settings/toggle_hide", func(c *gin.Context) {
				var n Node
				db.First(&n, "agent_id=?", c.PostForm("id"))
				db.Model(&n).Update("hide_id", !n.HideID)
				c.Status(200)
			})
			auth.POST("/settings/delete", func(c *gin.Context) {
				id := c.PostForm("id")
				var n Node
				db.First(&n, "agent_id=?", id)
				db.Model(&Node{}).Where("agent_id=?", id).Update("denied", true)
				cacheMutex.Lock()
				delete(statusCache, id)
				cacheMutex.Unlock()
				clearNodeAlertState(id)
				clearNodeSampleState(id)
				clearNodePingState(id)
				audit(c, "node_delete", id, "删除节点："+n.Name, true)
				c.Status(200)
			})

			// 保存外观配置（增加 padding 参数）
			auth.POST("/settings/appearance", func(c *gin.Context) {
				t := c.PostForm("type")
				u := c.PostForm("url")
				b := c.PostForm("blur")
				o := c.PostForm("opacity")
				p := c.PostForm("padding") // 获取内边距参数

				saveConfig("bg_type", t)
				saveConfig("bg_custom_url", u)
				saveConfig("bg_blur", b)
				saveConfig("card_opacity", o)
				saveConfig("card_padding", p)

				globalConfig.Lock()
				globalConfig.BgType = t
				globalConfig.BgCustomURL = u
				globalConfig.BgBlur, _ = strconv.Atoi(b)
				globalConfig.CardOpacity, _ = strconv.ParseFloat(o, 64)
				globalConfig.CardPadding, _ = strconv.Atoi(p)
				globalConfig.Unlock()
				c.Status(200)
			})

			// ================= 更新模块 =================

			// 检查更新
			auth.GET("/settings/update/check", func(c *gin.Context) {
				rel, err := cachedLatestRelease(false)
				if err != nil {
					c.JSON(200, gin.H{"error": err.Error()})
					return
				}
				c.JSON(200, gin.H{
					"current":      BuildVersion,
					"latest":       rel.Version,
					"has_update":   hasUpdate(BuildVersion, rel.Version),
					"notes":        rel.Notes,
					"url":          rel.URL,
					"published_at": rel.PublishedAt,
				})
			})

			// 更新任务状态
			auth.GET("/settings/update/status", func(c *gin.Context) {
				c.JSON(200, getUpdateState())
			})

			// 面板自更新
			auth.POST("/settings/update/server", func(c *gin.Context) {
				updateState.Lock()
				busy := updateState.Busy
				updateState.Unlock()
				if busy {
					c.JSON(200, gin.H{"error": "已有更新任务正在进行"})
					return
				}
				audit(c, "update_server", "", "触发面板自更新", true)
				startServerUpdate()
				c.Status(200)
			})

			// 同步客户端程序到面板
			auth.POST("/settings/update/agent_sync", func(c *gin.Context) {
				updateState.Lock()
				busy := updateState.Busy
				updateState.Unlock()
				if busy {
					c.JSON(200, gin.H{"error": "已有更新任务正在进行"})
					return
				}
				audit(c, "agent_sync", "", "同步客户端二进制到面板", true)
				startAgentSync()
				c.Status(200)
			})

			// 下发客户端更新指令（id=all 表示全部）
			auth.POST("/settings/update/agent_push", func(c *gin.Context) {
				target := c.PostForm("id")
				n, err := pushAgentUpdate(target)
				if err != nil {
					c.JSON(200, gin.H{"error": err.Error()})
					return
				}
				// 这是最敏感的一条：指令落到节点后会以 root 身份替换并重启进程
				label := target
				if target == "" || target == "all" {
					label = "全部节点"
				}
				audit(c, "agent_push", label, fmt.Sprintf("下发客户端更新，命中 %d 个节点", n), true)
				c.JSON(200, gin.H{"count": n})
			})

			// 更新模块基础信息
			auth.GET("/settings/update/info", func(c *gin.Context) {
				globalConfig.RLock()
				repo, proxy, cmd, bundle := globalConfig.UpdateRepo, globalConfig.UpdateProxy, globalConfig.RestartCmd, globalConfig.AgentBundleVersion
				globalConfig.RUnlock()
				if repo == "" {
					repo = defaultRepo
				}
				c.JSON(200, gin.H{"repo": repo, "proxy": proxy, "cmd": cmd, "bundle": bundle, "archs": cachedArchList()})
			})

			// 保存更新源
			auth.POST("/settings/update/source", func(c *gin.Context) {
				repo := strings.TrimSpace(c.PostForm("repo"))
				proxy := strings.TrimSpace(c.PostForm("proxy"))
				cmd := strings.TrimSpace(c.PostForm("cmd"))
				// 更新源直接决定「推给所有节点的二进制从哪来」，
				// 等同于一条对全部被控服务器的执行通道，不接受任意字符串
				if repo != "" && !validRepo(repo) {
					c.String(400, "仓库格式不正确，应为 owner/repo（如 jinhuaitao/Monitor）")
					return
				}
				if !validProxy(proxy) {
					c.String(400, "加速镜像必须是 https:// 开头的完整地址")
					return
				}
				saveConfig("update_repo", repo)
				saveConfig("update_proxy", proxy)
				saveConfig("restart_cmd", cmd)
				globalConfig.Lock()
				globalConfig.UpdateRepo = repo
				globalConfig.UpdateProxy = proxy
				globalConfig.RestartCmd = cmd
				globalConfig.Unlock()
				audit(c, "update_source", repo,
					fmt.Sprintf("更新源变更为 %s（镜像：%s）", repo, proxy), true)
				c.Status(200)
			})
		}
	}

	// 显式构造 http.Server 而不是 r.Run：默认 Server 没有任何读写超时，
	// 一条慢连接（Slowloris 之类）就能长期占用服务资源。
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		fmt.Printf(">> http://localhost:%s\n", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("面板监听端口 %s 失败: %v", port, err)
		}
	}()

	// 优雅退出：收到 SIGINT/SIGTERM 后等在途请求收尾，
	// 避免 SQLite 写到一半被中断、或响应只发出去半截。
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println(">> 面板正在优雅退出…")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("等待连接耗尽超时，强制退出: %v", err)
	}
}

// randomToken 生成一个 24 位十六进制随机串，用于首次运行时的 Agent 通信 Token。
//
// 为什么不写死一个「默认 Token」：面板的 /api/report 只认这个 Token，
// 而它是公开仓库里可见的常量 —— 任何知道默认值的人都能往面板里塞伪造节点、
// 或反过来读取下发给节点的 Ping 目标。首次运行随机生成并落库，
// 之后每次启动都从数据库读同一个值，Agent 不会因为重启而掉线。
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
	globalConfig.HeartbeatSec = 5
	globalConfig.PingSec = 20
	globalConfig.SessionEpoch = ""
	defaultTargets := []PingTargetConfig{
		{Target: "8.8.8.8:53", Alias: "Google DNS", Type: "tcp", Enabled: true, Timeout: 2, Group: "公网 DNS"},
		{Target: "1.1.1.1:53", Alias: "Cloudflare DNS", Type: "tcp", Enabled: true, Timeout: 2, Group: "公网 DNS"},
	}

	seen := make(map[string]bool, len(cfgs))
	for _, c := range cfgs {
		seen[c.Key] = true
		switch c.Key {
		case "token":
			globalConfig.Token = c.Value
		case "server_url":
			globalConfig.ServerURL = c.Value
		case "tg_token":
			globalConfig.TGToken = c.Value
		case "tg_chat":
			globalConfig.TGChatID = c.Value
		case "webhook_url":
			globalConfig.WebhookURL = c.Value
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
		case "sys_ping_targets":
			json.Unmarshal([]byte(c.Value), &globalConfig.PingTargets)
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
		// === 邮件通知（详见 notify.go）===
		case "smtp_host":
			globalConfig.SMTPHost = c.Value
		case "smtp_port":
			globalConfig.SMTPPort, _ = strconv.Atoi(c.Value)
		case "smtp_user":
			globalConfig.SMTPUser = c.Value
		case "smtp_pass":
			globalConfig.SMTPPass = c.Value
		case "smtp_from":
			globalConfig.SMTPFrom = c.Value
		case "smtp_to":
			globalConfig.SMTPTo = c.Value
		case "mail_enabled":
			globalConfig.MailEnabled = c.Value == "1"
		// === 访客可见性 ===
		case "guest_nodes":
			globalConfig.GuestNodes = c.Value == "1"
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
		"heartbeat_sec":      strconv.Itoa(globalConfig.HeartbeatSec),
		"ping_sec":           strconv.Itoa(globalConfig.PingSec),
	}
	for k, v := range defaults {
		if !seen[k] {
			saveConfig(k, v)
		}
	}
}

func saveConfig(k, v string) {
	db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&AppConfig{Key: k, Value: v})
}

func dashboardHandler(c *gin.Context) {
	isAdmin := isAdminSession(c)
	t, _ := template.New("d").Parse(htmlDashboard)
	sch := "http://"
	if c.Request.TLS != nil {
		sch = "https://"
	}

	globalConfig.RLock()
	tk := globalConfig.Token
	u := globalConfig.ServerURL
	tgt := globalConfig.TGToken
	tgc := globalConfig.TGChatID
	wh := globalConfig.WebhookURL
	whFmt := globalConfig.WebhookFormat
	bgType := globalConfig.BgType
	bgUrl := globalConfig.BgCustomURL
	bgBlur := globalConfig.BgBlur
	cardOp := globalConfig.CardOpacity
	cardPad := globalConfig.CardPadding
	theme := globalConfig.SiteTheme
	repo := globalConfig.UpdateRepo
	proxy := globalConfig.UpdateProxy
	rCmd := globalConfig.RestartCmd
	bundle := globalConfig.AgentBundleVersion
	// 游客可见性：节点页开关对所有角色生效（前端据此显示/隐藏导航）
	guestNodes := globalConfig.GuestNodes
	globalConfig.RUnlock()

	if !isAdmin {
		tk = ""
		u = ""
		tgt = ""
		tgc = ""
		wh = ""
		repo = ""
		proxy = ""
		rCmd = ""
		bundle = ""
	}
	if repo == "" {
		repo = defaultRepo
	}
	if whFmt == "" {
		whFmt = "generic"
	}

	t.Execute(c.Writer, map[string]interface{}{
		"BrowserURL": sch + c.Request.Host, "CustomServerURL": u, "Token": tk, "TGToken": tgt, "TGChatID": tgc, "WebhookURL": wh,
		"WebhookFormat": whFmt, "BcryptCost": bcryptCost,
		"AdminName":   currentUser(c),
		"DownloadURL": "/api/download", "IsAdmin": isAdmin,
		// 安装命令模板：前端用它为已有节点生成命令，与后端 installCommand() 同源
		"InstallTmpl": installCmdTmpl,
		"BgType":      bgType, "BgCustomURL": bgUrl, "BgBlur": bgBlur, "CardOpacity": cardOp,
		"CardPadding": cardPad,
		"Theme":       theme,
		// === 版本更新 ===
		"Version": displayVersion(), "UpdateRepo": repo, "UpdateProxy": proxy,
		"RestartCmd": rCmd, "AgentBundleVersion": bundle,
		// === 访客可见性 ===
		"GuestNodes": guestNodes,
	})
}

func authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		var cnt int64
		db.Model(&User{}).Count(&cnt)
		if cnt == 0 {
			c.Redirect(302, "/setup")
			c.Abort()
			return
		}
		if !isAdminSession(c) {
			// 会话失效（未登录 / Cookie 过期 / 改密码后 epoch 变更）一律回登录页。
			// 这里顺手把脏 Cookie 清掉，避免浏览器带着一份永远无效的会话反复重试。
			s := sessions.Default(c)
			if s.Get("user") != nil {
				s.Clear()
				s.Save()
			}
			c.Redirect(302, "/login")
			c.Abort()
			return
		}
		c.Next()
	}
}

// ================= 密码存储 =================
//
// 早期版本用的是「随机盐 + 单轮 SHA-256」。它的问题不在于加没加盐，
// 而在于 SHA-256 是为速度设计的：一张消费级显卡每秒能算上百亿次，
// 一旦数据库泄露（备份文件、误挂载的卷），口令基本等于明文。
//
// 现在改用 bcrypt：内置盐、可调工作因子，天生抗暴力破解。
// 为兼容老库，checkPwd 仍能识别旧的 salt$sha256 格式，
// 并在登录成功的那一刻原地升级为 bcrypt —— 用户不需要重置密码。

// bcryptCost 12 在现代 CPU 上单次约 200~300ms：
// 登录体验几乎无感，但把离线爆破的成本抬高了几个数量级。
const bcryptCost = 12

// loginDummyHash 一个一次性随机 bcrypt 哈希，仅在「用户名不存在」时用它
// 跑一次比对，把两种失败路径的响应耗时拉平（见 POST /login）。
// 用 OnceValue 延迟到第一次登录失败才计算，不拖慢启动。
var loginDummyHash = sync.OnceValue(func() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hashPwd(hex.EncodeToString(b))
})

// 安全增强: 密码哈希（bcrypt）
func hashPwd(password string) string {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		// 理论上不会失败；真失败时退回旧格式，保证功能不中断
		salt := make([]byte, 16)
		rand.Read(salt)
		sum := sha256.Sum256(append(salt, []byte(password)...))
		return hex.EncodeToString(salt) + "$" + hex.EncodeToString(sum[:])
	}
	return string(h)
}

// checkPwd 校验密码；第二个返回值表示「该哈希是旧格式，应升级」
func checkPwd(password, stored string) bool {
	ok, _ := checkPwdUpgrade(password, stored)
	return ok
}

func checkPwdUpgrade(password, stored string) (bool, bool) {
	if strings.HasPrefix(stored, "$2a$") || strings.HasPrefix(stored, "$2b$") || strings.HasPrefix(stored, "$2y$") {
		return bcrypt.CompareHashAndPassword([]byte(stored), []byte(password)) == nil, false
	}
	// 旧格式：salt$sha256
	parts := strings.Split(stored, "$")
	if len(parts) != 2 {
		return false, false
	}
	salt, err1 := hex.DecodeString(parts[0])
	expectedHash, err2 := hex.DecodeString(parts[1])
	if err1 != nil || err2 != nil {
		return false, false
	}
	actualHash := sha256.Sum256(append(salt, []byte(password)...))
	if subtle.ConstantTimeCompare(expectedHash, actualHash[:]) != 1 {
		return false, false
	}
	return true, true
}

// cleanField 剔除控制字符并截断到指定长度
func cleanField(v string, max int) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
	if rs := []rune(v); len(rs) > max {
		v = string(rs[:max])
	}
	return strings.TrimSpace(v)
}

// sanitizeReport 收敛 Agent 上报的文本字段。
//
// 这些字段（os / ip / version / arch / agent_id）会原样出现在面板界面上，
// 属于不可信输入：任何拿到 Token 的人都能往 /api/report 里塞任意内容。
// 前端已经做了转义（那才是防 XSS 的正解），这里再限长 + 去控制字符，
// 避免超长内容把卡片布局撑坏，也顺带挡住换行注入之类的花样。
func sanitizeReport(s *SystemStatus) {
	s.AgentID = cleanField(s.AgentID, 64)
	s.OS = cleanField(s.OS, 64)
	s.IP = cleanField(s.IP, 64)
	s.Version = cleanField(s.Version, 32)
	s.Arch = cleanField(s.Arch, 16)
	s.CPUModel = cleanField(s.CPUModel, 96)

	// 容量字段同样不可信：一个被篡改的 Agent 可以上报 2^64-1，
	// 前端会把它渲染成天文数字。超过 1 PiB 的一律视为无效置零，
	// 前端据此显示「—」而不是一个假数字。
	const maxSaneBytes = uint64(1) << 50 // 1 PiB
	if s.MemTotal > maxSaneBytes {
		s.MemTotal = 0
	}
	if s.DiskTotal > maxSaneBytes {
		s.DiskTotal = 0
	}
}

// ================= Agent =================

// resSampleAt 记录每个节点最近一次资源历史采样的时间。
// 资源曲线只需要分钟级粒度，心跳却是秒级的，必须限频：
// 既控制 monitor_histories 的膨胀速度，也让采样点均匀分布。
var resSampleAt = struct {
	sync.Mutex
	m map[string]time.Time
}{m: make(map[string]time.Time)}

const resourceSampleInterval = time.Minute

func shouldSampleResources(agentID string) bool {
	resSampleAt.Lock()
	defer resSampleAt.Unlock()
	if last, ok := resSampleAt.m[agentID]; ok && time.Since(last) < resourceSampleInterval {
		return false
	}
	resSampleAt.m[agentID] = time.Now()
	return true
}

// clearNodeSampleState 节点删除后清掉采样记录，防止 map 无限增长
func clearNodeSampleState(agentID string) {
	resSampleAt.Lock()
	delete(resSampleAt.m, agentID)
	resSampleAt.Unlock()
}

func runAgent(server, token, id string) {
	fmt.Printf("Agent -> %s (ID:%s)\n", server, id)
	// systemd / Docker stop 发 SIGTERM。早期 Agent 直接被杀，
	// 面板要等到离线判定超时才知道节点没了。这里捕获信号，
	// 立即上报一次最后一次心跳，让面板秒级感知。
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)
	go func() {
		<-stop
		fmt.Println(">> 收到退出信号，正在上报最终心跳…")
		// 用短超时避免退出被慢网络拖住
		c := &http.Client{Timeout: 2 * time.Second}
		body, _ := json.Marshal(SystemStatus{AgentID: id, OS: "shutting-down", LastUpdate: time.Now()})
		req, _ := http.NewRequest("POST", strings.TrimRight(server, "/")+"/api/report", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", token)
		if resp, err := c.Do(req); err == nil {
			resp.Body.Close()
		}
		os.Exit(0)
	}()
	url := fmt.Sprintf("%s/api/report", server) // 移除 URL 参数
	client := &http.Client{Timeout: 5 * time.Second}

	// host.Info() 在无权限或精简容器里可能返回错误，gopsutil 此时给的是 nil 指针，
	// 直接取字段会 panic —— 而且 Agent 是被守护进程拉起的，崩了只表现为"节点莫名离线"。
	osInfo, hostName, kernel, osRelease := "unknown", "", "", ""
	bootTime := uint64(0)
	if hostInfo, err := host.Info(); err == nil && hostInfo != nil {
		osInfo = fmt.Sprintf("%s %s", hostInfo.Platform, hostInfo.PlatformVersion)
		hostName, kernel, osRelease = hostInfo.Hostname, hostInfo.KernelVersion, hostInfo.OS
		bootTime = hostInfo.BootTime
	}
	// 时区：Zone() 返回时区缩写与相对 UTC 的偏移秒数
	zoneName, offsetSec := time.Now().Zone()
	timezone := zoneName
	if timezone == "" {
		timezone = "UTC"
	}
	timezone += fmt.Sprintf(" (UTC%+d)", offsetSec/3600)
	cpuCores := 0
	if n, err := cpu.Counts(true); err == nil {
		cpuCores = n
	}
	agentStart := time.Now()

	// CPU 型号在进程生命周期内不会变，循环外只读一次。
	// cpu.Info() 要解析 /proc/cpuinfo，塞进 2 秒一次的循环里纯属浪费。
	cpuModel := ""
	if infos, err := cpu.Info(); err == nil && len(infos) > 0 {
		cpuModel = strings.TrimSpace(infos[0].ModelName)
	}

	var lastIn, lastOut uint64
	var lastTime time.Time
	currentTargets := []PingTargetConfig{{Target: "8.8.8.8:53", Alias: "Google DNS", Type: "tcp", Enabled: true, Timeout: 2}}

	// 采集频率：服务端可下发，Agent 动态应用；未下发时用默认值
	pingInterval := 20 * time.Second
	heartbeatInterval := 5 * time.Second

	var latestPingResults = make(map[string]int64) // 缓存 Ping 结果
	var lastPingTime time.Time                     // 上次 Ping 的时间

	// 机器深度信息：负载/进程/分区/网卡/TCP 都相对昂贵，
	// 每 60 秒采一次即可，心跳仍是 5 秒；缓存最近一次结果随心跳上报。
	var latestMachine struct {
		load1, load5, load15 float64
		processCount         int
		partitions           []DiskPartition
		interfaces           []NetworkInterface
		tcpStats             map[string]uint64
	}
	var lastMachineTime time.Time

	// 自更新：记录失败版本，避免反复重试
	updateFails := make(map[string]time.Time)

	for {
		// 1. 获取系统基础数据 (保持每 2秒 获取一次)
		cIdx, _ := cpu.Percent(0, false)
		vm, _ := mem.VirtualMemory()
		du, _ := disk.Usage("/")
		nio, _ := gonet.IOCounters(false)

		cVal := 0.0
		if len(cIdx) > 0 {
			cVal = cIdx[0]
		}
		// gopsutil 在采集失败时返回的是 nil 指针而不是零值结构体，
		// 直接 vm.UsedPercent 会 panic 掉整个 Agent（且是静默的，
		// 面板上只表现为"节点突然离线"）。这里显式判空。
		memUsedPct, memTotal := 0.0, uint64(0)
		if vm != nil {
			memUsedPct, memTotal = vm.UsedPercent, vm.Total
		}
		diskUsedPct, diskTotal := 0.0, uint64(0)
		if du != nil {
			diskUsedPct, diskTotal = du.UsedPercent, du.Total
		}
		curIn, curOut := uint64(0), uint64(0)
		if len(nio) > 0 {
			curIn = nio[0].BytesRecv
			curOut = nio[0].BytesSent
		}

		now := time.Now()
		spIn, spOut := uint64(0), uint64(0)
		if !lastTime.IsZero() {
			d := now.Sub(lastTime).Seconds()
			if d > 0 {
				if curIn >= lastIn {
					spIn = uint64(float64(curIn-lastIn) / d)
				}
				if curOut >= lastOut {
					spOut = uint64(float64(curOut-lastOut) / d)
				}
			}
		}
		lastIn, lastOut, lastTime = curIn, curOut, now

		// Ping 逻辑带时间锁
		if time.Since(lastPingTime) >= pingInterval {
			tempResults := make(map[string]int64)
			var wg sync.WaitGroup
			var mu sync.Mutex

			for _, t := range currentTargets {
				if !t.Enabled {
					continue // 停用的目标不发起探测
				}
				wg.Add(1)
				go func(t PingTargetConfig) {
					defer wg.Done()
					// 与面板「连通性测试」共用同一套判定，避免口径漂移
					ms, _ := probeTarget(t)
					if ms <= 0 {
						ms = -1 // 失败也上报，面板据此算真实丢包率
					}
					mu.Lock()
					tempResults[t.Target] = ms
					mu.Unlock()
				}(t)
			}
			wg.Wait()

			latestPingResults = tempResults
			lastPingTime = time.Now()
		}

		// 机器深度信息：60 秒采一次，结果缓存在 latestMachine 随心跳上报
		if time.Since(lastMachineTime) >= 60*time.Second || lastMachineTime.IsZero() {
			lastMachineTime = time.Now()
			if l, err := load.Avg(); err == nil && l != nil {
				latestMachine.load1, latestMachine.load5, latestMachine.load15 = l.Load1, l.Load5, l.Load15
			}
			if pids, err := process.Pids(); err == nil {
				latestMachine.processCount = len(pids)
			}
			// 磁盘分区：跳过伪文件系统，只保留真实挂载点
			if parts, err := disk.Partitions(false); err == nil {
				list := make([]DiskPartition, 0, len(parts))
				for _, pt := range parts {
					if pt.Fstype == "overlay" || pt.Fstype == "tmpfs" || pt.Fstype == "devtmpfs" ||
						strings.HasPrefix(pt.Device, "/dev/loop") {
						continue
					}
					du, err := disk.Usage(pt.Mountpoint)
					if err != nil || du == nil || du.Total == 0 {
						continue
					}
					list = append(list, DiskPartition{
						MountPoint: pt.Mountpoint, Device: pt.Device, FSType: pt.Fstype,
						Total: du.Total, Used: du.Used, Free: du.Free, UsedPct: du.UsedPercent,
					})
				}
				latestMachine.partitions = list
			}
			// 网卡：地址与累计流量
			if nets, err := gonet.Interfaces(); err == nil {
				list := make([]NetworkInterface, 0, len(nets))
				for _, ni := range nets {
					if strings.HasPrefix(ni.Name, "lo") || ni.Name == "" {
						continue
					}
					addrs := make([]string, 0, len(ni.Addrs))
					for _, a := range ni.Addrs {
						addrs = append(addrs, a.Addr)
					}
					list = append(list, NetworkInterface{Name: ni.Name, MAC: ni.HardwareAddr,
						Addresses: addrs})
				}
				latestMachine.interfaces = list
			}
			// 网卡累计流量（按接口名汇总进详情）
			if counters, err := gonet.IOCounters(true); err == nil {
				byName := make(map[string]NetworkInterface, len(counters))
				for _, c := range counters {
					byName[c.Name] = NetworkInterface{Name: c.Name, BytesRecv: c.BytesRecv, BytesSent: c.BytesSent}
				}
				for i := range latestMachine.interfaces {
					if c, ok := byName[latestMachine.interfaces[i].Name]; ok {
						latestMachine.interfaces[i].BytesRecv = c.BytesRecv
						latestMachine.interfaces[i].BytesSent = c.BytesSent
					}
				}
			}
			// TCP 连接按状态统计
			if conns, err := gonet.Connections("tcp"); err == nil {
				stats := make(map[string]uint64)
				for _, c := range conns {
					stats[c.Status]++
				}
				latestMachine.tcpStats = stats
			}
		}

		uptime, _ := host.Uptime()

		s := SystemStatus{
			AgentID: id, OS: osInfo, Uptime: uptime,
			CPUUsage: cVal, MemUsedPercent: memUsedPct, DiskUsedPercent: diskUsedPct,
			NetInSpeed: spIn, NetOutSpeed: spOut, NetTotalIn: curIn, NetTotalOut: curOut,
			PingResults: latestPingResults,
			Version:     BuildVersion,   // [新增] 上报自身版本，供面板判断是否需要更新
			Arch:        runtime.GOARCH, // [新增] 上报架构，用于分发对应二进制
			CPUModel:    cpuModel,       // [新增] CPU 型号，供面板展示硬件规格
			MemTotal:    memTotal,       // [新增] 物理内存总量
			DiskTotal:   diskTotal,      // [新增] 根分区总容量
			Hostname:    hostName, Kernel: kernel, OSRelease: osRelease, BootTime: bootTime,
			Timezone: timezone, CPUCores: cpuCores,
			Load1: latestMachine.load1, Load5: latestMachine.load5, Load15: latestMachine.load15,
			ProcessCount: latestMachine.processCount,
			Partitions:   latestMachine.partitions, Interfaces: latestMachine.interfaces,
			TCPStats:   latestMachine.tcpStats,
			AgentUpSec: uint64(time.Since(agentStart).Seconds()),
		}

		d, _ := json.Marshal(s)
		req, _ := http.NewRequest("POST", url, bytes.NewBuffer(d))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", token)

		resp, err := client.Do(req)

		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			var serverResp AgentResponse
			if json.Unmarshal(body, &serverResp) == nil {
				if serverResp.Status == "stop" {
					fmt.Println(">> 收到停止指令，Agent 正在停止...")
					uninstallAgent()
					return
				}
				// nil 表示响应未携带该字段（兼容老服务端）；空数组表示「清空所有目标」
				if serverResp.PingTargets != nil {
					newStr, _ := json.Marshal(serverResp.PingTargets)
					oldStr, _ := json.Marshal(currentTargets)
					if string(newStr) != string(oldStr) {
						fmt.Printf("Config Update: Targets -> %s\n", newStr)
						currentTargets = serverResp.PingTargets
						lastPingTime = time.Time{}
					}
				}
				// 采集频率由服务端统一下发，改配置无需重装 Agent
				if serverResp.HeartbeatSec >= 2 && serverResp.HeartbeatSec <= 300 {
					if d := time.Duration(serverResp.HeartbeatSec) * time.Second; d != heartbeatInterval {
						fmt.Printf("Config Update: Heartbeat -> %ds\n", serverResp.HeartbeatSec)
						heartbeatInterval = d
					}
				}
				if serverResp.PingSec >= 5 && serverResp.PingSec <= 3600 {
					if d := time.Duration(serverResp.PingSec) * time.Second; d != pingInterval {
						fmt.Printf("Config Update: Ping -> %ds\n", serverResp.PingSec)
						pingInterval = d
					}
				}

				// [新增] 处理面板下发的自更新指令
				if serverResp.Update != nil && serverResp.Update.URL != "" {
					upd := serverResp.Update
					if upd.Version != "" && upd.Version != BuildVersion && canRetryUpdate(updateFails, upd.Version) {
						fmt.Printf(">> 收到更新指令: %s => %s\n", BuildVersion, upd.Version)
						if err := doAgentUpdate(server, token, *upd); err != nil {
							fmt.Println("⚠️ 更新失败:", err)
							updateFails[upd.Version] = time.Now()
						}
						// 成功时 doAgentUpdate 内部会替换自身并退出进程
					}
				}
			}
		}

		time.Sleep(heartbeatInterval)
	}
}

// 修复后的自动卸载逻辑
func uninstallAgent() {
	fmt.Println(">> 收到卸载指令，开始执行自我销毁...")

	// 1. 获取二进制真实路径。os.Args[0] 在 systemd 下可能是相对路径或软链接，
	// selfPath() 统一解析为绝对路径并跟随软链接
	binPath := selfPath()
	fmt.Println("-> 二进制路径:", binPath)

	// 2. 根据系统类型清理服务配置
	// 凭据文件与安装方式无关，统一删除
	removeAgentEnv()

	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		// ================= Alpine (OpenRC) 逻辑 =================
		fmt.Println("-> 检测到 Alpine 系统，正在清理 OpenRC 服务...")

		exec.Command("rc-update", "del", "monitor").Run()
		if err := os.Remove("/etc/init.d/monitor"); err == nil {
			fmt.Println("✅ 服务脚本已删除 (/etc/init.d/monitor)")
		} else {
			fmt.Printf("⚠️ 删除服务脚本失败 (可能已不存在): %v\n", err)
		}

	} else {
		// ================= Debian/Ubuntu/CentOS (Systemd) 逻辑 =================
		fmt.Println("-> 检测到 Systemd 系统，正在清理服务...")

		exec.Command("systemctl", "disable", "monitor").Run()
		serviceFile := "/etc/systemd/system/monitor.service"
		if err := os.Remove(serviceFile); err == nil {
			fmt.Println("✅ 服务文件已删除 (/etc/systemd/system/monitor.service)")
		} else {
			fmt.Printf("⚠️ 删除服务文件失败 (可能已不存在): %v\n", err)
		}
		exec.Command("systemctl", "daemon-reload").Run()
	}

	// 3. 删除 Agent 二进制文件自身
	if err := os.Remove(binPath); err == nil {
		fmt.Println("✅ Agent 自身文件已删除")
	} else {
		fmt.Printf("⚠️ 删除自身文件失败: %v\n", err)
		// 备用方案：尝试重命名
		os.Rename(binPath, binPath+".del")
	}

	// 4. 退出进程，由系统守护进程尝试重启失败从而彻底终止
	fmt.Println("👋 卸载完成，再见！")
	os.Exit(0)
}

// execPing 执行一次 ICMP 探测。
// 各平台的超时参数不同：Windows 用 -w 毫秒；Linux 用 -W 秒；
// macOS/BSD 的 -W 是 deadline（毫秒），必须用 -t 指定等待秒数 ——
// 早期统一用 -W 1 在 macOS 上等于 1 毫秒，几乎必然超时。
func execPing(ip string, timeoutSec int) int64 {
	if timeoutSec <= 0 || timeoutSec > 30 {
		timeoutSec = 2
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("ping", "-n", "1", "-w", strconv.Itoa(timeoutSec*1000), ip)
	case "darwin", "freebsd", "openbsd", "netbsd":
		cmd = exec.Command("ping", "-c", "1", "-t", strconv.Itoa(timeoutSec), ip)
	default:
		cmd = exec.Command("ping", "-c", "1", "-W", strconv.Itoa(timeoutSec), ip)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0
	}
	re := regexp.MustCompile(`(?i)(?:time|时间)[=<]([\d\.]+)`)
	matches := re.FindStringSubmatch(string(out))
	if len(matches) > 1 {
		val, _ := strconv.ParseFloat(matches[1], 64)
		return int64(val)
	}
	return 0
}
