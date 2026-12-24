//go:build windows

package browserhost

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// Drive the real browser chrome in a disposable desktop. Only the local
// fixture is reachable. Each instance owns its own test-only profile root.
func TestStandaloneGeckoHistory(t *testing.T) {
	dir := os.Getenv("SHANSHUI_STANDALONE_TEST_RUNTIME")
	if dir == "" {
		t.Skip("requires the pinned runtime on a disposable Windows desktop")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t.Setenv("SHANSHUI_MULLVAD_DIR", dir)
	t.Setenv("SHANSHUI_BROWSERHOST_FAIL_CLOSED", "1")
	pages := map[string]string{
		"/notes": "江南游记", "/photos": "山林摄影", "/private": "临时检索",
		"/guide": "Lake 游览指南", "/city": "古城旧巷",
		"/pause": "暂停记录测试",
	}
	for i := 1; i <= 42; i++ {
		pages[fmt.Sprintf("/book/%d", i)] = fmt.Sprintf("山水集 · 第 %d 页", i)
	}
	var keptCookie atomic.Bool
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		title, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/guide" {
			http.SetCookie(w, &http.Cookie{Name: "fixture", Value: "reading", Path: "/", HttpOnly: true})
		}
		if r.URL.Path == "/notes" {
			cookie, err := r.Cookie("fixture")
			keptCookie.Store(err == nil && cookie.Value == "reading")
		}
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%[1]s</title><h1>%[1]s</h1>`, title)
	}))
	defer fixture.Close()
	root := t.TempDir()
	var b *standaloneBrowser
	var hwnd uintptr
	stop := func() {
		if b != nil {
			b.releaseProfiles()
			b.engine.mullvadRejectProxy.Close()
			b = nil
		}
	}
	defer stop()
	start := func(id, theme string) {
		t.Helper()
		b = &standaloneBrowser{id: id, ctx: t.Context(), visible: true, profiles: make(map[string]*standaloneProfile), out: io.Discard}
		if err := b.engine.enableMullvad("shanshui-browser.exe", filepath.Join(root, id)); err != nil {
			b = nil
			t.Fatal(err)
		}
		if _, err := b.command(controlCommand{Identity: b.id, Cmd: "tunnel-open", TunnelName: "阅读", Theme: theme, Status: "local", LocalOrigins: []string{fixture.URL}}); err != nil {
			t.Fatal(err)
		}
		hwnd = b.active.profile.session.WindowHandle()
		setWindowPos(hwnd, 50, 50, 1000, 680)
	}
	waitPage := func(path string) {
		t.Helper()
		if err := pumpUntil(func() bool {
			if err := b.poll(); err != nil {
				t.Fatal(err)
			}
			return b.active.url == fixture.URL+path && b.active.title == pages[path] && !b.active.loading
		}, 15*time.Second); err != nil {
			t.Fatalf("load %s: %v, active title %q, panel %q", path, err, b.active.title, b.active.panel.Kind)
		}
	}
	visit := func(path string, keep bool) {
		t.Helper()
		var err error
		if b.active.home || b.active.keep != keep {
			err = b.openTab("站点预设", fixture.URL+path, PageOptions{KeepLogin: keep}, false)
		} else {
			err = b.navigate(b.active, fixture.URL+path)
		}
		if err != nil {
			t.Fatal(err)
		}
		waitPage(path)
	}
	key := func(window, code uintptr, modifiers ...uintptr) {
		t.Helper()
		press, release := geckoTestKeyboard(t, window, window)
		defer release()
		press(code, modifiers...)
		waitQuiet(150)
	}
	click := func(label string) {
		t.Helper()
		clickGeckoControl(t, hwnd, geckoControlCenters(t, hwnd, label)[0])
		waitQuiet(200)
	}

	const deleteKey = 0x2e
	start("history-test", "light")
	// A full page must remain scrollable while the controls stay visible.
	for i := 1; i <= 42; i++ {
		visit(fmt.Sprintf("/book/%d", i), true)
	}
	setWindowPos(hwnd, 50, 50, 720, 480)
	waitQuiet(400)
	key(hwnd, 'H', vkControl, vkShift)
	waitQuiet(400)
	frameScreenshot(t, hwnd, "history-paging")
	geckoControlCenters(t, hwnd, "在新标签页打开 山水集 · 第 42 页", "较早", "记录浏览历史")
	click("较早")
	geckoControlCenters(t, hwnd, "在新标签页打开 山水集 · 第 1 页")
	click("较新")
	geckoControlCenters(t, hwnd, "在新标签页打开 山水集 · 第 42 页")
	key(hwnd, editVkEscape)
	key(hwnd, deleteKey, vkControl, vkShift)
	click("今天")
	click("确认清除")
	click("历史记录")
	geckoControlCenters(t, hwnd, "暂无浏览记录")
	key(hwnd, editVkEscape)
	setWindowPos(hwnd, 50, 50, 1000, 680)

	visit("/notes", true)
	visit("/photos", true)
	if err := b.closeTab(b.active, false); err != nil {
		t.Fatal(err)
	}
	if err := b.poll(); err != nil {
		t.Fatal(err)
	}
	waitQuiet(250)
	key(hwnd, 'H', vkControl)
	waitQuiet(400)
	frameScreenshot(t, hwnd, "history-light")
	geckoControlCenters(t, hwnd, "搜索历史记录", "在新标签页打开 江南游记", "在新标签页打开 山林摄影")
	key(hwnd, editVkEscape)
	visit("/private", false)
	private := b.active.profile.session.WindowHandle()
	if private == hwnd {
		t.Fatal("temporary page reused the persistent window")
	}
	key(private, deleteKey, vkControl, vkShift)
	waitQuiet(300)
	frameScreenshot(t, private, "history-private")
	geckoControlCenters(t, private, "临时窗口不记录浏览历史")
	key(private, editVkEscape)
	if err := b.closeTab(b.active, false); err != nil {
		t.Fatal(err)
	}
	key(hwnd, 'H', vkControl)
	geckoControlCenters(t, hwnd, "搜索历史记录", "在新标签页打开 江南游记", "在新标签页打开 山林摄影")
	// Removing only the two ordinary pages must leave no temporary visit.
	click("删除记录 山林摄影")
	click("删除记录 江南游记")
	geckoControlCenters(t, hwnd, "暂无浏览记录")
	key(hwnd, editVkEscape)
	click("历史记录") // If Escape did not dismiss it, this click would hide it.
	geckoControlCenters(t, hwnd, "暂无浏览记录")
	click("记录浏览历史")
	geckoControlCenters(t, hwnd, "浏览历史记录已暂停")
	key(hwnd, editVkEscape)
	visit("/pause", true)
	click("历史记录")
	geckoControlCenters(t, hwnd, "浏览历史记录已暂停")
	stop()
	start("history-test", "light")
	click("历史记录")
	geckoControlCenters(t, hwnd, "浏览历史记录已暂停")
	click("记录浏览历史")
	geckoControlCenters(t, hwnd, "暂无浏览记录")
	key(hwnd, editVkEscape)

	visit("/guide", true)
	visit("/city", true)
	stop()
	start("history-other", "light")
	key(hwnd, 'H', vkControl)
	waitQuiet(400)
	geckoControlCenters(t, hwnd, "暂无浏览记录")
	key(hwnd, editVkEscape)
	visit("/photos", true)
	stop()
	start("history-test", "dark")
	click("历史记录")
	frameScreenshot(t, hwnd, "history-dark")
	geckoControlCenters(t, hwnd, "搜索历史记录", "在新标签页打开 Lake 游览指南", "在新标签页打开 古城旧巷")
	// The older title matches the query, while neither URL contains it.
	for _, ch := range "lake" {
		procSendMessageW.Call(hwnd, 0x0102, uintptr(ch), 1)
	}
	waitQuiet(250)
	key(hwnd, editVkReturn)
	waitPage("/guide")
	if len(b.tabs) != 2 || !b.tabs[0].home || b.active != b.tabs[1] || !b.active.keep {
		t.Fatal("history did not reopen the matching page in a new persistent tab")
	}
	key(hwnd, deleteKey, vkControl, vkShift)
	click("今天")
	key(hwnd, editVkEscape)
	click("历史记录")
	geckoControlCenters(t, hwnd, "在新标签页打开 古城旧巷")
	click("清除浏览历史")
	click("全部时间")
	geckoControlCenters(t, hwnd, "确认清除")
	frameScreenshot(t, hwnd, "history-clear")
	click("确认清除")
	geckoControlCenters(t, hwnd, "暂无浏览记录")
	if geckoVisibleAddress(t, hwnd) != fixture.URL+"/guide" {
		t.Fatal("clearing history changed the open document")
	}
	key(hwnd, editVkEscape)
	visit("/notes", true)
	if !keptCookie.Load() {
		t.Fatal("clearing browsing history removed the test login cookie")
	}
	click("历史记录")
	geckoControlCenters(t, hwnd, "在新标签页打开 江南游记")
	click("清除浏览历史")
	click("最近一小时")
	click("确认清除")
	geckoControlCenters(t, hwnd, "暂无浏览记录")
	key(hwnd, editVkEscape)
	key(hwnd, deleteKey, vkControl, vkShift)
	click("其他浏览数据…")
	waitQuiet(500)
	frameScreenshot(t, hwnd, "history-other-data")
	key(hwnd, editVkEscape)
	waitQuiet(400)
	visit("/city", true)
	key(hwnd, 'H', vkControl, vkShift)
	waitQuiet(400)
	frameScreenshot(t, hwnd, "history-after-dialog")
	geckoControlCenters(t, hwnd, "在新标签页打开 古城旧巷")
}
