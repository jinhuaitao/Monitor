package main

// ================= 页面模板 =================
//
// 模板与样式、脚本已拆分为独立资源文件，通过 go:embed 在编译期嵌入二进制：
//   - 源码侧：HTML / CSS / JS 各自独立，编辑器可直接语法高亮与格式化
//   - 部署侧：仍是「单文件二进制」，Dockerfile / install.sh 无需任何改动
//
// 变量名 htmlDashboard / htmlLogin 保持不变，main.go 的渲染逻辑零改动。

import _ "embed"

//go:embed assets/dashboard.html
var htmlDashboard string

//go:embed assets/login.html
var htmlLogin string
