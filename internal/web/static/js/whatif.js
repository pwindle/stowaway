// Trying out what other amounts of data would cost. It is only a calculator:
// nothing here changes what is backed up, and it says so wherever it is shown.
import { h, replace } from './dom.js';
import { post } from './api.js';
import * as fmt from './format.js';
import { button, failure, loading } from './ui.js';
import { planName } from './storage.js';

// Sizes on a logarithmic slider, 1 GB to 20 TB.
export const fromSlider = (v) => { const x = 10 ** (v / 1000 * Math.log10(20000)); const m = 10 ** Math.max(0, Math.floor(Math.log10(x)) - 1); return Math.round(x / m) * m; };
export const toSlider = (g) => Math.min(1000, Math.round(1000 * Math.log10(Math.max(1, g)) / Math.log10(20000)));

const SIZES = [100, 500, 1000, 2000, 5000, 10000];

// ownGB is the size of the backup, or null while it is not known.
export function whatIf({ ownGB, filter = {}, signal }) {
  const start = ownGB || 100;
  const mine = ownGB ? `your backup, ${fmt.gb(ownGB)}` : 'your backup';
  const cache = new Map();
  const ask = (gb) => {
    if (!cache.has(gb)) {
      const answer = post('/api/recommend', { size_gb: gb, data: 1, parity: 0, filter }, { signal });
      answer.catch(() => cache.delete(gb));
      cache.set(gb, answer);
    }
    return cache.get(gb);
  };
  let size = start, timer, asking = false, loaded = false;
  const figure = h('output', { class: 'big-figure' });
  const answer = h('div', { class: 'whatif-answer', 'aria-live': 'polite' });
  const table = h('div');
  const slider = h('input', { type: 'range', min: 0, max: 1000, value: toSlider(start), 'aria-label': 'Amount to try out', oninput: (e) => {
    size = fromSlider(Number(e.target.value));
    label();
    // Screen readers hear the price when the slider rests, not at every step.
    answer.setAttribute('aria-busy', 'true');
    clearTimeout(timer); timer = setTimeout(() => answer.setAttribute('aria-busy', 'false'), 400);
    update();
  } });
  // Where the own size is, left of the middle of the thumb by the thumb's half.
  const mark = h('span', { class: 'whatif-mark' }, `your backup: ${fmt.gb(start)}`);
  const at = toSlider(start) / 1000;
  mark.style.setProperty('left', `calc(.5rem + (100% - 1rem) * ${at})`);
  mark.style.setProperty('--shift', `${-at * 100}%`); // so that it stays inside the box
  const back = button(ownGB ? 'Back to my size' : 'Start again', () => { size = start; slider.value = toSlider(start); label(); update(); }, 'quiet small');
  function label() {
    figure.textContent = fmt.gb(size);
    slider.setAttribute('aria-valuetext', fmt.gb(size));
    back.disabled = size === start;
  }
  // One question at a time, each about where the slider is by then, so that the
  // price keeps up with the hand and no answer comes late.
  async function update() {
    if (asking) return;
    asking = true;
    let shown;
    do { shown = size; await show(shown); } while (shown !== size && !signal?.aborted);
    asking = false;
  }
  async function show(gb) {
    try {
      const r = await ask(gb), best = r.best?.[0];
      const now = ownGB ? await ask(ownGB).catch(() => null) : null;
      const diff = now && gb !== ownGB && best ? r.monthly_usd - now.monthly_usd : 0;
      replace(answer, best
        ? [h('p', 'it would cost ', h('strong', `${fmt.money(r.monthly_usd)} a month`), ' with ', h('strong', planName(best)), ', the cheapest at that size.'),
          Math.abs(diff) >= 0.005 && h('p', { class: 'muted' }, `That is ${fmt.money(Math.abs(diff))} a month ${diff > 0 ? 'more' : 'less'} than ${mine}.`)]
        : h('p', 'No provider fits this size.'));
    } catch (e) { if (gb === size && e.name !== 'AbortError') replace(answer, failure(e, update)); }
  }
  async function drawTable() {
    replace(table, loading('Comparing providers…'));
    try {
      const sizes = [...SIZES.filter((g) => !ownGB || Math.abs(g / ownGB - 1) > 0.05), ...(ownGB ? [ownGB] : [])].sort((a, b) => a - b);
      const rows = await Promise.all(sizes.map(async (g) => [g, await ask(g)]));
      replace(table, h('table', { class: 'data compact' },
        h('caption', 'The cheapest at some sizes'),
        h('thead', h('tr', h('th', { scope: 'col' }, 'Amount'), h('th', { scope: 'col' }, 'Provider'), h('th', { scope: 'col', class: 'num' }, 'Per month'))),
        h('tbody', rows.map(([g, r]) => h('tr', { class: g === ownGB ? 'chosen' : '' },
          h('th', { scope: 'row' }, fmt.gb(g), g === ownGB && h('span', { class: 'sub' }, 'your backup')),
          h('td', r.best?.[0] ? planName(r.best[0]) : 'none fits'),
          h('td', { class: 'num' }, r.best?.[0] ? fmt.money(r.monthly_usd) : '–'))))));
    } catch (e) { if (e.name !== 'AbortError') replace(table, failure(e, drawTable)); }
  }
  label();
  return h('details', { class: 'whatif', ontoggle: (e) => { if (e.target.open && !loaded) { loaded = true; update(); drawTable(); } } },
    h('summary', 'Curious? See what other amounts would cost'),
    h('p', { class: 'whatif-note' }, h('strong', 'Only a calculator.'), ` Moving the slider changes nothing: ${ownGB ? `your backup stays at ${fmt.gb(ownGB)}` : 'your backup stays as it is'}. What is backed up is chosen in step 1.`),
    h('p', 'If you had ', figure),
    answer,
    h('div', { class: 'whatif-track' }, slider, ownGB && mark),
    h('div', { class: 'actions' }, back), table);
}
