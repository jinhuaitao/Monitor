package main

// ================= 事件流 / 告警操作 =================
//
// 专业面板需要一个「统一的事件流」：告警、节点上下线、配置变更
// 分散在不同的数据表里，运维排查时不应该来回切页面拼时间线。
// 这里把三类事件合并成一条按时间倒序的流，前端只管渲染。
//
// 同样遵循「旁路」原则：任何一张表查询失败都只跳过该类事件，
// 不让整个接口 500。

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type timelineEvent struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`  // alert / audit / node
	Level     string `json:"level"` // critical / warning / info / success
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	Actor     string `json:"actor"`
	CreatedAt string `json:"created_at"`
	TS        int64  `json:"ts"`
}

func registerEventRoutes(auth *gin.RouterGroup) {
	// 统一事件流：告警 + 审计 + 节点状态变化
	auth.GET("/settings/events", func(c *gin.Context) {
		limit := 100
		if v := c.Query("limit"); v != "" {
			if n, err := parseIntSafe(v); err == nil && n > 0 && n <= 500 {
				limit = n
			}
		}
		events := make([]timelineEvent, 0, limit)

		// 告警事件
		if db != nil {
			var alerts []AlertEvent
			db.Model(&AlertEvent{}).Order("created_at DESC").Limit(limit).Find(&alerts)
			for _, a := range alerts {
				level := a.Level
				if level == "" {
					level = "info"
				}
				title := strings.ReplaceAll(a.Message, "\n", " · ")
				// 按 rune 截断：中文一个字符 3 字节，用 title[:120] 会切出乱码
				if r := []rune(title); len(r) > 120 {
					title = string(r[:120]) + "…"
				}
				events = append(events, timelineEvent{
					ID:        "al-" + itoa64(int64(a.ID)),
					Kind:      "alert",
					Level:     level,
					Title:     title,
					Detail:    a.NodeName + " · " + kindLabelOf(a.Kind),
					Actor:     "告警引擎",
					CreatedAt: a.CreatedAt.Format("2006-01-02 15:04:05"),
					TS:        a.CreatedAt.Unix(),
				})
			}
		}

		// 审计日志（关键操作才进事件流，登录成功之类太吵）
		if db != nil {
			var audits []AuditLog
			db.Model(&AuditLog{}).
				Where("action IN ?", []string{
					"token_change", "update_source", "agent_push", "agent_push_batch",
					"node_create", "node_delete", "node_batch", "password_change",
					"update_server", "agent_sync", "data_cleanup", "db_backup",
				}).
				Order("created_at DESC").Limit(limit).Find(&audits)
			for _, a := range audits {
				level := "info"
				if !a.Success {
					level = "warning"
				}
				if a.Action == "token_change" || a.Action == "update_source" || a.Action == "agent_push" {
					level = "warning"
				}
				events = append(events, timelineEvent{
					ID:        "au-" + itoa64(int64(a.ID)),
					Kind:      "audit",
					Level:     level,
					Title:     actionLabelCN(a.Action),
					Detail:    a.Detail,
					Actor:     a.Username,
					CreatedAt: a.CreatedAt.Format("2006-01-02 15:04:05"),
					TS:        a.CreatedAt.Unix(),
				})
			}
		}

		// 节点状态变化：未接入 / 离线（来自内存快照）
		cacheMutex.RLock()
		now := time.Now()
		for id, s := range statusCache {
			if now.Sub(s.LastUpdate) > onlineWindow {
				events = append(events, timelineEvent{
					ID:        "nd-" + id,
					Kind:      "node",
					Level:     "warning",
					Title:     "节点离线",
					Detail:    s.Name + " · " + id,
					Actor:     "监控系统",
					CreatedAt: s.LastUpdate.Format("2006-01-02 15:04:05"),
					TS:        s.LastUpdate.Unix(),
				})
			}
		}
		cacheMutex.RUnlock()

		// 排序 + 截断
		sortEvents(events)
		if len(events) > limit {
			events = events[:limit]
		}

		c.JSON(200, gin.H{
			"items": events,
			"total": len(events),
		})
	})

	// 批量确认告警：把选中节点/类型的告警状态清掉
	auth.POST("/settings/alerts/ack-bulk", func(c *gin.Context) {
		var req struct {
			IDs  []string `json:"ids"`
			Kind string   `json:"kind"`
			All  bool     `json:"all"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "请求参数不正确"})
			return
		}
		count := 0
		alertStates.Lock()
		if req.All {
			for k := range alertStates.m {
				alertStates.m[k].active = false
				count++
			}
		} else {
			for _, id := range req.IDs {
				id = cleanField(id, 64)
				if id == "" {
					continue
				}
				kinds := []string{req.Kind}
				if req.Kind == "" || req.Kind == "all" {
					kinds = []string{"offline", "cpu", "mem", "disk"}
				}
				for _, kind := range kinds {
					if e := alertStates.m[alertStateKey(id, kind)]; e != nil {
						e.active = false
						count++
					}
				}
			}
		}
		alertStates.Unlock()

		audit(c, "alert_ack", "", "批量确认告警，清除 "+itoa(count)+" 条状态", true)
		c.JSON(200, gin.H{"count": count})
	})
}

func actionLabelCN(action string) string {
	m := map[string]string{
		"token_change": "修改通信 Token", "update_source": "变更更新源",
		"agent_push": "下发客户端更新", "agent_push_batch": "批量下发更新",
		"node_create": "新建节点", "node_delete": "删除节点", "node_batch": "批量操作节点",
		"password_change": "修改登录密码", "update_server": "面板自更新",
		"agent_sync": "同步客户端程序", "data_cleanup": "清理数据", "db_backup": "数据库备份",
	}
	if v, ok := m[action]; ok {
		return v
	}
	return action
}

func sortEvents(events []timelineEvent) {
	// 简单插入排序：事件流最多几百条，无需 sort.Slice 的反射开销
	for i := 1; i < len(events); i++ {
		cur := events[i]
		j := i - 1
		for j >= 0 && events[j].TS < cur.TS {
			events[j+1] = events[j]
			j--
		}
		events[j+1] = cur
	}
}

func parseIntSafe(s string) (int, error) {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errInvalidNumber
		}
		n = n*10 + int(r-'0')
		if n > 1<<30 {
			return 0, errInvalidNumber
		}
	}
	return n, nil
}

type numErr struct{}

func (numErr) Error() string { return "invalid number" }

var errInvalidNumber error = numErr{}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func itoa64(n int64) string { return itoa(int(n)) }
