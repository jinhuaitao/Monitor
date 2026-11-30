package main

// ================= 监控目标可用性子系统 =================
//
// 早期实现对 ping 失败「视而不见」：Agent 只在成功时写库，失败时什么都不记。
// 结果就是面板上看不到丢包，只能靠节点离线间接猜 —— 而节点在线、目标不可达
// 恰恰是最常见的故障形态（DNS 挂了、网关断了、专线单通）。
//
// 这里做三件事：
//   ① Agent 上报失败样本（delay = -1），服务端分别记 ping / ping_fail
//   ② 心跳每 5 秒一次但 ping 每 20 秒一次，必须去重，否则历史膨胀 4 倍
//   ③ 聚合出每个目标的「在线节点数 / 成功率 / 平均与 P95 延迟」供面板展示

import (
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// ping 采样去重：记录每个 (节点, 目标) 上次写库的时间。
// 20 秒的 ping 间隔 vs 5 秒的心跳，15 秒窗口能挡住重复上报，
// 又不会把下一次真实探测当成重复。
var pingSampleAt = struct {
	sync.Mutex
	m map[string]time.Time
}{m: make(map[string]time.Time)}

func pingKey(agentID, target string) string { return agentID + "|" + target }

// targetConsecutiveFails 每个 (节点, 目标) 的连续失败次数。
// 只在去重后的真实探测时更新 —— 5 秒一次的心跳重复上报不会让计数虚高。
var targetConsecutiveFails = struct {
	sync.RWMutex
	m map[string]int
}{m: make(map[string]int)}

func consecutiveFails(agentID, target string) int {
	targetConsecutiveFails.RLock()
	defer targetConsecutiveFails.RUnlock()
	return targetConsecutiveFails.m[pingKey(agentID, target)]
}

func shouldRecordPing(agentID, target string) bool {
	k := pingKey(agentID, target)
	pingSampleAt.Lock()
	defer pingSampleAt.Unlock()
	now := time.Now()
	if last, ok := pingSampleAt.m[k]; ok && now.Sub(last) < 15*time.Second {
		return false
	}
	pingSampleAt.m[k] = now
	if len(pingSampleAt.m) > 20000 { // 防止节点反复增删导致 map 无限增长
		for key, t := range pingSampleAt.m {
			if now.Sub(t) > time.Hour {
				delete(pingSampleAt.m, key)
			}
		}
	}
	return true
}

// recordPingSample 由 /api/report 调用。delay > 0 成功，< 0 失败。
func recordPingSample(agentID, target string, delay int64) {
	if db == nil || target == "" || !shouldRecordPing(agentID, target) {
		return
	}
	now := time.Now()
	k := pingKey(agentID, target)
	if delay > 0 {
		db.Create(&MonitorHistory{AgentID: agentID, Type: "ping", Target: target, Value: float64(delay), CreatedAt: now})
		targetConsecutiveFails.Lock()
		delete(targetConsecutiveFails.m, k)
		targetConsecutiveFails.Unlock()
	} else {
		// 失败样本：Value=1。成功不写这条，因此成功率 = ping数/(ping数+ping_fail数)
		db.Create(&MonitorHistory{AgentID: agentID, Type: "ping_fail", Target: target, Value: 1, CreatedAt: now})
		targetConsecutiveFails.Lock()
		targetConsecutiveFails.m[k]++
		targetConsecutiveFails.Unlock()
	}
}

func clearNodePingState(agentID string) {
	targetConsecutiveFails.Lock()
	for k := range targetConsecutiveFails.m {
		if strings.HasPrefix(k, agentID+"|") {
			delete(targetConsecutiveFails.m, k)
		}
	}
	targetConsecutiveFails.Unlock()
	pingSampleAt.Lock()
	for k := range pingSampleAt.m {
		if strings.HasPrefix(k, agentID+"|") {
			delete(pingSampleAt.m, k)
		}
	}
	pingSampleAt.Unlock()
}

// TargetHealth 单个目标的健康汇总
type TargetHealth struct {
	Target      string             `json:"target"`
	Alias       string             `json:"alias"`
	Type        string             `json:"type"`
	Group       string             `json:"group"`
	Enabled     bool               `json:"enabled"`
	Timeout     int                `json:"timeout"`
	NodesUp     int                `json:"nodes_up"`
	NodesDown   int                `json:"nodes_down"`
	NoData      int                `json:"no_data"`
	AvgDelay    float64            `json:"avg_delay"`
	P95Delay    float64            `json:"p95_delay"`
	SuccessRate float64            `json:"success_rate"`
	Samples     int                `json:"samples"`
	Trend       []targetTrendPoint `json:"trend"`
}

type targetTrendPoint struct {
	Time string  `json:"time"`
	TS   int64   `json:"ts"`
	Avg  float64 `json:"avg"`
	P95  float64 `json:"p95"`
	Rate float64 `json:"rate"`
}

func registerTargetRoutes(api *gin.RouterGroup) {
	// 公开：每个目标的实时健康（首页/目标页都要用）
	api.GET("/targets/health", func(c *gin.Context) {
		// 目标清单与逐节点成败属于节点数据，走聚合档口径（见 guest_access.go）
		if !canViewNodeData(c) {
			c.JSON(200, gin.H{"items": []TargetHealth{}, "count": 0})
			return
		}
		globalConfig.RLock()
		targets := make([]PingTargetConfig, len(globalConfig.PingTargets))
		copy(targets, globalConfig.PingTargets)
		globalConfig.RUnlock()

		// 缓存快照：实时延迟来自 Agent 最近一次上报
		cacheMutex.RLock()
		snapshot := make([]SystemStatus, 0, len(statusCache))
		for _, s := range statusCache {
			snapshot = append(snapshot, s)
		}
		cacheMutex.RUnlock()

		// 近 60 分钟趋势（按分钟分桶）：TargetHealth.Trend 字段此前定义了却
		// 从未被填充，前端无数据源。这里一次查全部目标再分组，避免逐目标查库。
		trends := make(map[string][]targetTrendPoint)
		if db != nil {
			var rows []MonitorHistory
			db.Where("(type = ? OR type = ?) AND created_at >= ?", "ping", "ping_fail", time.Now().Add(-60*time.Minute)).
				Order("created_at ASC").Limit(50000).Find(&rows)
			type tacc struct {
				ok, fail int
				delays   []float64
			}
			buckets := make(map[string]map[int64]*tacc)
			for _, r := range rows {
				b := r.CreatedAt.Unix() / 60 * 60
				m := buckets[r.Target]
				if m == nil {
					m = make(map[int64]*tacc)
					buckets[r.Target] = m
				}
				a := m[b]
				if a == nil {
					a = &tacc{}
					m[b] = a
				}
				if r.Type == "ping" {
					a.ok++
					a.delays = append(a.delays, r.Value)
				} else {
					a.fail++
				}
			}
			for tgt, m := range buckets {
				keys := make([]int64, 0, len(m))
				for k := range m {
					keys = append(keys, k)
				}
				sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
				pts := make([]targetTrendPoint, 0, len(keys))
				for _, k := range keys {
					a := m[k]
					p := targetTrendPoint{TS: k, Time: time.Unix(k, 0).Format("15:04"),
						Rate: float64(a.ok) * 100 / float64(a.ok+a.fail)}
					if len(a.delays) > 0 {
						sort.Float64s(a.delays)
						sum := 0.0
						for _, d := range a.delays {
							sum += d
						}
						p.Avg = round1(sum / float64(len(a.delays)))
						p.P95 = round1(percentile(a.delays, 95))
					}
					pts = append(pts, p)
				}
				trends[tgt] = pts
			}
		}

		out := make([]TargetHealth, 0, len(targets))
		for _, t := range targets {
			t = normalizePingTarget(t)
			h := TargetHealth{
				Target: t.Target, Alias: t.Alias, Type: t.Type,
				Group: t.Group, Enabled: t.Enabled, Timeout: t.Timeout,
			}
			var delays []float64
			for _, s := range snapshot {
				v, ok := s.PingResults[t.Target]
				if !ok {
					h.NoData++
					continue
				}
				if v > 0 {
					h.NodesUp++
					delays = append(delays, float64(v))
				} else {
					h.NodesDown++
				}
			}
			if len(delays) > 0 {
				sort.Float64s(delays)
				sum := 0.0
				for _, d := range delays {
					sum += d
				}
				h.AvgDelay = round1(sum / float64(len(delays)))
				h.P95Delay = round1(percentile(delays, 95))
			}
			// 24h 成功率来自历史
			since := time.Now().Add(-24 * time.Hour)
			var okCount, failCount int64
			db.Model(&MonitorHistory{}).Where("type = ? AND target = ? AND created_at >= ?", "ping", t.Target, since).Count(&okCount)
			db.Model(&MonitorHistory{}).Where("type = ? AND target = ? AND created_at >= ?", "ping_fail", t.Target, since).Count(&failCount)
			h.Samples = int(okCount + failCount)
			if h.Samples > 0 {
				h.SuccessRate = round1(float64(okCount) * 100 / float64(h.Samples))
			}
			h.Trend = trends[t.Target]
			out = append(out, h)
		}
		c.JSON(200, gin.H{"items": out, "count": len(out)})
	})

}

// registerTargetProbeRoutes 连通性测试（需管理员）
func registerTargetProbeRoutes(auth *gin.RouterGroup) {
	auth.POST("/settings/targets/test", func(c *gin.Context) {
		var req PingTargetConfig
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "参数格式不正确"})
			return
		}
		req = normalizePingTarget(req)
		if req.Target == "" {
			c.JSON(400, gin.H{"error": "请填写目标地址"})
			return
		}
		// 面板端探测上限放宽到 10 秒，避免慢目标误判
		if req.Timeout <= 0 || req.Timeout > 10 {
			req.Timeout = 3
		}
		ms, detail := probeTarget(req)
		ok := ms > 0
		c.JSON(200, gin.H{
			"ok": ok, "delay_ms": ms, "detail": detail,
			"target": req.Target, "type": req.Type,
		})
	})
}

// registerPrivateProbeRoutes 私网探测开关（管理员）：打开后私网/保留
// 地址的探测目标与 Webhook 放行，经心跳下发 Agent（见 private_probe.go）。
func registerPrivateProbeRoutes(auth *gin.RouterGroup) {
	auth.GET("/settings/allow_private_probes", func(c *gin.Context) {
		c.JSON(200, gin.H{"enabled": allowPrivateProbes()})
	})
	auth.POST("/settings/allow_private_probes", func(c *gin.Context) {
		en := c.PostForm("enabled") == "1"
		v := "0"
		if en {
			v = "1"
		}
		saveConfig("allow_private_probes", v)
		globalConfig.Lock()
		globalConfig.AllowPrivateProbes = en
		globalConfig.Unlock()
		audit(c, "allow_private_probes", "", "允许私网探测开关："+v, true)
		c.Status(200)
	})
}

// registerTargetAuthRoutes 注册需要管理员身份的目标历史接口
func registerTargetAuthRoutes(auth *gin.RouterGroup) {
	auth.GET("/settings/targets/history", func(c *gin.Context) {
		// 与 /api/history/ping 同级别，但不暴露额外信息
		target := cleanField(c.Query("target"), 128)
		if target == "" {
			c.JSON(400, gin.H{"error": "缺少 target"})
			return
		}
		hours := 24
		if v := c.Query("hours"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 720 {
				hours = n
			}
		}
		since := time.Now().Add(-time.Duration(hours) * time.Hour)
		var rows []MonitorHistory
		db.Where("target = ? AND (type = ? OR type = ?) AND created_at >= ?",
			target, "ping", "ping_fail", since).Limit(200000).Find(&rows)

		type acc struct {
			delays   []float64
			ok, fail int
		}
		buckets := make(map[int64]*acc)
		for _, r := range rows {
			b := r.CreatedAt.Unix() / 60 * 60
			a := buckets[b]
			if a == nil {
				a = &acc{}
				buckets[b] = a
			}
			if r.Type == "ping" {
				a.delays = append(a.delays, r.Value)
				a.ok++
			} else {
				a.fail++
			}
		}
		keys := make([]int64, 0, len(buckets))
		for k := range buckets {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		out := make([]targetTrendPoint, 0, len(keys))
		for _, k := range keys {
			a := buckets[k]
			p := targetTrendPoint{TS: k, Time: time.Unix(k, 0).Format("15:04"),
				Rate: float64(a.ok) * 100 / float64(a.ok+a.fail)}
			if len(a.delays) > 0 {
				sort.Float64s(a.delays)
				sum := 0.0
				for _, d := range a.delays {
					sum += d
				}
				p.Avg = round1(sum / float64(len(a.delays)))
				p.P95 = round1(percentile(a.delays, 95))
			}
			out = append(out, p)
		}
		c.JSON(200, gin.H{"target": target, "items": out, "hours": hours})
	})
}

// percentile 计算分位数（输入需已排序）
func percentile(sorted []float64, pct float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	idx := (float64(len(sorted)) - 1) * pct / 100
	lo := int(idx)
	hi := lo + 1
	if hi >= len(sorted) {
		return sorted[len(sorted)-1]
	}
	frac := idx - float64(lo)
	return sorted[lo] + (sorted[hi]-sorted[lo])*frac
}
