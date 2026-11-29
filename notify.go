package main

// 通知子系统（SMTP 邮件 + 投递日志）。
//
// 早期版本只有 Telegram 与 Webhook 两个通道，且推送结果被直接丢弃 ——
// 管理员既不知道邮件发没发出去，也无法排查"告警没收到"的问题。
// 本文件补齐第三条通道（SMTP 邮件），并让所有通道的每次投递都落库留痕：
//   - NotificationLog：每条通知的通道 / 目标 / 状态 / 失败原因
//   - 失败自动重试 2 次（指数退避 2s → 4s），只有最终结果才写日志
//   - 日志自动瘦身，只保留最近 500 条，避免长期运行撑大数据库

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net/smtp"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// NotificationLog 通知投递日志：每条告警通知的发送结果。
type NotificationLog struct {
	ID        uint      `gorm:"primaryKey"`
	Channel   string    // telegram / webhook / mail
	Target    string    // Chat ID / Webhook 主机 / 收件人邮箱
	Message   string    `gorm:"type:text"` // 通知内容（告警消息全文）
	Status    string    // success / fail
	Detail    string    `gorm:"type:text"` // 失败原因（成功时为空）
	CreatedAt time.Time `gorm:"index"`
}

// notifyLog 写一条投递日志，并做容量控制（最多保留 500 条）。
// db 为 nil（如单测环境）时静默跳过，不影响调用方。
func notifyLog(channel, target, msg, status, detail string) {
	if db == nil {
		return
	}
	db.Create(&NotificationLog{
		Channel: channel, Target: target, Message: msg,
		Status: status, Detail: detail, CreatedAt: time.Now(),
	})
	var cnt int64
	db.Model(&NotificationLog{}).Count(&cnt)
	if cnt > 500 {
		// 子查询删除超出限额的旧行：一条 SQL 完成，避免先查后删的竞态
		db.Exec(`DELETE FROM notification_logs WHERE id NOT IN (
			SELECT id FROM notification_logs ORDER BY created_at DESC LIMIT 500)`)
	}
}

// smtpConfig 当前 SMTP 配置快照。邮件通知生效需要三项齐备：
// 服务器地址、收件人、以及开关打开（授权码可选 —— 匿名中继场景）。
func smtpConfig() (host string, port int, user, pass, from, to string, enabled bool) {
	globalConfig.RLock()
	defer globalConfig.RUnlock()
	return globalConfig.SMTPHost, globalConfig.SMTPPort, globalConfig.SMTPUser,
		globalConfig.SMTPPass, globalConfig.SMTPFrom, globalConfig.SMTPTo,
		globalConfig.MailEnabled
}

// buildMailMessage 组装 UTF-8 MIME 邮件正文。
// 标题与正文都走 base64 编码（RFC 2047 / RFC 2045），
// 避免"告警内容含中文/换行被截断"这类经典乱码问题。
func buildMailMessage(from, to, subject, body string) []byte {
	hdr := "From: " + from + "\r\n" +
		"To: " + to + "\r\n" +
		"Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(subject)) + "?=\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n"
	// 每行 76 字符是 MIME 规范要求，超长行会被部分服务器拒收
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	var lines []string
	for i := 0; i < len(enc); i += 76 {
		end := i + 76
		if end > len(enc) {
			end = len(enc)
		}
		lines = append(lines, enc[i:end])
	}
	if len(lines) == 0 {
		lines = append(lines, "")
	}
	return []byte(hdr + joinLines(lines))
}

func joinLines(lines []string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\r\n"
		}
		out += l
	}
	return out
}

// sendMailOnce 发送一封邮件（不重试）。
// 端口 465 走隐式 TLS（SSL 直连），其余端口走 smtp.SendMail（自动 STARTTLS）。
func sendMailOnce(to, subject, body string) error {
	host, port, user, pass, from, _, enabled := smtpConfig()
	if host == "" || to == "" {
		return fmt.Errorf("SMTP 未配置完整（host=%q to=%q）", host, to)
	}
	_ = enabled // 调用方已判断开关
	if from == "" {
		from = user
		if from == "" {
			from = "monitor@" + host
		}
	}
	addr := host + ":" + strconv.Itoa(port)
	msg := buildMailMessage(from, to, subject, body)

	if port == 465 {
		// 隐式 TLS：连接建立时即握手，握手后才能说 EHLO
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: host})
		if err != nil {
			return fmt.Errorf("TLS 连接失败: %w", err)
		}
		defer conn.Close()
		cli, err := smtp.NewClient(conn, host)
		if err != nil {
			return fmt.Errorf("SMTP 会话失败: %w", err)
		}
		defer cli.Close()
		if user != "" {
			if err = cli.Auth(smtp.PlainAuth("", user, pass, host)); err != nil {
				return fmt.Errorf("SMTP 认证失败: %w", err)
			}
		}
		if err = cli.Mail(from); err != nil {
			return fmt.Errorf("MAIL FROM 被拒: %w", err)
		}
		if err = cli.Rcpt(to); err != nil {
			return fmt.Errorf("RCPT TO 被拒: %w", err)
		}
		w, err := cli.Data()
		if err != nil {
			return fmt.Errorf("DATA 指令失败: %w", err)
		}
		if _, err = w.Write(msg); err != nil {
			return fmt.Errorf("写入邮件内容失败: %w", err)
		}
		if err = w.Close(); err != nil {
			return fmt.Errorf("结束 DATA 失败: %w", err)
		}
		return cli.Quit()
	}

	// 587/25：smtp.SendMail 内部会尝试 STARTTLS，主流服务商（Gmail/QQ/163）均要求加密
	var auth smtp.Auth
	if user != "" {
		auth = smtp.PlainAuth("", user, pass, host)
	}
	return smtp.SendMail(addr, auth, from, []string{to}, msg)
}

// sendMailWithRetry 带重试的邮件发送：最多尝试 3 次（首发 + 2 次重试），
// 退避间隔 2s / 4s。返回最后一次的错误；成功返回 nil。
// 调用方负责放进 goroutine —— 阻塞最坏 6 秒，不能拖住 HTTP 请求。
func sendMailWithRetry(to, subject, body string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<(attempt-1)) * 4 * time.Second / 2) // 2s, 4s
		}
		if err = sendMailOnce(to, subject, body); err == nil {
			return nil
		}
	}
	return err
}

// sendMailAsync 异步发邮件并落一条投递日志（成功/失败都记）。
func sendMailAsync(to, subject, body string) {
	go func(t, s, b string) {
		if err := sendMailWithRetry(t, s, b); err != nil {
			notifyLog("mail", t, b, "fail", err.Error())
		} else {
			notifyLog("mail", t, b, "success", "")
		}
	}(to, subject, body)
}

// mailChannelReady 邮件通道是否可用（sendAlert 用）。
func mailChannelReady() bool {
	host, _, _, _, _, to, enabled := smtpConfig()
	return enabled && host != "" && to != ""
}

// registerNotifyRoutes 通知子系统路由（/api/settings/notify/*）。
func registerNotifyRoutes(auth *gin.RouterGroup) {
	g := auth.Group("/settings/notify")
	{
		// 配置读取：授权码永不回传，只告知前端"是否已设置"
		g.GET("/config", func(c *gin.Context) {
			globalConfig.RLock()
			cfg := gin.H{
				"host": globalConfig.SMTPHost, "port": globalConfig.SMTPPort,
				"user": globalConfig.SMTPUser, "has_pass": globalConfig.SMTPPass != "",
				"from": globalConfig.SMTPFrom, "to": globalConfig.SMTPTo,
				"enabled": globalConfig.MailEnabled,
			}
			globalConfig.RUnlock()
			c.JSON(200, cfg)
		})
		// 配置保存：授权码留空表示不修改（避免每次保存都要重填）
		g.POST("/config", func(c *gin.Context) {
			host := cleanField(c.PostForm("host"), 128)
			port, _ := strconv.Atoi(c.PostForm("port"))
			if port <= 0 || port > 65535 {
				port = 465
			}
			user := cleanField(c.PostForm("user"), 128)
			pass := c.PostForm("pass")
			from := cleanField(c.PostForm("from"), 128)
			to := cleanField(c.PostForm("to"), 128)
			enabled := c.PostForm("enabled") == "1"

			saveConfig("smtp_host", host)
			saveConfig("smtp_port", strconv.Itoa(port))
			saveConfig("smtp_user", user)
			saveConfig("smtp_from", from)
			saveConfig("smtp_to", to)
			if pass != "" {
				saveConfig("smtp_pass", pass)
				globalConfig.Lock()
				globalConfig.SMTPPass = pass
				globalConfig.Unlock()
			}
			if enabled != globalConfig.MailEnabled {
				saveConfig("mail_enabled", boolStr(enabled))
			} else {
				// 开关没变也要确保库里落了键（首次保存场景）
				saveConfig("mail_enabled", boolStr(enabled))
			}
			globalConfig.Lock()
			globalConfig.SMTPHost, globalConfig.SMTPPort = host, port
			globalConfig.SMTPUser, globalConfig.SMTPFrom, globalConfig.SMTPTo = user, from, to
			globalConfig.MailEnabled = enabled
			globalConfig.Unlock()
			audit(c, "notify_config", "", "更新邮件通知配置（SMTP："+host+"）", true)
			c.Status(200)
		})
		// 测试邮件：同步等待结果，把错误直接告诉管理员
		g.POST("/test", func(c *gin.Context) {
			_, _, _, _, _, to, _ := smtpConfig()
			if to == "" {
				// 没保存过配置时，允许用表单里临时填的收件人试发
				to = cleanField(c.PostForm("to"), 128)
			}
			if to == "" {
				c.String(400, "请先填写并保存收件人邮箱")
				return
			}
			if err := sendMailOnce(to, "Hub Monitor 测试邮件", "🔔 这是一条测试邮件。\n\n如果您收到了它，说明 SMTP 通知通道配置正确。\n\nHub Monitor"); err != nil {
				audit(c, "notify_test", "", "测试邮件发送失败："+err.Error(), false)
				c.String(500, err.Error())
				return
			}
			audit(c, "notify_test", "", "发送测试邮件至 "+to, true)
			c.Status(200)
		})
		// 投递日志：最近 100 条，新的在前
		g.GET("/history", func(c *gin.Context) {
			var logs []NotificationLog
			if db != nil {
				db.Order("created_at DESC").Limit(100).Find(&logs)
			}
			c.JSON(200, logs)
		})
		g.POST("/history/clear", func(c *gin.Context) {
			if db != nil {
				db.Exec("DELETE FROM notification_logs")
			}
			audit(c, "notify_history_clear", "", "清空通知投递日志", true)
			c.Status(200)
		})
	}
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
