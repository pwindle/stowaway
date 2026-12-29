// Pick a moment, walk the folders, take things back.
import { h, replace, newId } from '../dom.js';
import { get, post, del, q, follow, download } from '../api.js';
import * as fmt from '../format.js';
import { button, action, field, radios, notice, manifest, fill, empty, loading, failure, modal, folderInput, jobProgress, confirmDialog, toast } from '../ui.js';

const ROW = 48;
const snapURL = (id, what, params) => `/api/snapshots/${encodeURIComponent(id)}/${what}?${params}`;
const fetchFile = (path) => download(path).catch((e) => toast(e.message, 'bad'));

// Backups usually start with a chain of single folders (drive, Users, name).
// Walk down it: list(path) gives a folder's entries.
export async function descend(list, path = '/', cap = 20) {
  let rows = await list(path);
  for (let i = 0; i < cap && rows?.length === 1 && rows[0].type === 'dir'; i++) {
    path = rows[0].path;
    rows = await list(path);
  }
  return { path, rows: rows || [] };
}

// A list that only builds the rows in view, with arrow-key movement.
function virtualList({ label, renderRow, onOpen, onToggle }) {
  const inner = h('div', { class: 'vlist-inner', role: 'presentation' });
  const el = h('div', { class: 'vlist', role: 'grid', 'aria-label': label, 'aria-multiselectable': 'true' }, inner);
  let items = [], focus = 0, frame = 0;
  function draw() {
    frame = 0;
    const from = Math.max(0, Math.floor(el.scrollTop / ROW) - 6);
    const to = Math.min(items.length, from + Math.ceil((el.clientHeight || 600) / ROW) + 12);
    const wanted = [];
    for (let i = from; i < to; i++) wanted.push(i);
    // Keep the focused row in the DOM so focus is not lost while scrolling.
    if (items.length && (focus < from || focus >= to)) wanted.push(focus);
    const had = el.contains(document.activeElement);
    replace(inner, wanted.map((i) => {
      const row = renderRow(items[i], i);
      row.setAttribute('role', 'row');
      row.setAttribute('aria-rowindex', i + 1);
      row.tabIndex = i === focus ? 0 : -1;
      row.dataset.i = i;
      row.style.setProperty('inset-block-start', `${i * ROW}px`);
      return row;
    }));
    if (had) inner.querySelector(`[data-i="${focus}"]`)?.focus({ preventScroll: true });
  }
  const schedule = () => { frame ||= requestAnimationFrame(draw); };
  function move(i) {
    focus = Math.max(0, Math.min(items.length - 1, i));
    const top = focus * ROW;
    if (top < el.scrollTop) el.scrollTop = top;
    else if (top + ROW > el.scrollTop + el.clientHeight) el.scrollTop = top + ROW - el.clientHeight;
    draw();
    inner.querySelector(`[data-i="${focus}"]`)?.focus({ preventScroll: true });
  }
  el.addEventListener('scroll', schedule, { passive: true });
  el.addEventListener('focusin', (e) => { const r = e.target.closest('[data-i]'); if (r) focus = Number(r.dataset.i); });
  el.addEventListener('keydown', (e) => {
    const row = e.target.closest('[data-i]');
    if (!row) return;
    const page = Math.max(1, Math.floor(el.clientHeight / ROW) - 1);
    const keys = { ArrowDown: focus + 1, ArrowUp: focus - 1, PageDown: focus + page, PageUp: focus - page, Home: 0, End: items.length - 1 };
    if (e.key in keys) { e.preventDefault(); move(keys[e.key]); }
    else if (e.target !== row) return; // let buttons and boxes handle their own keys
    else if (e.key === 'Enter') { e.preventDefault(); onOpen(items[focus]); }
    else if (e.key === ' ') { e.preventDefault(); onToggle(items[focus]); draw(); }
  });
  new ResizeObserver(schedule).observe(el);
  return {
    el,
    set(next) {
      items = next; focus = 0; el.scrollTop = 0;
      el.setAttribute('aria-rowcount', next.length);
      el.style.setProperty('--rows', Math.max(1, Math.min(next.length, 12)));
      inner.style.setProperty('block-size', `${next.length * ROW}px`);
      draw();
    },
    draw,
    focusFirst() { move(0); },
  };
}

export function filesView(root, app, [sub] = []) {
  const readOnly = app.status?.restore_only; // this computer cannot change the backup
  let snapshots = [], snap = null, path = '/', query = '';
  const selected = new Map();
  let listAbort = new AbortController();
  replace(root, h('h1', 'Files and restore'), loading('Reading the list of backups…'));

  const timeline = h('div', { class: 'timeline' });
  const days = h('div', { class: 'days' });
  const picker = h('select', { id: newId(), onchange: (e) => choose(snapshots.find((s) => s.id === e.target.value)) });
  const summary = h('div', { class: 'snap-summary' });
  const deleted = h('div', { class: 'deleted' }), deletedNarrow = h('div', { class: 'deleted narrow' });
  const crumbs = h('nav', { class: 'crumbs', 'aria-label': 'Folder' });
  const search = h('input', { type: 'search', placeholder: 'Search by name, or *.pdf', autocomplete: 'off', 'aria-label': 'Search this backup' });
  const selbar = h('div', { class: 'selbar' });
  const state = h('div', { 'aria-live': 'polite' });
  const list = virtualList({
    label: 'Files in this backup',
    onOpen: open, onToggle: toggle,
    renderRow(e) {
      const isDir = e.type === 'dir';
      const box = h('input', { type: 'checkbox', checked: selected.has(e.path), 'aria-label': `Select ${e.name}`, onchange: () => toggle(e) });
      return h('div', { class: `vrow ${isDir ? 'dir' : ''} ${selected.has(e.path) ? 'picked' : ''}`, 'aria-selected': selected.has(e.path) ? 'true' : 'false' },
        h('span', { role: 'gridcell', class: 'c-box' }, box),
        h('span', { role: 'gridcell', class: 'c-name' },
          h('button', { type: 'button', class: 'name', tabindex: '-1', onclick: () => open(e), title: fmt.osPath(e.path) }, e.name),
          query && h('span', { class: 'sub' }, fmt.osPath(e.path.slice(0, e.path.lastIndexOf('/')) || '/'))),
        h('span', { role: 'gridcell', class: 'c-flag' }, e.stale ? h('span', { class: 'tag partial', title: 'Could not be read; kept from an earlier backup' }, 'older copy') : e.type === 'symlink' ? h('span', { class: 'tag' }, 'link') : ''),
        h('span', { role: 'gridcell', class: 'c-size num' }, isDir ? '' : fmt.bytes(e.size)),
        h('span', { role: 'gridcell', class: 'c-date num' }, fmt.hasTime(e.mod_time) ? new Date(e.mod_time).toLocaleDateString(undefined, { dateStyle: 'medium' }) : ''));
    },
  });
  let entries = [];

  function toggle(e) {
    if (selected.has(e.path)) selected.delete(e.path); else selected.set(e.path, e);
    drawSelection();
    list.draw();
  }
  function open(e) {
    if (e.type === 'dir') { path = e.path; query = ''; search.value = ''; browse(); }
    else versions(e);
  }

  function drawSelection() {
    const n = selected.size;
    const size = [...selected.values()].reduce((a, e) => a + (e.type === 'dir' ? 0 : e.size), 0);
    const hasDir = [...selected.values()].some((e) => e.type === 'dir');
    const allHere = entries.length > 0 && entries.every((e) => selected.has(e.path));
    replace(selbar,
      h('label', { class: 'choice' }, h('input', { type: 'checkbox', checked: allHere, indeterminate: !allHere && entries.some((e) => selected.has(e.path)), onchange: () => {
        for (const e of entries) if (allHere) selected.delete(e.path); else selected.set(e.path, e);
        drawSelection(); list.draw();
      } }), h('span', n ? `${fmt.num(n)} selected${size && !hasDir ? `, ${fmt.bytes(size)}` : ''}` : `${fmt.plural(entries.length, 'item')}`)),
      h('span', { class: 'spacer' }),
      n > 0 && button('Clear', () => { selected.clear(); drawSelection(); list.draw(); }, 'link'),
      button('Download as zip', () => {
        const params = new URLSearchParams();
        for (const p of selected.keys()) params.append('path', p);
        const url = snapURL(snap.id, 'zip', params);
        if (url.length > 7000) return toast('Too many items for one download. Select whole folders, or use Restore.', 'bad');
        fetchFile(url);
      }, 'small quiet', { disabled: n === 0 }),
      button('Restore…', () => restoreDialog(snap, [...selected.keys()]), 'small', { disabled: n === 0 }),
      n === 0 && button('Restore all…', () => restoreDialog(snap, []), 'small quiet'),
      n === 0 && entries.length > 0 && h('span', { class: 'muted small-text' }, 'Tick files or folders to download or restore just those.'));
  }

  function drawCrumbs() {
    const parts = path.split('/').filter(Boolean);
    const items = [['All drives', '/'], ...parts.map((p, i) => [i === 0 && /^[A-Za-z]$/.test(p) ? `${p}:` : p, '/' + parts.slice(0, i + 1).join('/')])];
    replace(crumbs, query
      ? [h('span', `Results for “${query}”`), button('Back to folders', () => { query = ''; search.value = ''; browse(); }, 'link')]
      : h('ol', items.map(([label, p], i) => h('li', i === items.length - 1
        ? h('span', { 'aria-current': 'location' }, label)
        : button(label, () => { path = p; browse(); }, 'link')))));
  }

  async function browse(opening = false) {
    listAbort.abort();
    listAbort = new AbortController();
    const signal = listAbort.signal;
    drawCrumbs();
    replace(state, loading(query ? 'Searching…' : 'Opening folder…'));
    list.el.hidden = true;
    try {
      const ls = (p) => get(snapURL(snap.id, 'ls', q({ path: p })), { signal });
      let rows;
      if (query) rows = await get(snapURL(snap.id, 'search', q({ q: query })), { signal });
      else if (opening && path === '/') { ({ path, rows } = await descend(ls)); drawCrumbs(); }
      else rows = await ls(path);
      entries = rows || [];
      // The best matches of a search come first already.
      if (!query) entries.sort((a, b) => (b.type === 'dir') - (a.type === 'dir') || a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: 'base' }));
      replace(state,
        !entries.length && empty(query ? 'Nothing matches' : 'This folder is empty', query ? 'Try part of the name. A file that was not there yet may be in a later backup.' : 'It was empty at the time of this backup.'),
        query && entries.length >= 1000 && h('p', { class: 'muted' }, 'Showing the first 1,000 matches. Narrow the search to see others.'));
      list.el.hidden = !entries.length;
      list.set(entries);
      drawSelection();
    } catch (e) {
      if (e.name !== 'AbortError') replace(state, failure(e, () => browse()));
    }
  }

  let timer;
  search.addEventListener('input', () => {
    clearTimeout(timer);
    timer = setTimeout(() => { query = search.value.trim(); browse(); }, 120);
  });

  function choose(next) {
    if (!next) return;
    snap = next;
    selected.clear();
    picker.value = snap.id;
    for (const b of root.querySelectorAll('[data-snap]')) b.setAttribute('aria-pressed', b.dataset.snap === snap.id ? 'true' : 'false');
    for (const b of timeline.querySelectorAll('[data-day]')) b.setAttribute('aria-pressed', b.dataset.day === fmt.dayKey(snap.time) ? 'true' : 'false');
    const st = snap.stats;
    const older = snapshots[snapshots.indexOf(snap) + 1];
    replace(summary,
      h('p', h('strong', `${fmt.day(snap.time)}, ${fmt.time(snap.time)}`), ` · ${snap.host} · ${fmt.plural(st.files, 'file')}, ${fmt.bytes(st.bytes)}`,
        st.errors > 0 && h('span', { class: 'tag partial' }, `${fmt.num(st.errors)} not readable`),
        snap.pinned && h('span', { class: 'tag done' }, 'kept for good')),
      h('p', { class: 'snap-actions' },
        older && button('What changed', () => changes(snap, older), 'link'),
        !readOnly && action(snap.pinned ? 'Stop keeping it for good' : 'Keep it for good', async () => {
          const on = !snap.pinned;
          await post(`/api/snapshots/${encodeURIComponent(snap.id)}/pin`, { on });
          snap.pinned = on;
          toast(on ? 'This point stays until you delete it.' : 'Your history setting decides about it again.');
          choose(snap);
        }, 'link'),
        !readOnly && button('Delete this backup point', async () => {
          if (!(await confirmDialog('Delete this backup point?', `The point from ${fmt.dateTime(snap.time)} will be removed. Files that exist in other points stay. Until the grace period has passed you can bring it back.`, 'Delete it', 'danger'))) return;
          try { await del(`/api/snapshots/${encodeURIComponent(snap.id)}`); toast('Deleted. You can still bring it back, see below the list of backups.'); load(); } catch (e) { toast(e.message, 'bad'); }
        }, 'link')));
    browse(true);
  }

  function drawTimeline() {
    const byDay = new Map();
    for (const s of snapshots) {
      const k = fmt.dayKey(s.time);
      if (!byDay.has(k)) byDay.set(k, []);
      byDay.get(k).push(s);
    }
    // One column per calendar day, newest on the right, at most the last 60.
    const newest = new Date(snapshots[0].time);
    newest.setHours(12, 0, 0, 0);
    const span = Math.min(60, Math.round((newest - new Date(snapshots.at(-1).time)) / 864e5) + 1);
    const cols = [];
    for (let i = span - 1; i >= 0; i--) {
      const d = new Date(newest); d.setDate(d.getDate() - i);
      const k = fmt.dayKey(d), group = byDay.get(k);
      if (!group) { cols.push(h('span', { class: 'gap', 'aria-hidden': 'true' })); continue; }
      const b = button('', () => choose(group[0]), 'day', { 'data-day': k, 'aria-label': `${fmt.day(d)}: ${fmt.plural(group.length, 'backup')}`, title: fmt.day(d) });
      b.style.setProperty('--level', Math.min(1, 0.3 + group.length / 8));
      cols.push(b);
    }
    const first = new Date(newest); first.setDate(first.getDate() - span + 1);
    replace(timeline, h('div', { class: 'bars' }, cols),
      h('div', { class: 'timeline-ends' }, h('span', fmt.day(first)), h('span', fmt.day(newest))));
    replace(days, [...byDay.values()].map((group) => h('div', { class: 'day-group' },
      h('h3', fmt.day(group[0].time)),
      h('ul', group.map((s) => h('li', button(fmt.time(s.time), () => choose(s), 'time', { 'data-snap': s.id, 'aria-label': `Backup of ${fmt.dateTime(s.time)}` })))))));
    replace(picker, [...byDay.values()].map((group) => h('optgroup', { label: fmt.day(group[0].time) },
      group.map((s) => h('option', { value: s.id }, `${fmt.day(s.time)}, ${fmt.time(s.time)}`)))));
  }

  async function load() {
    try {
      snapshots = await get('/api/snapshots');
    } catch (e) {
      replace(root, h('h1', 'Files and restore'), failure(e, load));
      return;
    }
    if (!snapshots?.length) {
      replace(root, h('h1', 'Files and restore'), empty('No backups yet', 'Once the first backup finishes, its files appear here.', button('Go to overview', () => { location.hash = '#/'; })));
      return;
    }
    replace(root,
      h('h1', 'Files and restore'),
      timeline,
      h('div', { class: 'browser' },
        h('aside', { class: 'browser-side', 'aria-label': 'Backup points' }, days, deleted),
        h('div', { class: 'browser-main' },
          h('div', { class: 'snap-picker' }, h('label', { for: picker.id }, 'Point in time'), picker),
          summary,
          deletedNarrow,
          h('div', { class: 'toolbar' }, crumbs, search),
          selbar, list.el, state)));
    drawTimeline();
    choose(snapshots[0]);
    loadDeleted();
    if (sub === 'changes' && snapshots.length > 1) {
      sub = '';
      // Later backups may have followed the suspicious one.
      const byID = (id) => snapshots.find((s) => s.id === id);
      const { snapshot, before } = app.status.alarm || {};
      changes(byID(snapshot) || snapshots[0], byID(before) || snapshots[1]);
    }
  }

  // Deleted points are offered only while they can still come back.
  async function loadDeleted() {
    if (readOnly) return;
    const gone = await get('/api/snapshots/removed').catch(() => []);
    for (const box of [deleted, deletedNarrow]) {
      replace(box, gone?.length > 0 && button(`${fmt.plural(gone.length, 'deleted point')}…`, () => deletedDialog(gone), 'link'));
    }
  }

  function deletedDialog(gone) {
    modal('Deleted backup points', (close) => {
      const bring = (ids, label, cls) => action(label, async () => {
        await post('/api/snapshots/restore', { ids });
        close();
        toast(ids.length === 1 ? 'It is back, and is kept for good.' : 'They are back, and are kept for good.');
        load();
      }, cls);
      return [
        h('p', 'These were deleted, by hand or because of your history setting. Their files are still stored for now.'),
        h('ul', { class: 'versions scroll-y' }, gone.map((d) => h('li',
          h('div', h('strong', fmt.dateTime(d.snapshot.time)), ` · ${d.snapshot.host} · ${fmt.plural(d.snapshot.stats.files, 'file')}, ${fmt.bytes(d.snapshot.stats.bytes)}`,
            h('span', { class: 'sub' }, `${d.replaced ? 'Replaced by one without excluded files' : 'Deleted'} ${fmt.ago(d.removed_at)}. Can come back until ${fmt.dateTime(d.until)}.`)),
          h('div', { class: 'actions' }, bring([d.snapshot.id], 'Bring it back', 'small quiet'))))),
        h('div', { class: 'actions' }, gone.length > 1 && bring(gone.map((d) => d.snapshot.id), 'Bring all back', 'quiet'), button('Close', close, 'quiet')),
      ];
    }, { wide: true });
  }

  function changes(now, before) {
    modal('What changed', (close, signal) => {
      const box = h('div');
      const words = { added: 'Added', removed: 'Removed', modified: 'Changed', metadata: 'Details only' };
      fill(box, () => get(snapURL(now.id, 'diff', q({ with: before.id })), { signal }), (rows) => {
        if (!rows?.length) return empty('Nothing changed', 'Both backups hold the same files.');
        const shown = rows.slice(0, 500);
        return h('div',
          h('ul', { class: 'errors scroll-y' }, shown.map((d) => h('li',
            h('span', { class: `tag ${d.change === 'removed' ? 'failed' : d.change === 'added' ? 'done' : ''}` }, words[d.change] || d.change), ' ',
            h('span', { class: 'path' }, fmt.osPath(d.path)), d.type !== 'dir' && h('span', { class: 'sub' }, fmt.bytes(d.size))))),
          rows.length > shown.length && h('p', { class: 'muted' }, `The first ${fmt.num(shown.length)} of ${fmt.num(rows.length)} changes.`));
      });
      return [h('p', `Between ${fmt.dateTime(before.time)} and ${fmt.dateTime(now.time)}.`), box];
    }, { wide: true });
  }

  function versions(e) {
    modal('Versions of this file', (close) => {
      const box = h('div');
      fill(box, () => get(`/api/versions?${q({ path: e.path })}`), (vs) => h('ul', { class: 'versions' }, vs.map((v) => h('li',
        h('div', h('strong', fmt.dateTime(v.entry.mod_time)), ` · ${fmt.bytes(v.entry.size)}`,
          h('span', { class: 'sub' }, `In backups from ${fmt.dateTime(v.time)} to ${fmt.dateTime(v.last_seen)}`)),
        h('div', { class: 'actions' },
          button('Download', () => fetchFile(snapURL(v.snapshot_id, 'file', q({ path: v.entry.path }))), 'small quiet'),
          button('Restore…', () => { close(); restoreDialog({ id: v.snapshot_id, time: v.time }, [v.entry.path]); }, 'small quiet'))))));
      return [h('p', { class: 'path' }, fmt.osPath(e.path)), box];
    }, { wide: true });
  }

  load();
  return () => { listAbort.abort(); clearTimeout(timer); };
}

export async function restoreDialog(snap, paths) {
  let home = '', copies = [], from = '';
  await Promise.all([
    get('/api/suggest').then((s) => { home = s.home || ''; }).catch(() => { /* the field stays editable */ }),
    get('/api/status').then((s) => { copies = s.copies || []; }).catch(() => { /* the main backup is read */ }),
  ]);
  const sep = home.includes('\\') ? '\\' : '/';
  let where = 'folder';
  let target = home ? `${home}${sep}Restored ${fmt.dayKey(snap.time)}` : '';
  let overwrite = 'never';

  modal('Restore', (close, signal) => {
    const detail = h('div'), out = h('div', { 'aria-live': 'polite' });
    const draw = () => {
      replace(out);
      replace(detail, where === 'folder'
        ? folderInput('Restore into', target, (v) => { target = v; replace(out); }, 'A new folder is safest: nothing you have now is touched. It is created if it does not exist.')
        : h('div',
          notice('warn', 'Files go back to where they came from. Decide what happens to a file that is already there.'),
          radios('If a file exists', [
            ['never', 'Keep the one on this computer', 'Only missing files are brought back.'],
            ['changed', 'Replace it if it differs', 'Edits made since this backup are lost for those files.'],
            ['always', 'Replace everything', 'Every selected file is overwritten with the backed-up copy.'],
          ], overwrite, (v) => { overwrite = v; replace(out); })));
    };
    const body = (dry) => ({ snapshot_id: snap.id, paths, target: where === 'folder' ? target.trim() : '', overwrite: where === 'folder' ? 'never' : overwrite, dry_run: dry, ...(from ? { from } : {}) });
    async function run(dry) {
      if (where === 'folder' && !target.trim()) return toast('Choose a folder to restore into.', 'bad');
      if (!dry && where === 'original' && overwrite !== 'never'
        && !(await confirmDialog('Overwrite files on this computer?', overwrite === 'always' ? 'Every selected file that exists now will be replaced by the older copy.' : 'Files changed since this backup will be replaced by the older copy.', 'Overwrite', 'danger'))) return;
      const job = await post('/api/restore', body(dry));
      const prog = jobProgress(job, { cancel: true });
      replace(out, prog);
      const end = await follow(job, (j) => prog.update(j), signal);
      const r = end.result;
      if (end.state === 'failed' || !r) { replace(out, notice(end.state === 'done' ? 'ok' : 'bad', end.error || end.summary || 'Stopped.')); return; }
      replace(out, notice(end.state === 'done' ? 'ok' : 'warn',
        h('h3', dry ? 'Preview: nothing has been written' : end.summary || 'Restore finished'),
        manifest([[dry ? 'Would restore' : 'Restored', `${fmt.plural(r.files, 'file')}, ${fmt.bytes(r.bytes)}`],
          ['Already there, left alone', fmt.num(r.skipped)],
          where === 'folder' && ['Into', target]]),
        r.stale > 0 && h('details', h('summary', `${fmt.plural(r.stale, 'file')} from an earlier backup, because they could not be read when this one was made`),
          h('ul', { class: 'errors scroll-y' }, (r.stale_files || []).slice(0, 200).map((p) => h('li', { class: 'path' }, fmt.osPath(p))))),
        r.errors?.length > 0 && h('ul', { class: 'errors' }, r.errors.slice(0, 50).map((e) => h('li', `${fmt.osPath(e.path)}: ${e.error}`)))));
    }
    draw();
    return [
      h('p', paths.length ? `${fmt.plural(paths.length, 'selected item')} from ${fmt.dateTime(snap.time)}.` : `Everything from ${fmt.dateTime(snap.time)}.`),
      copies.length > 0 && field('Read from', h('select', { onchange: (e) => { from = e.target.value; replace(out); } },
        h('option', { value: '' }, 'The main backup'), copies.map((c) => h('option', { value: c.name }, `Copy ${c.name}${c.away ? ' (not connected)' : ''}`)))),
      radios('Where to', [['folder', 'A new folder'], ['original', 'The original locations']], where, (v) => { where = v; draw(); }),
      detail,
      h('div', { class: 'actions' }, action('Restore', () => run(false)), action('Preview first', () => run(true), 'quiet'), button('Close', close, 'quiet')),
      out,
    ];
  }, { wide: true });
}
