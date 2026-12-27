// Job history, what went wrong, and verification.
import { h, replace } from '../dom.js';
import { get, post, subscribe } from '../api.js';
import * as fmt from '../format.js';
import { action, radios, notice, manifest, section, jobProgress, fill, empty, modal, field, confirmDialog } from '../ui.js';

const kinds = { backup: 'Backup', restore: 'Restore', check: 'Verification', prune: 'Clean-up', heal: 'Repair', move: 'Move', replace: 'Replacement', copy: 'Second copy', strip: 'Change of old backups' };
const states = { running: 'Running', done: 'Done', partial: 'Finished with problems', failed: 'Failed', cancelled: 'Stopped' };

const fileErrors = (errors, total) => errors?.length > 0 && h('div',
  h('h3', `Files with problems (${fmt.num(Math.max(total || 0, errors.length))})`),
  h('div', { class: 'scroll-y' }, h('ul', { class: 'errors' }, errors.map((e) =>
    h('li', h('span', { class: 'path' }, fmt.osPath(e.path)), h('span', { class: 'sub' }, e.error, e.stale ? ' · the previous version was kept' : ''))))),
  total > errors.length && h('p', { class: 'muted' }, `Only the first ${fmt.num(errors.length)} are listed.`));

function resultDetail(job) {
  const r = job.result;
  if (!r) return null;
  if (job.kind === 'backup' && r.stats) return [
    manifest([['Files', fmt.num(r.stats.files), `${fmt.num(r.stats.files_new)} new, ${fmt.num(r.stats.files_changed)} changed`],
      ['Size', fmt.bytes(r.stats.bytes)], ['Sent', fmt.bytes(r.stats.bytes_uploaded)]]),
    fileErrors(r.errors, r.stats.errors)];
  if (job.kind === 'restore') return [
    manifest([['Files restored', fmt.num(r.files)], ['Size', fmt.bytes(r.bytes)], ['Left as they were', fmt.num(r.skipped)]]),
    fileErrors(r.errors)];
  if (job.kind === 'check') return [
    manifest([['Backup points', fmt.num(r.snapshots)], ['Parcels listed', fmt.num(r.packs)],
      ['Parcels downloaded and checked', fmt.num(r.packs_read), fmt.bytes(r.bytes_read)]]),
    r.repaired?.length > 0 && notice('ok', h('h3', 'Repaired'), h('p', 'These were wrong and are fine now.'), h('ul', r.repaired.map((p) => h('li', p)))),
    r.problems?.length > 0 && notice('bad', h('h3', 'Problems found'), h('ul', r.problems.map((p) => h('li', p)))),
    r.damaged_files?.length > 0 && h('div', h('h3', 'Damaged files'), h('ul', { class: 'errors scroll-y' }, r.damaged_files.map((p) => h('li', { class: 'path' }, fmt.osPath(p)))))];
  if (job.kind === 'prune') return manifest([['Freed now', fmt.bytes(r.deleted_bytes)], ['Set aside for deletion', fmt.bytes(r.trashed_bytes)], ['Still waiting', fmt.bytes(r.pending_bytes)]]);
  return null;
}

function openJob(id) {
  modal('Details', (close, signal) => {
    const box = h('div');
    fill(box, () => get(`/api/jobs/${encodeURIComponent(id)}`, { signal }), (j) => h('div',
      h('p', { class: 'lead' }, j.summary || `${kinds[j.kind] || j.kind}: ${states[j.state] || j.state}`),
      j.error && notice('bad', j.error),
      manifest([['Kind', kinds[j.kind] || j.kind], ['State', states[j.state] || j.state],
        ['Started', fmt.dateTime(j.started), j.trigger === 'schedule' ? 'by the schedule' : 'by you'],
        fmt.hasTime(j.finished) && ['Took', fmt.duration((Date.parse(j.finished) - Date.parse(j.started)) / 1000)]]),
      resultDetail(j)));
    return box;
  }, { wide: true });
}

export function activityView(root, app, [open]) {
  let depth = 'sample';
  const running = h('div'), list = h('div');
  const verify = section('Verify',
    h('p', 'Verifying proves the backup can still be read. Parcels are downloaded to this computer, decrypted and compared with their seals.'),
    radios('How thoroughly', [
      ['structure', 'Quick: is everything there?', 'Lists the storage and checks nothing is missing. Downloads very little.'],
      ['sample', 'Sample: 256 MB picked at random', 'Catches silent damage over time. This also runs on a schedule.'],
      ['all', 'Everything', 'Downloads the whole backup. Slow, and your provider may charge for the download.'],
    ], depth, (v) => { depth = v; }),
    h('div', { class: 'actions' },
      action('Verify now', async () => {
        if (depth === 'all' && !(await confirmDialog('Download everything?', 'This fetches the whole backup. Check the Cost page for your provider’s download fee first.', 'Verify everything'))) return;
        await post('/api/check', { read_data: depth !== 'structure', sample_mb: depth === 'sample' ? 256 : 0 });
        await load();
      }),
      action('Remove expired versions', async () => { await post('/api/prune', { dry_run: false }); await load(); }, 'quiet'),
      app.status.redundancy?.parity > 0 && action('Repair destinations', async () => { await post('/api/heal', { verify: false }); await load(); }, 'quiet')));
  replace(root, h('h1', 'Activity'), running, verify, section('History', list));
  let prog = null, progId = '';

  function show(job) {
    if (!job || job.state !== 'running') { replace(running); progId = ''; return; }
    if (progId !== job.id) { progId = job.id; prog = jobProgress(job); replace(running, prog); }
    prog.update(job);
  }

  async function load() {
    await fill(list, () => get('/api/jobs'), (jobs) => {
      show(jobs.find((j) => j.state === 'running'));
      if (!jobs.length) return empty('Nothing has happened yet', 'Backups, restores and checks will be listed here.');
      return h('table', { class: 'data stack history' },
        h('thead', h('tr', ['When', 'What', 'Outcome'].map((t) => h('th', { scope: 'col' }, t)), h('th', h('span', { class: 'visually-hidden' }, 'Details')))),
        h('tbody', jobs.map((j) => h('tr',
          h('td', { class: 'nowrap' }, fmt.dateTime(j.started)),
          h('th', { scope: 'row' }, kinds[j.kind] || j.kind, j.trigger === 'schedule' && h('span', { class: 'sub' }, 'scheduled')),
          h('td', h('span', { class: `tag ${j.state}` }, states[j.state] || j.state), h('span', { class: 'sub' }, j.error || j.summary || '')),
          h('td', { class: 'num' }, h('button', { type: 'button', class: 'btn quiet small', 'aria-label': `Details of ${kinds[j.kind]} ${fmt.dateTime(j.started)}`, onclick: () => openJob(j.id) }, 'Details'))))));
    });
  }
  load().then(async () => {
    if (open !== 'last-backup') return;
    const jobs = await get('/api/jobs').catch(() => []);
    const j = jobs.find((x) => x.kind === 'backup' && x.state !== 'running');
    if (j) openJob(j.id);
  });
  const off = subscribe((type, job) => {
    if (type !== 'job') return;
    if (job.state === 'running') show(job); else load();
  });
  return off;
}
