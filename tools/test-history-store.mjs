import assert from 'node:assert/strict';
import { DatabaseSync } from 'node:sqlite';
import { createHistoryStore } from '../internal/mullvad/desktop/HistoryStore.sys.mjs';

// Run the production SELECT with an in-memory copy of the relevant Places
// columns. Writes must use native history methods, even for an empty result.
const db = new DatabaseSync(':memory:');
db.exec(`CREATE TABLE moz_places (
  id INTEGER PRIMARY KEY, guid TEXT UNIQUE, url TEXT UNIQUE, title TEXT,
  last_visit_date INTEGER, hidden INTEGER, visit_count INTEGER
)`);
const insert = db.prepare('INSERT INTO moz_places VALUES (?, ?, ?, ?, ?, ?, ?)');
const guid = id => 'test' + String(id).padStart(8, '0');
const now = Date.now() * 1000;
function add(id, url, title = '第 ' + id + ' 项', hidden = 0, visits = 1) {
  insert.run(id, guid(id), url, title, now + Math.floor(id / 7), hidden, visits);
}
let imports = 0, locked = false, recording = false;
let reads = 0, fetched = 0, onRead;
const writes = [];
const PlacesUtils = {
  isValidGuid: value => /^[\w-]{12}$/.test(value),
  async promiseDBConnection() {
    return {
      async executeCached(sql, params) {
        assert.match(sql, /^\s*SELECT /);
        const rows = db.prepare(sql).all(params);
        reads++;
        fetched += rows.length;
        onRead?.();
        return rows.map(row => ({ getResultByName: key => row[key] }));
      }
    };
  },
  history: {
    async remove(id) {
      writes.push(['remove', id]);
      db.prepare('DELETE FROM moz_places WHERE guid = ?').run(id);
    },
    async removeVisitsByFilter({ beginDate, endDate }) { writes.push(['visits', beginDate, endDate]); },
    async clear() { writes.push(['clear']); }
  }
};
globalThis.ChromeUtils = {
  importESModule(name) {
    if (name === 'resource://gre/modules/PrivateBrowsingUtils.sys.mjs') {
      return { PrivateBrowsingUtils: { isWindowPrivate: win => win.isPrivate } };
    }
    assert.equal(name, 'resource://gre/modules/PlacesUtils.sys.mjs');
    imports++;
    return { PlacesUtils };
  }
};
globalThis.Services = { prefs: {
  getBoolPref(key) { assert.equal(key, 'places.history.enabled'); return recording; },
  prefIsLocked(key) { assert.equal(key, 'places.history.enabled'); return locked; },
  setBoolPref(key, value) {
    assert.equal(key, 'places.history.enabled');
    writes.push(['recording', value]);
    recording = value;
  }
} };

const win = { URL, isPrivate: false };
assert.equal(createHistoryStore(win), null);
assert.equal(createHistoryStore(win, false), null);
assert.equal(createHistoryStore({ isPrivate: true }, true), null);
assert.equal(createHistoryStore({}, true), null);
assert.equal(imports, 0);
const store = createHistoryStore(win, true);
assert.equal(store.recording, false);
assert.equal(store.canChangeRecording, true);
assert.deepEqual(writes, []);
assert.deepEqual(await store.list(), { entries: [], next: null });

for (let id = 1; id <= 85; id++) add(id, `https://site.test/item/${id}`);
for (let id = 86; id < 168; id++) add(id, `http://user:password@site.test/${id}`);
add(168, 'https://home.shanshui.invalid./');
add(169, 'https://hidden.test/', 'Hidden', 1);
add(170, 'about:blank');
add(171, 'file:///tmp/');
add(172, 'https://bookmark.test/', 'Bookmark', 0, 0);
add(173, 'http://[bad/');
const original = 'https://site.test:8443/Path?secret=abc#fragment';
add(174, original, original, 0, 9);
add(175, 'https://example.test/', '\u202eEXample 50%_OFF 李 Élan\u2069');
const first = await store.list('');
assert.equal(first.entries.length, 40);
assert.equal(first.entries[0].title, 'EXample 50%_OFF 李 Élan');
assert.deepEqual(first.entries[1], {
  guid: guid(174), url: original, title: 'site.test:8443/Path', address: 'site.test:8443/Path', at: now / 1000
});
for (const term of ['50%_oFf', '李', 'ÉLAN', ' élAn ', 'example.test']) {
  assert.deepEqual((await store.list(term)).entries, [first.entries[0]]);
}
for (const term of ['secret=abc', 'fragment', 'password', '50ab_OFF', "' OR 1=1 --"]) {
  assert.deepEqual((await store.list(term)).entries, []);
}
assert.deepEqual((await store.list('site.test:8443/path')).entries, [first.entries[1]]);

// Newer visits and deleting a visible page between reads must not shift
// the next page, including when two visits share the exact microsecond.
add(176, 'https://newer.test/');
await store.remove(first.entries.at(-1).guid);
const second = await store.list('', first.next);
const third = await store.list('', second.next);
assert.equal(second.entries.length, 40);
assert.equal(third.entries.length, 7);
assert.equal(third.next, null);
assert.deepEqual([...first.entries.slice(2), ...second.entries, ...third.entries].map(item => item.guid),
  Array.from({ length: 85 }, (_, i) => guid(85 - i)));
assert.equal((await store.list('第 48 项')).entries.length, 0);

// The display may decode letters but cannot turn an escaped separator or
// directional marker into an active character. Reopening uses the original URL.
const path = '%E6%B1%9F%E5%8D%97';
const escaped = '%2F%3F%23%5C%0A%E2%80%AE%EF%BC%8F%EF%BC%9F%E0%80%80';
const raw = `https://travel.test/${path}${escaped}?hidden=1#anchor`;
add(177, raw, raw);
add(178, 'https://travel.test/another', 'ПРИВЕТ');
add(179, 'https://travel.test/%C3%89', 'other');
for (const term of ['江南', '江', path, path.toLowerCase(), 'travel.test/江南', 'https://travel.test/江南']) {
  const { entries } = await store.list(term);
  assert.equal(entries.length, 1, term);
  assert.equal(entries[0].url, raw);
  assert.equal(entries[0].address, `travel.test/江南${escaped}`);
  assert.equal(entries[0].title, entries[0].address);
}
assert.equal((await store.list('привет')).entries[0].guid, guid(178));
assert.equal((await store.list('travel.test/é')).entries[0].guid, guid(179));
for (const term of ['江南', 'привет', 'É', '未访问的站点']) {
  fetched = 0;
  await store.list(term);
  assert.ok(fetched <= 2, `SQLite must filter candidates for ${term}`);
}

// The skipped protected URLs force a second SQL batch in a normal read.
// Cancel before opening the connection, inside a pending read, and after
// results have already been collected for a partial page.
for (const cancelAt of [0, 1, 2]) {
  const controller = new AbortController();
  reads = 0;
  if (!cancelAt) controller.abort();
  onRead = () => { if (reads === cancelAt) controller.abort(); };
  assert.deepEqual(await store.list('', null, controller.signal), { entries: [], next: null });
  assert.equal(reads, cancelAt);
}
onRead = null;
assert.equal((await store.list('')).entries.length, 40);

await assert.rejects(store.remove('https://example.test/'));
await assert.rejects(store.clear('unknown'));
assert.deepEqual(writes, [['remove', guid(48)]]);
const before = Date.now();
await store.clear('hour');
await store.clear('today');
await store.clear('all');
assert.equal(writes[1][0], 'visits');
assert.ok(writes[1][1].getTime() >= before - 3600000 && writes[1][1].getTime() <= Date.now() - 3600000);
assert.equal(writes[1][2] - writes[1][1], 3600000);
assert.equal(writes[2][0], 'visits');
assert.equal(+writes[2][1], new Date(writes[2][2]).setHours(0, 0, 0, 0));
assert.ok(+writes[2][2] >= before && +writes[2][2] <= Date.now());
assert.deepEqual(writes[3], ['clear']);
store.setRecording(true);
assert.equal(store.recording, true);
locked = true;
assert.equal(store.canChangeRecording, false);
assert.throws(() => store.setRecording(false));
assert.equal(store.recording, true);
assert.deepEqual(writes.slice(4), [['recording', true]]);
db.close();
console.log('History store: profile isolation, native preference, privacy, paging and deletion passed.');
