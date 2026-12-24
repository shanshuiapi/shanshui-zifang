import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { installStandaloneWindow } from '../internal/mullvad/desktop/StandaloneWindow.sys.mjs';
import { installNavigationBar } from '../internal/mullvad/desktop/NavigationBar.sys.mjs';

class Element {
  constructor(tag = 'div') {
    this.tagName = tag;
    this.children = [];
    this.attributes = new Set();
    this.listeners = new Map();
    this.style = { setProperty() {} };
    this.dataset = {};
    this.hidden = false;
    this.disabled = false;
    this.textContent = '';
    this.title = '';
    this.value = '';
    this.draggable = false;
    this.clientWidth = this.scrollWidth = 400;
    this.scrollLeft = 0;
    this.offsetWidth = 160;
    this.offsetHeight = 180;
  }

  append(...children) {
    for (const value of children) {
      const child = typeof value === 'string' ? new Element('#text') : value;
      if (typeof value === 'string') child.textContent = value;
      child.parentElement?.removeChild(child);
      child.parentElement = this;
      this.children.push(child);
    }
  }

  before(child) {
    child.parentElement = this.parentElement;
    this.parentElement?.insertBefore(child, this);
  }

  insertBefore(child, cursor) {
    child.parentElement?.removeChild(child);
    const index = this.children.indexOf(cursor);
    child.parentElement = this;
    this.children.splice(index < 0 ? this.children.length : index, 0, child);
    return child;
  }

  removeChild(child) {
    const index = this.children.indexOf(child);
    if (index >= 0) this.children.splice(index, 1);
    child.parentElement = null;
  }

  remove() { this.parentElement?.removeChild(this); }
  replaceChildren(...children) {
    for (const child of this.children) child.parentElement = null;
    this.children = [];
    this.append(...children);
  }

  attachShadow() {
    this.shadowRoot = new Element('shadow-root');
    return this.shadowRoot;
  }

  addEventListener(type, callback) {
    const listeners = this.listeners.get(type) || [];
    listeners.push(callback);
    this.listeners.set(type, listeners);
  }
  removeEventListener(type, callback) {
    this.listeners.set(type, (this.listeners.get(type) || []).filter(listener => listener !== callback));
  }
  dispatch(type, event = {}) {
    for (const listener of this.listeners.get(type) || []) listener(event);
  }

  setAttribute(name, value) { this.attributes.add(name); this[name] = String(value); }
  removeAttribute(name) { this.attributes.delete(name); delete this[name]; }
  toggleAttribute(name, force) {
    const enabled = force ?? !this.attributes.has(name);
    if (enabled) this.attributes.add(name);
    else this.attributes.delete(name);
    return enabled;
  }
  hasAttribute(name) { return this.attributes.has(name); }
  getAttribute(name) { return this[name] ?? null; }
  cloneNode() { const copy = new Element(this.tagName); copy.textContent = this.textContent; return copy; }
  getBoundingClientRect() {
    const left = this.className === 'tab' ? this.parentElement.children.indexOf(this) * 100 : 0;
    const width = this.className === 'tab' ? 100 : this.clientWidth;
    return { left, right: left + width, width, top: 0, height: 40, bottom: 40 };
  }
  closest(selector) { return selector === '.' + this.className ? this : this.parentElement?.closest(selector); }
  contains(child) { return child === this || this.children.some(el => el.contains(child)); }
  setPointerCapture(pointerId) { this.captured = pointerId; }
  hasPointerCapture(pointerId) { return this.captured === pointerId; }
  releasePointerCapture() { delete this.captured; }
  scrollBy({ left }) { this.scrollLeft = Math.min(Math.max(0, this.scrollLeft + left), this.scrollWidth - this.clientWidth); }
  scrollIntoView(options) { this.scrollOptions = options; }
  focus() { this.focused = true; }
  blur() {}

  get firstElementChild() { return this.children[0] || null; }
  get nextElementSibling() {
    const siblings = this.parentElement?.children || [];
    return siblings[siblings.indexOf(this) + 1] || null;
  }
}

function fixture({ reducedMotion = false, homeData = {}, selectAllowed = true, keepLogin = false } = {}) {
  const doc = {
    title: '',
    activeElement: null,
    createElementNS: (_namespace, tag) => new Element(tag),
    getElementById: id => ids.get(id)
  };
  const nav = new Element('navigation');
  const browser = new Element('browser');
  const root = new Element('window');
  root.append(nav, browser);
  const ids = new Map([['browser', browser], ['shanshui-navigation', nav]]);
  const winListeners = new Map();
  const tabContainer = new Element('tab-container');
  const selectedBrowser = new Element('selected-browser');
  const previousBrowser = new Element('previous-browser');
  const browserTabs = new Map([[selectedBrowser, {}], [previousBrowser, {}]]);
  const win = {
    innerWidth: 850, innerHeight: 640, URL, AbortController, setTimeout, clearTimeout,
    requestAnimationFrame() { return 1; }, cancelAnimationFrame() {},
    document: doc,
    gBrowser: { selectedBrowser, tabContainer, getTabForBrowser: browser => browserTabs.get(browser) },
    matchMedia: () => ({ matches: reducedMotion }),
    addEventListener(type, callback) { winListeners.set(type, callback); },
    removeEventListener(type) { winListeners.delete(type); }
  };
  let selectedContext = 'a';
  const actions = [];
  const selections = [];
  const selectionStates = [];
  const navigations = [];
  const captionButtons = new Element('hbox');
  const ui = installStandaloneWindow(win, {
    captionButtons, keepLogin,
    selectedContext: () => selectedContext,
    selectContext: context => {
      selections.push(context);
      const panel = [...root.children, ...browser.children].find(child => child.id === 'shanshui-internal');
      selectionStates.push({ contentDisplay: browser.style.display, panelHidden: panel.hidden });
      if (!selectAllowed) return false;
      selectedContext = context;
      return true;
    },
    action: message => actions.push(message),
    navigationBar: {
      addTool(control) { nav.append(control); },
      refresh() {},
      focus() { navigations.push({ context: selectedContext, action: 'focus' }); }
    }
  });
  const tabs = [
    { id: 'home', context: 'home', title: '起始页', home: true },
    { id: 'tab-a', context: 'a', title: '页面 A', web: true, url: 'https://a.example/', canReload: true },
    { id: 'tab-b', context: 'b', title: '页面 B', web: true, url: 'https://b.example/', canReload: true },
    { id: 'tab-locked', context: 'locked', title: '待授权', web: false }
  ];
  const model = (active = 'tab-a', patch = {}) => ({
    name: '测试站点', active, ready: true, tabs, panel: {}, ...patch
  });
  ui.update(model('tab-a', { home: homeData }));
  const host = root.children.find(child => child.id === 'shanshui-tabs');
  assert.equal(captionButtons.parentElement, host, 'the Gecko window controls belong to the tab strip');
  const viewport = host.shadowRoot.children.find(child => child.className === 'tab-viewport');
  const homeButton = host.shadowRoot.children.find(child => child.className === 'home-button');
  const [leftArrow, list, rightArrow, searchButton] = viewport.children;
  const searchPanel = host.shadowRoot.children.find(child => child.className === 'tab-menu tab-search');
  host.shadowRoot.elementFromPoint = x => list.children[Math.floor(x / 100)];
  const add = host.shadowRoot.children.find(child => child.className === 'tab-add');
  assert.equal(add.nextElementSibling.tagName, 'slot', 'native window controls follow the new-tab button');
  const contextMenu = host.shadowRoot.children.find(child => child.className?.includes('tab-context-menu'));
  const row = id => {
    const box = list.children.find(child => child.dataset.id === id);
    assert.ok(box, `tab row exists for ${id}`);
    return box;
  };
  return {
    actions, list, add, model, row, root, doc,
    historyButton: nav.firstElementChild,
    historyPanel: host.shadowRoot.children.find(child => child.className === 'tab-menu history-panel'),
    geckoBrowser: win.gBrowser.selectedBrowser, previousBrowser,
    selections, selectionStates, navigations, contextMenu,
    leftArrow, rightArrow, viewport, homeButton, searchButton, searchPanel,
    sendWindow(type, event) { winListeners.get(type)?.({ ...event, type }); },
    selectGeckoTab(context) { selectedContext = context; tabContainer.dispatch('TabSelect'); },
    selectedContext: () => selectedContext, ui
  };
}

const namedBrowser = fixture();
const brand = namedBrowser.root.children.find(child => child.id === 'shanshui-tabs')
  .shadowRoot.children.find(child => child.className === 'brand');
assert.equal(namedBrowser.doc.title, '山水·子房 · 测试站点');
assert.equal(brand.textContent, '测试站点', 'the custom browser name remains visible');
namedBrowser.ui.update(namedBrowser.model('tab-a', { name: '' }));
assert.equal(namedBrowser.doc.title, '山水·子房浏览器');
assert.equal(brand.textContent, '山水·子房浏览器');

const app = fixture({ reducedMotion: true });
const click = id => {
  const tab = app.row(id);
  tab.children[0].listeners.get('click')[0]({ isTrusted: true });
};

click('tab-b');
assert.equal(app.selectedContext(), 'b');
assert.equal(app.row('tab-b').hasAttribute('data-selected'), true, 'same-profile tab highlights immediately');
assert.equal(app.row('tab-b').scrollOptions.block, 'nearest');
assert.equal(app.row('tab-b').scrollOptions.inline, 'nearest');
assert.equal(app.row('tab-b').scrollOptions.behavior, 'auto', 'reduced-motion preference is honored');
assert.equal(app.actions.at(-1).local, true, 'authorized Gecko tab switch uses local selection');

click('tab-a');
assert.equal(app.selectedContext(), 'a');
assert.equal(app.row('tab-a').hasAttribute('data-selected'), true, 'rapid reverse switch updates the highlight immediately');
app.ui.update(app.model('tab-b'));
assert.equal(app.row('tab-a').hasAttribute('data-selected'), true, 'stale controller snapshot cannot flash the previous tab');
app.ui.shortcut(68, 1, false);
assert.deepEqual({ action: app.actions.at(-1).action, id: app.actions.at(-1).id }, { action: 'add-site', id: 'tab-a' }, 'shortcut targets the visible tab during snapshot lag');
app.ui.update(app.model('tab-a'));
assert.equal(app.row('tab-a').hasAttribute('data-selected'), true, 'controller snapshot reconciles the local selection');
assert.equal(app.ui.activeContext(), 'a');
app.ui.update(app.model('tab-b'));
assert.equal(app.ui.activeContext(), 'a', 'an older notification cannot reverse the latest physical selection');
app.ui.update(app.model('tab-a'));

const keyboardSelection = fixture();
keyboardSelection.ui.update(keyboardSelection.model('tab-a', { panel: { kind: 'domain', url: 'https://example.invalid' } }));
assert.equal(keyboardSelection.ui.shortcut(76, 1, false), true, 'Ctrl+L is consumed inside the trusted prompt');
assert.equal(keyboardSelection.navigations.length, 0, 'the prompt keeps keyboard focus');
assert.equal(keyboardSelection.ui.tabCommand('key_selectTab2'), true);
assert.deepEqual(keyboardSelection.actions.at(-1), { action: 'select', context: 'a', id: 'tab-b', local: true });
assert.equal(keyboardSelection.row('tab-b').hasAttribute('data-selected'), true, 'Gecko Ctrl+Tab highlights the newly visible page immediately');
assert.equal(keyboardSelection.root.children.find(child => child.id === 'shanshui-internal').hidden, true, 'a stale authorization panel does not cover the newly selected page');
keyboardSelection.ui.update(keyboardSelection.model('tab-a', { panel: { kind: 'domain', url: 'https://example.invalid' } }));
assert.equal(keyboardSelection.row('tab-b').hasAttribute('data-selected'), true, 'a stale authorization snapshot does not undo Gecko selection');
assert.equal(keyboardSelection.ui.inPanel(), false, 'page focus follows the visible surface');
assert.equal(keyboardSelection.ui.canNavigate(), true, 'the previous prompt cannot discard an address submission on the new tab');
keyboardSelection.ui.shortcut(76, 1, false);
assert.deepEqual(keyboardSelection.navigations.at(-1), { context: 'b', action: 'focus' });
keyboardSelection.ui.panelAction('stop');
assert.deepEqual(keyboardSelection.actions.at(-1), { action: 'stop', context: 'b', id: 'tab-b' });
keyboardSelection.ui.update(keyboardSelection.model('tab-a', { ready: false, panel: { kind: 'restore', count: 2 } }));
assert.equal(keyboardSelection.row('tab-a').hasAttribute('data-selected'), true, 'the instance-wide restore prompt owns the selection');
assert.equal(keyboardSelection.root.children.find(child => child.id === 'shanshui-internal').hidden, false);
assert.equal(keyboardSelection.ui.inPanel(), true);
assert.equal(keyboardSelection.ui.canNavigate(), false);
keyboardSelection.ui.shortcut(68, 4, false);
assert.equal(keyboardSelection.navigations.length, 1, 'Alt+D preserves focus while the restore choice is pending');

app.ui.update(app.model('tab-a', { tabs: app.model().tabs.map(tab => ({ ...tab, loading: tab.id === 'tab-b' })) }));
assert.equal(app.row('tab-b').hasAttribute('data-loading'), true, 'loading state is rendered on its tab');
assert.equal(app.row('tab-b').children[0].getAttribute('aria-busy'), 'true');
app.ui.update(app.model('tab-a'));
assert.equal(app.row('tab-b').hasAttribute('data-loading'), false, 'loading state clears when navigation settles');

const gated = fixture();
const gatedClick = gated.row('tab-locked').children[0].listeners.get('click')[0];
gated.ui.update(gated.model('tab-a', { panel: { kind: 'domain', url: 'https://example.invalid' } }));
gatedClick({ isTrusted: true });
assert.deepEqual(gated.selections, [], 'authorization prompt never selects an unmanaged page locally');
assert.equal(gated.row('tab-a').hasAttribute('data-selected'), true, 'authorization state remains controller-owned');
assert.equal(gated.actions.at(-1).local, false, 'gated tab selection goes through the controller');
gated.selectGeckoTab('locked');
assert.equal(gated.row('tab-a').hasAttribute('data-selected'), true, 'Gecko cannot expose an unmanaged tab while authorization is pending');
assert.equal(gated.ui.activeContext(), 'a');

const input = (fields = {}) => ({ isTrusted: true, preventDefault() {}, stopPropagation() {}, ...fields });
const selected = fixture();
selected.add.dispatch('click', input());
assert.deepEqual(selected.actions.at(-1), { action: 'new', context: 'a' });
selected.row('tab-b').children[0].dispatch('click', input());
selected.ui.shortcut(87, 1, false);
assert.deepEqual(
  { action: selected.actions.at(-1).action, id: selected.actions.at(-1).id, context: selected.actions.at(-1).context },
  { action: 'close', id: 'tab-b', context: 'b' },
  'close action resolves the tab selected by Gecko while the controller snapshot is stale'
);

const context = fixture();
const openBackgroundMenu = () => context.row('tab-b').dispatch('contextmenu', input({ clientX: 800, clientY: 600 }));
const targetItem = action => context.contextMenu.children.find(item => item.dataset.action === action);
for (const action of ['copy-address', 'reload-tab', 'duplicate-tab', 'close', 'close-others', 'close-right']) {
  openBackgroundMenu();
  assert.equal(context.contextMenu.hidden, false);
  assert.equal(context.contextMenu.style.left, '690px', 'context menu fits in the window');
  assert.equal(context.contextMenu.style.top, '460px');
  targetItem(action).dispatch('click', input());
  assert.deepEqual(context.actions.at(-1), { action, id: 'tab-b', context: 'a' });
  assert.equal(context.contextMenu.hidden, true);
  assert.equal(context.selectedContext(), 'a', 'right clicking a background tab never selects it');
}
context.row('tab-locked').dispatch('keydown', input({ key: 'F10', shiftKey: true }));
assert.equal(targetItem('copy-address').disabled, true);
assert.equal(targetItem('reload-tab').disabled, true);
assert.equal(targetItem('close-right').hidden, true);
context.contextMenu.dispatch('keydown', input({ key: 'End' }));
assert.equal(targetItem('close-others').focused, true);
context.contextMenu.dispatch('keydown', input({ key: 'ArrowDown' }));
assert.equal(targetItem('duplicate-tab').focused, true);
context.contextMenu.dispatch('keydown', input({ key: 'Escape' }));
assert.equal(context.contextMenu.hidden, true);
assert.equal(context.row('tab-locked').children[0].focused, true);
openBackgroundMenu();
context.sendWindow('pointerdown', input({ composedPath: () => [] }));
assert.equal(context.contextMenu.hidden, true);
openBackgroundMenu();
context.ui.update(context.model('tab-a', { tabs: context.model().tabs.filter(tab => tab.id !== 'tab-b') }));
assert.equal(context.contextMenu.hidden, true, 'removed targets cannot receive stale menu actions');
context.ui.update(context.model('tab-a', { tabs: context.model().tabs.map(tab => ({ ...tab, favicon: 'https://untrusted.example/favicon' })) }));
assert.equal(context.row('tab-a').children[0].children[0].style.backgroundImage, '', 'site URLs never become chrome image requests');

const dragging = fixture();
const pointer = (x, fields = {}) => input({ clientX: x, clientY: 20, pointerId: 1, isPrimary: true, button: 0, ...fields });
const ids = () => dragging.list.children.map(row => row.dataset.id);
const original = ids();
dragging.row('tab-a').dispatch('pointerdown', pointer(48));
dragging.sendWindow('pointermove', pointer(54));
assert.equal(dragging.row('tab-a').hasAttribute('data-dragging'), false);
dragging.sendWindow('pointermove', pointer(160));
assert.deepEqual(ids(), ['tab-b', 'tab-a', 'tab-locked'], 'drag across a tab center immediately previews the new order');
assert.deepEqual(dragging.actions, [], 'dragging does not send a command for every pointer move');
dragging.ui.update(dragging.model());
assert.equal(ids()[1], 'tab-a', 'ordinary page updates preserve the drag preview');
dragging.sendWindow('pointerup', pointer(160));
assert.deepEqual(dragging.actions.at(-1), { action: 'move', context: 'a', id: 'tab-a', to: 2 });
assert.equal(dragging.row('tab-a').hasAttribute('data-dragging'), false);
const expected = ids().map(id => dragging.model().tabs.find(tab => tab.id === id));
dragging.ui.update(dragging.model('tab-a', { tabs: [dragging.model().tabs[0], ...expected] }));
dragging.row('tab-b').dispatch('pointerdown', pointer(40));
dragging.sendWindow('pointermove', pointer(170));
assert.deepEqual(ids(), original);
dragging.sendWindow('pointercancel', pointer(170));
assert.deepEqual(ids(), expected.map(tab => tab.id), 'canceling a drag restores the confirmed order');
assert.equal(dragging.actions.length, 1);

const profiles = fixture();
const mixedTabs = profiles.model().tabs.map(tab => tab.id === 'tab-b' || tab.home ? { ...tab, context: undefined, web: false } : tab);
profiles.ui.update(profiles.model('tab-a', { tabs: mixedTabs }));
const remote = profiles.row('tab-b');
const pressRemote = () => {
  remote.dispatch('pointerdown', pointer(150, { target: remote.children[0] }));
  remote.dispatch('mousedown', pointer(150, { target: remote.children[0] }));
};
pressRemote();
assert.equal(profiles.actions.length, 0, 'pressing a tab in another profile keeps the source window alive for dragging');
profiles.sendWindow('pointerup', pointer(150, {
  target: profiles.root.children.find(child => child.id === 'shanshui-tabs'),
  composedPath: () => [remote.children[0], remote, profiles.list]
}));
remote.dispatch('click', input({ detail: 1, target: remote.children[0] }));
assert.deepEqual(profiles.actions, [{ action: 'select', context: 'a', id: 'tab-b', local: false }]);
profiles.actions.length = 0;
pressRemote();
profiles.sendWindow('pointerup', pointer(48, { target: profiles.row('tab-a').children[0] }));
assert.equal(profiles.actions.length, 0, 'a canceled click cannot activate another profile');
pressRemote();
profiles.sendWindow('pointermove', pointer(40));
profiles.sendWindow('pointercancel', pointer(40));
assert.equal(profiles.actions.length, 0, 'canceling a cross-profile drag preserves the current window');
pressRemote();
profiles.sendWindow('pointermove', pointer(40));
assert.equal(profiles.actions.length, 0, 'cross-profile drag preview leaves selection and its window untouched');
profiles.sendWindow('pointerup', pointer(40));
profiles.row('tab-a').dispatch('click', input({ detail: 1 }));
remote.dispatch('click', input({ detail: 1 }));
assert.deepEqual(profiles.actions, [
  { action: 'move', context: 'a', id: 'tab-b', to: 1 },
  { action: 'select', context: 'a', id: 'tab-b', local: false }
], 'the move is committed before switching to the dragged profile, and the generated click is inert');
profiles.homeButton.dispatch('click', input());
assert.deepEqual(profiles.actions.at(-1), { action: 'select', context: 'a', id: 'home', local: false });

const directory = { bookmarks: Array.from({ length: 23 }, (_, i) => ({
  name: '站点 ' + i, url: 'https://site' + i + '.example/', site: { id: 'site-' + i }
})) };
const instantHome = fixture({ homeData: directory });
const homeSurface = instantHome.root.children.find(child => child.id === 'shanshui-internal');
const homeBody = homeSurface.shadowRoot.children.find(child => child.tagName === 'main');
instantHome.doc.activeElement = instantHome.geckoBrowser;
instantHome.homeButton.dispatch('mousedown', input({ button: 0 }));
assert.equal(instantHome.selectedContext(), 'home', 'Home switches inside Gecko on mouse down');
assert.equal(homeSurface.hidden, false, 'the directory paints before the controller confirms selection');
assert.equal(homeSurface.hasAttribute('data-home-overlay'), true);
assert.equal(homeSurface.parentElement.style.display, '', 'Home preserves the Gecko browser frames');
assert.equal(homeBody.focused, true, 'Home owns keyboard focus so its controls remain reachable');
assert.equal(instantHome.homeButton.getAttribute('aria-pressed'), 'true');
assert.equal(instantHome.row('tab-a').hasAttribute('data-selected'), false);
assert.deepEqual(instantHome.actions, [{ action: 'select', context: 'a', id: 'home', local: true }]);
instantHome.homeButton.dispatch('click', input());
instantHome.homeButton.dispatch('mousedown', input({ button: 0 }));
instantHome.homeButton.dispatch('click', input());
assert.equal(instantHome.actions.length, 1, 'release and repeated Home presses do not repeat selection');
assert.equal(instantHome.ui.inPanel(), true);
assert.equal(instantHome.ui.canNavigate(), true);
instantHome.ui.shortcut(76, 1, false);
assert.deepEqual(instantHome.navigations.at(-1), { context: 'home', action: 'focus' });
const firstHomeLink = homeBody.children.find(child => child.className === 'home-grid').children[0].children[1];
firstHomeLink.dispatch('click', input());
assert.deepEqual(instantHome.actions.at(-1), { action: 'home-open', context: 'home', id: 'home', url: 'https://site0.example/', siteID: 'site-0' });

const homeMast = homeBody.children[0];
const homeSearch = homeBody.children.find(child => child.type === 'search');
const homePager = () => homeBody.children.find(child => child.className === 'pagination');
homePager().children.at(-1).dispatch('click', input());
assert.equal(homePager().children[1].textContent, ' 2 / 2 ');
instantHome.ui.update(instantHome.model('tab-b', { panel: { kind: 'domain', url: 'https://b.example/' } }));
assert.equal(instantHome.ui.activePanel().kind, 'home', 'a late authorization snapshot keeps the selected Home surface');
assert.equal(homeBody.children[0], homeMast, 'late snapshots preserve Home nodes');
let homeBlurred = false;
homeSurface.shadowRoot.activeElement = { blur() { homeBlurred = true; } };
instantHome.row('tab-a').children[0].dispatch('click', input());
assert.equal(instantHome.selectedContext(), 'a');
assert.equal(homeSurface.hidden, true);
assert.equal(homeBlurred, true, 'leaving Home releases shadow focus for Gecko content focus restoration');
assert.deepEqual(instantHome.selectionStates.at(-1), { contentDisplay: '', panelHidden: true }, 'the content frame exists before Gecko begins restoring its focus');
assert.equal(instantHome.ui.inPanel(), false);
instantHome.homeButton.dispatch('click', input());
assert.equal(instantHome.selectedContext(), 'home', 'touch and keyboard generated clicks also open Home');
assert.equal(homeBody.children[0], homeMast, 'returning to Home reuses its directory');
assert.equal(homePager().children[1].textContent, ' 2 / 2 ', 'returning to Home preserves its page');
homeSearch.value = 'site22.example';
homeSearch.dispatch('input', input());
instantHome.ui.update(instantHome.model('home', { panel: { kind: 'home' }, home: structuredClone(directory) }));
assert.equal(homeBody.children[0], homeMast, 'equivalent directory snapshots preserve the search input');
assert.equal(homeSearch.value, 'site22.example');
instantHome.row('tab-a').children[0].dispatch('click', input());
instantHome.ui.shortcut(36, 4, false);
assert.equal(instantHome.selectedContext(), 'home', 'Alt+Home follows the same immediate selection path');
assert.equal(homeBody.children.find(child => child.type === 'search'), homeSearch);
instantHome.ui.update(instantHome.model('home', { panel: { kind: 'home' }, home: { bookmarks: [{ name: '新站点', url: 'https://new.example/' }] } }));
assert.notEqual(homeBody.children[0], homeMast, 'changed directory data refreshes the Home content');
assert.equal(homeBody.children.some(child => child.type === 'search'), false);
const refreshedPresets = homeBody.children.find(child => child.className === 'home-grid').children[0];
const refreshedLink = refreshedPresets.children.find(child => child.title === 'https://new.example/');
assert.ok(refreshedLink, 'a hidden search must not filter the refreshed directory');
refreshedLink.dispatch('click', input());
assert.deepEqual(instantHome.actions.at(-1), { action: 'home-open', context: 'home', id: 'home', url: 'https://new.example/', siteID: '' });

for (const panel of [{ kind: 'restore', count: 2 }, { kind: 'waiting' }]) {
  const unavailableHome = fixture({ homeData: directory });
  unavailableHome.doc.activeElement = unavailableHome.geckoBrowser;
  unavailableHome.ui.update(unavailableHome.model('tab-a', { ready: false, panel }));
  const unavailableSurface = unavailableHome.root.children.find(child => child.id === 'shanshui-internal');
  const unavailableBody = unavailableSurface.shadowRoot.children.find(child => child.tagName === 'main');
  assert.equal(unavailableBody.focused, true, 'restore and disconnected panels own keyboard focus');
  unavailableHome.homeButton.dispatch('mousedown', input({ button: 0 }));
  unavailableHome.homeButton.dispatch('click', input());
  unavailableHome.ui.shortcut(36, 4, false);
  assert.equal(unavailableHome.selectedContext(), 'a');
  assert.deepEqual(unavailableHome.actions, [], 'Home preserves restore and disconnected instance panels');
}
const untrustedHome = fixture();
untrustedHome.homeButton.dispatch('mousedown', input({ button: 0, isTrusted: false }));
untrustedHome.homeButton.dispatch('click', input({ isTrusted: false }));
assert.equal(untrustedHome.selectedContext(), 'a');
assert.deepEqual(untrustedHome.actions, []);
const previousFocusHome = fixture();
previousFocusHome.doc.activeElement = previousFocusHome.previousBrowser;
previousFocusHome.homeButton.dispatch('mousedown', input({ button: 0 }));
const previousFocusSurface = previousFocusHome.root.children.find(child => child.tagName === 'browser').children[0];
const previousFocusBody = previousFocusSurface.shadowRoot.children.find(child => child.tagName === 'main');
assert.equal(previousFocusBody.focused, true, 'Home takes keyboard focus from an old managed browser while Gecko finishes switching');
const unrelatedFocusHome = fixture();
unrelatedFocusHome.doc.activeElement = new Element('browser');
unrelatedFocusHome.homeButton.dispatch('mousedown', input({ button: 0 }));
const unrelatedFocusSurface = unrelatedFocusHome.root.children.find(child => child.tagName === 'browser').children[0];
const unrelatedFocusBody = unrelatedFocusSurface.shadowRoot.children.find(child => child.tagName === 'main');
assert.equal(unrelatedFocusBody.focused, undefined, 'Home preserves focus held by an unrelated browser or chrome control');
const refusedHome = fixture({ selectAllowed: false });
refusedHome.selectGeckoTab('home');
const refusedBrowser = refusedHome.root.children.find(child => child.tagName === 'browser');
const refusedSurface = refusedBrowser.children.find(child => child.id === 'shanshui-internal');
refusedHome.row('tab-a').children[0].dispatch('click', input());
assert.equal(refusedHome.selectedContext(), 'home');
assert.equal(refusedSurface.hidden, false, 'a refused Gecko selection restores the Home surface immediately');
assert.equal(refusedBrowser.style.display, '');
assert.equal(refusedSurface.parentElement, refusedBrowser);
assert.deepEqual(refusedHome.actions.at(-1), { action: 'select', context: 'home', id: 'tab-a', local: false });

const failed = fixture();
const summary = failed.root.children.find(el => el.id === 'shanshui-status').shadowRoot.children.find(el => el.className === 'restore-summary');
assert.equal(summary.hidden, true);
failed.ui.update(failed.model('tab-a', { restoreFailureCount: 2 }));
assert.equal(summary.hidden, false);
summary.dispatch('click', input());
assert.equal(failed.selectedContext(), 'home');
const records = [
  { id: 'r1', address: 'example.test/item', reason: '等待浏览器内核响应超时' },
  { id: 'r2', address: 'example.test/item', reason: '无法访问浏览器资料目录' }
];
const failures = rows => failed.ui.update(failed.model('home', { panel: { kind: 'home' }, restoreFailureCount: rows.length, restoreFailures: rows }));
failures(records);
const failedHome = failed.root.children.find(child => child.tagName === 'browser').children.find(el => el.id === 'shanshui-internal');
const failedBody = failedHome.shadowRoot.children.find(el => el.tagName === 'main');
const failureList = () => failedBody.children.find(el => el.className?.includes('restore-failures'));
assert.equal(summary.hidden, true);
const [, firstFailure, secondFailure] = failureList().children;
assert.equal(firstFailure.children[0].children[1].textContent, records[0].reason);
firstFailure.children[1].dispatch('click', input({ isTrusted: false }));
assert.equal(failed.actions.at(-1).action, 'select');
secondFailure.children[1].dispatch('click', input());
assert.deepEqual(failed.actions.at(-1), { action: 'retry-restore', context: 'home', id: 'r2' });
failures(records.slice(0, 1));
assert.equal(failureList().children.length, 2);
failureList().children[1].children[2].dispatch('click', input());
assert.deepEqual(failed.actions.at(-1), { action: 'dismiss-restore', context: 'home', id: 'r1' });
failures([]);
assert.equal(failureList(), undefined);

const home = fixture();
assert.equal(home.homeButton.tagName, 'button');
assert.equal(home.homeButton.getAttribute('aria-label'), '主页');
assert.equal(home.viewport.contains(home.homeButton), false);
assert.deepEqual(home.list.children.map(row => row.dataset.id), ['tab-a', 'tab-b', 'tab-locked']);
function returnHome() {
  home.selectGeckoTab('home');
  home.ui.update(home.model('home', { panel: { kind: 'home' } }));
  assert.equal(home.homeButton.getAttribute('aria-pressed'), 'true');
}
returnHome();
home.ui.tabCommand('key_selectTab1');
assert.equal(home.selectedContext(), 'a', 'Ctrl+1 selects the first webpage');
assert.equal(home.homeButton.getAttribute('aria-pressed'), 'false');
assert.equal(home.row('tab-a').hasAttribute('data-selected'), true);
returnHome();
home.ui.shortcut(9, 3, false);
assert.equal(home.actions.at(-1).id, 'tab-locked', 'backwards from home selects the last tab');
home.ui.shortcut(9, 1, false);
assert.equal(home.selectedContext(), 'a', 'forwards from home selects the first tab');
home.ui.shortcut(9, 3, false);
assert.equal(home.actions.at(-1).id, 'tab-locked', 'rotation wraps past the home button');
home.ui.shortcut(36, 4, false);
assert.equal(home.actions.at(-1).id, 'home', 'Alt+Home targets the internal home document');
home.selectGeckoTab('home');
home.ui.update(home.model('home', { tabs: [home.model().tabs[0]], panel: { kind: 'home' } }));
assert.equal(home.list.children.length, 0);
assert.equal(home.viewport.hidden, true, 'home-only windows reserve no space for tab scrolling');
home.actions.length = 0;
for (const command of ['key_selectTab1', 'key_selectLastTab', 'Browser:NextTab', 'Browser:PrevTab']) {
  assert.equal(home.ui.tabCommand(command), true);
}
home.ui.shortcut(87, 1, false);
assert.equal(home.actions.length, 0, 'empty windows keep the home document open');

const scroll = fixture();
scroll.list.scrollWidth = 620;
scroll.ui.update(scroll.model());
assert.equal(scroll.leftArrow.hidden, false);
assert.equal(scroll.leftArrow.disabled, true);
scroll.rightArrow.dispatch('click', input());
assert.equal(scroll.list.scrollLeft, 140);
scroll.list.dispatch('wheel', input({ deltaX: 0, deltaY: 3, deltaMode: 1 }));
assert.equal(scroll.list.scrollLeft, 200);
scroll.list.dispatch('wheel', input({ deltaX: 35, deltaY: 0, deltaMode: 0 }));
assert.equal(scroll.rightArrow.disabled, true);
scroll.viewport.clientWidth = scroll.list.clientWidth = 630;
scroll.ui.update(scroll.model());
assert.equal(scroll.rightArrow.hidden, true);

// The picker uses only the currently visible instance's rows. All commands
// still go through the same guarded local or cross-profile selection path.
const finder = fixture();
const { searchButton, searchPanel } = finder;
const [searchField, matches, emptySearch] = searchPanel.children;
const searchInput = searchField.children[0];
const filterTabs = value => { searchInput.value = value; searchInput.dispatch('input', input()); };
const searchKey = (key, options) => searchInput.dispatch('keydown', input({ key, ...options }));
const matchIDs = () => matches.children.filter(row => !row.hidden).map(row => row.dataset.id);
assert.equal(searchButton.hidden, true, 'short strips keep the original layout');
finder.list.scrollWidth = 720;
const finderTabs = [...finder.model().tabs, {
  id: 'remote', title: '账户余额', url: 'https://private.example/account?secret=123'
}];
const crowded = finder.model('tab-a', { tabs: finderTabs });
finder.ui.update(crowded);
assert.equal(searchButton.hidden, false);
searchButton.dispatch('click', { isTrusted: false });
assert.equal(searchPanel.hidden, true);
searchButton.dispatch('click', input());
assert.equal(searchInput.focused, true);
assert.deepEqual(matchIDs(), ['tab-a', 'tab-b', 'tab-locked', 'remote']);
filterTabs('secret');
assert.deepEqual(matchIDs(), [], 'address query and path are excluded');
assert.equal(emptySearch.hidden, false);
searchKey('Enter');
assert.equal(finder.actions.length, 0);
filterTabs('账户 PRIVATE');
assert.deepEqual(matchIDs(), ['remote']);
searchKey('Enter', { isComposing: true });
searchKey('Enter', { isTrusted: false });
assert.equal(finder.actions.length, 0, 'composing text cannot change tabs');
searchKey('Enter');
assert.deepEqual(finder.actions.pop(), { action: 'select', id: 'remote', context: 'a', local: false });
assert.equal(searchInput.value, '');
assert.equal(matches.children.length, 0);
assert.equal(searchPanel.hidden, true);
assert.equal(finder.ui.shortcut(65, 3, false), true);
finder.ui.shortcut(65, 3, true);
searchKey('ArrowUp');
assert.equal(searchInput.getAttribute('aria-activedescendant'), 'match-remote');
const stale = matches.children.at(-1);
finder.ui.update(finder.model());
stale.dispatch('click', input());
assert.equal(finder.actions.length, 0, 'a removed search result cannot activate another tab');
assert.equal(searchInput.getAttribute('aria-activedescendant'), 'match-tab-a');
searchKey('ArrowDown');
finder.ui.update(finder.model('tab-a', { dark: true }));
assert.equal(searchInput.getAttribute('aria-activedescendant'), 'match-tab-b');
searchKey('Enter');
assert.equal(finder.selectedContext(), 'b');
finder.ui.shortcut(65, 3, false);
filterTabs('页面');
searchKey('Escape');
assert.equal(searchPanel.hidden, true);
assert.equal(finder.geckoBrowser.focused, true);
finder.ui.shortcut(65, 3, false);
finder.sendWindow('pointerdown', input({ composedPath: () => [] }));
assert.equal(searchPanel.hidden, true);
finder.ui.shortcut(65, 3, false);
finder.ui.update(finder.model('tab-b', { panel: { kind: 'domain' } }));
assert.equal(searchPanel.hidden, true, 'authorization takes precedence over a picker');
finder.ui.shortcut(65, 3, false);
assert.equal(searchPanel.hidden, true);
home.ui.shortcut(65, 3, false);
assert.equal(home.searchPanel.hidden, true, 'home is never a search result');

// History reads are local to the current persistent window. Simulate a late
// reply after blur, and a query sent before the input debounce expired.
const privateWindow = fixture();
privateWindow.historyButton.dispatch('click', input({ isTrusted: false }));
assert.equal(privateWindow.historyPanel.hidden, true);
privateWindow.ui.shortcut(72, 1, false);
assert.equal(privateWindow.historyPanel.children[4].textContent, '临时窗口不记录浏览历史');
assert.deepEqual(privateWindow.actions, []);
privateWindow.sendWindow('blur');
assert.equal(privateWindow.historyPanel.hidden, true);
assert.equal(privateWindow.ui.shortcut(46, 3, false), true);
assert.equal(privateWindow.historyPanel.children[3].hidden, true);
assert.equal(privateWindow.historyPanel.children[4].textContent, '临时窗口不记录浏览历史');
privateWindow.sendWindow('blur');

const queries = [];
let nativeClearDialogs = 0;
const historyDB = { executeCached(sql, params) {
  return new Promise(resolve => queries.push({ params, resolve }));
} };
globalThis.ChromeUtils = { importESModule(name) {
  if (name.endsWith('/PlacesUtils.sys.mjs')) return { PlacesUtils: { promiseDBConnection: async () => historyDB } };
  if (name === 'resource:///modules/Sanitizer.sys.mjs') return { Sanitizer: {
    showUI(win) { assert.equal(win.document, visits.doc); nativeClearDialogs++; }
  } };
  return { PrivateBrowsingUtils: { isWindowPrivate: () => false } };
} };
globalThis.Services = { prefs: { getBoolPref: () => true, prefIsLocked: () => false } };
const visits = fixture({ keepLogin: true });
const [heading, field, historyRows, confirmation] = visits.historyPanel.children;
const historyInput = field.firstElementChild;
const settle = () => new Promise(resolve => setImmediate(resolve));
const answer = async (query, title) => {
  const data = { id: 2, guid: '123456789ABC', title, url: 'https://history.example/article?private=query#anchor', last_visit_date: Date.now() * 1000 };
  query.resolve([{ getResultByName: key => data[key] }]);
  await settle();
};
visits.ui.shortcut(72, 1, false);
await settle();
assert.equal(queries.length, 1);
visits.ui.shortcut(72, 1, true);
assert.equal(visits.historyPanel.hidden, false);
historyInput.value = 'Lake';
historyInput.dispatch('input', input());
visits.historyPanel.dispatch('keydown', input({ target: historyInput, key: 'Enter', isComposing: true }));
assert.equal(queries.length, 1);
visits.historyPanel.dispatch('keydown', input({ target: historyInput, key: 'Enter' }));
await settle();
assert.equal(queries[1].params.term, 'lake');
await answer(queries[0], 'Obsolete');
assert.deepEqual(visits.actions, []);
assert.equal(historyRows.children.length, 0);
await answer(queries[1], 'Lake');
assert.deepEqual(visits.actions, [{ action: 'history-open', id: 'tab-a', context: 'a', url: 'https://history.example/article?private=query#anchor' }]);
assert.equal(visits.historyPanel.hidden, true);
assert.equal(historyInput.value, '');
visits.historyButton.dispatch('click', input());
await settle();
visits.sendWindow('blur');
await answer(queries[2], 'Late');
assert.equal(historyRows.children.length, 0);
visits.ui.tabCommand('Browser:ShowAllHistory');
await settle();
await answer(queries[3], 'Ready');
const savedRow = historyRows.children[1].firstElementChild;
assert.equal(savedRow.title, 'history.example/article');
historyInput.value = 'River';
historyInput.dispatch('input', input());
assert.equal(historyRows.style.height, '180px');
visits.historyPanel.dispatch('keydown', input({ target: historyInput, key: 'Enter' }));
await settle();
const clearHistory = heading.children[1];
clearHistory.dispatch('click', input());
assert.equal(confirmation.hidden, false);
visits.historyPanel.dispatch('keydown', input({ key: 'Escape' }));
await settle();
await answer(queries[4], 'River late');
assert.equal(visits.actions.length, 1, 'cancelling a clear must also abandon the old Enter request');
assert.equal(historyRows.children.length, 0);
await answer(queries[5], 'River current');
assert.equal(historyRows.children[1].firstElementChild.getAttribute('aria-label'), '在新标签页打开 River current');
assert.equal(historyRows.style.height, '');
assert.equal(visits.historyPanel.hidden, false);
assert.equal(historyRows.hidden, false);
visits.sendWindow('blur');
assert.equal(visits.ui.shortcut(46, 3, false), true);
assert.equal(confirmation.hidden, false);
const ranges = confirmation.children[1].children;
assert.equal(ranges[0].getAttribute('aria-pressed'), 'true');
ranges[1].dispatch('click', input());
visits.ui.shortcut(46, 3, true);
assert.equal(visits.ui.tabCommand('Tools:Sanitize'), true);
assert.equal(ranges[1].getAttribute('aria-pressed'), 'true');
visits.historyPanel.dispatch('keydown', input({ key: 'Escape' }));
assert.equal(visits.historyPanel.hidden, true);
assert.equal(visits.ui.tabCommand('Tools:Sanitize'), true);
assert.equal(confirmation.hidden, false);
await settle();
assert.equal(queries.length, 6, 'jumping straight to clear does not load or expose visits');
assert.equal(nativeClearDialogs, 0, 'the shortcut only opens the history confirmation');
const otherData = confirmation.children[3].firstElementChild;
otherData.dispatch('click', input({ isTrusted: false }));
assert.equal(nativeClearDialogs, 0);
otherData.dispatch('click', input());
assert.equal(nativeClearDialogs, 1, 'other data opens the native dialog in this window');
visits.ui.update(visits.model('tab-a', { panel: { kind: 'domain' } }));
assert.equal(visits.historyPanel.hidden, true);
savedRow.dispatch('click', input());
assert.equal(visits.actions.length, 1, 'a stale row must not navigate after authorization changes');
visits.ui.shortcut(72, 1, false);
assert.equal(visits.ui.tabCommand('Tools:Sanitize'), true);
assert.equal(visits.historyPanel.hidden, true);
delete globalThis.Services;
delete globalThis.ChromeUtils;

// Check the accessible navigation buttons directly, including the transient Stop action.
const selectedTab = { linkedBrowser: new Element('browser') };
const browserRoot = new Element('window');
browserRoot.append(selectedTab.linkedBrowser);
const window = {
  gBrowser: { selectedTab, tabContainer: new Element('tabs') },
  document: {
    createElementNS: (_namespace, tag) => new Element(tag),
    getElementById: () => selectedTab.linkedBrowser
  }
};
let panel;
const invoked = [];
const toolbar = installNavigationBar(window, {
  canControl: () => true,
  currentPanel: () => panel,
  navigate: (_tab, action) => invoked.push(action)
});
toolbar.setVisible(true);
toolbar.update(selectedTab, { url: 'https://example.test/', canGoBack: true, loading: true });
const [back, forward, reload] = browserRoot.children[0].shadowRoot.children.filter(el => el.tagName === 'button');
assert.equal(back.disabled, false);
assert.equal(forward.disabled, true);
assert.equal(reload.getAttribute('aria-label'), '停止加载');
forward.dispatch('click', input());
reload.dispatch('click', input());
panel = { kind: 'waiting' };
toolbar.refresh();
back.dispatch('click', input());
assert.ok([back, forward, reload].every(button => button.disabled));
panel = { kind: 'error', canRetry: true };
toolbar.refresh();
assert.equal(reload.getAttribute('aria-label'), '刷新');
reload.dispatch('click', input());
assert.deepEqual(invoked, ['stop', 'reload']);

const css = await readFile(new URL('../internal/mullvad/desktop/StandaloneWindow.css', import.meta.url), 'utf8');
assert.match(css, /\.tab\[data-loading\]/);
assert.match(css, /\[role=tablist\]\s*\{[^}]*overflow-x:\s*auto/, 'overflowing tabs remain reachable');
assert.ok(css.includes('@media (prefers-reduced-motion: reduce)'));
const buttonMotion = css.match(/@media \(prefers-reduced-motion: no-preference\)\s*\{((?:[^{}]|\{[^{}]*\})*)\}/)?.[1];
assert.ok(buttonMotion, 'titlebar button motion respects the system motion preference');
assert.match(buttonMotion, /:is\(\.home-button, \.tab-add\)\s*\{[^}]*transition:\s*background-color/, 'changing hover in either direction fades the button face');
assert.match(buttonMotion, /::before\s*\{[^}]*transition:\s*transform/, 'only the glyph moves inside the fixed click target');
assert.match(buttonMotion, /:enabled:hover::before\s*\{[^}]*transform:/);
assert.match(buttonMotion, /:enabled:active::before\s*\{[^}]*transform:/);
assert.ok(css.includes('.tab-menu[data-open]'));
assert.match(css, /:host\(#shanshui-internal\[data-home-overlay\]\)\s*\{[^}]*position:\s*absolute/, 'Home covers the selected blank browser without removing Gecko frames from layout');
assert.match(css, /:host\(#shanshui-internal\[data-home-overlay\]\)\s*\{[^}]*z-index:\s*calc\(var\(--browser-area-z-index-tabbox,\s*2\)\s*\+\s*1\)/, 'Home paints above the native Gecko tabbox');

console.log('Standalone tab and menu regressions passed.');
