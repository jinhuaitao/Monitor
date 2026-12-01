# ⚡ Hub Monitor

<p>
  <img src="https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go&logoColor=white" alt="Go">
  <img src="https://img.shields.io/badge/SQLite-单文件-003B57?logo=sqlite&logoColor=white" alt="SQLite">
  <img src="https://img.shields.io/badge/依赖-零-4f46e5" alt="零依赖">
  <a href="https://github.com/jinhuaitao/Monitor/actions/workflows/build.yml">
    <img src="https://github.com/jinhuaitao/Monitor/actions/workflows/build.yml/badge.svg" alt="Build">
  </a>
</p>

**一个二进制，就是服务端 + Agent。** Go + Gin + GORM + SQLite，无外部依赖，`scp` 上去就能跑。

> 实时看板 · 多协议探测 · 可用性 SLA · 告警直达 Telegram/Webhook · 自带更新通道

## ✨ 能力

| 模块 | 说明 |
| --- | --- |
| **实时** | CPU · 内存 · 磁盘 · 流量 · 负载 · 进程 · 分区 · 网卡 · TCP 状态 |
| **探测** | ICMP / TCP / HTTP(S)，成功率 + 平均与 P95 延迟，连续失败告警 |
| **可用性** | 逐分钟采样，24h / 7d / 30d SLA，90 格在线状态条 |
| **告警** | 离线 · 阈值 · 负载 · 目标不可达；冷却、静默、维护模式，全量落库可回溯 |
| **通知** | Telegram · 钉钉 · 飞书 · Discord · Slack · 通用 Webhook |
| **安全** | bcrypt · 登录限流 · 操作审计 · 每节点独立 Token · Cookie 按请求判定 Secure |
| **运维** | 面板自更新 + 客户端批量下发（SHA256 + ELF 体检）· 在线备份 · 统一事件流 |
| **体验** | 毛玻璃 UI · 明暗主题 · PWA 安装 · ⌘K 命令面板 · 卡片/表格/紧凑三视图 |

## 🚀 部署

**一键脚本**（自动识别 Systemd / OpenRC，含 SHA256 校验与开机自启）

```bash
curl -o install.sh https://raw.githubusercontent.com/jinhuaitao/Monitor/master/install.sh \
  && chmod +x install.sh && sudo ./install.sh
```

**Docker**（务必挂载 `/app`，否则数据库与会话密钥随容器重建丢失）

```bash
docker build -t hub-monitor . && docker run -d --name monitor \
  -p 8080:8080 -v monitor-data:/app --restart unless-stopped hub-monitor
```

**源码**

```bash
go build -trimpath -o monitor . && ./monitor -mode server -port 8080
```

打开 `http://<IP>:8080`，创建管理员即可。

## 🖥️ 接入节点

1. 登录面板 → **⚙️ 系统管理** → **➕ 添加节点**
2. 填个名字，复制生成的命令
3. 在目标机粘贴执行 —— 自动识别 amd64/arm64 与 Systemd/OpenRC

新节点默认持有**独立 Token**（落在 `/etc/monitor-agent.env`，0600），面板按凭据反查身份，单个节点失陷也无法冒充他人。Agent 以 root 运行是刻意为之：自更新要替换自身并重启服务。

## ⚙️ 配置速查

| 场景 / 想做的事 | 做法 |
| --- | --- |
| 反向代理 | `TRUSTED_PROXIES=127.0.0.1,10.0.0.0/8`，否则限流会「一人失败、全员锁定」 |
| 容器编排 | 固定注入 `SESSION_KEY`（或 `SESSION_KEY_FILE`），重启不掉登录 |
| 公网访问 | 面板地址填 `https://`，否则 Agent 更新通道拒绝明文下载 |
| 数据备份 | 全部数据在运行目录的 `monitor.db`；面板内「数据管理」支持在线备份与 CSV/JSON 导出 |
| 升级 | 系统管理 → 版本更新（Docker 请 `docker compose pull && up -d`） |
| 配告警 | 系统管理 → 告警通知，填 Telegram / Webhook 后点「发送测试」 |

更多排障线索在面板内的 **健康诊断** 页（数据库完整性、磁盘、告警通道、客户端缓存、代理、配置持久化）。

## 🏗️ 代码结构

| 模块 | 文件 |
| --- | --- |
| 入口 | `main.go` `routes.go` `middleware.go` `ui.go` `dashboard.go` |
| 数据 | `models.go` `config.go` `auth.go` |
| 监控 | `agent_runner.go` `probe.go` `targets.go` `analytics.go` `api_extra.go` |
| 告警 | `alert.go` `silence.go` `events.go` `diagnostics.go` |
| 运维 | `admin.go` `update.go` `install.go` `pwa.go` `version.go` |
| 测试 | `core_test.go` `fixes_test.go` `hardening_test.go`（54 用例） |
| 前端 | `assets/web/`：`index.html` `app.js` `app.css` `guest.*` `login.html` |

前端经 `go:embed` 编进二进制，部署仍是单文件；静态资源 gzip 预压缩 + ETag，不引用任何外部 CDN。

## 🛠️ 开发

```bash
go test ./...        # 单元 + 安全/性能回归 + 加固回归
go test -race ./...
```

需要 Go **1.23+**，依赖全为纯 Go，`CGO_ENABLED=0` 即可静态编译（musl / glibc 通用）。

## 📄 License

开源免费，按原样提供。
