// The first page of the setup, and the simple setup: as few questions as can be,
// each in plain words, with instructions for getting an account.
import { h, replace, add } from '../dom.js';
import { get, post, put } from '../api.js';
import * as fmt from '../format.js';
import { button, action, field, check, radios, notice, manifest, fill, modal, pickFolder, toast } from '../ui.js';
import { measurement } from '../selection.js';
import { storageTypes, destinationForm, uniqueName } from '../storage.js';
import { guides, guideSteps } from '../guides.js';
import { openSettings } from '../settingsfile.js';
import { setupView, keySheet, kitHint } from './setup.js';
import { recoverView } from './recover.js';

const EASY = ['b2', 'idrive-e2']; // the providers with the fewest steps
const GAMES = 'group:games';

export function startView(root, app, opts = {}) {
  let stop = null;
  const show = (view, more = {}) => { stop?.(); replace(root); stop = view(root, app, { ...opts, ...more, onStart: first }); window.scrollTo(0, 0); };
  const card = (title, text, label, onclick, cls) => h('div', { class: 'start-card' }, h('h2', title), h('p', text), button(label, onclick, cls));
  function first() {
    stop?.(); stop = null;
    replace(root,
      h('h1', 'Welcome to Stowaway'),
      h('p', { class: 'lead' }, 'It keeps a safe copy of your files somewhere else, locked so that only you can open it.'),
      h('div', { class: 'start-cards' },
        card('Simple (Recommended)', 'Four short steps in plain words, with instructions for everything you need. Good choices are made for you.', 'Start the simple setup', () => show(simpleSetupView)),
        card('All options', 'Compare every provider, spread the backup over several, choose what to leave out, how long to keep old versions, and more.', 'Set up with all options', () => show(setupView), 'quiet')),
      h('p', { class: 'help' }, 'You can switch between the simple and the full view at any time, in Settings.'),
      h('h2', 'Used Stowaway before?'),
      h('div', { class: 'actions' },
        button('Get my files back', () => show(recoverView)),
        button('Connect to an existing backup', () => show(setupView, { existing: true }), 'quiet'),
        action('Open a settings file…', async () => { const read = await openSettings(); if (read) choose(read); }, 'quiet')),
      h('p', { class: 'help' }, 'Get my files back only reads the backup: for a lost or broken computer, or to fetch a few files somewhere else. Connect is for backing up this computer into a backup you already have.'));
  }
  function choose(read) {
    modal('Use this settings file', (close) => [
      h('p', `It is for ${fmt.plural(read.settings.sources.length, 'folder')}, stored with ${read.settings.destinations.map((d) => d.name).join(', ')}. Passwords, access keys and the passphrase are never in such a file, so you will be asked for them.`),
      read.missing.length > 0 && notice('warn', `This computer does not have: ${read.missing.join(', ')}. You can change the folders in the next steps.`),
      h('div', { class: 'actions' },
        button('Connect to that backup', () => { close(); show(setupView, { existing: true, imported: read.settings }); }),
        button('Make a new backup with these settings', () => { close(); show(setupView, { imported: read.settings }); }, 'quiet')),
    ]);
  }
  first();
  return () => stop?.();
}

export function simpleSetupView(root, app, { replaceExisting = false, onStart } = {}) {
  const st = { step: 0, suggest: null, extra: [], home: true, games: true, place: '', forms: {}, result: null, words: '' };
  let abort = new AbortController(), listening = [];
  const STEPS = ['Your files', 'A safe place', 'Your secret words', 'Done'];
  const rail = h('ol', { class: 'rail' }), stage = h('div', { class: 'stage' });
  replace(root, h('div', { class: 'wizard simple' }, rail, stage));
  const selection = () => ({ sources: [...(st.home ? st.suggest?.sources || [] : []), ...st.extra], excludes: st.games ? [GAMES] : [] });
  const measure = measurement(selection);

  function go(step) {
    abort.abort(); abort = new AbortController();
    for (const off of listening) off();
    listening = [];
    st.step = step;
    replace(rail, STEPS.map((label, i) => h('li', { class: i < step ? 'done' : '', 'aria-current': i === step ? 'step' : null }, h('span', { class: 'rail-no', 'aria-hidden': 'true' }, String(i + 1)), h('span', label))));
    replace(stage);
    [files, place, words, done][step]();
    window.scrollTo(0, 0);
    const title = stage.querySelector('h1');
    if (title) { title.tabIndex = -1; title.focus({ preventScroll: true }); }
  }
  const nav = (back, next) => h('div', { class: 'wizard-nav' }, back && button('Back', back, 'quiet'), next);

  // ---- 1. Which files
  function files() {
    const box = h('div');
    add(stage, [h('h1', 'Which files should be kept safe?'), box,
      nav(onStart, button('Next', () => (selection().sources.length ? go(1) : toast('Choose at least one folder first.', 'bad'))))]);
    fill(box, async () => (st.suggest ||= await get('/api/suggest')), (suggest) => {
      const list = h('ul', { class: 'paths' }), size = h('p', { class: 'help', 'aria-live': 'polite' });
      const drawSize = () => {
        size.textContent = measure.usage && !measure.busy ? `That is ${fmt.bytes(measure.usage.bytes)} in ${fmt.plural(measure.usage.files, 'file')}.`
          : measure.error ? 'The size could not be measured. You can go on anyway.' : measure.busy ? 'Adding up how much that is. You can go on meanwhile.' : '';
      };
      listening.push(measure.on(drawSize));
      const draw = () => {
        replace(list, st.extra.map((p) => h('li', h('span', { class: 'path' }, p), button('Remove', () => { st.extra = st.extra.filter((x) => x !== p); draw(); }, 'link', { 'aria-label': `Remove ${p}` }))));
        measure.update();
        drawSize();
      };
      draw();
      return h('div',
        suggest.sources?.length > 0 && check('All my personal files (Recommended)', st.home, (v) => { st.home = v; draw(); }, `Documents, pictures, music, videos, the desktop and everything else in ${suggest.sources.join(', ')}.`),
        check('Leave out installed games', st.games, (v) => { st.games = v; draw(); }, 'You can download them again. Your saved games are kept.'),
        list,
        button('Add another folder or drive', async () => {
          const p = await pickFolder('');
          if (p && !selection().sources.includes(p)) { st.extra.push(p); draw(); }
        }, 'quiet small'),
        size);
    });
  }

  // ---- 2. Where to
  function place() {
    const box = h('div'), connect = h('div', { class: 'connect' });
    const next = action('Check and go on', async () => {
      if (await st.forms[st.place]?.check()) go(2);
    });
    add(stage, [h('h1', 'Where should the safe copy go?'),
      h('p', { class: 'lead' }, 'A company on the internet keeps it for you. It only sees locked parcels: not your files, and not even their names.'),
      box, connect, nav(() => go(0), next)]);
    if (!measure.usage && !measure.busy) measure.update();
    fill(box, async () => {
      const choice = st.suggest.history?.find((c) => c.id === st.suggest.default_history);
      const known = measure.usage?.bytes;
      const gb = known ? Math.max(1, (known * (1 + (choice?.extra_percent || 0) / 100)) / 1e9) : 100;
      const [r, types] = await Promise.all([post('/api/recommend', { size_gb: gb, data: 1, parity: 0, filter: {} }, { signal: abort.signal }), storageTypes()]);
      return { gb, known, types, offers: r.ranking.filter((x) => EASY.includes(x.plan.id) && !x.excluded).sort((a, b) => a.cost.total_usd - b.cost.total_usd) };
    }, ({ gb, known, types, offers }) => {
      if (!st.place) st.place = offers[0]?.plan.id || 'drive';
      const draw = () => {
        const drive = st.place === 'drive';
        const ranked = offers.find((x) => x.plan.id === st.place);
        const type = types.find((t) => t.name === (drive ? 'local' : ranked.plan.backend));
        const form = (st.forms[st.place] ||= destinationForm({ type, plan: ranked?.plan, name: drive ? 'my-drive' : uniqueName(ranked.plan.provider, []), simple: true }));
        replace(connect,
          h('h2', drive ? 'Choose the drive' : `How to get your ${guides[st.place].short} account`),
          drive ? h('p', 'Plug it in, then choose a folder on it. Make a new, empty folder for this if you can.') : guideSteps(st.place),
          form.el);
      };
      draw();
      return h('div',
        radios('Pick one', [
          ...offers.map((x, i) => [x.plan.id, `${guides[x.plan.id].short}${i === 0 ? ' (Recommended)' : ''}: about ${fmt.money(x.cost.total_usd)} a month`, guides[x.plan.id].bill]),
          ['drive', 'A USB drive or another disk at home: free', 'Quick and easy, but fire, theft, or a virus can take the drive together with your computer.'],
        ], st.place, (v) => { st.place = v; draw(); }),
        h('p', { class: 'help' }, known ? `Prices are for ${fmt.gb(gb)}: your files now, and room for older versions of them.` : 'Your files are still being added up, so these prices are for 100 GB.'));
    }, 'Comparing prices…');
  }

  // ---- 3. The words that open it
  function words() {
    const box = h('div');
    add(stage, [h('h1', 'Write down your secret words'), box]);
    fill(box, async () => (st.words ||= st.suggest.passphrase || (await post('/api/passphrase', {})).passphrase), () => {
      const parts = st.words.split(/[\s-]+/);
      const ask = 1 + Math.floor(Math.random() * Math.max(1, parts.length - 1));
      let typed = '';
      const msg = h('div', { 'aria-live': 'polite' });
      const next = action('Go on', async () => {
        if (typed.trim().toLowerCase() !== parts[ask].toLowerCase()) return replace(msg, notice('bad', `That is not word ${ask + 1}. Look at your paper and try again.`));
        replace(msg, notice('', 'Getting your safe place ready…'));
        try {
          st.result = await post('/api/setup', {
            destinations: [st.forms[st.place].input()], redundancy: { data: 1, parity: 0 }, existing: false, passphrase: st.words, replace: replaceExisting,
            ...selection(), schedule: { mode: 'interval', every_minutes: 60 }, history: st.suggest.default_history, simple: true,
          });
        } catch (e) { replace(msg); throw e; }
        go(3);
      });
      return h('div',
        h('p', { class: 'lead' }, 'These words open your backup. You need them if this computer breaks or is stolen.'),
        h('div', { class: 'keycard' }, h('p', { class: 'stamp' }, 'My Stowaway words'), h('ol', { class: 'secret-words' }, parts.map((w) => h('li', w))), h('p', { class: 'small-text' }, `Written exactly like this: ${st.words}`)),
        notice('warn', h('p', h('strong', 'Nobody can give you new ones.'), ' Without them, the backup cannot be opened by anyone, not even by us. Put them on paper and keep it away from this computer, for example with your passport.')),
        h('div', { class: 'actions no-print' }, button('Print them', () => window.print(), 'quiet')),
        h('form', { class: 'narrow no-print', onsubmit: (e) => { e.preventDefault(); next.click(); } },
          field(`To check your paper, type word ${ask + 1}`, h('input', { type: 'text', autocomplete: 'off', spellcheck: 'false', oninput: (e) => { typed = e.target.value; } })), msg),
        nav(() => go(1), next));
    });
  }

  // ---- 4. Done
  function done() {
    app.wizardDone();
    let start = true;
    const settle = async () => {
      if (!start) return;
      start = false;
      await put('/api/autostart', { enabled: true }).catch((e) => toast(`Stowaway will not start by itself: ${e.message} You can try again in Settings.`, 'bad'));
    };
    const ranked = st.place === 'drive' ? 'your drive' : guides[st.place].short;
    st.words = '';
    add(stage, [h('h1', 'Everything is ready'),
      h('p', { class: 'lead' }, 'Start the first backup now. It can take hours or even days, and you can use the computer as usual. After that, Stowaway quietly saves what is new every hour. You only hear from it if something is wrong.'),
      manifest([['Goes to', ranked], ['Saves', selection().sources.join(', ')]]),
      kitHint(),
      check('Start Stowaway when I sign in to this computer (Recommended)', true, (v) => { start = v; }, 'Without this, backups stop when the computer restarts.'),
      h('div', { class: 'wizard-nav' }, action('Start the first backup', async () => { await settle(); await post('/api/backup', { force: false }); app.go('#/'); })),
      h('details', h('summary', 'A spare key, in case you lose the words'),
        h('p', 'This key opens the backup, too. It is shown only here and only now. Print it or save it to a USB stick if you like, and keep it as safe as the words.'),
        keySheet(st.result))]);
  }

  go(0);
  return () => { abort.abort(); measure.stop(); for (const off of listening) off(); };
}
