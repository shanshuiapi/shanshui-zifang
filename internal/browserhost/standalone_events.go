//go:build windows

package browserhost

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/shanshuiapi/shanshui-zifang/internal/mullvad"
)

type standaloneMessage struct {
	mullvad.ManagementEvent
	Action   string `json:"action"`
	ID       string `json:"id"`
	SiteID   string `json:"siteID"`
	To       int    `json:"to"`
	Decision string `json:"decision"`
	Restore  bool   `json:"restore"`
	Remember bool   `json:"remember"`
	Local    bool   `json:"local"`
}

func (b *standaloneBrowser) poll() error {
	b.drainRequests()
	for _, p := range b.profiles {
		for _, e := range p.session.Drain() {
			if err := b.event(p, e); err != nil {
				b.notice = "此操作未完成，请重试"
				b.dirty = true
			}
			if b.profiles[p.key] != p {
				break
			}
		}
		if b.profiles[p.key] == p && !p.session.Alive() {
			// Handshake/channel loss invalidates this window. Preserve the session
			// snapshot and release this instance's remaining workers and pipe peers.
			b.snapshot()
			return errors.New("浏览器内核的控制连接已中断")
		}
	}
	if b.ready() && len(b.pendingRestore) > 0 {
		b.restoreNext()
		if len(b.pendingRestore) > 0 {
			b.notify()
		}
	}
	if b.dirty {
		_ = b.publish()
	}
	if b.active != nil && time.Now().After(b.nextPlacement) {
		b.nextPlacement = time.Now().Add(time.Second)
		b.readPlacement()
	}
	return nil
}

// Requests queued by Gecko are separate from the document and chrome events.
// Drain them even while a synchronous chrome command is waiting for a reply.
func (b *standaloneBrowser) drainRequests() {
	if b.drainingRequests {
		return
	}
	b.drainingRequests = true
	defer func() { b.drainingRequests = false }()
	for _, p := range b.profiles {
		for _, e := range p.session.DrainRequests() {
			_ = b.event(p, e)
		}
	}
}

func (b *standaloneBrowser) event(p *standaloneProfile, e mullvad.Event) error {
	var ev struct {
		Context                           string
		URL                               string
		Title                             string
		CanGoBack, CanGoForward, Document bool
		SameDocument                      bool
		Navigation                        string
		Request                           mullvadRequest
	}
	if err := json.Unmarshal(e.Params, &ev); err != nil {
		return err
	}
	t := b.tabFor(p, ev.Context)
	switch e.Method {
	case mullvad.RequestPolicyEvent:
		allowed := b.authorize(t, ev.Request, ev.Document)
		if !allowed {
			b.engine.recordBlocked(ev.Request.URL, "请求不符合当前浏览器的链路或站点策略")
			b.dirty = true
		}
		ctx, cancel := context.WithTimeout(b.ctx, 3*time.Second)
		defer cancel()
		return p.session.ResolveRequest(ctx, ev.Context, ev.Request.ID, allowed)
	case "desktop.management":
		var m standaloneMessage
		if err := json.Unmarshal(e.Params, &m); err != nil {
			return err
		}
		return b.action(p, t, m)
	}
	if t == nil || t.home {
		return nil
	}
	switch e.Method {
	case "browsingContext.contextDestroyed":
		return b.closeTab(t, true)
	case "browsingContext.navigationStarted":
		if b.routeAllows(t, ev.URL) {
			t.navigation = ev.Navigation
			t.requested = ev.URL
			t.loading = true
			b.dirty = true
			b.state(t)
		}
	case "network.beforeRequestSent":
		if ev.Navigation != "" && ev.Navigation == t.navigation {
			t.method = ev.Request.Method
		}
	case "desktop.document":
		if t.panel.Kind != "" || !isNavigableTabURL(ev.URL) || ev.Navigation != t.navigation {
			return nil
		}
		urlChanged := t.url != ev.URL
		// Gecko's title notifications can arrive while another document is
		// replacing this one. Only a location change may move the committed URL.
		if urlChanged && !ev.SameDocument {
			return nil
		}
		if ev.SameDocument && t.requested == t.url {
			t.requested = ev.URL
		}
		tabChanged := urlChanged || t.title != ev.Title
		stateChanged := urlChanged || t.canBack != ev.CanGoBack || t.canForward != ev.CanGoForward
		t.url, t.title, t.canBack, t.canForward = ev.URL, ev.Title, ev.CanGoBack, ev.CanGoForward
		if tabChanged {
			b.dirty = true
		}
		if stateChanged {
			b.state(t)
		}
		if urlChanged {
			b.snapshot()
		}
	case "desktop.navigationNoDocument":
		if !t.loading || t.panel.Kind != "" || t.navigation == "" || t.navigation != ev.Navigation {
			return nil
		}
		t.loading = false
		if t.url == "" {
			t.panel = standalonePanel{Kind: "no-content", URL: t.requested}
		}
		t.requested = t.url
		b.dirty = true
		b.state(t)
	case "browsingContext.navigationCommitted", "browsingContext.load":
		if t.panel.Kind != "" || !isNavigableTabURL(ev.URL) || t.navigation != "" && t.navigation != ev.Navigation {
			return nil
		}
		urlChanged := t.url != ev.URL
		finished := e.Method == "browsingContext.load" && t.loading
		if !urlChanged && !finished && t.requested == ev.URL {
			return nil
		}
		if finished {
			t.loading = false
		}
		if urlChanged {
			t.title, t.favicon = "", ""
		}
		t.url, t.requested = ev.URL, ev.URL
		b.dirty = true
		b.state(t)
		if urlChanged {
			b.snapshot()
		}
	case "browsingContext.navigationFailed", "network.fetchError":
		if t.navigation != "" && t.navigation == ev.Navigation && t.panel.Kind == "" && isNavigableTabURL(ev.URL) {
			t.loading = false
			t.retryOnConnect = !b.ready() && t.method == "GET"
			t.panel = standalonePanel{Kind: "error", URL: ev.URL, Message: "网页暂时无法载入", CanRetry: t.method == "GET"}
			b.dirty = true
			b.state(t)
		}
	}
	return nil
}

func (b *standaloneBrowser) authorize(t *standaloneTab, r mullvadRequest, document bool) bool {
	// Compare the WebSocket handshake to the corresponding HTTP(S) resource
	// origin, preserving its port. A socket never consumes a navigation grant.
	if !document {
		if path, ok := strings.CutPrefix(r.URL, "wss://"); ok {
			r.URL = "https://" + path
		} else if path, ok := strings.CutPrefix(r.URL, "ws://"); ok {
			r.URL = "http://" + path
		}
	}
	if t == nil || t.home || !b.routeAllows(t, r.URL) {
		return false
	}
	if !document {
		ok, _ := t.policy.AllowsResource(r.URL)
		return ok
	}
	approved := t.approved
	t.approved = ""
	t.requested, t.method = r.URL, r.Method
	if r.Method == "GET" && approved != "" && sameRequestURL(approved, r.URL) {
		return true
	}
	return b.checkURL(t, r.URL, r.Method)
}

func (b *standaloneBrowser) action(p *standaloneProfile, t *standaloneTab, m standaloneMessage) error {
	if m.Type == "request-blocked" || m.Type == "download-blocked" {
		b.engine.recordBlocked(m.URL, "浏览器已阻止请求")
		b.dirty = true
		return nil
	}
	if m.Type == "favicon" {
		if t == nil || t.home || t.profile != p {
			return nil
		}
		ctx, cancel := context.WithTimeout(b.ctx, time.Second)
		defer cancel()
		icon, err := p.session.Favicon(ctx, t.context)
		if err == nil && (icon == "" || strings.HasPrefix(icon, "data:image/png;base64,")) && icon != t.favicon {
			t.favicon = icon
			b.dirty = true
		}
		return nil
	}
	if t == nil || b.active == nil || b.active != t || b.active.profile != p {
		return nil
	}
	switch m.Type {
	case "address-submit":
		if !b.ready() || b.restoreCount > 0 || t.panel.Kind == "domain" {
			return nil
		}
		address, valid := normalizeAddressInput(m.Text)
		var current bool
		if err := b.call(p, "chrome.addressResult", map[string]any{"context": t.context, "text": m.Text, "valid": valid}, &current); err != nil {
			return err
		}
		if !current || !valid {
			return nil
		}
		if t.home {
			return b.openTab(addressTabName(address), address, PageOptions{KeepLogin: true, PolicyURL: addressPolicyOrigin}, false)
		}
		return b.navigate(t, address)
	case "popup":
		if !b.ready() || !isNavigableTabURL(m.URL) {
			return nil
		}
		return b.openTab("新标签 · "+addressTabName(m.URL), m.URL, PageOptions{PolicyURL: t.policy.Origin(), KeepLogin: t.keep, SiteID: t.siteID, PermissionOrigin: t.permissionOrigin, Permissions: standalonePermissions(t), AllowWebRTC: t.webRTC}, false)
	case "shortcut":
		switch browserShortcut(m.Command) {
		case shortcutNewTab:
			m.Action = "new"
		case shortcutCloseTab:
			m.Action = "close"
			m.ID = t.id
		case shortcutAddSite:
			m.Action = "add-site"
		case shortcutAddress:
			return b.call(p, "chrome.focusAddress", map[string]string{"context": t.context}, nil)
		case shortcutNextTab, shortcutPreviousTab:
			// Slot zero backs the home button and is outside the webpage rotation.
			pages := b.tabs[1:]
			if !b.ready() || b.restoreCount > 0 || len(pages) == 0 {
				return nil
			}
			index := slices.Index(pages, t)
			if browserShortcut(m.Command) == shortcutPreviousTab {
				index = (max(0, index) - 1 + len(pages)) % len(pages)
			} else {
				index = (index + 1) % len(pages)
			}
			if pages[index] == t {
				return nil
			}
			return b.selectTab(pages[index])
		}
	case "standalone-action":
	default:
		return nil
	}
	if m.Action == "window-closing" {
		b.rememberWindow()
		b.releaseProfiles()
		return nil
	}
	if b.restoreCount > 0 && m.Action != "restore" {
		return nil
	}
	switch m.Action {
	case "select", "close", "move", "copy-address", "reload-tab", "duplicate-tab", "close-others", "close-right":
		target := b.tabByID(m.ID)
		if target == nil {
			return nil
		}
		switch m.Action {
		case "select":
			if m.Local && b.ready() && t.profile == target.profile && (target.home || target.url != "") && target.panel.Kind == "" {
				// Gecko has already selected and focused this tab in the same
				// window. Catch up without replaying selection across the pipe.
				b.active = target
				b.dirty = true
				b.state(target)
				return nil
			}
			return b.selectTab(target)
		case "close":
			return b.closeTab(target, false)
		case "move":
			if !target.home && m.To > 0 && m.To < len(b.tabs) {
				idx := slices.Index(b.tabs, target)
				b.tabs = slices.Delete(b.tabs, idx, idx+1)
				b.tabs = slices.Insert(b.tabs, m.To, target)
				b.snapshot()
				b.dirty = true
			}
		case "copy-address":
			if address := target.displayAddress(); address != "" && !target.home {
				return copyTextToClipboard(p.session.WindowHandle(), address)
			}
		case "reload-tab":
			if target.canReload() {
				return b.navigation(target, "reload")
			}
		case "duplicate-tab":
			if b.ready() {
				return b.duplicateTab(target)
			}
		case "close-others", "close-right":
			return b.closeSiblingTabs(target, m.Action == "close-right")
		}
	case "restore":
		if b.restoreCount > 0 {
			b.restoreCount = 0
			b.dirty = true
			b.emit(controlEvent{Event: "session-choice", Restore: m.Restore, Remember: m.Remember})
		}
	case "retry-restore", "dismiss-restore":
		if t.home && b.ready() {
			b.resolveRestore(m.ID, m.Action == "retry-restore")
		}
	case "new":
		if !b.ready() {
			return nil
		}
		nt, err := b.newTab("新标签页", "", PageOptions{KeepLogin: true}, false)
		if err != nil {
			return err
		}
		if err = b.selectTab(nt); err != nil {
			return err
		}
		return b.call(nt.profile, "chrome.focusAddress", map[string]string{"context": nt.context}, nil)
	case "home-open":
		if b.ready() && m.ID == t.id && (t.home || t.url == "") {
			return b.openHome(m.URL, m.SiteID)
		}
	case "history-open":
		if m.Type != "standalone-action" || m.ID != t.id || !t.keep || p == nil || p != b.profiles["persistent"] {
			return nil
		}
		if t.panel.Kind == "domain" || t.panel.Kind == "waiting" || t.panel.Kind == "restore" || !b.routeAllows(t, m.URL) {
			return nil
		}
		if opts, ok := b.historyTabOptions(m.URL); ok {
			return b.openTab(addressTabName(m.URL), m.URL, opts, false)
		}
	case "domain":
		if m.ID != t.id || t.panel.Kind != "domain" || t.panel.URL != m.URL || t.panel.choiceSent {
			return nil
		}
		if m.Decision != "deny" && m.Decision != "allow-once" && m.Decision != "allow-always" {
			return errors.New("无效的授权选择")
		}
		t.panel.choiceSent = true
		b.emit(controlEvent{Event: "domain-choice", TabName: t.name, TabID: t.id, URL: t.panel.URL, Host: t.panel.Host, Decision: m.Decision})
	case "retry":
		if m.ID == t.id && t.panel.CanRetry {
			return b.navigate(t, t.panel.URL)
		}
	case "back", "forward", "reload", "stop":
		return b.navigation(t, m.Action)
	case "add-site":
		if !t.home && t.panel.Kind == "" && isNavigableTabURL(t.url) {
			b.emit(controlEvent{Event: "add-site-request", TabID: t.id, URL: t.url, Title: t.title})
		}
	}
	return nil
}

func standalonePermissions(t *standaloneTab) []string {
	names := make([]string, 0, len(t.allowed))
	for name, allowed := range t.allowed {
		if allowed {
			names = append(names, name)
		}
	}
	return names
}
