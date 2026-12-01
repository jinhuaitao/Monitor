# ⚡ Hub Monitor

Hub Monitor 是一款基于 Go + Gin + GORM 开发的轻量级、高性能服务器监控系统。专为极简主义者设计,无需复杂的环境依赖,单文件即可运行。

集成了实时状态监控、网络延迟 Ping 检测、Telegram/Webhook 告警以及现代化的“毛玻璃”UI 设计,助您轻松掌控所有基础设施。

## ✨ 核心特性

- **轻量级架构**:基于 Go 语言编写,编译后仅需一个二进制文件,内存占用极低。
- **现代化 UI**:内置 Glassmorphism(毛玻璃)风格仪表盘,支持浅色/深色模式自动切换;浏览器可“添加到主屏幕”以 PWA 独立窗口运行。
- **实时监控**
  - 系统资源:CPU、内存、硬盘使用率
  - 机器详情:系统负载(1/5/15m)、进程数、各磁盘分区、网卡地址与流量、TCP 连接状态分布、主机名/内核/时区
  - 负载告警:按每核负载比判定，不同核数机器统一口径
  - 网络流量:实时上传/下载速率、总流量统计
  - 连通性:支持自定义目标(ICMP Ping / TCP Ping)检测网络延迟
- **一键接入**:服务端自动生成 Agent 安装命令,支持 Linux(Systemd)和 Alpine(OpenRC)一键安装/卸载。Token 存放于 0600 凭据文件而非明文服务文件，Agent 支持 SIGTERM 优雅退出并上报最终心跳。**新节点默认使用独立 Token**，身份由凭据反查，请求体自报的节点 ID 不再可信；历史节点可在节点详情里点「独立凭据」平滑迁移。
- **灵活告警**:支持 Telegram Bot 与通用 Webhook(钉钉、飞书、Discord、Slack 等);覆盖节点离线/恢复与 CPU、内存、磁盘阈值,支持冷却窗口、维护模式与告警静音,全部告警落库可回溯。
- **运维安全**:管理员操作审计日志、登录失败按来源 IP 限流（支持 `TRUSTED_PROXIES` 还原反向代理后的真实来源）、bcrypt 密码存储、会话版本控制、每节点独立通信凭据。
- **零依赖**:默认使用 SQLite 数据库,无需安装 MySQL 或 Redis,开箱即用。前端资源经 gzip 预压缩后随二进制下发,不引用任何外部 CDN 或字体,断网/内网环境首屏无阻塞。
- **在线更新**:面板自更新与客户端批量更新下发;发布包附带 SHA256 时逐字节比对,下载后强制 ELF 架构体检;面板后台自动同步客户端(启动约 2 分钟首轮、每 6 小时检查),更新任务进度可实时查看。
- **个性化**:支持自定义背景图片、Bing 每日壁纸、卡片透明度及模糊度调节。
- **专业控制台**:侧边导航 + 9 个工作区（概览 / 节点 / 分析 / 告警 / 事件 / 监控目标 / SLA / 健康诊断 / 系统设置），支持 ⌘K 命令面板、节点详情抽屉、卡片/表格/紧凑三视图。
- **可用性 SLA**:逐分钟在线状态采样，统计 24h / 7d / 30d 可用率；点击节点展开 90 格在线状态图（绿=正常 / 红=异常 / 灰=无数据），支持时间范围切换与悬停查看采样明细。
- **节点维护模式**:按节点开关维护状态，期间抑制告警；可按来源 IP 临时静默登录失败锁定。
- **统一事件流**:告警、关键操作、节点状态合并成一条时间线，排查无需来回切页。
- **目标可用性监测**:独立监控目标工作区，记录成功与失败样本，统计成功率、平均与 P95 延迟；支持常用模板、批量导入导出、启停与分组。Agent 真正执行启停与自定义超时配置，老配置自动兼容。
- **目标不可达告警**:基于去重后的真实探测统计连续失败次数，达到阈值触发告警、恢复时自动通知，可配置阈值并纳入审计。
- **多协议探测**:监控目标支持 ICMP、TCP、HTTP、HTTPS 四种类型；HTTP(S) 可指定期望状态码与 TLS 校验策略；添加前可在面板即时测试连通性。
- **采集频率下发**:心跳间隔与目标探测间隔由面板统一配置，Agent 在下一个心跳自动应用，无需重装。
- **告警静默**:按节点/告警类型临时静默（1 分钟 ~ 7 天），到期自动恢复，与节点维护模式互补。

## 🏗️ 代码结构

按"一个文件一个职责"组织，入口极薄、领域分模块：

**入口与基础设施**

| 文件 | 职责 |
| --- | --- |
| `main.go` | 仅入口：命令行解析与运行模式分发（server / agent / install / version） |
| `middleware.go` | 访问日志（跳过心跳）、请求体上限、可信代理解析、安全响应头 |
| `models.go` | 全部数据模型：Node / SystemStatus / MonitorHistory / PingTargetConfig（含老配置向后兼容解析） |
| `config.go` | 全局配置：内存态配置、数据库持久化、会话密钥、Token 校验 |
| `routes.go` | 服务端路由装配（runServer）：Agent 协议、下载分发、公开页面 |
| `dashboard.go` | 控制台页面渲染（Go 模板 + CFG 配置注入） |
| `auth.go` | 鉴权中间件、密码哈希（bcrypt）、登录会话校验 |
| `ui.go` | `go:embed` 声明：HTML/CSS/JS 编译期嵌入二进制 |
| `install.go` | Agent 安装：Systemd / OpenRC、0600 凭据文件、安装命令模板 |

**领域模块**

| 文件 | 职责 |
| --- | --- |
| `alert.go` | 告警规则引擎、状态机、通知通道与投递日志 |
| `admin.go` | 审计、登录限流、账号安全、系统信息、数据管理、后台维护 |
| `agent_runner.go` | Agent 端运行时：上报循环、优雅退出、机器信息采集、execPing |
| `update.go` | 版本检查、面板自更新、客户端批量更新 |
| `api_extra.go` | 首页聚合指标 |
| `analytics.go` | 历史聚合、SLA 统计、在线状态采样 |
| `events.go` | 统一事件流、告警批量确认 |
| `targets.go` | 目标可用性聚合、失败采样去重写库、分位数、连通性测试 |
| `probe.go` | 探测原语（ICMP/TCP/HTTP/HTTPS），面板与 Agent 共用 |
| `silence.go` | 告警静默规则 |
| `diagnostics.go` | 系统健康自检 |
| `pwa.go` | PWA manifest / Service Worker / 运行时图标 |
| `core_test.go` | 单元测试（版本比较、健康评分、输入清洗、token 比较、静默规则、IPv6 探测等） |
| `fixes_test.go` | 安全与性能回归（可信代理、每节点凭据、游客脱敏、上报上限、SQL 分桶） |

**前端（`assets/web/`，HTML/CSS/JS 三分离）**

| 文件 | 职责 |
| --- | --- |
| `index.html` | 页面结构 + Go 模板变量 + CFG 配置注入（内联） |
| `app.css` | 全部样式 |
| `app.js` | 全部交互逻辑（读取 `window.CFG`） |
| `login.html` | 登录页（体量小，保持内联） |

> 前端已按职责拆分为独立文件，通过 `go:embed` 在编译期嵌入二进制 —— **部署方式完全不变**，仍是单文件；静态资源经 `/assets/app.js`、`/assets/app.css` 下发并带缓存头。

## 🚀 快速部署

### 方式一:一键脚本(推荐)

```bash
curl -o install.sh https://raw.githubusercontent.com/jinhuaitao/Monitor/master/install.sh \
  && chmod +x install.sh && sudo ./install.sh
```

脚本会自动识别 Systemd / OpenRC,完成二进制下载、SHA256 校验、服务注册与开机自启;并支持卸载、启停、状态查看等菜单操作。

### 方式二:Docker

```bash
git clone https://github.com/jinhuaitao/Monitor.git && cd Monitor
docker build --build-arg VERSION=$(git describe --tags --always) -t hub-monitor .
docker run -d --name monitor \
  -p 8080:8080 \
  -v monitor-data:/app \
  --restart unless-stopped \
  hub-monitor
```

> 数据(含 SQLite 数据库、Agent 二进制缓存)持久化在 `/app` 卷中;容器内以非 root 用户运行,并内置 `/healthz` 健康检查。
>
> ⚠️ **务必挂载卷**。`docker run` 时如果漏了 `-v monitor-data:/app`，数据库会写在容器可写层，
> 容器一重建就丢失——包括会话密钥，表现为「重启后自动退出、要重新登录」。

### 会话密钥持久化

登录 Cookie 用密钥签名，密钥变化会让所有会话立即失效。默认密钥存在数据库的 `session_key` 配置项里，
只要数据库持久化，重启面板就不会掉登录。容器编排场景建议显式注入固定密钥：

```bash
# 环境变量（hex 编码，至少 32 字节）
export SESSION_KEY=$(openssl rand -hex 32)

# 或用 secret 文件（Docker/K8s 挂载）
export SESSION_KEY_FILE=/run/secrets/monitor_session_key
```

两者优先级高于数据库，即使数据库重建，只要密钥不变，已登录 Cookie 仍有效。

### 反向代理与真实来源 IP

面板按来源 IP 做登录失败限流，并把来源写进审计日志。如果前面有 Nginx / Caddy，
TCP 对端永远是代理地址 —— 不声明可信代理时所有人共用一个计数桶：任意一人失败 5 次，
全体管理员一起被锁 10 分钟，审计里的 IP 也全是 `127.0.0.1`。

```bash
# 只填代理自己的地址（多个用逗号分隔，支持 CIDR）
export TRUSTED_PROXIES=127.0.0.1,10.0.0.0/8
```

只有来自这些地址的请求，其 `X-Forwarded-For` 才会被采信；其余请求仍按 TCP 对端识别，
因此无法通过伪造请求头绕过限流。未配置时保持严格模式（不信任任何代理头）。
「健康诊断」页会在「未声明代理、但来源是内网/环回地址」时给出提示。

首次访问 `http://<服务器IP>:8080` 会进入初始化页面,创建管理员账号即可使用。

## 🖥️ 客户端接入(Agent)

无需手动编译 Agent,面板内置一键安装:

> 🔒 **安全要求**：面板公网地址必须是 `https://`。Agent 更新会以 root 替换自身，明文 HTTP 下更新包与校验和可能被同时篡改；仅 `localhost` 与 RFC1918 内网地址允许 `http://`（离线部署场景）。安装命令中的 Token / 地址 / ID 均按 shell 单引号规则转义。

1. 登录 Hub Monitor 面板;
2. 点击右上角 **⚙️ 系统管理**;
3. 进入 **➕ 添加节点** 选项卡;
4. 输入节点名称(例如:香港-阿里云),点击 **生成并复制命令**;
5. 在被监控的 VPS 上粘贴并运行该命令。

安装命令会自动探测目标机架构(amd64 / arm64)并下载对应二进制,自动适配 Systemd(Debian/Ubuntu/CentOS)或 OpenRC(Alpine)配置开机自启。

### 节点通信凭据

新节点创建时会生成一份**独立 Token**，写进安装命令并落到目标机的
`/etc/monitor-agent.env`（0600）。面板按 Token 反查节点身份，请求体里的 `agent_id`
只用于一致性校验 —— 单个节点被拿下也无法冒充其他节点、伪造他人数据。

升级前安装的历史节点没有独立 Token，仍沿用全局 Token（兼容路径）。迁移方式：
节点详情 →「独立凭据」→ 复制新命令并在目标机重跑。**重装前旧 Agent 会被拒绝**，
这是有意的：一旦启用独立凭据，全局 Token 就不能再代表这个节点。

### 权限说明

Agent 以 root 运行，这是**有意为之**：自更新需要以自身权限替换二进制并调用
`systemctl restart`，卸载需要删除服务文件。降到普通用户会让这两个核心能力失效，
而引入 root helper 的复杂度与收益不成正比。当前能做的收窄已经做了：
Token 只存在于 0600 的 `/etc/monitor-agent.env`，服务文件（0644）不含任何凭据；
面板侧则以「每节点独立 Token」把单个节点失陷的影响限制在它自己身上。

## ⚙️ 常见问题与配置

### 1. 如何配置告警?

进入 **系统管理 → 🔔 告警通知**:

- **Telegram**:填写 Bot Token 和 Chat ID;
- **Webhook**:填写钉钉/飞书/Discord/Slack 的 Webhook 地址并选择对应消息格式;
- 在 **告警规则** 中可配置离线判定时长、阈值(CPU/内存/磁盘)、重复提醒冷却,并可查看、导出与清理告警历史;
- 配置完成后点击“发送测试”验证通道连通性。

### 2. 如何修改主题?

- 点击右上角 ⚙️ 图标切换日间/夜间模式;
- 进入 **系统管理 → 🎨 外观设置**:背景(默认渐变 / Bing 每日壁纸 / 自定义图片 URL)、卡片透明度、模糊度与内边距均可调节。

### 3. 数据存在哪里?

所有数据存储在运行目录下的 `monitor.db`(SQLite)文件中,备份该文件即可。面板也提供 **系统管理 → 🗄️ 数据管理**:在线一致性备份(VACUUM INTO + 自动校验)、CSV/JSON 导出与保留策略清理。

### 4. 如何升级?

进入 **系统管理 → 🔄 版本更新**:

- **面板自更新**:下载新版二进制,ELF 体检(发布包附 SHA256 时一并校验)通过后替换自身并重启,页面实时显示下载/安装进度与失败原因(Docker 环境请改用 `docker compose pull && up -d`);
- **客户端更新**:面板后台自动同步各架构客户端二进制（启动后约 2 分钟首轮，之后每 6 小时检查，版本无变化不重复下载），再向单个或全部节点一键下发更新指令。

## 🛠️ 开发构建

```bash
# 运行单元测试（覆盖版本比较、健康评分、输入清洗、token 比较、静默规则、IPv6 探测等）
go test ./...

# 构建
go build -trimpath \
  -ldflags "-s -w -X main.BuildVersion=v1.x.x -X main.BuildCommit=$(git rev-parse --short HEAD) -X main.BuildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -o monitor .
```

## 📄 License

开源免费,按原样提供。
