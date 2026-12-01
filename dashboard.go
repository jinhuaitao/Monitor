package main

import (
	"html/template"

	"github.com/gin-gonic/gin"
)

func dashboardHandler(c *gin.Context) {
	// 页面 HTML 必须每次回源校验：模板里内联了 Token、面板地址与静态资源版本号，
	// 缓存住就会与已升级的二进制脱节（旧 HTML 引旧资源、或反之）。
	c.Header("Cache-Control", "no-cache")
	isAdmin := isAdminSession(c)
	t, _ := template.New("d").Parse(htmlDashboard)
	sch := "http://"
	if c.Request.TLS != nil {
		sch = "https://"
	}

	globalConfig.RLock()
	tk := globalConfig.Token
	u := globalConfig.ServerURL
	tgt := globalConfig.TGToken
	tgc := globalConfig.TGChatID
	wh := globalConfig.WebhookURL
	whFmt := globalConfig.WebhookFormat
	bgType := globalConfig.BgType
	bgUrl := globalConfig.BgCustomURL
	bgBlur := globalConfig.BgBlur
	cardOp := globalConfig.CardOpacity
	cardPad := globalConfig.CardPadding
	accent := globalConfig.AccentColor
	cardRadius := globalConfig.CardRadius
	wallVeil := globalConfig.WallpaperVeil
	theme := globalConfig.SiteTheme
	repo := globalConfig.UpdateRepo
	proxy := globalConfig.UpdateProxy
	rCmd := globalConfig.RestartCmd
	bundle := globalConfig.AgentBundleVersion
	// 游客可见性：节点页开关对所有角色生效（前端据此显示/隐藏导航）
	guestNodes := globalConfig.GuestNodes
	globalConfig.RUnlock()

	if !isAdmin {
		tk = ""
		u = ""
		tgt = ""
		tgc = ""
		wh = ""
		repo = ""
		proxy = ""
		rCmd = ""
		bundle = ""
	}
	if repo == "" {
		repo = defaultRepo
	}
	if whFmt == "" {
		whFmt = "generic"
	}

	t.Execute(c.Writer, map[string]interface{}{
		"BrowserURL": sch + c.Request.Host, "CustomServerURL": u, "Token": tk, "TGToken": tgt, "TGChatID": tgc, "WebhookURL": wh,
		"WebhookFormat": whFmt, "BcryptCost": bcryptCost,
		"AdminName":   currentUser(c),
		"DownloadURL": "/api/download", "IsAdmin": isAdmin,
		// 安装命令模板：前端用它为已有节点生成命令，与后端 installCommand() 同源
		"InstallTmpl": installCmdTmpl,
		"BgType":      bgType, "BgCustomURL": bgUrl, "BgBlur": bgBlur, "CardOpacity": cardOp,
		"CardPadding": cardPad, "Accent": accent, "CardRadius": cardRadius, "WallpaperVeil": wallVeil,
		"Theme": theme,
		// === 版本更新 ===
		"Version": displayVersion(), "UpdateRepo": repo, "UpdateProxy": proxy,
		"RestartCmd": rCmd, "AgentBundleVersion": bundle,
		// === 访客可见性 ===
		"GuestNodes": guestNodes,
	})
}

// guestHandler 渲染游客专属公开页（guest.html）。
//
// 游客与管理员不再共用控制台页面：游客拿到的是一个只读的精简视图 ——
// 汇总指标 + 脱敏节点列表，没有任何管理入口与敏感配置。
// 数据层脱敏仍由 /api/stats 负责（IP→Hidden、网卡地址清空），
// 这里只保证"页面本身"不含管理员元素。
func guestHandler(c *gin.Context) {
	c.Header("Cache-Control", "no-cache")
	t, _ := template.New("g").Parse(htmlGuest)

	globalConfig.RLock()
	theme := globalConfig.SiteTheme
	guestNodes := globalConfig.GuestNodes
	bgType := globalConfig.BgType
	bgUrl := globalConfig.BgCustomURL
	bgBlur := globalConfig.BgBlur
	cardOp := globalConfig.CardOpacity
	globalConfig.RUnlock()

	// 外观（背景）通过 CSS 变量注入，复用控制台同一套视觉风格
	if bgType == "" {
		bgType = "default"
	}

	t.Execute(c.Writer, map[string]interface{}{
		"Theme":       theme,
		"Version":     displayVersion(),
		"GuestNodes":  guestNodes,
		"BgType":      bgType,
		"BgCustomURL": bgUrl,
		"BgBlur":      bgBlur,
		"CardOpacity": cardOp,
	})
}
