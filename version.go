package main

import (
	"runtime/debug"
	"strings"
)

// 构建期通过 -ldflags "-X main.BuildVersion=xxx" 注入（CI / Docker 均已接线）。
// 未注入时自动从 Go 工具链的 VCS 构建信息中提取版本（见 displayVersion），
// 保证本地直接 go build 也能在界面上看到真实版本号，而不是空洞的 "dev"。
var (
	BuildVersion = "dev"
	BuildCommit  = "unknown"
	BuildTime    = "unknown"
)

// displayVersion 统一展示格式。
// 优先级：ldflags 注入 > git VCS 信息（日期-短哈希，与 CI 版本同款格式）> "dev"
func displayVersion() string {
	if BuildVersion != "" && BuildVersion != "dev" {
		return BuildVersion
	}
	if v, ok := vcsVersion(); ok {
		return v
	}
	return "dev"
}

// vcsVersion 读取 go build 自动烙印的版本控制信息。
// 在 git 仓库内构建时（Go 1.18+），二进制自带 vcs.revision / vcs.time，
// 无需任何额外构建参数 —— 这正是本地构建版本号的来源。
func vcsVersion() (string, bool) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", false
	}
	var rev, t string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.time":
			t = s.Value
		}
	}
	if len(rev) < 7 {
		return "", false
	}
	rev = rev[:7]
	if len(t) >= 10 {
		// "2026-11-30T00:01:02Z" → "2026.11.30"，与 CI 的日期-哈希格式一致
		t = strings.ReplaceAll(t[:10], "-", ".")
	} else {
		t = ""
	}
	if t != "" {
		return t + "-" + rev, true
	}
	return rev, true
}
