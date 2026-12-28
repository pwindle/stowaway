// Lets the user add randomness to the keys by moving the mouse and pressing keys.
// The system already makes good random numbers. What is collected here is mixed
// into them, so it can only make the keys harder to guess.
import { h } from './dom.js';
import { action, toast } from './ui.js';

export const ENOUGH = 256; // bits, as many as the encryption key has

const EVERY = 100; // milliseconds

// How much chance there is, judged with care. A mouse reports up to a thousand
// places a second, but they follow from each other: a hand makes only about ten
// bits of new choices a second. So at most one bit counts for each tenth of a
// second, and only if the last movements did not already foretell this one.
export function estimator() {
  let last = [], at = -Infinity, credited = -Infinity, keys = 0, before = 0, rhythm = 0;
  const credit = (now, surprise, enough) => {
    if (surprise < enough || now - credited < EVERY) return 0;
    credited = now;
    return 1;
  };
  return {
    move(x, y, now) {
      if (now - at < EVERY) return 0;
      at = now;
      const d = (a, b) => a.map((v, i) => v - b[i]);
      const size = (v) => Math.abs(v[0]) + Math.abs(v[1]);
      last = [[x, y], ...last].slice(0, 4);
      if (last.length < 4) return 0;
      const [a, b, c] = [d(last[0], last[1]), d(last[1], last[2]), d(last[2], last[3])];
      const ab = d(a, b), bc = d(b, c);
      return credit(now, Math.min(size(a), size(ab), size(d(ab, bc))), 8); // pixels
    },
    key(now) { // the rhythm in milliseconds; which key it was counts for nothing
      const gap = now - before, change = gap - rhythm;
      before = now; rhythm = gap;
      return ++keys < 3 ? 0 : credit(now, Math.min(Math.abs(gap), Math.abs(change)), 8);
    },
  };
}
const hex = (buf) => [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('');

// A chain of hashes, so that neither the keys nor the movements are kept.
export function collector(digest = (b) => crypto.subtle.digest('SHA-256', b)) {
  const judge = estimator();
  let events = 0, bits = 0, last = '', waiting = [], state = '', work = Promise.resolve();
  const flush = () => {
    const text = waiting.join(';');
    waiting = [];
    work = work.then(async () => { state = hex(await digest(new TextEncoder().encode(`${state}|${text}`))); });
    return work;
  };
  return {
    get bits() { return bits; },
    // what tells one event from the last one; the exact time counts as well
    add(what, at) {
      if (what === last) return false; // a held key, or a mouse that does not move
      last = what;
      const now = performance.now();
      waiting.push(`${what}@${now}`);
      // The hash that keeps it all cannot hold more than this.
      bits = Math.min(ENOUGH, bits + (at ? judge.move(...at, now) : judge.key(now)));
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
  const count = h('p', { class: 'bits' }, `0 of ${ENOUGH} bits`);
  let full = false, going = false;
  const add = (what, at) => {
    if (!c.add(what, at)) return;
    const pct = Math.min(100, Math.floor((100 * c.bits) / ENOUGH));
    count.textContent = `${c.bits} of ${ENOUGH} bits`;
    bar.firstChild.style.setProperty('inline-size', `${pct}%`);
    bar.setAttribute('aria-valuenow', pct);
    use.disabled = pct < 100;
    if (pct < 100) { if (!going) { going = true; say.textContent = 'Keep going…'; } }
    else if (!full) { full = true; say.textContent = `That is enough: as much as the encryption key can hold. Press the button.`; }
  };
  const area = h('div', {
    class: 'random-pad', tabindex: '0', role: 'group', 'aria-label': 'Move the mouse here, or click here and press random keys',
    onpointermove: (e) => { const all = e.getCoalescedEvents?.(); for (const p of all?.length ? all : [e]) add(`m${p.clientX},${p.clientY}`, [p.clientX, p.clientY]); },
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
    full = going = false;
    count.textContent = `0 of ${ENOUGH} bits`;
    bar.firstChild.style.setProperty('inline-size', '0%');
    bar.setAttribute('aria-valuenow', 0);
    say.textContent = 'Done. Your randomness is mixed in, and the passphrase above is a new one.';
    toast('Mixed in. The suggested passphrase has changed.');
    setTimeout(() => { use.disabled = true; });
  }, 'quiet small', { disabled: true });
  return {
    el: h('details', h('summary', 'Add your own randomness (optional)'),
      h('p', { class: 'help' }, 'Your computer already makes keys that nobody can guess. If you would rather not rely on that alone, add some chance of your own. It is mixed into the encryption key, the recovery key, and the suggested passphrase, and it can only make them stronger. Do not type a real password here.'),
      area, bar, count,
      h('p', { class: 'help' }, 'Bits of entropy measure how hard something is to guess: each one doubles the work. Nobody can measure this exactly for a hand, so this is a careful estimate: at most ten bits a second, and nothing for steady, predictable movement. It takes up to a minute.'),
      say, h('div', { class: 'actions' }, use)),
  };
}
