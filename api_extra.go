package main

// ================= 控制台聚合接口 =================
//
// 首页需要的是「一眼看懂全局」的指标：在线率、资源水位、带宽、告警态势。
// 早期做法是把这些计算全堆在浏览器端，节点一多，每次 2 秒轮询都要
// 在前端遍历全量数据，低端设备上会明显卡顿。
//
// 这里把聚合放到服务端：一次请求返回所有概览数据，前端只负责渲染。
// 注意所有统计都基于快照 —— 不持锁做数据库查询或 JSON 序列化。

import (
	"time"

	"github.com/gin-gonic/gin"
)

// registerOverviewRoutes 注册首页聚合数据接口（公开，与 /api/stats 同级别）
func registerOverviewRoutes(api *gin.RouterGroup) {
	api.GET("/overview", func(c *gin.Context) {
		// 内存快照：先拷贝再放开读锁，避免序列化期间阻塞 Agent 心跳
		cacheMutex.RLock()
		snapshot := make([]SystemStatus, 0, len(statusCache))
		for _, v := range statusCache {
			snapshot = append(snapshot, v)
		}
		cacheMutex.RUnlock()

		now := time.Now()
		var online, offline int
		var cpuSum, memSum, diskSum float64
		var inSpeed, outSpeed uint64
		healthScores := make([]int, 0, len(snapshot))

		for _, s := range snapshot {
			isOn := now.Sub(s.LastUpdate) < onlineWindow
			if isOn {
				online++
				cpuSum += s.CPUUsage
				memSum += s.MemUsedPercent
				diskSum += s.DiskUsedPercent
				inSpeed += s.NetInSpeed
				outSpeed += s.NetOutSpeed
				healthScores = append(healthScores, nodeHealthScore(s, isOn))
			} else {
				offline++
				healthScores = append(healthScores, 0)
			}
		}

		// 节点总数含「未接入」的（数据库里有、缓存里没有）
		var totalNodes int64
		if db != nil {
			db.Model(&Node{}).Where("denied = ?", false).Count(&totalNodes)
		}
		total := int(totalNodes)
		if total < len(snapshot) {
			total = len(snapshot)
		}
		pending := total - online - offline

		var avgCPU, avgMem, avgDisk float64
		if online > 0 {
			avgCPU = cpuSum / float64(online)
			avgMem = memSum / float64(online)
			avgDisk = diskSum / float64(online)
		}
		avgHealth := 0
		if len(healthScores) > 0 {
			sum := 0
			for _, v := range healthScores {
				sum += v
			}
			avgHealth = sum / len(healthScores)
		}

		// 告警态势：最近 24h 的告警统计
		var alert24h, critical24h int64
		if db != nil {
			db.Model(&AlertEvent{}).Where("created_at >= ?", now.Add(-24*time.Hour)).Count(&alert24h)
			db.Model(&AlertEvent{}).Where("created_at >= ? AND level = ?", now.Add(-24*time.Hour), "critical").Count(&critical24h)
		}

		c.JSON(200, gin.H{
			"total":        total,
			"online":       online,
			"offline":      offline,
			"pending":      pending,
			"online_pct":   pct(online, total),
			"avg_cpu":      round1(avgCPU),
			"avg_mem":      round1(avgMem),
			"avg_disk":     round1(avgDisk),
			"net_in":       inSpeed,
			"net_out":      outSpeed,
			"health":       avgHealth,
			"alerts_24h":   alert24h,
			"critical_24h": critical24h,
			"server_time":  now.Unix(),
		})
	})
}

// nodeHealthScore 给节点算一个 0~100 的健康分。
// 权重刻意偏保守：离线直接 0，在线时负载越接近阈值扣分越多。
// 它不是精确 SLA，只是给运维一个「先看谁」的排序依据。
func nodeHealthScore(s SystemStatus, online bool) int {
	if !online {
		return 0
	}
	score := 100
	// CPU：70% 以上开始扣分，100% 扣满 30 分
	if s.CPUUsage > 70 {
		d := s.CPUUsage - 70
		if d > 30 {
			d = 30
		}
		score -= int(d)
	}
	// 内存：80% 以上开始扣分，100% 扣满 25 分
	if s.MemUsedPercent > 80 {
		d := (s.MemUsedPercent - 80) * 1.25
		if d > 25 {
			d = 25
		}
		score -= int(d)
	}
	// 磁盘：85% 以上开始扣分，100% 扣满 15 分
	if s.DiskUsedPercent > 85 {
		d := (s.DiskUsedPercent - 85) * 1
		if d > 15 {
			d = 15
		}
		score -= int(d)
	}
	if score < 0 {
		return 0
	}
	return score
}

func pct(part, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(part) * 100 / float64(total)
}

func round1(v float64) float64 {
	if v < 0 {
		return 0
	}
	return float64(int(v*10+0.5)) / 10
}
