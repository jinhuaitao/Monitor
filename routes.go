package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite" // 纯 Go SQLite 驱动：无需 CGO，可静态编译
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func runServer(port string) {
	var err error
	dbPath = "monitor.db"
	db, err = gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		panic(err)
	}

	db.AutoMigrate(&User{}, &AppConfig{}, &Node{}, &MonitorHistory{}, &AuditLog{}, &AlertEvent{}, &NodeStatusSample{}, &AlertSilence{})
	// 维护窗口 / 通知投递日志功能已下线：旧版本数据库可能残留这些表，启动时删除
	for _, table := range []string{"maintenance_windows", "notification_logs"} {
		if err := db.Exec("DROP TABLE IF EXISTS " + table).Error; err != nil {
			log.Printf("删除旧表 %s 失败: %v", table, err)
		}
	}
	loadGlobalConfig()
	go monitorAlerts()
	go runCleanupLoop()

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
	// 安全增强: Cookie 属性设置。
	// Secure 需按面板地址决定：纯 HTTP 部署设 true 会导致永远无法登录，
	// 配了 HTTPS 反代/地址时则必须加上，避免 Cookie 经明文链路传输。
	secureCookie := false
	globalConfig.RLock()
	secureCookie = strings.HasPrefix(strings.ToLower(globalConfig.ServerURL), "https://")
	globalConfig.RUnlock()
	store.Options(sessions.Options{Path: "/", MaxAge: 3600 * 24, HttpOnly: true, Secure: secureCookie, SameSite: http.SameSiteStrictMode})
	r.Use(sessions.Sessions("mysession", store))

	// 下载校验和：与 /api/download 分发同一份文件，供安装命令做 SHA256 校验。
	// 拉不到哈希时安装命令 fail-closed 中止（见 install.go 的 installCmdTmpl）。
	r.GET("/api/download/sha256", func(c *gin.Context) {
		raw := c.Query("arch")
		var path string
		if raw == "" {
			path = "./monitor"
		} else {
			arch := normalizeArch(raw)
			if arch != "amd64" && arch != "arm64" {
				c.String(400, "不支持的架构\n")
				return
			}
			if p := agentBinaryPath(arch); fileExists(p) {
				path = p
			} else if arch == runtime.GOARCH {
				path = "./monitor"
			} else {
				c.String(404, "未缓存该架构二进制\n")
				return
			}
		}
		sha, err := fileSHA256(path)
		if err != nil {
			c.String(404, "二进制不可用\n")
			return
		}
		c.String(200, sha+"\n")
	})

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

	// Agent 自更新专用下载（需 Token）。
	// 更新指令的 URL 带节点 id（见 buildUpdateCommand）：带 id 时按每节点
	// Token 校验，已迁移节点不能再用全局 Token 拉二进制；不带 id 的老
	// Agent 继续走全局 Token 兼容。
	r.GET("/api/agent/binary", func(c *gin.Context) {
		globalConfig.RLock()
		t := globalConfig.Token
		globalConfig.RUnlock()
		clientToken := c.GetHeader("Authorization")
		if clientToken == "" {
			clientToken = c.Query("token")
		}
		if clientToken == "" {
			c.AbortWithStatus(401)
			return
		}
		if id := c.Query("id"); id != "" {
			if !verifyAgentToken(id, clientToken) {
				c.AbortWithStatus(401)
				return
			}
		} else if !tokenEqual(clientToken, t) {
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

	// 前端静态资源（样式/逻辑已从模板拆分，编译期嵌入二进制）。
	// 二进制更新即资源更新，缓存 1 小时即可保证一致。
	r.GET("/assets/app.js", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=3600")
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", appJS)
	})
	r.GET("/assets/app.css", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=3600")
		c.Data(http.StatusOK, "text/css; charset=utf-8", appCSS)
	})
	// Chart.js 本地内嵌（单文件二进制、内网可用）
	r.GET("/assets/chart.js", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=3600")
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", chartJS)
	})
	// 游客公开页脚本（只读快照渲染，不含任何管理逻辑）
	r.GET("/assets/guest.js", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=3600")
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", guestJS)
	})

	// 访客与管理员看到的是两套完全不同的页面：
	//   - 游客 → guest.html（只读公开页：汇总指标 + 脱敏节点列表）
	//   - 管理员 → index.html（完整控制台）
	r.GET("/", func(c *gin.Context) {
		var cnt int64
		db.Model(&User{}).Count(&cnt)
		if cnt == 0 {
			c.Redirect(302, "/setup")
			return
		}
		if !isAdminSession(c) {
			guestHandler(c)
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
			msg = "失败次数过多，来源 IP 已被临时锁定，请稍后重试"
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
			targets := globalConfig.PingTargets
			globalConfig.RUnlock()
			// 安全增强: 优先从 Header 获取 Token
			clientToken := c.GetHeader("Authorization")
			if clientToken == "" {
				clientToken = c.Query("token")
			} // 兼容旧方式

			// 每节点 Token 校验需要先拿到报文里的 agent_id，所以先解析再鉴权：
			// 已迁移节点只认自己的 Token，全局 Token 不能冒充（见 node_token.go）；
			// 老节点回退全局 Token，升级不掉线。
			var s SystemStatus
			if err := c.ShouldBindJSON(&s); err == nil {
				if !verifyAgentToken(s.AgentID, clientToken) {
					c.AbortWithStatus(401)
					return
				}
				// 先收敛不可信字段，再进入缓存 / 数据库 / 界面
				sanitizeReport(&s)
				s.LastUpdate = time.Now()
				if s.IP == "" {
					s.IP = c.ClientIP()
				}

				var node Node
				db.Clauses(clause.OnConflict{DoNothing: true}).Create(&Node{AgentID: s.AgentID})
				db.First(&node, "agent_id = ?", s.AgentID)

				// 首次上报采纳 Agent 报告的名称：新建/直连注册的节点没有名字，
				// 管理员改过名（DB 有值）则始终以 DB 为准，不会被上报覆盖。
				if node.Name == "" && s.Name != "" {
					db.Model(&node).Update("name", cleanField(s.Name, 64))
					node.Name = cleanField(s.Name, 64)
				}

				if node.Denied {
					c.JSON(200, AgentResponse{Status: "stop"})
					return
				}

				if node.CountryCode == "" {
					go func(aid, ip string) {
						resp, err := http.Get("https://ip-api.com/json/" + ip)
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
					HeartbeatSec: hbSec, PingSec: pingSec, AllowPrivateProbes: allowPrivateProbes()})
			} else {
				// 静默吞掉解析错误会返回 200 空响应，Agent 侧的故障从此无从排查
				c.AbortWithStatus(400)
			}
		})

		api.GET("/stats", func(c *gin.Context) {
			isAdmin := isAdminSession(c)
			// 游客可见节点页关闭时，接口层同样不泄露节点数据。
			// 此前只靠模板/前端隐藏入口，直接 GET /api/stats 仍能拿到全部节点快照。
			if !isAdmin {
				globalConfig.RLock()
				guestNodes := globalConfig.GuestNodes
				globalConfig.RUnlock()
				if !guestNodes {
					c.JSON(200, gin.H{})
					return
				}
			}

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
			// 单节点历史是节点运行画像，只对管理员开放（游客口径见 guest_access.go）
			if !isAdminSession(c) {
				c.JSON(200, []gin.H{})
				return
			}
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
			if !isAdminSession(c) {
				c.JSON(200, gin.H{"ping": []gin.H{}, "cpu": []gin.H{}, "mem": []gin.H{},
					"disk": []gin.H{}, "load": []gin.H{}, "procs": []gin.H{}})
				return
			}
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
			registerSilenceRoutes(auth)
			registerTargetAuthRoutes(auth)
			registerTargetProbeRoutes(auth)
			registerPrivateProbeRoutes(auth)

			auth.POST("/settings/create_node", func(c *gin.Context) {
				name := c.PostForm("name")
				if name == "" {
					c.JSON(400, gin.H{"status": "error"})
					return
				}

				b := make([]byte, 3)
				rand.Read(b)
				id := hex.EncodeToString(b)

				// 每节点独立 Token：只存哈希，安装命令里带的是该节点自己的 Token
				nodeToken := generateNodeToken()
				db.Create(&Node{AgentID: id, Name: name, TokenHash: hashNodeToken(nodeToken)})

				globalConfig.RLock()
				serverURL := globalConfig.ServerURL
				if serverURL == "" {
					scheme := "http"
					if c.Request.TLS != nil {
						scheme = "https"
					}
					serverURL = scheme + "://" + c.Request.Host
				}
				globalConfig.RUnlock()

				// 命令内含 uname -m 探测，目标机器自行选择 amd64 / arm64 二进制
				cmd := installCommand(serverURL, nodeToken, id)

				audit(c, "node_create", id, "新建节点："+name, true)
				c.JSON(200, gin.H{
					"status": "ok",
					"id":     id,
					"cmd":    cmd,
				})
			})

			// 为单个节点签发/轮换 Token：存量老节点迁移到每节点 Token 的入口。
			// 返回该节点的新安装命令（Agent 凭据文件需按新命令重装或手动更新）。
			auth.POST("/settings/node_token", func(c *gin.Context) {
				id := cleanField(c.PostForm("id"), 64)
				if id == "" {
					c.JSON(400, gin.H{"status": "error"})
					return
				}
				var n Node
				if err := db.First(&n, "agent_id = ?", id).Error; err != nil {
					c.JSON(404, gin.H{"status": "error"})
					return
				}
				nodeToken := generateNodeToken()
				db.Model(&Node{}).Where("agent_id = ?", id).Update("token_hash", hashNodeToken(nodeToken))
				globalConfig.RLock()
				serverURL := globalConfig.ServerURL
				globalConfig.RUnlock()
				if serverURL == "" {
					scheme := "http"
					if c.Request.TLS != nil {
						scheme = "https"
					}
					serverURL = scheme + "://" + c.Request.Host
				}
				audit(c, "node_token_rotate", id, "为节点签发/轮换独立 Token："+n.Name, true)
				c.JSON(200, gin.H{"status": "ok", "id": id,
					"cmd": installCommand(serverURL, nodeToken, id)})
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
				// Webhook 指向私网时等于让面板往内网打请求，默认拦截（开关见 private_probe.go）
				if wh != "" && isPrivateURLHost(wh) && !allowPrivateProbes() {
					c.String(400, "Webhook 地址为私网/保留地址，已拦截（如确需使用请开启「允许私网探测」）")
					return
				}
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
				gv := "0"
				if en {
					gv = "1"
				}
				saveConfig("guest_nodes", gv)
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

			// ---------- 分组管理 ----------
			// 分组本质是节点上的文本标签（nodes."group" 列）。重构后由这组
			// 接口统一管理：统计列表 / 重命名 / 删除，避免组名拼写漂移导致
			// 同一分组裂成多个，也让「改名」「解散」不再需要逐节点手改。
			auth.GET("/settings/groups", func(c *gin.Context) {
				var nodes []Node
				db.Where("denied = ?", false).Find(&nodes)
				// 在线判定与面板口径一致：心跳在 30s 内
				cacheMutex.RLock()
				snap := make(map[string]time.Time, len(statusCache))
				for k, v := range statusCache {
					snap[k] = v.LastUpdate
				}
				cacheMutex.RUnlock()
				stats := map[string]*gin.H{}
				order := make([]string, 0, 8)
				for _, n := range nodes {
					if n.Group == "" {
						continue
					}
					h, ok := stats[n.Group]
					if !ok {
						h = &gin.H{"name": n.Group, "count": 0, "online": 0, "custom": false}
						stats[n.Group] = h
						order = append(order, n.Group)
					}
					(*h)["count"] = (*h)["count"].(int) + 1
					if lt, ok := snap[n.AgentID]; ok && time.Since(lt).Seconds() < 30 {
						(*h)["online"] = (*h)["online"].(int) + 1
					}
				}
				// 合并管理员手动创建的自定义分组（可能还没有节点挂进去）
				globalConfig.RLock()
				custom := append([]string(nil), globalConfig.CustomGroups...)
				globalConfig.RUnlock()
				for _, g := range custom {
					if g == "" {
						continue
					}
					if _, ok := stats[g]; !ok {
						stats[g] = &gin.H{"name": g, "count": 0, "online": 0, "custom": true}
						order = append(order, g)
					} else {
						(*stats[g])["custom"] = true
					}
				}
				sort.Strings(order)
				out := make([]gin.H, 0, len(order))
				for _, g := range order {
					out = append(out, *stats[g])
				}
				c.JSON(200, out)
			})
			auth.POST("/settings/groups/create", func(c *gin.Context) {
				name := cleanField(c.PostForm("name"), 32)
				if name == "" {
					c.String(400, "分组名不能为空")
					return
				}
				globalConfig.Lock()
				for _, g := range globalConfig.CustomGroups {
					if g == name {
						globalConfig.Unlock()
						c.String(400, "分组「"+name+"」已存在")
						return
					}
				}
				globalConfig.CustomGroups = append(globalConfig.CustomGroups, name)
				b, _ := json.Marshal(globalConfig.CustomGroups)
				globalConfig.Unlock()
				saveConfig("sys_groups", string(b))
				audit(c, "node_batch", "", "新建分组："+name, true)
				c.JSON(200, gin.H{"ok": true})
			})
			auth.POST("/settings/groups/rename", func(c *gin.Context) {
				oldName := cleanField(c.PostForm("old"), 32)
				newName := cleanField(c.PostForm("new"), 32)
				if oldName == "" || newName == "" {
					c.String(400, "分组名不能为空")
					return
				}
				if oldName == newName {
					c.String(400, "新分组名与原分组名相同")
					return
				}
				n := db.Model(&Node{}).Where("`group` = ?", oldName).Update("group", newName).RowsAffected
				// 自定义分组列表同步更名
				globalConfig.Lock()
				for i, g := range globalConfig.CustomGroups {
					if g == oldName {
						globalConfig.CustomGroups[i] = newName
					}
				}
				b, _ := json.Marshal(globalConfig.CustomGroups)
				globalConfig.Unlock()
				saveConfig("sys_groups", string(b))
				audit(c, "node_batch", "", "分组重命名："+oldName+" → "+newName+"（影响 "+strconv.FormatInt(n, 10)+" 个节点）", true)
				c.JSON(200, gin.H{"count": n})
			})
			auth.POST("/settings/groups/delete", func(c *gin.Context) {
				name := cleanField(c.PostForm("name"), 32)
				if name == "" {
					c.String(400, "分组名不能为空")
					return
				}
				n := db.Model(&Node{}).Where("`group` = ?", name).Update("group", "").RowsAffected
				// 同步移出自定义分组列表
				globalConfig.Lock()
				kept := globalConfig.CustomGroups[:0]
				for _, g := range globalConfig.CustomGroups {
					if g != name {
						kept = append(kept, g)
					}
				}
				globalConfig.CustomGroups = append([]string(nil), kept...)
				b, _ := json.Marshal(globalConfig.CustomGroups)
				globalConfig.Unlock()
				saveConfig("sys_groups", string(b))
				audit(c, "node_batch", "", "删除分组："+name+"（移出 "+strconv.FormatInt(n, 10)+" 个节点）", true)
				c.JSON(200, gin.H{"count": n})
			})

			auth.POST("/settings/theme", func(c *gin.Context) {
				t := c.PostForm("theme")
				// 三态：light / dark / system（跟随操作系统）
				if t == "dark" || t == "light" || t == "system" {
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
				ac := c.PostForm("accent") // 强调色预设 key（空=跟随主题默认）
				r := c.PostForm("radius")  // 卡片圆角 px
				v := c.PostForm("veil")    // 壁纸遮罩浓度 0-1

				saveConfig("bg_type", t)
				saveConfig("bg_custom_url", u)
				saveConfig("bg_blur", b)
				saveConfig("card_opacity", o)
				saveConfig("card_padding", p)
				saveConfig("accent_color", ac)
				saveConfig("card_radius", r)
				saveConfig("wallpaper_veil", v)

				globalConfig.Lock()
				globalConfig.BgType = t
				globalConfig.BgCustomURL = u
				globalConfig.BgBlur, _ = strconv.Atoi(b)
				globalConfig.CardOpacity, _ = strconv.ParseFloat(o, 64)
				globalConfig.CardPadding, _ = strconv.Atoi(p)
				globalConfig.AccentColor = ac
				globalConfig.CardRadius, _ = strconv.Atoi(r)
				globalConfig.WallpaperVeil, _ = strconv.ParseFloat(v, 64)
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
