package main

// ================= 系统健康诊断 =================
//
// 运维面板最常见的用途之一是「出事了先快速排查一遍」。
// 早期版本要管理员分别去系统信息、告警设置、版本更新三个页面各看一遍，
// 这里把它们收敛成一次自检：每项给出 ok / warn / error 和一句可执行的建议。
//
// 设计原则：诊断是旁路，任何单项失败都不能让整个接口 500 ——
// 看不到某项的诊断结果，比整个页面打不开要好得多。

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shirou/gopsutil/v3/disk"
)

type diagItem struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // ok / warn / error
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

func registerDiagnosticRoutes(auth *gin.RouterGroup) {
	auth.GET("/settings/diagnostics", func(c *gin.Context) {
		items := make([]diagItem, 0, 8)
		add := func(name, status, msg, hint string) {
			items = append(items, diagItem{
				Name: name, Status: status, Message: msg, Hint: hint,
			})
		}

		// 1. 数据库完整性
		if db == nil {
			add("数据库", "error", "数据库未连接", "检查面板日志与数据目录权限")
		} else {
			var integrity string
			err := db.Raw("PRAGMA quick_check").Scan(&integrity).Error
			if err != nil || !strings.EqualFold(strings.TrimSpace(integrity), "ok") {
				add("数据库", "error", "完整性检查未通过", "立即用「数据管理 → 下载备份」导出，再考虑修复")
			} else {
				add("数据库", "ok", "完整性检查通过", humanSize(databaseSize())+" · "+databasePath())
			}
		}

		// 2. 磁盘剩余空间：低于 10% 或不足 1GB 即告警
		if du, err := disk.Usage(filepath.Dir(databasePath())); err == nil && du.Total > 0 {
			freePct := 100 * du.Free / du.Total
			switch {
			case du.Free < 1<<30 || freePct < 10:
				add("磁盘空间", "warn",
					fmt.Sprintf("剩余 %s（%d%%）", humanSize(int64(du.Free)), freePct),
					"清理旧监控历史，或扩容数据卷")
			default:
				add("磁盘空间", "ok",
					fmt.Sprintf("剩余 %s（%d%%）", humanSize(int64(du.Free)), freePct),
					"数据目录 "+filepath.Dir(databasePath()))
			}
		} else {
			add("磁盘空间", "warn", "无法读取磁盘用量", "某些容器环境限制 statfs，可忽略")
		}

		// 3. 告警通道
		globalConfig.RLock()
		tgToken, tgChat := globalConfig.TGToken, globalConfig.TGChatID
		webhook := globalConfig.WebhookURL
		enabled := globalConfig.AlertEnabled
		globalConfig.RUnlock()
		if !enabled {
			add("告警引擎", "warn", "总开关已关闭", "到「告警设置」确认是否故意关闭")
		} else if tgToken == "" && webhook == "" {
			add("告警通道", "error", "未配置任何通知通道", "至少配置 Telegram 或 Webhook，否则告警只落库不通知")
		} else {
			ch := 0
			if tgToken != "" && tgChat != "" {
				ch++
			}
			if webhook != "" {
				ch++
			}
			add("告警通道", "ok", fmt.Sprintf("已配置 %d 个通道", ch), "可用「发送测试」验证连通性")
		}

		// 4. 客户端二进制缓存：arm64 未缓存时，arm64 节点安装会 404
		archs := cachedArchList()
		need := len(strings.Split(supportedArch, ","))
		switch {
		case len(archs) == 0:
			add("客户端缓存", "warn", "尚未缓存任何架构（需要 "+supportedArch+"）",
				"面板会在后台自动同步；在此之前安装命令会返回 404")
		case len(archs) < need:
			add("客户端缓存", "warn", "仅缓存 "+strings.Join(archs, " / ")+"（需要 "+supportedArch+"）",
				"缺失架构的节点安装会 404；面板会在后台自动同步")
		default:
			add("客户端缓存", "ok", "已缓存 "+strings.Join(archs, " / "), "安装命令会自动按架构分发")
		}

		// 5. 节点在线状态
		cacheMutex.RLock()
		online, offline := 0, 0
		for _, s := range statusCache {
			if time.Since(s.LastUpdate) <= onlineWindow {
				online++
			} else {
				offline++
			}
		}
		cacheMutex.RUnlock()
		if offline > 0 {
			add("节点在线", "warn", fmt.Sprintf("%d 在线 / %d 离线", online, offline),
				"检查离线节点的 Agent 服务与网络连通性")
		} else if online > 0 {
			add("节点在线", "ok", fmt.Sprintf("%d 台全部在线", online), "最近心跳均在窗口内")
		} else {
			add("节点在线", "warn", "暂无节点上报", "到「接入节点」获取安装命令")
		}

		// 6. 会话安全：密钥强度、HTTPS
		if _, err := os.Stat("/.dockerenv"); err == nil {
			add("运行环境", "ok", "Docker 容器", "升级请改用镜像而非面板自更新")
		} else {
			add("运行环境", "ok", runtime.GOOS+"/"+runtime.GOARCH, "面板自更新可用")
		}

		// 7. 反向代理识别：面板挂在 Nginx/Caddy 后面却没声明可信代理时，
		// 所有请求的来源都是代理地址 —— 登录限流会「一人失败、全员锁定」，
		// 审计日志也失去追溯价值。这里直接给出可执行的提示。
		proxies := trustedProxies()
		remote := c.RemoteIP()
		if len(proxies) == 0 {
			if ip := net.ParseIP(remote); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
				add("反向代理", "warn",
					fmt.Sprintf("未声明可信代理（当前来源 %s）", remote),
					"若前面有 Nginx/Caddy，请设置 TRUSTED_PROXIES=代理地址；否则登录限流与审计会把所有访问算成同一个 IP")
			} else {
				add("反向代理", "ok", "按 TCP 对端识别来源", "直连部署无需配置 TRUSTED_PROXIES")
			}
		} else {
			add("反向代理", "ok", fmt.Sprintf("已信任 %d 个代理地址", len(proxies)),
				"仅这些地址的 X-Forwarded-For 会被采信，其余请求仍按 TCP 对端识别")
		}

		// 8. 数据保留策略：过长会撑爆磁盘
		globalConfig.RLock()
		keepHours := globalConfig.HistoryKeepHours
		globalConfig.RUnlock()
		if keepHours > 720 {
			add("数据保留", "warn", fmt.Sprintf("监控历史保留 %d 小时", keepHours),
				"保留期超过 30 天时建议确认磁盘容量充足")
		} else {
			add("数据保留", "ok", fmt.Sprintf("监控历史保留 %d 小时", keepHours), "策略合理")
		}

		// 9. 配置持久化：写入失败时改动只在内存里生效，重启即回退。
		// 这一项存在的意义就是让「改完当时生效、过几天自己变回去」有据可查。
		if at, key, err := lastConfigWriteError(); err != nil {
			add("配置持久化", "error",
				fmt.Sprintf("最近一次写入失败（%s）：%v", key, err),
				fmt.Sprintf("发生在 %s。改动仅在内存生效，重启后会回退，请检查数据目录权限与磁盘空间",
					at.Format("2006-01-02 15:04:05")))
		} else {
			add("配置持久化", "ok", "配置写入正常", "所有改动已落库，重启不会回退")
		}

		okCount, warnCount, errCount := 0, 0, 0
		for _, it := range items {
			switch it.Status {
			case "ok":
				okCount++
			case "warn":
				warnCount++
			default:
				errCount++
			}
		}
		overall := "ok"
		if errCount > 0 {
			overall = "error"
		} else if warnCount > 0 {
			overall = "warn"
		}

		c.JSON(200, gin.H{
			"overall":    overall,
			"items":      items,
			"ok":         okCount,
			"warn":       warnCount,
			"error":      errCount,
			"checked_at": time.Now().Format("2006-01-02 15:04:05"),
		})
	})
}
