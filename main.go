package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
)

func printVersion() {
	fmt.Printf("Hub Monitor %s\ncommit: %s\nbuilt:  %s\nplatform: %s/%s\n",
		displayVersion(), BuildCommit, BuildTime, runtime.GOOS, runtime.GOARCH)
}

func main() {
	// -v / --version 必须在 flag.Parse 之前处理：flag 包遇到未注册的 -v
	// 会直接打印用法并 os.Exit(2)，写在 mode 分支里的 "-v" 永远走不到。
	// 只看第一个参数：否则 `-token -v` 这类取值会被误判成版本请求。
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-v", "--version", "-version":
			printVersion()
			return
		}
	}

	mode := flag.String("mode", "server", "Mode")
	port := flag.String("port", "8080", "Port")
	sAddr := flag.String("server", "http://localhost:8080", "Agent Server")
	tkn := flag.String("token", "", "Agent Token")
	aid := flag.String("id", "", "Agent ID")

	flag.Parse()

	if *mode == "agent" {
		// 优先用命令行参数；安装脚本改为通过 0600 凭据文件注入环境变量，
		// 避免 Token 出现在 ps / systemd 服务文件里
		if *tkn == "" {
			*tkn = strings.TrimSpace(os.Getenv("MONITOR_TOKEN"))
		}
		if *tkn == "" || *aid == "" {
			panic("Agent need -token and -id (or MONITOR_TOKEN)")
		}
		runAgent(*sAddr, *tkn, *aid)
	} else if *mode == "install" {
		installAgent(*sAddr, *tkn, *aid)
	} else if *mode == "version" {
		printVersion()
	} else {
		runServer(*port)
	}
}
