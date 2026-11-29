package main

// ================= 维护窗口 =================
//
// 计划内的重启、迁移、割接，最怕的是告警刷屏。
// 手动一个个静音节点既易漏又易忘恢复 —— 维护窗口把这件事变成一次性配置：
// 在窗口内自动跳过告警检测，结束后自动恢复，无需人工干预。
//
// 支持三种形态：
//   once   —— 指定起止时间的一次性窗口
//   daily  —— 每天固定时段（如 02:00-04:00）
//   weekly —— 每周指定星期几的固定时段
//
// 时间窗口支持跨午夜（如 23:00-02:00）。
// 窗口列表在内存缓存 30 秒：告警扫描每 5 秒跑一次，不能每次都查库。

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type MaintenanceWindow struct {
	ID        uint       `gorm:"primaryKey" json:"id"`
	Name      string     `json:"name"`
	AgentID   string     `json:"agent_id"` // 空 = 全部节点
	Kind      string     `json:"kind"`     // once / daily / weekly
	StartAt   *time.Time `json:"start_at"`
	EndAt     *time.Time `json:"end_at"`
	Weekdays  string     `json:"weekdays"`   // "0,1,2,3,4,5,6"，0=周日
	TimeStart string     `json:"time_start"` // "02:00"
	TimeEnd   string     `json:"time_end"`   // "04:00"
	Enabled   bool       `json:"enabled"`
	Reason    string     `json:"reason"`
	CreatedAt time.Time  `json:"created_at"`
}

var maintCache struct {
	sync.RWMutex
	windows []MaintenanceWindow
	at      time.Time
}

func invalidateMaintenance() {
	maintCache.Lock()
	maintCache.at = time.Time{}
	maintCache.Unlock()
}

func cachedMaintenance() []MaintenanceWindow {
	maintCache.RLock()
	if time.Since(maintCache.at) < 30*time.Second && maintCache.windows != nil {
		w := maintCache.windows
		maintCache.RUnlock()
		return w
	}
	maintCache.RUnlock()

	var ws []MaintenanceWindow
	if db != nil {
		db.Where("enabled = ?", true).Find(&ws)
	}
	maintCache.Lock()
	maintCache.windows = ws
	maintCache.at = time.Now()
	maintCache.Unlock()
	return ws
}

// windowMatches 纯判定：单个窗口是否覆盖该节点与时刻。
// 抽成纯函数是为了让「当前生效」列表与告警扫描共用同一套逻辑，
// 且不需要为了探测而改写缓存（那会引入 data race）。
func windowMatches(w MaintenanceWindow, agentID string, now time.Time) bool {
	if !w.Enabled {
		return false
	}
	if w.AgentID != "" && w.AgentID != agentID {
		return false
	}
	switch w.Kind {
	case "once":
		return w.StartAt != nil && w.EndAt != nil &&
			!now.Before(*w.StartAt) && now.Before(*w.EndAt)
	case "daily":
		return inDailyRange(now, w.TimeStart, w.TimeEnd)
	case "weekly":
		return strings.Contains(","+w.Weekdays+",", ","+strconv.Itoa(int(now.Weekday()))+",") &&
			inDailyRange(now, w.TimeStart, w.TimeEnd)
	}
	return false
}

// inMaintenance 判断节点当前是否处于任一维护窗口
func inMaintenance(agentID string, now time.Time) bool {
	for _, w := range cachedMaintenance() {
		if windowMatches(w, agentID, now) {
			return true
		}
	}
	return false
}

func inDailyRange(now time.Time, start, end string) bool {
	s, ok1 := parseHHMM(start)
	e, ok2 := parseHHMM(end)
	if !ok1 || !ok2 {
		return false
	}
	cur := now.Hour()*60 + now.Minute()
	if s <= e {
		return cur >= s && cur < e
	}
	// 跨午夜：23:00-02:00
	return cur >= s || cur < e
}

func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func registerMaintenanceRoutes(auth *gin.RouterGroup) {
	auth.GET("/settings/maintenance", func(c *gin.Context) {
		var ws []MaintenanceWindow
		db.Order("created_at DESC").Find(&ws)
		now := time.Now()
		items := make([]gin.H, 0, len(ws))
		for _, w := range ws {
			items = append(items, gin.H{
				"id": w.ID, "name": w.Name, "agent_id": w.AgentID, "kind": w.Kind,
				"start_at": w.StartAt, "end_at": w.EndAt, "weekdays": w.Weekdays,
				"time_start": w.TimeStart, "time_end": w.TimeEnd, "enabled": w.Enabled,
				"reason": w.Reason, "created_at": w.CreatedAt,
				"active": windowMatches(w, "__probe__", now),
			})
		}
		c.JSON(200, gin.H{"items": items, "active_count": countActive(ws, now)})
	})

	auth.POST("/settings/maintenance", func(c *gin.Context) {
		var req MaintenanceWindow
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "参数格式不正确"})
			return
		}
		req.Name = cleanField(req.Name, 64)
		req.Reason = cleanField(req.Reason, 200)
		req.AgentID = cleanField(req.AgentID, 64)
		if req.Name == "" {
			c.JSON(400, gin.H{"error": "请填写窗口名称"})
			return
		}
		if req.Kind != "once" && req.Kind != "daily" && req.Kind != "weekly" {
			c.JSON(400, gin.H{"error": "窗口类型不正确"})
			return
		}
		if req.Kind == "once" && (req.StartAt == nil || req.EndAt == nil || !req.EndAt.After(*req.StartAt)) {
			c.JSON(400, gin.H{"error": "一次性窗口的结束时间必须晚于开始时间"})
			return
		}
		if (req.Kind == "daily" || req.Kind == "weekly") &&
			(!validHHMM(req.TimeStart) || !validHHMM(req.TimeEnd)) {
			c.JSON(400, gin.H{"error": "时段格式应为 HH:MM"})
			return
		}
		if req.Kind == "weekly" && req.Weekdays == "" {
			c.JSON(400, gin.H{"error": "请至少选择一天"})
			return
		}
		req.ID = 0
		req.CreatedAt = time.Now()
		if req.Kind == "daily" || req.Kind == "weekly" {
			req.StartAt, req.EndAt = nil, nil
		}
		if err := db.Create(&req).Error; err != nil {
			c.JSON(500, gin.H{"error": "保存失败"})
			return
		}
		invalidateMaintenance()
		audit(c, "maintenance_create", req.Name, "创建维护窗口："+req.Name, true)
		c.JSON(200, gin.H{"id": req.ID})
	})

	auth.POST("/settings/maintenance/toggle", func(c *gin.Context) {
		var req struct {
			ID      uint `json:"id"`
			Enabled bool `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.ID == 0 {
			c.JSON(400, gin.H{"error": "参数不正确"})
			return
		}
		db.Model(&MaintenanceWindow{}).Where("id = ?", req.ID).Update("enabled", req.Enabled)
		invalidateMaintenance()
		audit(c, "maintenance_toggle", strconv.FormatUint(uint64(req.ID), 10),
			"维护窗口"+(map[bool]string{true: "启用", false: "停用"}[req.Enabled]), true)
		c.Status(200)
	})

	auth.POST("/settings/maintenance/delete", func(c *gin.Context) {
		var req struct {
			ID uint `json:"id"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.ID == 0 {
			c.JSON(400, gin.H{"error": "参数不正确"})
			return
		}
		db.Delete(&MaintenanceWindow{}, req.ID)
		invalidateMaintenance()
		audit(c, "maintenance_delete", strconv.FormatUint(uint64(req.ID), 10), "删除维护窗口", true)
		c.Status(200)
	})
}

func validHHMM(s string) bool {
	_, ok := parseHHMM(s)
	return ok
}

func countActive(ws []MaintenanceWindow, now time.Time) int {
	n := 0
	for _, w := range ws {
		if windowMatches(w, "__probe__", now) {
			n++
		}
	}
	return n
}
