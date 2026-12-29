// Development stand-in for `stowaway serve`: serves static/ with the same
// Content-Security-Policy and answers the API with made-up data.
//   node mock.mjs                      STATE=healthy PORT=7990
//   http://127.0.0.1:7990/?state=unconfigured|healthy|running|problems|redundant|copies|unknown|never|locked|tidy|restore
// tidy is healthy without the deliberately awkward data, for the pictures in the README (shots.mjs).
// ?state= also signs in: it sets the session cookie and hands over the key, as
// `stowaway ui` does with its single-use link (printed at start). The API then
// enforces the same rules as the real server; see docs/HTTP_API.md "Security".
// Destination tests: a bucket, folder or host containing "bad" fails, one
// containing "old" already holds a backup. SFTP asks to confirm a host key.
import { createServer } from 'node:http';
import { readFile } from 'node:fs/promises';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join, normalize, extname, sep } from 'node:path';
import { randomBytes } from 'node:crypto';

const here = dirname(fileURLToPath(import.meta.url));
const root = join(here, '..', 'static');
const catalog = JSON.parse(readFileSync(join(here, '..', '..', 'pricing', 'catalog.json'), 'utf8'));
const PORT = Number(process.env.PORT || 7990);
const now = () => Date.now();
const iso = (ms) => new Date(ms).toISOString();
const hex = (n) => randomBytes(n).toString('hex');
const HOUR = 36e5, DAY = 24 * HOUR;

// ---------- pricing, a simplification of internal/pricing
function estimate(p, gbStored, restoreGB, churnGB) {
  let storage, early = 0;
  if (p.tiers) {
    const t = p.tiers.find((x) => gbStored <= x.capacity_gb);
    if (!t) return { error: `${p.id}: ${Math.round(gbStored)} GB exceeds the largest tier` };
    storage = t.monthly_usd;
  } else {
    const per = p.storage_usd_per_tb_month / 1000;
    const inc = p.billing_increment_gb || 0;
    const billed = Math.max(0, (inc ? Math.ceil(gbStored / inc) * inc : gbStored) - (p.free_storage_gb || 0));
    storage = (p.base_monthly_usd || 0) + billed * per;
    early = churnGB * ((p.min_retention_days || 0) / 30 / 2) * per;
  }
  const free = Math.max(p.free_egress_gb || 0, (p.free_egress_multiple || 0) * gbStored);
  const over = p.unlimited_free_egress ? 0 : Math.max(0, restoreGB - free);
  if (over > 1e-9 && p.egress_hard_cap) return { error: 'restores exceed its fair-use download limit' };
  const egress = over * (p.egress_usd_per_gb || 0);
  const retrieval = restoreGB * (p.retrieval_usd_per_gb || 0);
  const req = (churnGB * 1000 / 64) * (p.put_usd_per_1000 || 0) / 1000;
  const sum = storage + early + egress + retrieval + req;
  const top = Math.max(0, (p.min_monthly_usd || 0) - sum);
  return { storage_usd: storage, egress_usd: egress, retrieval_usd: retrieval, request_usd: req, early_delete_usd: early, minimum_top_up_usd: top, total_usd: sum + top, billed_gb: gbStored };
}
function price(p, size, filter = {}) {
  let excluded = p.unsupported || (p.requires_thaw && !filter.include_thaw ? 'needs a restore (thaw) step before data can be read' : '')
    || (p.risk && !filter.include_risky ? `not chosen by default: ${p.risk}` : '')
    || (filter.official_only && p.confidence !== 'official' ? 'price not verified on the provider\u2019s own page' : '');
  const cost = estimate(p, size, size / 24, size * 0.05);
  if (cost.error) return { plan: p, cost: estimate({ ...p, tiers: null, storage_usd_per_tb_month: 0 }, 0, 0, 0), yearly_usd: 0, first_month_upload_usd: 0, full_restore_usd: 0, excluded: excluded || cost.error };
  const full = estimate(p, size, size, 0);
  return { plan: p, cost, yearly_usd: cost.total_usd * 12, first_month_upload_usd: cost.total_usd,
    full_restore_usd: full.error ? 0 : full.egress_usd + full.retrieval_usd, ...(excluded ? { excluded } : {}) };
}
const rank = (size, filter) => catalog.plans.map((p) => price(p, size, filter)).sort((a, b) =>
  !a.excluded !== !b.excluded ? (a.excluded ? 1 : -1) : a.excluded ? a.plan.id.localeCompare(b.plan.id) : a.cost.total_usd - b.cost.total_usd);
function recommend({ size_gb = 1, data = 1, parity = 0, filter = {} }) {
  const n = data + parity, seen = new Set(), best = [];
  for (const r of rank(size_gb / data, filter)) {
    if (best.length === n || r.excluded) break;
    if (!seen.has(r.plan.provider)) { seen.add(r.plan.provider); best.push(r); }
  }
  const monthly = best.reduce((a, r) => a + r.cost.total_usd, 0);
  return { size_gb, best, monthly_usd: monthly, ranking: rank(size_gb / data, filter), references: catalog.references, catalog_date: catalog.updated,
    why: n === 1 && best[0] ? `${best[0].plan.provider} has the lowest monthly total for this size once download fees, minimum charges and early deletion are counted.` : 'The three cheapest providers from different companies.' };
}

// ---------- fake file system inside snapshots
const tree = new Map(); // dir path -> entries
const entry = (dir, name, type, size, age) => ({ name, path: `${dir === '/' ? '' : dir}/${name}`, type, size, mod_time: iso(now() - age), mode: 420 });
function mkdir(path, files) {
  tree.set(path, files.map(([name, size, age = 3 * DAY, extra]) => ({ ...entry(path, name, size === null ? 'dir' : 'file', size || 0, age), ...extra })));
}
mkdir('/', [['C', null]]);
mkdir('/C', [['Users', null]]);
mkdir('/C/Users', [['alex', null]]);
mkdir('/C/Users/alex', [['Documents', null], ['Pictures', null], ['Desktop', null]]);
mkdir('/C/Users/alex/Desktop', [['todo.txt', 812, HOUR]]);
const documents = [['Taxes', null], ['Recipes', null], ['lease agreement (signed).pdf', 482113, 90 * DAY], ['budget 2026.xlsx', 39120, 2 * HOUR],
  ['<img src=x onerror=alert(1)> "quoted" & odd.txt', 14, 5 * DAY], ['a very long file name that goes on and on to see what happens to the layout when it does not fit anywhere at all, final v7 (2).docx', 120400, 9 * DAY],
  ['mailbox-export.pst', 2.41e9, 30 * DAY, { stale: true }], ['notes.md', 5300, HOUR]];
mkdir('/C/Users/alex/Documents/Taxes', [['2024 return.pdf', 1.2e6, 600 * DAY], ['2025 return.pdf', 1.4e6, 250 * DAY]]);
mkdir('/C/Users/alex/Documents/Recipes', [['bread.md', 2100, 40 * DAY]]);
mkdir('/C/Users/alex/Pictures', [['2025', null], ['Camera roll', null]]);
mkdir('/C/Users/alex/Pictures/2025', [['harbour.jpg', 4.8e6, 200 * DAY]]);
mkdir('/C/Users/alex/Pictures/Camera roll', Array.from({ length: 6000 }, (_, i) => [`IMG_${String(i + 1).padStart(5, '0')}.jpg`, 2e6 + (i * 7919 % 4000) * 1000, i * HOUR]));

// ---------- what takes the space, history and second copies
const groups = [
  ['games', 'Installed games', 'Steam, Epic, GOG and similar. The stores download them again.', 1.62e11, 41000],
  ['ai_models', 'AI models', 'Model files that can be downloaded again.', 4.8e10, 36],
  ['blockchain', 'Blockchain data', 'Chain databases that can be made again.', 0, 0],
  ['build', 'Developer downloads and build results', 'Packages and caches that your tools fetch or build again.', 9.4e9, 88000],
  ['disk_images', 'Virtual machines and disk images', 'Look before you choose this: a virtual machine can hold real work.', 3.1e10, 4],
  ['system', 'The system and installed programs', 'You would install them again anyway.', 2.2e10, 57000],
].map(([id, name, help, bytes, files]) => ({ id, name, help, patterns: [`${id}-pattern/`], bytes, files, kept: 0, personal: 0 }));
Object.assign(groups[0], { kept: 214, kept_bytes: 3e8 });
Object.assign(groups[4], { personal: 1, personal_files: [{ path: 'C:\\Users\\alex\\AppData\\Local\\wsl\\ext4.vhdx', bytes: 2.1e10, mod_time: iso(now() - HOUR), why: 'disk' }] });
Object.assign(groups[5], { personal: 9, personal_files: [{ path: 'C:\\Program Files\\PostgreSQL\\18\\data', bytes: 4.2e9, mod_time: iso(now() - HOUR), why: 'database' }, { path: 'C:\\Program Files\\CAD\\my house.dwg', bytes: 8.1e6, mod_time: iso(now() - 30 * DAY), why: 'work' }] });
const suggestions = [
  { group: 'games', path: 'C:\\Old PC\\Skyrim', pattern: 'group:games:C:\\Old PC\\Skyrim\\', why: 'it contains steam_api64.dll', files: 812, bytes: 3.4e10, kept: 41, personal: 0 },
  { group: 'ai_models', path: 'C:\\Users\\alex\\Downloads\\weights.bin', pattern: 'group:ai_models:C:\\Users\\alex\\Downloads\\weights.bin', why: 'it is a model in the format GGUF', files: 1, bytes: 1.9e10, kept: 0, personal: 0 },
  { group: 'system', path: 'C:\\xampp', pattern: 'group:system:C:\\xampp\\', why: 'it contains uninstall.exe', files: 16853, bytes: 7.5e8, kept: 0, personal: 3, personal_files: [{ path: 'C:\\xampp\\mysql\\data', bytes: 4e7, mod_time: iso(now() - 5 * DAY), why: 'database' }, { path: 'C:\\xampp\\htdocs\\index.php', bytes: 4100, mod_time: iso(now() - 9 * DAY), why: 'changed' }] },
];
const folders = [['Videos\\Holidays', 1.3e11], ['Pictures\\Camera roll', 8.8e10], ['Videos\\Screen recordings', 4.1e10], ['Documents\\Projects', 2.2e10], ['Music', 1.8e10], ['Downloads', 1.5e10],
  ['Pictures\\2025', 9e9], ['Pictures\\2024', 8e9], ['Documents\\Scans', 6e9], ['Desktop\\Old laptop', 4e9], ['Documents\\Mail', 3e9], ['Videos\\Clips', 2.4e9], ['Documents\\Design', 1.7e9], ['Music\\Podcasts', 1.1e9]]
  .map(([p, bytes]) => ({ path: `C:\\Users\\alex\\${p}`, bytes, files: Math.round(bytes / 4e6) }));
function usage({ sources = [], excludes = [], fast = false }) {
  const out = (path) => excludes.some((e) => e.endsWith('\\') && `${path}\\`.startsWith(e));
  const gone = folders.filter((f) => out(f.path));
  const open = suggestions.filter((s) => !excludes.includes(s.pattern));
  const left = groups.map((g) => ({ ...g, left_out: excludes.includes(`group:${g.id}`) }));
  const sum = (list, key) => list.reduce((a, x) => a + x[key], 0);
  const total = (key, base) => base * sources.length - sum(left.filter((g) => g.left_out), key) - sum(gone, key) - sum(suggestions.filter((s) => !open.includes(s)), key);
  return { fast, files: Math.max(0, total('files', 1.1e5)), bytes: Math.max(0, total('bytes', 1.9e11)), errors: 2, groups: left, folders: folders.filter((f) => !out(f.path)), suggestions: open, restless: [{ path: 'C:\\Users\\alex\\Documents\\Mail\\archive.pst', bytes: 1.2e9, mod_time: iso(now() - HOUR) }].filter((f) => !excludes.includes(f.path)),
    monthly_usd: Math.max(0, total('bytes', 1.9e11)) / 1e12 * 6, saving_usd: Object.fromEntries([...left.map((g) => [g.id, g.bytes / 1e12 * 6]), ...open.map((s) => [s.pattern, s.bytes / 1e12 * 6])]) };
}
const DAY_NS = DAY * 1e6;
const history = [
  ['none', 'Only the newest version', 'The cheapest. A deleted or damaged file is gone after the next backup.', { last: 1 }, 0],
  ['month', '30 days', 'Every version from the last 30 days.', { within_ns: 30 * DAY_NS }, 15],
  ['year', '1 year', 'Every version from 2 days, then one a day for a month and one a week for a year.', { within_ns: 2 * DAY_NS, daily: 30, weekly: 52 }, 45],
  ['long', 'Long term', 'Daily for a month, weekly for 3 months, monthly for 2 years, yearly for 10 years.', { within_ns: 2 * DAY_NS, daily: 30, weekly: 13, monthly: 24, yearly: 10 }, 50],
  ['forever', 'Everything, forever', 'Nothing is ever deleted, so the backup keeps growing.', {}, 120],
].map(([id, name, help, policy, extra_percent]) => ({ id, name, help, policy, extra_percent }));
const localCopy = (name, path) => ({ name, type: 'local', params: { path } });
function copiesFor(st) {
  if (st === 'healthy') return [[localCopy('home-drive', 'D:\\Archive\\stowaway'), { synced: iso(now() - 2 * HOUR), current: true }]];
  if (st !== 'copies') return [];
  return [
    [localCopy('home-drive', 'E:\\stowaway'), { synced: iso(now() - 30 * DAY), away: true }],
    [{ name: 'garage-nas', type: 'local', params: { path: '\\\\garage\\backup' } }, { synced: iso(now() - 3 * DAY), down: 'The disk is full.' }],
    [localCopy('desk-drive', 'D:\\Archive\\second'), { synced: iso(now() - HOUR), current: true, damaged: 'a parcel' }],
    [{ name: 'offsite', type: 's3', plan_id: 'b2', params: { endpoint: 's3.example.com', bucket: 'alex-second' }, secret_keys: ['access_key', 'secret_key'] }, { synced: iso(now() - HOUR), current: true }],
  ];
}
let copyState = {};
const copyStatus = () => (config.copies || []).map((c) => ({ name: c.name, type: c.type, plan_id: c.plan_id, current: false, away: false, ...copyState[c.name] }));
function copyProblems() {
  return copyStatus().flatMap((c) => (c.damaged ? [['copy_damaged', `The copy "${c.name}" has damage that could not be repaired, first: ${c.damaged}. Run a full check of the backup.`]]
    : c.down && !c.current ? [['copy_down', `The copy "${c.name}" could not be brought up to date: ${c.down}`]]
      : c.away && !c.current ? [['copy_stale', `The copy "${c.name}" is a month old. Connect its drive to bring it up to date.`]] : []));
}

// ---------- snapshots, keys, jobs, config
function snapshot(t, i) {
  const errors = i === 0 && state !== 'tidy' ? 3 : 0;
  return { id: hex(32), time: iso(t), host: 'ALEX-LAPTOP', os: 'windows', sources: ['C:\\Users\\alex\\Documents', 'C:\\Users\\alex\\Pictures'], tree: hex(32), version: '0.1.0',
    stats: { files: 48211 - i * 3, dirs: 1204, bytes: 412.6e9 - i * 2e7, files_new: 14, files_changed: 6, files_unchanged: 48190, excluded: 920, errors, bytes_new: 8.4e7, bytes_uploaded: 6.1e7, duration_ns: 94e9 },
    errors: errors ? [{ path: '/C/Users/alex/Documents/mailbox-export.pst', error: 'The file is open in another program.', stale: true }, { path: '/C/Users/alex/Desktop/~lock.tmp', error: 'Access is denied.' }, { path: '/C/Users/alex/Pictures/cloud.heic', error: 'The cloud file provider is not running.' }] : undefined };
}
const update = { version: '0.1.0', source: true, can_install: true, checked: iso(Date.now() - 36e5) };
let alarm = false, vanished = false, removed = [], snapshots, keys, jobs, config, state, running = null, paused = false, autostart = true, timer = null;
const clients = new Set();
const emit = (type, data) => clients.forEach((res) => res.write(`event: ${type}\ndata: ${JSON.stringify(data)}\n\n`));

function reset(next) {
  state = next; paused = false;
  mkdir('/C/Users/alex/Documents', state === 'tidy' ? documents.filter(([name, , , extra]) => name.length < 60 && !name.startsWith('<') && !extra) : documents);
  clearInterval(timer); running = null;
  const ages = [2 * HOUR, 3 * HOUR, 4 * HOUR, DAY, DAY + 4 * HOUR, 2 * DAY, 3 * DAY, 4 * DAY, 6 * DAY, 9 * DAY, 13 * DAY, 20 * DAY, 27 * DAY, 41 * DAY, 55 * DAY];
  snapshots = ['unconfigured', 'never'].includes(state) ? [] : ages.map((a, i) => snapshot(now() - a - (state === 'problems' ? 5 * DAY : 0), i));
  keys = [{ id: 'k1', kind: 'passphrase', label: 'main passphrase', created: iso(now() - 60 * DAY), current: false },
    { id: 'k2', kind: 'recovery', label: 'recovery key', created: iso(now() - 60 * DAY), current: false },
    { id: 'k3', kind: 'device', label: 'ALEX-LAPTOP', created: iso(now() - 60 * DAY), current: true }];
  const plan = state === 'problems' ? 'aws-s3-standard' : 'b2';
  if (state === 'problems') keys.splice(1, 0, { id: 'k0', kind: 'passphrase', label: 'old passphrase', created: iso(now() - 90 * DAY), current: false, damaged: true });
  config = { version: 1, repo_id: hex(16), destinations: [{ name: plan === 'b2' ? 'backblaze' : 'aws', plan_id: plan, type: 's3', params: { endpoint: 's3.us-west-004.backblazeb2.com', bucket: 'alex-stowaway' }, secret_keys: ['access_key', 'secret_key'] }],
    redundancy: { data: 1, parity: 0 }, sources: ['C:\\Users\\alex\\Documents', 'C:\\Users\\alex\\Pictures'], excludes: ['*.iso'], schedule: { mode: 'interval', every_minutes: 60 }, limits: { upload_kbps: 0, download_kbps: 0 },
    retention: { within_ns: 2 * DAY * 1e6, daily: 30, weekly: 13, monthly: 24, yearly: 10 }, trash_days: 7, verify_days: 7, rehash_days: 30, verify_mb: 256, append_only: false, price_watch: true, notify: { desktop: true } };
  if (state === 'redundant') {
    const dest = (name, plan_id) => ({ name, plan_id, type: 's3', params: { endpoint: 's3.example.com', bucket: `alex-${name}` }, secret_keys: ['access_key', 'secret_key'] });
    config.destinations = [dest('backblaze', 'b2'), dest('wasabi', 'wasabi'), dest('hetzner', 'hetzner-object')];
    config.redundancy = { data: 2, parity: 1 };
  }
  if (state === 'restore') Object.assign(config, { restore_only: true, sources: [], excludes: [], schedule: { mode: 'manual' } });
  if (state === 'unknown') config.destinations = [{ name: 'nas', type: 'local', params: { path: 'D:\\Archive' } }];
  alarm = state === 'redundant'; vanished = state === 'tampered';
  removed = snapshots.length ? [8, 11].map((d) => ({ snapshot: snapshot(now() - d * DAY, 2), removed_at: iso(now() - 2 * DAY), removed_by: 'ALEX-LAPTOP', replaced: false, until: iso(now() + 5 * DAY) })) : [];
  const copies = copiesFor(state);
  config.copies = copies.map(([c]) => c);
  copyState = Object.fromEntries(copies.map(([c, s]) => [c.name, s]));
  jobs = snapshots.slice(0, 8).map((s, i) => ({ id: `job${i}`, kind: 'backup', state: i === 0 && state !== 'tidy' ? 'partial' : 'done', trigger: i % 3 ? 'schedule' : 'user', started: s.time, finished: iso(Date.parse(s.time) + 94000),
    progress: progress(1), summary: i === 0 && state !== 'tidy' ? 'Backed up 48,211 files; 3 could not be read.' : 'Backed up 48,190 files, sent 61 MB.', snapshot_id: s.id, result: s }));
  if (jobs.length) jobs.splice(2, 0, { id: 'chk', kind: 'check', state: 'done', trigger: 'schedule', started: iso(now() - 3.5 * HOUR), finished: iso(now() - 3.4 * HOUR), progress: progress(1), summary: 'Checked a 256 MB sample. No problems.', result: { snapshots: 15, packs: 6420, packs_read: 8, bytes_read: 2.68e8, blobs: 210000, orphan_packs: 0, problems: [] } });
  if (state === 'problems') jobs.unshift({ id: 'fail', kind: 'backup', state: 'failed', trigger: 'schedule', started: iso(now() - HOUR), finished: iso(now() - HOUR + 4000), progress: progress(0), error: 'The storage provider rejected the access key.' });
  if (state === 'running') start('backup', 'schedule', 0.34);
}
const progress = (f, total = 6.2e9) => ({ phase: f >= 1 ? 'done' : 'backing up', files_done: Math.floor(f * 2300), files_total: 2300, bytes_done: f * total, bytes_total: total, bytes_uploaded: f * total * 0.8, current: `C:\\Users\\alex\\Pictures\\Camera roll\\IMG_${String(Math.floor(f * 6000)).padStart(5, '0')}.jpg`, errors: 0 });

function start(kind, trigger, from = 0, opts = {}) {
  if (running) return null;
  const job = { id: hex(4), kind, state: 'running', trigger, started: iso(now()), progress: progress(from) };
  running = job; jobs.unshift(job);
  let f = from;
  const phases = { restore: 'restoring', check: 'checking', prune: 'pruning', heal: 'repairing', move: 'copying', replace: 'rebuilding', backup: 'backing up', copy: 'copying', strip: 'scanning' };
  const speed = kind === 'backup' ? 0.006 : 0.12;
  timer = setInterval(() => {
    f = Math.min(1, f + speed);
    job.progress = { ...progress(f), phase: phases[kind] };
    if (f >= 1) {
      clearInterval(timer); running = null;
      job.state = 'done'; job.finished = iso(now());
      if (kind === 'restore') {
        const n = opts.paths?.length || 48211;
        job.result = { files: n, dirs: 2, bytes: n * 3.1e6, skipped: opts.overwrite === 'never' && !opts.target ? 2 : 0, bytes_downloaded: opts.dry_run ? 0 : n * 3e6, duration_ns: 8e9 };
        job.summary = opts.dry_run ? 'Preview finished.' : `Restored ${n} files.`;
      } else if (kind === 'replace') {
        const i = config.destinations.findIndex((d) => d.name === opts.name);
        const { secrets, ...next } = opts.with;
        config.destinations[i] = next;
        job.summary = `"${opts.name}" was replaced by "${next.name}".`;
      } else if (kind === 'copy') {
        for (const c of config.copies) if (!opts.name || c.name === opts.name) copyState[c.name] = { synced: iso(now()), current: true };
        job.summary = 'The copies are up to date.';
      } else if (kind === 'check') {
        job.result = { repaired: state === 'redundant' ? ['A missing piece on "wasabi" was rebuilt from the others.'] : undefined, snapshots: snapshots.length, packs: 6420, packs_read: opts.read_data ? 8 : 0, bytes_read: opts.read_data ? 2.68e8 : 0, blobs: 210000, orphan_packs: 0, problems: [] };
        job.summary = 'No problems found.';
      } else if (kind === 'backup') {
        const s = snapshot(now(), 1); snapshots.unshift(s); job.result = s; job.summary = 'Backup finished.'; if (state === 'never' || state === 'running') state = 'healthy';
      } else job.summary = `The ${kind} finished.`;
      emit('job', job); emit('status', status());
    } else emit('job', job);
  }, 500);
  return job;
}

const PROBLEMS = {
  tampered: [
    ['backups_vanished', '3 backups were deleted at the storage on or before 1 March, and not by Stowaway. Somebody may have your storage password, or a cleanup rule is set there. This computer put 2 back. A second copy may still have the others.'],
  ],
  problems: [
    ['destination_down', 'Destination "aws" is not working: The storage provider rejected the access key.'],
    ['stale', 'The last good backup is 5 days old.'],
    ['last_failed', 'The last backup failed: The storage provider rejected the access key.'],
    ['partial', 'The last backup is incomplete: 3 files could not be read.'],
    ['cheaper_available', 'Another provider would be about $8.00 a month cheaper; see the cost report.'],
  ],
  redundant: [
    ['verify_failed', 'The backup is damaged: a check found one broken parcel. Run a full check; with several destinations, heal first.'],
    ['destination_down', 'Destination "wasabi" is not working: The server did not answer.'],
    ['degraded', '"wasabi" missed some writes. Healing copies them again.'],
    ['suspicious_change', 'Most files vanished or changed at once. If that was not you, restore from before it.'],
    ['unverified', 'Nothing has been verified for 30 days.'],
    ['plain_secrets', 'No system keychain is used: storage passwords and this computer\u2019s key are in the file secrets.json.'],
    ['over_budget', 'Storage costs about $9.00 a month, above your budget of $5.00.'],
    ['mystery', 'A problem this page has never heard of.'],
  ],
};
// The pattern only looks like a QR code. The real one comes from the program.
function kitFor(secrets) {
  const size = 57;
  let path = '';
  for (let y = 0; y < size; y++) for (let x = 0; x < size; x++) if ((x * 7 + y * 13 + x * y) % 5 < 2) path += `M${x} ${y}h1v1H${x}z`;
  const place = (d) => ({ name: d.name, type: d.type, title: d.type === 'local' ? 'Folder or drive' : `Provider ${d.plan_id}`, url: d.plan_id ? 'https://example.com/keys' : '',
    rows: Object.entries(d.params).map(([label, value]) => ({ label, value })), needs: d.secret_keys && !secrets[d.name] ? ['Access key ID', 'Secret access key'] : [], has_key: !!secrets[d.name], can_write: JSON.stringify(secrets[d.name] || '').includes('write') });
  const code = `STOWAWAY-KIT-1:${'eJxVjk0KwjAQha8SsnZh'.repeat(18)}.`;
  return { code, qr: { size, path }, repo_id: config.repo_id, host: 'ALEX-LAPTOP', made: iso(now()), redundancy: config.redundancy, places: config.destinations.map(place), copies: (config.copies || []).map(place), text: `STOWAWAY RECOVERY KIT\r\n${code}\r\n` };
}
function status() {
  const configured = state !== 'unconfigured';
  let list = state === 'never' ? [['never_backed_up', 'Nothing has been backed up from this computer yet.']] : PROBLEMS[state] || [];
  if (!alarm) list = list.filter(([c]) => c !== 'suspicious_change');
  if (!vanished) list = list.filter(([c]) => c !== 'backups_vanished');
  if (configured) list = [...list, ...copyProblems()];
  const names = configured ? config.destinations.map((d) => d.name) : [];
  const members = configured ? config.destinations.map((d) => ({ name: d.name, type: d.type, plan_id: d.plan_id,
    ...(state === 'problems' ? { down: 'The storage provider rejected the access key.' } : {}),
    ...(state === 'redundant' && d.name === 'wasabi' ? { down: 'The server did not answer.', behind: true } : {}),
    ...(state === 'redundant' && d.name === 'hetzner' ? { behind: true } : {}) })) : [];
  return { configured, restore_only: !!config.restore_only, simple: configured && !!config.simple, copies: configured ? copyStatus() : [], healthy: configured && list.every(([c]) => c === 'copy_stale') && snapshots.length > 0, problems: list.map((p) => p[1]), problem_codes: list.map((p) => p[0]), destinations: names, members, redundancy: config.redundancy,
    last_backup: snapshots[0], last_verified: snapshots.length ? iso(now() - 3.4 * HOUR) : undefined, next_backup: configured && !paused && !list.length && snapshots.length ? iso(now() + 41 * 60e3) : undefined, paused, running: running || undefined,
    stats: snapshots.length ? { snapshots: snapshots.length, packs: 6420, blobs: 210000, stored_bytes: 431e9, trash_bytes: 3.2e9, unique_bytes: 455e9, logical_bytes: 6.1e12 } : undefined, version: ['tidy', 'unconfigured'].includes(state) ? '0.2.0' : '0.1.0' };
}
function costReport() {
  const size = snapshots.length ? 434 : 1;
  const share = size / Math.max(1, config.redundancy.data);
  const planOf = (d) => catalog.plans.find((p) => p.id === d.plan_id);
  const current = config.destinations.map(planOf).filter(Boolean).map((p) => price(p, share));
  const unknown = config.destinations.filter((d) => !planOf(d)).map((d) => d.name);
  const best = [rank(size)[0]];
  const cur = current.reduce((a, r) => a + r.cost.total_usd, 0), bestUSD = best[0].cost.total_usd;
  const copies = (config.copies || []).map(planOf).filter(Boolean).map((p) => price(p, size));
  const report = { stored_gb: size, copies, copies_usd: copies.reduce((a, r) => a + r.cost.total_usd, 0), current, current_usd: cur, best, best_usd: bestUSD, saving_usd: 0, move_cost_usd: 0, payback_months: -1, references: catalog.references, over_budget: false };
  if (unknown.length) return { ...report, unknown_pricing: unknown };
  report.move_cost_usd = current.reduce((a, r) => a + r.full_restore_usd, 0);
  if (cur - bestUSD >= 1 && cur - bestUSD > 0.1 * cur) { report.saving_usd = cur - bestUSD; report.payback_months = report.move_cost_usd / report.saving_usd; }
  return report;
}

const f = (key, label, extra = {}) => ({ key, label, ...extra });
const types = [
  { name: 'local', title: 'Folder, external drive or NAS', help: 'Stores backups in a folder on this computer, a plugged-in drive or a mounted network share.', fields: [f('path', 'Folder', { required: true, help: 'The folder to store backups in. Its parent folder must already exist.' })] },
  { name: 'plugin', title: 'Custom plugin (any program)', help: 'Store objects through your own program.', fields: [f('command', 'Plugin program', { required: true }), f('args', 'Arguments'), f('config', 'Plugin configuration', { secret: true }), f('processes', 'Parallel processes', { default: '4' })] },
  { name: 'rclone', title: 'Anything rclone supports (70+ providers)', help: 'Uses your installed rclone and its configured remotes.', fields: [f('remote', 'Remote and path', { required: true, help: 'As rclone writes it, e.g. gdrive:backups.' }), f('rclone_path', 'rclone program', { default: 'rclone' }), f('config_file', 'rclone config file')] },
  { name: 's3', title: 'S3-compatible storage', help: 'Backblaze B2, Wasabi, Cloudflare R2, Hetzner, IDrive e2, AWS, MinIO and others.', fields: [f('endpoint', 'Endpoint', { required: true, help: 'For example s3.us-west-004.backblazeb2.com.' }), f('region', 'Region', { help: 'Leave empty to detect it.' }), f('bucket', 'Bucket', { required: true }), f('prefix', 'Folder in the bucket'), f('access_key', 'Access key ID', { secret: true, required: true }), f('secret_key', 'Secret access key', { secret: true, required: true }), f('storage_class', 'Storage class'), f('path_style', 'Path-style addressing', { default: 'auto' }), f('create_bucket', 'Create missing bucket', { default: 'true' })] },
  { name: 'sftp', title: 'SFTP server or Hetzner Storage Box', help: 'Stores backups on any server you can reach over SSH.', fields: [f('host', 'Server', { required: true }), f('port', 'Port', { default: '22' }), f('user', 'User name', { required: true }), f('path', 'Folder', { required: true }), f('password', 'Password', { secret: true }), f('private_key', 'Private key', { secret: true }), f('private_key_passphrase', 'Key passphrase', { secret: true }), f('host_key', 'Server key fingerprint'), f('known_hosts', 'known_hosts file')] },
  { name: 'webdav', title: 'WebDAV', fields: [f('url', 'Address', { required: true }), f('user', 'User name', { required: true }), f('password', 'Password', { secret: true, required: true })] },
];

const fsTree = { '': ['C:\\', 'D:\\'], 'C:\\': ['C:\\Users'], 'C:\\Users': ['C:\\Users\\alex'], 'C:\\Users\\alex': ['Documents', 'Pictures', 'Desktop', 'Music', 'Videos', 'Downloads'].map((n) => `C:\\Users\\alex\\${n}`), 'D:\\': ['D:\\Archive'] };

class Fail extends Error { constructor(status, code, message, extra) { super(message); Object.assign(this, { status, code, extra }); } }
const need = (j) => { if (!j) throw new Fail(409, 'busy', 'Another job is already running. Wait for it to finish, or stop it.'); return j; };

function api(method, path, query, body) {
  const route = `${method} ${path}`;
  if (route === 'GET /api/status') return status();
  if (route === 'GET /api/config') return config;
  if (route === 'PUT /api/config') return (config = body);
  if (route === 'GET /api/storage-types') return types;
  if (route === 'GET /api/suggest') return { fast_scan: true, sources: ['C:\\Users\\alex\\Documents', 'C:\\Users\\alex\\Pictures', 'C:\\Users\\alex\\Desktop'], passphrase: 'cupcake-lantern-unpaved-gravity-mushroom-stapling-velvet-overcook', default_excludes: ['node_modules', '*.tmp', 'Thumbs.db', '$RECYCLE.BIN'], home: 'C:\\Users\\alex', exclude_groups: groups.map(({ bytes, files, ...g }) => g), history, default_history: 'long', backup_apps: [{ id: 'backblaze', name: 'Backblaze', logs: true }, { id: 'duplicati', name: 'Duplicati', logs: true }, { id: 'file-history', name: 'File History', logs: false, hint: 'Its versions are on a drive that is not connected. Connect it and open this page again.' }] };
  if (route === 'POST /api/usage') return usage(body);
  if (route === 'GET /api/backup-apps/backblaze') return { sources: ['C:\\', 'D:\\'], excludes: ['C:\\Windows\\', 'C:\\Program Files\\', '*.iso', '*.vmdk'], files: 912000, bytes: 7.4e11, own: ['*.vmdk'], notes: ['2 rules are about folders that no longer exist and were left out.'] };
  if (/^GET .api.backup-apps.(duplicati|file-history)$/.test(route)) return { sources: ['C:\\Users\\alex\\Documents'], excludes: ['*.iso', 'node_modules/'], own: ['*.iso', 'node_modules/'], files: 0, bytes: 0, notes: [] };
  if (route === 'GET /api/backup-apps/backblaze/progress' || route === 'GET /api/backup-apps/duplicati/progress') return { done: 6e8 + (now() % 2000) * 1e6, total: 2.9e9 };
  if (route === 'POST /api/passphrase') return { passphrase: ['cupcake', 'lantern', 'unpaved', 'gravity', 'mushroom', 'stapling', 'velvet', 'overcook'].sort(() => Math.random() - 0.5).join('-') };
  if (route === 'POST /api/backup-apps/backblaze/history' || route === 'POST /api/backup-apps/duplicati/history') return { since: iso(now() - 400 * DAY), bytes: 7.1e11, month_bytes: 3e10, old_versions: [0, 2.6e10, 9.1e10, 1.18e11, 3.4e11], folders: [{ path: 'C:\\Users\\alex\\Documents\\Mail', bytes: 6.1e10 }, { path: 'C:\\Users\\alex\\AppData\\Local\\Chat', bytes: 2.2e10 }], folders_index: 4 };
  if (route === 'POST /api/copies') {
    const { secrets, ...d } = body;
    if (`${d.params?.path || ''}${d.params?.bucket || ''}`.includes('bad')) throw new Fail(400, 'bad_request', 'That folder cannot be written to.');
    if ([...config.destinations, ...config.copies].some((x) => x.name === d.name)) throw new Fail(400, 'bad_request', 'There is already storage with this name.');
    config.copies.push(d);
    return { ok: true };
  }
  if (route === 'POST /api/copies/sync') {
    if (copyStatus().some((c) => c.name === body.name && c.away)) throw new Fail(400, 'bad_request', 'That drive is not connected.');
    return need(start('copy', 'user', 0, body));
  }
  if (route === 'GET /api/fs') { const p = query.get('path') || ''; return { path: p, parent: p.includes('\\Users\\') ? p.slice(0, p.lastIndexOf('\\')) : p.length > 3 ? p.slice(0, 3) : '', entries: (fsTree[p] || []).map((c) => ({ name: p ? c.split('\\').filter(Boolean).pop() : c, path: c, dir: true, size: 0 })) }; }
  if (route === 'POST /api/recommend') return recommend(body);
  if (route === 'POST /api/scan') return { files: body.sources.length * 16070, dirs: 1204, bytes: body.sources.length * 1.375e11, excluded: 920, excluded_bytes: 4e9, cloud_only: 12, errors: 0 };
  if (route === 'POST /api/kit') return kitFor(body.secrets || {});
  if (route === 'POST /api/kit/read') {
    if (!body.text.includes('STOWAWAY-KIT-1:')) throw new Fail(400, 'bad_request', 'There is no recovery kit code in this text. It starts with STOWAWAY-KIT-1: and ends with a dot.');
    const strip = ({ secret_keys, ...d }) => ({ ...d, secrets: {} });
    return { repo_id: config.repo_id, host: 'ALEX-LAPTOP', made: iso(now() - 30 * DAY), redundancy: { data: 1, parity: 0 },
      destinations: [strip({ name: 'backblaze', plan_id: 'b2', type: 's3', params: { endpoint: 's3.us-west-004.backblazeb2.com', bucket: 'alex-stowaway-old' } })],
      copies: [strip({ name: 'usb-drive', type: 'local', params: { path: 'E:\\stowaway-old' } })] };
  }
  if (route === 'POST /api/test-destination') {
    const p = body.params || {}, where = `${p.bucket || ''}${p.path || ''}${p.host || ''}${p.remote || ''}`;
    if (body.type === 'sftp' && !p.host_key) throw new Fail(409, 'host_key', 'The server is not known yet.', { fingerprint: 'SHA256:u6gDM9yrXa0c2nkVQzLx6N0sVbS1oVdQk3m0V9y2b7E', host: p.host });
    if (where.includes('bad')) throw new Fail(400, 'bad_request', 'The provider rejected the access key. Check that it was copied completely and may write to this bucket.');
    return { ok: true, exists: where.includes('old') };
  }
  if (route === 'POST /api/setup') {
    if (state !== 'unconfigured' && !body.replace) throw new Fail(400, 'bad_request', 'This computer is already set up.');
    state = 'never'; config.destinations = body.destinations.map(({ secrets, ...d }) => d); config.redundancy = body.redundancy; config.sources = body.sources; config.schedule = body.schedule; config.excludes = body.excludes; config.copies = []; copyState = {};
    config.simple = !!body.simple; config.retention = { ...history.find((c) => c.id === (body.history || 'long')).policy };
    if (body.restore_only) { const d = config.destinations; reset('restore'); config.destinations = d; return { repo_id: config.repo_id, snapshots: snapshots.length }; }
    if (body.existing) { reset('healthy'); return { repo_id: config.repo_id, snapshots: snapshots.length }; }
    return { repo_id: config.repo_id, recovery_key: '7KQ2-9XDT-4HJ8-W3NP-VC5B-ZG6Y-1FMT-8RD2-QM0A-ER5S-K3TB-6HWN-PJ94-XC7V', snapshots: 0 };
  }
  if (route === 'GET /api/settings-file') { const { repo_id, secret_ref, ...settings } = config; return { format: 'stowaway-settings', format_version: 1, made: iso(now()), by: '0.2.0', settings }; }
  if (route === 'POST /api/settings-file') { if (body.format !== 'stowaway-settings') throw new Fail(400, 'bad_request', 'This is not a settings file of Stowaway.'); return { settings: body.settings, missing: ['D:\\Old photos'] }; }
  let m;
  if ((m = /^DELETE \/api\/copies\/([^/]+)$/.exec(route))) {
    const name = decodeURIComponent(m[1]);
    if (!config.copies.some((c) => c.name === name)) throw new Fail(404, 'not_found', 'There is no such copy.');
    config.copies = config.copies.filter((c) => c.name !== name);
    return { ok: true };
  }
  if ((m = /^PUT \/api\/destinations\/([^/]+)\/secrets$/.exec(route))) return { ok: true };
  if (route === 'GET /api/cost') return costReport();
  if (route === 'GET /api/jobs') return jobs.map(({ result, ...j }) => j);
  if ((m = /^GET \/api\/jobs\/(\w+)$/.exec(route))) { const j = jobs.find((x) => x.id === m[1]); if (!j) throw new Fail(404, 'not_found', 'That job is no longer in the history.'); return j; }
  if (/^POST \/api\/jobs\/\w+\/cancel$/.test(route)) { if (running) { clearInterval(timer); Object.assign(running, { state: 'cancelled', finished: iso(now()), summary: 'Stopped.' }); const j = running; running = null; emit('job', j); } return { ok: true }; }
  if (route === 'POST /api/backup') { if (state === 'problems') throw new Fail(400, 'bad_request', 'The storage provider rejected the access key. Update the sign-in details first.'); return need(start('backup', 'user')); }
  if (route === 'POST /api/restore') return need(start('restore', 'user', 0, body));
  if (route === 'POST /api/check') return need(start('check', 'user', 0, body));
  if (route === 'POST /api/prune') return need(start('prune', 'user'));
  if (route === 'POST /api/heal') return need(start('heal', 'user'));
  if (route === 'POST /api/replace') {
    if (!(config.redundancy.parity > 0)) throw new Fail(400, 'bad_request', 'Only a redundant set can have a destination replaced.');
    if (!config.destinations.some((d) => d.name === body.name) || !body.with) throw new Fail(400, 'bad_request', 'Name the destination and what replaces it.');
    return need(start('replace', 'user', 0, body));
  }
  if (route === 'POST /api/vanished/dismiss') { vanished = false; emit('status', status()); return { ok: true }; }
  if (route === 'POST /api/copies/adopt') return need(start('copy', 'user', 0, body));
  if (route === 'POST /api/copies/let-go') { delete copyState[body.name].only_here; return { ok: true }; }
  if (route === 'POST /api/retention/preview') {
    const keep = Math.max(1, Math.min(snapshots.length, body.within_ns ? 3 + (body.daily || 0) + (body.monthly || 0) : 99));
    return { keep, remove: snapshots.length - keep, others: 2, oldest: snapshots[keep - 1]?.time, undo_days: 7 };
  }
  if (route === 'GET /api/history/usage') {
    return { snapshots: snapshots.length, oldest: snapshots.at(-1)?.time, bytes: 3.9e11, old_bytes: 8.8e10, items: [
      { path: 'C:\\Users\\alex\\AppData\\Local\\wsl\\ext4.vhdx', dir: false, files: 1, versions: 22, bytes: 4.1e10, gone: false },
      { path: 'C:\\Users\\alex\\Videos\\Old export', dir: true, files: 14, versions: 1, bytes: 2.6e10, gone: true },
      { path: 'C:\\Users\\alex\\Documents\\Mail\\archive.pst', dir: false, files: 1, versions: 31, bytes: 1.2e10, gone: false }] };
  }
  if (route === 'POST /api/history/strip/preview') {
    if (!body.excludes?.length) throw new Fail(400, 'bad_request', 'nothing was chosen to be removed from the old backups');
    return { snapshots: snapshots.length, files: 822, bytes: 3.6e10, skipped: 0, saving_usd: 0.22, undo_days: 7 };
  }
  if (route === 'POST /api/history/strip') return need(start('strip', 'user'));
  if (route === 'GET /api/snapshots/removed') return removed;
  if (route === 'POST /api/snapshots/restore') {
    const back = removed.filter((d) => body.ids.includes(d.snapshot.id));
    removed = removed.filter((d) => !back.includes(d));
    snapshots = [...snapshots, ...back.map((d) => ({ ...d.snapshot, pinned: true }))].sort((a, b) => (a.time < b.time ? 1 : -1));
    return { ok: true };
  }
  if (/^POST \/api\/snapshots\/\w+\/pin$/.test(route)) { snapshots.find((s) => s.id === path.split('/')[3]).pinned = body.on; return { ok: true }; }
  if (route === 'POST /api/alarm/dismiss') { alarm = false; emit('status', status()); return { ok: true }; }
  if (route === 'POST /api/notify/test') {
    if (!body.desktop && !body.url) throw new Fail(400, 'bad_request', 'Turn on desktop notifications or enter an address first.');
    if (body.url && (!/^https?:\/\//.test(body.url) || body.url.includes('bad'))) throw new Fail(400, 'bad_request', 'The message could not be sent to that address.');
    return { ok: true };
  }
  if (route === 'POST /api/move') return need(start('move', 'user'));
  if (route === 'POST /api/pause') { paused = body.paused; emit('status', status()); return { ok: true }; }
  if (route === 'GET /api/update') return update;
  if (route === 'POST /api/update/check') { update.checked = iso(now()); update.available = '0.2.0'; update.waiting = 'page'; update.notes = 'Resumes interrupted backups without uploading anything twice.'; return update; }
  if (route === 'POST /api/update/install') { update.busy = 'downloading'; setTimeout(() => { Object.assign(update, { busy: '', failed: '0.2.0', error: 'version 0.2.0 was not installed, and the previous one is back' }); }, 4000); return update; }
  if (route === 'GET /api/autostart') return { enabled: autostart };
  if (route === 'PUT /api/autostart') return { enabled: (autostart = body.enabled) };
  if (route === 'GET /api/snapshots') return snapshots.map(({ errors, ...s }) => s);
  if ((m = /^DELETE \/api\/snapshots\/(\w+)$/.exec(route))) {
    removed.push(...snapshots.filter((s) => s.id === m[1]).map((s) => ({ snapshot: s, removed_at: iso(now()), removed_by: 'ALEX-LAPTOP', replaced: false, until: iso(now() + 7 * DAY) })));
    snapshots = snapshots.filter((s) => s.id !== m[1]);
    return { ok: true };
  }
  if (/^GET \/api\/snapshots\/\w+\/ls$/.test(route)) { const rows = tree.get(query.get('path')); if (!rows) throw new Fail(404, 'not_found', 'That folder is not in this backup.'); return rows; }
  if (/^GET \/api\/snapshots\/\w+\/search$/.test(route)) {
    const s = query.get('q').toLowerCase();
    const re = /[*?]/.test(s) ? new RegExp(`^${s.replace(/[.+^${}()|[\]\\]/g, '\\$&').replaceAll('*', '.*').replaceAll('?', '.')}$`) : null;
    return [...tree.values()].flat().filter((e) => (re ? re.test(e.name.toLowerCase()) : e.name.toLowerCase().includes(s))).slice(0, 1000);
  }
  if (/^GET \/api\/snapshots\/\w+\/diff$/.test(route)) return [{ path: '/C/Users/alex/Documents/notes.md', change: 'modified', type: 'file', size: 5300 }, { path: '/C/Users/alex/Desktop/todo.txt', change: 'added', type: 'file', size: 812 }, { path: '/C/Users/alex/Desktop/old.txt', change: 'removed', type: 'file', size: 90 }];
  if (route === 'GET /api/versions') {
    const e = [...tree.values()].flat().find((x) => x.path === query.get('path'));
    return [0, 4, 9].map((i) => ({ snapshot_id: snapshots[i].id, time: snapshots[i].time, last_seen: snapshots[Math.max(0, i - 3)].time, entry: { ...e, size: Math.round(e.size * (1 - i / 40)), mod_time: iso(Date.parse(snapshots[i].time) - HOUR) } }));
  }
  if (route === 'GET /api/keys') return keys;
  if (route === 'POST /api/keys') { const key = { id: hex(3), kind: body.kind, label: body.label || 'recovery key', created: iso(now()), current: false }; keys.push(key); return { key, recovery_key: body.kind === 'recovery' ? 'N4C7-2WQX-8TB5-HD0M-6RJZ-3SV9-YK1P-C7E4-DPEK-AFGN-5TQ2-W8HB-M3XR-0JVZ' : '' }; }
  if ((m = /^DELETE \/api\/keys\/(\w+)$/.exec(route))) { keys = keys.filter((k) => k.id !== m[1]); return { ok: true }; }
  throw new Fail(404, 'not_found', 'No such route.');
}

// ---------- the session, as in internal/server/security.go
const COOKIE = 'stowaway_session';
const sessions = new Map(); // cookie -> key
const logins = new Set(); // single-use login tokens
const tickets = new Map(); // ticket -> { session, path, expires }
const loginToken = () => { const t = hex(32); logins.add(t); return t; };
const cookieOf = (req) => String(req.headers.cookie || '').split(';').map((c) => c.trim().split('=')).filter(([k, v]) => k === COOKIE && sessions.has(v)).map(([, v]) => v)[0];
function signIn() {
  const cookie = hex(32), key = hex(32);
  sessions.set(cookie, key);
  return { 'Set-Cookie': `${COOKIE}=${cookie}; Path=/; HttpOnly; SameSite=Strict`, Location: `/#key=${key}` };
}
const downloadPath = /^\/api\/snapshots\/\w+\/(file|zip)\?/;
function ticketFor(path, session) {
  if (typeof path !== 'string' || !downloadPath.test(path)) throw new Fail(400, 'bad_request', 'Only downloads can have a ticket.');
  const ticket = hex(32);
  tickets.set(ticket, { session, path, expires: now() + 10 * 60e3 });
  return { url: `${path}&ticket=${ticket}` };
}
// Returns why the request may not pass, or null.
function refuse(req, url) {
  if (!['same-origin', 'none', undefined].includes(req.headers['sec-fetch-site'])) return [403, 'Requests from other sites are refused.'];
  if (req.method !== 'GET') {
    const origin = req.headers.origin;
    if (req.headers['x-stowaway'] !== '1' || !/^application\/json/.test(req.headers['content-type'] || '') || (origin && origin !== `http://${req.headers.host}`)) return [403, 'The request did not come from the Stowaway page.'];
  }
  const cookie = cookieOf(req);
  if (!cookie) return [401, 'Not signed in.'];
  if (req.headers['x-stowaway-key'] === sessions.get(cookie)) return null;
  const at = req.url.lastIndexOf('&ticket=');
  const t = at > 0 && tickets.get(req.url.slice(at + 8));
  if (req.method === 'GET' && t && t.session === cookie && t.path === req.url.slice(0, at) && t.expires > now()) return null;
  return [401, 'Not signed in.'];
}

const mime = { '.html': 'text/html; charset=utf-8', '.js': 'text/javascript; charset=utf-8', '.css': 'text/css; charset=utf-8', '.svg': 'image/svg+xml' };
const security = { 'Content-Security-Policy': "default-src 'self'", 'X-Frame-Options': 'DENY', 'Referrer-Policy': 'no-referrer', 'X-Content-Type-Options': 'nosniff' };

reset(process.env.STATE || 'healthy');

createServer(async (req, res) => {
  const send = (code, body, headers = {}) => { res.writeHead(code, { ...security, ...headers }); res.end(body); };
  const json = (code, v) => send(code, JSON.stringify(v), { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' });
  try {
    if (![`127.0.0.1:${PORT}`, `localhost:${PORT}`].includes(req.headers.host)) return send(403, 'bad host');
    const url = new URL(req.url, `http://${req.headers.host}`);
    if (url.pathname === '/' && url.searchParams.has('state')) { reset(url.searchParams.get('state')); sessions.clear(); tickets.clear(); return send(303, '', signIn()); }
    if (url.pathname === '/' && url.searchParams.has('token')) {
      if (!logins.delete(url.searchParams.get('token'))) return send(401, 'This login link has expired or was already used.\n', { 'Content-Type': 'text/plain' });
      return send(303, '', signIn());
    }
    if (url.pathname.startsWith('/api/')) {
      if (state === 'locked') return json(401, { error: 'This session has ended.', code: 'unauthorized' });
      const no = refuse(req, url);
      if (no) return json(no[0], { error: no[1], code: 'unauthorized' });
      if (url.pathname === '/api/events') {
        res.writeHead(200, { ...security, 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-store' });
        res.write(`: connected\n\nevent: status\ndata: ${JSON.stringify(status())}\n\n`);
        const beat = setInterval(() => res.write(': heartbeat\n\n'), 15000);
        clients.add(res); req.on('close', () => { clearInterval(beat); clients.delete(res); }); return;
      }
      if (req.method === 'GET' && /\/(file|zip)$/.test(url.pathname)) return send(200, 'mock download\n', { 'Content-Type': 'application/octet-stream', 'Content-Disposition': `attachment; filename="${url.pathname.endsWith('zip') ? 'restore.zip' : 'file.bin'}"` });
      let body = {};
      if (req.method !== 'GET') {
        let raw = ''; for await (const c of req) raw += c;
        body = JSON.parse(raw || '{}');
      }
      if (url.pathname === '/api/downloads' && req.method === 'POST') return json(200, ticketFor(body.path, cookieOf(req)));
      await new Promise((r) => setTimeout(r, url.pathname === '/api/scan' || url.pathname === '/api/usage' || /backup-apps.*history/.test(url.pathname) ? 2500 : url.pathname === '/api/test-destination' ? 500 : 60));
      return json(200, api(req.method, url.pathname, url.searchParams, body));
    }
    const rel = normalize(url.pathname === '/' ? 'index.html' : url.pathname.slice(1));
    const file = join(root, rel);
    if (!file.startsWith(root + sep)) return send(403, 'no');
    const data = await readFile(file).catch(() => null);
    if (!data) return send(404, 'not found');
    send(200, data, { 'Content-Type': mime[extname(file)] || 'application/octet-stream', 'Cache-Control': 'no-store' });
  } catch (e) {
    if (e instanceof Fail) return json(e.status, { error: e.message, code: e.code, ...e.extra });
    console.error(e);
    json(500, { error: 'The mock server failed.', code: 'internal' });
  }
}).listen(PORT, '127.0.0.1', () => console.log(`mock ui on http://127.0.0.1:${PORT}/?token=${loginToken()} (state: ${state}; ?state=${state} signs in too)`));
