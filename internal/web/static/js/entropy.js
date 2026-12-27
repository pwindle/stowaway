// Lets the user add randomness to the keys by moving the mouse and pressing keys.
// The system already makes good random numbers. What is collected here is mixed
// into them, so it can only make the keys harder to guess.
import { h } from './dom.js';
import { action, toast } from './ui.js';

const ENOUGH = 300; // events; even one bit from each is more than a key has
const hex = (buf) => [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('');

// A chain of hashes, so that neither the keys nor the movements are kept.
export function collector(digest = (b) => crypto.subtle.digest('SHA-256', b)) {
  let events = 0, last = '', waiting = [], state = '', work = Promise.resolve();
  const flush = () => {
    const text = waiting.join(';');
    waiting = [];
    work = work.then(async () => { state = hex(await digest(new TextEncoder().encode(`${state}|${text}`))); });
    return work;
  };
  return {
    get events() { return events; },
    // what tells one event from the last one; the exact time counts as well
    add(what) {
      if (what === last) return false; // a held key, or a mouse that does not move
      last = what;
      waiting.push(`${what}@${performance.now()}`);
      if (++events % 50 === 0) flush();
      return true;
    },
    async take() { await flush(); return state; },
  };
}

export function randomPad({ done = false, onDone }) {
  let c = collector();
  const bar = h('div', { class: 'bar', role: 'progressbar', 'aria-label': 'Randomness collected', 'aria-valuemin': 0, 'aria-valuemax': 100, 'aria-valuenow': 0 }, h('div'));
  const say = h('p', { class: 'help', 'aria-live': 'polite' }, done ? 'Your randomness is mixed in.' : 'Nothing collected yet.');
  let full = false;
  const add = (what) => {
    if (!c.add(what)) return;
    const pct = Math.min(100, Math.floor((100 * c.events) / ENOUGH));
    bar.firstChild.style.setProperty('inline-size', `${pct}%`);
    bar.setAttribute('aria-valuenow', pct);
    use.disabled = pct < 100;
    if (pct < 100) say.textContent = 'Keep going…';
    else if (!full) { full = true; say.textContent = 'That is plenty. Go on if you like, or press the button.'; }
  };
  const area = h('div', {
    class: 'random-pad', tabindex: '0', role: 'group', 'aria-label': 'Move the mouse here, or click here and press random keys',
    onpointermove: (e) => { const all = e.getCoalescedEvents?.(); for (const p of all?.length ? all : [e]) add(`m${p.clientX},${p.clientY}`); },
    onkeydown: (e) => {
      if (e.key === 'Tab' || e.key === 'Escape' || e.ctrlKey || e.metaKey || e.altKey) return; // these still work as usual
      e.preventDefault();
      if (!e.repeat) add(`k${e.code || e.key}`);
    },
    onkeyup: (e) => { if (e.key !== 'Tab') add(`u${e.code || e.key}`); },
  }, 'Move the mouse around in here, or click here and mash the keyboard.');
  const use = action('Mix it in and make new keys', async () => {
    const text = await c.take();
    await onDone(text);
    c = collector();
    full = false;
    bar.firstChild.style.setProperty('inline-size', '0%');
    bar.setAttribute('aria-valuenow', 0);
    say.textContent = 'Done. Your randomness is mixed in, and the passphrase above is a new one.';
    toast('Mixed in. The suggested passphrase has changed.');
    setTimeout(() => { use.disabled = true; });
  }, 'quiet small', { disabled: true });
  return {
    el: h('details', h('summary', 'Add your own randomness (optional)'),
      h('p', { class: 'help' }, 'Your computer already makes keys that nobody can guess. If you would rather not rely on that alone, add some chance of your own. It is mixed into the encryption key, the recovery key, and the suggested passphrase, and it can only make them stronger. Do not type a real password here.'),
      area, bar, say, h('div', { class: 'actions' }, use)),
  };
}
