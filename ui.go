package main

// ================= 页面模板与静态资源 =================
//
// 前端已按职责拆分为独立资源文件，通过 go:embed 在编译期嵌入二进制：
//   - index.html：页面结构 + Go 模板变量 + CFG 配置注入
//   - app.css / app.js：样式与逻辑（编辑器可直接语法高亮与格式化）
//   - login.html：登录页（体量小，保持单文件内联）
//
// 部署侧仍是「单文件二进制」，Dockerfile / install.sh 无需任何改动。
// 变量名 htmlDashboard / htmlLogin 保持不变，渲染逻辑零改动。

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

//go:embed assets/web/index.html
var htmlDashboard string

//go:embed assets/web/login.html
var htmlLogin string

//go:embed assets/web/guest.html
var htmlGuest string

//go:embed assets/web/app.js
var appJS []byte

//go:embed assets/web/app.css
var appCSS []byte

//go:embed assets/web/guest.js
var guestJS []byte

// Chart.js 随二进制分发：内网/离线环境也能正常渲染图表，不再依赖公共 CDN
//
//go:embed assets/web/chart.umd.min.js
var chartJS []byte

// ================= 静态资源压缩 =================
//
// 三个前端资源合计约 370 KB，未压缩时首屏要多等好几个 RTT。
// 这里在首次请求时生成 gzip 副本并常驻内存 —— 压缩只做一次，
// 之后每个请求都只是把 []byte 写出去，不引入任何运行时开销。
// 不用全局 gzip 中间件：那会连文件下载（备份 .db、二进制）一起包进去，
// 反而破坏 Content-Length 与断点续传语义。

var (
	assetGzOnce sync.Once
	appJSGz     []byte
	appCSSGz    []byte
	chartJSGz   []byte
	guestJSGz   []byte
)

func gzipBytes(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil
	}
	if _, err := w.Write(raw); err != nil {
		return nil
	}
	if err := w.Close(); err != nil {
		return nil
	}
	return buf.Bytes()
}

func ensureCompressedAssets() {
	assetGzOnce.Do(func() {
		appJSGz = gzipBytes(appJS)
		appCSSGz = gzipBytes(appCSS)
		chartJSGz = gzipBytes(chartJS)
		guestJSGz = gzipBytes(guestJS)
	})
}

// assetETag 用内容哈希做 ETag。
//
// 为什么必须按「实际下发的那份字节」算：gzip 版与原始版的字节不同，
// 同一个 URL 在两种编码下必须给出不同的 ETag，否则浏览器会用
// 压缩版的缓存去校验未压缩请求（反之亦然），协商结果不可信。
func assetETag(name string, gzipped bool, body []byte) string {
	sum := sha256.Sum256(body)
	suffix := ""
	if gzipped {
		suffix = "-gz"
	}
	return fmt.Sprintf("\"%s-%x%s\"", name, sum[:8], suffix)
}

// etagMatches 判断 If-None-Match 是否命中当前 ETag。
// 只需要支持「单值 / 多值 / *」三种写法，够用且不必引入解析库。
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		if strings.TrimSpace(part) == etag {
			return true
		}
	}
	return false
}

// assetCacheHeader 决定静态资源该被缓存多久。
//
// 这里踩过一个很实在的坑：资源 URL 长期是固定的 /assets/app.js，
// 而响应头写着 max-age=3600 —— 于是「升级二进制」之后，浏览器仍在用
// 一小时前缓存的旧 app.js 去跑新 HTML。旧脚本引用了已被删除的元素，
// 初始化阶段直接抛 TypeError，整个控制台白屏，且刷新无效、必须手动
// 强刷才能恢复。带上 ?v=版本号后 URL 变了，天然绕开旧缓存；
// 带版本号的请求可以放心 immutable，不带的则必须每次回源校验。
func assetCacheHeader(c *gin.Context) {
	if c.Query("v") != "" {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
		return
	}
	c.Header("Cache-Control", "no-cache")
}

// serveAsset 按 Accept-Encoding 下发压缩或原始内容
func serveAsset(c *gin.Context, contentType, name string) {
	ensureCompressedAssets()
	var raw, gz []byte
	switch name {
	case "app.js":
		raw, gz = appJS, appJSGz
	case "app.css":
		raw, gz = appCSS, appCSSGz
	case "chart.js":
		raw, gz = chartJS, chartJSGz
	case "guest.js":
		raw, gz = guestJS, guestJSGz
	default:
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Vary", "Accept-Encoding")
	body, gzipped := raw, false
	if len(gz) > 0 && strings.Contains(c.GetHeader("Accept-Encoding"), "gzip") {
		body, gzipped = gz, true
		c.Header("Content-Encoding", "gzip")
	}
	// ETag 让「不带版本号」的请求也能便宜地确认内容没变（304 只有几十字节），
	// 内容一变 ETag 立刻失效，不存在拿到旧脚本的可能。
	etag := assetETag(name, gzipped, body)
	c.Header("ETag", etag)
	if etagMatches(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		return
	}
	c.Data(http.StatusOK, contentType, body)
}
