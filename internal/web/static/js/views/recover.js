// Getting files back on any computer: where the backup is, what opens it, and what
// to get. Nothing in the backup is changed, and this computer is not backed up.
import { h, replace, add } from '../dom.js';
import { get, post } from '../api.js';
import * as fmt from '../format.js';
import { button, action, field, radios, notice, fill, toast } from '../ui.js';
import { storageTypes, existingPlaces, destinationForm } from '../storage.js';
import { restoreDialog } from './files.js';

export function recoverView(root, app, { replaceExisting = false, onStart } = {}) {
  const st = { step: 0, how: 'kit', text: '', kit: null, place: '', types: null, places: null, unlockWith: 'passphrase', secret: '', result: null };
  const STEPS = ['Where it is', 'Unlock', 'Your files'];
  const rail = h('ol', { class: 'rail' }), stage = h('div', { class: 'stage' });
  replace(root, h('div', { class: 'wizard simple' }, rail, stage));
  const nav = (back, next) => h('div', { class: 'wizard-nav' }, back && button('Back', back, 'quiet'), next);

  function go(step) {
    st.step = step;
    replace(rail, STEPS.map((label, i) => h('li', { class: i < step ? 'done' : '', 'aria-current': i === step ? 'step' : null }, h('span', { class: 'rail-no', 'aria-hidden': 'true' }, String(i + 1)), h('span', label))));
    replace(stage);
    [where, unlock, files][step]();
    window.scrollTo(0, 0);
    const title = stage.querySelector('h1');
    if (title) { title.tabIndex = -1; title.focus({ preventScroll: true }); }
  }

  // ---- 1. Where the backup is
  // The places of a kit are known; only what it does not hold is asked for.
  function fromKit(which) {
    const copy = st.kit.copies.find((c) => c.name === which);
    const given = copy ? [copy] : st.kit.destinations;
    const el = h('div');
    const forms = given.map((d, i) => {
      const type = st.types.find((t) => t.name === d.type);
      const form = destinationForm({ type, name: d.name, mode: 'existing', readOnly: true, given: d });
      add(el, h('div', { class: 'own' }, h('h3', given.length > 1 ? `${i + 1}. ${d.name}: ${type.title}` : `${d.name}: ${type.title}`), form.el));
      return form;
    });
    return { el, forms, redundancy: copy ? { data: 1, parity: 0 } : st.kit.redundancy };
  }

  function where() {
    const body = h('div'), msg = h('div', { 'aria-live': 'polite' }), connect = h('div', { class: 'connect' });
    const next = action('Continue', async () => {
      if (st.how === 'kit' && !st.kit && st.text.trim()) return read(st.text); // says what is wrong with it
      if (!st.places) return replace(msg, notice('bad', st.how === 'kit' ? 'Open your recovery kit or paste its code first.' : 'Say where the backup is first.'));
      const works = [];
      for (const f of st.places.forms) works.push(await f.check());
      const { data, parity } = st.places.redundancy, found = works.filter(Boolean).length;
      if (found < data) return replace(msg, notice('bad', parity ? `At least ${data} of the ${data + parity} places are needed, and ${found === 1 ? 'one works' : `${found || 'none'} work`} so far. See the messages above.` : 'The backup was not found yet. See the message above.'));
      go(1);
    });
    const use = (places) => { st.places = places; replace(msg); replace(connect, places?.el); };

    async function read(text) {
      st.text = text;
      replace(msg);
      try { st.kit = await post('/api/kit/read', { text }); } catch (e) { st.kit = null; use(null); return replace(msg, notice('bad', e.message)); }
      st.place = '';
      draw();
    }
    const openFile = () => {
      const input = h('input', { type: 'file', accept: '.txt,text/plain', onchange: async () => {
        const file = input.files?.[0];
        if (file) await read(file.size < 1e6 ? await file.text() : '');
      } });
      input.click();
    };
    function kitPart() {
      if (st.kit) {
        const k = st.kit;
        use(fromKit(st.place));
        return h('div',
          notice('ok', `This is the kit of ${k.host || 'your computer'}, made ${fmt.dateTime(k.made)}.`),
          k.copies.length > 0 && radios('Which one to read', [['', 'The main backup'], ...k.copies.map((c) => [c.name, `The second copy “${c.name}”`])], st.place, (v) => { st.place = v; use(fromKit(v)); }),
          button('Use another kit', () => { st.kit = null; st.text = ''; use(null); draw(); }, 'link'));
      }
      use(null);
      const code = h('textarea', { rows: 5, spellcheck: 'false', class: 'mono', placeholder: 'STOWAWAY-KIT-1:…', oninput: (e) => {
        st.text = e.target.value;
        if (/STOWAWAY-KIT-1:[^.]+\./.test(st.text)) read(st.text).catch((err) => toast(err.message, 'bad'));
      } });
      code.value = st.text;
      return h('div',
        h('div', { class: 'actions' }, button('Open the kit file…', openFile)),
        field('Or paste its text or code', code));
    }
    const draw = () => {
      if (st.how === 'kit') return replace(body, kitPart());
      replace(body, h('p', { class: 'help' }, 'If the keys were lost with the computer, sign in to your storage provider and make new ones. Keys that can only read are enough.'));
      use(existingPlaces(st.types, { readOnly: true }));
    };
    const box = h('div');
    add(stage, [h('h1', 'Get your files back'),
      h('p', { class: 'lead' }, 'This works on any computer. Nothing in the backup is changed, and this computer is not backed up.'), box]);
    fill(box, async () => { st.types ||= await storageTypes(); }, () => {
      draw();
      return h('div',
        radios('Where is the backup?', [
          ['kit', 'I have my recovery kit', 'The file or page that says where the backup is.'],
          ['self', 'I will enter where it is stored', 'You need the name and sign-in details of the storage.'],
        ], st.how, (v) => { st.how = v; draw(); }),
        body, connect, msg, nav(onStart, next));
    });
  }

  // ---- 2. What opens it
  function unlock() {
    const holder = h('div'), msg = h('div', { 'aria-live': 'polite' });
    const draw = () => {
      const pass = st.unlockWith === 'passphrase';
      st.secret = '';
      replace(msg);
      const input = h('input', { type: pass ? 'password' : 'text', autocomplete: pass ? 'current-password' : 'off', spellcheck: 'false', oninput: (e) => { st.secret = e.target.value; } });
      replace(holder, field(pass ? 'Passphrase' : 'Recovery key', input, pass && 'If Stowaway made it for you, type the words with a dash between them.'),
        pass && h('label', { class: 'choice' }, h('input', { type: 'checkbox', onchange: (e) => { input.type = e.target.checked ? 'text' : 'password'; } }), h('span', 'Show what I type')));
    };
    draw();
    const next = action('Open the backup', async () => {
      if (!st.secret.trim()) return toast('Enter it to continue.', 'bad');
      replace(msg);
      try {
        st.result = await post('/api/setup', {
          destinations: st.places.forms.map((f) => f.input()), redundancy: st.places.redundancy, existing: true, restore_only: true, replace: replaceExisting,
          [st.unlockWith === 'passphrase' ? 'passphrase' : 'recovery_key']: st.secret, sources: [], schedule: { mode: 'manual' },
        });
      } catch (e) { return replace(msg, notice('bad', e.message)); }
      st.secret = '';
      go(2);
    });
    add(stage, [h('h1', 'Unlock it'), h('p', { class: 'lead' }, 'What you enter is used on this computer only. It is never sent anywhere.'),
      h('form', { class: 'narrow', onsubmit: (e) => { e.preventDefault(); next.click(); } },
        radios('Open with', [['passphrase', 'Passphrase'], ['recovery', 'Recovery key']], st.unlockWith, (v) => { st.unlockWith = v; draw(); }), holder,
        h('button', { type: 'submit', class: 'visually-hidden', tabindex: '-1', 'aria-hidden': 'true' }, 'Open')),
      msg, nav(() => go(0), next)]);
  }

  // ---- 3. The files
  function files() {
    app.wizardDone();
    const n = st.result.snapshots;
    add(stage, [h('h1', n ? 'Your backup is open' : 'Connected, but nothing is there yet'),
      h('p', { class: 'lead' }, n ? `It holds ${fmt.plural(n, 'backup point')}. Look around and pick what you need, or get everything from the newest one.` : 'No backup was ever finished in this place.'),
      h('div', { class: 'wizard-nav' },
        n > 0 && button('Choose files', () => app.go('#/files')),
        n > 0 && action('Get everything…', async () => { const [newest] = await get('/api/snapshots'); await restoreDialog(newest, []); }, 'quiet'),
        button('Go to the overview', () => app.go('#/'), n ? 'link' : ''))]);
  }

  go(0);
  return () => { st.secret = ''; };
}
