package main

// ================= HTTP 中间件 =================
//
// 这一层集中处理「每个请求都要过一遍」的三件事：访问日志、请求体上限、
// 以及反向代理下的真实客户端地址。放在单独文件里，是为了让 routes.go
// 只负责路由装配，不再被这类横切逻辑淹没。

import (
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

// trustedProxies 读取 TRUSTED_PROXIES 环境变量。
//
// 为什么必须可配置：面板的登录限流与审计都按「来源 IP」计数，而 README 要求
// 公网部署走 HTTPS —— 实际上几乎必然挂在 Nginx/Caddy 后面。此时 TCP 对端
// 永远是 127.0.0.1：
//   - 任何人失败 5 次，全体管理员一起被锁 10 分钟；
//   - 审计日志里的来源 IP 全是代理地址，追责链条直接断掉。
//
// 反过来，无条件采信 X-Forwarded-For 又等于让攻击者随便伪造来源、绕过限流。
// 唯一正确的做法是：只信任显式声明的代理地址，由 gin 负责「仅当直连对端
// 属于可信代理时才解析 XFF」。未配置时保持原来的严格模式（不信任任何代理头）。
func trustedProxies() []string {
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES"))
	if raw == "" {
		return nil
	}
	out := make([]string, 0, 4)
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// peerIsTrusted 判断直连对端是否落在 TRUSTED_PROXIES 里。
//
// gin 内部也维护了同样的名单（用于 ClientIP），但这里需要自己判一次：
// 「是否采信 X-Forwarded-Proto」必须和对端身份绑定，否则任何直连客户端
// 都能靠伪造一个头，把明文请求伪装成 HTTPS，骗到带 Secure 的 Cookie。
func peerIsTrusted(remoteIP string) bool {
	ip := net.ParseIP(strings.TrimSpace(remoteIP))
	if ip == nil {
		return false
	}
	for _, p := range trustedProxies() {
		if strings.Contains(p, "/") {
			if _, cidr, err := net.ParseCIDR(p); err == nil && cidr.Contains(ip) {
				return true
			}
			continue
		}
		if pip := net.ParseIP(p); pip != nil && pip.Equal(ip) {
			return true
		}
	}
	return false
}

// isHTTPSRequest 判断这一次请求是否经由 HTTPS 到达。
//
// 为什么不能只在启动时按 ServerURL 前缀算一次：面板默认不填公网地址，
// 而生产部署几乎必然由 Nginx / Caddy 终结 TLS —— 此时 ServerURL 是空的，
// 「是否 HTTPS」只有每个请求自己知道。早期实现因此给所有会话都省掉了
// Secure 标记，Cookie 可以经明文链路被截获。
//
// 采信顺序：TLS 握手状态（最可靠）> 可信代理的 X-Forwarded-Proto（仅当
// 对端在 TRUSTED_PROXIES 内）> 其余一律按 HTTP 处理。
func isHTTPSRequest(c *gin.Context) bool {
	if c == nil {
		return false
	}
	if c.Request != nil && c.Request.TLS != nil {
		return true
	}
	if !peerIsTrusted(c.RemoteIP()) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")), "https")
}

// sessionSecurity 按请求决定会话 Cookie 的属性。
//
// 会话在中间件链里是「请求级对象」，每次 Save 都会读它自己的 Options，
// 因此在请求进来时覆写一次，就能让同一份 cookie store 在 HTTPS 与 HTTP
// 两种链路上各自正确 —— 启动时设一次全局值做不到这一点。
//
// 用 c.Get 而不是 sessions.Default：后者是 MustGet，一旦中间件顺序被改动
// （比如有人把 sessionSecurity 提到 sessions.Sessions 前面），每个请求都会
// panic 成 500，而这里最多只是少设一个属性。
func sessionSecurity() gin.HandlerFunc {
	return func(c *gin.Context) {
		if v, ok := c.Get(sessions.DefaultKey); ok {
			if s, ok := v.(sessions.Session); ok && s != nil {
				s.Options(sessions.Options{
					Path:     "/",
					MaxAge:   3600 * 24,
					HttpOnly: true,
					Secure:   isHTTPSRequest(c),
					SameSite: http.SameSiteStrictMode,
				})
			}
		}
		c.Next()
	}
}

// accessLogger 替代 gin.Default() 自带的 Logger。
//
// 默认 Logger 会把每一次请求都打一行，而 Agent 心跳是每节点每 5 秒一次：
// 100 个节点 ≈ 20 请求/秒 ≈ 170 万行/天，日志文件会先于监控数据把磁盘写满。
// 心跳与健康探针因此不记日志，其余请求保留方法/路径/状态/耗时/来源。
func accessLogger() gin.HandlerFunc {
	skip := map[string]bool{
		"/api/report": true, // 心跳，量大且无排障价值
		"/healthz":    true, // 容器探针，30 秒一次
	}
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if skip[path] {
			c.Next()
			return
		}
		start := time.Now()
		c.Next()
		latency := time.Since(start)
		if latency < time.Millisecond {
			latency = time.Millisecond
		}
		log.Printf("%s %s %d %s %s", c.Request.Method, path, c.Writer.Status(),
			latency.Round(time.Millisecond), clientIP(c))
	}
}

// bodyLimit 限制请求体大小。
//
// 没有上限时，任何拿到 Token 的人都能往 /api/report 里塞一个几百 MB 的 JSON，
// 面板会先把它读进内存再解析 —— 一条请求就能把进程撑爆。
// 心跳报文只有几 KB，8 MB 对 CSV 导入等正常场景也足够宽松。
func bodyLimit(max int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, max)
		}
		c.Next()
	}
}

// securityHeaders 三项零副作用的响应头。
// 页面带有大量内联脚本/样式，上严格 CSP 会直接打挂界面，因此不设 CSP。
func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "SAMEORIGIN")
		c.Header("Referrer-Policy", "no-referrer")
		c.Next()
	}
}
