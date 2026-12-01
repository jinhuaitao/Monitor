package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ================= 更新子系统 =================
//
// 1. 检查更新：拉取 GitHub Release（支持加速镜像），比对本地版本
// 2. 面板自更新：下载对应架构的二进制 -> 校验 -> 替换自身 -> 重启服务
// 3. 客户端更新：面板预下载各架构 Agent 二进制 -> 通过心跳下发更新指令 -> Agent 自更新

const (
	defaultRepo   = "jinhuaitao/Monitor"
	agentDirName  = "agents"
	binaryPrefix  = "monitor-linux-"
	supportedArch = "amd64,arm64"
)

// ReleaseAsset 发布资源
type ReleaseAsset struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"url"`
	SHA  string `json:"sha"`
}

// ReleaseInfo 远端版本信息
type ReleaseInfo struct {
	Version     string         `json:"version"`
	Tag         string         `json:"tag"`
	PublishedAt string         `json:"published_at"`
	Notes       string         `json:"notes"`
	URL         string         `json:"url"`
	Assets      []ReleaseAsset `json:"assets"`
}

// UpdateTaskState 更新任务状态（供前端轮询）
type UpdateTaskState struct {
	Busy    bool   `json:"busy"`
	Stage   string `json:"stage"`
	Percent int    `json:"percent"`
	Error   string `json:"error"`
	Done    bool   `json:"done"`
	Message string `json:"message"`
}

var updateState struct {
	sync.Mutex
	UpdateTaskState
	running bool // 任务锁：必须在启动 goroutine 之前原子获取，避免并发自更新/同步
}

// beginUpdateTask 原子申请任务锁。返回 false 时调用方必须立即退出。
func beginUpdateTask() bool {
	updateState.Lock()
	defer updateState.Unlock()
	if updateState.running {
		return false
	}
	updateState.running = true
	updateState.Busy = true
	updateState.Stage = "准备中"
	updateState.Percent = 0
	updateState.Error = ""
	updateState.Message = ""
	updateState.Done = false
	return true
}

// releaseUpdateTask 无论成功失败都释放锁（幂等）
func releaseUpdateTask() {
	updateState.Lock()
	updateState.running = false
	updateState.Busy = false
	updateState.Unlock()
}

func setUpdateState(stage string, percent int) {
	updateState.Lock()
	updateState.Busy = true
	updateState.Stage = stage
	updateState.Percent = percent
	updateState.Error = ""
	updateState.Message = ""
	updateState.Done = false
	updateState.Unlock()
}

func failUpdateState(msg string) {
	updateState.Lock()
	updateState.Busy = false
	updateState.Stage = "失败"
	updateState.Percent = 0
	updateState.Error = msg
	updateState.Message = ""
	updateState.Done = true
	updateState.running = false
	updateState.Unlock()
}

func doneUpdateState(msg string) {
	updateState.Lock()
	updateState.Busy = false
	updateState.Percent = 100
	updateState.Stage = "完成"
	updateState.Error = ""
	updateState.Message = msg
	updateState.Done = true
	updateState.running = false
	updateState.Unlock()
}

func getUpdateState() UpdateTaskState {
	updateState.Lock()
	defer updateState.Unlock()
	return updateState.UpdateTaskState
}

// agentSyncInfo 后台自动同步的可观测状态（面板显示"上次同步结果/下次检查"）
var agentSyncInfo struct {
	sync.RWMutex
	LastAt time.Time
	NextAt time.Time
	Result string
	Error  string
}

func recordAgentSync(err error, msg string) {
	agentSyncInfo.Lock()
	agentSyncInfo.LastAt = time.Now()
	agentSyncInfo.NextAt = time.Now().Add(6 * time.Hour)
	agentSyncInfo.Result, agentSyncInfo.Error = msg, ""
	if err != nil {
		agentSyncInfo.Error = err.Error()
	}
	agentSyncInfo.Unlock()
}

func getAgentSyncInfo() (lastAt, nextAt time.Time, result, errMsg string) {
	agentSyncInfo.RLock()
	defer agentSyncInfo.RUnlock()
	return agentSyncInfo.LastAt, agentSyncInfo.NextAt, agentSyncInfo.Result, agentSyncInfo.Error
}

// ================= 配置读取 =================

func getUpdateRepo() string {
	globalConfig.RLock()
	repo := globalConfig.UpdateRepo
	globalConfig.RUnlock()
	if repo == "" {
		return defaultRepo
	}
	if !validRepo(repo) {
		// 存量配置里可能是早期版本写进来的任意字符串，一律退回官方仓库，
		// 不要把一个畸形地址当成更新源去下载
		return defaultRepo
	}
	return repo
}

func getUpdateProxy() string {
	globalConfig.RLock()
	p := strings.TrimSpace(globalConfig.UpdateProxy)
	globalConfig.RUnlock()
	if !validProxy(p) {
		return ""
	}
	return p
}

func getRestartCmd() string {
	globalConfig.RLock()
	defer globalConfig.RUnlock()
	return strings.TrimSpace(globalConfig.RestartCmd)
}

func getAgentBundleVersion() string {
	globalConfig.RLock()
	defer globalConfig.RUnlock()
	return globalConfig.AgentBundleVersion
}

// ================= 更新源校验 =================
//
// 更新源是整个面板最敏感的一处配置：面板会把从该仓库下载到的二进制
// 原样下发给所有节点，节点收到后以 root 身份替换自身并重启。
// 因此「更新源」在效果上等价于一条对所有被控服务器的执行通道，
// 不能接受任意字符串 —— 至少要挡住畸形输入和非 https 的镜像。

// owner/repo 形态（GitHub 用户名与仓库名的合法字符集）
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,38}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func validRepo(s string) bool {
	return repoPattern.MatchString(strings.TrimSpace(s))
}

// validProxy 只接受 https 前缀：镜像会被直接拼在下载地址前面，
// 用 http 会让整条更新链降级成明文，等于把二进制交给中间人。
func validProxy(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return u.Scheme == "https" && u.Host != ""
}

// ELF 头中的机器类型
const (
	emX86_64  = 62  // EM_X86_64
	emAARCH64 = 183 // EM_AARCH64
)

// verifyBinary 在把二进制交出去之前做一次「它到底是不是能跑的程序」的体检。
//
// 为什么必须有这一步：面板会把自己缓存的这份文件下发给所有节点，
// 节点收到后直接替换自身并重启。如果放进来的是 GitHub 错误页、被截断的下载、
// 或者架构不对的二进制，后果不是「某个节点更新失败」，而是【所有】节点
// 一起起不来 —— 一次误判就是全站失联，且没法从面板上救回来。
//
// 校验 sha256 挡不住这类问题：sha256 来自同一个仓库，坏源配坏哈希，永远对得上。
func verifyBinary(path, arch string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return err
	}
	// 正常构建产物在 10MB 以上；1MB 以下基本可以断定是错误页或截断文件
	if st.Size() < 1<<20 {
		return fmt.Errorf("文件仅 %d 字节，不是完整的程序", st.Size())
	}

	var hdr [20]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return fmt.Errorf("读取文件头失败：%v", err)
	}
	if hdr[0] != 0x7f || hdr[1] != 'E' || hdr[2] != 'L' || hdr[3] != 'F' {
		return fmt.Errorf("不是 ELF 可执行文件（多半是错误页或损坏的下载）")
	}
	if hdr[4] != 2 { // EI_CLASS: 2 = 64 位
		return fmt.Errorf("不是 64 位 ELF")
	}
	want := uint16(emX86_64)
	if normalizeArch(arch) == "arm64" {
		want = emAARCH64
	}
	if got := binary.LittleEndian.Uint16(hdr[18:20]); got != want {
		return fmt.Errorf("架构不匹配：文件 machine=%d，期望 %s(%d)", got, normalizeArch(arch), want)
	}
	return nil
}

// ================= 网络工具 =================

// withProxy 为 GitHub 地址套上加速镜像前缀
func withProxy(rawURL string) string {
	p := getUpdateProxy()
	if p == "" {
		return rawURL
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p + rawURL
}

var ghClient = &http.Client{Timeout: 30 * time.Second}

// ghDownloadClient 专门用于下载二进制。
//
// ghClient 的 30 秒是「整个请求」的总超时，对几十 MB 的更新包来说太短：
// 在慢链路或加速镜像上，body 还没读完就会 context deadline exceeded，
// 表现为后台同步永远失败、自更新永远卡在「下载中」。
// 这里只约束连接与响应头，整体给 10 分钟，并把超时拆到 Transport 上。
var ghDownloadClient = &http.Client{
	Timeout: 10 * time.Minute,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 5 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	},
}

func ghGet(rawURL string) (*http.Response, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "HubMonitor-Updater")
	req.Header.Set("Accept", "*/*")
	return ghClient.Do(req)
}

func ghDownload(rawURL string) (*http.Response, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "HubMonitor-Updater")
	req.Header.Set("Accept", "*/*")
	return ghDownloadClient.Do(req)
}

func ghGetText(rawURL string) string {
	// 先走镜像，失败回退直连
	urls := []string{withProxy(rawURL)}
	if withProxy(rawURL) != rawURL {
		urls = append(urls, rawURL)
	}
	for _, u := range urls {
		resp, err := ghGet(u)
		if err != nil {
			continue
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			continue
		}
		return strings.TrimSpace(string(b))
	}
	return ""
}

// ================= 版本检查 =================

var releaseCache struct {
	sync.Mutex
	at   time.Time
	info *ReleaseInfo
	err  error
}

// cachedLatestRelease 带 5 分钟缓存，避免频繁请求 GitHub
func cachedLatestRelease(force bool) (*ReleaseInfo, error) {
	releaseCache.Lock()
	if !force && releaseCache.info != nil && time.Since(releaseCache.at) < 5*time.Minute {
		info, err := releaseCache.info, releaseCache.err
		releaseCache.Unlock()
		return info, err
	}
	releaseCache.Unlock()

	info, err := fetchLatestRelease()

	releaseCache.Lock()
	releaseCache.at = time.Now()
	releaseCache.info = info
	releaseCache.err = err
	releaseCache.Unlock()
	return info, err
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func fetchLatestRelease() (*ReleaseInfo, error) {
	repo := getUpdateRepo()
	apiURL := "https://api.github.com/repos/" + repo + "/releases/latest"

	body := ""
	lastErr := fmt.Errorf("未知错误")
	for _, u := range []string{withProxy(apiURL), apiURL} {
		resp, err := ghGet(u)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("GitHub 返回状态码 %d", resp.StatusCode)
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		body = string(b)
		break
	}
	if body == "" {
		return nil, fmt.Errorf("无法获取版本信息：%v（若在国内网络可在下方切换加速镜像）", lastErr)
	}

	var rel struct {
		TagName     string `json:"tag_name"`
		HTMLURL     string `json:"html_url"`
		PublishedAt string `json:"published_at"`
		Body        string `json:"body"`
		Assets      []struct {
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal([]byte(body), &rel); err != nil {
		return nil, fmt.Errorf("解析版本信息失败：%v", err)
	}

	info := &ReleaseInfo{
		Tag:         rel.TagName,
		URL:         rel.HTMLURL,
		PublishedAt: rel.PublishedAt,
		Notes:       truncateText(rel.Body, 600),
		Version:     rel.TagName,
	}
	for _, a := range rel.Assets {
		info.Assets = append(info.Assets, ReleaseAsset{
			Name: a.Name,
			Size: a.Size,
			URL:  a.BrowserDownloadURL, // 存直链，下载时再套镜像
		})
	}

	// 优先使用发布包中的 VERSION 文件（比 latest 标签更精确）
	if v := ghGetText("https://github.com/" + repo + "/releases/latest/download/VERSION"); v != "" {
		info.Version = firstLine(v)
	}

	// 读取 sha256 校验文件
	for i := range info.Assets {
		a := info.Assets[i]
		if !strings.HasSuffix(a.Name, ".sha256") {
			continue
		}
		base := strings.TrimSuffix(a.Name, ".sha256")
		if txt := ghGetText(a.URL); txt != "" {
			for j := range info.Assets {
				if info.Assets[j].Name == base {
					info.Assets[j].SHA = strings.Fields(txt)[0]
				}
			}
		}
	}
	return info, nil
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func truncateText(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func findAsset(info *ReleaseInfo, name string) *ReleaseAsset {
	if info == nil {
		return nil
	}
	for i := range info.Assets {
		if info.Assets[i].Name == name {
			return &info.Assets[i]
		}
	}
	return nil
}

// versionCore 抽取版本号中的数字部分：同时兼容 v1.2.3 与 2026.11.30-abc1234。
// 无法解析（自定义版本串）时返回 false，交由调用方按字符串处理。
func versionCore(s string) ([]int, bool) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "v"))
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return nil, false
	}
	parts := strings.Split(s, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// compareVersions 返回 1=远端更新，-1=远端更旧，0=同核或无法比较。
// 只比数字核心，构建号（-sha）差异由 hasUpdate 的字符串不等兜底。
func compareVersions(local, remote string) int {
	l, ok1 := versionCore(local)
	r, ok2 := versionCore(remote)
	if !ok1 || !ok2 {
		return 0
	}
	n := len(l)
	if len(r) > n {
		n = len(r)
	}
	for i := 0; i < n; i++ {
		lv, rv := 0, 0
		if i < len(l) {
			lv = l[i]
		}
		if i < len(r) {
			rv = r[i]
		}
		if rv > lv {
			return 1
		}
		if rv < lv {
			return -1
		}
	}
	return 0
}

// hasUpdate 判断远端是否比本地新。
// 关键：远端版本早于本地时返回 false —— 防止把错误更新源上的旧版本（含 Agent 二进制）
// 下发到整个集群。dev / unknown 等本地构建无从比较，仍允许更新。
func hasUpdate(local, remote string) bool {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return false
	}
	local = strings.TrimSpace(local)
	if local == "" || local == "dev" || local == "unknown" {
		return true
	}
	if local == remote {
		return false
	}
	if compareVersions(local, remote) < 0 {
		return false
	}
	return true
}

// ================= 下载 =================

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func downloadAsset(a *ReleaseAsset, dest string) error {
	// 先走镜像，失败自动回退直连
	urls := []string{withProxy(a.URL)}
	if withProxy(a.URL) != a.URL {
		urls = append(urls, a.URL)
	}

	var lastErr error
	for _, u := range urls {
		if err := tryDownload(u, dest, a.SHA); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("下载失败")
	}
	return lastErr
}

func tryDownload(url, dest, wantSHA string) error {
	resp, err := ghDownload(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	tmp := dest + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	h := sha256.New()
	// 体积上限：更新源（或其镜像）被劫持后可能返回超大数据或无限流，
	// 不设上限的话面板会一直写到磁盘撑爆为止。正常产物只有几十 MB。
	written, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxDownloadSize+1))
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if written == 0 {
		os.Remove(tmp)
		return fmt.Errorf("下载内容为空")
	}
	if written > maxDownloadSize {
		os.Remove(tmp)
		return fmt.Errorf("下载体积超过 %s 上限，疑似异常响应", humanSize(maxDownloadSize))
	}
	if wantSHA != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(got, wantSHA) {
			os.Remove(tmp)
			return fmt.Errorf("校验失败 (%s ≠ %s)", shortHash(got), shortHash(wantSHA))
		}
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		os.Remove(tmp) // 与其他失败分支一致，别把临时文件留在磁盘上
		return err
	}
	return os.Rename(tmp, dest)
}

// maxDownloadSize 单个更新包允许的最大体积（512 MiB）
const maxDownloadSize = 512 << 20

// shortHash 供报错信息展示用的截断；直接 s[:12] 在远端返回畸形短串时会 panic
func shortHash(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// ================= 自身路径 / 重启 =================

func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		p, _ = filepath.Abs(os.Args[0])
	}
	if real, err := filepath.EvalSymlinks(p); err == nil && real != "" {
		p = real
	}
	return p
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isDocker() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	return false
}

// detectServiceName 通过 init 脚本中记录的可执行文件路径反查真实服务名。
// 例如 /etc/init.d/monitor_server 中 command="/opt/monitor/monitor"，
// 或 /etc/systemd/system/xxx.service 中 ExecStart=/opt/monitor/monitor ...
// 这样即使用户自定义了服务名，重启命令也不会猜错（猜错会导致 nohup 兜底再拉一个实例、抢占端口）。
func detectServiceName(target string, fallbacks ...string) string {
	scan := func(dir, suffix string) string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return ""
		}
		for _, e := range entries {
			name := e.Name()
			if suffix != "" && !strings.HasSuffix(name, suffix) {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue // 目录或不可读文件
			}
			if strings.Contains(string(b), target) {
				return strings.TrimSuffix(name, suffix)
			}
		}
		return ""
	}
	if svc := scan("/etc/systemd/system", ".service"); svc != "" {
		return svc
	}
	if svc := scan("/etc/init.d", ""); svc != "" {
		return svc
	}
	for _, f := range fallbacks {
		if f != "" {
			return f
		}
	}
	return ""
}

// buildRestartLine 生成更新后的重启命令
func buildRestartLine(target, fallbackService string) string {
	if custom := getRestartCmd(); custom != "" {
		return custom
	}
	args := make([]string, 0, len(os.Args))
	for _, a := range os.Args[1:] {
		args = append(args, shellQuote(a))
	}
	argLine := strings.Join(args, " ")

	parts := make([]string, 0, 3)
	if svc := detectServiceName(target, fallbackService); svc != "" {
		parts = append(parts,
			fmt.Sprintf("systemctl restart %s >/dev/null 2>&1", shellQuote(svc)),
			fmt.Sprintf("rc-service %s restart >/dev/null 2>&1", shellQuote(svc)))
	}
	// 最后兜底：直接以后台方式拉起（日志写入 /tmp/monitor.log 便于排查）
	parts = append(parts, fmt.Sprintf("(nohup %s %s >>/tmp/monitor.log 2>&1 &)", shellQuote(target), argLine))
	return strings.Join(parts, " || ")
}

// applyUpdateAndRestart 用新二进制替换自身并重启（脚本会脱离父进程执行）
//
// 时序说明：调用方随即退出进程，脚本等待 3 秒确保旧进程已释放端口，
// 再替换二进制并拉起服务，避免新旧实例抢占监听端口。
func applyUpdateAndRestart(newPath, target, serviceName string) error {
	wd, _ := os.Getwd()
	// 只做 mv，不再先 rm：
	// 新文件与目标是同目录，rename 本身是原子的，运行中的旧进程会继续持有
	// 已删除的 inode 直到退出。先 rm 再 mv 反而制造了一段「二进制不存在」的
	// 窗口 —— 如果此时 mv 失败（磁盘满、权限变更），服务就再也起不来了。
	script := "#!/bin/sh\n" +
		"sleep 3\n" +
		"mv -f " + shellQuote(newPath) + " " + shellQuote(target) + "\n" +
		"chmod 755 " + shellQuote(target) + "\n" +
		"cd " + shellQuote(wd) + "\n" +
		buildRestartLine(target, serviceName) + "\n" +
		"rm -f \"$0\"\n"

	// CreateTemp 用 O_EXCL + 随机名创建，避免可预测的 PID 路径被符号链接劫持
	f, err := os.CreateTemp("", "monitor-upd-*.sh")
	if err != nil {
		return err
	}
	sp := f.Name()
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		os.Remove(sp)
		return err
	}
	f.Close()
	if err := os.Chmod(sp, 0700); err != nil {
		os.Remove(sp)
		return err
	}

	cmd := exec.Command("/bin/sh", sp)
	cmd.Dir = wd
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		// 某些环境没有 /bin/sh 权限时回退直接执行
		cmd = exec.Command("sh", sp)
		if err2 := cmd.Start(); err2 != nil {
			return err
		}
	}
	return nil
}

// ================= 面板自更新 =================

func archOfSelf() string {
	switch runtime.GOARCH {
	case "amd64", "386":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	}
	return runtime.GOARCH
}

// startServerUpdate 异步执行面板自更新
func startServerUpdate() bool {
	if !beginUpdateTask() {
		return false
	}
	go func() {
		setUpdateState("获取版本信息", 5)
		rel, err := fetchLatestRelease()
		if err != nil {
			failUpdateState(err.Error())
			return
		}
		// 用展示版本而非原始 BuildVersion（本地构建是 "dev"，会导致永远提示有更新）
		if !hasUpdate(displayVersion(), rel.Version) {
			doneUpdateState("当前已是最新版本 " + rel.Version)
			return
		}
		if runtime.GOOS != "linux" {
			failUpdateState("在线自更新仅支持 Linux 运行环境")
			return
		}
		if isDocker() {
			failUpdateState("检测到 Docker 运行环境，请通过拉取新镜像完成升级（docker compose pull && up -d）")
			return
		}

		asset := findAsset(rel, binaryPrefix+archOfSelf())
		if asset == nil {
			failUpdateState("未找到适用于 " + archOfSelf() + " 的发布资源")
			return
		}

		target := selfPath()
		// 提前校验目录可写，避免下载完成后才发现无法替换
		if f, err := os.CreateTemp(filepath.Dir(target), ".hm-wtest"); err != nil {
			failUpdateState("面板所在目录不可写，请使用 root 或调整文件权限后重试")
			return
		} else {
			f.Close()
			os.Remove(f.Name())
		}

		setUpdateState("下载新版本", 20)
		tmp := target + ".update"
		os.Remove(tmp)
		if err := downloadAsset(asset, tmp); err != nil {
			os.Remove(tmp)
			failUpdateState("下载失败：" + err.Error())
			return
		}
		// 这一步替换的是面板自身：文件不对就等于把自己弄下线，
		// 而且没有面板可用来自救，所以体检不能省。
		if err := verifyBinary(tmp, archOfSelf()); err != nil {
			os.Remove(tmp)
			failUpdateState("新版本文件校验失败：" + err.Error())
			return
		}

		setUpdateState("安装并重启", 85)
		if err := applyUpdateAndRestart(tmp, target, "monitor_server"); err != nil {
			os.Remove(tmp)
			failUpdateState("安装失败：" + err.Error())
			return
		}
		doneUpdateState("更新完成，面板正在重启…")
		// 留一点时间让 HTTP 响应返回，然后退出等待服务管理器拉起
		time.Sleep(2 * time.Second)
		os.Exit(0)
	}()
	return true
}

// ================= 客户端 (Agent) 更新 =================

func agentBinaryPath(arch string) string {
	return filepath.Join(agentDirName, binaryPrefix+normalizeArch(arch))
}

func normalizeArch(arch string) string {
	switch strings.ToLower(arch) {
	case "x86_64", "amd64", "x64":
		return "amd64"
	case "aarch64", "arm64", "armv8":
		return "arm64"
	}
	return strings.ToLower(arch)
}

func cachedArchList() []string {
	var list []string
	for _, a := range strings.Split(supportedArch, ",") {
		if _, err := os.Stat(agentBinaryPath(a)); err == nil {
			list = append(list, a)
		}
	}
	return list
}

// ensureSelfAgentCache 把面板自身放进对应架构的客户端缓存目录。
//
// 背景：面板刚部署时后台同步还没跑（首轮延迟 2 分钟），同架构节点的安装
// 命令会拿不到二进制。早期用「arch == runtime.GOARCH 就把自己发出去」兜底，
// 但那让 /api/download 变成了一条匿名下载服务端程序的通道。
// 现在把兜底从「接口里」挪到「启动时」：分发改走统一的缓存路径，
// 接口只需要认识 agents/ 目录，语义干净，也不再泄漏面板本体。
//
// 只在 Linux 上做：面板也可能在 macOS 上本地跑，那里的二进制不能给 Linux 节点。
func ensureSelfAgentCache() {
	if runtime.GOOS != "linux" {
		return
	}
	dest := agentBinaryPath(runtime.GOARCH)
	if fileExists(dest) {
		return // 已有同步下来的版本，优先用它（可能是更新的 Release）
	}
	self := selfPath()
	if !fileExists(self) {
		return
	}
	if err := os.MkdirAll(agentDirName, 0755); err != nil {
		log.Printf("[agent-cache] 创建缓存目录失败: %v", err)
		return
	}
	src, err := os.Open(self)
	if err != nil {
		log.Printf("[agent-cache] 读取自身失败: %v", err)
		return
	}
	defer src.Close()

	// 先写临时文件再 rename：并发的安装请求要么看到旧文件、要么看到完整的新文件，
	// 不会读到拷到一半的二进制。
	tmp := dest + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		log.Printf("[agent-cache] 写入缓存失败: %v", err)
		return
	}
	_, copyErr := io.Copy(out, src)
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		os.Remove(tmp)
		log.Printf("[agent-cache] 复制自身失败: %v", copyErr)
		return
	}
	// 与下载回来的包走同一套体检：架构不符的文件绝对不能进缓存目录
	if err := verifyBinary(tmp, runtime.GOARCH); err != nil {
		os.Remove(tmp)
		log.Printf("[agent-cache] 自身二进制体检未通过，跳过缓存: %v", err)
		return
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		log.Printf("[agent-cache] 落盘失败: %v", err)
		return
	}
	log.Printf("[agent-cache] 已把面板自身缓存为 %s 客户端程序", runtime.GOARCH)
}

// startAgentSync 预下载各架构 Agent 二进制到面板本地
func startAgentSync() bool {
	if !beginUpdateTask() {
		return false
	}
	go func() {
		setUpdateState("获取版本信息", 5)
		rel, err := fetchLatestRelease()
		if err != nil {
			failUpdateState(err.Error())
			recordAgentSync(err, "")
			return
		}
		os.MkdirAll(agentDirName, 0755)

		total := strings.Split(supportedArch, ",")
		ok := 0
		lastErr := ""
		for i, arch := range total {
			setUpdateState("下载 "+arch+" 客户端", 10+70*i/len(total))
			asset := findAsset(rel, binaryPrefix+arch)
			if asset == nil {
				lastErr = "发布资源中缺少 " + binaryPrefix + arch
				continue
			}
			dest := agentBinaryPath(arch)
			os.Remove(dest + ".tmp")
			if err := downloadAsset(asset, dest); err != nil {
				lastErr = "下载 " + arch + " 失败：" + err.Error()
				continue
			}
			// 体检通过才留在本地缓存：这份文件随后会被推给所有节点，
			// 坏文件必须挡在这里，而不是等节点替换自身之后才发现。
			if err := verifyBinary(dest, arch); err != nil {
				os.Remove(dest)
				lastErr = arch + " 客户端校验失败：" + err.Error()
				continue
			}
			ok++
		}
		if ok == 0 {
			msg := "未下载到任何可用的客户端二进制，请检查网络或更换加速镜像"
			if lastErr != "" {
				msg += "（" + lastErr + "）"
			}
			failUpdateState(msg)
			recordAgentSync(fmt.Errorf("%s", msg), "")
			return
		}
		saveConfig("agent_bundle_version", rel.Version)
		globalConfig.Lock()
		globalConfig.AgentBundleVersion = rel.Version
		globalConfig.Unlock()
		msg := "已同步 " + rel.Version + " 客户端（" + fmt.Sprintf("%d", ok) + " 个架构）"
		doneUpdateState(msg)
		recordAgentSync(nil, msg)
	}()
	return true
}

// autoSyncAgentLoop 后台自动同步客户端二进制。
// 启动后延迟 2 分钟跑首轮（避开启动阶段的数据库/网络初始化），之后每 6 小时检查一次。
// 只有远端版本变化或本地缓存缺失时才真正下载，避免每轮重复拉取几十 MB。
func autoSyncAgentLoop() {
	first := true
	for {
		if first {
			time.Sleep(2 * time.Minute)
			first = false
		} else {
			time.Sleep(6 * time.Hour)
		}
		agentSyncInfo.Lock()
		agentSyncInfo.NextAt = time.Now().Add(6 * time.Hour)
		agentSyncInfo.Unlock()
		globalConfig.RLock()
		bundle := globalConfig.AgentBundleVersion
		globalConfig.RUnlock()
		rel, err := fetchLatestRelease()
		if err != nil {
			log.Printf("[agent-sync] 后台检查版本失败: %v", err)
			continue
		}
		// 要求所有支持架构都在本地，避免只缓存了 amd64 时 arm64 节点安装失败
		allArchCached := len(cachedArchList()) >= len(strings.Split(supportedArch, ","))
		if rel.Version == bundle && allArchCached {
			recordAgentSync(nil, "客户端已是最新，缓存完整")
			continue // 已是最新版且缓存完整
		}
		// 锁在 startAgentSync 内部原子获取：网络检查期间可能有其它任务启动
		log.Printf("[agent-sync] 发现客户端新版本 %s（本地缓存 %s），开始后台同步", rel.Version, bundle)
		startAgentSync()
	}
}

// pushAgentUpdate 向节点下发更新指令；id 为空或 all 表示全部
func pushAgentUpdate(id string) (int, error) {
	bundle := getAgentBundleVersion()
	if bundle == "" || len(cachedArchList()) == 0 {
		return 0, fmt.Errorf("客户端二进制尚未缓存完成，后台会自动同步（通常 2 分钟内），请稍后再试")
	}
	// 只统计真正发生变化的节点；已处于待更新状态的节点不应再计入
	if id == "" || id == "all" {
		res := db.Model(&Node{}).Where("denied = ?", false).
			Where("pending_update <> ? OR pending_update IS NULL", bundle).
			Update("pending_update", bundle)
		return int(res.RowsAffected), res.Error
	}
	res := db.Model(&Node{}).Where("agent_id = ?", id).Where("denied = ?", false).
		Where("pending_update <> ? OR pending_update IS NULL", bundle).
		Update("pending_update", bundle)
	return int(res.RowsAffected), res.Error
}

// ================= Agent 端自更新 =================

func canRetryUpdate(fails map[string]time.Time, version string) bool {
	t, ok := fails[version]
	if !ok {
		return true
	}
	return time.Since(t) > 10*time.Minute
}

// doAgentUpdate 从面板下载新版本并替换自身（成功后进程退出，由守护进程拉起）
func doAgentUpdate(server, token string, upd UpdateCommand) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("仅支持 Linux 环境自更新")
	}
	// P0：更新包以 root 替换自身，公网 HTTP 下 SHA256 与二进制来自同一条明文响应，
	// 中间人可同时替换两者。公网地址只允许 HTTPS（内网/本机 HTTP 仍可用于离线部署）。
	if err := validateServerURL(server); err != nil {
		return err
	}
	target := selfPath()
	tmp := target + ".update"
	os.Remove(tmp)

	url := strings.TrimRight(server, "/") + upd.URL
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("User-Agent", "HubMonitor-Agent")

	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("下载失败 HTTP %d", resp.StatusCode)
	}

	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	h := sha256.New()
	// 同样设置体积上限：面板（或中间的镜像）异常时不能把节点磁盘写爆
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxDownloadSize+1))
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if n == 0 {
		os.Remove(tmp)
		return fmt.Errorf("下载内容为空")
	}
	if n > maxDownloadSize {
		os.Remove(tmp)
		return fmt.Errorf("下载体积异常（超过 %s），已放弃更新", humanSize(maxDownloadSize))
	}
	if upd.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), upd.SHA256) {
		os.Remove(tmp)
		return fmt.Errorf("校验和不匹配，已放弃更新")
	}
	os.Chmod(tmp, 0755)

	fmt.Println(">> 新版本校验通过，正在替换并重启…")
	if err := applyUpdateAndRestart(tmp, target, "monitor"); err != nil {
		return err
	}
	// 主动退出，交由更新脚本与服务管理器拉起新版本
	time.Sleep(500 * time.Millisecond)
	os.Exit(0)
	return nil
}

// buildUpdateCommand 构造下发给 Agent 的更新指令
func buildUpdateCommand(node Node) *UpdateCommand {
	if node.PendingUpdate == "" {
		return nil
	}
	arch := normalizeArch(node.Arch)
	if arch != "amd64" && arch != "arm64" {
		return nil
	}
	path := agentBinaryPath(arch)
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	sha, err := fileSHA256(path)
	if err != nil {
		return nil
	}
	return &UpdateCommand{
		Version: node.PendingUpdate,
		URL:     "/api/agent/binary?arch=" + arch,
		SHA256:  sha,
	}
}
