// panelurl.go —— 面板地址：设置 > 最近访问地址 > 自动探测本机 IP。
//
// 为什么需要"最近访问地址"：面板可能被反代成域名（外网/内网各一个），
// 告警消息里的链接最好是"你实际能打开的那个地址"。
package main

import (
	"net"
	"net/http"
	"regexp"
	"strings"
)

var reValidHost = regexp.MustCompile(`^[A-Za-z0-9._\-:\[\]]+$`)

// noteAccess 记录浏览器访问面板时用的地址（优先取反代头）。
func (a *App) noteAccess(r *http.Request) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := firstHeaderValue(r.Header.Get("X-Forwarded-Proto")); p == "https" || p == "http" {
		scheme = p
	}
	host := firstHeaderValue(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	if host == "" || !reValidHost.MatchString(host) {
		return
	}
	// 回环地址不记：手机上打不开，让自动探测的局域网 IP 兜底
	if isLoopbackHost(host) {
		return
	}
	a.accessMu.Lock()
	a.lastAccess = scheme + "://" + host
	a.accessMu.Unlock()
}

// effectivePanelURL 推送消息里用的面板地址。
func (a *App) effectivePanelURL() string {
	cfg := a.config()
	if u := strings.TrimSpace(cfg.Notify.PanelURL); u != "" {
		return u
	}
	a.accessMu.RLock()
	last := a.lastAccess
	a.accessMu.RUnlock()
	if last != "" {
		return last
	}
	return autoPanelURL(a.listen)
}

func firstHeaderValue(v string) string {
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

func isLoopbackHost(host string) bool {
	h := host
	if hp, _, err := net.SplitHostPort(host); err == nil {
		h = hp
	}
	h = strings.Trim(h, "[]")
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

// panelURLSource 说明当前面板地址来自哪里，方便排查（也显示在接口里）。
func (a *App) panelURLSource() string {
	if strings.TrimSpace(a.config().Notify.PanelURL) != "" {
		return "config"
	}
	a.accessMu.RLock()
	last := a.lastAccess
	a.accessMu.RUnlock()
	if last != "" {
		return "access"
	}
	return "auto"
}

// updateStatus 返回后台检查到的更新情况（面板用来显示红点）。
func (a *App) updateStatus() map[string]any {
	a.updMu.RLock()
	defer a.updMu.RUnlock()
	return map[string]any{
		"available": a.updAvail,
		"latest":    a.updLatest,
		"checkedAt": a.updChecked,
	}
}
