package main

// ================= 游客访问统一口径 =================
//
// 此前只有 /api/stats 检查了 GuestNodes 开关，其余公开接口
// （单节点历史、SLA、目标健康）未登录也能直接拉到，
// 「关掉游客可见」只是藏了页面入口，数据层并没有关。
// 现在统一成两档，任何新接口都必须选一档：
//
//   - 聚合档 canViewNodeData：管理员，或 GuestNodes 开启时的游客。
//     只允许不含节点身份信息（IP / 网卡 / MAC）的聚合数据。
//   - 单节点档 isAdminSession：只有管理员。
//     单节点的历史曲线、SLA 明细属于节点的运行画像，一律走这档。
//
// 例外（刻意保留公开）：/api/overview 与 /api/history/overview 是
// 全站聚合值，不含任何单节点身份与明细，原设计就是给游客概览页用的。

import "github.com/gin-gonic/gin"

func guestNodesEnabled() bool {
	globalConfig.RLock()
	defer globalConfig.RUnlock()
	return globalConfig.GuestNodes
}

// canViewNodeData 聚合档：管理员恒可，游客取决于 GuestNodes 开关
func canViewNodeData(c *gin.Context) bool {
	return isAdminSession(c) || guestNodesEnabled()
}
