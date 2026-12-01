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
//
// 两条查询都刻意把聚合下推到 SQLite：
// 早期实现是「Limit(200000) 读进内存再在 Go 里分桶」，单次请求就可能吃掉
// 几十 MB 内存；而 /history/overview 对游客开放，等于给了匿名请求一个
// 现成的内存放大入口。SQL 侧 GROUP BY 只返回「分钟数」行，代价与节点数无关。

import (
	"log"
	"strconv"
	"sync"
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

// overviewCache 吸收匿名轮询。
// 5 秒窗口足以挡住「反复刷新打满 CPU」的用法，又不影响曲线观感。
var overviewCache struct {
	sync.Mutex
	at      time.Time
	minutes int
	items   []historyBucket
}

func overviewBuckets(minutes int) []historyBucket {
	overviewCache.Lock()
	if overviewCache.items != nil && overviewCache.minutes == minutes &&
		time.Since(overviewCache.at) < 5*time.Second {
		items := overviewCache.items
		overviewCache.Unlock()
		return items
	}
	overviewCache.Unlock()

	since := time.Now().Add(-time.Duration(minutes) * time.Minute)
	type row struct {
		Bucket int64
		CPU    *float64
		Mem    *float64
		Disk   *float64
		NetIn  *float64
		NetOut *float64
		Ping   *float64
	}
	var rows []row
	// 分钟桶按 UTC epoch 对齐：strftime('%s') 会把带时区的时间戳统一换算成 epoch，
	// 不同时区的节点数据因此落在同一个桶里。
	db.Raw(`
		SELECT CAST(strftime('%s', created_at) AS INTEGER) / 60 * 60 AS bucket,
		       AVG(CASE WHEN type = 'cpu'     THEN value END) AS cpu,
		       AVG(CASE WHEN type = 'mem'     THEN value END) AS mem,
		       AVG(CASE WHEN type = 'disk'    THEN value END) AS disk,
		       AVG(CASE WHEN type = 'net_in'  THEN value END) AS net_in,
		       AVG(CASE WHEN type = 'net_out' THEN value END) AS net_out,
		       AVG(CASE WHEN type = 'ping'    THEN value END) AS ping
		FROM monitor_histories
		WHERE created_at >= ?
		GROUP BY bucket
		ORDER BY bucket`, since).Scan(&rows)

	out := make([]historyBucket, 0, len(rows))
	for _, r := range rows {
		b := historyBucket{TS: r.Bucket, Time: time.Unix(r.Bucket, 0).Format("15:04")}
		if r.CPU != nil {
			b.CPU = round1(*r.CPU)
		}
		if r.Mem != nil {
			b.Mem = round1(*r.Mem)
		}
		if r.Disk != nil {
			b.Disk = round1(*r.Disk)
		}
		if r.NetIn != nil {
			b.NetIn = *r.NetIn
		}
		if r.NetOut != nil {
			b.NetOut = *r.NetOut
		}
		if r.Ping != nil {
			b.Ping = round1(*r.Ping)
		}
		out = append(out, b)
	}

	overviewCache.Lock()
	overviewCache.at = time.Now()
	overviewCache.minutes = minutes
	overviewCache.items = out
	overviewCache.Unlock()
	return out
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
		items := overviewBuckets(minutes)
		c.JSON(200, gin.H{"items": items, "count": len(items), "minutes": minutes})
	})

	// SLA 可用率：在线采样数 / 总采样数
	api.GET("/sla", func(c *gin.Context) {
		var nodes []Node
		db.Model(&Node{}).Where("denied = ?", false).
			Select("agent_id", "name").Find(&nodes)

		res := gin.H{}
		for _, h := range []int{24, 168, 720} {
			key := "h" + strconv.Itoa(h)

			// 一次查询取回全部节点：早期对每个节点各拉一次全量样本，
			// 100 个节点 × 3 个区间 = 300 次扫描，节点越多越接近全表遍历。
			type row struct {
				AgentID string
				Total   int64
				Online  int64
			}
			var rows []row
			db.Raw(`SELECT agent_id, COUNT(*) AS total,
			               SUM(CASE WHEN online THEN 1 ELSE 0 END) AS online
			        FROM node_status_samples
			        WHERE created_at >= ?
			        GROUP BY agent_id`,
				time.Now().Add(-time.Duration(h)*time.Hour)).Scan(&rows)

			byID := make(map[string]row, len(rows))
			var totalOnline, totalSamples int64
			for _, r := range rows {
				byID[r.AgentID] = r
				totalOnline += r.Online
				totalSamples += r.Total
			}

			items := make([]gin.H, 0, len(nodes))
			for _, n := range nodes {
				r := byID[n.AgentID]
				pct := 0.0
				if r.Total > 0 {
					pct = round1(float64(r.Online) * 100 / float64(r.Total))
				}
				name := n.Name
				if name == "" {
					name = n.AgentID
				}
				items = append(items, gin.H{
					"agent_id": n.AgentID, "name": name, "sla": pct, "samples": r.Total,
				})
			}
			overall := 0.0
			if totalSamples > 0 {
				overall = round1(float64(totalOnline) * 100 / float64(totalSamples))
			}
			res[key] = gin.H{"overall": overall, "nodes": items}
		}
		c.JSON(200, res)
	})

	// SLA 在线状态方格图：把最近 hours 小时切成 90 桶，
	// 每桶统计在线采样占比——全部在线=up（绿），有离线=down（红），无采样=nodata（灰）。
	// 供前端点击节点行后展开展示，像 UptimeRobot 的 uptime 条。
	api.GET("/sla/uptime", func(c *gin.Context) {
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

	// 面板刚重启时缓存是空的。把「缓存里没有」直接当成离线，会在 SLA 里写下
	// 一批假样本 —— 一次重启就等于全站可用率掉一格。这里留 2 分钟预热：
	// 期间只记录确实在缓存里的节点，未上报的宁可缺样本，也不写假数据。
	warmup := time.Since(panelStart) < 2*time.Minute

	var nodes []Node
	db.Model(&Node{}).Where("denied = ?", false).Select("agent_id").Find(&nodes)
	if len(nodes) == 0 {
		return
	}

	// 一次查出本分钟已经写过的节点。早期是「每个节点一次 COUNT」，
	// 节点越多越接近 N+1 次数据库往返，而这里本来一条查询就够。
	var written []string
	db.Model(&NodeStatusSample{}).Where("created_at >= ?", now.Truncate(time.Minute)).
		Pluck("agent_id", &written)
	done := make(map[string]bool, len(written))
	for _, id := range written {
		done[id] = true
	}

	rows := make([]NodeStatusSample, 0, len(nodes))
	for _, n := range nodes {
		if done[n.AgentID] {
			continue // 心跳采样与后台任务可能撞在同一分钟
		}
		on, ok := snapshot[n.AgentID]
		if !ok {
			if warmup {
				continue
			}
			on = false // 数据库里有、缓存里没有 = 从未接入或已失联
		}
		rows = append(rows, NodeStatusSample{AgentID: n.AgentID, Online: on, CreatedAt: now})
	}
	if len(rows) == 0 {
		return
	}
	if err := db.Create(&rows).Error; err != nil {
		log.Printf("[sla] 在线状态采样落库失败: %v", err)
	}
}
