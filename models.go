package main

import (
	"encoding/json"
	"strings"

	"time"
)

type PingTargetConfig struct {
	Target   string `json:"target"`
	Alias    string `json:"alias"`
	Enabled  bool   `json:"enabled"`  // 默认 true，老配置反序列化时自动补齐
	Type     string `json:"type"`     // icmp / tcp / http / https
	Group    string `json:"group"`    // 目标分组，便于归类
	Timeout  int    `json:"timeout"`  // 单次探测超时（秒），默认 2
	Expect   int    `json:"expect"`   // HTTP 期望状态码（0 = 接受任意 2xx/3xx）
	Insecure bool   `json:"insecure"` // HTTP(S) 是否跳过 TLS 证书校验
}

// UnmarshalJSON 兼容老配置：早期只有 target / alias 两个字段，
// 直接反序列化会让 Enabled=false、Timeout=0，导致升级后全部目标被误判为停用。
// 用指针字段检测「字段是否真的出现过」，缺失时填默认值。
func (p *PingTargetConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		Target   string `json:"target"`
		Alias    string `json:"alias"`
		Enabled  *bool  `json:"enabled"`
		Type     string `json:"type"`
		Group    string `json:"group"`
		Timeout  *int   `json:"timeout"`
		Expect   int    `json:"expect"`
		Insecure bool   `json:"insecure"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Target, p.Alias = raw.Target, raw.Alias
	p.Type, p.Group = raw.Type, raw.Group
	p.Expect, p.Insecure = raw.Expect, raw.Insecure
	p.Enabled = raw.Enabled == nil || *raw.Enabled
	p.Timeout = 2
	if raw.Timeout != nil && *raw.Timeout > 0 {
		p.Timeout = *raw.Timeout
	}
	return nil
}

// normalizePingTarget 归一化单个目标：推断类型、修正超时、清洗文本
func normalizePingTarget(t PingTargetConfig) PingTargetConfig {
	t.Target = cleanField(t.Target, 128)
	t.Alias = cleanField(t.Alias, 32)
	t.Group = cleanField(t.Group, 32)
	if t.Timeout <= 0 || t.Timeout > 30 {
		t.Timeout = 2
	}
	switch t.Type {
	case "icmp", "tcp", "http", "https":
	default:
		// 按 target 形态推断：URL 走 http(s)，带冒号走 tcp，其余 icmp
		low := strings.ToLower(t.Target)
		if strings.HasPrefix(low, "https://") {
			t.Type = "https"
		} else if strings.HasPrefix(low, "http://") {
			t.Type = "http"
		} else if strings.Contains(t.Target, ":") {
			t.Type = "tcp"
		} else {
			t.Type = "icmp"
		}
	}
	if t.Expect < 0 || t.Expect > 599 {
		t.Expect = 0
	}
	return t
}

// dbPath 面板数据库文件位置。放在变量里而不是到处硬编码 "monitor.db"：
// 系统信息页要显示真实路径，数据备份也要按它去找文件。
type User struct {
	ID       uint   `gorm:"primaryKey"`
	Username string `gorm:"unique"`
	Password string // 格式: salt$hash
}

type AppConfig struct {
	Key   string `gorm:"primaryKey"`
	Value string
}

type Node struct {
	AgentID       string `gorm:"primaryKey"`
	Name          string
	HideID        bool `gorm:"default:true"`
	SortOrder     int  `gorm:"default:0"`
	Denied        bool `gorm:"default:false"`
	CountryCode   string
	TokenHash     string    // 每节点 Token 的 SHA-256 哈希（空=老节点，回退全局 Token，见 node_token.go）
	Arch          string    // 客户端 CPU 架构 (amd64/arm64)
	AgentVersion  string    // 客户端上报的程序版本
	PendingUpdate string    // 待下发的客户端版本号
	CreatedAt     time.Time // [新增] 用于记录添加时间
	Group         string    `gorm:"default:''"`    // [新增] 分组，用于节点多时的归类与筛选
	Maintenance   bool      `gorm:"default:false"` // [新增] 维护模式：期间不触发任何告警
	AlertMuted    bool      `gorm:"default:false"` // [新增] 仅静音告警，但节点仍正常显示
}

type MonitorHistory struct {
	ID        uint   `gorm:"primaryKey"`
	AgentID   string `gorm:"index"`
	Type      string `gorm:"index"`
	Target    string
	Value     float64
	CreatedAt time.Time `gorm:"index"`
}

// ================= 传输模型 =================

type SystemStatus struct {
	AgentID         string             `json:"agent_id"`
	Name            string             `json:"name"`
	HideID          bool               `json:"hide_id"`
	SortOrder       int                `json:"sort_order"`
	CountryCode     string             `json:"country_code"`
	PingTargets     []PingTargetConfig `json:"ping_targets"`
	OS              string             `json:"os"`
	IP              string             `json:"ip"`
	Uptime          uint64             `json:"uptime"`
	CPUUsage        float64            `json:"cpu_usage"`
	MemUsedPercent  float64            `json:"mem_used_percent"`
	DiskUsedPercent float64            `json:"disk_used_percent"`
	CPUModel        string             `json:"cpu_model"`  // [新增] CPU 型号
	MemTotal        uint64             `json:"mem_total"`  // [新增] 物理内存总量（字节）
	DiskTotal       uint64             `json:"disk_total"` // [新增] 根分区总容量（字节）
	NetInSpeed      uint64             `json:"net_in_speed"`
	NetOutSpeed     uint64             `json:"net_out_speed"`
	NetTotalIn      uint64             `json:"net_total_in"`
	NetTotalOut     uint64             `json:"net_total_out"`
	PingResults     map[string]int64   `json:"ping_results"`
	LastUpdate      time.Time          `json:"last_update"`
	InstallTime     int64              `json:"install_time"`   // [新增] 用于前端排序
	Version         string             `json:"version"`        // [新增] 客户端/面板程序版本
	Arch            string             `json:"arch"`           // [新增] CPU 架构
	PendingUpdate   string             `json:"pending_update"` // [新增] 待更新版本（仅管理员可见）
	Group           string             `json:"group"`          // [新增] 节点分组
	Maintenance     bool               `json:"maintenance"`    // [新增] 维护模式
	AlertMuted      bool               `json:"alert_muted"`    // [新增] 告警静音

	// === 机器深度信息（老版本 Agent 不上报，字段可缺省） ===
	Hostname     string             `json:"hostname,omitempty"`
	Kernel       string             `json:"kernel,omitempty"`
	OSRelease    string             `json:"os_release,omitempty"`
	BootTime     uint64             `json:"boot_time,omitempty"`
	Timezone     string             `json:"timezone,omitempty"`
	Load1        float64            `json:"load1,omitempty"`
	Load5        float64            `json:"load5,omitempty"`
	Load15       float64            `json:"load15,omitempty"`
	ProcessCount int                `json:"process_count,omitempty"`
	CPUCores     int                `json:"cpu_cores,omitempty"`
	Partitions   []DiskPartition    `json:"partitions,omitempty"`
	Interfaces   []NetworkInterface `json:"interfaces,omitempty"`
	TCPStats     map[string]uint64  `json:"tcp_stats,omitempty"`
	AgentUpSec   uint64             `json:"agent_up_sec,omitempty"`
}

// DiskPartition 磁盘分区使用情况
type DiskPartition struct {
	MountPoint string  `json:"mount_point"`
	Device     string  `json:"device"`
	FSType     string  `json:"fs_type"`
	Total      uint64  `json:"total"`
	Used       uint64  `json:"used"`
	Free       uint64  `json:"free"`
	UsedPct    float64 `json:"used_pct"`
}

// NetworkInterface 网卡信息
type NetworkInterface struct {
	Name      string   `json:"name"`
	MAC       string   `json:"mac"`
	Addresses []string `json:"addresses"`
	BytesRecv uint64   `json:"bytes_recv"`
	BytesSent uint64   `json:"bytes_sent"`
}

// UpdateCommand 下发给 Agent 的自更新指令
type UpdateCommand struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
}

type AgentResponse struct {
	Status             string             `json:"status"`
	PingTargets        []PingTargetConfig `json:"ping_targets"`
	Update             *UpdateCommand     `json:"update,omitempty"`
	HeartbeatSec       int                `json:"heartbeat_sec,omitempty"`        // 心跳间隔（秒）
	PingSec            int                `json:"ping_sec,omitempty"`             // 探测间隔（秒）
	AllowPrivateProbes bool               `json:"allow_private_probes,omitempty"` // 是否放行私网探测目标（见 private_probe.go）
}

// ================= HTML 模版 =================

// ================= 主程序 =================
