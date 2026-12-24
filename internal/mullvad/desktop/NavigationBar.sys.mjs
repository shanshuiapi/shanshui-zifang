const HTML = 'http://www.w3.org/1999/xhtml';
const labels = { back: '后退', forward: '前进', reload: '刷新', stop: '停止加载' };

// Lives in the browser window's privileged document. Website documents have
// neither a reference to these controls nor access to their callbacks.
export function installNavigationBar(window, { canControl, submit, navigate, focusPage, currentPanel }) {
  const { document, gBrowser } = window;
  const element = (tag) => document.createElementNS(HTML, tag);
  const bar = element('div');
  bar.id = 'shanshui-navigation';
  bar.hidden = true;
  bar.setAttribute('role', 'toolbar');
  bar.setAttribute('aria-label', '网页导航');
  const shadow = bar.attachShadow({ mode: 'open' });
  const style = element('link');
  style.rel = 'stylesheet';
  style.href = 'resource:///shanshui/NavigationBar.css';
  shadow.append(style);

  function button(action) {
    const b = element('button');
    b.type = 'button';
    labelButton(b, action);
    b.addEventListener('click', (event) => {
      if (event.isTrusted) activate(b.dataset.action, event.detail > 0);
    });
    shadow.append(b);
    return b;
  }
  function labelButton(b, action) {
    if (b.dataset.action === action) return;
    b.dataset.action = action;
    b.title = labels[action];
    b.setAttribute('aria-label', b.title);
  }
  const back = button('back');
  const forward = button('forward');
  const reload = button('reload');
  const commands = { back, forward, reload, stop: reload };
  function activate(action, returnFocus = true) {
    const control = commands[action];
    const tab = gBrowser.selectedTab;
    if (!tab || bar.hidden || !canControl(tab) || !control || control.disabled || control.dataset.action !== action) return;
    navigate(tab, action);
    if (returnFocus && tab === gBrowser.selectedTab) focusContent(tab);
  }
  const address = element('input');
  address.id = 'address';
  address.type = 'text';
  address.maxLength = 32767;
  address.inputMode = 'url';
  address.placeholder = '输入网址';
  address.dir = 'ltr';
  address.autocomplete = 'off';
  address.spellcheck = false;
  address.setAttribute('aria-label', '地址栏');
  const statusChip = element('span');
  statusChip.id = 'status';
  shadow.append(address, statusChip);
  document.getElementById('browser').before(bar);

  const states = new WeakMap();
  const drafts = new WeakMap();
  const pending = new WeakMap();
  const ownsFocus = () => !bar.hidden && shadow.activeElement !== null;
  let composing = false;
  let editingTab;

  function render() {
    const tab = gBrowser.selectedTab;
    const allowed = !!tab && canControl(tab);
    const state = states.get(tab);
    const panel = currentPanel?.();
    const internal = panel?.kind && panel.kind !== 'web';
    const canLeavePanel = ['domain', 'error', 'failure', 'blocked', 'no-content'].includes(panel?.kind);
    back.disabled = !allowed || !(internal ? canLeavePanel : state?.canGoBack);
    forward.disabled = !allowed || internal || !state?.canGoForward;
    reload.disabled = !allowed || (internal && !panel.canRetry && panel.kind !== 'loading');
    labelButton(reload, (internal ? panel.kind === 'loading' : state?.loading) ? 'stop' : 'reload');
    address.disabled = !allowed;
    if (shadow.activeElement !== address) {
      const url = allowed ? state?.url || '' : '';
      if (address.value !== url) address.value = url;
    }
  }
  function focus(draft, start, end) {
    if (bar.hidden || !canControl(gBrowser.selectedTab)) return false;
    render();
    address.focus({ preventScroll: true });
    if (typeof draft === 'string') {
      drafts.set(gBrowser.selectedTab, draft);
      address.value = draft;
      address.setSelectionRange(start, end);
    } else {
      address.select();
    }
    return shadow.activeElement === address;
  }
  function focusContent(tab) {
    if (focusPage) focusPage(tab);
    else tab.linkedBrowser.focus({ preventScroll: true });
  }
  function selectTab() {
    composing = false;
    address.removeAttribute('aria-invalid');
    // The previous tab's unfinished draft is kept on each input event. Never
    // let keys typed immediately after a switch modify the old address.
    if (shadow.activeElement === address) {
      address.blur();
      const tab = gBrowser.selectedTab;
      if (!bar.hidden && canControl(tab)) focusContent(tab);
    }
    render();
  }
  gBrowser.tabContainer.addEventListener('TabSelect', selectTab);
  address.addEventListener('focus', () => {
    const tab = gBrowser.selectedTab;
    editingTab = tab;
    address.value = drafts.get(tab) ?? states.get(tab)?.url ?? '';
  });
  address.addEventListener('blur', () => {
    if (editingTab) pending.delete(editingTab);
    editingTab = null;
    composing = false;
    address.removeAttribute('aria-invalid');
    address.value = states.get(gBrowser.selectedTab)?.url || '';
  });
  address.addEventListener('input', (event) => {
    const tab = gBrowser.selectedTab;
    if (!event.isTrusted || bar.hidden || !canControl(tab)) return;
    pending.delete(tab);
    drafts.set(tab, address.value);
    address.removeAttribute('aria-invalid');
  });
  address.addEventListener('compositionstart', () => { composing = true; });
  address.addEventListener('compositionend', () => { composing = false; });
  address.addEventListener('keydown', (event) => {
    const tab = gBrowser.selectedTab;
    if (!event.isTrusted || bar.hidden || !canControl(tab) || composing || event.isComposing || event.keyCode === 229) return;
    if (event.key !== 'Enter' && event.key !== 'Escape') return;
    event.preventDefault();
    event.stopPropagation();
    if (event.key === 'Escape') {
      pending.delete(tab);
      drafts.delete(tab);
      focusContent(tab);
    } else if (!event.repeat && pending.get(tab) !== address.value) {
      pending.set(tab, address.value);
      submit(tab, address.value);
    }
  });

  render();
  return {
    focus,
    ownsFocus,
    addTool(control) { shadow.insertBefore(control, statusChip); },
    refresh: render,
    setVisible(visible) {
      bar.hidden = !visible;
      if (!visible && shadow.activeElement) shadow.activeElement.blur();
      render();
    },
    update(tab, state) {
      if (!tab) return;
      states.set(tab, state);
      if (tab === gBrowser.selectedTab) render();
    },
    appearance({ dark, status, color }) {
      bar.toggleAttribute('data-dark', !!dark);
      statusChip.textContent = status || '';
      statusChip.title = status || '';
      statusChip.style.setProperty('--status-color', color || 'currentColor');
    },
    addressResult(tab, text, valid) {
      if (!pending.has(tab) || pending.get(tab) !== text) return false;
      pending.delete(tab);
      if (bar.hidden || tab !== gBrowser.selectedTab || !canControl(tab) || shadow.activeElement !== address || address.value !== text) return false;
      if (!valid) {
        address.setAttribute('aria-invalid', 'true');
        return false;
      }
      drafts.delete(tab);
      focusContent(tab);
      return true;
    },
    handleShortcut(binding) {
      const tab = gBrowser.selectedTab;
      if (bar.hidden || !binding || composing || !canControl(tab)) return false;
      const { key, mods } = binding;
      if ((mods === 1 && key === 76) || (mods === 4 && key === 68)) return focus();
      if (mods === 4 && (key === 37 || key === 39)) {
        const b = key === 37 ? back : forward;
        if (!b.disabled) navigate(tab, b.dataset.action);
        return true;
      }
      if ((mods === 0 && key === 116) || (mods === 1 && key === 82)) {
        navigate(tab, 'reload');
        return true;
      }
      return false;
    },
    destroy() {
      gBrowser.tabContainer.removeEventListener('TabSelect', selectTab);
      bar.remove();
    }
  };
}
