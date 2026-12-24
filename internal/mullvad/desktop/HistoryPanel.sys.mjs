import { createHistoryStore } from './HistoryStore.sys.mjs';

// This surface lives in browser.xhtml. Only an explicitly opened address
// leaves this profile. Search, pagination and deletion stay inside Gecko.
export function createHistoryPanel(win, { element, button, keepLogin, canOpen, beforeOpen, open }) {
  const trigger = button('', toggle);
  trigger.className = 'history-toggle';
  trigger.title = '历史记录 (Ctrl+H)';
  trigger.setAttribute('aria-label', '历史记录');
  trigger.setAttribute('aria-haspopup', 'dialog');
  trigger.setAttribute('aria-expanded', 'false');
  trigger.disabled = true;
  trigger.addEventListener('mousedown', event => {
    if (event.isTrusted && event.button === 0) event.preventDefault();
  });

  const panel = element('div');
  panel.className = 'tab-menu history-panel';
  panel.hidden = true;
  panel.setAttribute('role', 'dialog');
  panel.setAttribute('aria-label', '浏览历史');
  const header = element('div');
  header.className = 'history-heading';
  const clear = button('清除浏览历史', showClear);
  clear.title = '清除浏览历史 (Ctrl+Shift+Delete)';
  const dismiss = button('×', () => close(true));
  dismiss.className = 'history-dismiss';
  dismiss.setAttribute('aria-label', '关闭历史记录');
  header.append(element('strong', '历史记录'), clear, dismiss);

  const field = element('div');
  field.className = 'history-field';
  const search = element('input');
  search.type = 'search';
  search.autocomplete = 'off';
  search.spellcheck = false;
  search.maxLength = 256;
  search.placeholder = '搜索标题或网址';
  search.setAttribute('aria-label', '搜索历史记录');
  field.append(search);
  const results = element('div');
  results.className = 'history-results';
  const status = element('div');
  status.className = 'history-status';
  status.setAttribute('role', 'status');

  const footer = element('div');
  footer.className = 'history-footer';
  const recording = button('记录浏览历史', () => change(() => store.setRecording(!store.recording)));
  recording.setAttribute('role', 'switch');
  recording.className = 'history-recording';
  const newer = button('较新', () => { pages.pop(); load(); });
  const older = button('较早', () => { pages.push(next); load(); });
  footer.append(recording, newer, older);

  const confirmation = element('div');
  confirmation.className = 'history-confirm';
  const ranges = element('div');
  ranges.setAttribute('role', 'group');
  ranges.setAttribute('aria-label', '清除时间范围');
  const choices = new Map();
  for (const [id, label] of [['hour', '最近一小时'], ['today', '今天'], ['all', '全部时间']]) {
    const choice = button(label, () => selectRange(id));
    choices.set(id, choice);
    ranges.append(choice);
  }
  const actions = element('div');
  const more = button('其他浏览数据…', showOtherData);
  const cancel = button('取消', cancelClear);
  const confirm = button('确认清除', () => change(() => store.clear(range), true));
  actions.append(more, cancel, confirm);
  confirmation.append(element('strong', '清除此浏览器的历史记录？'), ranges,
    element('p', '清除所选时段内的全部浏览记录。保留登录状态、站点预设和打开的标签页。'), actions);
  panel.append(header, field, results, confirmation, status, footer);

  let store, restore, timer, request, next, range, writing = false, generation = 0;
  let pages = [], links = [], firstEntry;
  let listPosition;
  function resetResults(loading = false) {
    generation++;
    request?.abort();
    request = null;
    if (timer) win.clearTimeout(timer);
    timer = null;
    links = [];
    firstEntry = null;
    next = null;
    // Keep the current height through debounce and paging, never the old links.
    if (!loading) results.style.height = '';
    else if (results.firstElementChild) results.style.height = `${results.offsetHeight}px`;
    results.setAttribute('aria-busy', String(loading));
    results.replaceChildren();
    status.textContent = '';
    status.removeAttribute('aria-label');
    status.hidden = true;
    older.disabled = newer.disabled = true;
  }
  function message(text) {
    status.hidden = !text;
    status.textContent = text;
    status.setAttribute('aria-label', text);
  }
  function close(returnFocus = false) {
    if (panel.hidden) return;
    panel.hidden = true;
    panel.removeAttribute('data-open');
    trigger.setAttribute('aria-expanded', 'false');
    resetResults();
    pages = [];
    search.value = '';
    if (returnFocus) restore?.focus({ preventScroll: true });
    restore = null;
  }
  function toggle() {
    if (!panel.hidden) close(true);
    else if (ensurePanel()) showList();
  }
  function ensurePanel() {
    if (!canOpen()) return false;
    if (!panel.hidden) return !!store;
    beforeOpen();
    restore = win.document.activeElement || win.gBrowser.selectedBrowser;
    while (restore?.shadowRoot?.activeElement) restore = restore.shadowRoot.activeElement;
    panel.hidden = false;
    trigger.setAttribute('aria-expanded', 'true');
    panel.setAttribute('data-open', 'true');
    confirmation.hidden = field.hidden = results.hidden = footer.hidden = clear.hidden = true;
    try {
      store ??= createHistoryStore(win, keepLogin);
      if (!store) {
        message('临时窗口不记录浏览历史');
        dismiss.focus();
        return false;
      }
      updateControls();
      return true;
    } catch {
      store = null;
      message('历史记录暂时无法读取，请重新打开。');
      dismiss.focus();
      return false;
    }
  }
  function selectRange(id) {
    range = id;
    for (const [value, choice] of choices) choice.setAttribute('aria-pressed', String(id === value));
  }
  function showList(scroll = 0) {
    confirmation.hidden = true;
    clear.hidden = field.hidden = results.hidden = footer.hidden = false;
    search.focus({ preventScroll: true });
    if (writing) message('正在更新…');
    else return load(false, scroll);
  }
  function showClear() {
    const direct = panel.hidden;
    if (writing || !ensurePanel() || !confirmation.hidden) return;
    listPosition = direct ? null : results.scrollTop;
    // Cancel even an Enter request that would otherwise open after Escape.
    resetResults();
    confirmation.hidden = false;
    clear.hidden = field.hidden = results.hidden = footer.hidden = true;
    selectRange('hour');
    cancel.focus();
  }
  function cancelClear() {
    // A shortcut invoked outside the list must never reveal existing visits.
    if (listPosition === null) close(true);
    else showList(listPosition);
  }
  async function showOtherData() {
    if (panel.hidden || confirmation.hidden || !store || writing || !canOpen()) return;
    try {
      const { Sanitizer } = ChromeUtils.importESModule('resource:///modules/Sanitizer.sys.mjs');
      await Sanitizer.showUI(win);
    } catch {
      if (!panel.hidden && !confirmation.hidden) message('暂时无法打开其他清理选项。');
    }
  }
  function updateControls() {
    const enabled = store.recording;
    recording.setAttribute('aria-checked', String(enabled));
    recording.title = enabled ? '暂停记录新访问的页面' : '恢复记录浏览历史';
    recording.disabled = writing || !store.canChangeRecording;
    clear.disabled = writing;
    newer.hidden = older.hidden = !pages.length && !next;
    newer.disabled = writing || !pages.length;
    older.disabled = writing || !next;
    more.disabled = confirm.disabled = cancel.disabled = writing;
    for (const choice of choices.values()) choice.disabled = writing;
    search.readOnly = writing;
  }
  async function change(write, clearing = false) {
    if (writing || panel.hidden || !canOpen()) return;
    writing = true;
    const position = results.scrollTop;
    resetResults(true);
    const current = generation;
    updateControls();
    let failed = false;
    try { await write(); } catch { failed = true; }
    writing = false;
    if (panel.hidden) return;
    if (clearing && generation === current) {
      if (failed) {
        updateControls();
        message('清除失败，请重试。');
        return;
      }
      if (listPosition === null) {
        close(true);
        return;
      }
      search.value = '';
      pages = [];
    }
    const scroll = !clearing && generation === current ? position : 0;
    await showList(scroll);
    if (failed && !panel.hidden && generation === current + 1) message('历史记录更新失败，请重试。');
  }
  function choose(entry, revision) {
    if (revision !== generation || panel.hidden || writing || !canOpen()) return;
    close(true);
    open(entry.url);
  }
  function render(entries, revision) {
    const now = new Date();
    const today = new Date(now.getFullYear(), now.getMonth(), now.getDate());
    const yesterday = new Date(today);
    yesterday.setDate(today.getDate() - 1);
    let previousDay;
    for (const entry of entries) {
      const date = new Date(entry.at);
      const day = date >= today ? '今天' : date >= yesterday ? '昨天' : date.toLocaleDateString('zh-CN');
      if (day !== previousDay) {
        results.append(element('h3', day));
        previousDay = day;
      }
      const row = element('div');
      row.className = 'history-row';
      const time = element('time', date.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false }));
      const title = entry.title || entry.address;
      const link = button('', () => choose(entry, revision));
      link.setAttribute('aria-label', '在新标签页打开 ' + title);
      link.title = entry.address;
      const text = element('span');
      text.append(element('strong', title));
      if (title !== entry.address) text.append(element('small', entry.address));
      link.append(time, text);
      const remove = button('×', () => {
        if (generation === revision) change(() => store.remove(entry.guid));
      });
      remove.setAttribute('aria-label', '删除记录 ' + title);
      remove.title = '删除此网址的所有访问记录';
      links.push(link);
      row.append(link, remove);
      results.append(row);
    }
  }
  async function load(openFirst = false, scroll = 0) {
    if (panel.hidden || writing || !confirmation.hidden) return;
    resetResults(true);
    const current = generation;
    const query = search.value.trim();
    request = new win.AbortController();
    try {
      const page = await store.list(query, pages.at(-1), request.signal);
      if (current !== generation || panel.hidden || !canOpen()) return;
      if (!page.entries.length && pages.length) {
        pages.pop();
        return load();
      }
      next = page.next;
      firstEntry = page.entries[0];
      if (openFirst && page.entries.length && confirmation.hidden) {
        choose(page.entries[0], current);
        return;
      }
      render(page.entries, current);
      results.scrollTop = scroll;
      if (!links.length) {
        message(query ? '没有匹配的历史记录' : store.recording ? '暂无浏览记录' : '浏览历史记录已暂停');
      }
    } catch {
      if (current === generation) message('历史记录暂时无法读取，请重新打开。');
    } finally {
      if (current === generation) {
        request = null;
        results.style.height = '';
        results.setAttribute('aria-busy', 'false');
        updateControls();
      }
    }
  }
  function schedule() {
    pages = [];
    resetResults(true);
    timer = win.setTimeout(() => load(), 120);
  }
  search.addEventListener('input', event => {
    if (!event.isTrusted || panel.hidden || !confirmation.hidden || writing) return;
    if (event.isComposing) resetResults(true);
    else schedule();
  });
  search.addEventListener('compositionend', event => {
    if (event.isTrusted && !panel.hidden && confirmation.hidden && !writing) schedule();
  });
  panel.addEventListener('keydown', event => {
    if (!event.isTrusted || panel.hidden || event.isComposing || event.keyCode === 229) return;
    const index = links.indexOf(event.target);
    if (event.key === 'Escape') {
      if (confirmation.hidden || writing) close(true);
      else cancelClear();
    } else if (writing || !confirmation.hidden) return;
    else if (event.target === search && event.key === 'Enter') {
      if (!event.repeat) {
        if (firstEntry) choose(firstEntry, generation);
        else load(true);
      }
    } else if (event.target === search || index >= 0) {
      if (event.key === 'ArrowDown') links[index + 1]?.focus();
      else if (event.key === 'ArrowUp') (index > 0 ? links[index - 1] : search).focus();
      else return;
    } else return;
    event.preventDefault();
    event.stopPropagation();
  });
  function outside(event) {
    if (panel.hidden) return;
    const path = event.composedPath();
    if (!path.includes(trigger) && !path.includes(panel)) close();
  }
  function fullscreenChanged() { close(); }
  win.addEventListener('focusin', outside, true);
  win.addEventListener('fullscreenchange', fullscreenChanged, true);
  function destroy() {
    close();
    win.removeEventListener('focusin', outside, true);
    win.removeEventListener('fullscreenchange', fullscreenChanged, true);
    trigger.remove();
  }
  return { panel, trigger, toggle, showClear, close, outside, destroy };
}
