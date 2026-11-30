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
	_ "embed"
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
