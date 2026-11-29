package main

// 通知投递日志。
//
// 早期版本 Telegram 与 Webhook 的推送结果被直接丢弃 —— 管理员无法排查
// "告警没收到"的问题。本文件让所有通道的每次投递都落库留痕：
//   - NotificationLog：每条通知的通道 / 目标 / 状态 / 失败原因
//   - 日志自动瘦身，只保留最近 500 条，避免长期运行撑大数据库
//   （邮件通道已按需求移除，若将来恢复可参照 alert.go 的通道接入模式）

import (
	"time"

	"github.com/gin-gonic/gin"
)

// NotificationLog 通知投递日志：每条告警通知的发送结果。
type NotificationLog struct {
	ID        uint      `gorm:"primaryKey"`
	Channel   string    // telegram / webhook
	Target    string    // Chat ID / Webhook 主机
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

// registerNotifyRoutes 通知子系统路由（/api/settings/notify/*）。
func registerNotifyRoutes(auth *gin.RouterGroup) {
	g := auth.Group("/settings/notify")
	{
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
