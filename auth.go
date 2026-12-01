package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

// guestNodeDataGuard 是公开 /api 组的统一数据门禁。
//
// 历史上的游客开关只挡了页面模板和 /api/stats，节点明细仍可从
// /api/sla、/api/targets/health、/api/history/* 匿名取得。鉴权必须
// 落在数据接口层，不能依赖前端隐藏入口。
//
// 放行的接口只有两类：
//   - Agent 协议（/api/report）与壁纸代理（/api/bing），本身不含节点明细；
//   - 纯聚合指标（/api/overview、/api/history/overview），不含节点 ID/目标地址，
//     游客页在关闭节点可见性时仍需展示汇总面板。
func guestNodeDataGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.URL.Path {
		case "/api/report", "/api/bing", "/api/overview", "/api/history/overview":
			c.Next()
			return
		}
		if isAdminSession(c) {
			c.Next()
			return
		}
		globalConfig.RLock()
		allowed := globalConfig.GuestNodes
		globalConfig.RUnlock()
		if !allowed {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "节点数据未公开"})
			return
		}
		c.Next()
	}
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

// clientIP 返回真实客户端地址。
//
// 只有在 TRUSTED_PROXIES 声明了代理地址时，gin 才会采信 X-Forwarded-For；
// 否则等价于 RemoteIP（真实 TCP 对端），与旧行为一致。
// 登录限流与审计都必须走这里 —— 用 RemoteIP 会把反代后的所有人算成同一个来源。
func clientIP(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if ip := c.ClientIP(); ip != "" {
		return ip
	}
	return c.RemoteIP()
}

// ================= Agent 身份 =================

// agentNodeByToken 用「节点独立凭据」反查节点。
//
// 早期所有节点共用同一个全局 Token，而 agent_id 由请求体自报 —— 任何一个
// 被拿下的节点都能冒充任意其他节点、伪造数据、创建幽灵节点。现在新节点
// 安装时各自持有一份独立 Token，身份由 Token 反查得出，不再听信请求体。
func agentNodeByToken(token string) *Node {
	if token == "" || db == nil {
		return nil
	}
	var n Node
	if err := db.Where("token = ?", token).First(&n).Error; err != nil {
		return nil
	}
	return &n
}

// authorizeReport 判定一次心跳的身份，返回应采信的 agent_id。
//
// 三条路径：
//  1. Token 命中某个节点的独立凭据 → 身份即该节点，请求体里的 ID 必须一致；
//  2. Token 等于全局 Token → 历史兼容路径，沿用请求体 ID，但【禁止】冒用
//     已经启用独立凭据的节点（否则老 Token 会成为绕过新机制的万能钥匙）；
//  3. 其余一律 401。
//
// 状态码由调用方直接回写，便于测试与日志定位。
func authorizeReport(clientToken, bodyID string) (string, *Node, int) {
	if clientToken == "" {
		return "", nil, http.StatusUnauthorized
	}
	if n := agentNodeByToken(clientToken); n != nil {
		if bodyID != "" && bodyID != n.AgentID {
			return "", nil, http.StatusForbidden
		}
		return n.AgentID, n, http.StatusOK
	}

	globalConfig.RLock()
	global := globalConfig.Token
	globalConfig.RUnlock()
	if !tokenEqual(clientToken, global) {
		return "", nil, http.StatusUnauthorized
	}

	// 全局 Token 不再允许「空 ID 建节点」：空主键会污染 nodes 表
	if bodyID == "" {
		return "", nil, http.StatusBadRequest
	}
	var n Node
	if db != nil && db.Where("agent_id = ?", bodyID).First(&n).Error == nil && n.Token != "" {
		return "", nil, http.StatusForbidden
	}
	return bodyID, nil, http.StatusOK
}

// maskGuestStatus 收敛游客可见字段。
//
// 只改 IP 是不够的：ping_results 的键就是监控目标地址（内网域名/IP 很常见），
// 分区设备名、主机名、内核版本同样是可被用来定位资产的信息。
// 游客页只需要「节点名 + 资源水位 + 在线状态」，其余一律清空。
// Group 保留：它只是管理员自定义的分类标签，游客页用它做分组展示。
func maskGuestStatus(s *SystemStatus) {
	s.IP = "Hidden"
	s.Hostname = ""
	s.Kernel = ""
	s.OSRelease = ""
	s.Partitions = nil
	s.Interfaces = nil
	s.PingResults = nil
	s.TCPStats = nil
	s.PendingUpdate = ""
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
