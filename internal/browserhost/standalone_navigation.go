//go:build windows

package browserhost

import (
	"context"
	"crypto/rand"
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shanshuiapi/shanshui-zifang/internal/browserpolicy"
)

func (b *standaloneBrowser) updateStatus(status string) {
	if b.status == status {
		return
	}
	b.status = status
	if b.routeGate != nil {
		b.routeGate.SetConnected(status == "connected")
	}
	b.dirty = true
	for _, t := range b.tabs {
		if b.ready() {
			if t.retryOnConnect {
				t.retryOnConnect = false
				if t.panel.CanRetry {
					_ = b.navigate(t, t.panel.URL)
				}
			}
			continue
		}
		t.approved = ""
		if t.panel.Kind == "domain" {
			t.panel = standalonePanel{}
		}
		if !t.home && t.loading {
			t.loading = false
			t.retryOnConnect = t.method == "GET"
			t.panel = standalonePanel{Kind: "error", URL: t.requested, Message: "链路中断，当前请求已停止。", CanRetry: t.retryOnConnect}
			_ = b.call(t.profile, "tab.stop", map[string]string{"context": t.context}, nil)
		}
	}
}

func (b *standaloneBrowser) openHome(address, siteID string) error {
	for _, link := range b.policy.Home.Bookmarks {
		if link.URL != address {
			continue
		}
		o := PageOptions{KeepLogin: true}
		if site := link.Site; site != nil {
			if site.ID != siteID {
				continue
			}
			o.SiteID, o.KeepLogin, o.Permissions, o.AllowWebRTC = site.ID, site.KeepLogin, site.Permissions, site.AllowWebRTC
		} else if siteID != "" {
			continue
		}
		return b.openTab(link.Name, address, o, true)
	}
	if siteID != "" {
		return errors.New("站点配置已更改")
	}
	for _, link := range b.policy.Home.Forwards {
		if link.URL == address {
			return b.openTab(link.Name, address, PageOptions{KeepLogin: true}, true)
		}
	}
	for _, host := range b.policy.Home.Whitelist {
		if address == "https://"+host+"/" {
			return b.openTab(host, address, PageOptions{KeepLogin: true, PolicyURL: addressPolicyOrigin}, true)
		}
	}
	return errors.New("该站点已不在起始页中")
}

// A Places entry is an address, not a grant. Seed a fresh tab with the
// address-bar policy so even previously visited domains need current approval.
func (b *standaloneBrowser) historyTabOptions(raw string) (PageOptions, bool) {
	if !isNavigableTabURL(raw) || len(raw) > 32767 || strings.ContainsAny(raw, "\\ \t\r\n") {
		return PageOptions{}, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return PageOptions{}, false
	}
	if strings.HasPrefix(u.Host, "[") || strings.Contains(u.Hostname(), ":") {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.Is6() || ip.Zone() != "" || !strings.HasPrefix(u.Host, "[") {
			return PageOptions{}, false
		}
	}
	home, _ := browserpolicy.RuleFromURL(addressPolicyOrigin)
	if browserpolicy.NormalizeHost(u.Hostname()) == home.Value {
		return PageOptions{}, false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return PageOptions{}, false
		}
	}
	// Without an ID, temporary profiles and legacy session restores both
	// fall back to the tab name, which for history is just the host.
	options := PageOptions{SiteID: "tab-" + rand.Text(), KeepLogin: true, PolicyURL: addressPolicyOrigin}
	origin := browserpolicy.Origin(u)
	path := strings.TrimSuffix(u.Path, "/")
	// A preset may have become temporary since the visit. Match the page
	// even if its query or fragment changed. No preset permissions follow it.
	for _, link := range b.policy.Home.Bookmarks {
		if link.Site == nil || link.Site.KeepLogin {
			continue
		}
		preset, err := url.Parse(link.URL)
		if err == nil && browserpolicy.Origin(preset) == origin && strings.TrimSuffix(preset.Path, "/") == path {
			options.KeepLogin = false
			break
		}
	}
	return options, true
}

func (b *standaloneBrowser) navigation(t *standaloneTab, action string) error {
	if !b.ready() || b.restoreCount > 0 {
		return nil
	}
	if t.panel.Kind != "" {
		if action == "back" {
			t.panel = standalonePanel{}
			if t.url == "" {
				t.entry, t.requested, t.approved = "", "", ""
			}
			t.loading = false
			b.dirty = true
			b.snapshot()
			return nil
		}
		if action == "reload" && t.panel.CanRetry {
			return b.navigate(t, t.panel.URL)
		}
		return nil
	}
	if t.home || t.url == "" && !(action == "stop" && t.loading) {
		return nil
	}
	switch action {
	case "back", "forward":
		delta := 1
		if action == "back" {
			delta = -1
		}
		return b.call(t.profile, "tab.history", map[string]any{"context": t.context, "delta": delta}, nil)
	case "reload":
		if b.checkURL(t, t.url, "GET") {
			return b.navigateApproved(t, t.url, true)
		}
	case "stop":
		if err := b.call(t.profile, "tab.stop", map[string]string{"context": t.context}, nil); err != nil {
			return err
		}
		t.loading = false
		t.approved = ""
		if t.url == "" {
			t.panel = standalonePanel{Kind: "error", Message: "加载已停止", URL: t.requested, CanRetry: t.method == "GET"}
		}
		b.dirty = true
	}
	return nil
}

func (b *standaloneBrowser) routeAllows(t *standaloneTab, raw string) bool {
	if !b.ready() || !isNavigableTabURL(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	if browserpolicy.IsLocalTarget(u.Hostname()) {
		// Loopback bypasses Gecko's proxy for configured forwards. Recheck its
		// current origin even when it also matches the tab's original site.
		return browserpolicy.IsLoopback(u.Hostname()) && t.policy != nil && t.policy.localOriginAllowed(u)
	}
	return b.status == "connected" && b.policy.AllowExternal
}

func (b *standaloneBrowser) checkURL(t *standaloneTab, raw, method string) bool {
	if !b.routeAllows(t, raw) {
		if t.panel.Kind != "domain" {
			t.panel = standalonePanel{Kind: "blocked", URL: raw, Message: "当前链路不允许访问该地址。"}
			b.dirty = true
		}
		return false
	}
	u, _ := url.Parse(raw)
	if ok, _ := t.policy.Allows(raw); ok {
		return true
	}
	if t.panel.Kind == "domain" {
		return false
	}
	p := standalonePanel{Kind: "blocked", URL: raw, Message: "该地址不在当前浏览器的访问范围内。"}
	if t.allowExternal && shouldPromptDomain(u) && (method == "GET" || method == "HEAD") {
		p = standalonePanel{Kind: "domain", URL: raw, Host: u.Hostname(), Message: "这个域名不在当前浏览器的白名单内。"}
		b.emit(controlEvent{Event: "domain-prompt", TabName: t.name, TabID: t.id, URL: raw, Host: p.Host})
	}
	t.panel = p
	b.dirty = true
	return false
}

func (b *standaloneBrowser) navigate(t *standaloneTab, raw string) error {
	if t.entry == "" && isNavigableTabURL(raw) {
		t.entry = raw
	}
	if !b.checkURL(t, raw, "GET") {
		b.snapshot()
		return nil
	}
	err := b.navigateApproved(t, raw, false)
	b.snapshot()
	return err
}

func (b *standaloneBrowser) navigateApproved(t *standaloneTab, raw string, reload bool) error {
	if !b.routeAllows(t, raw) {
		return errors.New("链路尚未就绪")
	}
	t.approved = raw
	t.requested, t.method, t.loading, t.retryOnConnect = raw, "GET", true, false
	t.panel = standalonePanel{}
	b.dirty = true
	ctx, cancel := context.WithTimeout(b.ctx, 4*time.Second)
	defer cancel()
	if err := t.profile.session.Navigate(ctx, t.context, raw, reload); err != nil {
		t.approved = ""
		t.loading = false
		t.panel = standalonePanel{Kind: "error", Message: "页面打开失败", URL: raw, CanRetry: true}
		return err
	}
	return nil
}

func (b *standaloneBrowser) domainDecision(t *standaloneTab, decision string) error {
	p := t.panel
	switch decision {
	case "allow-once", "allow-always":
		if !b.routeAllows(t, p.URL) || !t.allowExternal {
			return errors.New("链路或站点授权已更改")
		}
		if decision == "allow-always" {
			t.policy.AddAllowHost(p.Host)
		}
		return b.navigateApproved(t, p.URL, false)
	case "deny":
		t.panel = standalonePanel{Kind: "blocked", URL: p.URL, Message: "已拒绝访问该域名。"}
		b.dirty = true
		return nil
	default:
		return errors.New("无效的域名授权选择")
	}
}
