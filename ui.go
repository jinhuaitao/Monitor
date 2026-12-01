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
	_ "embed"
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
	if len(gz) > 0 && strings.Contains(c.GetHeader("Accept-Encoding"), "gzip") {
		c.Header("Content-Encoding", "gzip")
		c.Data(http.StatusOK, contentType, gz)
		return
	}
	c.Data(http.StatusOK, contentType, raw)
}
