const HISTORY_PREF = 'places.history.enabled';
const PAGE_SIZE = 40;
const unsafeText = /[\u0000-\u001f\u007f-\u009f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]/g;

// moz_places has one row per URL. Keep the native microsecond timestamp and
// row ID in the cursor, even though the display only needs milliseconds.
const PAGE_QUERY = `
  SELECT id, guid, url, title, last_visit_date
    FROM moz_places
   WHERE hidden = 0 AND visit_count > 0 AND last_visit_date > 0
     AND (last_visit_date, id) < (:time, :id)
     AND (url GLOB 'https://*' OR url GLOB 'http://*')
     AND (:term = '' OR instr(lower(title), :term) OR instr(lower(url), :term)
          OR (:encoded != '' AND instr(lower(url), :encoded))
          OR (:upper != '' AND (instr(title, :upper) OR instr(url, :upper)
                                OR instr(lower(url), :encodedUpper))))
   ORDER BY last_visit_date DESC, id DESC
   LIMIT :limit`;

// SQLite only folds ASCII reliably. Narrow candidates with a contiguous
// literal or one Unicode letter in both cases, then match the full query.
function searchTerms(text) {
  const parts = text.match(/[\x20-\x7e]+|\p{Script=Han}+|[\p{L}\p{N}]/gu) || [];
  const term = parts.reduce((best, part) => part.length > best.length ? part : best, '');
  const encoded = encodeURIComponent(term).toLowerCase();
  const upper = /[^\x00-\x7f]/.test(term) && term.toUpperCase() !== term ? term.toUpperCase() : '';
  return { term, encoded: encoded === term ? '' : encoded, upper, encodedUpper: encodeURIComponent(upper).toLowerCase() };
}

// Decode individual UTF-8 letters and numbers for display. Reserved ASCII,
// invisible controls, look-alike separators and broken escapes stay encoded.
function readablePath(path) {
  return path.replace(/%[c-f][\da-f](?:%[89ab][\da-f]){1,3}/gi, sequence => {
    try {
      const character = decodeURIComponent(sequence);
      return /^[\p{L}\p{N}]$/u.test(character) ? character : sequence;
    } catch { return sequence; }
  });
}

function displayEntry(win, row, time) {
  const url = row.getResultByName('url');
  if (url.length > 32767 || /^https?:\/\/[^/?#]*@/i.test(url) || /[\r\n\t\\]/.test(url)) return null;
  let parsed;
  try { parsed = new win.URL(url); } catch { return null; }
  if (parsed.username || parsed.password || !parsed.hostname ||
      parsed.hostname.replace(/\.$/, '') === 'home.shanshui.invalid') return null;
  const address = (parsed.host + readablePath(parsed.pathname)).replace(unsafeText, '');
  let title = (row.getResultByName('title') || '').replace(unsafeText, '').trim();
  // Untitled pages sometimes use their complete URL as the title.
  const titleHost = title.split(/[/?#]/, 1)[0].toLowerCase();
  if (!title || /https?:\/\//i.test(title) || titleHost === parsed.host || titleHost === parsed.hostname) title = address;
  return { guid: row.getResultByName('guid'), url, title, address, at: Math.floor(time / 1000) };
}

export function createHistoryStore(win, keepLogin) {
  if (keepLogin !== true) return null;
  const { PrivateBrowsingUtils } = ChromeUtils.importESModule('resource://gre/modules/PrivateBrowsingUtils.sys.mjs');
  if (PrivateBrowsingUtils.isWindowPrivate(win) !== false) return null;
  const { PlacesUtils } = ChromeUtils.importESModule('resource://gre/modules/PlacesUtils.sys.mjs');

  return {
    get recording() { return Services.prefs.getBoolPref(HISTORY_PREF, false); },
    get canChangeRecording() { return !Services.prefs.prefIsLocked(HISTORY_PREF); },
    setRecording(enabled) {
      if (!this.canChangeRecording || typeof enabled !== 'boolean') throw new Error('无法更改浏览历史设置');
      Services.prefs.setBoolPref(HISTORY_PREF, enabled);
    },
    async list(query = '', cursor = null, signal) {
      if (signal?.aborted) return { entries: [], next: null };
      const db = await PlacesUtils.promiseDBConnection();
      const text = query.trim().toLowerCase();
      const terms = searchTerms(text);
      const entries = [];
      let last = cursor ?? { time: Number.MAX_SAFE_INTEGER, id: Number.MAX_SAFE_INTEGER };
      let next = null;
      for (;;) {
        if (signal?.aborted) return { entries: [], next: null };
        const rows = await db.executeCached(PAGE_QUERY, { ...last, ...terms, limit: PAGE_SIZE + 1 });
        if (signal?.aborted) return { entries: [], next: null };
        for (const row of rows) {
          last = { time: row.getResultByName('last_visit_date'), id: row.getResultByName('id') };
          const entry = displayEntry(win, row, last.time);
          if (!entry) continue;
          if (text) {
            // Never match a hidden query string or fragment.
            const raw = entry.url.split(/[?#]/, 1)[0];
            const visible = raw.slice(0, raw.indexOf('://') + 3) + entry.address;
            if (![entry.title, raw, visible].some(value => value.toLowerCase().includes(text))) continue;
          }
          if (entries.length === PAGE_SIZE) return { entries, next };
          entries.push(entry);
          next = last;
        }
        if (rows.length <= PAGE_SIZE) return { entries, next: null };
      }
    },
    async remove(guid) {
      if (!PlacesUtils.isValidGuid(guid)) throw new Error('无效的历史记录');
      await PlacesUtils.history.remove(guid);
    },
    async clear(range) {
      if (range === 'all') return PlacesUtils.history.clear();
      const endDate = new Date();
      const beginDate = new Date(endDate);
      if (range === 'today') beginDate.setHours(0, 0, 0, 0);
      else if (range === 'hour') beginDate.setTime(beginDate.getTime() - 3600000);
      else throw new Error('无效的清除时段');
      await PlacesUtils.history.removeVisitsByFilter({ beginDate, endDate });
    }
  };
}
