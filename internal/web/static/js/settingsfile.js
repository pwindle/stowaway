// Saving the settings to a file, and taking them over from one.
import { h } from './dom.js';
import { get, post, put } from './api.js';
import * as fmt from './format.js';
import { confirmDialog, toast } from './ui.js';

// What a file may change on a computer that is set up. The storage is not in it.
const PARTS = [
  ['sources', 'the folders to back up'], ['excludes', 'what is left out'], ['no_default_excludes', 'the built-in exclusions'],
  ['include_cloud_files', 'online-only cloud files'], ['schedule', 'when backups run'], ['limits', 'the speed limits'],
  ['retention', 'how long old versions are kept'], ['trash_days', 'the grace period for deleted data'], ['append_only', 'whether this computer may delete old versions'],
  ['verify_days', 'how often a sample is checked'], ['verify_mb', 'the size of that sample'], ['rehash_days', 'how often every file is read again'],
  ['price_watch', 'the price watch'], ['monthly_budget_usd', 'the budget warning'], ['notify', 'where messages go'], ['updates', 'how updates are installed'], ['simple', 'the simple view'],
];
const plain = (v) => JSON.stringify(v && typeof v === 'object' && !Array.isArray(v) ? Object.fromEntries(Object.entries(v).filter(([, x]) => x).sort(([a], [b]) => (a < b ? -1 : 1))) : v?.length === 0 ? null : v || null);
export const changes = (now, next) => PARTS.filter(([k]) => plain(now[k]) !== plain(next[k]));

export function saveText(name, text, type = 'text/plain') {
  const url = URL.createObjectURL(new Blob([text], { type }));
  h('a', { href: url, download: name }).click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export async function exportSettings() {
  const file = await get('/api/settings-file');
  saveText(`stowaway-settings-${fmt.dayKey(Date.now())}.json`, JSON.stringify(file, null, 2), 'application/json');
  toast('Saved. Your passphrase, passwords and access keys are not in the file.');
}

// Asks for a file and has it checked. Resolves to { settings, missing } or null.
export function openSettings() {
  return new Promise((resolve, reject) => {
    const input = h('input', { type: 'file', accept: '.json,application/json', onchange: async () => {
      const file = input.files?.[0];
      if (!file) return resolve(null);
      try {
        if (file.size > 1e6) throw new Error('This is not a settings file of Stowaway.');
        const parsed = JSON.parse(await file.text().catch(() => ''));
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new SyntaxError();
        resolve(await post('/api/settings-file', parsed));
      } catch (e) { reject(e instanceof SyntaxError ? new Error('This is not a settings file of Stowaway.') : e); }
    }, oncancel: () => resolve(null) });
    input.click();
  });
}

// Puts the settings of a file into the configuration of this computer.
export async function applySettings(settings, skip = []) {
  const now = await get('/api/config');
  for (const [k] of PARTS) if (!skip.includes(k)) now[k] = settings[k];
  await put('/api/config', now);
}

// For a computer that is set up: says what would change, and asks first.
export async function importSettings() {
  const read = await openSettings();
  if (!read) return false;
  const now = await get('/api/config'), next = read.settings, list = changes(now, next);
  if (!list.length) { toast('Your settings are already the same as in this file.'); return false; }
  const words = [`This changes ${new Intl.ListFormat('en').format(list.map(([, name]) => name))}. Where your backup is stored stays as it is.`];
  if (read.missing.length) words.push(`This computer does not have: ${read.missing.join(', ')}.`);
  if (plain(now.notify?.url) !== plain(next.notify?.url) && next.notify?.url) words.push(`Messages would be sent to ${next.notify.url}.`);
  let danger = false;
  if (!next.append_only && list.some(([k]) => k === 'retention' || k === 'append_only')) {
    const p = await post('/api/retention/preview', next.retention).catch(() => null);
    if (!p) { danger = true; words.push('The backup cannot be reached now, so it is not known how many old versions this deletes.'); }
    else if (p.remove) { danger = true; words.push(`The next cleanup would delete ${fmt.plural(p.remove, 'backup point')}.`); }
  }
  if (!(await confirmDialog('Use these settings?', words.join(' '), 'Use them', danger ? 'danger' : ''))) return false;
  await applySettings(next);
  toast('The settings are in use now.');
  return true;
}
