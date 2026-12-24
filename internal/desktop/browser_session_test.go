package desktop

import (
	"path/filepath"
	"testing"

	"github.com/shanshuiapi/shanshui-zifang/internal/browserclient"
	"github.com/shanshuiapi/shanshui-zifang/internal/browserprotocol"
	"github.com/shanshuiapi/shanshui-zifang/internal/browsersession"
	"github.com/shanshuiapi/shanshui-zifang/internal/profile"
	"github.com/shanshuiapi/shanshui-zifang/internal/route"
	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestRestoreDoesNotPromoteTemporaryPresets(t *testing.T) {
	store, err := profile.Open(filepath.Join(t.TempDir(), "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	for _, s := range []profile.Site{{ID: "private", BrowserID: "local", Name: "系统", URL: "http://localhost/private", LoginMode: "ephemeral"}, {ID: "persistent", BrowserID: "local", Name: "系统", URL: "http://localhost/persistent", LoginMode: "persist", AllowWebRTC: true, AllowedPermissions: []string{"camera"}}} {
		if err := store.PutSite(s); err != nil {
			t.Fatal(err)
		}
	}
	d := &desktopApp{store: store}
	for _, tc := range []struct {
		path                string
		saved, keep, camera bool
	}{{"/private", true, false, false}, {"/persistent", true, true, true}, {"/persistent", false, false, true}, {"/moved", true, false, false}} {
		opts := d.restoredTabOptions("local", browsersession.Tab{SiteName: "系统", URL: "http://localhost" + tc.path, KeepLogin: tc.saved})
		if opts.KeepLogin != tc.keep || opts.AllowWebRTC != tc.camera || (len(opts.Permissions) > 0) != tc.camera {
			t.Fatalf("%s saved=%t: %+v", tc.path, tc.saved, opts)
		}
	}
}

func TestBrowserSessionTemporaryURLPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "browser-session.dpapi")
	session, err := browsersession.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := profile.Open(filepath.Join(dir, "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	d := &desktopApp{store: store, session: session}
	rows := []browserprotocol.TabSnapshot{
		{SiteID: "preset-1", Name: "持久", URL: "https://a.test/", KeepLogin: true},
		{Name: "临时", URL: "https://private.test/"},
	}
	for _, id := range []string{"a", "b"} {
		if err := d.saveBrowserConfig(route.Browser{ID: id, RestoreTemporaryTabs: id == "b"}); err != nil {
			t.Fatal(err)
		}
		d.updateTunnelSession(id, rows)
	}
	check := func(want int) {
		t.Helper()
		saved, err := browsersession.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		a, b := saved.Tabs("a"), saved.Tabs("b")
		if len(a) != want || len(b) != 2 || b[1].KeepLogin || saved.Dirty("a") != (want > 0) {
			t.Fatalf("unexpected per-browser snapshots a=%v b=%v", a, b)
		}
		if want > 0 && (a[0].SiteID != "preset-1" || !a[0].KeepLogin) {
			t.Fatal("lost persistent tab")
		}
	}
	check(1)
	d.onBrowserSave(&application.CustomEvent{Data: map[string]any{"id": "a", "restoreTemporaryTabs": true}})
	d.updateTunnelSession("a", rows)
	check(2)
	d.onBrowserSave(&application.CustomEvent{Data: map[string]any{"id": "a", "restoreTemporaryTabs": false}})
	check(1)
	d.updateTunnelSession("a", rows[1:])
	check(0)
}

func TestUpdateTunnelSessionClearsWhenNoTabsRemain(t *testing.T) {
	session, err := browsersession.Open(filepath.Join(t.TempDir(), "browser-session.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	d := &desktopApp{session: session}
	d.updateTunnelSession("b1", []browserprotocol.TabSnapshot{{Name: "标签", URL: "http://127.0.0.1:18080/", KeepLogin: true}})
	d.updateTunnelSession("b1", nil)
	if session.Dirty("b1") || len(session.Tabs("b1")) != 0 {
		t.Fatalf("closed tabs were retained: dirty=%v tabs=%#v", session.Dirty("b1"), session.Tabs("b1"))
	}
}

func TestSessionChoiceCanRememberDontRestore(t *testing.T) {
	store, err := profile.Open(filepath.Join(t.TempDir(), "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutBrowser(route.Browser{ID: "b1", Name: "浏览器"}); err != nil {
		t.Fatal(err)
	}
	d := &desktopApp{store: store}
	d.rememberSessionChoice(browserclient.SessionChoice{TunnelID: "b1", Remember: true})
	browser, ok := d.browserByID("b1")
	if !ok || browser.EffectiveSessionRestoreMode() != route.SessionRestoreNever {
		t.Fatalf("remembered restore mode = %q, want never", browser.SessionRestoreMode)
	}
}

func TestNeverRestoreClearsPreviousTabsWithoutPrompt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-session.dpapi")
	session, err := browsersession.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := profile.Open(filepath.Join(t.TempDir(), "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutBrowser(route.Browser{ID: "b1", Name: "浏览器", SessionRestoreMode: route.SessionRestoreNever}); err != nil {
		t.Fatal(err)
	}
	if err := session.SetTunnelTabs("b1", []browsersession.Tab{{SiteName: "旧标签", URL: "https://example.com/"}}); err != nil {
		t.Fatal(err)
	}
	d := &desktopApp{store: store, session: session}
	slot := &browserHostSlot{browserID: "b1", startup: &browserStartup{}}
	if err := d.advanceBrowserStartupLocked(slot, "local"); err != nil {
		t.Fatal(err)
	}
	if session.Dirty("b1") || len(session.Tabs("b1")) != 0 {
		t.Fatal("never mode did not discard the previous session")
	}
	d.updateTunnelSession("b1", []browserprotocol.TabSnapshot{{URL: "https://first.test/private", KeepLogin: true}})
	d.updateTunnelSession("other", []browserprotocol.TabSnapshot{{URL: "https://other.test/work", KeepLogin: true}})
	reopened, err := browsersession.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Dirty("b1") || len(reopened.Tabs("other")) != 1 {
		t.Fatal("never-restore preference was not enforced per browser on disk")
	}
}

func TestSavingNeverRestoreDropsOnlyThisBrowsersSnapshot(t *testing.T) {
	dir := t.TempDir()
	store, err := profile.Open(filepath.Join(dir, "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	session, err := browsersession.Open(filepath.Join(dir, "browser-session.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	d := &desktopApp{store: store, session: session}
	for _, id := range []string{"a", "b"} {
		if err := store.PutBrowser(route.Browser{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
		d.updateTunnelSession(id, []browserprotocol.TabSnapshot{{URL: "https://example.test/" + id, KeepLogin: true}})
	}
	d.onBrowserSave(&application.CustomEvent{Data: map[string]any{"id": "a", "name": "a", "sessionRestoreMode": "never"}})
	if session.Dirty("a") || !session.Dirty("b") {
		t.Fatal("switching to never-restore should immediately remove only the selected browser's previous URLs")
	}
}

func TestSessionTabAllowedUsesTunnelWhitelist(t *testing.T) {
	store, err := profile.Open(filepath.Join(t.TempDir(), "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTunnelWhitelist("t1", []string{"internal.example.com"}); err != nil {
		t.Fatal(err)
	}
	d := &desktopApp{store: store}
	if !d.sessionTabAllowed("t1", "https://internal.example.com/dashboard") {
		t.Fatal("whitelisted session tab was rejected")
	}
	if !d.sessionTabAllowed("t1", "https://abc.internal.example.com/") {
		t.Fatal("whitelisted subdomain session tab was rejected")
	}
	for _, raw := range []string{
		"https://other.example.com/",
		"javascript:alert(1)",
		"file:///C:/secret.txt",
		"http://127.0.0.1:1/",
	} {
		if d.sessionTabAllowed("t1", raw) {
			t.Fatalf("unsafe session tab %q was accepted", raw)
		}
	}
}

// With the domain whitelist switched off, restored external tabs must survive
// a crash recovery while literal local targets stay blocked.
func TestSessionTabAllowedWithDomainWhitelistOff(t *testing.T) {
	store, err := profile.Open(filepath.Join(t.TempDir(), "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutBrowser(route.Browser{ID: "b1", Name: "B", RouteID: "r1", DisableDomainWhitelist: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutBrowser(route.Browser{ID: "local", Name: "本地"}); err != nil {
		t.Fatal(err)
	}
	d := &desktopApp{store: store}
	if !d.sessionTabAllowed("b1", "https://other.example.com/") {
		t.Fatal("external tab was rejected with the whitelist switched off")
	}
	for _, raw := range []string{"http://127.0.0.1:1/", "http://169.254.169.254/latest", "http://localhost:8080/"} {
		if d.sessionTabAllowed("b1", raw) {
			t.Fatalf("local target %q was restored with the whitelist off", raw)
		}
	}
	if d.sessionTabAllowed("local", "https://other.example.com/") {
		t.Fatal("local-only browser restored an external tab")
	}
}

func TestRecordRestoringTabClosureKeepsOtherSavedTabs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser-session.dpapi")
	session, err := browsersession.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const id = "b1"
	const url = "https://example.com/closed"
	if err := session.SetTunnelTabs(id, []browsersession.Tab{
		{SiteName: "山水", URL: url, KeepLogin: true},
		{SiteName: "山水", URL: url},
		{SiteName: "山水", URL: "https://example.com/still-open", KeepLogin: true},
	}); err != nil {
		t.Fatal(err)
	}
	host := &browserclient.Host{}
	d := &desktopApp{
		session: session, browserTunnelHost: map[string]string{id: id},
		browserHosts: map[string]*browserHostSlot{id: {host: host}},
	}
	d.recordBrowserState(host, browserclient.TunnelState{
		TunnelID: id, TabClosed: true,
		ClosedRestoreTab: &browserprotocol.TabSnapshot{Name: "山水", URL: url, KeepLogin: true},
	})
	reopened, err := browsersession.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tabs := reopened.Tabs(id)
	if len(tabs) != 2 || tabs[0].URL != url || tabs[0].KeepLogin || tabs[1].URL != "https://example.com/still-open" {
		t.Fatalf("the wrong session entries were removed: %+v", tabs)
	}
}

func TestRestoredPresetUsesStableIDAndOriginalOrigin(t *testing.T) {
	store, err := profile.Open(filepath.Join(t.TempDir(), "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []profile.Site{{ID: "first", Name: "renamed", BrowserID: "local", URL: "http://localhost:8081/", LoginMode: "persist", AllowedPermissions: []string{"clipboard"}}, {ID: "second", Name: "old", BrowserID: "local", URL: "http://localhost:8082/", LoginMode: "persist", AllowedPermissions: []string{"camera"}}} {
		if err := store.PutSite(s); err != nil {
			t.Fatal(err)
		}
	}
	d := &desktopApp{store: store}
	snap := browsersession.Tab{SiteID: "first", SiteName: "old", URL: "http://localhost:8082/", KeepLogin: true}
	opts := d.restoredTabOptions("local", snap)
	if opts.SiteID != "first" || opts.PermissionOrigin != "http://localhost:8081" || len(opts.Permissions) != 1 || opts.Permissions[0] != "clipboard" {
		t.Fatalf("wrong policy: %+v", opts)
	}
	snap.SiteID = "deleted"
	opts = d.restoredTabOptions("local", snap)
	if len(opts.Permissions) != 0 || opts.SiteID != "deleted" {
		t.Fatal("a missing preset inherited a namesake's grants")
	}
}

func TestHistoryTabRestoreSkipsNamesakePresetGrants(t *testing.T) {
	dir := t.TempDir()
	store, err := profile.Open(filepath.Join(dir, "profiles.dpapi"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	const id = "local"
	const address = "http://localhost:8081/article"
	if err := store.PutBrowser(route.Browser{ID: id, Name: "本地", RestoreTemporaryTabs: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSite(profile.Site{ID: "site-article", BrowserID: id, Name: "localhost:8081", URL: address, LoginMode: "persist", AllowWebRTC: true, AllowedPermissions: []string{"camera"}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "browser-session.dpapi")
	session, err := browsersession.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	d := &desktopApp{store: store, session: session}
	rows := []browserprotocol.TabSnapshot{
		{SiteID: "tab-one", Name: "localhost:8081", URL: address, KeepLogin: true},
		{SiteID: "tab-two", Name: "localhost:8081", URL: address, KeepLogin: false},
	}
	d.updateTunnelSession(id, rows)
	reopened, err := browsersession.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tabs := reopened.Tabs(id)
	if len(tabs) != len(rows) {
		t.Fatal("lost a history tab in the saved session")
	}
	for i, tab := range tabs {
		opts := d.restoredTabOptions(id, tab)
		if opts.SiteID != rows[i].SiteID || opts.KeepLogin != rows[i].KeepLogin || opts.PermissionOrigin != "" || opts.AllowWebRTC || len(opts.Permissions) != 0 {
			t.Fatalf("history tab acquired namesake permissions or changed profile: %+v", opts)
		}
	}
}
