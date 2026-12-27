// What to back up: how much it is, what kinds of files could be left out, and
// which folders take the space. Used by setup and by settings.
import { h, replace } from './dom.js';
import { post } from './api.js';
import * as fmt from './format.js';
import { button, splitButton, check, field, loading, failure } from './ui.js';

const GROUP = 'group:';
const SHORT = 12;
const lines = (text) => text.split('\n').map((x) => x.trim()).filter(Boolean);

// The text field holds ordinary patterns; groups belong to the checkboxes, and
// single things that belong to a group (group:games:C:\\Old\\) have their own list.
export const plainExcludes = (list) => list.filter((p) => !p.startsWith(GROUP));
export const withPlain = (list, text) => [...new Set([...lines(text), ...list.filter((p) => p.startsWith(GROUP))])];
export const withGroup = (list, id, out) => (out ? [...new Set([...list, GROUP + id])] : list.filter((p) => p !== GROUP + id));
export const singles = (list) => list.filter((p) => /^group:[^:]+:/.test(p));
export const singlePath = (p) => p.replace(/^group:[^:]+:/, '').replace(/(?<=.)[\\/]$/, '');
export const folderPattern = (path) => (/[\\/]$/.test(path) ? path : path + (path.includes('\\') ? '\\' : '/'));

// What can be said at once, before the folders are measured again.
export function toggledGroup(usage, id, out) {
  const group = usage.groups.find((g) => g.id === id);
  if (!group || !!group.left_out === out) return usage;
  const sign = out ? -1 : 1;
  return {
    ...usage, groups: usage.groups.map((g) => (g === group ? { ...g, left_out: out } : g)),
    bytes: Math.max(0, usage.bytes + sign * group.bytes), files: Math.max(0, usage.files + sign * group.files),
  };
}
export function withoutFolder(usage, path) {
  const under = folderPattern(path);
  const gone = usage.folders.filter((f) => folderPattern(f.path).startsWith(under));
  const sum = (key) => gone.reduce((a, f) => a + f[key], 0);
  return {
    ...usage, folders: usage.folders.filter((f) => !gone.includes(f)),
    bytes: Math.max(0, usage.bytes - sum('bytes')), files: Math.max(0, usage.files - sum('files')),
  };
}

export function withoutSuggestion(usage, s) {
  return {
    ...usage, suggestions: usage.suggestions.filter((x) => x !== s),
    bytes: Math.max(0, usage.bytes - s.bytes), files: Math.max(0, usage.files - s.files),
  };
}

const REASONS = { database: 'a database', disk: 'a virtual disk in use', changed: 'changed after the installation', work: 'looks like your own work' };

// The measured size of a selection. It outlives the page that shows it, and
// measures again only when the selection has changed.
export function measurement(selection, delay = 350) {
  const listeners = new Set();
  let abort = null, timer, key = '', sourcesKey = '', round = 0;
  const tell = () => { for (const fn of listeners) fn(); };
  const m = {
    usage: null, busy: false, error: null, fast: undefined, // true or false: a new scan
    on(fn) { listeners.add(fn); return () => listeners.delete(fn); },
    any: () => selection().sources.length > 0,
    adjust(change) { if (m.usage) m.usage = change(m.usage); },
    // Fast reads the file tables of the drives, for which Windows asks the user.
    scan(fast) { m.fast = fast; key = ''; m.update(); },
    update() {
      const { sources, excludes } = selection();
      const next = JSON.stringify([sources, excludes]);
      if (next === key && (m.usage || m.busy)) return tell();
      key = next;
      if (JSON.stringify(sources) !== sourcesKey) m.usage = null;
      sourcesKey = JSON.stringify(sources);
      m.stop(true);
      m.error = null;
      m.busy = sources.length > 0;
      const fast = m.busy ? m.fast : undefined;
      m.asking = fast === true;
      m.fast = undefined; // asked for once
      tell();
      if (!m.busy) return;
      const own = ++round;
      timer = setTimeout(async () => {
        abort = new AbortController();
        const began = Date.now();
        try {
          const usage = await post('/api/usage', { sources, excludes, ...(fast !== undefined && { fast }) }, { signal: abort.signal });
          if (own !== round) return;
          m.usage = usage;
          m.took = fast === undefined ? '' : fmt.duration((Date.now() - began) / 1000); // only of a scan that was asked for
        } catch (e) {
          if (own !== round) return;
          m.error = e;
          key = '';
        }
        m.busy = false;
        tell();
      }, delay);
    },
    stop(restart) {
      round++;
      abort?.abort();
      clearTimeout(timer);
      if (!restart) { key = ''; m.busy = false; }
    },
  };
  return m;
}

const SCANS = [
  ['fast', 'Fast scan (recommended)', 'Fast scan: about 10 seconds for a large drive. Windows may ask for your permission first. Stowaway only reads names, sizes, and dates, and changes nothing.'],
  ['normal', 'Normal scan', 'Normal scan: looks through the folders one by one. It needs no permission, but takes longer, up to a few minutes on a slow drive.'],
];

// Redrawing must not throw the keyboard user back to the top of the page.
function redraw(box, ...content) {
  const at = document.activeElement;
  const key = at && box.contains?.(at) ? at.getAttribute('data-key') : null;
  replace(box, ...content);
  if (key) [...box.querySelectorAll('[data-key]')].find((e) => e.getAttribute('data-key') === key)?.focus();
}

// excludes() and setExcludes() are the whole list, groups included. With
// onDemand nothing is measured until the user asks for it. With canFast that is
// so too: the fast scan is offered first, but it makes Windows ask for permission,
// and that question must follow a click and never come by itself.
export function spaceView(measure, { excludes, setExcludes, groups = [], note, onDemand = false, canFast = false }) {
  const figure = h('div', { class: 'estimate', 'aria-live': 'polite' });
  const kinds = h('div'), found = h('div'), restless = h('div'), folders = h('div');
  let all = false, how = 'fast';
  const opened = new Set(); // warnings, so that they survive a redraw
  const patterns = h('textarea', { rows: 4, spellcheck: 'false', onchange: (e) => { setExcludes(withPlain(excludes(), e.target.value)); changed(); } });

  const wanted = () => !(onDemand || canFast) || measure.usage || measure.busy || measure.error;
  function changed() { if (wanted()) measure.update(); else draw(); }

  const scanButton = (label, cls = '') => h('div', { class: 'scan-way' },
    splitButton(label, SCANS, how, { cls: `small ${cls}`, key: 'scan', onRun: () => measure.scan(how === 'fast'), onPick: (id) => { how = id; drawFigure(); } }),
    h('p', { class: 'help', 'aria-live': 'polite' }, SCANS.find(([id]) => id === how)[2]));

  function drawFigure() {
    const u = measure.usage;
    if (measure.error) return redraw(figure, failure(measure.error, () => measure.update()));
    if (!u) {
      if (measure.busy) return redraw(figure, loading(measure.asking ? 'Scanning. If Windows asks for your permission, choose Yes. Nothing happening? Look for a blinking shield in the taskbar.' : 'Measuring. Large folders can take a few minutes; you can continue meanwhile.'), !measure.asking && canFast && h('p', button('Switch to the fast scan', () => { how = 'fast'; measure.scan(true); }, 'quiet small')));
      if (canFast && measure.any()) return redraw(figure, h('p', 'Finds what takes the space, and what you could leave out.'), scanButton('Scan my files'));
      return redraw(figure, onDemand ? button('Measure what takes the space', () => measure.update(), 'quiet small') : h('p', { class: 'muted' }, 'Choose at least one folder.'));
    }
    redraw(figure,
      h('p', { class: 'big-figure' }, fmt.bytes(u.bytes)),
      h('p', `${fmt.plural(u.files, 'file')} to protect.`, u.monthly_usd > 0 && ` About ${fmt.money(u.monthly_usd)} a month, without history.`),
      u.errors > 0 && h('p', { class: 'muted' }, `${fmt.plural(u.errors, 'item')} could not be read.`),
      (measure.took || u.fast_error) && h('p', { class: 'muted' }, u.fast_error ? `The fast scan did not work, so this is from the normal scan${measure.took && ` (${measure.took})`}. Reason: ${u.fast_error}.` : `${u.fast ? 'Fast' : 'Normal'} scan, ${measure.took}.`),
      measure.busy && h('p', { class: 'muted' }, 'Checking the figures again…'),
      canFast && !measure.busy && scanButton('Scan again', 'quiet'));
  }

  const saving = (key) => {
    const usd = measure.usage?.saving_usd?.[key];
    return usd >= 0.005 ? `, ${fmt.money(usd)} a month` : '';
  };
  // What would be lost that no store and no tool can bring back.
  function warning(x, out) {
    if (!x.personal) return null;
    const list = x.personal_files || [], key = x.pattern || x.id;
    return h('details', { class: 'look-first', open: opened.has(key), ontoggle: (e) => (e.target.open ? opened.add(key) : opened.delete(key)) },
      h('summary', out ? `Check this: ${fmt.plural(x.personal, 'thing')} in it may be yours` : `Before you choose this: ${fmt.plural(x.personal, 'thing')} in it may be yours`),
      h('ul', { class: 'paths' }, list.map((f) => h('li',
        h('span', h('span', { class: 'path' }, f.path), h('span', { class: 'sub' }, [fmt.bytes(f.bytes), REASONS[f.why] || REASONS.work, `last changed ${fmt.day(f.mod_time)}`].join(' · '))),
        out && button('Back this up', () => {
          setExcludes([...new Set([...excludes(), `!${f.path}`])]);
          changed();
        }, 'quiet small', { 'aria-label': `Back up ${f.path} anyway`, 'data-key': `keep-${f.path}` })))),
      list.some((f) => f.why === 'database') && h('p', 'Export a database with its own tool as well, for example pg_dump or mysqldump. Its files, copied while it runs, may not open again.'),
      x.personal > list.length && h('p', { class: 'muted' }, `and ${fmt.num(x.personal - list.length)} more`));
  }

  function groupBox(g, out) {
    const size = g.bytes === undefined ? '' : `: ${fmt.bytes(g.bytes)}${saving(g.id)}`;
    const el = check(`${g.name}${size}`, out, (on) => {
      setExcludes(withGroup(excludes(), g.id, on));
      measure.adjust((u) => toggledGroup(u, g.id, on));
      changed();
    }, g.help);
    el.childNodes[0].setAttribute('data-key', `group-${g.id}`);
    return h('div', el,
      g.kept > 0 && g.id === 'games' && h('p', { class: 'kept' }, `${fmt.plural(g.kept, 'file')} with saved games and the like stay in the backup.`),
      warning(g, out));
  }
  function drawKinds() {
    const list = excludes();
    const shown = (measure.usage?.groups || groups).map((g) => [g, list.includes(GROUP + g.id)]).filter(([g, out]) => out || g.bytes !== 0);
    redraw(kinds, shown.length > 0 && h('fieldset', h('legend', 'Leave out'), shown.map(([g, out]) => groupBox(g, out))));
  }

  // Things that belong to a group by what is in them, wherever they are.
  function drawFound() {
    const list = measure.usage?.suggestions || [], single = singles(excludes());
    redraw(found,
      list.length > 0 && [
        h('h3', 'Found in unusual places'),
        h('ul', { class: 'paths found' }, list.map((s) => h('li',
          h('span', h('span', { class: 'path' }, s.path),
            h('span', { class: 'sub' }, `${fmt.bytes(s.bytes)}${saving(s.pattern)} · ${s.why}`),
            s.kept > 0 && h('span', { class: 'sub' }, `${fmt.plural(s.kept, 'saved game')} would stay in the backup`),
            warning(s, false)),
          button('Leave out', () => {
            setExcludes([...new Set([...excludes(), s.pattern])]);
            measure.adjust((u) => withoutSuggestion(u, s));
            changed();
          }, 'quiet small', { 'aria-label': `Leave out ${s.path}`, 'data-key': `found-${s.path}` })))),
      ],
      single.length > 0 && [
        h('h3', 'Left out one by one'),
        h('ul', { class: 'paths' }, single.map((p) => h('li', h('span', { class: 'path' }, singlePath(p)),
          button('Back up again', () => { setExcludes(excludes().filter((x) => x !== p)); changed(); }, 'quiet small', { 'aria-label': `Back up ${singlePath(p)} again`, 'data-key': `single-${p}` })))),
      ]);
  }

  // Large files that change all the time fill the history.
  function drawRestless() {
    const list = (measure.usage?.restless || []).filter((f) => !excludes().includes(f.path)).slice(0, SHORT);
    redraw(restless, list.length > 0 && [
      h('h3', 'Large files that keep changing'),
      h('p', { class: 'muted' }, 'With every backup the history can grow by up to their size.'),
      h('ul', { class: 'paths' }, list.map((f) => h('li',
        h('span', h('span', { class: 'path' }, f.path), h('span', { class: 'sub' }, `${fmt.bytes(f.bytes)} · last changed ${fmt.day(f.mod_time)}`)),
        button('Leave out', () => {
          setExcludes([...new Set([...excludes(), f.path])]);
          measure.adjust((u) => ({ ...u, bytes: u.bytes - f.bytes, files: u.files - 1, restless: u.restless.filter((x) => x !== f) }));
          changed();
        }, 'quiet small', { 'aria-label': `Leave out ${f.path}`, 'data-key': `restless-${f.path}` })))),
    ]);
  }

  function folderRow(f) {
    return h('li',
      h('span', h('span', { class: 'path' }, f.path), h('span', { class: 'sub' }, fmt.bytes(f.bytes))),
      button('Leave out', () => {
        setExcludes([...new Set([...excludes(), folderPattern(f.path)])]);
        measure.adjust((u) => withoutFolder(u, f.path));
        changed();
      }, 'quiet small', { 'aria-label': `Leave out ${f.path}`, 'data-key': `folder-${f.path}` }));
  }
  function drawFolders() {
    const list = measure.usage?.folders || [];
    redraw(folders, list.length > 0 && [
      h('h3', 'Largest folders'),
      h('ul', { class: 'paths' }, list.slice(0, all ? list.length : SHORT).map(folderRow)),
      list.length > SHORT && button(all ? 'Show fewer' : `Show all ${list.length}`, () => { all = !all; drawFolders(); }, 'quiet small', { 'aria-expanded': String(all), 'data-key': 'more' }),
    ]);
  }

  function draw() {
    drawFigure();
    drawKinds();
    drawFound();
    drawRestless();
    drawFolders();
    patterns.value = plainExcludes(excludes()).join('\n');
  }
  const off = measure.on(draw);
  const el = h('div', { class: 'space' }, figure, kinds, found, restless, folders,
    h('details', h('summary', 'Advanced: patterns to leave out'),
      field('Exclusion patterns, one per line', patterns, 'For example *.iso or node_modules. With ! in front, a full path is backed up although the folder around it is left out.'), note));
  draw();
  return { el, changed, off };
}
