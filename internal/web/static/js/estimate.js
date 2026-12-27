// How much old versions would take, worked out from the records of a backup app
// that is already on this computer.
import { h, replace } from './dom.js';
import { get, post } from './api.js';
import * as fmt from './format.js';
import { button, action, failure } from './ui.js';
import { folderPattern } from './selection.js';

const SHOWN = 5;
// What the app has: logs, or the versions themselves.
const records = (app) => (app.id === 'file-history' ? 'versions' : 'logs');
const span = (since) => {
  const days = (Date.now() - Date.parse(since)) / 864e5;
  return days < 60 ? fmt.plural(Math.max(1, Math.round(days)), 'day') : days < 730 ? fmt.plural(Math.round(days / 30.4), 'month') : fmt.plural(Math.round(days / 365), 'year');
};

// The result outlives the page, like the selection it was made for: result()
// and setResult() keep it.
export function oldVersions({ apps, choices, chosen, perByte, selection, signal, result, setResult, leaveOut }) {
  const el = h('div', { class: 'suggestion old-versions' });
  const live = h('div', { 'aria-live': 'polite' });
  const able = apps.filter((a) => a.logs);
  let app = able.find((a) => a.id === result()?.app) || able[0];
  const from = () => `${app.name} ${records(app)}`;
  let busy = false, error = null;
  const now = () => { const { sources, excludes } = selection(); return JSON.stringify([sources, excludes]); };

  async function run(chosenApp) {
    app = chosenApp;
    const { sources, excludes } = selection(), key = now();
    const bar = h('div', { class: 'bar unknown', role: 'progressbar', 'aria-label': `Reading the ${from()}`, 'aria-valuemin': 0, 'aria-valuemax': 100 }, h('div'));
    const text = h('p', { class: 'progress-nums' }, `Opening the ${from()}…`);
    busy = true;
    error = null;
    replace(live, bar, text);
    const watch = setInterval(async () => {
      const p = await get(`/api/backup-apps/${app.id}/progress`, { signal: signal() }).catch(() => null);
      if (!busy || !p?.done) return;
      if (!p.total) { text.textContent = `Looking through the ${from()}: ${fmt.bytes(p.done)} so far`; return; }
      const pct = Math.round((100 * p.done) / p.total);
      bar.classList.remove('unknown');
      bar.setAttribute('aria-valuenow', pct);
      bar.firstChild.style.setProperty('inline-size', `${pct}%`);
      text.textContent = `Reading the ${from()}: ${fmt.bytes(p.done)} of ${fmt.bytes(p.total)}`;
    }, 400);
    try {
      setResult({ ...(await post(`/api/backup-apps/${app.id}/history`, { sources, excludes }, { signal: signal() })), key, app: app.id });
    } catch (e) {
      if (e.name !== 'AbortError') error = e;
    }
    clearInterval(watch);
    busy = false;
    draw();
  }

  function table(r) {
    const usd = perByte();
    return h('table', { class: 'data compact' },
      h('caption', 'Old versions on top of your files'),
      h('thead', h('tr', h('th', { scope: 'col' }, 'History'), h('th', { scope: 'col', class: 'num' }, 'Up to'), usd > 0 && h('th', { scope: 'col', class: 'num' }, 'A month'))),
      h('tbody', choices.map((c, i) => h('tr', { class: c.id === chosen() ? 'chosen' : '' },
        h('th', { scope: 'row' }, c.name, c.id === chosen() && h('span', { class: 'sub' }, 'your choice')),
        h('td', { class: 'num' }, r.old_versions[i] > 0 ? fmt.bytes(r.old_versions[i]) : 'nothing'),
        usd > 0 && h('td', { class: 'num' }, fmt.money(r.old_versions[i] * usd))))));
  }

  function results(r) {
    const left = selection().excludes;
    const folders = (r.folders || []).filter((f) => /[\\/]./.test(f.path) && !left.includes(folderPattern(f.path))).slice(0, SHOWN);
    return [
      h('p', h('strong', `Result, from ${span(r.since)} of ${from()}.`), r.month_bytes > 0 && ` In the last 30 days, ${fmt.bytes(r.month_bytes)} of new and changed files were backed up.`),
      r.key !== now() && h('p', { class: 'lead-warn' }, 'You have changed what to back up since. Estimate again for the right figures.'),
      table(r),
      h('p', { class: 'help' }, 'These figures replace the guesses in the list above, and the prices on the next page count them. The real amount is usually lower, because Stowaway stores only the changed parts of a file.'),
      folders.length > 0 && [h('h3', 'Where most old versions come from'), h('ul', { class: 'paths' }, folders.map((f) => h('li',
        h('span', h('span', { class: 'path' }, f.path), h('span', { class: 'sub' }, `up to ${fmt.bytes(f.bytes)} of old versions`)),
        button('Leave out', () => { leaveOut(f.path); draw(); }, 'quiet small', { 'aria-label': `Leave out ${f.path}` }))))],
    ];
  }

  function draw() {
    if (busy) return;
    const r = result();
    replace(live, error && failure(error), r && results(r));
    starts.forEach((b, i) => {
      b.textContent = r && able.length === 1 ? 'Estimate again' : `Estimate from my ${able[i].name} ${records(able[i])}`;
    });
  }

  const starts = able.map((a) => action('', () => run(a), 'quiet small'));
  const hints = apps.filter((a) => a.hint).map((a) => h('p', { class: 'help' }, h('strong', `${a.name}: `), a.hint));
  const names = able.map((a) => a.name).join(' and ');
  replace(el,
    h('p', h('strong', 'How much will old versions take?')),
    app ? [
      h('p', { class: 'help' }, `That depends on how often your files change. Stowaway looked for backup apps that you use now and found ${names}. What such an app has recorded about every file shows how much each choice above would really add for you. Reading years of it can take a few minutes. It is only read, and nothing leaves this computer.`),
      hints, h('div', { class: 'actions' }, starts), live,
    ] : hints.length ? hints : h('p', { class: 'help' }, 'The figures above are typical ones. Stowaway looks for the backup app that you use now, to work them out from its logs, but found none that it can read. It can read Backblaze, Duplicati, and the File History of Windows.'));
  if (app) draw();
  return { el, draw: () => { if (app) draw(); } };
}
