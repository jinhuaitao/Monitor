package main

// ================= 历史聚合 / SLA 统计 =================
//
// 早期版本的趋势图是浏览器端内存采样：刷新页面数据全丢，
// 也回答不了「昨天的 CPU 峰值是多少」这种最基本的问题。
//
// 这里把采样落到数据库，并提供两类查询：
//   ① 全局历史聚合：跨节点按分钟分桶求均值，供总览趋势图使用
//   ② SLA 可用率：基于逐分钟的在线状态采样，计算 24h / 7d / 30d 可用率
//
// 采样粒度刻意定为 1 分钟：既足够画趋势，又不会让 monitor_histories 无限膨胀。

import (
	"sort"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// NodeStatusSample 节点在线状态采样（每分钟一条）。
// 与 MonitorHistory 分开存：在线状态是布尔值，混进 value 浮点列语义不清。
type NodeStatusSample struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	AgentID   string    `gorm:"index" json:"agent_id"`
	Online    bool      `json:"online"`
	CreatedAt time.Time `gorm:"index" json:"created_at"`
}

// historyBucket 一个时间桶内的聚合值
type historyBucket struct {
	Time   string  `json:"time"`
	TS     int64   `json:"ts"`
	CPU    float64 `json:"cpu"`
	Mem    float64 `json:"mem"`
	Disk   float64 `json:"disk"`
	NetIn  float64 `json:"net_in"`
	NetOut float64 `json:"net_out"`
	Ping   float64 `json:"ping"`
}

type bucketAcc struct {
	cpu, mem, disk, netIn, netOut, ping float64
	nCPU, nMem, nDisk, nNet, nPing      int
}

func registerAnalyticsRoutes(api *gin.RouterGroup) {
	// 全局历史聚合：跨节点按分钟求均值
	api.GET("/history/overview", func(c *gin.Context) {
		minutes := 60
		if v := c.Query("minutes"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 5 && n <= 10080 {
				minutes = n
			}
		}
		since := time.Now().Add(-time.Duration(minutes) * time.Minute)
		var rows []MonitorHistory
		db.Where("created_at >= ?", since).Limit(200000).Find(&rows)

		acc := make(map[int64]*bucketAcc)
		for _, r := range rows {
			b := r.CreatedAt.Unix() / 60 * 60
			a := acc[b]
			if a == nil {
				a = &bucketAcc{}
				acc[b] = a
			}
			switch r.Type {
			case "cpu":
				a.cpu += r.Value
				a.nCPU++
			case "mem":
				a.mem += r.Value
				a.nMem++
			case "disk":
				a.disk += r.Value
				a.nDisk++
			case "net_in":
				a.netIn += r.Value
				a.nNet++
			case "net_out":
				a.netOut += r.Value
				a.nNet++
			case "ping":
				a.ping += r.Value
				a.nPing++
			}
		}
		keys := make([]int64, 0, len(acc))
		for k := range acc {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		out := make([]historyBucket, 0, len(keys))
		for _, k := range keys {
			a := acc[k]
			b := historyBucket{TS: k, Time: time.Unix(k, 0).Format("15:04")}
			if a.nCPU > 0 {
				b.CPU = round1(a.cpu / float64(a.nCPU))
			}
			if a.nMem > 0 {
				b.Mem = round1(a.mem / float64(a.nMem))
			}
			if a.nDisk > 0 {
				b.Disk = round1(a.disk / float64(a.nDisk))
			}
			if a.nNet > 0 {
				b.NetIn = a.netIn / float64(a.nNet)
				b.NetOut = a.netOut / float64(a.nNet)
			}
			if a.nPing > 0 {
				b.Ping = round1(a.ping / float64(a.nPing))
			}
			out = append(out, b)
		}
		c.JSON(200, gin.H{"items": out, "count": len(out), "minutes": minutes})
	})

	// SLA 可用率：在线时长 / 总采样时长（逐节点明细，管理员专属，见 guest_access.go）
	api.GET("/sla", func(c *gin.Context) {
		if !isAdminSession(c) {
			c.JSON(200, gin.H{})
			return
		}
		res := gin.H{}
		var ids []string
		db.Model(&Node{}).Where("denied = ?", false).Pluck("agent_id", &ids)
		for _, h := range []int{24, 168, 720} {
			key := "h" + strconv.Itoa(h)
			items := make([]gin.H, 0, len(ids))
			var totalOnline, totalSamples int64
			for _, id := range ids {
				pct, samples := slaOf(id, h)
				items = append(items, gin.H{"agent_id": id, "name": nodeNameOf(id), "sla": pct, "samples": samples})
				totalOnline += int64(float64(samples) * pct / 100)
				totalSamples += int64(samples)
			}
			overall := 0.0
			if totalSamples > 0 {
				overall = float64(totalOnline) * 100 / float64(totalSamples)
			}
			res[key] = gin.H{"overall": round1(overall), "nodes": items}
		}
		c.JSON(200, res)
	})

	// SLA 在线状态方格图：把最近 hours 小时切成 90 桶，
	// 每桶统计在线采样占比——全部在线=up（绿），有离线=down（红），无采样=nodata（灰）。
	// 供前端点击节点行后展开展示，像 UptimeRobot 的 uptime 条。
	api.GET("/sla/uptime", func(c *gin.Context) {
		if !isAdminSession(c) {
			c.JSON(200, gin.H{"buckets": []gin.H{}})
			return
		}
		id := c.Query("agent_id")
		if id == "" {
			c.String(400, "agent_id required")
			return
		}
		hours := 24
		if v := c.Query("hours"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && (n == 24 || n == 168 || n == 720) {
				hours = n
			}
		}
		const buckets = 90
		bucketSec := int64(hours*3600) / buckets // 24h→16min / 7d→112min / 30d→8h
		now := time.Now()
		start := now.Add(-time.Duration(hours) * time.Hour)
		var rows []NodeStatusSample
		db.Where("agent_id = ? AND created_at >= ?", id, start).Limit(200000).Find(&rows)

		startUnix := start.Unix()
		type gridBucket struct{ online, total int }
		acc := make(map[int]*gridBucket, buckets)
		for _, r := range rows {
			idx := int(r.CreatedAt.Unix()-startUnix) / int(bucketSec)
			if idx < 0 {
				idx = 0
			}
			if idx >= buckets {
				idx = buckets - 1
			}
			b := acc[idx]
			if b == nil {
				b = &gridBucket{}
				acc[idx] = b
			}
			b.total++
			if r.Online {
				b.online++
			}
		}
		out := make([]gin.H, 0, buckets)
		for i := 0; i < buckets; i++ {
			ts := startUnix + int64(i)*bucketSec
			b := acc[i]
			var onlineN, totalN int
			if b != nil {
				onlineN, totalN = b.online, b.total
			}
			state, ratio := "nodata", 0.0
			if totalN > 0 {
				ratio = float64(onlineN) * 100 / float64(totalN)
				if ratio >= 99.999 {
					state = "up"
				} else {
					state = "down"
				}
			}
			out = append(out, gin.H{
				"ts": ts, "time": time.Unix(ts, 0).Format("01-02 15:04"),
				"online": onlineN, "total": totalN,
				"ratio": round1(ratio), "state": state,
			})
		}
		c.JSON(200, gin.H{
			"agent_id":       id,
			"hours":          hours,
			"bucket_minutes": bucketSec / 60,
			"buckets":        out,
		})
	})
}

// slaOf 计算单节点在最近 hours 小时的可用率
func slaOf(agentID string, hours int) (float64, int) {
	since := time.Now().Add(-time.Duration(hours) * time.Hour)
	var rows []NodeStatusSample
	db.Where("agent_id = ? AND created_at >= ?", agentID, since).Limit(100000).Find(&rows)
	if len(rows) == 0 {
		return 0, 0
	}
	online := 0
	for _, r := range rows {
		if r.Online {
			online++
		}
	}
	return float64(online) * 100 / float64(len(rows)), len(rows)
}

func nodeNameOf(id string) string {
	var n Node
	if db != nil && db.Where("agent_id = ?", id).First(&n).Error == nil {
		return n.Name
	}
	return id
}

// sampleOnlineStatus 每分钟记录一次节点的在线状态。
// 由后台维护任务调用：在线节点在心跳采样时记录，离线节点在这里补记。
func sampleOnlineStatus() {
	if db == nil {
		return
	}
	now := time.Now()
	cacheMutex.RLock()
	snapshot := make(map[string]bool, len(statusCache))
	for id, s := range statusCache {
		snapshot[id] = now.Sub(s.LastUpdate) <= onlineWindow
	}
	cacheMutex.RUnlock()

	var nodes []Node
	db.Model(&Node{}).Where("denied = ?", false).Select("agent_id").Find(&nodes)
	for _, n := range nodes {
		on, ok := snapshot[n.AgentID]
		if !ok {
			on = false // 数据库里有、缓存里没有 = 从未接入或已失联
		}
		// 避免同一分钟重复写入（心跳采样与后台任务可能撞车）
		var cnt int64
		db.Model(&NodeStatusSample{}).
			Where("agent_id = ? AND created_at >= ?", n.AgentID, now.Truncate(time.Minute)).
			Count(&cnt)
		if cnt == 0 {
			db.Create(&NodeStatusSample{AgentID: n.AgentID, Online: on, CreatedAt: now})
		}
	}
}
