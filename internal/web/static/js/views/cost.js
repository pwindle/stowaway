// What is paid now, what else there is, and whether moving is worth it.
import { h, s, replace } from '../dom.js';
import { get, post, subscribe } from '../api.js';
import * as fmt from '../format.js';
import { button, action, field, check, notice, manifest, section, fill, modal, jobProgress, loading, failure, toast, confirmDialog } from '../ui.js';
import { rankingTable, flatComparison, planConnect, storageTypes, planName, uniqueName, formsProblem } from '../storage.js';

const STEPS = [25, 50, 100, 200, 350, 500, 750, 1000, 1500, 2000, 3000, 4000, 6000, 8000];
const recommend = (size, data = 1, parity = 0, filter = {}, signal) => post('/api/recommend', { size_gb: size, data, parity, filter }, { signal });

// Sizes on a logarithmic slider, 1 GB to 20 TB.
const fromSlider = (v) => { const x = 10 ** (v / 1000 * Math.log10(20000)); const m = 10 ** Math.max(0, Math.floor(Math.log10(x)) - 1); return Math.round(x / m) * m; };
const toSlider = (g) => Math.round(1000 * Math.log10(Math.max(1, g)) / Math.log10(20000));

function chart(points, refs, userGB) {
  // Drawn at about the size it is shown, so labels stay readable on a phone.
  const narrow = matchMedia('(max-width: 38rem)').matches;
  const W = narrow ? 360 : 720, H = narrow ? 250 : 300, L = 42, R = 12, T = 12, B = 34;
  const maxX = Math.max(points.at(-1).gb, userGB * 1.15);
  const flat = refs.slice(0, 3);
  const maxY = Math.max(...flat.map((r) => r.monthly_usd) , points.at(-1).usd) * 1.1;
  const x = (g) => L + (g / maxX) * (W - L - R);
  const y = (v) => H - B - (v / maxY) * (H - T - B);
  const stepY = [1, 2, 5, 10, 20, 50, 100, 200, 500].find((v) => maxY / v <= 5) || 1000;
  const grid = [];
  for (let v = 0; v <= maxY; v += stepY) grid.push(s('line', { class: 'grid', x1: L, x2: W - R, y1: y(v), y2: y(v) }), s('text', { class: 'tick', x: L - 6, y: y(v) + 4, 'text-anchor': 'end' }, `$${v}`));
  const ticks = narrow ? 2 : 4;
  for (let i = 0; i <= ticks; i++) {
    const g = (maxX * i) / ticks;
    grid.push(s('text', { class: 'tick', x: x(g), y: H - B + 18, 'text-anchor': i === 0 ? 'start' : i === ticks ? 'end' : 'middle' }, g ? fmt.gb(Number(g.toPrecision(2))) : '0'));
  }
  const line = [{ gb: 0, usd: points[0].usd }, ...points].map((p, i) => `${i ? 'L' : 'M'}${x(p.gb).toFixed(1)} ${y(p.usd).toFixed(1)}`).join(' ');
  const crossing = (ref) => {
    for (let i = 1; i < points.length; i++) {
      const a = points[i - 1], b = points[i];
      if (a.usd <= ref && b.usd > ref) return a.gb + ((ref - a.usd) / (b.usd - a.usd)) * (b.gb - a.gb);
    }
    return points[0].usd > ref ? 0 : null;
  };
  const dashes = ['8 5', '2 4', '12 4 2 4'];
  const svg = s('svg', { viewBox: `0 0 ${W} ${H}`, class: 'chart', role: 'img', 'aria-label': 'Monthly price against backup size. The table below gives the same facts.' },
    grid,
    flat.map((r, i) => s('line', { class: `ref ref${i}`, x1: L, x2: W - R, y1: y(r.monthly_usd), y2: y(r.monthly_usd), 'stroke-dasharray': dashes[i] })),
    s('path', { class: 'ours', d: line }),
    flat.map((r, i) => { const c = crossing(r.monthly_usd); return c > 0 && s('circle', { class: `cross ref${i}`, cx: x(c), cy: y(r.monthly_usd), r: 5 }); }),
    userGB <= maxX && [s('line', { class: 'you', x1: x(userGB), x2: x(userGB), y1: T, y2: H - B }), s('text', { class: 'you-label', x: x(userGB) + (userGB > maxX / 2 ? -6 : 6), y: T + 12, 'text-anchor': userGB > maxX / 2 ? 'end' : 'start' }, 'You')]);
  const swatch = (cls, dash) => s('svg', { viewBox: '0 0 34 10', class: 'swatch', 'aria-hidden': 'true' }, s('line', { class: cls, x1: 0, x2: 34, y1: 5, y2: 5, 'stroke-dasharray': dash }));
  return h('figure', { class: 'chart-wrap' }, svg,
    h('figcaption',
      h('ul', { class: 'legend' }, h('li', swatch('ours'), 'Cheapest provider here'), flat.map((r, i) => h('li', swatch(`ref ref${i}`, dashes[i]), r.name)))),
    h('table', { class: 'data compact' },
      h('thead', h('tr', h('th', { scope: 'col' }, 'Flat-rate service'), h('th', { scope: 'col', class: 'num' }, 'Price'), h('th', { scope: 'col', class: 'num' }, 'Cheaper here up to'))),
      h('tbody', flat.map((r) => { const c = crossing(r.monthly_usd); return h('tr', h('th', { scope: 'row' }, r.name), h('td', { class: 'num' }, `${fmt.money(r.monthly_usd)}/mo`), h('td', { class: 'num' }, c === null ? `more than ${fmt.gb(points.at(-1).gb)}` : c === 0 ? 'never' : `about ${fmt.gb(Number(c.toPrecision(2)))}`)); }))));
}

// What the second copies cost, which is not part of the backup's own price.
const copyCost = (c) => c.copies?.length > 0 && manifest(c.copies.map((r) => ['Second copy', `${fmt.money(r.cost.total_usd)} a month`, `${planName(r)}, not part of the figures above`]));

// Nothing may be said about what the user pays unless every destination has a price.
export const priceKnown = (c) => c.current?.length > 0 && !(c.unknown_pricing?.length > 0);
// payback_months: 0 is at once, -1 never.
export const payback = (m) => m < 0 ? 'never: switching does not pay off' : m === 0 ? 'straight away'
  : m < 1 ? 'after less than a month' : `after ${fmt.plural(Math.ceil(m), 'month')}`;

export function costView(root, app) {
  const abort = new AbortController();
  const top = h('div'), explore = h('div'), graph = h('div');
  replace(root, h('h1', 'Cost'), top, section('Every provider, at any size', explore), section('Against flat-rate services', graph));

  fill(top, () => get('/api/cost', { signal: abort.signal }), (c) => {
    const known = priceKnown(c);
    const best = c.best?.[0];
    drawExplore(Math.max(1, c.stored_gb), c);
    drawChart(Math.max(1, c.stored_gb), c.references);
    const slow = c.payback_months < 0 || c.payback_months > 12;
    const unknown = c.unknown_pricing || [];
    const rows = c.current?.length > 0 && manifest(c.current.map((r) => [planName(r), `${fmt.money(r.cost.total_usd)} a month`, `storage ${fmt.money(r.cost.storage_usd)}, downloads ${fmt.money(r.cost.egress_usd + r.cost.retrieval_usd)}, other ${fmt.money(Math.max(0, r.cost.total_usd - r.cost.storage_usd - r.cost.egress_usd - r.cost.retrieval_usd))}; full restore ${fmt.money(r.full_restore_usd)}`]));
    if (!known) {
      return h('div',
        h('p', { class: 'statement' }, `You are storing ${fmt.gb(c.stored_gb)}.`),
        notice('', unknown.length
          ? `The price of ${new Intl.ListFormat('en').format(unknown.map((n) => `“${n}”`))} is not known, so nothing here compares other providers with what you pay now.`
          : 'The price of your storage is not known, so nothing here compares other providers with what you pay now.'),
        rows && [h('h3', 'Prices that are known'), rows],
        copyCost(c),
        h('p', 'The list below ranks every provider for your size.'));
    }
    return h('div',
      h('p', { class: 'statement' }, 'You pay about ', h('span', { class: 'big-figure' }, fmt.money(c.current_usd)), ` a month to keep ${fmt.gb(c.stored_gb)}.`),
      c.over_budget && notice('warn', 'This is above the monthly budget you set in Settings.'),
      rows,
      copyCost(c),
      c.saving_usd > 0.005 && best ? h('div', { class: 'offer' },
        h('p', { class: 'stamp' }, 'You could pay less'),
        h('h2', `Save ${fmt.money(c.saving_usd)} a month`),
        manifest([
          ['Cheapest now', c.best.map(planName).join(' + '), `${fmt.money(c.best_usd)} a month`],
          ['One-time cost to move', fmt.money(c.move_cost_usd), 'download fees from your current provider'],
          ['Pays for itself', payback(c.payback_months)],
        ]),
        h('div', { class: 'actions' }, button('Move…', () => moveDialog(c.best, c.current, c.move_cost_usd, app.status.redundancy), slow ? 'quiet' : '')),
        slow && h('p', { class: 'muted' }, c.payback_months < 0 ? 'Switching never pays off, so stay where you are.' : 'It takes over a year to earn back, so moving is probably not worth it.'))
        : notice('ok', 'Switching would not save enough to be worth it.'),
      flatComparison(c.current_usd, c.references, c.stored_gb));
  });

  function drawExplore(start, report) {
    let size = start, filter = {}, timer, ctl;
    const out = h('div', { 'aria-live': 'polite' });
    const label = h('output', { class: 'big-figure' }, fmt.gb(size));
    const slider = h('input', { type: 'range', min: 0, max: 1000, value: toSlider(size), 'aria-valuetext': fmt.gb(size), oninput: (e) => {
      size = fromSlider(Number(e.target.value));
      label.textContent = fmt.gb(size);
      e.target.setAttribute('aria-valuetext', fmt.gb(size));
      clearTimeout(timer); timer = setTimeout(update, 200);
    } });
    async function update() {
      ctl?.abort(); ctl = new AbortController();
      try {
        const r = await recommend(size, 1, 0, filter, ctl.signal);
        replace(out,
          r.why && h('p', r.why),
          rankingTable(r.ranking, { chosen: report.current?.[0]?.plan.id, verb: 'Move here', onChoose: (p) => {
            if (report.current?.length === 1 && p.plan.id === report.current[0].plan.id) return toast('You are already there.');
            moveDialog([p], report.current, priceKnown(report) ? report.current.reduce((a, x) => a + x.full_restore_usd, 0) : null);
          } }),
          h('p', { class: 'muted' }, `List prices as of ${r.catalog_date}. “Full restore” is the download fee for getting everything back once.`));
      } catch (e) { if (e.name !== 'AbortError') replace(out, failure(e, update)); }
    }
    replace(explore,
      h('div', { class: 'slider' }, field('Size to price', slider), label,
        button('Use my size', () => { size = start; slider.value = toSlider(start); label.textContent = fmt.gb(start); update(); }, 'link')),
      h('div', { class: 'inline-fields' },
        check('Only confirmed prices', false, (v) => { filter = { ...filter, official_only: v }; update(); }),
        check('Include archive storage (slow to restore)', false, (v) => { filter = { ...filter, include_thaw: v }; update(); })),
      out);
    replace(out, loading('Pricing…'));
    update();
  }

  function drawChart(user, refs) {
    fill(graph, async () => {
      const sizes = [...new Set([...STEPS, Math.round(user)])].filter((g) => g <= Math.max(4000, user * 1.5)).sort((a, b) => a - b);
      const rs = await Promise.all(sizes.map((g) => recommend(g, 1, 0, {}, abort.signal)));
      return rs.map((r, i) => ({ gb: sizes[i], usd: r.monthly_usd }));
    }, (points) => chart(points, refs || [], user), 'Drawing the price line…');
  }

  return () => abort.abort();
}

// Connect the new storage, then copy everything over. redundancy says how the
// plans share the backup.
function moveDialog(plans, current, moveCost, redundancy = { data: 1, parity: 0 }) {
  modal('Move to new storage', (close, signal) => {
    const box = h('div');
    fill(box, storageTypes, (types) => {
      const taken = [];
      const forms = plans.map((p) => { const name = uniqueName(p.plan.provider, taken); taken.push(name); return planConnect(p, types, { name }); });
      const out = h('div', { 'aria-live': 'polite' });
      const start = action('Start the move', async () => {
        const missing = formsProblem(forms);
        if (missing) return toast(missing, 'bad');
        if (!(await confirmDialog('Start moving?', `Everything is copied to the new storage and checked, then backups switch to it. Your old storage is left as it is; delete it yourself once you are satisfied, or you keep paying for it. ${moveCost === null ? 'Your current provider may charge for the download; its price is not known.' : `Download fees: about ${fmt.money(moveCost)}.`}`, 'Move'))) return;
        const job = await post('/api/move', { destinations: forms.map((f) => f.input()), redundancy });
        start.hidden = true;
        const prog = jobProgress(job);
        replace(out, prog, h('p', 'You can close this window; the move continues and shows under Activity.'));
        const off = subscribe((t, j) => { if (t === 'job' && j.id === job.id) prog.update(j); });
        signal.addEventListener('abort', off);
      });
      return h('div',
        manifest([
          ['From', current?.map(planName).join(' + ') || 'your current storage'],
          ['To', plans.map(planName).join(' + ')],
          ['One-time cost', moveCost === null ? 'not known' : `about ${fmt.money(moveCost)}`],
        ]),
        forms.map((f) => f.el),
        h('div', { class: 'actions' }, start, button('Close', close, 'quiet')), out);
    });
    return box;
  }, { wide: true });
}
