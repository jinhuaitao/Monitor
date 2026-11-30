package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func installAgent(server, token, id string) {
	fmt.Println(">> 正在安装监控 Agent...")
	binPath := selfPath()
	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		installOpenRC(binPath, server, token, id)
	} else {
		installSystemd(binPath, server, token, id)
	}
}

// agentEnvPath Agent 凭据文件：只放 Token，权限 0600。
// 早期版本把 Token 明文写进 /etc/systemd/system/monitor.service（0644，
// 任何本地用户都能读到），等于把节点身份凭据公开。现在服务文件只引用它。
const agentEnvPath = "/etc/monitor-agent.env"

func writeAgentEnvTo(path, token string) error {
	// 引号包裹并对单引号做 shell 转义，避免 token 中的特殊字符破坏解析
	escaped := strings.ReplaceAll(token, "'", `'\''`)
	content := "MONITOR_TOKEN='" + escaped + "'\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

func writeAgentEnv(token string) error { return writeAgentEnvTo(agentEnvPath, token) }

func removeAgentEnv() {
	if err := os.Remove(agentEnvPath); err == nil {
		fmt.Println("✅ Agent 凭据文件已删除")
	}
}

func installSystemd(binPath, server, token, id string) {
	fmt.Println("-> 检测到 Systemd 系统")
	if err := writeAgentEnv(token); err != nil {
		fmt.Println("❌ 写入凭据文件失败（需要 root 权限）:", err)
		return
	}
	// 服务文件本身保持 0644（systemd 要求可读），但不再包含任何凭据
	serviceContent := fmt.Sprintf(`[Unit]
Description=VPS Monitor Agent
After=network.target
[Service]
Type=simple
EnvironmentFile=-%s
ExecStart=%s -mode agent -server %s -id %s
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
`, agentEnvPath, binPath, server, id)
	if err := os.WriteFile("/etc/systemd/system/monitor.service", []byte(serviceContent), 0644); err != nil {
		fmt.Println("❌ 写入服务文件失败（需要 root 权限）:", err)
		return
	}
	exec.Command("systemctl", "daemon-reload").Run()
	exec.Command("systemctl", "enable", "monitor").Run()
	exec.Command("systemctl", "restart", "monitor").Run()
	fmt.Println("✅ 安装成功! 服务已启动并设置开机自启。")
}

func installOpenRC(binPath, server, token, id string) {
	fmt.Println("-> 检测到 Alpine (OpenRC) 系统")
	if err := writeAgentEnv(token); err != nil {
		fmt.Println("❌ 写入凭据文件失败（需要 root 权限）:", err)
		return
	}
	scriptContent := fmt.Sprintf(`#!/sbin/openrc-run
name="monitor"
command="%s"
command_args="-mode agent -server %s -id %s"
command_background=true
pidfile="/run/monitor.pid"

start_pre() {
    [ -f %s ] && . %s
    export MONITOR_TOKEN
}
`, binPath, server, id, agentEnvPath, agentEnvPath)
	if err := os.WriteFile("/etc/init.d/monitor", []byte(scriptContent), 0755); err != nil {
		fmt.Println("❌ 写入服务脚本失败（需要 root 权限）:", err)
		return
	}
	exec.Command("rc-update", "add", "monitor").Run()
	exec.Command("rc-service", "monitor", "restart").Run()
	fmt.Println("✅ 安装成功! 服务已启动并设置开机自启。")
}

// ================= 安装命令生成 =================

// installCmdTmpl 是面板下发给用户的 Agent 安装命令模板。
// 占位符由 installCommand() 替换；前端也会拿到同一份模板（面板模板变量 InstallTmpl），
// 这样「新建节点」与「复制已有节点命令」两处永远生成同一条命令，不会各自漂移。
//
// 为什么要让命令自己探测架构：面板此刻只知道有个节点要装，
// 并不知道那台机器是 amd64 还是 arm64 —— 只有对方自己 uname -m 才准。
// 下发错误架构的二进制，对方得到的只是 "cannot execute binary file"。
// 安装命令带 SHA256 校验且 fail-closed：哈希端点拉不到、或目标机没有
// sha256sum，整条命令直接失败，绝不把未校验的二进制装成服务。
// （旧命令全程无校验，下载被改写也照样安装。）
const installCmdTmpl = `A=$(uname -m);case "$A" in x86_64|amd64)A=amd64;;aarch64|arm64)A=arm64;;*)echo "不支持的架构: $A (仅支持 x86_64 / aarch64)";exit 1;;esac;command -v sha256sum >/dev/null 2>&1 || { echo "缺少 sha256sum，无法校验下载完整性，已中止安装"; exit 1; };rm -f monitor;curl -fL -o monitor "__SERVER__/api/download?arch=$A" && S=$(curl -fsSL "__SERVER__/api/download/sha256?arch=$A") && printf '%s  %s\n' "$S" monitor | sha256sum -c - && chmod +x monitor && ./monitor -mode install -server '__SERVER__' -token '__TOKEN__' -id '__ID__'`

// installCommand 把模板渲染成可直接粘贴执行的一条命令
func installCommand(serverURL, token, id string) string {
	return strings.NewReplacer(
		"__SERVER__", strings.TrimRight(serverURL, "/"),
		"__TOKEN__", token,
		"__ID__", id,
	).Replace(installCmdTmpl)
}

// ================= 服务端 =================
