package main

// ================= 每节点独立 Token =================
//
// 此前所有 Agent 共用一个全局 Token：一台节点被拿下、Token 泄露，
// 就能冒充任意 agent_id 伪造上报、拉取更新二进制。
// 现在每个节点在创建时生成自己的 Token，库里只存它的 SHA-256 哈希：
//
//   - 节点已有 TokenHash 时：只认该节点的 Token，全局 Token 不能冒充它；
//   - 节点没有 TokenHash 时（存量老节点）：回退全局 Token，保证升级不掉线，
//     管理员在面板对该节点点「轮换 Token」完成迁移后即切换为节点 Token。
//
// Token 本身是 32 字节随机数（高熵），用 SHA-256 哈希存储 + 常量时间
// 比较即可，不需要 bcrypt 的慢哈希（那是给低熵口令用的）。

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
)

// generateNodeToken 生成一个每节点 Token（64 位十六进制）
func generateNodeToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return randomToken() + randomToken()
	}
	return hex.EncodeToString(b)
}

// hashNodeToken 计算 Token 的存储哈希
func hashNodeToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// nodeTokenAuthorized 纯判定：给定的凭据对该节点是否有效。
// nodeHash 为空表示老节点（回退全局 Token）；不为空时全局 Token 一律无效。
func nodeTokenAuthorized(nodeHash, globalToken, presented string) bool {
	if presented == "" {
		return false
	}
	if nodeHash != "" {
		got := hashNodeToken(presented)
		return subtle.ConstantTimeCompare([]byte(got), []byte(nodeHash)) == 1
	}
	return tokenEqual(presented, globalToken)
}

// verifyAgentToken 按 agent_id 查节点后校验凭据（/api/report、/api/agent/binary 共用）。
// 节点不存在时回退全局 Token：手动直装、尚未在面板建档的 Agent 不被误杀。
func verifyAgentToken(agentID, presented string) bool {
	globalConfig.RLock()
	globalToken := globalConfig.Token
	globalConfig.RUnlock()
	if db == nil || agentID == "" {
		return tokenEqual(presented, globalToken)
	}
	var node Node
	if err := db.First(&node, "agent_id = ?", agentID).Error; err != nil {
		return tokenEqual(presented, globalToken)
	}
	return nodeTokenAuthorized(node.TokenHash, globalToken, presented)
}
