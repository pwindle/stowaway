// Everything that can change after setup.
import { h, replace } from '../dom.js';
import { get, post, put, del, q } from '../api.js';
import * as fmt from '../format.js';
import { button, action, field, check, radios, notice, manifest, section, fill, modal, pickFolder, confirmDialog, empty, toast } from '../ui.js';
import { storageTypes } from '../storage.js';
import { replaceDialog } from '../replace.js';
import { measurement, spaceView } from '../selection.js';
import { historyView, takeOut } from '../history.js';
import { copyRow, syncCopy, addCopyDialog } from '../copies.js';
import { scheduleEditor, historyName } from './setup.js';
import { updatesView } from '../updates.js';
import { kitDialog } from '../kit.js';
import { exportSettings, importSettings } from '../settingsfile.js';

const DAY = 864e11; // nanoseconds
const RULES = ['within_ns', 'last', 'hourly', 'daily', 'weekly', 'monthly', 'yearly'];
const samePolicy = (a, b) => RULES.every((k) => (a[k] || 0) === (b[k] || 0));

export function settingsView(root, app, [anchor, target]) {
  const holder = h('div'), keys = h('div'), auto = h('div');
  replace(root, h('h1', 'Settings'), holder);

  let stopMeasuring = () => {}, stopUpdates = () => {};
  fill(holder, () => Promise.all([get('/api/config'), storageTypes(), get('/api/suggest').catch(() => ({}))]), ([cfg, types, suggest]) => {
    cfg.sources ||= []; cfg.excludes ||= []; cfg.retention ||= {}; cfg.limits ||= {}; cfg.schedule ||= { mode: 'manual' }; cfg.notify ||= { desktop: true }; cfg.redundancy ||= { data: 1, parity: 0 };
    // Each section saves what it shows and nothing else: an edit further up that
    // was tried and forgotten must not slip in.
    const save = (label, keys, ask, after) => h('div', { class: 'actions' }, action(label, async () => {
      if (ask && !(await ask())) return;
      const now = await get('/api/config'), before = { ...now };
      for (const k of keys) now[k] = cfg[k];
      await put('/api/config', now);
      toast('Saved.');
      after?.(before);
    }));
    const number = (label, value, set, help, step = 1) => {
      const input = h('input', { type: 'number', min: 0, step, inputmode: 'decimal', value: value || 0, oninput: (e) => set(Math.max(0, Number(e.target.value) || 0)) });
      const el = field(label, input, help);
      el.input = input;
      return el;
    };

    const measure = measurement(() => ({ sources: cfg.sources, excludes: cfg.excludes }));
    stopMeasuring = () => measure.stop();
    const space = spaceView(measure, { excludes: () => cfg.excludes, setExcludes: (next) => { cfg.excludes = next; }, groups: suggest.exclude_groups, canFast: suggest.fast_scan, onDemand: true });
    const sources = h('ul', { class: 'paths' });
    const drawSources = () => replace(sources, cfg.sources.length ? cfg.sources.map((p) => h('li', h('span', { class: 'path' }, p),
      button('Remove', () => { cfg.sources = cfg.sources.filter((x) => x !== p); drawSources(); space.changed(); }, 'link', { 'aria-label': `Remove ${p}` })))
      : h('li', { class: 'muted' }, 'No folders. Nothing will be backed up.'));
    drawSources();

    const r = cfg.retention;
    const words = h('p', { class: 'plainwords', 'aria-live': 'polite' });
    const describe = () => {
      const parts = [
        r.within_ns && `everything from the last ${fmt.plural(Math.round(r.within_ns / DAY), 'day')}`,
        r.daily && `one a day for ${fmt.plural(r.daily, 'day')}`,
        r.weekly && `one a week for ${fmt.plural(r.weekly, 'week')}`,
        r.monthly && `one a month for ${fmt.plural(r.monthly, 'month')}`,
        r.yearly && `one a year for ${fmt.plural(r.yearly, 'year')}`,
        r.last && (r.last === 1 ? 'the newest backup' : `the last ${fmt.num(r.last)} backups`),
        r.hourly && `one an hour for ${fmt.plural(r.hourly, 'hour')}`,
      ].filter(Boolean);
      words.textContent = cfg.append_only ? 'This computer never deletes old versions.'
        : parts.length ? `Kept: ${parts.join(', ')}. The newest backup is always kept.`
          : 'All versions are kept forever. Storage grows without limit.';
    };
    const fields = [], presets = h('div');
    const keep = (label, key, scale = 1) => {
      const el = number(label, Math.round((r[key] || 0) / scale), (v) => { r[key] = Math.round(v) * scale; describe(); drawPresets(); });
      fields.push([el.input, key, scale]);
      return el;
    };
    function applyPreset(policy) {
      for (const k of RULES) delete r[k];
      Object.assign(r, Object.fromEntries(RULES.filter((k) => policy[k]).map((k) => [k, policy[k]])));
      for (const [input, key, scale] of fields) input.value = Math.round((r[key] || 0) / scale);
      describe();
    }
    function drawPresets() {
      const choices = suggest.history || [];
      if (!choices.length) return;
      const current = choices.find((c) => samePolicy(c.policy, r))?.id || '';
      replace(presets, radios('Usual choices', choices.map((c) => [c.id, historyName(c, suggest.default_history), c.help]), current, (id) => applyPreset(choices.find((c) => c.id === id).policy)));
    }
    describe();
    // A shorter history deletes versions, so say how many first.
    async function agreeToForget() {
      if (cfg.append_only) return true;
      const p = await post('/api/retention/preview', r).catch(() => null);
      if (!p) return confirmDialog('Save without a preview?', 'The backup cannot be reached now, so it is not known how many old versions this deletes.', 'Save');
      if (!p.remove) return true;
      return confirmDialog(`Delete ${fmt.plural(p.remove, 'backup point')}?`,
        `With this setting the next cleanup deletes ${fmt.num(p.remove)} of ${fmt.num(p.remove + p.keep)} points. The oldest one left is from ${fmt.dateTime(p.oldest)}. For ${fmt.plural(cfg.trash_days || p.undo_days, 'day')} after that you can bring them back under Files.${p.others ? ' Backups of other computers are not touched.' : ''}`,
        'Save', 'danger');
    }

    const url = h('input', { type: 'url', spellcheck: 'false', autocomplete: 'off', placeholder: 'https://ntfy.sh/your-secret-topic', value: cfg.notify.url || '', oninput: (e) => { cfg.notify.url = e.target.value.trim(); } });
    const notifications = section('Notifications',
      h('p', 'Stowaway works silently. You get a message only when something is really wrong, for example when there has been no good backup for days or the backup is damaged, and again once a week while it lasts. What is sent to an address only says what kind of problem it is and on which computer.'),
      check('Show a notification on this computer', cfg.notify.desktop, (v) => { cfg.notify.desktop = v; }),
      field('Also send to an address (optional)', url, 'It receives the message as plain text. ntfy.sh works, for example https://ntfy.sh/your-secret-topic. Pick a topic nobody can guess.'),
      h('div', { class: 'actions' },
        action('Send a test', async () => {
          await post('/api/notify/test', { desktop: !!cfg.notify.desktop, url: cfg.notify.url || '' });
          toast('Test sent.');
        }, 'quiet')),
      save('Save notifications', ['notify']));
    notifications.id = 'notifications';

    const redundant = cfg.redundancy.parity > 0;
    const replaceOne = (name) => replaceDialog({ destinations: cfg.destinations.map((d) => d.name), redundancy: cfg.redundancy }, name, (job) => {
      if (job.state === 'done') app.go('#/');
    });
    const destinations = section('Storage',
      h('ul', { class: 'paths' }, cfg.destinations.map((d) => {
        const type = types.find((t) => t.name === d.type);
        return h('li', h('span', h('strong', d.name), h('span', { class: 'sub' }, [type?.title || d.type, d.params?.bucket || d.params?.path || d.params?.remote].filter(Boolean).join(' · '))),
          h('span', { class: 'actions' },
            d.secret_keys?.length > 0 && type && button('Update sign-in details', () => credentials(d, type), 'small quiet'),
            redundant && button('Replace…', () => replaceOne(d.name), 'small quiet', { 'aria-label': `Replace ${d.name}` })));
      })),
      !cfg.simple && !cfg.restore_only && h('p', { class: 'muted' }, 'To change provider, use ', h('a', { href: '#/cost' }, 'Move on the Cost page'), '. It copies your history across.'));
    destinations.id = 'storage';

    // Old backups keep what is left out from now on, and it costs until they go.
    const old = h('div', { 'aria-live': 'polite' });
    const offerOld = (before) => {
      const added = cfg.excludes.filter((p) => !(before.excludes || []).includes(p) && !p.startsWith('!'));
      const pats = [...added, ...cfg.excludes.filter((p) => p.startsWith('!'))];
      if (!added.length || cfg.append_only) return replace(old);
      replace(old, notice('', h('p', 'New backups leave this out. The ones you already have still hold it, and it takes space until they are deleted.'),
        h('div', { class: 'actions' }, action('Take it out of the old backups too…', async () => { if (await takeOut(pats)) replace(old); }, 'small'))));
    };

    const folders = section('What to back up',
      sources,
      button('Add a folder', async () => {
        const p = await pickFolder();
        if (p && !cfg.sources.includes(p)) { cfg.sources.push(p); drawSources(); space.changed(); }
      }, 'quiet small'),
      !cfg.simple && [space.el,
      check('Skip the built-in exclusions (caches, temporary files)', cfg.no_default_excludes, (v) => { cfg.no_default_excludes = v; }),
      check('Also download and back up online-only cloud files', cfg.include_cloud_files, (v) => { cfg.include_cloud_files = v; }, 'OneDrive and similar. This can fill your disk and use a lot of data.')],
      save('Save folders', ['sources', 'excludes', 'no_default_excludes', 'include_cloud_files'], null, offerOld), old);
    folders.id = 'folders';

    const copyList = h('ul', { class: 'paths' });
    // Only the copies are taken over, so that unsaved edits stay.
    const reloadCopies = async () => {
      cfg.copies = (await get('/api/config')).copies || [];
      await app.refresh?.();
      drawCopies();
    };
    const start = async (name, verify) => {
      await syncCopy(name, verify);
      toast('Started. It shows under Activity.');
    };
    function copyButtons(d) {
      const type = types.find((t) => t.name === d.type);
      return [
        action('Bring up to date', () => start(d.name, false), 'small quiet', { 'aria-label': `Bring ${d.name} up to date` }),
        action('Read everything and repair', async () => {
          if (d.type !== 'local' && !(await confirmDialog('Read the whole copy?', 'Everything in it is downloaded and checked. Your provider may charge for the download.', 'Read everything'))) return;
          await start(d.name, true);
        }, 'small quiet', { 'aria-label': `Read everything and repair ${d.name}` }),
        action('Remove', async () => {
          if (!(await confirmDialog(`Remove the copy “${d.name}”?`, `Stowaway stops keeping it up to date. Nothing is deleted there${type ? ` (${type.title})` : ''}.`, 'Remove'))) return;
          await del(`/api/copies/${encodeURIComponent(d.name)}`);
          toast('Removed. The files there are still there.');
          await reloadCopies();
        }, 'small quiet', { 'aria-label': `Remove ${d.name}` }),
      ];
    }
    function drawCopies() {
      const states = app.status?.copies || [];
      const list = cfg.copies || [];
      replace(copyList, list.length ? list.map((d) => copyRow(states.find((c) => c.name === d.name) || d, copyButtons(d)))
        : h('li', { class: 'muted' }, 'No second copy yet.'));
    }
    drawCopies();
    drawPresets();
    const copies = section('Second copies',
      h('p', 'For extra safety: a complete extra backup somewhere else, such as a drive at home or another provider. You can have several. Each is checked and repaired by itself, and you can restore from any of them if the main backup is damaged or its provider fails.'),
      h('p', { class: 'help' }, 'Most people do not need more than one. Storage providers already keep spare pieces of everything against broken disks. A copy protects against what they cannot: a closed account, a deleted bucket, or a provider that goes away. A copy at a provider costs about as much again as the main backup.'),
      copyList,
      button('Add a copy', () => addCopyDialog([...cfg.destinations, ...(cfg.copies || [])].map((d) => d.name), () => reloadCopies().catch((e) => toast(e.message, 'bad'))), 'quiet'));
    copies.id = 'copies';

    loadKeys();
    loadAutostart();
    const updates = updatesView(cfg, save);
    stopUpdates = updates.stop;
    // #/settings/signin/<name> opens the sign-in details of that destination.
    const wanted = anchor === 'signin' && cfg.destinations.find((d) => d.name === decodeURIComponent(target || ''));
    const wantedType = wanted && types.find((t) => t.name === wanted.type);
    const goal = anchor === 'signin' ? 'storage' : anchor;
    if (goal) {
      requestAnimationFrame(() => {
        document.getElementById(goal)?.scrollIntoView();
        if (wantedType) credentials(wanted, wantedType);
      });
    }

    const view = (simple, label, cls) => action(label, async () => {
      await put('/api/config', { ...(await get('/api/config')), simple });
      await app.refresh();
      app.go(location.hash);
    }, cls);
    const file = section('Settings file',
      h('p', 'Save all settings to a file, to keep them or to use them on another computer. The file does not hold your passphrase, passwords, or access keys. It does name your folders, where the backup is, and where messages go, so do not make it public.'),
      h('div', { class: 'actions' },
        action('Save settings to a file', exportSettings, 'quiet'),
        action('Use settings from a file…', async () => { if (await importSettings()) { await app.refresh(); app.go(location.hash); } }, 'quiet')));
    const kit = section('Recovery kit',
      h('p', 'If this computer is lost, the kit says where your backup is. With it and your passphrase, any computer can get your files back. Keep it somewhere else.'),
      h('div', { class: 'actions' }, button('Make a recovery kit', kitDialog, 'quiet')));
    if (cfg.restore_only) {
      return h('div',
        section('This computer', h('p', 'It only gets files back, and changes nothing in the backup.'),
          h('div', { class: 'actions' }, button('Back up this computer, too…', () => app.go('#/setup'), 'quiet'))),
        destinations, section('Updates', updates));
    }
    if (cfg.simple && !goal) {
      return h('div',
        folders,
        section('Starting by itself', auto),
        destinations,
        kit,
        section('Updates', updates),
        section('More settings',
          h('p', 'You see the simple view, with only what most people need. Everything else works by itself with good choices.'),
          h('div', { class: 'actions' }, view(false, 'Show all settings', 'quiet'))));
    }
    return h('div',
      folders,
      section('Schedule and speed',
        scheduleEditor(cfg.schedule),
        h('div', { class: 'inline-fields' },
          number('Upload limit, KB per second', cfg.limits.upload_kbps, (v) => { cfg.limits.upload_kbps = v; }, '0 means no limit.'),
          number('Download limit, KB per second', cfg.limits.download_kbps, (v) => { cfg.limits.download_kbps = v; }, '0 means no limit.')),
        save('Save schedule', ['schedule', 'limits']), auto),
      section('How long old versions are kept',
        words, presets,
        h('div', { class: 'grid-fields' },
          keep('Keep everything, days', 'within_ns', DAY), keep('Daily, days', 'daily'), keep('Weekly, weeks', 'weekly'),
          keep('Monthly, months', 'monthly'), keep('Yearly, years', 'yearly')),
        number('Grace period before deleted data is really gone, days', cfg.trash_days, (v) => { cfg.trash_days = v; }),
        check('Never delete from this computer', cfg.append_only, (v) => { cfg.append_only = v; describe(); },
          'Protects old versions against mistakes on this computer. It does not protect them against someone who controls this computer: for that, use your provider’s object lock, or a key that cannot delete. Storage keeps growing.'),
        save('Save retention', ['retention', 'trash_days', 'append_only'], agreeToForget),
        historyView()),
      section('Checks and alerts',
        h('div', { class: 'grid-fields' },
          number('Verify a sample every, days', cfg.verify_days, (v) => { cfg.verify_days = v; }, '0 means never.'),
          number('Sample size, MB', cfg.verify_mb, (v) => { cfg.verify_mb = v; }),
          number('Re-read every file every, days', cfg.rehash_days, (v) => { cfg.rehash_days = v; }, 'Catches changes that keep the same date. 0 means never.'),
          number('Warn above, dollars a month', cfg.monthly_budget_usd, (v) => { cfg.monthly_budget_usd = v; }, '0 means no warning.', 0.5)),
        check('Tell me when another provider becomes clearly cheaper', cfg.price_watch, (v) => { cfg.price_watch = v; }),
        save('Save checks', ['verify_days', 'verify_mb', 'rehash_days', 'monthly_budget_usd', 'price_watch'])),
      notifications,
      destinations,
      copies,
      kit,
      section('Updates', updates),
      section('Keys', h('p', 'Each of these can open the backup on its own.'), keys),
      file,
      section('Simple view',
        h('p', 'Shows only what most people need. Your settings stay as they are, and you can come back at any time.'),
        h('div', { class: 'actions' }, view(!cfg.simple, cfg.simple ? 'Show all settings' : 'Use the simple view', 'quiet'))));
  });

  function loadAutostart() {
    fill(auto, () => get('/api/autostart'), (r) => check('Start Stowaway when I sign in to this computer', r.enabled, async (v) => {
      try { await put('/api/autostart', { enabled: v }); toast(v ? 'It will start when you sign in.' : 'It will not start by itself. Scheduled backups only run while it is open.'); }
      catch (e) { toast(e.message, 'bad'); loadAutostart(); }
    }));
  }

  function loadKeys() {
    fill(keys, () => get('/api/keys'), (list) => h('div',
      list.some((k) => k.damaged) && notice('bad', 'A damaged key no longer opens the backup. Remove it, then add a new one.'),
      list.length ? h('table', { class: 'data stack' },
        h('thead', h('tr', ['Name', 'Kind', 'Created'].map((t) => h('th', { scope: 'col' }, t)), h('th', h('span', { class: 'visually-hidden' }, 'Action')))),
        h('tbody', list.map((k) => h('tr',
          h('th', { scope: 'row' }, k.label || 'unnamed', k.damaged && h('span', { class: 'tag failed' }, 'damaged'),
            k.current && h('span', { class: 'sub' }, 'in use now, so it cannot be revoked')),
          h('td', { 'data-label': 'Kind' }, { passphrase: 'Passphrase', recovery: 'Recovery key', device: 'This computer’s key' }[k.kind] || k.kind),
          h('td', { 'data-label': 'Created' }, fmt.dateTime(k.created)),
          h('td', { class: 'num' }, button(k.damaged ? 'Remove' : 'Revoke', async () => {
            if (!(await confirmDialog(k.damaged ? 'Remove this damaged key?' : 'Revoke this key?', k.damaged ? `“${k.label || k.kind}” does not open the backup any more. Add a new key afterwards.` : `“${k.label || k.kind}” will no longer open the backup. Copies of it become useless.`, k.damaged ? 'Remove' : 'Revoke', 'danger'))) return;
            try { await del(`/api/keys/${encodeURIComponent(k.id)}`); toast(k.damaged ? 'Key removed.' : 'Key revoked.'); loadKeys(); } catch (e) { toast(e.message, 'bad'); }
          }, 'small quiet', { disabled: k.current, 'aria-label': `${k.damaged ? 'Remove' : 'Revoke'} ${k.label || k.kind}` })))))) : empty('No keys listed', 'The key list could not be read.'),
      h('div', { class: 'actions' },
        button('Add a passphrase', addPassphrase, 'quiet'),
        action('New recovery key', async () => {
          if (!(await confirmDialog('Make a new recovery key?', 'You will see it once. Older recovery keys keep working until you revoke them.', 'Make it'))) return;
          const r = await post('/api/keys', { kind: 'recovery' });
          showKey(r.recovery_key);
          loadKeys();
        }, 'quiet'))));
  }

  function showKey(key) {
    const d = modal('Your new recovery key', (close) => [
      h('p', 'This is shown once. Print it or write it down, then keep it away from this computer.'),
      h('div', { class: 'keycard' }, h('ol', { class: 'keygroups' }, key.split('-').map((g) => h('li', g)))),
      h('div', { class: 'actions' }, button('Print', () => window.print(), 'quiet'), button('I have kept it', close)),
    ], { wide: true });
    d.classList.add('printable');
    d.addEventListener('cancel', (e) => e.preventDefault());
  }

  function addPassphrase() {
    let label = '', a = '', b = '';
    modal('Add a passphrase', (close) => {
      const input = (set, type = 'password') => h('input', { type, autocomplete: type === 'password' ? 'new-password' : 'off', oninput: (e) => set(e.target.value) });
      const submit = action('Add', async () => {
        if (a.length < 12) return toast('Use at least 12 characters.', 'bad');
        if (a !== b) return toast('The two entries do not match.', 'bad');
        await post('/api/keys', { kind: 'passphrase', label: label.trim() || 'extra passphrase', passphrase: a });
        close(); toast('Passphrase added.'); loadKeys();
      });
      return h('form', { onsubmit: (e) => { e.preventDefault(); submit.click(); } },
        field('Name, to recognise it later', input((v) => { label = v; }, 'text')),
        field('Passphrase', input((v) => { a = v; }), 'At least 12 characters.'),
        field('Type it again', input((v) => { b = v; })),
        h('button', { type: 'submit', class: 'visually-hidden', tabindex: '-1', 'aria-hidden': 'true' }, 'Add'),
        h('div', { class: 'actions' }, submit, button('Cancel', close, 'quiet')));
    });
  }

  function credentials(d, type) {
    const secrets = {};
    modal(`Sign-in details for ${d.name}`, (close) => {
      const fields = type.fields.filter((f) => f.secret);
      const submit = action('Test and save', async () => {
        const filled = Object.fromEntries(Object.entries(secrets).filter(([, v]) => v));
        if (!Object.keys(filled).length) return toast('Enter the new details.', 'bad');
        await put(`/api/destinations/${encodeURIComponent(d.name)}/secrets`, { secrets: filled });
        close(); toast('New details saved and tested.');
      });
      return h('form', { onsubmit: (e) => { e.preventDefault(); submit.click(); } },
        h('p', 'The old details are never shown. Enter the new ones; they are tested before they replace the old.'),
        fields.map((f) => field(f.required ? f.label : `${f.label} (optional)`,
          f.key === 'private_key' || f.key === 'config'
            ? h('textarea', { rows: 4, spellcheck: 'false', oninput: (e) => { secrets[f.key] = e.target.value; } })
            : h('input', { type: 'password', autocomplete: 'new-password', oninput: (e) => { secrets[f.key] = e.target.value; } }), f.help)),
        h('button', { type: 'submit', class: 'visually-hidden', tabindex: '-1', 'aria-hidden': 'true' }, 'Save'),
        h('div', { class: 'actions' }, submit, button('Cancel', close, 'quiet')));
    });
  }

  return () => { stopMeasuring(); stopUpdates(); };
}
