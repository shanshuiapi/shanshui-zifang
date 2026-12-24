// This is browser-window code in the desktop application, outside website realms.
(async function startDesktopWindow() {
  const endpoint = Services.env.get('SHANSHUI_DESKTOP_SOCKET');
  if (!endpoint) {
    // A new browser window cannot share this profile's one-time controller.
    if (Services.env.get('SHANSHUI_STANDALONE') === '1') window.close();
    return;
  }
  Services.env.set('SHANSHUI_DESKTOP_SOCKET', '');
  const loaded = new Promise((resolve) => window.addEventListener('load', resolve, { once: true }));
  const socket = new WebSocket(endpoint);
  await new Promise((resolve, reject) => {
    socket.onopen = resolve;
    socket.onerror = () => reject(new Error('无法连接山水·子房窗口'));
  });
  try {
    await loaded;
    await window.delayedStartupPromise;
    if (Services.policies?.isAllowed('appUpdate') !== false) {
      throw new Error('浏览器未应用山水·子房的内核更新策略。');
    }
    const readyPref = 'browser.security_level.noscript_inited';
    if (!Services.prefs.getBoolPref(readyPref, false)) {
      await new Promise((resolve) => {
        const ready = () => {
          if (Services.prefs.getBoolPref(readyPref, false)) {
            Services.prefs.removeObserver(readyPref, ready);
            resolve();
          }
        };
        Services.prefs.addObserver(readyPref, ready);
        ready();
      });
    }
    const { setTabPermissions } = ChromeUtils.importESModule('resource:///shanshui/TabPermissions.sys.mjs');
    const { watchTabRequests } = ChromeUtils.importESModule('resource:///shanshui/TabRequests.sys.mjs');
    const { webrtcUI } = ChromeUtils.importESModule('resource:///modules/webrtcUI.sys.mjs');
    const { ExtensionParent } = ChromeUtils.importESModule(
      'resource://gre/modules/ExtensionParent.sys.mjs'
    );
    const { DownloadIntegration } = ChromeUtils.importESModule(
      'resource://gre/modules/DownloadIntegration.sys.mjs'
    );
    const tabs = new Map();
    const forBrowser = new WeakMap();
    const forNetworkTab = new Map();
    const grants = new Map();
    // Consult the requesting frame's native identity on every new RTC grant.
    // Content constructors alone cannot enforce policy for all frame types.
    function checkPeerConnection(request) {
      try {
        const frame = WindowGlobalParent.getByInnerWindowId(request.innerWindowID);
        const context = frame?.browsingContext;
        if (!context || context.currentWindowGlobal !== frame) return 'deny';
        const tab = forBrowser.get(context.top.embedderElement);
        if (!tab?.guarded || !tab.rtcOrigin || tab.tab.closing || tab.popupParent) return 'deny';
        return tab.rtcOrigin === frame.documentPrincipal?.originNoSuffix ? 'allow' : 'deny';
      } catch {
        // Gecko ignores exceptions from registered blockers. A frame that
        // disappears during the lookup must receive an explicit denial.
        return 'deny';
      }
    }
    webrtcUI.addPeerConnectionBlocker(checkPeerConnection);

    const send = (message) => socket.send(JSON.stringify(message));
    // Some observers can report events as they are registered. The host must
    // receive the window identity before it can dispatch any of those events.
    let startupEvents = [];
    const event = (method, params) => {
      if (startupEvents) startupEvents.push({ method, params });
      else send({ method, params });
    };
    const management = (type, fields) => event('desktop.management', { type, ...fields });
    const isWeb = (url) => /^https?:\/\//i.test(url);
    const trusted = Services.scriptSecurityManager.getSystemPrincipal();
    let timeZone = '';
    let serial = 0,
      creating = false,
      quitting = false,
      shortcuts = [];

    function stateFor(tab) {
      const browser = tab.linkedBrowser;
      const { tabId } = ExtensionParent.apiManager.global.tabTracker.getBrowserData(browser);
      if (!Number.isInteger(tabId) || tabId < 0) throw new Error('无法绑定标签页的访问规则');
      const state = {
        tabId,
        id: Services.uuid.generateUUID().toString(),
        tab,
        browser,
        nav: '',
        method: 'GET',
        guarded: false
      };
      tabs.set(state.id, state);
      forBrowser.set(browser, state);
      forNetworkTab.set(tabId, state);
      return state;
    }
    function state(id) {
      const tab = tabs.get(id);
      if (!tab) throw new Error('标签页已关闭');
      return tab;
    }
    const first = stateFor(gBrowser.selectedTab);
    let localTabOrder = [];
    let selectionEpoch = 0;
    let standalone;
    const { installNavigationBar } = ChromeUtils.importESModule('resource:///shanshui/NavigationBar.sys.mjs');
    const managed = tab => {
      const t = forBrowser.get(tab.linkedBrowser);
      return !!t?.guarded && !t.popupParent && !quitting;
    };
    const bar = installNavigationBar(window, {
      canControl: managed,
      currentPanel: () => standalone?.activePanel(),
      focusPage(tab) {
        if (standalone?.inPanel()) standalone.focusPanel();
        else tab.linkedBrowser.focus({ preventScroll: true });
      },
      submit(tab, text) {
        if (standalone && !standalone.canNavigate()) { bar.addressResult(tab, text, false); return; }
        management('address-submit', { context: forBrowser.get(tab.linkedBrowser).id, text });
      },
      navigate(tab, action) {
        if (standalone && (standalone.inPanel() || action === 'stop')) { standalone.panelAction(action); return; }
        const b = tab.linkedBrowser;
        if (action === 'back' && b.canGoBack) b.goBack();
        if (action === 'forward' && b.canGoForward) b.goForward();
        if (action === 'reload') b.reload();
        if (action === 'stop') b.stop();
      }
    });
    bar.setVisible(true);
    function installStandalone(keepLogin) {
      const { installStandaloneWindow } = ChromeUtils.importESModule('resource:///shanshui/StandaloneWindow.sys.mjs');
      const captionButtons = document.querySelector('#TabsToolbar > .titlebar-buttonbox-container');
      if (!captionButtons) throw new Error('浏览器内核缺少 Windows 标题栏控件');
      return installStandaloneWindow(window, {
        captionButtons,
        keepLogin,
        selectedContext: () => forBrowser.get(gBrowser.selectedBrowser)?.id,
        selectContext(id, home) {
          const t = tabs.get(id);
          if (!t?.guarded || t.popupParent || t.tab.closing) return false;
          const url = t.browser.currentURI.spec;
          if (home ? t !== first || url !== 'about:blank' : !isWeb(url)) return false;
          gBrowser.selectedTab = t.tab;
          // Gecko's tab switcher restores the previously focused element in
          // remote content once the selected browser is ready for input.
          return true;
        },
        action: fields => management('standalone-action', fields),
        navigationBar: bar
      });
    }
    const requests = watchTabRequests({
      tabs: forNetworkTab,
      win: window,
      send: (params) => event('shanshui.authorizeRequest', params),
      block: kind => management('request-blocked', { url: kind }),
      popup: (tab, request) => {
        if (request.method === 'GET')
          management('popup', { context: tab.popupParent, url: request.url });
        setTimeout(() => gBrowser.removeTab(tab.tab, { animate: false }), 0);
      }
    });
    gBrowser.tabContainer.addEventListener('TabOpen', (e) => {
      const tabState = stateFor(e.target);
      if (!creating) {
        const opener = e.target.openerTab || gBrowser.selectedTab;
        const openerID = forBrowser.get(opener.linkedBrowser)?.id;
        tabState.popupParent = openerID && openerID !== tabState.id ? openerID : standalone?.activeContext() || first.id;
        if (standalone) {
          // HTTP popups are held by TabRequests and handed to the host. Native
          // commands can also create a privileged about: tab with no HTTP
          // request. Never leave such an unbound tab visible or alive.
          tabState.expiry = window.setTimeout(() => {
            if (tabs.get(tabState.id) === tabState && !tabState.guarded && !tabState.tab.closing)
              gBrowser.removeTab(tabState.tab, { animate: false });
          }, 1500);
        }
      }
    });
    gBrowser.tabContainer.addEventListener('TabSelect', (e) => {
      if (!standalone || quitting) return;
      const t = forBrowser.get(e.target.linkedBrowser);
      if (!t?.popupParent) return;
      const opener = tabs.get(t.popupParent);
      if (opener?.guarded && !opener.tab.closing) gBrowser.selectedTab = opener.tab;
    });
    gBrowser.tabContainer.addEventListener('TabClose', (e) => {
      const tab = forBrowser.get(e.target.linkedBrowser);
      if (!tab) return;
      if (tab.expiry) window.clearTimeout(tab.expiry);
      tabs.delete(tab.id);
      forBrowser.delete(tab.browser);
      forNetworkTab.delete(tab.tabId);
      requests.closeTab(tab.id);
      Services.ppmm.sharedData.delete('shanshui.tab.' + tab.browser.browserId);
      Services.ppmm.sharedData.flush();
      if (!quitting && !tab.popupParent && socket.readyState === WebSocket.OPEN)
        event('browsingContext.contextDestroyed', { context: tab.id });
    });
    function doc(t, url = t.browser.currentURI.spec) {
      const current = t.browser.browsingContext?.currentWindowGlobal;
      return {
        url,
        title: current?.documentURI?.spec === url ? current.documentTitle || '' : '',
        canGoBack: t.browser.canGoBack,
        canGoForward: t.browser.canGoForward
      };
    }
    function reportDocument(t, url = t.browser.currentURI.spec, sameDocument = false) {
      event('desktop.document', { context: t.id, navigation: t.nav, sameDocument, ...doc(t, url) });
    }
    function updateBar(t, url = t.browser.currentURI.spec) {
      bar.update(t.tab, { ...doc(t, isWeb(url) ? url : ''), loading: !!t.loading });
    }
    gBrowser.tabContainer.addEventListener('TabAttrModified', (e) => {
      const t = forBrowser.get(e.target.linkedBrowser);
      if (!t?.guarded || socket.readyState !== WebSocket.OPEN) return;
      if (e.detail.changed.includes('image')) management('favicon', { context: t.id });
      if (e.detail.changed.includes('label')) reportDocument(t);
    });
    const WPL = Ci.nsIWebProgressListener;
    gBrowser.addTabsProgressListener({
      async onStateChange(browser, progress, request, flags, status) {
        const t = forBrowser.get(browser);
        if (!t?.guarded || !progress.isTopLevel || !(flags & WPL.STATE_IS_NETWORK)) return;
        let url = browser.currentURI.spec;
        let originalURL = '';
        try {
          const channel = request.QueryInterface(Ci.nsIChannel);
          url = channel.URI.spec;
          originalURL = channel.originalURI.spec;
        } catch {}
        if (!isWeb(url)) return;
        // Remote progress requests are recreated for each IPC notification.
        // originalURI stays with the navigation across HTTP redirects, while
        // the browser's currentURI and t.nav can already describe a later load.
        if (flags & WPL.STATE_STOP && (!t.loading || !originalURL || originalURL !== t.loadingURL)) return;
        if (flags & WPL.STATE_STOP && t.loadCommitted) {
          const navigation = t.nav;
          const current = browser.browsingContext?.currentWindowGlobal;
          let readyState;
          try {
            readyState = await current.getActor('ShanshuiPolicy').sendQuery('Shanshui:DocumentState');
          } catch { return; }
          // A reload can share the original URL with the previous request.
          // Only the current, completed document may end its loading state.
          if (!t.loading || t.tab.closing || socket.readyState !== WebSocket.OPEN || t.nav !== navigation ||
              browser.browsingContext?.currentWindowGlobal !== current || readyState !== 'complete') return;
        }
        if (flags & WPL.STATE_START) t.loading = true;
        if (flags & WPL.STATE_STOP) t.loading = false;
        updateBar(t, flags & WPL.STATE_START ? url : browser.currentURI.spec);
        if (flags & WPL.STATE_START) {
          t.nav = String(++serial);
          t.loadingURL = originalURL || url;
          t.loadCommitted = false;
          event('browsingContext.navigationStarted', { context: t.id, navigation: t.nav, url });
          let method = t.method;
          try {
            method = request.QueryInterface(Ci.nsIHttpChannel).requestMethod;
          } catch {}
          event('network.beforeRequestSent', {
            context: t.id,
            navigation: t.nav,
            request: { url, method }
          });
        }
        // A 204 leaves the existing document in place. Remote progress reports
        // this as an aborted channel and provides no HTTP response status.
        if (flags & WPL.STATE_STOP && standalone && !t.loadCommitted &&
            (Components.isSuccessCode(status) || status === Cr.NS_BINDING_ABORTED)) {
          event('desktop.navigationNoDocument', { context: t.id, navigation: t.nav });
        } else if (flags & WPL.STATE_STOP && Components.isSuccessCode(status)) {
          event('browsingContext.load', { context: t.id, navigation: t.nav, url: browser.currentURI.spec });
          reportDocument(t);
        }
      },
      onLocationChange(browser, progress, request, location, flags) {
        const t = forBrowser.get(browser);
        if (!t?.guarded || !progress.isTopLevel || !isWeb(location.spec)) return;
        updateBar(t, location.spec);
        if (flags & WPL.LOCATION_CHANGE_ERROR_PAGE) {
          event('browsingContext.navigationFailed', { context: t.id, navigation: t.nav, url: location.spec });
          return;
        }
        if (!(flags & WPL.LOCATION_CHANGE_SAME_DOCUMENT)) {
          t.loadCommitted = !!t.loading;
          event('browsingContext.navigationCommitted', { context: t.id, navigation: t.nav, url: location.spec });
        }
        // One snapshot keeps a same-document URL and its Back/Forward buttons in sync.
        reportDocument(t, location.spec, !!(flags & WPL.LOCATION_CHANGE_SAME_DOCUMENT));
      }
    });
    window.addEventListener(
      'keydown',
      (e) => {
        if (
          !e.isTrusted ||
          e.metaKey ||
          e.isComposing ||
          (!standalone && document.activeElement !== gBrowser.selectedBrowser && !bar.ownsFocus())
        )
          return;
        const t = forBrowser.get(gBrowser.selectedBrowser);
        const mods = Number(e.ctrlKey) | (Number(e.shiftKey) << 1) | (Number(e.altKey) << 2);
        if (standalone?.shortcut(e.keyCode, mods, e.repeat)) {
          e.preventDefault(); e.stopImmediatePropagation(); return;
        }
        const binding = shortcuts.find((b) => b.key === e.keyCode && b.mods === mods);
        if (!t || !binding) return;
        e.preventDefault();
        e.stopImmediatePropagation();
        // Native selection keeps page input in Gecko. The host's strip also
        // contains its home page and other profiles. Only walk the contiguous
        // run of ready tabs from this profile, including during key repeats.
        if (e.key === 'Tab' && e.ctrlKey && !e.altKey) {
          const index = localTabOrder.indexOf(t.id);
          const next = index >= 0 && tabs.get(localTabOrder[index + (e.shiftKey ? -1 : 1)]);
          if (next?.guarded && !next.popupParent && !next.tab.closing) {
            gBrowser.selectedTab = next.tab;
            next.browser.focus();
            management('tab-selected', { from: t.id, context: next.id, epoch: selectionEpoch, command: binding.command });
            return;
          }
        }
        if (bar.handleShortcut(binding)) return;
        if (!e.repeat || !binding.singlePress)
          management('shortcut', { context: t.id, command: binding.command });
      },
      true
    );
    document.addEventListener(
      'command',
      (e) => {
        if (standalone && e.isTrusted) {
          const cmd = e.target.getAttribute?.('command') || e.target.id;
          if (standalone.tabCommand(cmd)) {
            e.preventDefault();
            e.stopImmediatePropagation();
            return;
          }
          if (['cmd_newNavigatorTabNoEvent', 'cmd_newNavigatorTab', 'cmd_newNavigator', 'Tools:PrivateBrowsing', 'cmd_close', 'Browser:OpenLocation'].includes(cmd)) {
            e.preventDefault();
            e.stopImmediatePropagation();
            if (cmd === 'Tools:PrivateBrowsing') return;
            if (cmd === 'Browser:OpenLocation') standalone.shortcut(76, 1, false);
            else if (cmd === 'cmd_close') standalone.shortcut(87, 1, false);
            else standalone.shortcut(84, 1, false);
            return;
          }
        }
        if (
          !e.isTrusted ||
          ![
            'context-savelink',
            'context-saveimage',
            'context-savevideo',
            'context-saveaudio',
            'Browser:SavePage'
          ].includes(e.target.id)
        )
          return;
        const context =
          gContextMenu?.browser?.browsingContext || gBrowser.selectedBrowser.browsingContext;
        for (const url of [gContextMenu?.linkURL, gContextMenu?.mediaURL, context.currentURI?.spec])
          if (url) grants.set(context.top.id + '|' + url, Date.now() + 30000);
      },
      true
    );
    const checkDownload = DownloadIntegration.shouldBlockForParentalControls;
    DownloadIntegration.shouldBlockForParentalControls = async function (download) {
      const ctx = BrowsingContext.get(download.source.browsingContextId);
      const url = download.source.url,
        key = (ctx?.top.id || 0) + '|' + url;
      const allowed = (grants.get(key) || 0) >= Date.now();
      grants.delete(key);
      if (!allowed) {
        management('download-blocked', { url });
        return true;
      }
      return checkDownload.call(this, download);
    };
    ChromeUtils.registerWindowActor('ShanshuiPolicy', {
      child: {
        esModuleURI: 'resource:///shanshui/ShanshuiPolicyChild.sys.mjs',
        events: { DOMWindowCreated: { capture: true }, click: { capture: true } }
      },
      allFrames: true,
      matches: ['http://*/*', 'https://*/*']
    });
    const methods = {
      'app.close'() {
        quitting = true;
        setTimeout(() => Services.startup.quit(Ci.nsIAppStartup.eForceQuit), 0);
      },
      initialize({ keepLogin, shortcuts: keys, timeZone: selectedZone, standalone: ownWindow, taskbarID }) {
        shortcuts = keys || [];
        if (ownWindow && !standalone) {
          standalone = installStandalone(keepLogin);
          if (taskbarID) {
            const taskbar = Cc['@mozilla.org/windows-taskbar;1'].getService(Ci.nsIWinTaskbar);
            taskbar.setGroupIdForWindow(window, taskbarID);
          }
        }
        if (selectedZone) {
          // Full RFP forces UTC on each new realm. Set process defaults only for
          // this opt-in session, before permitting the first website to navigate.
          const defaults = Services.prefs.getDefaultBranch('');
          defaults.setStringPref('privacy.fingerprintingProtection.overrides', '+AllTargets,-JSDateTimeUTC');
          defaults.setBoolPref('privacy.fingerprintingProtection', true);
          defaults.setBoolPref('privacy.fingerprintingProtection.pbmode', true);
          defaults.setBoolPref('privacy.resistFingerprinting.pbmode', false);
          Services.prefs.unlockPref('privacy.resistFingerprinting');
          defaults.setBoolPref('privacy.resistFingerprinting', false);
          Services.prefs.lockPref('privacy.resistFingerprinting');
          // Switching to per-target protection detaches Gecko's native letterbox.
          // Reattach it to this standalone window before the first site navigates.
          if (ownWindow) {
            const { RFPHelper } = ChromeUtils.importESModule('resource://gre/modules/RFPHelper.sys.mjs');
            RFPHelper.init();
            if (RFPHelper.letterboxingEnabled && !gBrowser.tabbox.classList.contains('letterboxing')) {
              RFPHelper._attachWindow(window);
              window.addEventListener('unload', () => RFPHelper._detachWindow(window), { once: true });
            }
          }
          timeZone = selectedZone;
        }
        for (const key of ['signon.rememberSignons', 'signon.autofillForms']) {
          Services.prefs.unlockPref(key);
          Services.prefs.setBoolPref(key, keepLogin);
        }
      },
      'standalone.update'(model) {
        if (!standalone) throw new Error('窗口未启用独立模式');
        standalone.update(model);
        bar.appearance(model);
      },
      'tab.create'() {
        creating = true;
        try {
          const tab = gBrowser.addTrustedTab('about:blank', { inBackground: true, skipAnimation: true });
          return { context: forBrowser.get(tab.linkedBrowser).id };
        } finally {
          creating = false;
        }
      },
      async 'login.import'({ origin, username, password }) {
        const { PrivateBrowsingUtils } = ChromeUtils.importESModule('resource://gre/modules/PrivateBrowsingUtils.sys.mjs');
        if (PrivateBrowsingUtils.isWindowPrivate(window) || !Services.prefs.getBoolPref('signon.rememberSignons', false))
          throw new Error('当前浏览器不保留登录状态');
        const parsed = new URL(origin);
        if (!isWeb(origin) || parsed.username || parsed.password || !password || typeof username !== 'string')
          throw new Error('无效的网页密码');
        const login = Cc['@mozilla.org/login-manager/loginInfo;1'].createInstance(Ci.nsILoginInfo);
        login.init(parsed.origin, '', null, username, password, '', '');
        try {
          await Services.logins.addLoginAsync(login);
          return true;
        } catch (error) {
          if (error.message === 'This login already exists.') return false;
          throw new Error('浏览器未保存此条记录');
        }
      },
      'tab.bind'({ context, appearance }) {
        const tab = state(context);
        // Bind before allowing a tab to navigate, including restored and lazy tabs.
        if (timeZone) tab.browser.browsingContext.timezoneOverride = timeZone;
        tab.guarded = true;
        if (appearance) bar.appearance(appearance);
        updateBar(tab);
      },
      'chrome.appearance'(appearance) { bar.appearance(appearance); },
      'chrome.focusAddress'({ context, draft, start, end }) {
        const t = state(context);
        return t.tab === gBrowser.selectedTab && managed(t.tab) && bar.focus(draft, start, end);
      },
      'chrome.addressResult'({ context, text, valid }) {
        const t = state(context);
        return t.tab === gBrowser.selectedTab && managed(t.tab) && bar.addressResult(t.tab, text, valid);
      },
      'tab.close'({ context }) {
        gBrowser.removeTab(state(context).tab, { animate: false });
      },
      'tab.select'(neighbors) {
        selectionEpoch = neighbors.epoch;
        localTabOrder = neighbors.order || [];
        const tab = state(neighbors.context).tab;
        if (gBrowser.selectedTab !== tab) {
          gBrowser.selectedTab = tab;
          // The standalone window uses Gecko's native per-tab focus restore.
          if (standalone) return;
        }
        // A different profile can already have this tab selected, even if its
        // page has never received keyboard focus in the shared host window.
        if (neighbors.focusContent) tab.linkedBrowser.focus({ preventScroll: true });
      },
      'tab.navigate'({ context, url, reload }) {
        const t = state(context);
        if (!t.guarded || !isWeb(url)) throw new Error('无效网页地址');
        t.method = 'GET';
        updateBar(t, url);
        if (reload && t.browser.currentURI.spec === url) t.browser.reload();
        else t.browser.loadURI(Services.io.newURI(url), { triggeringPrincipal: trusted });
      },
      'tab.stop'({ context }) {
        const t = state(context);
        t.browser.stop();
        t.loading = false;
        updateBar(t);
      },
      'tab.history'({ context, delta }) {
        const b = state(context).browser;
        if (delta === -1 && b.canGoBack) b.goBack();
        else if (delta === 1 && b.canGoForward) b.goForward();
      },
      'tab.document'({ context }) {
        return doc(state(context));
      },
      async 'tab.favicon'({ context }) {
        const src = state(context).browser.mIconURL || '';
        if (!src.startsWith('data:image/')) return '';
        const image = new Image();
        image.src = src;
        try {
          await image.decode();
          const canvas = document.createElementNS('http://www.w3.org/1999/xhtml', 'canvas');
          canvas.width = canvas.height = 32;
          canvas.getContext('2d').drawImage(image, 0, 0, 32, 32);
          return canvas.toDataURL('image/png');
        } catch {
          return '';
        }
      },
      'tab.policy'({ context, origin, allowed, webRTC }) {
        const t = state(context);
        const policyOrigin = Services.io.newURI(origin).prePath;
        const stop = [];
        if (!webRTC && t.rtcOrigin) stop.push('screen');
        for (const type of ['camera', 'microphone']) {
          if (t.rtcOrigin && t.mediaPermissions?.[type] && (!webRTC || !allowed?.[type])) stop.push(type);
        }
        t.rtcOrigin = webRTC ? policyOrigin : '';
        t.mediaPermissions = allowed;
        if (stop.length && webrtcUI.browserHasStreams(t.browser)) {
          webrtcUI.clearPermissionsAndStopSharing(stop, t.browser);
        }
        setTabPermissions(t.browser.browsingContext, origin, allowed);
        Services.ppmm.sharedData.set('shanshui.tab.' + t.browser.browserId, {
          origin: policyOrigin,
          allowed,
          webRTC: !!webRTC
        });
        Services.ppmm.sharedData.flush();
        return !webRTC && !!t.browser.browsingContext.currentWindowGlobal?.hasActivePeerConnections();
      },
      'request.decide': requests.decide
    };
    // Browser console messages may contain sensitive data. Forward only a public
    // vendor error code, never arbitrary webpage console text, tokens or URLs.
    const consoleListener = {
      observe(entry) {
        const msg = entry.wrappedJSObject;
        if (!msg || !['warn', 'error'].includes(msg.level)) return;
        const text = typeof msg.arguments?.[0] === 'string' ? msg.arguments[0] : '';
        if (
          /^\[Cloudflare Turnstile\] Error: [0-9]{6}\.?$/.test(text) ||
          text.startsWith('Failed to initialize Turnstile:')
        ) {
          event('log.entryAdded', {
            type: 'console',
            level: msg.level,
            text: text.startsWith('Failed to initialize') ? 'Failed to initialize Turnstile:' : text
          });
        }
      }
    };
    Services.obs.addObserver(consoleListener, 'console-api-log-event');
    send({
      type: 'desktop.hello',
      pid: Services.appinfo.processID,
      handle: window.docShell.treeOwner.QueryInterface(Ci.nsIBaseWindow).nativeHandle,
      context: first.id
    });
    for (const message of startupEvents) send(message);
    startupEvents = null;
    socket.onmessage = async (e) => {
      const { id, method, params } = JSON.parse(e.data);
      if (!id && method === 'tab.order') {
        if (params.epoch === selectionEpoch) localTabOrder = params.order || [];
        return;
      }
      try {
        if (!Object.hasOwn(methods, method)) throw new Error('不支持的浏览器操作');
        const result = await methods[method](params);
        send({ id, type: 'success', result: result ?? null });
      } catch (error) {
        send({ id, type: 'error', error: 'browser', message: String(error) });
      }
    };
    window.addEventListener(
      'unload',
      () => {
        if (standalone && !quitting && socket.readyState === WebSocket.OPEN) standalone.closing();
        quitting = true;
        standalone?.destroy();
        bar.destroy();
        Services.obs.removeObserver(consoleListener, 'console-api-log-event');
        webrtcUI.removePeerConnectionBlocker(checkPeerConnection);
      },
      { once: true }
    );
    socket.onclose = () => {
      quitting = true;
      requests.close();
      Services.startup.quit(Ci.nsIAppStartup.eForceQuit);
    };
  } catch (error) {
    socket.send(JSON.stringify({ type: 'desktop.error', error: String(error) }));
    socket.close();
    throw error;
  }
})().catch((error) => {
  Cu.reportError(error);
  Services.startup.quit(Ci.nsIAppStartup.eForceQuit);
});
