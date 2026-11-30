package main

// ================= 告警静默规则 =================
//
// 维护窗口处理的是「周期性、计划内」的维护；而实际运维里更常见的是
// 「先别报，我看看」——临时排障、已知故障跟进中、变更观察期。
// 这类场景用维护窗口太重（要配周期），逐个静音节点又太碎。
//
// 静默规则是带过期时间的临时开关：按节点/告警类型/目标过滤，
// 到点自动失效，无需人工回来取消。与维护窗口互补。

import (
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type AlertSilence struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	AgentID   string    `json:"agent_id"` // 空 = 全部节点
	Kind      string    `json:"kind"`     // 空 = 全部类型，或 offline/cpu/mem/disk/target
	Target    string    `json:"target"`   // 目标告警的具体地址，空 = 不限
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

var silenceCache struct {
	sync.RWMutex
	items []AlertSilence
	at    time.Time
}

func invalidateSilence() {
	silenceCache.Lock()
	silenceCache.at = time.Time{}
	silenceCache.Unlock()
}

func cachedSilences(now time.Time) []AlertSilence {
	silenceCache.RLock()
	if time.Since(silenceCache.at) < 15*time.Second && silenceCache.items != nil {
		v := silenceCache.items
		silenceCache.RUnlock()
		return v
	}
	silenceCache.RUnlock()

	var items []AlertSilence
	if db != nil {
		db.Where("expires_at > ?", now).Find(&items)
	}
	silenceCache.Lock()
	silenceCache.items = items
	silenceCache.at = time.Now()
	silenceCache.Unlock()
	return items
}

// silenceMatches 纯判定：某条规则是否静默了这次告警
func silenceMatches(s AlertSilence, agentID, kind, target string, now time.Time) bool {
	if !s.ExpiresAt.After(now) {
		return false
	}
	if s.AgentID != "" && s.AgentID != agentID {
		return false
	}
	if s.Kind != "" && s.Kind != kind && s.Kind != "all" {
		return false
	}
	// 规则指定了目标就必须匹配目标；离线/CPU 等非目标告警的 target 为空，
	// 不能被一条「仅静默某个目标」的规则误伤。
	if s.Target != "" && s.Target != target {
		return false
	}
	return true
}

// isSilenced 供告警引擎调用
func isSilenced(agentID, kind, target string, now time.Time) bool {
	for _, s := range cachedSilences(now) {
		if silenceMatches(s, agentID, kind, target, now) {
			return true
		}
	}
	return false
}

func registerSilenceRoutes(auth *gin.RouterGroup) {
	auth.GET("/settings/silences", func(c *gin.Context) {
		now := time.Now()
		var items []AlertSilence
		db.Order("expires_at DESC").Find(&items)
		out := make([]gin.H, 0, len(items))
		for _, s := range items {
			out = append(out, gin.H{
				"id": s.ID, "agent_id": s.AgentID, "kind": s.Kind, "target": s.Target,
				"reason": s.Reason, "created_at": s.CreatedAt, "expires_at": s.ExpiresAt,
				"active": s.ExpiresAt.After(now),
			})
		}
		c.JSON(200, gin.H{"items": out, "count": len(out)})
	})

	auth.POST("/settings/silences", func(c *gin.Context) {
		var req struct {
			AgentID string `json:"agent_id"`
			Kind    string `json:"kind"`
			Target  string `json:"target"`
			Reason  string `json:"reason"`
			Minutes int    `json:"minutes"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "参数格式不正确"})
			return
		}
		if req.Minutes < 1 || req.Minutes > 10080 {
			c.JSON(400, gin.H{"error": "静默时长需在 1 ~ 10080 分钟之间"})
			return
		}
		s := AlertSilence{
			AgentID: cleanField(req.AgentID, 64), Kind: cleanField(req.Kind, 16),
			Target: cleanField(req.Target, 128), Reason: cleanField(req.Reason, 200),
			CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Duration(req.Minutes) * time.Minute),
		}
		if err := db.Create(&s).Error; err != nil {
			c.JSON(500, gin.H{"error": "保存失败"})
			return
		}
		invalidateSilence()
		audit(c, "silence_create", s.AgentID, "静默告警 "+s.Kind+" "+strconv.Itoa(req.Minutes)+" 分钟", true)
		c.JSON(200, gin.H{"id": s.ID})
	})

	auth.POST("/settings/silences/delete", func(c *gin.Context) {
		var req struct {
			ID uint `json:"id"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.ID == 0 {
			c.JSON(400, gin.H{"error": "参数不正确"})
			return
		}
		db.Delete(&AlertSilence{}, req.ID)
		invalidateSilence()
		audit(c, "silence_delete", strconv.FormatUint(uint64(req.ID), 10), "删除静默规则", true)
		c.Status(200)
	})
}
