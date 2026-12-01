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
	"log"
	"sort"

	"gorm.io/gorm"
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
	recordPingSampleWith(db, agentID, target, delay)
}

// recordPingSampleWith 允许传入事务句柄：心跳的多条写必须同事务提交，
// 否则进程中途退出会留下「节点已建但历史缺失」等半状态。
func recordPingSampleWith(tx *gorm.DB, agentID, target string, delay int64) {
	// 目标地址最终会进 monitor_histories.target 并参与索引/聚合。
	// 它是 Agent 上报的内容，必须限长：否则一个被篡改的 Agent 可以往库里
	// 塞任意长度的字符串，把索引和导出一起拖垮。
	target = cleanField(target, 128)
	if tx == nil || target == "" || !shouldRecordPing(agentID, target) {
		return
	}
	now := time.Now()
	k := pingKey(agentID, target)
	if delay > 0 {
		if err := tx.Create(&MonitorHistory{AgentID: agentID, Type: "ping", Target: target, Value: float64(delay), CreatedAt: now}).Error; err != nil {
			log.Printf("[ping] 写成功样本失败 %s/%s: %v", agentID, target, err)
		}
		targetConsecutiveFails.Lock()
		delete(targetConsecutiveFails.m, k)
		targetConsecutiveFails.Unlock()
	} else {
		// 失败样本：Value=1。成功不写这条，因此成功率 = ping数/(ping数+ping_fail数)
		if err := tx.Create(&MonitorHistory{AgentID: agentID, Type: "ping_fail", Target: target, Value: 1, CreatedAt: now}).Error; err != nil {
			log.Printf("[ping] 写失败样本失败 %s/%s: %v", agentID, target, err)
		}
		targetConsecutiveFails.Lock()
		targetConsecutiveFails.m[k]++
		needPrune := len(targetConsecutiveFails.m) > 20000
		targetConsecutiveFails.Unlock()
		if needPrune {
			pruneConsecutiveFails()
		}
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

// pruneConsecutiveFails 给连续失败计数表兜底。
//
// 这张表按 (节点, 目标) 建键，正常删除节点时会清掉；但如果节点是直接改库
// 或长期失联，键会一直留着。超过上限时按「最近 15 分钟没有真实探测」回收，
// 计数本身就是内存态，丢掉最多让一次告警晚一个探测周期。
func pruneConsecutiveFails() {
	targetConsecutiveFails.Lock()
	size := len(targetConsecutiveFails.m)
	targetConsecutiveFails.Unlock()
	if size <= 20000 {
		return
	}

	recent := make(map[string]bool, 1024)
	now := time.Now()
	pingSampleAt.Lock()
	for k, t := range pingSampleAt.m {
		if now.Sub(t) < 15*time.Minute {
			recent[k] = true
		}
	}
	pingSampleAt.Unlock()

	targetConsecutiveFails.Lock()
	for k := range targetConsecutiveFails.m {
		if !recent[k] {
			delete(targetConsecutiveFails.m, k)
		}
	}
	targetConsecutiveFails.Unlock()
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

		out := make([]TargetHealth, 0, len(targets))

		// 24h 成功率：一次分组查询取回全部目标。
		// 早期对每个目标各发两条 COUNT，目标一多就是 2N 次全表扫描。
		since := time.Now().Add(-24 * time.Hour)
		type cntRow struct {
			Target string
			Type   string
			Count  int64
		}
		var cntRows []cntRow
		db.Model(&MonitorHistory{}).
			Select("target, type, count(*) as count").
			Where("type IN ? AND created_at >= ?", []string{"ping", "ping_fail"}, since).
			Group("target, type").Scan(&cntRows)
		type sampleStat struct{ ok, fail int64 }
		stats := make(map[string]*sampleStat, len(cntRows))
		for _, r := range cntRows {
			s := stats[r.Target]
			if s == nil {
				s = &sampleStat{}
				stats[r.Target] = s
			}
			if r.Type == "ping" {
				s.ok += r.Count
			} else {
				s.fail += r.Count
			}
		}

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
			// 24h 成功率来自上面那次分组查询
			if s := stats[t.Target]; s != nil {
				h.Samples = int(s.ok + s.fail)
				if h.Samples > 0 {
					h.SuccessRate = round1(float64(s.ok) * 100 / float64(h.Samples))
				}
			}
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
