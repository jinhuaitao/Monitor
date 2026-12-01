package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/mem"
	gonet "github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"
)

// 上报字段的上限。心跳报文只有几 KB，这些数字对正常机器绰绰有余，
// 但能把「被篡改的 Agent 往面板塞超长字符串/超大集合」的成本挡住。
const (
	maxPingTargets = 64
	maxPartitions  = 32
	maxInterfaces  = 32
	maxAddrsPerIf  = 8
	maxTCPStats    = 32
)

func clampPct(v float64) float64 {
	if v < 0 || v != v { // v != v 用于拦截 NaN
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func clampNonNeg(v, max float64) float64 {
	if v < 0 || v != v {
		return 0
	}
	if v > max {
		return max
	}
	return v
}

func sanitizeReport(s *SystemStatus) {
	s.AgentID = cleanField(s.AgentID, 64)
	s.OS = cleanField(s.OS, 64)
	s.IP = cleanField(s.IP, 64)
	s.Version = cleanField(s.Version, 32)
	s.Arch = cleanField(s.Arch, 16)
	s.CPUModel = cleanField(s.CPUModel, 96)
	s.Name = cleanField(s.Name, 64)
	s.Hostname = cleanField(s.Hostname, 64)
	s.Kernel = cleanField(s.Kernel, 64)
	s.OSRelease = cleanField(s.OSRelease, 64)
	s.Timezone = cleanField(s.Timezone, 64)
	s.Group = cleanField(s.Group, 32)

	// 百分比越界会直接变成「CPU 1200%」这类界面噪音，也会让阈值告警失真
	s.CPUUsage = clampPct(s.CPUUsage)
	s.MemUsedPercent = clampPct(s.MemUsedPercent)
	s.DiskUsedPercent = clampPct(s.DiskUsedPercent)
	s.Load1 = clampNonNeg(s.Load1, 1e6)
	s.Load5 = clampNonNeg(s.Load5, 1e6)
	s.Load15 = clampNonNeg(s.Load15, 1e6)
	if s.ProcessCount < 0 || s.ProcessCount > 1e7 {
		s.ProcessCount = 0
	}
	if s.CPUCores < 0 || s.CPUCores > 4096 {
		s.CPUCores = 0
	}

	// 容量字段同样不可信：一个被篡改的 Agent 可以上报 2^64-1，
	// 前端会把它渲染成天文数字。超过 1 PiB 的一律视为无效置零，
	// 前端据此显示「—」而不是一个假数字。
	const maxSaneBytes = uint64(1) << 50 // 1 PiB
	if s.MemTotal > maxSaneBytes {
		s.MemTotal = 0
	}
	if s.DiskTotal > maxSaneBytes {
		s.DiskTotal = 0
	}

	// ping 结果的键就是目标地址，会被写库并参与索引 —— 必须限长、限条数
	if s.PingResults != nil {
		cleaned := make(map[string]int64, len(s.PingResults))
		for k, v := range s.PingResults {
			if len(cleaned) >= maxPingTargets {
				break
			}
			k = cleanField(k, 128)
			if k == "" {
				continue
			}
			cleaned[k] = v
		}
		s.PingResults = cleaned
	}

	// 分区 / 网卡 / TCP 状态：条数与字符串长度都设上限
	if len(s.Partitions) > maxPartitions {
		s.Partitions = s.Partitions[:maxPartitions]
	}
	for i := range s.Partitions {
		s.Partitions[i].MountPoint = cleanField(s.Partitions[i].MountPoint, 128)
		s.Partitions[i].Device = cleanField(s.Partitions[i].Device, 128)
		s.Partitions[i].FSType = cleanField(s.Partitions[i].FSType, 32)
		s.Partitions[i].UsedPct = clampPct(s.Partitions[i].UsedPct)
	}

	if len(s.Interfaces) > maxInterfaces {
		s.Interfaces = s.Interfaces[:maxInterfaces]
	}
	for i := range s.Interfaces {
		s.Interfaces[i].Name = cleanField(s.Interfaces[i].Name, 32)
		s.Interfaces[i].MAC = cleanField(s.Interfaces[i].MAC, 32)
		if len(s.Interfaces[i].Addresses) > maxAddrsPerIf {
			s.Interfaces[i].Addresses = s.Interfaces[i].Addresses[:maxAddrsPerIf]
		}
		for j := range s.Interfaces[i].Addresses {
			s.Interfaces[i].Addresses[j] = cleanField(s.Interfaces[i].Addresses[j], 64)
		}
	}

	if s.TCPStats != nil {
		cleaned := make(map[string]uint64, len(s.TCPStats))
		for k, v := range s.TCPStats {
			if len(cleaned) >= maxTCPStats {
				break
			}
			if k = cleanField(k, 24); k != "" {
				cleaned[k] = v
			}
		}
		s.TCPStats = cleaned
	}
}

// ================= Agent =================

// resSampleAt 记录每个节点最近一次资源历史采样的时间。
// 资源曲线只需要分钟级粒度，心跳却是秒级的，必须限频：
// 既控制 monitor_histories 的膨胀速度，也让采样点均匀分布。
var resSampleAt = struct {
	sync.Mutex
	m map[string]time.Time
}{m: make(map[string]time.Time)}

const resourceSampleInterval = time.Minute

func shouldSampleResources(agentID string) bool {
	resSampleAt.Lock()
	defer resSampleAt.Unlock()
	if last, ok := resSampleAt.m[agentID]; ok && time.Since(last) < resourceSampleInterval {
		return false
	}
	resSampleAt.m[agentID] = time.Now()
	return true
}

// clearNodeSampleState 节点删除后清掉采样记录，防止 map 无限增长
func clearNodeSampleState(agentID string) {
	resSampleAt.Lock()
	delete(resSampleAt.m, agentID)
	resSampleAt.Unlock()
}

func runAgent(server, token, id string) {
	fmt.Printf("Agent -> %s (ID:%s)\n", server, id)
	// systemd / Docker stop 发 SIGTERM。早期 Agent 直接被杀，
	// 面板要等到离线判定超时才知道节点没了。这里捕获信号，
	// 立即上报一次最后一次心跳，让面板秒级感知。
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)
	go func() {
		<-stop
		fmt.Println(">> 收到退出信号，正在上报最终心跳…")
		// 用短超时避免退出被慢网络拖住
		c := &http.Client{Timeout: 2 * time.Second}
		body, _ := json.Marshal(SystemStatus{AgentID: id, OS: "shutting-down", LastUpdate: time.Now()})
		req, _ := http.NewRequest("POST", strings.TrimRight(server, "/")+"/api/report", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", token)
		if resp, err := c.Do(req); err == nil {
			resp.Body.Close()
		}
		os.Exit(0)
	}()
	url := fmt.Sprintf("%s/api/report", server) // 移除 URL 参数
	client := &http.Client{Timeout: 5 * time.Second}

	// host.Info() 在无权限或精简容器里可能返回错误，gopsutil 此时给的是 nil 指针，
	// 直接取字段会 panic —— 而且 Agent 是被守护进程拉起的，崩了只表现为"节点莫名离线"。
	osInfo, hostName, kernel, osRelease := "unknown", "", "", ""
	bootTime := uint64(0)
	if hostInfo, err := host.Info(); err == nil && hostInfo != nil {
		osInfo = fmt.Sprintf("%s %s", hostInfo.Platform, hostInfo.PlatformVersion)
		hostName, kernel, osRelease = hostInfo.Hostname, hostInfo.KernelVersion, hostInfo.OS
		bootTime = hostInfo.BootTime
	}
	// 时区：Zone() 返回时区缩写与相对 UTC 的偏移秒数
	zoneName, offsetSec := time.Now().Zone()
	timezone := zoneName
	if timezone == "" {
		timezone = "UTC"
	}
	timezone += fmt.Sprintf(" (UTC%+d)", offsetSec/3600)
	cpuCores := 0
	if n, err := cpu.Counts(true); err == nil {
		cpuCores = n
	}
	agentStart := time.Now()

	// CPU 型号在进程生命周期内不会变，循环外只读一次。
	// cpu.Info() 要解析 /proc/cpuinfo，塞进 2 秒一次的循环里纯属浪费。
	cpuModel := ""
	if infos, err := cpu.Info(); err == nil && len(infos) > 0 {
		cpuModel = strings.TrimSpace(infos[0].ModelName)
	}

	var lastIn, lastOut uint64
	var lastTime time.Time
	currentTargets := []PingTargetConfig{{Target: "8.8.8.8:53", Alias: "Google DNS", Type: "tcp", Enabled: true, Timeout: 2}}

	// 采集频率：服务端可下发，Agent 动态应用；未下发时用默认值
	pingInterval := 20 * time.Second
	heartbeatInterval := 5 * time.Second

	var latestPingResults = make(map[string]int64) // 缓存 Ping 结果
	var lastPingTime time.Time                     // 上次 Ping 的时间

	// 机器深度信息：负载/进程/分区/网卡/TCP 都相对昂贵，
	// 每 60 秒采一次即可，心跳仍是 5 秒；缓存最近一次结果随心跳上报。
	var latestMachine struct {
		load1, load5, load15 float64
		processCount         int
		partitions           []DiskPartition
		interfaces           []NetworkInterface
		tcpStats             map[string]uint64
	}
	var lastMachineTime time.Time

	// 自更新：记录失败版本，避免反复重试
	updateFails := make(map[string]time.Time)

	for {
		// 1. 获取系统基础数据 (保持每 2秒 获取一次)
		cIdx, _ := cpu.Percent(0, false)
		vm, _ := mem.VirtualMemory()
		du, _ := disk.Usage("/")
		nio, _ := gonet.IOCounters(false)

		cVal := 0.0
		if len(cIdx) > 0 {
			cVal = cIdx[0]
		}
		// gopsutil 在采集失败时返回的是 nil 指针而不是零值结构体，
		// 直接 vm.UsedPercent 会 panic 掉整个 Agent（且是静默的，
		// 面板上只表现为"节点突然离线"）。这里显式判空。
		memUsedPct, memTotal := 0.0, uint64(0)
		if vm != nil {
			memUsedPct, memTotal = vm.UsedPercent, vm.Total
		}
		diskUsedPct, diskTotal := 0.0, uint64(0)
		if du != nil {
			diskUsedPct, diskTotal = du.UsedPercent, du.Total
		}
		curIn, curOut := uint64(0), uint64(0)
		if len(nio) > 0 {
			curIn = nio[0].BytesRecv
			curOut = nio[0].BytesSent
		}

		now := time.Now()
		spIn, spOut := uint64(0), uint64(0)
		if !lastTime.IsZero() {
			d := now.Sub(lastTime).Seconds()
			if d > 0 {
				if curIn >= lastIn {
					spIn = uint64(float64(curIn-lastIn) / d)
				}
				if curOut >= lastOut {
					spOut = uint64(float64(curOut-lastOut) / d)
				}
			}
		}
		lastIn, lastOut, lastTime = curIn, curOut, now

		// Ping 逻辑带时间锁
		if time.Since(lastPingTime) >= pingInterval {
			tempResults := make(map[string]int64)
			var wg sync.WaitGroup
			var mu sync.Mutex

			for _, t := range currentTargets {
				if !t.Enabled {
					continue // 停用的目标不发起探测
				}
				// 本机无公网 IPv6 时自动跳过 IPv6 目标：
				// 探测必败只会制造丢包样本与「目标不可达」误报。
				// 能力结果缓存 10 分钟，IPv6 后续接入会自动恢复监控。
				if isIPv6Target(t) && !agentHasGlobalIPv6() {
					continue
				}
				wg.Add(1)
				go func(t PingTargetConfig) {
					defer wg.Done()
					// 与面板「连通性测试」共用同一套判定，避免口径漂移
					ms, _ := probeTarget(t)
					if ms <= 0 {
						ms = -1 // 失败也上报，面板据此算真实丢包率
					}
					mu.Lock()
					tempResults[t.Target] = ms
					mu.Unlock()
				}(t)
			}
			wg.Wait()

			latestPingResults = tempResults
			lastPingTime = time.Now()
		}

		// 机器深度信息：60 秒采一次，结果缓存在 latestMachine 随心跳上报
		if time.Since(lastMachineTime) >= 60*time.Second || lastMachineTime.IsZero() {
			lastMachineTime = time.Now()
			if l, err := load.Avg(); err == nil && l != nil {
				latestMachine.load1, latestMachine.load5, latestMachine.load15 = l.Load1, l.Load5, l.Load15
			}
			if pids, err := process.Pids(); err == nil {
				latestMachine.processCount = len(pids)
			}
			// 磁盘分区：跳过伪文件系统，只保留真实挂载点
			if parts, err := disk.Partitions(false); err == nil {
				list := make([]DiskPartition, 0, len(parts))
				for _, pt := range parts {
					if pt.Fstype == "overlay" || pt.Fstype == "tmpfs" || pt.Fstype == "devtmpfs" ||
						strings.HasPrefix(pt.Device, "/dev/loop") {
						continue
					}
					du, err := disk.Usage(pt.Mountpoint)
					if err != nil || du == nil || du.Total == 0 {
						continue
					}
					list = append(list, DiskPartition{
						MountPoint: pt.Mountpoint, Device: pt.Device, FSType: pt.Fstype,
						Total: du.Total, Used: du.Used, Free: du.Free, UsedPct: du.UsedPercent,
					})
				}
				latestMachine.partitions = list
			}
			// 网卡：地址与累计流量
			if nets, err := gonet.Interfaces(); err == nil {
				list := make([]NetworkInterface, 0, len(nets))
				for _, ni := range nets {
					if strings.HasPrefix(ni.Name, "lo") || ni.Name == "" {
						continue
					}
					addrs := make([]string, 0, len(ni.Addrs))
					for _, a := range ni.Addrs {
						addrs = append(addrs, a.Addr)
					}
					list = append(list, NetworkInterface{Name: ni.Name, MAC: ni.HardwareAddr,
						Addresses: addrs})
				}
				latestMachine.interfaces = list
			}
			// 网卡累计流量（按接口名汇总进详情）
			if counters, err := gonet.IOCounters(true); err == nil {
				byName := make(map[string]NetworkInterface, len(counters))
				for _, c := range counters {
					byName[c.Name] = NetworkInterface{Name: c.Name, BytesRecv: c.BytesRecv, BytesSent: c.BytesSent}
				}
				for i := range latestMachine.interfaces {
					if c, ok := byName[latestMachine.interfaces[i].Name]; ok {
						latestMachine.interfaces[i].BytesRecv = c.BytesRecv
						latestMachine.interfaces[i].BytesSent = c.BytesSent
					}
				}
			}
			// TCP 连接按状态统计
			if conns, err := gonet.Connections("tcp"); err == nil {
				stats := make(map[string]uint64)
				for _, c := range conns {
					stats[c.Status]++
				}
				latestMachine.tcpStats = stats
			}
		}

		uptime, _ := host.Uptime()

		s := SystemStatus{
			AgentID: id, OS: osInfo, Uptime: uptime,
			CPUUsage: cVal, MemUsedPercent: memUsedPct, DiskUsedPercent: diskUsedPct,
			NetInSpeed: spIn, NetOutSpeed: spOut, NetTotalIn: curIn, NetTotalOut: curOut,
			PingResults: latestPingResults,
			Version:     BuildVersion,   // [新增] 上报自身版本，供面板判断是否需要更新
			Arch:        runtime.GOARCH, // [新增] 上报架构，用于分发对应二进制
			CPUModel:    cpuModel,       // [新增] CPU 型号，供面板展示硬件规格
			MemTotal:    memTotal,       // [新增] 物理内存总量
			DiskTotal:   diskTotal,      // [新增] 根分区总容量
			Hostname:    hostName, Kernel: kernel, OSRelease: osRelease, BootTime: bootTime,
			Timezone: timezone, CPUCores: cpuCores,
			Load1: latestMachine.load1, Load5: latestMachine.load5, Load15: latestMachine.load15,
			ProcessCount: latestMachine.processCount,
			Partitions:   latestMachine.partitions, Interfaces: latestMachine.interfaces,
			TCPStats:   latestMachine.tcpStats,
			AgentUpSec: uint64(time.Since(agentStart).Seconds()),
		}

		d, _ := json.Marshal(s)
		req, _ := http.NewRequest("POST", url, bytes.NewBuffer(d))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", token)

		resp, err := client.Do(req)

		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			var serverResp AgentResponse
			if json.Unmarshal(body, &serverResp) == nil {
				if serverResp.Status == "stop" {
					fmt.Println(">> 收到停止指令，Agent 正在停止...")
					uninstallAgent()
					return
				}
				// nil 表示响应未携带该字段（兼容老服务端）；空数组表示「清空所有目标」
				if serverResp.PingTargets != nil {
					newStr, _ := json.Marshal(serverResp.PingTargets)
					oldStr, _ := json.Marshal(currentTargets)
					if string(newStr) != string(oldStr) {
						fmt.Printf("Config Update: Targets -> %s\n", newStr)
						currentTargets = serverResp.PingTargets
						lastPingTime = time.Time{}
					}
				}
				// 采集频率由服务端统一下发，改配置无需重装 Agent
				if serverResp.HeartbeatSec >= 2 && serverResp.HeartbeatSec <= 300 {
					if d := time.Duration(serverResp.HeartbeatSec) * time.Second; d != heartbeatInterval {
						fmt.Printf("Config Update: Heartbeat -> %ds\n", serverResp.HeartbeatSec)
						heartbeatInterval = d
					}
				}
				if serverResp.PingSec >= 5 && serverResp.PingSec <= 3600 {
					if d := time.Duration(serverResp.PingSec) * time.Second; d != pingInterval {
						fmt.Printf("Config Update: Ping -> %ds\n", serverResp.PingSec)
						pingInterval = d
					}
				}

				// [新增] 处理面板下发的自更新指令
				if serverResp.Update != nil && serverResp.Update.URL != "" {
					upd := serverResp.Update
					if upd.Version != "" && upd.Version != BuildVersion && canRetryUpdate(updateFails, upd.Version) {
						fmt.Printf(">> 收到更新指令: %s => %s\n", BuildVersion, upd.Version)
						if err := doAgentUpdate(server, token, *upd); err != nil {
							fmt.Println("⚠️ 更新失败:", err)
							updateFails[upd.Version] = time.Now()
						}
						// 成功时 doAgentUpdate 内部会替换自身并退出进程
					}
				}
			}
		}

		time.Sleep(heartbeatInterval)
	}
}

// 修复后的自动卸载逻辑
func uninstallAgent() {
	fmt.Println(">> 收到卸载指令，开始执行自我销毁...")

	// 1. 获取二进制真实路径。os.Args[0] 在 systemd 下可能是相对路径或软链接，
	// selfPath() 统一解析为绝对路径并跟随软链接
	binPath := selfPath()
	fmt.Println("-> 二进制路径:", binPath)

	// 2. 根据系统类型清理服务配置
	// 凭据文件与安装方式无关，统一删除
	removeAgentEnv()

	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		// ================= Alpine (OpenRC) 逻辑 =================
		fmt.Println("-> 检测到 Alpine 系统，正在清理 OpenRC 服务...")

		exec.Command("rc-update", "del", "monitor").Run()
		if err := os.Remove("/etc/init.d/monitor"); err == nil {
			fmt.Println("✅ 服务脚本已删除 (/etc/init.d/monitor)")
		} else {
			fmt.Printf("⚠️ 删除服务脚本失败 (可能已不存在): %v\n", err)
		}

	} else {
		// ================= Debian/Ubuntu/CentOS (Systemd) 逻辑 =================
		fmt.Println("-> 检测到 Systemd 系统，正在清理服务...")

		exec.Command("systemctl", "disable", "monitor").Run()
		serviceFile := "/etc/systemd/system/monitor.service"
		if err := os.Remove(serviceFile); err == nil {
			fmt.Println("✅ 服务文件已删除 (/etc/systemd/system/monitor.service)")
		} else {
			fmt.Printf("⚠️ 删除服务文件失败 (可能已不存在): %v\n", err)
		}
		exec.Command("systemctl", "daemon-reload").Run()
	}

	// 3. 删除 Agent 二进制文件自身
	if err := os.Remove(binPath); err == nil {
		fmt.Println("✅ Agent 自身文件已删除")
	} else {
		fmt.Printf("⚠️ 删除自身文件失败: %v\n", err)
		// 备用方案：尝试重命名
		os.Rename(binPath, binPath+".del")
	}

	// 4. 退出进程，由系统守护进程尝试重启失败从而彻底终止
	fmt.Println("👋 卸载完成，再见！")
	os.Exit(0)
}

// execPing 执行一次 ICMP 探测。
// 各平台的超时参数不同：Windows 用 -w 毫秒；Linux 用 -W 秒；
// macOS/BSD 的 -W 是 deadline（毫秒），必须用 -t 指定等待秒数 ——
// 早期统一用 -W 1 在 macOS 上等于 1 毫秒，几乎必然超时。
func execPing(ip string, timeoutSec int) int64 {
	if timeoutSec <= 0 || timeoutSec > 30 {
		timeoutSec = 2
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("ping", "-n", "1", "-w", strconv.Itoa(timeoutSec*1000), ip)
	case "darwin", "freebsd", "openbsd", "netbsd":
		cmd = exec.Command("ping", "-c", "1", "-t", strconv.Itoa(timeoutSec), ip)
	default:
		cmd = exec.Command("ping", "-c", "1", "-W", strconv.Itoa(timeoutSec), ip)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0
	}
	re := regexp.MustCompile(`(?i)(?:time|时间)[=<]([\d\.]+)`)
	matches := re.FindStringSubmatch(string(out))
	if len(matches) > 1 {
		val, _ := strconv.ParseFloat(matches[1], 64)
		return int64(val)
	}
	return 0
}
