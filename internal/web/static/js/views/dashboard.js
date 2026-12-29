// "Am I safe?" first, then what is happening, what to fix, and what it costs.
import { h, replace } from '../dom.js';
import { get, post, subscribe } from '../api.js';
import * as fmt from '../format.js';
import { button, action, manifest, section, jobProgress, failure, loading, toast, confirmDialog } from '../ui.js';
import { replaceDialog } from '../replace.js';
import { copyRow } from '../copies.js';
import { priceKnown } from './cost.js';

const go = (hash) => () => { location.hash = hash; };

// The fix is chosen by the problem's code, never by the words of its sentence.
export function problemActions(code, redundant) {
  switch (code) {
    case 'never_backed_up': case 'stale': case 'last_failed': return ['backup'];
    case 'verify_failed': return ['full_check'];
    case 'destination_down': return redundant ? ['replace', 'signin'] : ['signin'];
    case 'degraded': return ['heal'];
    case 'suspicious_change': return ['dismiss', 'changes'];
    case 'backups_vanished': return ['seen', 'files_page'];
    case 'copy_has_more': return ['adopt', 'let_go'];
    case 'unverified': return ['check'];
    case 'partial': return ['files'];
    case 'over_budget': case 'cheaper_available': case 'almost_full': return ['cost'];
    case 'copy_down': case 'copy_stale': return ['sync_copy'];
    case 'copy_damaged': return ['repair_copy', 'full_check'];
    default: return [];
  }
}

const notes = {
  plain_secrets: 'A system keychain would keep them locked. Without one, anyone who can read your files on this computer can read them too.',
};

// The copies each copy problem can be about, in the order of the status.
function troubledCopies(copies) {
  const old = (c) => !fmt.hasTime(c.synced) || Date.now() - Date.parse(c.synced) > 13 * 864e5;
  const failed = (c) => !c.damaged && c.down && !c.away && !c.current;
  return {
    copy_damaged: copies.filter((c) => c.damaged),
    copy_has_more: copies.filter((c) => c.only_here > 0),
    copy_down: copies.filter(failed),
    copy_stale: copies.filter((c) => !c.damaged && !failed(c) && !c.current && old(c)),
  };
}

// Problems with their codes. There is one destination_down per destination that
// is down, in the order of the members, which tells which one each is about.
export function problemList(status) {
  const down = (status.members || []).filter((m) => m.down).map((m) => m.name);
  const copies = troubledCopies(status.copies || []);
  return (status.problems || []).map((text, i) => {
    const code = status.problem_codes?.[i] || '';
    return { text, code, destination: code === 'destination_down' ? down.shift() : undefined, copy: copies[code]?.shift() };
  });
}

function memberRow(m) {
  return h('li',
    h('span', h('strong', m.name),
      m.down && h('span', { class: 'sub' }, m.down),
      m.behind && h('span', { class: 'sub' }, m.down ? 'It is behind. It will be repaired by itself once it works again.' : 'It is behind. It will be repaired by itself.')),
    h('span', m.down ? h('span', { class: 'tag failed' }, 'not reachable')
      : m.behind ? h('span', { class: 'tag partial' }, 'behind') : h('span', { class: 'tag done' }, 'working')));
}

function verdict(s) {
  const last = s.last_backup;
  if (!last) {
    return [s.running?.kind === 'backup' ? 'warn' : 'none', 'Not yet', s.running?.kind === 'backup'
      ? 'Your first backup is running. Until it finishes, these files have one copy.'
      : 'Nothing has been backed up from this computer.'];
  }
  if (!s.healthy) {
    return ['warn', 'Attention', `Your last backup was ${fmt.ago(last.time)}, but something needs you.`];
  }
  if (s.paused) return ['warn', 'Paused', `Backups are paused. Changes since ${fmt.ago(last.time)} are not protected.`];
  return ['ok', 'Safe', `Yes. Your files were backed up ${fmt.ago(last.time)}.`];
}

export function dashboardView(root, app) {
  const head = h('div'), running = h('div', { class: 'running' }), body = h('div', loading());
  replace(root, head, running, body);
  let prog = null, progId = '', cost = null;

  function drawRunning(job) {
    if (!job || job.state !== 'running') { replace(running); prog = null; progId = ''; return; }
    if (progId !== job.id) { prog = jobProgress(job); progId = job.id; replace(running, prog); }
    prog.update(job);
  }

  const refresh = () => app.refresh().then(draw).catch(() => {});
  // Starts a job and shows it at once.
  const run = (label, path, body, cls = 'small', confirm) => action(label, async () => {
    if (confirm && !(await confirmDialog(...confirm))) return;
    drawRunning(await post(path, body));
  }, cls);
  // A drive that is not plugged in cannot be brought up to date.
  const syncButton = (label, copy, verify) => !copy?.away && run(label, '/api/copies/sync', { name: copy?.name || '', verify });
  function fix(id, problem) {
    switch (id) {
      case 'sync_copy': return syncButton('Bring up to date', problem.copy, false);
      case 'repair_copy': return syncButton('Read everything and repair', problem.copy, true);
      case 'backup': return run('Back up now', '/api/backup', { force: false });
      case 'full_check': return run('Run a full check', '/api/check', { read_data: true, sample_mb: 0 }, 'small',
        ['Download everything?', 'A full check fetches the whole backup. Your provider may charge for the download.', 'Check everything']);
      case 'check': return run('Check now', '/api/check', { read_data: true, sample_mb: 256 });
      case 'heal': return run('Heal now', '/api/heal', { verify: false });
      case 'replace': return problem.destination && button('Replace this destination', () => replaceDialog(app.status, problem.destination, refresh), 'small');
      case 'signin': return button('Update sign-in details', go(problem.destination ? `#/settings/signin/${encodeURIComponent(problem.destination)}` : '#/settings/storage'), 'small quiet');
      case 'dismiss': return action('All is well', async () => {
        if (!(await confirmDialog('Is everything as it should be?', 'Old versions are being kept until you confirm. After that they are removed again as your settings say.', 'Yes, all is well'))) return;
        await post('/api/alarm/dismiss');
        await refresh();
      }, 'small quiet');
      case 'seen': return action('I have seen this', async () => {
        if (!(await confirmDialog('Clean up old backups again?', 'If you do not know who deleted them, change the password of your storage first.', 'Yes, go on'))) return;
        await post('/api/vanished/dismiss');
        await refresh();
      }, 'small quiet');
      case 'files_page': return button('See what is there', go('#/files'), 'small');
      case 'adopt': return !problem.copy?.away && run('Put them back', '/api/copies/adopt', { name: problem.copy?.name });
      case 'let_go': return action('Give them up', async () => {
        if (!(await confirmDialog('Give these backups up?', `They are deleted from the copy “${problem.copy.name}” after 30 days, and then they are gone.`, 'Give them up', 'danger'))) return;
        await post('/api/copies/let-go', { name: problem.copy.name });
        await refresh();
      }, 'small quiet');
      case 'changes': return button('Look at the changes', go('#/files/changes'), 'small');
      case 'files': return button('Show which files', go('#/activity/last-backup'), 'small');
      case 'cost': return button('Compare costs', go('#/cost'), 'small');
      default: return null;
    }
  }
  const problemRow = (p) => {
    const buttons = problemActions(p.code, app.status.redundancy?.parity > 0).map((id) => fix(id, p)).filter(Boolean);
    return h('li', h('span', p.text, notes[p.code] && h('span', { class: 'sub' }, notes[p.code])),
      buttons.length > 0 && h('div', { class: 'problem-actions' }, buttons));
  };

  // A computer that only gets files back has nothing to be behind with.
  function drawRestoreOnly(s) {
    replace(head, h('div', { class: 'verdict ok' },
      h('p', { class: 'mark' }, 'Open'),
      h('h1', 'You can get files back from your backup here.'),
      h('div', { class: 'actions' }, button('Get files back', go('#/files')), button('Back up this computer, too…', go('#/setup'), 'quiet')),
      h('p', { class: 'help' }, 'This computer only reads the backup. It changes nothing there, and it is not backed up itself.')));
    drawRunning(s.running);
    replace(body,
      s.problems?.length > 0 && section('Good to know', h('ul', { class: 'problems' }, problemList(s).map(problemRow))),
      section('Reading from', h('ul', { class: 'paths' }, (s.members || []).map(memberRow))));
  }

  function draw() {
    const s = app.status;
    if (s.restore_only) return drawRestoreOnly(s);
    const [kind, mark, sentence] = verdict(s);
    const busy = s.running?.state === 'running';
    const last = s.last_backup;
    replace(head, h('div', { class: `verdict ${kind}` },
      h('p', { class: 'mark' }, mark),
      h('h1', sentence),
      h('div', { class: 'actions' },
        action('Back up now', async () => { const j = await post('/api/backup', { force: false }); drawRunning(j); }, '', { disabled: busy }),
        (!s.simple || s.paused) && action(s.paused ? 'Resume schedule' : 'Pause schedule', async () => {
          await post('/api/pause', { paused: !s.paused });
          await app.refresh(); draw();
        }, 'quiet'),
        button(s.simple ? 'Get files back' : 'Restore files', go('#/files'), 'quiet')),
      busy && h('p', { class: 'help' }, 'Another job can start once the one below has finished.')));
    drawRunning(s.running);

    const stats = s.stats;
    replace(body,
      s.problems?.length > 0 && section(s.healthy ? 'Good to know' : 'To fix',
        h('ul', { class: 'problems' }, problemList(s).map(problemRow))),
      h('div', { class: 'two-col' },
        section(s.simple ? 'Your backup' : 'Voyage log', manifest([
          ['Last backup', last ? fmt.dateTime(last.time) : 'never',
            last && `${fmt.plural(last.stats.files, 'file')}, ${fmt.bytes(last.stats.bytes)}; ${fmt.bytes(last.stats.bytes_uploaded)} sent`],
          last?.stats.errors > 0 && ['Not readable', fmt.plural(last.stats.errors, 'file'), h('a', { href: '#/activity/last-backup' }, 'see which')],
          ['Next backup', s.paused ? 'paused' : fmt.hasTime(s.next_backup) ? fmt.dateTime(s.next_backup) : 'when you ask', fmt.hasTime(s.next_backup) && !s.paused && fmt.ago(s.next_backup)],
          !s.simple && ['Last verified', fmt.hasTime(s.last_verified) ? fmt.ago(s.last_verified) : 'not yet', h('a', { href: '#/activity' }, 'verify now')],
        ])),
        !s.simple && section('In the hold', manifest([
          stats && ['Space used', fmt.bytes(stats.stored_bytes + stats.trash_bytes),
            stats.trash_bytes > 0 && `${fmt.bytes(stats.trash_bytes)} of it waiting to be deleted`],
          stats && ['Backup points', fmt.num(stats.snapshots), `all of them together take ${fmt.bytes(stats.stored_bytes)}`],
          ['Cost', cost ? (priceKnown(cost) ? `about ${fmt.money(cost.current_usd)} a month` : 'price not known') : '…',
            h('a', { href: '#/cost' }, cost && priceKnown(cost) && cost.saving_usd >= 0.5 ? `save ${fmt.money(cost.saving_usd)} a month` : 'compare providers')],
        ]))),
      !s.simple && section('Stored with',
        s.redundancy?.parity > 0 && h('p', `Any ${s.redundancy.data} of ${s.redundancy.data + s.redundancy.parity} can restore everything.`),
        h('ul', { class: 'paths' }, (s.members?.length ? s.members : (s.destinations || []).map((name) => ({ name }))).map(memberRow)),
        s.copies?.length > 0 && [h('h3', 'Second copies'), h('ul', { class: 'paths' }, s.copies.map((c) => copyRow(c, !c.current && syncButton('Bring up to date', c, false))))]));
  }

  draw();
  const off = subscribe((type, data) => {
    if (type === 'job') {
      app.status.running = data.state === 'running' ? data : null;
      if (data.state === 'running') drawRunning(data);
      else {
        toast(data.summary || data.error || `The ${data.kind} has finished.`, data.state === 'done' ? 'ok' : 'bad');
        app.refresh().then(draw).catch(() => {});
      }
    } else if (type === 'status') draw();
  });
  app.refresh().then(draw).catch((e) => replace(body, failure(e)));
  get('/api/cost').then((c) => { cost = c; draw(); }).catch(() => {});
  const tick = setInterval(() => app.refresh().then(draw).catch(() => {}), 60000);
  return () => { off(); clearInterval(tick); };
}
