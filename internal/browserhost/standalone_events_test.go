//go:build windows

package browserhost

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shanshuiapi/shanshui-zifang/internal/browserprotocol"
	"github.com/shanshuiapi/shanshui-zifang/internal/mullvad"
)

func TestStandaloneHistoryOpenRejectsStaleOrPrivateActions(t *testing.T) {
	for _, scenario := range []string{"different tab", "inactive", "temporary", "foreign profile", "wrong sender", "restore prompt", "domain prompt", "waiting", "offline", "local only", "removed forward", "credentials"} {
		t.Run(scenario, func(t *testing.T) {
			b, source := standaloneFixture(t, "history")
			var out bytes.Buffer
			b.out = &out
			b.profiles = map[string]*standaloneProfile{"persistent": source.profile}
			m := standaloneMessage{ManagementEvent: mullvad.ManagementEvent{Type: "standalone-action", Context: source.context, URL: source.entry}, Action: "history-open", ID: source.id}
			switch scenario {
			case "different tab":
				m.ID = "other"
			case "inactive":
				b.active = &standaloneTab{profile: source.profile}
			case "temporary":
				source.keep = false
			case "foreign profile":
				source.profile = &standaloneProfile{key: "persistent"}
			case "wrong sender":
				m.Type = "shortcut"
			case "restore prompt":
				b.restoreCount = 1
			case "domain prompt":
				source.panel.Kind = "domain"
			case "waiting":
				source.panel.Kind = "waiting"
			case "offline":
				b.status = "offline"
			case "local only":
				b.status = "local"
			case "removed forward":
				m.URL = "http://127.0.0.1:8081/"
			case "credentials":
				m.URL = "https://user:secret@site.test/"
			}
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := b.event(source.profile, mullvad.Event{Method: "desktop.management", Params: raw}); err != nil {
				t.Fatal(err)
			}
			if b.dirty || len(b.tabs) != 1 || out.Len() != 0 {
				t.Fatal("refused history action changed the window or emitted a manager event")
			}
		})
	}
}

func TestStandaloneHistoryOpenRechecksAddressAndPolicy(t *testing.T) {
	b, source := standaloneFixture(t, "history")
	for _, raw := range []string{
		"", "about:blank", "javascript:alert(1)", "file:///page", "data:text/plain,hi", "//site.test/", "site.test", "https:///path",
		"https://@site.test/", "http://user@site.test/", "https://site.test:65536/", "https://site.test:/", "https://site.test/\\other",
		"https://site.test/a b", "http://[site.test]/", "http://[::1%25eth0]/", addressPolicyOrigin, "https://HOME.shanshui.invalid.:444/path",
	} {
		if _, ok := b.historyTabOptions(raw); ok {
			t.Errorf("accepted invalid history address %q", raw)
		}
	}
	if _, ok := b.historyTabOptions("http://[::1]:8001/test"); !ok {
		t.Fatal("rejected a syntactically valid IPv6 forward before route checks")
	}
	const raw = "https://site.test/document?part=1#section"
	options, ok := b.historyTabOptions(raw)
	if !ok || !options.KeepLogin || !strings.HasPrefix(options.SiteID, "tab-") || options.PolicyURL != addressPolicyOrigin {
		t.Fatal("missing ordinary history tab policy")
	}
	policy, err := NewNavigationPolicyWithHosts(options.PolicyURL, b.policy.AllowHosts)
	if err != nil {
		t.Fatal(err)
	}
	target := &standaloneTab{id: "history", policy: policy, allowExternal: true}
	source.approved = raw
	if b.checkURL(target, raw, "GET") || target.panel.Kind != "domain" || target.approved != "" || source.approved != raw {
		t.Fatal("history inherited the prior tab's origin or one-time approval")
	}
	b.policy.Home.Bookmarks = []browserprotocol.HomeLink{
		{URL: raw, Site: &browserprotocol.SiteSettings{ID: "first", KeepLogin: true, AllowWebRTC: true}},
		{URL: "https://SITE.test:443/document/", Site: &browserprotocol.SiteSettings{ID: "second", KeepLogin: false, Permissions: []string{"camera"}}},
	}
	options, ok = b.historyTabOptions(raw)
	if !ok || options.KeepLogin || !strings.HasPrefix(options.SiteID, "tab-") || options.PolicyURL != addressPolicyOrigin || options.PermissionOrigin != "" || options.AllowWebRTC || len(options.Permissions) != 0 {
		t.Fatal("a temporary preset became persistent or history inherited preset grants")
	}
	if other, ok := b.historyTabOptions("https://site.test:8443/document"); !ok || !other.KeepLogin {
		t.Fatal("a different origin inherited the temporary preset")
	}
}

func TestStandaloneHistoryTemporaryProfilesAreIndependent(t *testing.T) {
	b, _ := standaloneFixture(t, "history")
	b.policy.Home.Bookmarks = []browserprotocol.HomeLink{
		{URL: "https://site.test/a", Site: &browserprotocol.SiteSettings{ID: "site-a"}},
		{URL: "https://site.test/b", Site: &browserprotocol.SiteSettings{ID: "site-b"}},
	}
	profiles := map[string]bool{}
	for _, path := range []string{"/a", "/b", "/a"} {
		opts, ok := b.historyTabOptions("https://site.test" + path)
		if !ok || opts.KeepLogin || !strings.HasPrefix(opts.SiteID, "tab-") {
			t.Fatal("reopened temporary page lost its independent identity")
		}
		key := mullvadProfileKey(opts.SiteID, opts.KeepLogin)
		if profiles[key] {
			t.Fatal("history reopened two temporary pages in the same profile")
		}
		profiles[key] = true
	}
}

func TestStandaloneLocalHomeSelection(t *testing.T) {
	b, page := standaloneFixture(t, "local-home")
	page.url = page.entry
	home := &standaloneTab{id: "home", context: "home-context", home: true, profile: page.profile}
	b.tabs = []*standaloneTab{home, page}
	m := standaloneMessage{ManagementEvent: mullvad.ManagementEvent{Type: "standalone-action"}, Action: "select", ID: home.id, Local: true}
	// A nil session makes an accidental second Gecko selection fail this test.
	if err := b.action(page.profile, page, m); err != nil {
		t.Fatal(err)
	}
	if b.active != home || !b.dirty {
		t.Fatal("local Home selection did not catch up the controller")
	}
	b.dirty = false
	m.ID = page.id
	if err := b.action(home.profile, home, m); err != nil {
		t.Fatal(err)
	}
	if b.active != page || !b.dirty {
		t.Fatal("returning from Home did not catch up the controller")
	}
	b.restoreCount, b.dirty, m.ID = 2, false, home.id
	if err := b.action(page.profile, page, m); err != nil {
		t.Fatal(err)
	}
	if b.active != page || b.dirty {
		t.Fatal("local selection bypassed the restore choice")
	}
	b.restoreCount = 0
	if err := b.action(&standaloneProfile{}, page, m); err != nil {
		t.Fatal(err)
	}
	if b.active != page || b.dirty {
		t.Fatal("a foreign profile changed the Home selection")
	}
}

func TestStandaloneDocumentPublishesOnlyChangedState(t *testing.T) {
	b, tab := standaloneFixture(t, "A")
	var output bytes.Buffer
	b.out = &output
	tab.url, tab.title, tab.navigation, tab.loading = tab.entry, "Site", "nav1", true
	params := map[string]any{"context": tab.context, "navigation": tab.navigation, "url": tab.url, "title": tab.title}
	check := func(method string, wantDirty bool, wantEvents ...string) {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		b.dirty = false
		output.Reset()
		if err := b.event(tab.profile, mullvad.Event{Method: method, Params: raw}); err != nil {
			t.Fatal(err)
		}
		var events []string
		decoder := json.NewDecoder(&output)
		for decoder.More() {
			var e controlEvent
			if err := decoder.Decode(&e); err != nil {
				t.Fatal(err)
			}
			events = append(events, e.Event)
		}
		if b.dirty != wantDirty || !slices.Equal(events, wantEvents) {
			t.Fatalf("%s: dirty=%v events=%v, want dirty=%v events=%v", method, b.dirty, events, wantDirty, wantEvents)
		}
	}

	check("desktop.document", false)
	params["title"] = "New title"
	check("desktop.document", true)
	params["canGoForward"] = true
	check("desktop.document", false, "state")
	params["url"] = "https://site.test/page"
	check("browsingContext.navigationCommitted", true, "state", "tabs-snapshot")
	check("desktop.document", true)
	check("browsingContext.navigationCommitted", false)
	check("browsingContext.load", true, "state")
	check("browsingContext.load", false)
	params["url"] = "https://site.test/page#section"
	params["sameDocument"] = true
	check("desktop.document", true, "state", "tabs-snapshot")
	if tab.url != params["url"] || tab.title != "New title" || !tab.canForward || tab.loading {
		t.Fatalf("document state was not retained: %+v", tab)
	}
}

func TestStandaloneRestoredTabUsesTitleOfDisplayedURL(t *testing.T) {
	b, tab := standaloneFixture(t, "browser-A")
	const old = "https://google.example/"
	const target = "https://ip138.example/"
	const final = "https://lookup.example:8443/result?private=1"
	tab.name, tab.entry = "google.example", target
	if row := tab.view(tab.profile, true); row.Title != "ip138.example" || row.URL != target {
		t.Fatalf("initial restored row = %+v", row)
	}
	tab.url, tab.title, tab.favicon = old, "Old document", "old-icon"
	event := func(method, nav, url, title string) {
		t.Helper()
		params, err := json.Marshal(map[string]string{"context": tab.context, "navigation": nav, "url": url, "title": title})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.event(tab.profile, mullvad.Event{Method: method, Params: params}); err != nil {
			t.Fatal(err)
		}
	}
	event("browsingContext.navigationStarted", "2", target, "")
	if row := tab.view(tab.profile, true); row.Title != "ip138.example" || row.Favicon != "" {
		t.Fatalf("pending row = %+v", row)
	}
	event("browsingContext.navigationCommitted", "2", final, "")
	event("browsingContext.load", "1", old, "")
	event("desktop.document", "1", final, "Superseded navigation")
	event("desktop.document", "2", old, "Old document")
	if row := tab.view(tab.profile, true); row.Title != "lookup.example:8443" || row.URL != final || row.Favicon != "" || !row.Loading {
		t.Fatalf("redirect row = %+v", row)
	}
	event("desktop.document", "2", final, "IP lookup")
	if row := tab.view(tab.profile, true); row.Title != "IP lookup" {
		t.Fatalf("document row = %+v", row)
	}
	tab.panel = standalonePanel{Kind: "error", URL: target, CanRetry: true}
	if row := tab.view(tab.profile, true); row.Title != "ip138.example" {
		t.Fatalf("error row = %+v", row)
	}
	if tab.name != "google.example" || tab.siteID != "site" {
		t.Fatal("display name changed preset identity")
	}
}

func TestStandaloneInitialNoContentResponse(t *testing.T) {
	b, tab := standaloneFixture(t, "no-content")
	tab.requested, tab.navigation, tab.loading = tab.entry, "2", true
	finish := func(navigation string) {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"context": tab.context, "navigation": navigation})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.event(tab.profile, mullvad.Event{Method: "desktop.navigationNoDocument", Params: raw}); err != nil {
			t.Fatal(err)
		}
	}
	finish("1")
	if !tab.loading || tab.panel.Kind != "" {
		t.Fatal("superseded request stopped the current request")
	}
	finish("2")
	if tab.loading || tab.url != "" || tab.panel.Kind != "no-content" || tab.panel.URL != tab.entry || !b.dirty {
		t.Fatalf("completed empty tab: %+v", tab)
	}
	if err := b.navigation(tab, "back"); err != nil || tab.loading || tab.panel.Kind != "" || tab.displayAddress() != "" {
		t.Fatal("Back did not return the tab to its blank page", err)
	}
}

func TestStandaloneTabMenuAddresses(t *testing.T) {
	const entry, committed, dest = "https://site.test/start", "https://site.test/ready", "https://other.test/next"
	for _, tc := range []struct {
		name   string
		tab    standaloneTab
		want   string
		reload bool
	}{
		{"blank", standaloneTab{}, "", false},
		{"committed", standaloneTab{entry: entry, url: committed, requested: dest}, committed, true},
		{"opening", standaloneTab{entry: entry, loading: true}, entry, false},
		{"navigating", standaloneTab{entry: entry, requested: dest, loading: true}, dest, false},
		{"approval", standaloneTab{url: committed, panel: standalonePanel{Kind: "domain", URL: dest}}, dest, false},
		{"error", standaloneTab{url: committed, panel: standalonePanel{Kind: "error", URL: dest, CanRetry: true}}, dest, true},
		{"blocked post", standaloneTab{panel: standalonePanel{Kind: "blocked", URL: dest}}, dest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tab.displayAddress(); got != tc.want || tc.tab.canReload() != tc.reload {
				t.Fatalf("menu address=%q canReload=%v", got, tc.tab.canReload())
			}
		})
	}
}

func TestStandaloneCloseDistinguishesNamesakesAndDuplicatePresets(t *testing.T) {
	for _, tc := range []struct {
		id, name  string
		stillOpen bool
	}{{"private", "站点", false}, {"", "站点", false}, {"site", "旧名称", true}} {
		b, kept := standaloneFixture(t, "browser")
		var out bytes.Buffer
		b.out = &out
		closed := &standaloneTab{id: "t3", siteID: tc.id, name: tc.name, profile: kept.profile}
		b.tabs = append(b.tabs, closed)
		if err := b.closeTab(closed, true); err != nil {
			t.Fatal(err)
		}
		var ev controlEvent
		if err := json.NewDecoder(&out).Decode(&ev); err != nil || ev.Event != "tab-closed" || ev.SiteID == nil || *ev.SiteID != tc.id || ev.SiteStillOpen != tc.stillOpen {
			t.Fatalf("wrong identity or last-tab status for %q: %+v %v", tc.id, ev, err)
		}
	}
}

func TestStandaloneTabMenuBulkClose(t *testing.T) {
	for _, tc := range []struct {
		action string
		closed int
	}{{"close-others", 3}, {"close-right", 2}} {
		t.Run(tc.action, func(t *testing.T) {
			b, target := standaloneFixture(t, "menu-test")
			var out bytes.Buffer
			b.out = &out
			home := &standaloneTab{id: "home", home: true, profile: target.profile}
			leftProfile := &standaloneProfile{key: "left", tempDir: t.TempDir()}
			rightProfile := &standaloneProfile{key: "right", tempDir: t.TempDir()}
			left := &standaloneTab{id: "left", profile: leftProfile, entry: "https://left.test/"}
			b.profiles = map[string]*standaloneProfile{target.profile.key: target.profile, leftProfile.key: leftProfile, rightProfile.key: rightProfile}
			b.tabs = []*standaloneTab{home, left, target, {id: "right1", profile: rightProfile}, {id: "right2", profile: rightProfile}}
			m := standaloneMessage{ManagementEvent: mullvad.ManagementEvent{Type: "standalone-action"}, Action: tc.action, ID: target.id}
			if err := b.action(target.profile, target, m); err != nil {
				t.Fatal(err)
			}
			if b.tabs[0] != home || b.active != target || len(b.tabs) != 5-tc.closed || b.tabByID("right1") != nil || b.tabByID("right2") != nil {
				t.Fatal("incorrect surviving tabs")
			}
			if got := bytes.Count(out.Bytes(), []byte("\"tabs-snapshot\"")); got != 1 {
				t.Fatalf("%d snapshots", got)
			}
			if got := bytes.Count(out.Bytes(), []byte("\"tab-closed\"")); got != tc.closed {
				t.Fatalf("%d closures", got)
			}
			if _, err := os.Stat(rightProfile.tempDir); !os.IsNotExist(err) {
				t.Fatal("removed private profile was retained")
			}
			if tc.action == "close-right" && (b.tabByID("left") != left || b.profiles["left"] != leftProfile) {
				t.Fatal("left sibling was closed")
			}
		})
	}
}

// A background tab keeps its own session and grants when copied, even while
// another profile is visible. A domain prompt requires a new choice per copy.
func TestStandaloneGeckoTabCommands(t *testing.T) {
	dir := os.Getenv("SHANSHUI_STANDALONE_TEST_RUNTIME")
	if dir == "" {
		t.Skip("requires the pinned Mullvad runtime")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t.Setenv("SHANSHUI_MULLVAD_DIR", dir)
	var out bytes.Buffer
	b := standaloneBrowser{id: "tab-command-test", ctx: t.Context(), out: &out, profiles: make(map[string]*standaloneProfile)}
	if err := b.engine.enableMullvad("shanshui-browser.exe", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer b.engine.mullvadRejectProxy.Close()
	defer b.releaseProfiles()
	if _, err := b.command(controlCommand{Identity: b.id, Cmd: "tunnel-open", Status: "connected", AllowExternal: true}); err != nil {
		t.Fatal(err)
	}
	home := b.active
	const unlisted = "https://other.invalid/document"
	const site = "http://127.0.0.1:9899"
	options := PageOptions{SiteID: "ephemeral-source", PolicyURL: site, PermissionOrigin: site, Permissions: []string{"clipboard"}, AllowWebRTC: true}
	if err := b.openTab("临时站点", unlisted, options, false); err != nil {
		t.Fatal(err)
	}
	source := b.active
	if source.panel.Kind != "domain" {
		t.Fatalf("unexpected panel: %+v", source.panel)
	}
	if err := b.selectTab(home); err != nil {
		t.Fatal(err)
	}
	action := func(name string, target *standaloneTab) {
		t.Helper()
		m := standaloneMessage{ManagementEvent: mullvad.ManagementEvent{Type: "standalone-action"}, Action: name, ID: target.id}
		if err := b.action(b.active.profile, b.active, m); err != nil {
			t.Fatal(name, err)
		}
	}
	action("duplicate-tab", source)
	duplicate := b.active
	if duplicate == source || !slices.Equal(b.tabs, []*standaloneTab{home, source, duplicate}) {
		t.Fatal("duplicate is not immediately after its source")
	}
	if duplicate.profile != source.profile || duplicate.keep || duplicate.siteID != source.siteID {
		t.Fatal("duplicate did not keep its private profile")
	}
	if duplicate.policy == source.policy || duplicate.policy.Origin() != source.policy.Origin() || duplicate.permissionOrigin != source.permissionOrigin || duplicate.webRTC != source.webRTC || !maps.Equal(duplicate.allowed, source.allowed) {
		t.Fatal("duplicate did not preserve its source permissions")
	}
	if duplicate.panel.Kind != "domain" || duplicate.panel.URL != unlisted || duplicate.approved != "" || source.panel.Kind != "domain" {
		t.Fatal("duplicate inherited the source authorization")
	}
	if err := b.selectTab(home); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	action("close-right", source)
	if b.active != source || !slices.Equal(b.tabs, []*standaloneTab{home, source}) {
		t.Fatal("wrong survivor")
	}
	if bytes.Count(out.Bytes(), []byte("\"tabs-snapshot\"")) != 1 {
		t.Fatalf("expected one snapshot for bulk action: %s", &out)
	}
	if err := b.closeTab(source, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.profiles[source.profile.key]; ok || b.active != home {
		t.Fatal("last temporary tab did not release its own profile")
	}
}
