// All controls live in browser.xhtml. A website cannot inspect the tab strip,
// send its commands or draw into an authorization prompt.
import { createTabSearch } from './TabSearch.sys.mjs';
import { createHistoryPanel } from './HistoryPanel.sys.mjs';

const HTML = 'http://www.w3.org/1999/xhtml';

export function installStandaloneWindow(win, { captionButtons, selectedContext, selectContext, action, navigationBar, keepLogin }) {
  const doc = win.document;
  const browser = doc.getElementById('browser');
  const browserPosition = browser.style.position;
  browser.style.position = 'relative';
  const nav = doc.getElementById('shanshui-navigation');
  let model, displayedPanel = '', query = '', page = 0;
  let homeData, homeDataKey = '', homeRevision = 0, homeOwner = '', displayedHome = '';
  let optimisticSelection = null;
  let pendingOrder = null, drag = null, dragFrame = null, ignoreDragClick = false;
  const buttons = new Map();
  const element = (tag, text = '') => {
    const el = doc.createElementNS(HTML, tag);
    if (text) el.textContent = text;
    return el;
  };
  function surface(id, anchor, after = false) {
    const host = element('div');
    host.id = id;
    const shadow = host.attachShadow({ mode: 'open' });
    const sheet = element('link');
    sheet.rel = 'stylesheet';
    sheet.href = 'resource:///shanshui/StandaloneWindow.css';
    shadow.append(sheet);
    anchor.parentElement.insertBefore(host, after ? anchor.nextElementSibling : anchor);
    return { host, shadow };
  }
  const strip = surface('shanshui-tabs', nav);
  const pageArea = surface('shanshui-internal', browser);
  const feedback = surface('shanshui-notice', pageArea.host);
  const statusBar = surface('shanshui-status', browser, true);
  const protections = element('span'), sessionName = element('span');
  const showFailures = button('', () => showHome());
  showFailures.className = 'restore-summary';
  showFailures.hidden = true;
  statusBar.shadow.append(protections, showFailures, sessionName);
  const brand = element('span', '山水·子房浏览器');
  brand.className = 'brand';
  const homeButton = button('', () => showHome());
  homeButton.className = 'home-button';
  homeButton.title = '主页 (Alt+Home)';
  homeButton.setAttribute('aria-label', '主页');
  homeButton.addEventListener('mousedown', event => {
    if (!event.isTrusted || event.button !== 0) return;
    event.preventDefault();
    showHome(true);
  });
  const list = element('div');
  list.setAttribute('role', 'tablist');
  list.setAttribute('aria-label', '浏览标签');
  const viewport = element('div');
  viewport.className = 'tab-viewport';
  const scrollLeft = button('‹', () => scrollTabs(-140));
  const scrollRight = button('›', () => scrollTabs(140));
  for (const [control, direction, label] of [[scrollLeft, 'left', '向左滚动标签'], [scrollRight, 'right', '向右滚动标签']]) {
    control.className = 'tab-scroll';
    control.dataset.direction = direction;
    control.setAttribute('aria-label', label);
    control.title = label;
    control.hidden = true;
    control.addEventListener('mousedown', keepPageFocus);
  }
  const search = createTabSearch(win, {
    element, button, orderedTabs, activeID,
    iconFor: id => buttons.get(id).icon.cloneNode(false),
    canOpen: () => !drag && canNavigate(),
    activate(id) { if (id === activeID()) revealTab(id); else select(id); }
  });
  const history = createHistoryPanel(win, {
    element, button, keepLogin,
    canOpen: () => !drag && canNavigate() && !doc.fullscreenElement,
    beforeOpen() { search.close(true); closeContextMenu(true); },
    open: url => send('history-open', { id: activeID(), url })
  });
  navigationBar.addTool(history.trigger);
  viewport.append(scrollLeft, list, scrollRight, search.trigger);
  const contextMenu = element('div');
  contextMenu.className = 'tab-menu tab-context-menu';
  contextMenu.setAttribute('role', 'menu');
  contextMenu.setAttribute('aria-label', '标签菜单');
  contextMenu.hidden = true;
  let contextID = '', contextIndex = 0, contextFocus = null;
  const contextItems = new Map();
  for (const [action, label] of [
    ['copy-address', '复制地址'], ['reload-tab', '重新加载'],
    ['duplicate-tab', '复制标签页'], ['close', '关闭标签'],
    ['close-others', '关闭其他标签'], ['close-right', '关闭右侧标签']
  ]) {
    const item = button(label, () => runContextAction(action));
    item.setAttribute('role', 'menuitem');
    item.tabIndex = -1;
    item.dataset.action = action;
    contextItems.set(action, item);
    contextMenu.append(item);
  }
  const body = element('main');
  body.tabIndex = -1;
  pageArea.shadow.append(body);
  const notice = element('div');
  notice.setAttribute('role', 'status');
  feedback.shadow.append(notice);
  feedback.host.hidden = true;

  function button(label, callback) {
    const el = element('button', label);
    el.type = 'button';
    el.addEventListener('click', event => { if (event.isTrusted && !el.disabled) callback(event); });
    return el;
  }
  function send(type, fields = {}, context = selectedContext()) {
    if (context && model) action({ action: type, context, ...fields });
  }
  function keepPageFocus(event) {
    if (event.isTrusted && event.button === 0) event.preventDefault();
  }
  function activeID() {
    return optimisticSelection?.id ?? model?.active;
  }
  function orderedTabs() {
    if (!pendingOrder) return model?.tabs.filter(tab => !tab.home) || [];
    const tabs = new Map(model.tabs.map(tab => [tab.id, tab]));
    return pendingOrder.map(id => tabs.get(id)).filter(Boolean);
  }
  function updateScroll() {
    const overflow = list.scrollWidth > viewport.clientWidth + 1;
    scrollLeft.hidden = scrollRight.hidden = !overflow;
    search.trigger.hidden = !overflow || viewport.hidden;
    scrollLeft.disabled = list.scrollLeft <= 1;
    scrollRight.disabled = list.scrollLeft + list.clientWidth >= list.scrollWidth - 1;
  }
  function showHome(localOnly = false) {
    const home = model?.tabs.find(tab => tab.home);
    if (model?.ready && home) select(home.id, localOnly);
  }
  function scrollTabs(distance) {
    list.scrollBy({ left: distance, behavior: 'instant' });
    updateScroll();
  }
  list.addEventListener('scroll', updateScroll);
  list.addEventListener('wheel', event => {
    if (!event.isTrusted || event.ctrlKey || list.scrollWidth <= list.clientWidth) return;
    const unit = event.deltaMode === 1 ? 20 : event.deltaMode === 2 ? list.clientWidth : 1;
    const distance = (Math.abs(event.deltaX) > Math.abs(event.deltaY) ? event.deltaX : event.deltaY) * unit;
    if (!distance) return;
    event.preventDefault();
    scrollTabs(distance);
  }, { passive: false });
  const resizeObserver = win.ResizeObserver ? new win.ResizeObserver(() => {
    updateScroll();
    if (!drag && !scrollLeft.hidden) revealTab(activeID());
  }) : null;
  resizeObserver?.observe(viewport);
  function revealTab(id) {
    const row = buttons.get(id);
    if (!row) return;
    const reduceMotion = win.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
    row.box.scrollIntoView({
      block: 'nearest',
      inline: 'nearest',
      behavior: reduceMotion ? 'auto' : 'smooth'
    });
    updateScroll();
  }
  function select(id, localOnly = false) {
    const target = model?.tabs.find(t => t.id === id);
    const from = selectedContext();
    if (!target || !from || target.context === from) return;
    // Restore the content frame before Gecko starts its tab switch, so its
    // native focus manager can restore the page's previously focused input.
    const leavingHome = model.ready && target.web && target.context && activePanel()?.kind === 'home';
    if (leavingHome) renderPanel({});
    const local = !!(model.ready && target.context && (target.web || (target.home && homeData)) &&
      selectContext(target.context, !!target.home));
    if (leavingHome && !local) renderPanel(activePanel() || {});
    if (localOnly && !local) return;
    closeContextMenu();
    if (local) observeGeckoSelection();
    send('select', { id, local }, from);
  }
  const add = button('', () => send('new'));
  add.className = 'tab-add';
  add.title = '新标签页 (Ctrl+T)';
  add.setAttribute('aria-label', '新标签页');
  // Keep the original XUL controls in the light DOM. Gecko supplies their
  // system commands and Windows non-client hit targets (including Snap).
  strip.shadow.append(brand, homeButton, viewport, add, element('slot'), contextMenu, search.panel, history.panel);
  strip.host.append(captionButtons);
  function currentTab() {
    const context = selectedContext();
    return model?.tabs.find(t => t.context && t.context === context);
  }
  function observeGeckoSelection() {
    history.close();
    const tab = currentTab();
    if (!model?.ready || (!tab?.web && !(tab?.home && homeData)) || tab.id === activeID()) return;
    const previous = buttons.get(activeID());
    const next = buttons.get(tab.id);
    if (!next && !tab.home) return;
    optimisticSelection = { id: tab.id, context: tab.context };
    renderStatus();
    search.close();
    search.trigger.disabled = !canNavigate();
    closeContextMenu();
    if (previous) markSelected(previous, false);
    homeButton.setAttribute('aria-pressed', String(!!tab.home));
    if (next) {
      markSelected(next, true);
      revealTab(tab.id);
    }
    renderActivePanel();
  }
  win.gBrowser.tabContainer.addEventListener('TabSelect', observeGeckoSelection);
  const closeContextOnOutsidePointer = event => {
    history.outside(event);
    search.outside(event);
    if (!contextMenu.hidden && !event.composedPath().includes(contextMenu)) closeContextMenu();
  };
  win.addEventListener('pointerdown', closeContextOnOutsidePointer, true);
  function closeContextMenu(restoreFocus = false) {
    if (contextMenu.hidden) return;
    const trigger = buttons.get(contextID)?.selectButton;
    contextID = '';
    contextMenu.hidden = true;
    contextMenu.removeAttribute('data-open');
    trigger?.setAttribute('aria-expanded', 'false');
    if (restoreFocus) contextFocus?.focus({ preventScroll: true });
    contextFocus = null;
  }
  function renderContextMenu() {
    const tabs = orderedTabs();
    const index = tabs.findIndex(tab => tab.id === contextID);
    const target = tabs[index];
    if (!target || !model.ready) { closeContextMenu(); return; }
    contextItems.get('copy-address').disabled = !target.url;
    contextItems.get('reload-tab').disabled = !target.canReload;
    contextItems.get('close-others').hidden = tabs.length <= 1;
    contextItems.get('close-right').hidden = index === tabs.length - 1;
  }
  function contextEntries() {
    return [...contextItems.values()].filter(item => !item.disabled && !item.hidden);
  }
  function focusContextItem(index) {
    const entries = contextEntries();
    if (!entries.length) return;
    contextIndex = (index + entries.length) % entries.length;
    entries[contextIndex].focus({ preventScroll: true });
  }
  function openContextMenu(id, event, keyboard = false) {
    if (!event.isTrusted || !model?.ready) return;
    event.preventDefault();
    event.stopPropagation();
    const row = buttons.get(id);
    if (!row) return;
    search.close();
    history.close();
    closeContextMenu();
    contextID = id;
    contextFocus = keyboard ? row.selectButton : doc.activeElement || win.gBrowser.selectedBrowser;
    while (contextFocus.shadowRoot?.activeElement) contextFocus = contextFocus.shadowRoot.activeElement;
    renderContextMenu();
    contextMenu.hidden = false;
    // Measure before the open animation's transform changes the popup bounds.
    const anchor = row.selectButton.getBoundingClientRect();
    const x = keyboard ? anchor.left : event.clientX;
    const y = keyboard ? anchor.bottom : event.clientY;
    contextMenu.style.left = Math.max(0, Math.min(x, win.innerWidth - contextMenu.offsetWidth)) + 'px';
    contextMenu.style.top = Math.max(0, Math.min(y, win.innerHeight - contextMenu.offsetHeight)) + 'px';
    row.selectButton.setAttribute('aria-expanded', 'true');
    contextMenu.setAttribute('data-open', 'true');
    focusContextItem(0);
  }
  function runContextAction(action) {
    const id = contextID;
    renderContextMenu();
    const item = contextItems.get(action);
    if (!id || contextMenu.hidden || !item || item.disabled || item.hidden) return;
    closeContextMenu(true);
    send(action, { id });
  }
  contextMenu.addEventListener('keydown', event => {
    if (!event.isTrusted) return;
    switch (event.key) {
      case 'Escape': closeContextMenu(true); break;
      case 'ArrowDown': focusContextItem(contextIndex + 1); break;
      case 'ArrowUp': focusContextItem(contextIndex - 1); break;
      case 'Home': focusContextItem(0); break;
      case 'End': focusContextItem(-1); break;
      default: return;
    }
    event.preventDefault();
    event.stopPropagation();
  });
  contextMenu.addEventListener('focusout', event => {
    if (!contextMenu.contains(event.relatedTarget)) closeContextMenu();
  });
  // Move the visible row under the pointer. Persist just the final move so
  // controller snapshots and session writes stay out of the pointer loop.
  function beginDrag(id, event) {
    if (!event.isTrusted || event.button !== 0 || !event.isPrimary) return;
    ignoreDragClick = false;
    if (drag || !model?.ready || !id) return;
    const row = buttons.get(id);
    const bounds = row.box.getBoundingClientRect();
    drag = { id, pointer: event.pointerId, x: event.clientX, start: event.clientX,
      offset: event.clientX - bounds.left, top: bounds.top, width: bounds.width, height: bounds.height,
      initial: null, preview: null };
  }
  function positionDrag() {
    const bounds = list.getBoundingClientRect();
    drag.preview.style.left = (Math.max(bounds.left - drag.width / 2,
      Math.min(bounds.right - drag.width / 2, drag.x - drag.offset))) + 'px';
    const x = Math.max(bounds.left + 1, Math.min(bounds.right - 1, drag.x));
    const row = strip.shadow.elementFromPoint(x, bounds.top + bounds.height / 2)?.closest('.tab');
    if (!row || row.dataset.id === drag.id) return;
    const to = pendingOrder.indexOf(row.dataset.id);
    const from = pendingOrder.indexOf(drag.id);
    const rect = row.getBoundingClientRect();
    if (to < 0 || (to > from ? x < rect.left + rect.width / 2 : x > rect.left + rect.width / 2)) return;
    pendingOrder.splice(from, 1);
    pendingOrder.splice(to, 0, drag.id);
    list.insertBefore(buttons.get(drag.id).box, to > from ? row.nextElementSibling : row);
  }
  function scrollDragEdge() {
    dragFrame = null;
    if (!drag?.preview) return;
    const rect = list.getBoundingClientRect();
    const step = drag.x < rect.left + 24 ? -12 : drag.x > rect.right - 24 ? 12 : 0;
    if (!step || (step < 0 ? scrollLeft.disabled : scrollRight.disabled)) return;
    scrollTabs(step);
    positionDrag();
    dragFrame = win.requestAnimationFrame(scrollDragEdge);
  }
  function moveDrag(event) {
    if (!event.isTrusted || !drag || event.pointerId !== drag.pointer) return;
    drag.x = event.clientX;
    if (!drag.preview) {
      if (Math.abs(drag.x - drag.start) < 8) return;
      const row = buttons.get(drag.id);
      drag.initial = orderedTabs().map(tab => tab.id);
      pendingOrder = [...drag.initial];
      drag.preview = element('div');
      drag.preview.className = 'tab-drag-preview';
      drag.preview.setAttribute('aria-hidden', 'true');
      drag.preview.append(row.icon.cloneNode(false), row.title.cloneNode(true));
      drag.preview.style.top = drag.top + 'px';
      drag.preview.style.width = drag.width + 'px';
      drag.preview.style.height = drag.height + 'px';
      strip.shadow.append(drag.preview);
      row.box.setAttribute('data-dragging', 'true');
      ignoreDragClick = true;
      list.setPointerCapture(drag.pointer);
    }
    event.preventDefault();
    positionDrag();
    if (dragFrame === null) scrollDragEdge();
  }
  function finishDrag(commit = false) {
    const ended = drag;
    drag = null;
    if (!ended?.preview) return;
    if (dragFrame !== null) win.cancelAnimationFrame(dragFrame);
    dragFrame = null;
    if (list.hasPointerCapture(ended.pointer)) list.releasePointerCapture(ended.pointer);
    ended.preview.remove();
    buttons.get(ended.id)?.box.removeAttribute('data-dragging');
    const to = pendingOrder.indexOf(ended.id);
    if (commit && to >= 0 && ended.initial.indexOf(ended.id) !== to) {
      // The controller reserves slot zero for the home document.
      send('move', { id: ended.id, to: to + 1 });
    } else {
      pendingOrder = null;
      renderTabs();
    }
    // A remote profile has a different top-level window. Finish the move
    // before handing focus to that window so the original pointer survives.
    if (commit && model.ready && model.tabs.some(tab => tab.id === ended.id && !tab.context)) select(ended.id);
  }
  function endPointer(event) {
    if (!event.isTrusted || !drag || event.pointerId !== drag.pointer) return;
    finishDrag(event.type === 'pointerup');
  }
  function cancelDragOnEscape(event) {
    if (event.isTrusted && drag && event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      finishDrag();
    }
  }
  function blurWindow() { finishDrag(); closeContextMenu(); search.close(); history.close(); }
  win.addEventListener('pointermove', moveDrag, true);
  win.addEventListener('pointerup', endPointer, true);
  win.addEventListener('pointercancel', endPointer, true);
  win.addEventListener('keydown', cancelDragOnEscape, true);
  list.addEventListener('lostpointercapture', endPointer);
  win.addEventListener('blur', blurWindow);
  function createTab(item) {
    const box = element('div');
    box.className = 'tab';
    const id = item.id;
    box.dataset.id = id;
    const selectButton = button('', event => { if (!event.detail && model?.ready) select(id); });
    selectButton.setAttribute('role', 'tab');
    const icon = element('span'), title = element('span');
    icon.className = 'tab-icon';
    icon.setAttribute('aria-hidden', 'true');
    title.className = 'tab-title';
    selectButton.append(icon, title);
    const close = button('×', () => send('close', { id }));
    box.addEventListener('pointerdown', event => {
      if (event.target !== close) beginDrag(id, event);
    });
    box.addEventListener('click', event => {
      // Chrome retargets pointerup to the shadow host outside the strip.
      // A normal click on this row is the release signal for another profile.
      if (!event.isTrusted || !event.detail || ignoreDragClick || event.target === close || !model?.ready) return;
      if (model.tabs.some(tab => tab.id === id && !tab.context)) select(id);
    });
    box.addEventListener('mousedown', event => {
      if (!event.isTrusted) return;
      if (event.button === 2) { event.preventDefault(); return; }
      if (event.button !== 0) return;
      // Like Gecko's tab strip, switch on press and keep keyboard focus out of
      // the clicked button. Keyboard activation still goes through click.
      event.preventDefault();
      if (event.target !== close && model?.ready && model.tabs.some(tab => tab.id === id && tab.context)) select(id);
    });
    close.className = 'tab-close';
    close.setAttribute('aria-label', '关闭标签');
    close.title = '关闭标签';
    box.append(selectButton, close);
    box.addEventListener('auxclick', e => {
      if (e.isTrusted && e.button === 1) { e.preventDefault(); send('close', { id }); }
    });
    selectButton.setAttribute('aria-haspopup', 'menu');
    selectButton.setAttribute('aria-expanded', 'false');
    box.addEventListener('contextmenu', event => openContextMenu(id, event));
    box.addEventListener('keydown', event => {
      if (event.key === 'ContextMenu' || (event.shiftKey && event.key === 'F10')) openContextMenu(id, event, true);
    });
    return { box, selectButton, close, icon, title };
  }
  function renderTabs() {
    let cursor = list.firstElementChild;
    const keep = new Set();
    const tabs = orderedTabs();
    viewport.hidden = tabs.length === 0;
    for (const t of tabs) {
      keep.add(t.id);
      let row = buttons.get(t.id);
      if (!row) { row = createTab(t); buttons.set(t.id, row); }
      const title = t.title || '新标签页';
      if (row.title.textContent !== title) row.title.textContent = title;
      row.selectButton.title = title;
      row.selectButton.setAttribute('aria-label', title);
      if (row.favicon !== t.favicon || !row.icon.dataset.kind) {
        row.favicon = t.favicon;
        const icon = typeof t.favicon === 'string' && /^data:image\/(?:png|x-icon);base64,[A-Za-z0-9+/]+={0,2}$/.test(t.favicon);
        row.icon.dataset.kind = icon ? 'icon' : 'globe';
        row.icon.style.backgroundImage = icon ? 'url("' + t.favicon + '")' : '';
      }
      row.box.toggleAttribute('data-loading', !!t.loading);
      row.selectButton.toggleAttribute('data-loading', !!t.loading);
      row.selectButton.setAttribute('aria-busy', String(!!t.loading));
      markSelected(row, t.id === activeID());
      if (row.box !== cursor) list.insertBefore(row.box, cursor);
      cursor = row.box.nextElementSibling;
    }
    for (const [id, row] of buttons) {
      if (!keep.has(id)) { row.box.remove(); buttons.delete(id); }
    }
    updateScroll();
  }

  function markSelected(row, selected) {
    row.selectButton.setAttribute('aria-selected', String(selected));
    row.box.toggleAttribute('data-selected', selected);
  }

  function renderRestoreFailures() {
    const failures = model.restoreFailures;
    if (!failures?.length || !currentTab()?.home) return;
    const section = element('section');
    section.className = 'panel restore-failures';
    section.append(element('h2', failures.length + ' 个标签未能恢复'));
    for (const failure of failures) {
      const row = element('div');
      const details = element('div');
      const address = element('strong', failure.address);
      address.title = failure.address;
      details.append(address, element('small', failure.reason));
      const retry = button('重试', () => send('retry-restore', { id: failure.id }));
      const dismiss = button('移除', () => send('dismiss-restore', { id: failure.id }));
      dismiss.title = '从恢复记录中移除此标签';
      row.append(details, retry, dismiss);
      section.append(row);
    }
    body.append(section);
  }
  function renderHome() {
    const id = activeID();
    if (id !== homeOwner) {
      homeOwner = id;
      query = ''; page = 0;
    }
    body.className = 'home';
    const mast = element('header');
    mast.className = 'mast';
    mast.append(element('h1', model.name || '山水·子房浏览器'), element('p', model.status));
    body.replaceChildren(mast);
    renderRestoreFailures();
    const home = homeData || {};
    const groups = [
      ['预设标签', home.bookmarks || []], ['本地转发', home.forwards || []],
      ['浏览器白名单', (home.whitelist || []).map(host => ({ name: host, url: 'https://' + host + '/' }))]
    ];
    const count = groups.reduce((n, [, items]) => n + items.length, 0);
    const results = element('div'), pager = element('div');
    results.className = 'home-grid';
    pager.className = 'pagination';
    const showResults = () => {
      const term = query.trim().toLowerCase();
      const matches = groups.map(([name, entries]) => [name, term ? entries.filter(t =>
        String(t.name || '').toLowerCase().includes(term) || String(t.url || '').toLowerCase().includes(term)) : entries]);
      const total = matches.reduce((n, [, items]) => n + items.length, 0);
      const last = Math.max(0, Math.ceil(total / 20) - 1);
      page = Math.min(last, page);
      let offset = 0;
      results.replaceChildren();
      pager.replaceChildren();
      const presets = element('section'), aside = element('aside');
      presets.className = aside.className = 'panel';
      results.append(presets, aside);
      for (const [index, [name, entries]] of matches.entries()) {
        const visible = entries.slice(Math.max(0, page * 20 - offset), Math.max(0, (page + 1) * 20 - offset));
        offset += entries.length;
        const section = index === 0 ? presets : element('section');
        if (index > 0) aside.append(section);
        const heading = element('h2', name);
        if (index === 2 && home.whitelistOff) heading.append(element('small', '（已关闭，不拦截）'));
        section.append(heading);
        if (!visible.length) {
          const empty = element('p', entries.length ? '本页无条目' : term ? '没有匹配项' : '暂无');
          empty.className = 'muted';
          section.append(empty);
        }
        for (const link of visible) {
          const b = button(link.name || link.url, () => send('home-open', { id, url: link.url, siteID: link.site?.id || '' }));
          b.className = 'link';
          b.title = link.url;
          if (index !== 2 && link.name && link.name !== link.url) b.append(element('small', link.url));
          section.append(b);
        }
      }
      if (last) {
        const prev = button('上一页', () => { page--; showResults(); });
        const next = button('下一页', () => { page++; showResults(); });
        prev.disabled = page === 0; next.disabled = page === last;
        pager.append(prev, element('span', ' ' + (page + 1) + ' / ' + (last + 1) + ' '), next);
      }
    };
    if (count > 20) {
      const search = element('input');
      search.type = 'search'; search.placeholder = '搜索站点名称或网址';
      search.setAttribute('aria-label', search.placeholder); search.value = query;
      search.addEventListener('input', () => { query = search.value; page = 0; showResults(); });
      body.append(search);
    } else {
      query = '';
      page = 0;
    }
    body.append(results, pager); showResults();
  }
  function renderPanel(panel) {
    const kind = panel?.kind;
    const visible = !!kind && kind !== 'web';
    // Gecko restores a tab's saved content focus only if chrome has released it.
    // Hiding a shadow host alone can leave its Home controls focused.
    if (!visible) pageArea.shadow.activeElement?.blur();
    // Home covers the selected blank tab while keeping every browser frame
    // alive. Removing #browser from layout discards remote input focus.
    const homeOverlay = kind === 'home';
    if (homeOverlay && pageArea.host.parentElement !== browser) browser.append(pageArea.host);
    if (!homeOverlay && pageArea.host.parentElement === browser) browser.before(pageArea.host);
    pageArea.host.toggleAttribute('data-home-overlay', homeOverlay);
    pageArea.host.hidden = !visible;
    browser.style.display = visible && !homeOverlay ? 'none' : '';
    // A hidden website cannot keep keyboard focus while a trusted choice is shown.
    const focusPanel = visible && (doc.activeElement === doc.body ||
      !!win.gBrowser.getTabForBrowser(doc.activeElement));
    body.toggleAttribute('data-loading', kind === 'loading');
    if (!visible && body.className === 'home' && homeData) return;
    if (kind === 'home') {
      const key = JSON.stringify([activeID(), homeRevision, model.name, model.status, model.restoreFailures]);
      if (displayedHome !== key) {
        renderHome();
        displayedHome = key;
      }
      if (focusPanel) body.focus({ preventScroll: true });
      return;
    }
    displayedHome = '';
    body.className = kind === 'waiting' || kind === 'loading' ? 'progress' : 'dialog';
    body.replaceChildren();
    if (!visible) return;
    const id = model.active;
    const titles = { restore: '恢复上次的标签页？', domain: '是否允许访问这个域名？', failure: '网页加载失败', error: '网页加载失败', blocked: '访问已阻止', waiting: '等待链路连接', loading: '正在打开网页', 'no-content': '此次请求未打开新网页' };
    if (kind === 'loading') titles.loading = '正在打开' + (currentTab()?.title || '网页');
    body.append(element('h1', titles[kind] || '山水·子房浏览器'));
    if (kind === 'restore') body.append(element('p', '上次关闭时有 ' + (panel.count || 0) + ' 个标签页。'));
    if (panel.message) body.append(element('p', panel.message));
    if (panel.host) body.append(element('strong', panel.host));
    if (panel.url) body.append(element('code', panel.url));
    const controls = element('div'); controls.className = 'actions';
    if (kind === 'domain') {
      for (const [label, decision] of [['仅本次允许', 'allow-once'], ['加入白名单', 'allow-always'], ['拒绝', 'deny']]) {
        const choice = button(label, () => send('domain', { id, url: panel.url, decision }));
        choice.className = decision === 'allow-once' ? 'action primary' : decision === 'deny' ? 'action danger' : 'action';
        controls.append(choice);
      }
    } else if (kind === 'restore') {
      const remember = element('input'); remember.type = 'checkbox';
      const label = element('label'); label.append(remember, '记住本次选择'); body.append(label);
      for (const [text, restore] of [['恢复标签', true], ['不恢复', false]]) {
        const choice = button(text, () => send('restore', { id, restore, remember: remember.checked }));
        choice.className = restore ? 'action primary' : 'action';
        controls.append(choice);
      }
    } else if (panel.canRetry) {
      const retry = button('重试', () => send('retry', { id }));
      retry.className = 'action primary';
      controls.append(retry);
    }
    body.append(controls);
    if (kind === 'domain') body.append(element('p', '仅本次允许只打开这一页。其他资源仍按白名单加载。'));
    if (focusPanel || kind === 'restore' || kind === 'domain') body.focus({ preventScroll: true });
  }
  function activePanel() {
    // The controller can still be describing the tab we just left. Navigation,
    // focus and the painted surface must all refer to the same panel.
    if (model && activeID() === model.active) return model.panel;
    if (optimisticSelection && currentTab()?.home && homeData) return { kind: 'home' };
    return undefined;
  }
  function canNavigate() {
    return !!model?.ready && !['domain', 'restore', 'waiting'].includes(activePanel()?.kind);
  }
  function renderActivePanel() {
    const currentID = activeID();
    const panel = activePanel() || {};
    const panelKey = JSON.stringify([currentID, panel, panel.kind === 'home' ? [model.name, homeRevision, model.status, model.restoreFailures] : null]);
    if (panelKey !== displayedPanel) {
      displayedPanel = panelKey;
      renderPanel(panel);
      navigationBar.refresh();
    }
  }
  function renderStatus() {
    showFailures.hidden = !model.ready || !model.restoreFailureCount || !!currentTab()?.home;
    if (!showFailures.hidden) showFailures.textContent = model.restoreFailureCount + ' 个标签未恢复，前往主页';
    const policy = currentTab()?.webRTC ? 'WebRTC 已允许' : 'WebRTC 已禁用';
    const text = '已拦截 ' + (model.blocked || 0) + ' 个外部请求 · ' + policy + ' · Mullvad Browser';
    if (protections.textContent !== text) protections.textContent = text;
    const name = '独立会话 · ' + (model.name || '山水·子房浏览器');
    if (sessionName.textContent !== name) sessionName.textContent = name;
  }
  function update(next) {
    const oldID = activeID();
    const orderChanged = !model || model.tabs.length !== next.tabs.length ||
      model.tabs.some((t, index) => t.id !== next.tabs[index].id);
    // If tabs open, close or move externally during a drag, the new snapshot
    // owns their order. A state-only snapshot must not undo a preview.
    if (drag && (!next.ready || orderChanged)) finishDrag();
    if (!drag && (orderChanged || !next.ready)) pendingOrder = null;
    model = next;
    if (next.home) {
      const key = JSON.stringify(next.home);
      if (key !== homeDataKey) {
        homeData = next.home;
        homeDataKey = key;
        homeRevision++;
      }
    } else if (!next.tabs.some(tab => tab.home && tab.context)) {
      homeData = undefined;
      homeDataKey = '';
    }
    if (optimisticSelection) {
      const target = model.tabs.find(t => t.id === optimisticSelection.id);
      if (!model.ready || !(target?.web || (target?.home && homeData)) || selectedContext() !== optimisticSelection.context) {
        optimisticSelection = null;
      }
    }
    const title = model.name ? '山水·子房 · ' + model.name : '山水·子房浏览器';
    brand.textContent = model.name || '山水·子房浏览器';
    brand.title = title;
    doc.title = title;
    for (const surface of [strip, pageArea, feedback, statusBar]) surface.host.toggleAttribute('data-dark', !!model.dark);
    add.disabled = !model.ready;
    search.trigger.disabled = !canNavigate();
    const home = model.tabs.find(tab => tab.home);
    homeButton.disabled = !model.ready || !home;
    homeButton.setAttribute('aria-pressed', String(!!home && home.id === activeID()));
    renderTabs();
    const currentID = activeID();
    history.trigger.disabled = !canNavigate();
    if (oldID !== currentID || history.trigger.disabled) history.close();
    if (oldID !== currentID) {
      search.close();
      revealTab(currentID);
    } else search.refresh();
    renderActivePanel();
    renderStatus();
    if (!contextMenu.hidden) renderContextMenu();
    feedback.host.hidden = !model.notice; notice.textContent = model.notice || '';
  }
  function shortcut(key, mods, repeat) {
    if (mods === 3 && key === 46) {
      if (!repeat) history.showClear();
      return true;
    }
    if (!model) return false;
    if ((mods === 1 || mods === 3) && key === 72) {
      if (!repeat) history.toggle();
      return true;
    }
    if (mods === 3 && key === 65) {
      if (!repeat) { history.close(true); closeContextMenu(true); search.toggle(); }
      return true;
    }
    if (mods === 4 && key === 36) { showHome(); return true; }
    // Private browsing is tied to the site's selected profile. Never let this
    // shortcut open an unmanaged window or silently create a persistent tab.
    if (mods === 3 && key === 78) return true;
    if (mods === 1 && (key === 84 || key === 78)) { if (!repeat && model.ready) send('new'); return true; }
    if (mods === 1 && key === 87) {
      // Ctrl+Tab may already have selected a local Gecko tab before the new
      // controller snapshot arrives. Close the tab receiving this keystroke.
      const tab = model.tabs.find(t => t.context === selectedContext());
      if (!repeat && tab && !tab.home) send('close', { id: tab.id });
      return true;
    }
    if ((mods === 1 || mods === 3) && key === 9) {
      const tabs = orderedTabs();
      if (model.ready && tabs.length) {
        const index = tabs.findIndex(t => t.context === selectedContext());
        let target = mods === 1 ? tabs[0] : tabs.at(-1);
        if (index >= 0) target = tabs[(index + (mods === 1 ? 1 : -1) + tabs.length) % tabs.length];
        select(target.id);
      }
      return true;
    }
    if (mods === 1 && key === 68) { if (!repeat) send('add-site', { id: activeID() }); return true; }
    if ((mods === 1 && key === 76) || (mods === 4 && key === 68)) {
      history.close();
      if (canNavigate()) navigationBar.focus();
      return true;
    }
    return false;
  }
  // Resolve Gecko's Windows tab commands against the full strip, which can
  // include other profiles in addition to this window's physical tabs.
  function tabCommand(command) {
    if (command === 'Tools:Sanitize') {
      history.showClear();
      return true;
    }
    if (['key_gotoHistory', 'Browser:ShowAllHistory', 'History:SearchHistory'].includes(command)) {
      history.toggle();
      return true;
    }
    if (command === 'Browser:Home') { showHome(); return true; }
    if (command === 'Browser:NextTab' || command === 'Browser:PrevTab') {
      return shortcut(9, command === 'Browser:NextTab' ? 1 : 3, false);
    }
    const digit = /^key_selectTab([1-8])$/.exec(command);
    if (!digit && command !== 'key_selectLastTab') return false;
    const tabs = orderedTabs();
    const target = digit ? tabs[Number(digit[1]) - 1] : tabs.at(-1);
    // Consume an out-of-range command too: Gecko's physical first tab can be home.
    if (target && model?.ready) select(target.id);
    return true;
  }
  function inPanel() {
    const kind = activePanel()?.kind;
    return !!kind && kind !== 'web';
  }
  return { update, shortcut, activePanel,
    activeContext() { return model?.tabs.find(t => t.id === activeID())?.context; },
    canNavigate, inPanel, tabCommand,
    focusPanel() { body.focus({ preventScroll: true }); },
    panelAction(type) { send(type, { id: activeID() }); },
    closing() { send('window-closing'); },
    destroy() {
      win.gBrowser.tabContainer.removeEventListener('TabSelect', observeGeckoSelection);
      win.removeEventListener('pointerdown', closeContextOnOutsidePointer, true);
      win.removeEventListener('pointermove', moveDrag, true);
      win.removeEventListener('pointerup', endPointer, true);
      win.removeEventListener('pointercancel', endPointer, true);
      win.removeEventListener('keydown', cancelDragOnEscape, true);
      win.removeEventListener('blur', blurWindow);
      finishDrag();
      search.close();
      history.destroy();
      resizeObserver?.disconnect();
      strip.host.remove(); pageArea.host.remove(); feedback.host.remove(); statusBar.host.remove(); browser.style.display = '';
      browser.style.position = browserPosition;
    }
  };
}
