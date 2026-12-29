// First run: what to back up, where, the passphrase, the recovery key, go.
// Or: connect to a backup that already exists.
import { h, replace, add } from '../dom.js';
import { get, post, put } from '../api.js';
import * as fmt from '../format.js';
import { button, action, field, check, radios, notice, manifest, fill, pickFolder, folderInput, loading, toast, confirmDialog } from '../ui.js';
import { measurement, spaceView, folderPattern } from '../selection.js';
import { oldVersions } from '../estimate.js';
import { randomPad } from '../entropy.js';
import { whatIf } from '../whatif.js';
import { saveText, applySettings } from '../settingsfile.js';
import { storageTypes, rankingTable, flatComparison, planConnect, ownStorage, formsProblem, planName, planFacts, uniqueName } from '../storage.js';

const TIMES = [
  [60, 'Every hour (Recommended)'], [15, 'Every 15 minutes'], [240, 'Every 4 hours'], [720, 'Every 12 hours'],
];
const everyText = (m) => (m % 1440 === 0 ? fmt.plural(m / 1440, 'day') : m % 60 === 0 ? fmt.plural(m / 60, 'hour') : fmt.plural(m, 'minute')).replace(/^1 /, '');
const spanText = (m) => everyText(m).replace(/^(hour|day)$/, (w) => (w === 'hour' ? 'an hour' : 'a day'));

// One question, one list: when to look for changed files and back them up.
export const scheduleEditor = (schedule) => {
  const more = h('div'), words = h('p', { class: 'help', 'aria-live': 'polite' });
  const times = [...TIMES];
  // Set by the command line, perhaps to something that is not in the list.
  if (schedule.mode === 'interval' && !times.some(([m]) => m === schedule.every_minutes)) times.push([schedule.every_minutes ||= 60, `Every ${everyText(schedule.every_minutes)}`]);
  const list = [...new Map(times)].map(([m, t]) => [String(m), t]).concat([['daily', 'Once a day, at a time you choose'], ['manual', 'Only when I ask']]);
  const draw = () => {
    words.textContent = schedule.mode === 'manual' ? 'Nothing is backed up until you press “Back up now”. New and changed files are not protected in between.'
      : schedule.mode === 'daily' ? 'Once a day, Stowaway looks for new and changed files and uploads just those. If the computer is off or asleep at that time, it catches up when it is on again.'
        : `Every ${everyText(schedule.every_minutes)}, day and night, Stowaway looks for new and changed files and uploads just those. If nothing changed, there is nothing to upload. So whatever you save is backed up within about ${spanText(schedule.every_minutes)}. Only the first backup uploads everything: it runs until it is done, which can take hours or days.`;
    replace(more,
      schedule.mode === 'daily' && field('At what time', h('input', { type: 'time', value: schedule.at || '02:30', onchange: (e) => { schedule.at = e.target.value; } })),
      schedule.mode !== 'manual' && check('Only when plugged in', schedule.only_on_ac, (v) => { schedule.only_on_ac = v; }, 'On a laptop: do not back up while it runs on battery.'));
  };
  draw();
  return h('div', field('How often to back up', h('select', {
    value: schedule.mode === 'interval' ? String(schedule.every_minutes) : schedule.mode,
    onchange: (e) => {
      const v = e.target.value;
      if (v === 'daily' || v === 'manual') schedule.mode = v;
      else { schedule.mode = 'interval'; schedule.every_minutes = Number(v); }
      if (v === 'daily') schedule.at ||= '02:30';
      draw();
    },
  }, list.map(([v, t]) => h('option', { value: v }, t)))), words, more);
};

export const historyName = (c, recommended) => (c.id === recommended ? `${c.name} (Recommended)` : c.name);

// Opening the wizard on a computer that already backs up.
export function startOverView(root, app, start) {
  add(root, [
    h('h1', 'This computer is already set up'),
    h('p', { class: 'lead' }, 'Your backups carry on as before. There is nothing you need to do here.'),
    h('div', { class: 'actions' },
      button('Go to the overview', () => app.go('#/')),
      button('Start over…', async () => {
        if (await confirmDialog('Start over?', 'This computer will forget the backup it uses now. That backup stays where it is, and you keep paying for its storage. To open it again you need its passphrase or recovery key. Make sure you have one before you go on.', 'Start over', 'danger')) start();
      }, 'quiet')),
  ]);
  return () => {};
}

// The recovery key as a card, with ways to keep it.
export function keySheet(result) {
  const key = result?.recovery_key || '';
  return [
    h('div', { class: 'keycard' },
      h('p', { class: 'stamp' }, 'Stowaway recovery key'),
      h('ol', { class: 'keygroups' }, key.split('-').map((g) => h('li', g))),
      h('p', { class: 'small-text' }, `Backup ${String(result?.repo_id || '').slice(0, 12)} · made ${new Date().toLocaleDateString()}`)),
    h('div', { class: 'actions no-print' },
      button('Print', () => window.print(), 'quiet'),
      button('Save to a file', () => saveText('stowaway-recovery-key.txt', `Stowaway recovery key\r\n\r\n${key}\r\n\r\nBackup: ${result?.repo_id}\r\nMade: ${new Date().toISOString()}\r\n\r\nKeep this somewhere other than the computer you back up.\r\n`), 'quiet')),
  ];
}

const rules = (p) => JSON.stringify(Object.entries(p || {}).filter(([, v]) => v).sort(([a], [b]) => (a < b ? -1 : 1)));

// replaceExisting: this computer is set up already and the user chose to start over.
// imported: the settings of a file. onStart goes back to the choice of the setup.
export function setupView(root, app, { replaceExisting = false, existing = false, imported = null, onStart } = {}) {
  const st = {
    existing, step: 0,
    sources: [...(imported?.sources || [])], excludes: [...(imported?.excludes || [])], schedule: { ...(imported?.schedule || { mode: 'interval', every_minutes: 60 }) }, fileRules: !!imported,
    suggest: null, history: '', logs: null, entropy: '', copyPath: '', copyError: '',
    spread: false, choice: 'recommended', chosen: null, filter: {}, ownType: 'local',
    forms: [], redundancy: { data: 1, parity: 0 },
    passphrase: '', unlockWith: 'passphrase', recoveryInput: '',
    result: null,
  };
  let abort = new AbortController();
  const railItems = () => st.existing
    ? ['Where it is', 'Unlock', 'This computer', 'Connected']
    : ['What to back up', 'Where to store it', 'Passphrase', 'Recovery key', 'First backup'];
  const rail = h('ol', { class: 'rail' });
  const stage = h('div', { class: 'stage' });
  replace(root, h('div', { class: 'wizard' }, rail, stage));

  const measure = measurement(() => ({ sources: st.sources, excludes: st.excludes }));
  // What the current step listens to, to be dropped with it.
  let listening = [];

  // The old versions that a history choice keeps, in bytes: measured with the
  // logs of another backup app if that was done for this selection, else a guess.
  const fromLogs = () => (st.logs?.key === JSON.stringify([st.sources, st.excludes]) ? st.logs.old_versions : null);
  function extraBytes(id) {
    const i = st.suggest?.history?.findIndex((c) => c.id === id) ?? -1;
    if (i < 0 || !measure.usage) return null;
    return fromLogs()?.[i] ?? (measure.usage.bytes * st.suggest.history[i].extra_percent) / 100;
  }

  // The steps before anything is made can be visited in any order. Those after
  // it exist only once the backup does, and there is no way back from them.
  const open = (i) => !st.result && i < 3;
  // What is still needed before the backup can be made.
  const unfinished = () => (!st.sources.length ? 'Choose at least one folder to back up first (step 1).' : formsProblem(st.forms));
  const later = () => (st.existing ? 'After you connect' : 'After the backup is created');

  function railItem(label, i, step) {
    const inner = [h('span', { class: 'rail-no', 'aria-hidden': 'true' }, String(i + 1).padStart(2, '0')), h('span', label)];
    const usable = open(i) && i !== step;
    return h('li', { class: i < step ? 'done' : '', 'aria-current': i === step ? 'step' : null, title: !st.result && i >= 3 ? later() : null },
      usable ? h('button', { type: 'button', 'aria-label': `Step ${i + 1}: ${label}`, onclick: () => go(i) }, inner) : inner);
  }

  function go(step) {
    abort.abort();
    abort = new AbortController();
    for (const off of listening) off();
    listening = [];
    st.step = step;
    replace(rail, railItems().map((label, i) => railItem(label, i, step)));
    replace(stage);
    const views = st.existing ? [whereExisting, unlock, thisComputer, finish] : [what, where, passphrase, recovery, finish];
    views[step]();
    window.scrollTo(0, 0);
    const title = stage.querySelector('h1');
    if (title) { title.tabIndex = -1; title.focus({ preventScroll: true }); }
  }

  const header = (title, lead) => [h('h1', title), lead && h('p', { class: 'lead' }, lead)];
  const nav = (back, next) => h('div', { class: 'wizard-nav' }, back && button('Back', back, 'quiet'), next);

  // ---- What to back up
  let selectionChanged = () => {};
  function sourcePicker() {
    const list = h('div', { class: 'sources' });
    const space = spaceView(measure, {
      excludes: () => st.excludes, setExcludes: (next) => { st.excludes = next; },
      groups: st.suggest?.exclude_groups, canFast: st.suggest?.fast_scan,
      note: st.suggest?.default_excludes?.length > 0 && h('p', { class: 'help' }, 'Always left out besides these, because the system makes them again: ', h('span', { class: 'mono' }, st.suggest.default_excludes.join('   '))),
    });
    listening.push(space.off);
    selectionChanged = space.changed;
    const draw = () => {
      const all = [...new Set([...(st.suggest?.sources || []), ...st.sources])];
      replace(list, all.map((p) => check(p, st.sources.includes(p), (on) => {
        st.sources = on ? [...st.sources, p] : st.sources.filter((x) => x !== p);
        space.changed();
      })));
    };
    const addButton = button('Add another folder', async () => {
      const p = await pickFolder(st.suggest?.home || '');
      if (p && !st.sources.includes(p)) { st.sources.push(p); draw(); space.changed(); }
    }, 'quiet small');
    const takeOver = (other, found) => action('Use the same folders and exclusions', async () => {
      const b = await get(`/api/backup-apps/${other.id}`, { signal: abort.signal });
      st.sources = [...b.sources];
      st.excludes = [...new Set([...st.excludes, ...b.excludes])];
      draw();
      space.changed();
      const own = b.own || [];
      replace(found,
        b.bytes > 0 && h('p', `${other.name} protects ${fmt.bytes(b.bytes)} in ${fmt.plural(b.files, 'file')}.`),
        h('p', `Taken over: ${fmt.plural(b.sources.length, 'folder or drive', 'folders or drives')} and ${fmt.plural(b.excludes.length, 'exclusion')}. You can change them under “Advanced: patterns to leave out”.`),
        own.length > 0 && h('p', `${own.length === b.excludes.length ? 'You added them yourself' : `${fmt.num(own.length)} of the exclusions you added yourself; the rest come with ${other.name}`}: `, own.map((p, i) => [i > 0 && ', ', h('span', { class: 'mono breakable' }, p)]), '.'),
        b.notes?.length > 0 && h('ul', { class: 'plain' }, b.notes.map((n) => h('li', n))));
    }, 'small');
    draw();
    space.changed();
    return h('div',
      (st.suggest?.backup_apps || []).map((other) => [other, h('div', { 'aria-live': 'polite' })]).map(([other, found]) => h('div', { class: 'notice' },
        h('p', h('strong', `You have ${other.name} on this computer.`)),
        h('div', { class: 'actions' }, takeOver(other, found)), found)),
      h('div', { class: 'two-col' },
        h('div', h('h2', 'Folders'), list, addButton),
        h('div', h('h2', 'Size'), space.el)));
  }

  function historyPicker() {
    const choices = st.suggest?.history || [];
    if (!choices.length) return null;
    // A shorter history would thin out what is in an existing backup already.
    if (st.fileRules && !st.history) st.history = choices.find((c) => rules(c.policy) === rules(imported.retention))?.id || '';
    if (!st.fileRules) st.history ||= st.existing ? 'forever' : st.suggest.default_history;
    const extras = choices.map((c) => h('strong', { class: 'sub' }));
    const label = () => choices.forEach((c, i) => {
      const bytes = extraBytes(c.id);
      extras[i].textContent = c.extra_percent === 0 ? 'No extra space.'
        : bytes === null ? `About ${c.extra_percent}% more space.`
          : `${fromLogs() ? 'Up to' : 'About'} ${fmt.bytes(bytes)} more.`;
    });
    listening.push(measure.on(label));
    label();
    // Prices are only known for the files, but old versions cost the same per byte.
    const perByte = () => (measure.usage?.bytes > 0 ? (measure.usage.monthly_usd || 0) / measure.usage.bytes : 0);
    const estimate = oldVersions({
      apps: st.suggest.backup_apps || [], choices, chosen: () => st.history, perByte,
      selection: () => ({ sources: st.sources, excludes: st.excludes }), signal: () => abort.signal,
      result: () => st.logs, setResult: (r) => { st.logs = r; label(); },
      leaveOut: (path) => { st.excludes = [...new Set([...st.excludes, folderPattern(path)])]; selectionChanged(); label(); },
    });
    listening.push(measure.on(estimate.draw));
    return h('div',
      h('div', { 'aria-live': 'polite' }, radios('History: how long old versions are kept', choices.map((c, i) => [c.id, historyName(c, !st.existing && st.suggest.default_history), [c.help, extras[i]]]), st.history, (v) => { st.history = v; st.fileRules = false; estimate.draw(); })),
      st.fileRules && !st.history && h('p', { class: 'help' }, 'Your settings file has its own rules, and they are used unless you choose one of these.'),
      st.existing && h('p', { class: 'help' }, 'A shorter history also deletes older versions of the other computers in this backup.'),
      estimate.el);
  }

  const loadSuggest = async () => {
    if (!st.suggest) {
      st.suggest = await get('/api/suggest');
      if (!st.sources.length) st.sources = [...(st.suggest.sources || [])];
    }
    return st.suggest;
  };

  const selectionForm = () => h('div', sourcePicker(), historyPicker(), scheduleEditor(st.schedule));

  function what() {
    const box = h('div');
    const next = button('Choose storage', () => {
      if (!st.sources.length) return toast('Choose at least one folder first.', 'bad');
      go(1);
    });
    add(stage, [
      header('What should be kept safe?', 'Everything is encrypted on this computer before it leaves. Whoever stores it sees only sealed parcels: no file names, no contents.'),
      box, nav(onStart || null, next),
      h('p', { class: 'aside' }, 'Already have a Stowaway backup, from this or another computer? ',
        button('Connect to an existing backup', () => { st.existing = true; st.history = ''; st.forms = []; go(0); }, 'link')),
    ]);
    fill(box, loadSuggest, selectionForm);
  }

  // The size to price, and a sentence about what it is made of.
  function pricedSize() {
    if (!measure.usage) return { gb: 100, text: `Your folders ${measure.error ? 'could not be measured' : 'are still being measured'}, so prices below assume 100 GB.` };
    const extra = extraBytes(st.history) ?? 0;
    const gb = Math.max(1, (measure.usage.bytes + extra) / 1e9);
    const parts = extra > 0 ? `${fmt.bytes(measure.usage.bytes)} of files + ${fromLogs() ? 'up to' : 'about'} ${fmt.bytes(extra)} of old versions` : `${fmt.bytes(measure.usage.bytes)} of files`;
    return { gb, text: `Priced for ${fmt.gb(gb)} (${parts}), including an average of deleted data still billed and one full restore every two years.` };
  }

  function copyAtHome() {
    return h('div', { class: 'suggestion' },
      folderInput('Also keep a copy on a drive at home (optional)', st.copyPath, (v) => { st.copyPath = v; },
        'A folder on an external drive or NAS. Restoring from it is fast and free. It may be unplugged; it catches up when it is back.'));
  }

  // ---- Where to store it
  function where() {
    const box = h('div');
    if (!measure.usage && !measure.error) measure.update(); // whoever skipped the scan still gets the right prices
    const { gb: gbNow, text } = pricedSize();
    const later = h('div', { 'aria-live': 'polite' });
    add(stage, [header('Where should it travel?', text), later, box]);
    if (!measure.usage) {
      listening.push(measure.on(() => {
        if (measure.usage) replace(later, notice('ok', h('p', 'Your folders are measured.'), button('Show prices for their size', () => go(1), 'small')));
      }));
    }
    const body = (data, parity) => post('/api/recommend', { size_gb: gbNow, data, parity, filter: st.filter }, { signal: abort.signal });

    fill(box, async () => {
      const [single, split, types] = await Promise.all([body(1, 0), body(2, 1).catch((e) => ({ error: e.message })), storageTypes()]);
      return { single, split, types };
    }, ({ single, split, types }) => {
      const tabs = h('div');
      const connect = h('div', { class: 'connect' });
      const others = h('div');
      const next = button('Continue to passphrase', () => {
        const missing = formsProblem(st.forms);
        if (missing) return toast(missing, 'bad');
        go(2);
      });
      const best = single.best?.[0];
      if (!best && st.choice === 'recommended') st.choice = 'own';

      function connectPlans(plans, redundancy) {
        st.redundancy = redundancy;
        const taken = [];
        st.forms = plans.map((r) => {
          const name = uniqueName(r.plan.provider, taken);
          taken.push(name);
          return planConnect(r, types, { name });
        });
        replace(connect, h('h2', plans.length > 1 ? 'Connect all three' : 'Connect it'), st.forms.map((f) => f.el));
      }
      function connectOwn(count) {
        st.redundancy = count === 3 ? { data: 2, parity: 1 } : { data: 1, parity: 0 };
        const forms = [];
        const holders = Array.from({ length: count }, (_, i) => ownStorage(types, {
          label: count > 1 ? `Storage ${i + 1} of ${count}` : 'Kind of storage',
          initial: i === 0 ? st.ownType : 'local',
          taken: () => forms.filter((f, j) => f && j !== i).map((f) => f.input().name),
          onForm: (form, type) => { forms[i] = form; if (i === 0) st.ownType = type; },
        }));
        st.forms = forms;
        replace(connect, holders);
      }

      function draw() {
        st.forms = [];
        replace(connect);
        replace(others);
        if (st.choice === 'own') {
          replace(tabs, check('Spread over three of them, so any one can fail', st.spread, (v) => { st.spread = v; draw(); }));
          connectOwn(st.spread ? 3 : 1);
          return;
        }
        if (st.choice === 'spread') {
          if (split.error) { replace(tabs, notice('warn', split.error)); return; }
          const extra = split.monthly_usd - (best?.cost.total_usd ?? 0);
          const restore = [...split.best].map((r) => r.full_restore_usd).sort((a, b) => a - b).slice(0, 2).reduce((a, b) => a + b, 0);
          replace(tabs,
            h('div', { class: 'offer' },
              h('p', { class: 'offer-price' }, h('span', { class: 'big-figure' }, fmt.money(split.monthly_usd)), ' a month'),
              h('p', 'Your backup is cut into pieces across three companies. Any two can rebuild everything, so losing an account, or a company, loses nothing.'),
              manifest([
                ['Extra cost', `${extra >= 0 ? fmt.money(extra) : `${fmt.money(-extra)} less`} a month`, best && `compared with ${planName(best)} alone`],
                ['Full restore', fmt.money(restore)],
                ...split.best.map((r) => [r.plan.provider, `${fmt.money(r.cost.total_usd)}/mo`, r.plan.name]),
              ]),
              h('p', { class: 'muted' }, 'You need three accounts.')));
          connectPlans(split.best, { data: 2, parity: 1 });
          return;
        }
        const pick = st.chosen ? single.ranking.find((r) => r.plan.id === st.chosen.plan.id) || best : best;
        const isBest = pick.plan.id === best.plan.id;
        const table = rankingTable(single.ranking, { chosen: pick.plan.id, onChoose: (r) => { st.chosen = r; draw(); connect.scrollIntoView({ block: 'start' }); connect.querySelector('h3')?.setAttribute('tabindex', '-1'); connect.querySelector('h3')?.focus({ preventScroll: true }); } });
        replace(tabs,
          h('div', { class: 'offer' },
            h('p', { class: 'stamp' }, isBest ? 'Cheapest for you' : 'Your choice'),
            h('h2', planName(pick)),
            h('p', { class: 'offer-price' }, h('span', { class: 'big-figure' }, fmt.money(pick.cost.total_usd)), ` a month for ${fmt.gb(gbNow)}`),
            isBest && single.why && h('p', single.why),
            manifest([
              ['A year', fmt.money(pick.yearly_usd)],
              ['Getting everything back once', fmt.money(pick.full_restore_usd), 'download fees, paid only when you restore'],
              ['First month, while uploading', fmt.money(pick.first_month_upload_usd)],
            ]),
            planFacts(pick.plan).map((t) => h('p', { class: 'muted' }, t)),
            !isBest && button('Back to the cheapest', () => { st.chosen = null; draw(); }, 'link')),
          whatIf({ ownGB: measure.usage ? gbNow : null, filter: st.filter, signal: abort.signal }),
          flatComparison(pick.cost.total_usd, single.references, gbNow));
        replace(others,
          h('h2', 'Other providers'),
          h('div', { class: 'inline-fields' },
            check('Only prices confirmed on the provider’s own page', st.filter.official_only, (v) => { st.filter = { ...st.filter, official_only: v }; go(1); })),
          table,
          h('p', { class: 'muted' }, `List prices as of ${single.catalog_date}, in US dollars.`));
        connectPlans([pick], { data: 1, parity: 0 });
      }

      const chooser = radios('How to store it', [
        best && ['recommended', 'One provider', 'the cheapest by default'],
        ['spread', 'Spread over three', 'survives losing any one'],
        ['own', 'I already have storage', 'drive, server, bucket or rclone remote'],
      ].filter(Boolean), st.choice, (v) => { st.choice = v; draw(); });
      chooser.classList.add('segmented');
      draw();
      return h('div', chooser, tabs, connect, others, copyAtHome(), nav(() => go(0), next));
    }, 'Comparing providers…');
  }

  // ---- Passphrase
  function passphrase() {
    if (!st.suggest) { // came here before the first step had loaded
      const box = h('div'), { signal } = abort;
      add(stage, box);
      fill(box, loadSuggest, () => { if (!signal.aborted) passphrase(); return null; });
      return;
    }
    let first = st.passphrase, second = st.passphrase, understood = false;
    const msg = h('div', { 'aria-live': 'polite' });
    const a = h('input', { type: 'password', autocomplete: 'new-password', value: first, oninput: (e) => { first = e.target.value; judge(); } });
    const b = h('input', { type: 'password', autocomplete: 'new-password', value: second, oninput: (e) => { second = e.target.value; judge(); } });
    const problem = () => {
      const p = first.normalize('NFKC');
      if ([...p].length < 12) return `Use at least 12 characters (${[...p].length} so far).`;
      if (new Set(p).size < 6) return 'It repeats too few characters.';
      if (first !== second) return 'The two entries do not match.';
      return '';
    };
    const judge = () => replace(msg, first && h('p', { class: problem() ? 'muted' : 'good' }, problem() || 'Both entries match.'));
    let suggestion = st.suggest?.passphrase;
    const shown = h('p', { class: 'mono big breakable' }, suggestion);
    const renew = async () => {
      const used = suggestion && first === suggestion;
      suggestion = st.suggest.passphrase = (await post('/api/passphrase', { entropy: st.entropy }, { signal: abort.signal })).passphrase;
      shown.textContent = suggestion;
      if (used) { first = second = a.value = b.value = suggestion; judge(); }
    };
    const pad = randomPad({ done: !!st.entropy, onDone: async (text) => { st.entropy = text; await renew(); } });
    const create = action('Create the backup', async () => {
      const missing = unfinished();
      if (missing) return toast(missing, 'bad');
      if (problem()) return toast(problem(), 'bad');
      if (!understood) return toast('Tick the box to confirm you have stored the passphrase.', 'bad');
      st.passphrase = first;
      st.result = await post('/api/setup', {
        destinations: st.forms.map((f) => f.input()), redundancy: st.redundancy,
        existing: false, passphrase: first, replace: replaceExisting,
        sources: st.sources, excludes: st.excludes, schedule: st.schedule, history: st.history || st.suggest.default_history, ...(st.entropy && { entropy: st.entropy }),
      });
      st.passphrase = st.entropy = '';
      await addHomeCopy();
      await applyImported();
      go(3);
    });
    add(stage, [
      header('Choose the passphrase', 'It seals the backup. You need it to restore on a new computer. The encryption key itself is made for you; the passphrase locks it.'),
      notice('warn', h('p', h('strong', 'Nobody can reset it.'), ' Not us, not your storage provider. If you lose both the passphrase and the recovery key you get next, the backup cannot be opened by anyone.')),
      suggestion && h('div', { class: 'suggestion' },
        h('p', { class: 'help' }, 'Made for you, of ordinary words picked at random:'),
        shown,
        h('div', { class: 'actions' }, button('Use this one', () => { first = second = a.value = b.value = suggestion; a.type = b.type = 'text'; judge(); }, 'small'), action('Make another', renew, 'quiet small')),
        pad.el),
      h('form', { class: 'narrow', onsubmit: (e) => { e.preventDefault(); create.click(); } },
        field('Passphrase', a, 'At least 12 characters. Several unrelated words work well.'),
        field('Type it again', b),
        check('Show what I typed', false, (v) => { a.type = b.type = v ? 'text' : 'password'; }),
        msg,
        check('I have written it down or saved it in a password manager', false, (v) => { understood = v; }),
        h('button', { type: 'submit', class: 'visually-hidden', tabindex: '-1', 'aria-hidden': 'true' }, 'Create')),
      nav(() => go(1), create),
    ]);
  }

  // A copy that cannot be added does not undo the setup.
  // The rest of the settings file: what the steps here do not ask for.
  async function applyImported() {
    if (!imported) return;
    try {
      await applySettings({ ...imported, sources: st.sources, excludes: st.excludes, schedule: st.schedule }, st.fileRules ? ['simple'] : ['simple', 'retention']);
    } catch (e) {
      toast(`Your backup is set up, but the rest of the settings file could not be used: ${e.message}`, 'bad');
    }
  }

  async function addHomeCopy() {
    const path = st.copyPath.trim();
    if (!path) return;
    const name = uniqueName('home-copy', st.forms.map((f) => f.input().name));
    try {
      await post('/api/copies', { name, type: 'local', params: { path }, secrets: {}, secret_keys: [] });
    } catch (e) {
      st.copyError = e.message;
    }
  }
  const copyFailure = () => st.copyError && notice('warn', h('p', h('strong', 'The copy at home was not added.'), ` ${st.copyError} Your backup is set up; add the copy later in Settings.`));

  // ---- Recovery key
  function recovery() {
    const key = st.result?.recovery_key || '';
    const groups = key.split('-');
    const ask = 1 + Math.floor(Math.random() * Math.max(1, groups.length - 1));
    const norm = (v) => v.toUpperCase().replace(/[\s-]/g, '').replace(/O/g, '0').replace(/[IL]/g, '1');
    let typed = '';
    const msg = h('div', { 'aria-live': 'polite' });
    const next = () => {
      if (norm(typed) !== norm(groups[ask])) {
        replace(msg, notice('bad', `That is not group ${ask + 1}. Check your printout or saved file.`));
        return;
      }
      st.result.recovery_key = '';
      app.unguard();
      go(4);
    };
    app.guard('The recovery key cannot be shown again.');
    add(stage, [
      header('Keep this recovery key', 'This is the only time it is shown. It opens the backup if you forget the passphrase. Anyone holding it can read your files, so keep it like a spare house key.'),
      copyFailure(),
      keySheet(st.result),
      h('form', { class: 'narrow no-print', onsubmit: (e) => { e.preventDefault(); next(); } },
        field(`To check you have it, type group ${ask + 1}`, h('input', { type: 'text', autocomplete: 'off', spellcheck: 'false', class: 'mono', oninput: (e) => { typed = e.target.value; } }), 'Four characters. Capitals do not matter.'),
        msg),
      nav(null, button('I have kept it', next)),
    ]);
  }

  // ---- Done
  function finish() {
    app.wizardDone();
    const found = st.result?.snapshots ?? 0;
    // Without this, nothing is backed up any more after the next restart.
    const scheduled = st.schedule.mode !== 'manual';
    let start = scheduled;
    const settle = async () => {
      if (!start) return;
      start = false; // not again if the page is left in another way
      await put('/api/autostart', { enabled: true }).catch((e) => toast(`Stowaway will not start by itself: ${e.message} You can try again in Settings.`, 'bad'));
    };
    add(stage, [
      header(st.existing ? 'Connected' : 'Ready to sail', st.existing
        ? `This computer can now read the backup. It holds ${fmt.plural(found, 'backup point')}.`
        : 'Your storage is connected and the keys are made. The first backup takes the longest; later ones only send what changed.'),
      manifest([
        ['Folders', st.sources.join(', ') || 'none chosen'],
        measure.usage && ['Size', fmt.bytes(measure.usage.bytes)],
        ['Stored with', st.forms.map((f) => f.input().name).join(', ')],
        !st.existing && st.copyPath.trim() && !st.copyError && ['Second copy', st.copyPath.trim()],
      ]),
      copyFailure(),
      scheduled && check('Start Stowaway when I sign in to this computer (Recommended)', true, (v) => { start = v; }, 'Backups only run while Stowaway runs. Without this, they stop when the computer restarts, until you open it again.'),
      h('div', { class: 'wizard-nav' },
        st.existing && action('Browse the files', async () => { await settle(); app.go('#/files'); }, 'quiet'),
        action(st.existing ? 'Back up this computer now' : 'Start the first backup', async () => {
          await settle();
          await post('/api/backup', { force: false });
          app.go('#/');
        }),
        !st.existing && action('Later', async () => { await settle(); app.go('#/'); }, 'quiet')),
    ]);
  }

  // ---- Existing backup
  function whereExisting() {
    const box = h('div');
    add(stage, [header('Where is the backup?', 'Enter the same storage details as on the computer that made it.'), box]);
    fill(box, storageTypes, (types) => {
      const holder = h('div');
      const known = imported?.destinations || [];
      let count = Math.max(1, known.length);
      const forms = st.forms = []; // kept when another step is opened from the top
      st.redundancy = known.length ? { ...imported.redundancy } : { data: 1, parity: 0 };
      const draw = () => {
        forms.length = count;
        replace(holder, Array.from({ length: count }, (_, i) => ownStorage(types, {
          label: count > 1 ? `Storage ${i + 1} of ${count}` : 'Kind of storage',
          initial: known[i]?.type || 's3', given: known[i], mode: 'existing',
          taken: () => forms.filter((f, j) => f && j !== i).map((f) => f.input().name),
          onForm: (form) => { forms[i] = form; },
        })));
      };
      draw();
      const now = `${st.redundancy.data}+${st.redundancy.parity}`;
      const layout = field('How was it stored?', h('select', {
        value: now,
        onchange: (e) => {
          const [d, p] = e.target.value.split('+').map(Number);
          st.redundancy = { data: d, parity: p }; count = d + p; draw();
        },
      }, h('option', { value: '1+0' }, 'In one place'), h('option', { value: '1+1' }, 'Mirrored in two places'), h('option', { value: '2+1' }, 'Spread over three places'),
      !['1+0', '1+1', '2+1'].includes(now) && h('option', { value: now }, `${st.redundancy.data}+${st.redundancy.parity}, as in the settings file`)));
      return h('div', layout, holder, nav(() => { if (existing && onStart) return onStart(); st.existing = false; st.history = ''; st.redundancy = { data: 1, parity: 0 }; st.forms = []; go(0); }, button('Continue', () => {
        const missing = formsProblem(forms);
        if (missing) return toast(missing, 'bad');
        go(1);
      })));
    });
  }

  function unlock() {
    const holder = h('div');
    const draw = () => {
      const isPass = st.unlockWith === 'passphrase';
      replace(holder, field(isPass ? 'Passphrase' : 'Recovery key', h('input', {
        type: isPass ? 'password' : 'text', autocomplete: isPass ? 'current-password' : 'off', spellcheck: 'false',
        value: isPass ? st.passphrase : st.recoveryInput,
        oninput: (e) => { if (isPass) st.passphrase = e.target.value; else st.recoveryInput = e.target.value; },
      })));
    };
    draw();
    const next = () => {
      if (!(st.unlockWith === 'passphrase' ? st.passphrase : st.recoveryInput)) return toast('Enter it to continue.', 'bad');
      go(2);
    };
    add(stage, [
      header('Unlock it', 'The secret is used on this computer only.'),
      h('form', { class: 'narrow', onsubmit: (e) => { e.preventDefault(); next(); } },
        radios('Open with', [['passphrase', 'Passphrase'], ['recovery', 'Recovery key']], st.unlockWith, (v) => { st.unlockWith = v; draw(); }),
        holder),
      nav(() => go(0), button('Continue', next)),
    ]);
  }

  function thisComputer() {
    const box = h('div');
    add(stage, [header('What should this computer back up?', 'This can differ from the other computer.'), box,
      nav(() => go(1), action('Connect', async () => {
        const isPass = st.unlockWith === 'passphrase';
        const missing = unfinished() || (!(isPass ? st.passphrase : st.recoveryInput) && 'Enter the passphrase or the recovery key first (step 2).');
        if (missing) return toast(missing, 'bad');
        st.result = await post('/api/setup', {
          destinations: st.forms.map((f) => f.input()), redundancy: st.redundancy, existing: true, replace: replaceExisting,
          passphrase: isPass ? st.passphrase : '', recovery_key: isPass ? '' : st.recoveryInput,
          sources: st.sources, excludes: st.excludes, schedule: st.schedule, history: st.history || 'forever',
        });
        st.passphrase = st.recoveryInput = '';
        await applyImported();
        go(3);
      }))]);
    fill(box, loadSuggest, selectionForm);
  }

  go(0);
  return () => { abort.abort(); measure.stop(); app.unguard?.(); };
}
