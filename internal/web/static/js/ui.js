// Shared pieces: fields, dialogs, messages, progress, folder picker.
import { h, add, replace, newId } from './dom.js';
import { get, post, q } from './api.js';
import * as fmt from './format.js';

export function toast(message, kind = 'ok') {
  // A modal dialog covers the rest of the page, so its messages go inside it.
  const dialog = [...document.querySelectorAll('dialog[open]')].at(-1);
  let box = dialog ? dialog.querySelector('.dialog-toasts') : document.getElementById('toasts');
  if (!box) dialog.append((box = h('div', { class: 'dialog-toasts', role: 'status' })));
  const el = h('div', { class: `toast ${kind}` }, message,
    h('button', { type: 'button', class: 'btn quiet small', 'aria-label': 'Dismiss', onclick: () => el.remove() }, 'Close'));
  box.append(el);
  if (kind === 'ok') setTimeout(() => el.remove(), 6000);
}

export const button = (label, onclick, cls = '', props = {}) =>
  h('button', { type: 'button', class: `btn ${cls}`, onclick, ...props }, label);

// Runs an action with the button disabled and errors shown as a toast.
export function action(label, fn, cls = '', props = {}) {
  const b = button(label, async () => {
    b.disabled = true;
    b.setAttribute('aria-busy', 'true');
    try { await fn(b); } catch (e) { if (e.name !== 'AbortError') toast(e.message, 'bad'); }
    b.disabled = false;
    b.removeAttribute('aria-busy');
  }, cls, props);
  return b;
}

// A button with a menu that chooses how it does its work. Choosing starts
// nothing: it changes what the next press of the button means.
export function splitButton(label, modes, current, { onRun, onPick, cls = '', key = 'split' }) {
  const items = modes.map(([id, name]) => h('button', {
    type: 'button', class: 'btn row', role: 'menuitemradio', tabindex: '-1', 'aria-checked': String(id === current), onclick: () => { show(false); more.focus(); onPick(id); },
  }, name));
  const menu = h('div', { class: 'split-menu', role: 'menu', 'aria-label': `How to: ${label}`, hidden: true }, items);
  const more = h('button', { type: 'button', class: `btn split-more ${cls}`, 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-label': `Choose how: ${label}`, 'data-key': `${key}-more`, onclick: () => show(menu.hidden) }, h('span', { 'aria-hidden': 'true' }, '▾'));
  menu.hidden = true;
  function show(open) {
    menu.hidden = !open;
    more.setAttribute('aria-expanded', String(open));
    if (open) (items[modes.findIndex(([id]) => id === current)] || items[0]).focus();
  }
  const box = h('div', {
    class: 'split',
    onfocusout: (e) => { if (!menu.hidden && !(e.relatedTarget && box.contains(e.relatedTarget))) show(false); },
    onkeydown: (e) => {
      if (menu.hidden) return;
      const i = items.indexOf(document.activeElement);
      const to = { ArrowDown: i + 1, ArrowUp: i - 1, Home: 0, End: items.length - 1 }[e.key];
      if (e.key === 'Escape') { show(false); more.focus(); } else if (to !== undefined) items[(to + items.length) % items.length].focus(); else return;
      e.preventDefault();
    },
  }, button(label, () => onRun(current), cls, { 'data-key': key }), more, menu);
  return box;
}

export const notice = (kind, ...content) =>
  h('div', { class: `notice ${kind}`, role: kind === 'bad' ? 'alert' : null }, content);

export const loading = (text = 'Loading…') => h('p', { class: 'loading', role: 'status' }, text);
export const empty = (title, text, ...more) => h('div', { class: 'empty' }, h('h3', title), h('p', text), more);
export function failure(err, retry) {
  return notice('bad', h('p', err.message), retry && button('Try again', retry, 'small'));
}

// Fill box with a loading line, then with what load() returns.
export async function fill(box, load, render, text) {
  replace(box, loading(text));
  try {
    const data = await load();
    replace(box, render(data));
  } catch (e) {
    if (e.name !== 'AbortError') replace(box, failure(e, () => fill(box, load, render, text)));
  }
}

export function field(label, control, help) {
  const id = control.id || (control.id = newId());
  const helpId = help ? newId('h') : null;
  if (helpId) control.setAttribute('aria-describedby', helpId);
  return h('div', { class: 'field' },
    h('label', { for: id }, label), control,
    help && h('p', { class: 'help', id: helpId }, help));
}

export function check(label, checked, onchange, help) {
  const input = h('input', { type: 'checkbox', checked, onchange: (e) => onchange?.(e.target.checked) });
  return h('label', { class: 'choice' }, input, h('span', label, help && h('span', { class: 'help' }, help)));
}

export function radios(legend, options, value, onchange) {
  const name = newId('r');
  return h('fieldset', { class: 'radios' }, h('legend', legend), options.map(([v, label, help]) =>
    h('label', { class: 'choice' },
      h('input', { type: 'radio', name, value: v, checked: v === value, onchange: () => onchange(v) }),
      h('span', label, help && h('span', { class: 'help' }, help)))));
}

// A label/value list set like a cargo manifest.
export const manifest = (rows) => h('dl', { class: 'manifest' },
  rows.filter(Boolean).map(([k, v, extra]) => h('div', h('dt', k), h('dd', v, extra && h('span', { class: 'sub' }, extra)))));

export function section(title, ...content) {
  const id = newId('s');
  return h('section', { class: 'block', 'aria-labelledby': id }, h('h2', { id }, title), content);
}

export function modal(title, build, opts = {}) {
  const id = newId('d');
  const body = h('div', { class: 'dialog-body' });
  const dlg = h('dialog', { class: opts.wide ? 'wide' : '', 'aria-labelledby': id },
    h('div', { class: 'dialog-head' }, h('h2', { id }, title), button('Close', () => dlg.close(), 'quiet small')),
    body);
  const before = document.activeElement;
  const ctl = new AbortController();
  dlg.addEventListener('close', () => { ctl.abort(); dlg.remove(); before?.focus?.(); });
  document.body.append(dlg);
  add(body, build(() => dlg.close(), ctl.signal));
  dlg.showModal();
  return dlg;
}

export const confirmDialog = (title, text, yes, cls = '') => new Promise((resolve) => {
  let result = false;
  const d = modal(title, (close) => [
    h('p', text),
    h('div', { class: 'actions' }, button(yes, () => { result = true; close(); }, cls), button('Cancel', close, 'quiet')),
  ]);
  d.addEventListener('close', () => resolve(result));
});

// Progress of a running job. update(job) may be called as often as events come.
export function jobProgress(job, { cancel = true } = {}) {
  const bar = h('div', { class: 'bar', role: 'progressbar', 'aria-valuemin': 0, 'aria-valuemax': 100 }, h('div'));
  const head = h('p', { class: 'progress-head' });
  const nums = h('p', { class: 'progress-nums' });
  const current = h('p', { class: 'progress-file' });
  const live = h('p', { class: 'visually-hidden', 'aria-live': 'polite' });
  const stop = cancel && action('Stop', () => post(`/api/jobs/${encodeURIComponent(job.id)}/cancel`), 'quiet small');
  const el = h('div', { class: 'progress' }, h('div', { class: 'progress-top' }, head, stop), bar, nums, current, live);
  let samples = [], spoken = -1;
  const names = { backup: 'Backing up', restore: 'Restoring', check: 'Verifying', prune: 'Cleaning up', heal: 'Repairing', move: 'Moving to new storage', replace: 'Replacing a destination', copy: 'Second copy', strip: 'Changing old backups' };

  el.update = (j) => {
    const p = j.progress || {};
    const running = j.state === 'running';
    const name = names[j.kind] || j.kind;
    head.textContent = running ? (p.phase && p.phase !== name.toLowerCase() ? `${name}: ${p.phase}` : name) : j.summary || j.error || `${name}: ${j.state}`;
    if (stop) stop.hidden = !running;
    const now = Date.now();
    samples.push([now, p.bytes_done || 0]);
    while (samples.length > 2 && now - samples[0][0] > 15000) samples.shift();
    const [t0, b0] = samples[0];
    const speed = now - t0 > 1000 ? ((p.bytes_done || 0) - b0) / ((now - t0) / 1000) : 0;
    const known = p.bytes_total > 0 && p.phase !== 'scanning';
    // Rebuilding a destination counts objects, as their sizes are not known before.
    const counted = !known && (p.phase === 'healing' || j.kind === 'copy') && p.files_total > 0;
    const pct = !running ? 100 : known ? Math.min(100, (100 * p.bytes_done) / p.bytes_total)
      : counted ? Math.min(100, (100 * p.files_done) / p.files_total) : null;
    bar.classList.toggle('unknown', pct === null);
    bar.firstChild.style.setProperty('inline-size', pct === null ? '30%' : `${pct}%`);
    if (pct === null) bar.removeAttribute('aria-valuenow'); else bar.setAttribute('aria-valuenow', Math.round(pct));
    bar.setAttribute('aria-label', name);
    const left = speed > 0 && known ? (p.bytes_total - p.bytes_done) / speed : NaN;
    replace(nums, [
      pct === null ? `${fmt.plural(p.files_done || p.files_total || 0, 'file')} found so far` : `${Math.floor(pct)}%`,
      known && `${fmt.bytes(p.bytes_done)} of ${fmt.bytes(p.bytes_total)}`,
      counted && `${fmt.num(p.files_done)} of ${fmt.num(p.files_total)} objects`,
      running && speed > 0 && `${fmt.bytes(speed)}/s`,
      running && Number.isFinite(left) && `about ${fmt.duration(left)} left`,
      p.bytes_uploaded > 0 && `${fmt.bytes(p.bytes_uploaded)} uploaded`,
      p.errors > 0 && `${fmt.plural(p.errors, 'file')} could not be read`,
    ].filter(Boolean).map((t) => h('span', t)));
    current.textContent = running ? p.current || '' : '';
    // Screen readers hear every tenth, not every tick.
    const tenth = pct === null ? -1 : Math.floor(pct / 10);
    if (tenth !== spoken || !running) { spoken = tenth; live.textContent = head.textContent + (running && tenth >= 0 ? `, ${tenth * 10} percent` : ''); }
  };
  el.update(job);
  return el;
}

// A dialog for choosing one folder on this computer.
export function pickFolder(start = '') {
  return new Promise((resolve) => {
    let chosen = null, current = '';
    const d = modal('Choose a folder', (close) => {
      const where = h('p', { class: 'path' });
      const list = h('ul', { class: 'picklist' });
      const use = button('Use this folder', () => { chosen = current; close(); });
      const why = h('p', { class: 'help' }, 'Open a drive or folder to choose it.');
      async function open(path) {
        replace(list, h('li', loading()));
        try {
          const r = await get(`/api/fs?${q({ path })}`);
          current = r.path || '';
          where.textContent = current || 'This computer';
          use.disabled = !current;
          why.hidden = !!current;
          const dirs = (r.entries || []).filter((e) => e.dir);
          replace(list,
            current && h('li', button('Up one level', () => open(r.parent === current ? '' : r.parent || ''), 'row')),
            dirs.map((e) => h('li', button(e.name, () => open(e.path), 'row folder'))),
            !dirs.length && h('li', { class: 'muted pad' }, 'No folders inside this one.'));
          list.querySelector('button')?.focus();
        } catch (e) {
          replace(list, h('li', failure(e, () => open(path))), h('li', button('Start over', () => open(''), 'row')));
        }
      }
      open(start);
      return [where, list, h('div', { class: 'actions' }, use, button('Cancel', close, 'quiet')), why];
    });
    d.addEventListener('close', () => resolve(chosen));
  });
}

// A text input with a Browse button beside it.
export function folderInput(label, value, onchange, help) {
  const input = h('input', { type: 'text', value, spellcheck: 'false', autocomplete: 'off', oninput: (e) => onchange(e.target.value) });
  const el = field(label, input, help);
  const wrap = h('div', { class: 'with-button' });
  input.replaceWith(wrap);
  wrap.append(input, button('Browse', async () => {
    const p = await pickFolder(input.value);
    if (p) { input.value = p; onchange(p); }
  }, 'quiet'));
  el.input = input;
  return el;
}
