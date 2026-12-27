// What fills the history, and taking things out of old backups.
import { h, replace } from './dom.js';
import { get, post } from './api.js';
import * as fmt from './format.js';
import { button, action, confirmDialog, toast, failure, loading } from './ui.js';

const SHORT = 12;

// Shows what it would free, and starts it if the user agrees.
export async function takeOut(patterns, what) {
  const p = await post('/api/history/strip/preview', { excludes: patterns });
  if (!p.snapshots) {
    toast('The old backups hold nothing of it.');
    return false;
  }
  const saves = p.saving_usd >= 0.005 ? `, about ${fmt.money(p.saving_usd)} a month` : '';
  const ok = await confirmDialog(`Change ${fmt.plural(p.snapshots, 'old backup')}?`,
    `This takes ${what || 'everything that you leave out'} out of them and frees ${fmt.bytes(p.bytes)}${saves}. Up to ${fmt.plural(p.files, 'file')} in each of them can then no longer be restored. For ${fmt.plural(p.undo_days, 'day')} you can undo it under Files, “deleted points”.`,
    'Take it out', 'danger');
  if (!ok) return false;
  await post('/api/history/strip', { excludes: patterns });
  toast('Started. It shows under Activity.');
  return true;
}

export function historyView() {
  const box = h('div', { 'aria-live': 'polite' });
  let all = false;
  const row = (it) => h('li',
    h('span', h('span', { class: 'path' }, it.path), h('span', { class: 'sub' },
      [fmt.bytes(it.bytes), it.dir ? `${fmt.plural(it.files, 'file')} in it` : fmt.plural(it.versions, 'old version'), it.gone && 'deleted since'].filter(Boolean).join(' · '))),
    action('Take out…', () => takeOut([it.dir ? it.path + (it.path.includes('\\') ? '\\' : '/') : it.path], it.path), 'quiet small', { 'aria-label': `Take ${it.path} out of the old backups` }));
  function draw(u) {
    if (!u.snapshots) return replace(box, h('p', { class: 'muted' }, 'There is no backup yet.'));
    replace(box,
      h('p', `The newest backup takes ${fmt.bytes(u.bytes)}. Old versions and deleted files take ${fmt.bytes(u.old_bytes)} more.`),
      u.items.length > 0 && h('ul', { class: 'paths' }, u.items.slice(0, all ? undefined : SHORT).map(row)),
      u.items.length > SHORT && button(all ? 'Show fewer' : `Show all ${u.items.length}`, () => { all = !all; draw(u); }, 'quiet small', { 'aria-expanded': String(all) }));
  }
  async function measure() {
    replace(box, loading('Looking through the old backups.'));
    try { draw(await get('/api/history/usage')); } catch (e) { replace(box, failure(e, measure)); }
  }
  replace(box, button('Show what fills the history', measure, 'quiet small'));
  return box;
}
