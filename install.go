package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// validateServerURL 校验面板地址。
//
// P0 安全边界：Agent 更新下载的二进制会以 root 替换自身，SHA256 又来自同一条
// 响应。公网 HTTP 等于把全站 root 执行通道暴露给任何能劫持流量的人。
// 因此公网地址必须 HTTPS；只有本机 / 内网地址允许 HTTP（方便离线部署）。
func validateServerURL(raw string) error {
	raw = strings.TrimSpace(strings.TrimRight(raw, "/"))
	if raw == "" {
		return fmt.Errorf("面板地址不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("面板地址格式不正确，应形如 https://monitor.example.com")
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("面板地址只接受协议、域名和端口，不能带路径或参数")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") || strings.HasSuffix(host, ".local") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
			return nil
		}
		return fmt.Errorf("公网地址必须使用 https —— 客户端更新会以 root 替换程序，明文 HTTP 可被中间人劫持")
	default:
		return fmt.Errorf("面板地址只支持 http 或 https")
	}
}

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
	// 刻意不设置 User=：Agent 的自更新要以自身权限替换二进制并调用
	// systemctl restart，卸载时要删除服务文件；降权到普通用户会让这两个
	// 核心能力直接失效（需要额外的 root helper，收益与复杂度不成正比）。
	// 因此这里只收紧「凭据不落服务文件」这一条：Token 走 0600 的环境文件，
	// 服务文件本身 0644 且不含任何秘密。详见 README「权限说明」。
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
const installCmdTmpl = `A=$(uname -m);case "$A" in x86_64|amd64)A=amd64;;aarch64|arm64)A=arm64;;*)echo "不支持的架构: $A (仅支持 x86_64 / aarch64)";exit 1;;esac;rm -f monitor;curl -fL -o monitor "__SERVER__/api/download?arch=$A" && chmod +x monitor && ./monitor -mode install -server '__SERVER__' -token '__TOKEN__' -id '__ID__'`

// shellEscape 对单引号内的参数做转义（模板已自带外层单引号）
func shellEscape(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

// installCommand 把模板渲染成可直接粘贴执行的一条命令。
// 公网 HTTP 地址会被拒绝：安装命令会以 root 在目标机执行，
// 且后续更新下载的二进制同样以 root 替换自身。
func installCommand(serverURL, token, id string) (string, error) {
	if err := validateServerURL(serverURL); err != nil {
		return "", err
	}
	return strings.NewReplacer(
		"__SERVER__", shellEscape(strings.TrimRight(serverURL, "/")),
		"__TOKEN__", shellEscape(token),
		"__ID__", shellEscape(id),
	).Replace(installCmdTmpl), nil
}

// ================= 服务端 =================
