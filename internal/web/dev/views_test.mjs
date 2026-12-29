// Runs views against a minimal DOM, and the API client against the mock
// server. Started by TestViews, which copies static/js to the folder given as
// the argument.
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import { join } from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';

class Node extends EventTarget {
  constructor(tag) { super(); this.tag = tag; this.childNodes = []; this.attrs = {}; }
  append(...nodes) { for (const n of nodes) { n.remove(); n.parent = this; this.childNodes.push(n); } }
  replaceChildren() { this.childNodes = []; }
  remove() { if (this.parent) this.parent.childNodes = this.parent.childNodes.filter((n) => n !== this); }
  replaceWith(n) { const l = this.parent.childNodes; n.parent = this.parent; l[l.indexOf(this)] = n; }
  get firstChild() { return this.childNodes[0]; }
  get lastChild() { return this.childNodes.at(-1); }
  setAttribute(k, v) { this.attrs[k] = v; }
  removeAttribute(k) { delete this.attrs[k]; }
  getAttribute(k) { return this.attrs[k] ?? null; }
  get text() { return this.data ?? this.childNodes.map((n) => n.text).join(''); }
  set textContent(v) { this.childNodes = []; this.append(document.createTextNode(v)); }
  get textContent() { return this.text; }
  get classList() { return { add() {}, remove() {}, toggle() {} }; }
  get dataset() { return {}; }
  get style() { return { setProperty() {} }; }
  showModal() { this.open = true; }
  close() { if (this.open) { this.open = false; this.dispatchEvent(new Event('close')); } }
  click() { this.dispatchEvent(new Event('click')); }
  focus() {}
  * all() { yield this; for (const n of this.childNodes) yield* n.all(); }
  querySelector() { return null; }
  querySelectorAll() { return []; }
}
const toasts = new Node('div');
globalThis.Node = Node;
globalThis.document = {
  body: new Node('body'),
  createElement: (t) => new Node(t),
  createElementNS: (_, t) => new Node(t),
  createTextNode: (s) => Object.assign(new Node('#text'), { data: String(s) }),
  getElementById: () => toasts,
  querySelectorAll: () => [],
};
globalThis.matchMedia = () => ({ matches: false });
const realFetch = globalThis.fetch;

const answers = {}, sent = [];
globalThis.fetch = async (path, init) => {
  const body = init.body && JSON.parse(init.body);
  sent.push([`${init.method} ${path}`, body]);
  const a = answers[`${init.method} ${path}`];
  return new Response(JSON.stringify(typeof a === 'function' ? a(body) : a ?? {}));
};
const settle = () => new Promise((r) => setTimeout(r, 20));
const find = (root, test) => { const n = [...root.all()].filter(test); assert.ok(n.length, `not found: ${test}`); return n; };
const press = async (root, label) => { for (const b of find(root, (n) => n.tag === 'button' && n.text === label)) b.click(); await settle(); };
const last = (route) => sent.filter(([r]) => r === route).at(-1)?.[1];
const load = (name) => import(pathToFileURL(join(process.argv[2], name)));

// Every save sends what the page shows, not only the first one.
{
  const { settingsView } = await load('views/settings.js');
  answers['GET /api/config'] = { sources: ['/a'], excludes: [], destinations: [], schedule: { mode: 'interval', every_minutes: 60 }, retention: { daily: 7 }, limits: {} };
  answers['PUT /api/config'] = (body) => body;
  answers['GET /api/keys'] = answers['GET /api/storage-types'] = [];
  const root = new Node('main');
  settingsView(root, {}, []);
  await settle();
  const list = find(root, (n) => n.tag === 'select')[0];
  assert.match(list.childNodes[0].text, /^Every hour \(Recommended\)/);
  assert.equal(list.value, '60');
  for (const [value, mode, every, words] of [['manual', 'manual', 60, /Nothing is backed up until/], ['daily', 'daily', 60, /catches up/], ['15', 'interval', 15, /Every 15 minutes, day and night, .*within about 15 minutes/], ['60', 'interval', 60, /Every hour, day and night, .*within about an hour/]]) {
    list.value = value;
    list.dispatchEvent(new Event('change'));
    assert.match(root.text, words);
    assert.equal([...root.all()].some((n) => n.attrs.type === 'time'), mode === 'daily');
    await press(root, 'Save schedule');
    const { schedule } = last('PUT /api/config');
    assert.deepEqual([schedule.mode, schedule.every_minutes], [mode, every]);
  }
  assert.equal(last('PUT /api/config').schedule.at, '02:30');
  // An interval set by the command line is shown, not changed.
  const { scheduleEditor } = await load('views/setup.js');
  const odd = { mode: 'interval', every_minutes: 90 };
  const select = find(scheduleEditor(odd), (n) => n.tag === 'select')[0];
  assert.deepEqual([select.value, select.childNodes.some((o) => o.text === 'Every 90 minutes'), odd.every_minutes], ['90', true, 90]);
}

// Updates: found, installed, and one that was taken back.
{
  const { updatesView } = await load('updates.js');
  const cfg = { updates: 'auto' };
  let state = { version: '1.0.0', source: true, can_install: true };
  answers['GET /api/update'] = () => state;
  answers['POST /api/update/check'] = () => (state = { ...state, available: '2.0.0', notes: 'Better.' });
  answers['POST /api/update/install'] = () => (state = { ...state, busy: 'waiting' });
  const el = updatesView(cfg, () => new Node('div'));
  await settle();
  await press(el, 'Check now');
  assert.match(el.text, /Version 2\.0\.0 is available.*Better/);
  await press(el, 'Update now');
  assert.match(el.text, /as soon as nothing else is running/);
  el.stop();
  state = { version: '1.0.0', source: true, can_install: true, available: '2.0.0', failed: '2.0.0' };
  const failed = updatesView(cfg, () => new Node('div'));
  await settle();
  assert.match(failed.text, /previous one was put back.*Try again/);
  failed.stop();
  state = { version: '1.0.0', source: false };
  const none = updatesView(cfg, () => new Node('div'));
  await settle();
  assert.match(none.text, /without a place to get updates/);
  assert.ok(!none.choice);
}

// Moving keeps the redundancy the recommendation was made for.
{
  const { costView } = await load('views/cost.js');
  const plan = { id: 'x', provider: 'X', name: 'Storage', backend: 'local' };
  const ranked = { plan, cost: { total_usd: 1, storage_usd: 1, egress_usd: 0, retrieval_usd: 0 }, yearly_usd: 12, full_restore_usd: 0 };
  answers['GET /api/storage-types'] = [{ name: 'local', title: 'Folder', fields: [{ key: 'path', label: 'Folder', required: true }] }];
  answers['POST /api/recommend'] = { best: [ranked], ranking: [ranked], monthly_usd: 1, references: [] };
  answers['POST /api/test-destination'] = { ok: true, exists: false };
  answers['POST /api/move'] = { id: 'j', kind: 'move', state: 'running', progress: {} };
  for (const redundancy of [{ data: 1, parity: 1 }, { data: 2, parity: 1 }, { data: 1, parity: 2 }]) {
    const best = Array(redundancy.data + redundancy.parity).fill(ranked);
    answers['GET /api/cost'] = { stored_gb: 100, current: best, current_usd: 9, best, best_usd: 1, saving_usd: 8, move_cost_usd: 0, payback_months: 0, references: [{ name: 'Backblaze', monthly_usd: 9 }] };
    const root = new Node('main');
    document.body.replaceChildren();
    const stop = costView(root, { status: { redundancy } });
    await settle();
    await press(root, 'Move…');
    for (const i of find(document.body, (n) => n.tag === 'input')) { i.value = '/x'; for (const e of ['input', 'change']) i.dispatchEvent(new Event(e)); }
    await press(document.body, 'Test connection');
    await press(document.body, 'Start the move');
    await press(document.body, 'Move');
    assert.deepEqual(last('POST /api/move')?.redundancy, redundancy);
    assert.equal(last('POST /api/move').destinations.length, best.length);
    stop();
  }
}
// The event parser does not care where the chunks of the stream end.
{
  const { sseParser } = await load('sse.js');
  const stream = ': hello\r\n\r\nevent: job\r\ndata: {"a":1}\r\n\r\nevent: log\ndata: one\ndata:two\ndata:\n\ndata: bare\r\r: beat\n\nevent: status\ndata: ü\n\nevent: job\ndata: unfinished';
  const want = [['job', '{"a":1}'], ['log', 'one\ntwo\n'], ['message', 'bare'], ['status', 'ü']];
  const run = (chunks) => { const got = []; const push = sseParser((t, d) => got.push([t, d])); chunks.forEach(push); return got; };
  for (let i = 0; i <= stream.length; i++) assert.deepEqual(run([stream.slice(0, i), '', stream.slice(i)]), want, `split at ${i}`);
  assert.deepEqual(run([...stream]), want);
}

// A risky plan is not in the ranking, but shows its price and can be chosen.
{
  const { rankingTable } = await load('storage.js');
  const of = (id, more) => ({ plan: { id, provider: id, name: 'S3', backend: 's3', ...more }, cost: { total_usd: 3 }, yearly_usd: 36, full_restore_usd: 0 });
  const picked = [];
  const el = rankingTable([of('safe'), { ...of('young', { risk: 'it is new' }), excluded: 'not chosen by default: it is new' },
    { ...of('gone', { unsupported: 'closed' }), excluded: 'closed' }], { onChoose: (r) => picked.push(r.plan.id) });
  const buttons = find(el, (n) => n.tag === 'button' && n.text === 'Choose');
  assert.equal(buttons.length, 2);
  buttons[1].click();
  assert.deepEqual(picked, ['young']);
  for (const text of ['1 with a risk', '$3.00 a month. Careful: it is new.', '1 not considered']) assert.ok(el.text.includes(text), text);
}

// The button of a problem follows from its code, not from its words.
{
  const { dashboardView, problemActions, problemList } = await load('views/dashboard.js');
  const table = {
    never_backed_up: ['backup'], stale: ['backup'], last_failed: ['backup'], verify_failed: ['full_check'],
    degraded: ['heal'], suspicious_change: ['dismiss', 'changes'], unverified: ['check'], partial: ['files'],
    over_budget: ['cost'], cheaper_available: ['cost'], almost_full: ['cost'], plain_secrets: [], not_configured: [], something_new: [],
  };
  for (const [code, actions] of Object.entries(table)) assert.deepEqual(problemActions(code, true), actions, code);
  assert.deepEqual(problemActions('destination_down', true), ['replace', 'signin']);
  assert.deepEqual(problemActions('destination_down', false), ['signin']);

  const status = {
    configured: true, problems: ['Password? Cost!', 'Nothing matches here.', 'Also down.', 'Words about back up.'],
    problem_codes: ['destination_down', 'suspicious_change', 'destination_down', 'mystery'],
    members: [{ name: 'zulu', down: 'no answer' }, { name: 'alpha', behind: true }, { name: 'mike', down: 'refused' }],
    destinations: ['zulu', 'alpha', 'mike'], redundancy: { data: 2, parity: 1 },
  };
  assert.deepEqual(problemList(status).map((p) => p.destination), ['zulu', undefined, 'mike', undefined]);
  answers['GET /api/cost'] = { stored_gb: 1, current: [], unknown_pricing: ['alpha'] };
  const root = new Node('main');
  const stop = dashboardView(root, { status, refresh: async () => status });
  await settle();
  const rows = find(root, (n) => n.tag === 'li' && n.parent.attrs.class === 'problems');
  const labels = rows.map((li) => [...li.all()].filter((n) => n.tag === 'button').map((n) => n.text));
  assert.deepEqual(labels, [['Replace this destination', 'Update sign-in details'], ['All is well', 'Look at the changes'], ['Replace this destination', 'Update sign-in details'], []]);
  for (const text of ['not reachable', 'refused', 'will be repaired by itself', 'price not known']) assert.ok(root.text.includes(text), text);

  // Replacing sends the old name and the new storage.
  answers['GET /api/storage-types'] = [{ name: 'local', title: 'Folder', fields: [{ key: 'path', label: 'Folder', required: true }] }];
  const plan = { id: 'x', provider: 'Xeno', name: 'Storage', backend: 'local' };
  answers['POST /api/recommend'] = { ranking: [{ plan, cost: { total_usd: 1 }, yearly_usd: 12, full_restore_usd: 0 }] };
  answers['POST /api/test-destination'] = { ok: true, exists: false };
  answers['POST /api/replace'] = { id: 'r', kind: 'replace', state: 'done', progress: {} };
  document.body.replaceChildren();
  find(root, (n) => n.tag === 'button' && n.text === 'Replace this destination')[0].click();
  await settle();
  await press(document.body, 'Choose');
  for (const i of find(document.body, (n) => n.tag === 'input' && n.attrs.type === 'text')) { i.value = '/new'; i.dispatchEvent(new Event('input')); }
  await press(document.body, 'Test connection');
  await press(document.body, 'Replace it');
  await press(document.body, 'Replace');
  const body = last('POST /api/replace');
  assert.equal(body.name, 'zulu');
  assert.deepEqual([body.with.name, body.with.plan_id, body.with.params.path], ['xeno', 'x', '/new']);
  stop();
}

// With a price unknown, nothing is claimed about what the user pays now.
{
  const { costView, payback } = await load('views/cost.js');
  const plan = { id: 'x', provider: 'X', name: 'Storage', backend: 'local' };
  const ranked = { plan, cost: { total_usd: 1, storage_usd: 1, egress_usd: 0, retrieval_usd: 0 }, yearly_usd: 12, full_restore_usd: 0 };
  answers['POST /api/recommend'] = { ranking: [ranked], monthly_usd: 1, references: [] };
  const references = [{ name: 'Backblaze', monthly_usd: 9 }];
  for (const [current, unknown_pricing] of [[[], ['nas']], [[ranked], ['nas']], [[], undefined]]) {
    answers['GET /api/cost'] = { stored_gb: 100, current, unknown_pricing, current_usd: current.length, best: [ranked], best_usd: 1, saving_usd: 8, move_cost_usd: 0, payback_months: -1, references };
    const root = new Node('main');
    const stop = costView(root, { status: {} });
    await settle();
    const top = root.childNodes[1].text;
    assert.doesNotMatch(top, /You pay|You could pay|Save \$|less than|cheaper|same as/);
    assert.match(top, unknown_pricing ? /“nas” is not known/ : /price of your storage is not known/);
    find(root, (n) => n.tag === 'table');
    stop();
  }
  assert.match(payback(-1), /never/);
  assert.equal(payback(0), 'straight away');
}

// Opening a backup walks down the folders that only hold one folder.
{
  const { descend } = await load('views/files.js');
  const dir = (path) => ({ type: 'dir', path, name: path });
  const tree = { '/': [dir('/C')], '/C': [dir('/C/Users')], '/C/Users': [dir('/C/Users/a'), dir('/C/Users/b')] };
  assert.equal((await descend(async (p) => tree[p])).path, '/C/Users');
  assert.equal((await descend(async () => [{ type: 'file', path: '/only', name: 'only' }])).path, '/');
  assert.equal((await descend(async () => [])).path, '/');
  const endless = await descend(async (p) => [dir(`${p}x`)]);
  assert.equal(endless.path, `/${'x'.repeat(20)}`);
  assert.equal(endless.rows[0].path, `/${'x'.repeat(21)}`);
}

// Leaving things out: groups have checkboxes, the text field has the rest.
{
  const sel = await load('selection.js');
  const all = sel.withGroup(['*.iso'], 'games', true);
  assert.deepEqual(all, ['*.iso', 'group:games']);
  assert.deepEqual(sel.plainExcludes(all), ['*.iso']);
  assert.deepEqual(sel.withPlain(all, ' node_modules \n\n*.tmp'), ['node_modules', '*.tmp', 'group:games']);
  assert.deepEqual(sel.withGroup(all, 'games', false), ['*.iso']);
  assert.equal(sel.folderPattern('C:\\a'), 'C:\\a\\');
  assert.equal(sel.folderPattern('/home/a'), '/home/a/');
  assert.equal(sel.folderPattern('C:\\'), 'C:\\');
  const usage = { bytes: 100, files: 10, groups: [{ id: 'games', name: 'Games', bytes: 30, files: 3 }, { id: 'blockchain', name: 'Chains', bytes: 0, files: 0 }], folders: [{ path: '/h/big', bytes: 40, files: 4 }, { path: '/h/big/in', bytes: 10, files: 1 }, { path: '/h/bigger', bytes: 5, files: 1 }] };
  assert.equal(sel.toggledGroup(usage, 'games', true).bytes, 70);
  assert.equal(sel.toggledGroup(usage, 'games', false).bytes, 100);
  const less = sel.withoutFolder(usage, '/h/big');
  assert.deepEqual([less.bytes, less.folders.length], [50, 1]);

  let excludes = ['*.iso'];
  answers['POST /api/usage'] = () => usage;
  const measure = sel.measurement(() => ({ sources: ['/h'], excludes }), 0);
  const view = sel.spaceView(measure, { excludes: () => excludes, setExcludes: (next) => { excludes = next; } });
  view.changed();
  await settle();
  assert.match(view.el.text, /Games: 30 B/);
  assert.doesNotMatch(view.el.text, /Chains/);
  const box = find(view.el, (n) => n.attrs.type === 'checkbox')[0];
  box.checked = true;
  box.dispatchEvent(new Event('change'));
  assert.match(view.el.text, /70 B/);
  await settle();
  assert.deepEqual(last('POST /api/usage'), { sources: ['/h'], excludes: ['*.iso', 'group:games'] });
  assert.equal(find(view.el, (n) => n.tag === 'textarea')[0].value, '*.iso');
  await press(view.el, 'Leave out');
  assert.ok(excludes.includes('/h/big/'));

  // The fast scan comes first, but only a click may start it, as Windows then
  // asks for permission. What follows does not ask again.
  const quick = sel.spaceView(measure, { excludes: () => excludes, setExcludes: (next) => { excludes = next; }, onDemand: true, canFast: true });
  measure.usage = null;
  const before = sent.length;
  quick.changed();
  await settle();
  assert.equal(sent.length, before);
  assert.equal(find(quick.el, (n) => n.tag === 'button')[0].text, 'Scan my files');
  assert.doesNotMatch(view.el.text, /Scan my files/);
  // Choosing the way changes the words, and starts nothing.
  assert.match(quick.el.text, /Windows may ask for your permission/);
  const more = find(quick.el, (n) => n.attrs['aria-haspopup'] === 'menu')[0];
  more.click();
  assert.equal(more.attrs['aria-expanded'], 'true');
  await press(quick.el, 'Normal scan');
  assert.equal(sent.length, before);
  assert.match(quick.el.text, /It needs no permission/);
  assert.doesNotMatch(quick.el.text, /Windows may ask for your permission/);
  await press(quick.el, 'Scan my files');
  assert.equal(last('POST /api/usage').fast, false);
  await press(quick.el, 'Fast scan (recommended)');
  assert.equal(last('POST /api/usage').fast, false);
  find(quick.el, (n) => n.tag === 'button' && n.text === 'Scan again')[0].click();
  assert.match(quick.el.text, /Checking the figures again/);
  await settle();
  assert.equal(last('POST /api/usage').fast, true);
  measure.usage = null;
  quick.changed();
  find(quick.el, (n) => n.tag === 'button')[0].click();
  assert.match(quick.el.text, /blinking shield/);
  await settle();
  assert.equal(last('POST /api/usage').fast, true);
  excludes = [];
  answers['POST /api/usage'] = () => ({ ...usage, fast_error: 'permission was not given' });
  quick.changed();
  await settle();
  assert.equal(last('POST /api/usage').fast, undefined);
  assert.match(quick.el.text, /from the normal scan[^]*permission was not given[^]*Scan again/);
  measure.stop();
}

// What belongs to a group but may matter is shown before and after the choice,
// and things in unusual places are offered, never taken.
{
  const sel = await load('selection.js');
  assert.deepEqual(sel.singles(['*.iso', 'group:games', 'group:games:C:\\Old\\']), ['group:games:C:\\Old\\']);
  assert.equal(sel.singlePath('group:games:C:\\Old\\'), 'C:\\Old');
  assert.deepEqual(sel.withGroup(['group:games', 'group:games:/x/'], 'games', false), ['group:games:/x/']);
  assert.deepEqual(sel.withPlain(['group:games:/x/', 'old'], 'new'), ['new', 'group:games:/x/']);

  let excludes = [];
  const file = { path: '/p/<b>data</b>', bytes: 9, mod_time: '2026-12-01T00:00:00Z', why: 'database' };
  answers['POST /api/usage'] = () => ({
    bytes: excludes.includes('group:games:/old/') ? 80 : 100, files: 10, monthly_usd: 1.5, saving_usd: { system: 0.4, 'group:games:/old/': 0.3 }, folders: [], restless: [{ path: '/p/mail.pst', bytes: 7, mod_time: '2026-12-01T00:00:00Z' }],
    groups: [{ id: 'system', name: 'Programs', bytes: 30, files: 3, kept: 0, personal: 3, personal_files: [file] }, { id: 'games', name: 'Games', bytes: 5, files: 1, kept: 2, personal: 0 }],
    suggestions: excludes.includes('group:games:/old/') ? [] : [{ group: 'games', path: '/old', pattern: 'group:games:/old/', why: 'it contains steam_api.dll', files: 4, bytes: 20, kept: 1, personal: 0 }],
  });
  const measure = sel.measurement(() => ({ sources: ['/p'], excludes }), 0);
  const view = sel.spaceView(measure, { excludes: () => excludes, setExcludes: (next) => { excludes = next; } });
  view.changed();
  await settle();
  for (const text of ['Programs: 30 B, $0.40 a month', 'Before you choose this: 3 things', '<b>data</b>', 'a database', 'and 2 more', '2 files with saved games', 'it contains steam_api.dll', '1 saved game would stay']) assert.ok(view.el.text.includes(text), text);
  assert.deepEqual(excludes, []);
  assert.match(view.el.text, /Large files that keep changing.*\/p\/mail\.pst7 B/);
  await press(view.el, 'Leave out'); // both of them
  assert.deepEqual(excludes, ['group:games:/old/', '/p/mail.pst']);
  assert.doesNotMatch(view.el.text, /keep changing/);
  assert.match(view.el.text, /80 B/);
  assert.match(view.el.text, /Left out one by one/);
  await press(view.el, 'Back up again');
  assert.deepEqual(excludes, ['/p/mail.pst']);
  excludes = [];
  const box = find(view.el, (n) => n.attrs.type === 'checkbox')[0];
  box.checked = true;
  box.dispatchEvent(new Event('change'));
  await press(view.el, 'Back this up');
  assert.deepEqual(excludes, ['group:system', '!/p/<b>data</b>']);
  assert.equal(find(view.el, (n) => n.tag === 'textarea')[0].value, '!/p/<b>data</b>');
  measure.stop();
}

// Old backups change only after a look at what that means.
{
  const { historyView } = await load('history.js');
  answers['GET /api/history/usage'] = { snapshots: 4, bytes: 100, old_bytes: 60, items: [{ path: 'C:\\vm', dir: true, files: 2, versions: 3, bytes: 50, gone: false }, { path: 'C:\\a.pst', dir: false, files: 1, versions: 3, bytes: 5, gone: true }] };
  answers['POST /api/history/strip/preview'] = { snapshots: 4, files: 2, bytes: 50, saving_usd: 0.31, undo_days: 7 };
  answers['POST /api/history/strip'] = { id: 's', kind: 'strip', state: 'running', progress: {} };
  document.body.replaceChildren();
  const view = historyView();
  await press(view, 'Show what fills the history');
  for (const text of ['60 B more', '2 files in it', '3 old versions', 'deleted since']) assert.ok(view.text.includes(text), text);
  const before = sent.length;
  find(view, (n) => n.tag === 'button' && n.text === 'Take out…')[0].click();
  await settle();
  assert.deepEqual(last('POST /api/history/strip/preview'), { excludes: ['C:\\vm\\'] });
  assert.match(document.body.text, /\$0\.31 a month/);
  assert.ok(!sent.slice(before).some(([r]) => r === 'POST /api/history/strip'));
  await press(document.body, 'Take it out');
  assert.deepEqual(last('POST /api/history/strip'), { excludes: ['C:\\vm\\'] });
}

// Second copies: the fix of each problem goes to the copy it is about.
{
  const { dashboardView, problemList } = await load('views/dashboard.js');
  const status = {
    configured: true, healthy: false, problems: ['a', 'b', 'c'], problem_codes: ['copy_damaged', 'copy_down', 'copy_stale'],
    copies: [{ name: 'away', synced: '2020-01-01T00:00:00Z', away: true }, { name: 'full', down: 'disk full' }, { name: 'bad', damaged: 'a parcel' }],
  };
  assert.deepEqual(problemList(status).map((p) => p.copy.name), ['bad', 'full', 'away']);
  answers['POST /api/copies/sync'] = { id: 'c', kind: 'copy', state: 'running', progress: {} };
  const root = new Node('main');
  const stop = dashboardView(root, { status, refresh: async () => status });
  await settle();
  for (const text of ['Second copies', 'not connected', 'Not filled yet']) assert.ok(root.text.includes(text), text);
  await press(root, 'Read everything and repair');
  assert.deepEqual(last('POST /api/copies/sync'), { name: 'bad', verify: true });
  stop();
}

// Settings: history presets fill in the rules, and a removed copy is not saved again.
{
  const { settingsView } = await load('views/settings.js');
  const copies = [{ name: 'drive', type: 'local' }];
  answers['GET /api/config'] = { sources: ['/a'], excludes: ['group:games'], destinations: [], copies, retention: { daily: 7 }, limits: {}, schedule: { mode: 'manual' } };
  answers['GET /api/suggest'] = { exclude_groups: [{ id: 'games', name: 'Games' }], history: [{ id: 'month', name: '30 days', policy: { within_ns: 2592e12 } }] };
  answers['GET /api/keys'] = answers['GET /api/storage-types'] = [];
  answers['DELETE /api/copies/drive'] = () => { answers['GET /api/config'] = { ...answers['GET /api/config'], copies: [] }; return { ok: true }; };
  document.body.replaceChildren();
  const root = new Node('main');
  const stop = settingsView(root, {}, []);
  await settle();
  find(root, (n) => n.attrs.type === 'radio' && n.value === 'month')[0].dispatchEvent(new Event('change'));
  // The first "Remove" is the folder's, the last the copy's.
  find(root, (n) => n.tag === 'button' && n.text === 'Remove' && n.attrs['aria-label'] === 'Remove drive')[0].click();
  await settle();
  await press(document.body, 'Remove');
  assert.ok(root.text.includes('No second copy yet.'));
  await press(root, 'Save retention');
  const saved = last('PUT /api/config');
  assert.deepEqual([saved.copies, saved.retention, saved.excludes], [[], { within_ns: 2592e12 }, ['group:games']]);
  stop();
}

// Setup sends the history choice, and a copy at home that fails does not undo it.
{
  const { setupView } = await load('views/setup.js');
  globalThis.window = { scrollTo() {}, addEventListener() {} };
  answers['GET /api/suggest'] = { sources: ['/a'], default_history: 'long', passphrase: 'first-one', backup_apps: [{ id: 'other', name: 'Otherly', logs: true }], exclude_groups: [],
    history: [{ id: 'none', name: 'Newest', extra_percent: 0 }, { id: 'long', name: 'Long', extra_percent: 50 }] };
  answers['POST /api/usage'] = { bytes: 400e9, files: 10, errors: 0, groups: [], folders: [] };
  answers['GET /api/backup-apps/other'] = { sources: ['/b'], excludes: ['/b/tmp/', '*.iso'], own: ['/b/tmp/'], bytes: 1e12, files: 5, notes: ['A note.'] };
  answers['POST /api/backup-apps/other/history'] = { old_versions: [0, 60e9], since: new Date(Date.now() - 3 * 365.2 * 864e5).toISOString(), month_bytes: 5e9, folders: [{ path: '/b/mail', bytes: 9e9 }] };
  answers['POST /api/passphrase'] = ({ entropy }) => ({ passphrase: `made-with-${entropy.length}` });
  answers['GET /api/storage-types'] = [{ name: 'local', title: 'Folder', fields: [{ key: 'path', label: 'Folder', required: true }] }];
  answers['POST /api/recommend'] = { best: [], ranking: [], monthly_usd: 0, references: [] };
  answers['POST /api/test-destination'] = { ok: true, exists: false };
  answers['POST /api/setup'] = { repo_id: 'r', recovery_key: 'AAAAA-BBBBB' };
  answers['POST /api/copies'] = () => ({ ok: true });
  globalThis.fetch = ((real) => async (path, init) => (path === '/api/copies'
    ? (sent.push([`${init.method} ${path}`, JSON.parse(init.body)]), new Response('{"error":"No drive there."}', { status: 400 }))
    : real(path, init)))(globalThis.fetch);
  const measured = () => new Promise((r) => setTimeout(r, 450));
  // Where the fast scan is possible, the page waits for a choice, and going on
  // without one measures in the normal way.
  {
    const suggest = answers['GET /api/suggest'];
    answers['GET /api/suggest'] = { ...suggest, fast_scan: true };
    const count = () => sent.filter(([r]) => r === 'POST /api/usage').length, before = count();
    const root = new Node('main');
    const stop = setupView(root, { guard() {}, unguard() {}, wizardDone() {} });
    await measured();
    assert.equal(count(), before);
    await press(root, 'Choose storage');
    await measured();
    assert.equal(count(), before + 1);
    assert.equal(last('POST /api/usage').fast, undefined);
    stop();
    answers['GET /api/suggest'] = suggest;
  }
  // The steps before the backup is made open from the top, those after it do not,
  // and nothing is made while something is missing.
  {
    const root = new Node('main');
    const stop = setupView(root, { guard() {}, unguard() {}, wizardDone() {} });
    const steps = () => [...root.all()].filter((n) => n.tag === 'button' && n.attrs['aria-label']?.startsWith('Step ')).map((n) => n.attrs['aria-label']);
    const step = async (no) => { find(root, (n) => n.attrs['aria-label']?.startsWith(`Step ${no}:`))[0].click(); await settle(); };
    await step(3); // before the first step has loaded
    await measured();
    assert.match(root.text, /Choose the passphrase.*first-one/);
    assert.deepEqual(steps(), ['Step 1: What to back up', 'Step 2: Where to store it']);
    const setups = () => sent.filter(([r]) => r === 'POST /api/setup').length, before = setups();
    await press(root, 'Create the backup');
    assert.equal(setups(), before);
    await step(1);
    assert.match(root.text, /Long \(Recommended\)/);
    assert.deepEqual(steps(), ['Step 2: Where to store it', 'Step 3: Passphrase']);
    stop();
  }
  const root = new Node('main');
  const stop = setupView(root, { guard() {}, unguard() {}, wizardDone() {}, go() {} });
  await measured();
  assert.match(root.text, /About 200 GB more/);
  await press(root, 'Use the same folders and exclusions');
  await measured();
  assert.deepEqual(last('POST /api/usage'), { sources: ['/b'], excludes: ['/b/tmp/', '*.iso'] });
  assert.match(root.text, /Otherly protects 1 TB/);
  assert.match(root.text, /1 of the exclusions you added yourself; the rest come with Otherly: \/b\/tmp\/\./);
  // The result of the logs stays on the page.
  await press(root, 'Estimate from my Otherly logs');
  for (const text of [/Up to 60 GB more/, /Result, from 3 years of Otherly logs/, /Long.*your choice.*60 GB/, /\/b\/mail.*up to 9 GB/, /Estimate again/]) assert.match(root.text, text);
  assert.doesNotMatch(root.text, /You have changed what to back up since/);
  find(root, (n) => n.tag === 'button' && n.attrs['aria-label'] === 'Leave out /b/mail')[0].click();
  await measured();
  assert.match(root.text, /You have changed what to back up since/);
  assert.doesNotMatch(root.text, /up to 9 GB/);
  await press(root, 'Estimate again');
  assert.doesNotMatch(root.text, /You have changed what to back up since/);
  await press(root, 'Choose storage');
  assert.match(root.text, /400 GB of files \+ up to 60 GB of old versions/);
  assert.equal(last('POST /api/recommend').size_gb, 460);
  const inputs = find(root, (n) => n.tag === 'input' && n.attrs.type === 'text');
  for (const [i, value] of [[0, '/dest'], [inputs.length - 1, '/copy']]) { inputs[i].value = value; inputs[i].dispatchEvent(new Event('input')); }
  await press(root, 'Test connection');
  await press(root, 'Continue to passphrase');
  // The user's own randomness makes a new suggestion and goes into the keys.
  await press(root, 'Make another');
  assert.match(root.text, /made-with-0/);
  const pad = find(root, (n) => n.attrs.class === 'random-pad')[0];
  const mix = find(root, (n) => n.tag === 'button' && n.text === 'Mix it in and make new keys')[0];
  const clock = performance.now;
  let ms = 1e6;
  performance.now = () => ms;
  const event = (type, more) => pad.dispatchEvent(Object.assign(new Event(type, { cancelable: true }), more));
  for (let i = 0; i < 400; i++) event('pointermove', { clientX: 5, clientY: 5 }); // not moving
  for (let i = 0; i < 400; i++) { ms += 100; event('pointermove', { clientX: i, clientY: 5 }); } // steady, so easy to foretell
  assert.match(root.text, /[^0-9][0-5] of 256 bits/);
  assert.ok(!mix.text.includes('undefined') && mix.disabled !== false);
  // A fast mouse earns no more than a slow one: at most ten bits a second.
  const wild = (seconds) => { for (let i = 0; i < seconds * 1000; i++) { ms++; event('pointermove', { clientX: Math.floor(Math.abs(Math.sin(i + 1) * 1e5) % 613), clientY: Math.floor(Math.abs(Math.cos(i * 3) * 1e5) % 397) }); } };
  wild(5);
  assert.match(root.text, /[^0-9][345]\d of 256 bits/);
  assert.notEqual(mix.disabled, false);
  wild(30);
  performance.now = clock;
  assert.match(root.text, /[^0-9]256 of 256 bits/); // and never more than the key holds
  assert.equal(mix.disabled, false);
  mix.click();
  for (let i = 0; i < 250 && !/made-with-64/.test(root.text); i++) await settle(); // hashing takes a moment
  assert.match(root.text, /made-with-64/);
  for (const i of find(root, (n) => n.attrs.type === 'password')) { i.value = 'correct horse battery'; i.dispatchEvent(new Event('input')); }
  const stored = find(root, (n) => n.tag === 'label' && n.text.startsWith('I have written'))[0].childNodes[0];
  stored.checked = true;
  stored.dispatchEvent(new Event('change'));
  await press(root, 'Create the backup');
  const setup = last('POST /api/setup');
  assert.deepEqual([setup.history, setup.sources, setup.excludes, /^[0-9a-f]{64}$/.test(setup.entropy)], ['long', ['/b'], ['/b/tmp/', '*.iso', '/b/mail/'], true]);
  assert.equal(last('POST /api/copies').params.path, '/copy');
  assert.match(root.text, /copy at home was not added\. No drive there\./);
  assert.match(root.text, /AAAAA/);
  // Backups go on after a restart, unless the user does not want that.
  answers['PUT /api/autostart'] = answers['POST /api/backup'] = { ok: true };
  const asked = Number(/type group (\d)/.exec(root.text)[1]);
  const typed = find(root, (n) => n.tag === 'input' && n.attrs.type === 'text')[0];
  typed.value = ['AAAAA', 'BBBBB'][asked - 1];
  typed.dispatchEvent(new Event('input'));
  await press(root, 'I have kept it');
  assert.match(root.text, /Start Stowaway when I sign in/);
  assert.equal(last('PUT /api/autostart'), undefined);
  await press(root, 'Start the first backup');
  assert.deepEqual(last('PUT /api/autostart'), { enabled: true });
  assert.deepEqual(last('POST /api/backup'), { force: false });
  stop();
}

// The simple setup asks little, checks the storage and the words, and sends good choices.
{
  const { startView } = await load('views/simple.js');
  const before = { ...answers };
  answers['GET /api/suggest'] = { sources: ['/home/a'], default_history: 'long', passphrase: 'babab-cecec-didid', history: [{ id: 'long', name: 'Long', extra_percent: 50 }] };
  answers['POST /api/usage'] = { bytes: 400e9, files: 10, errors: 0, groups: [], folders: [] };
  answers['GET /api/storage-types'] = [{ name: 'local', title: 'Folder', fields: [{ key: 'path', label: 'Folder', required: true }] },
    { name: 's3', title: 'S3', fields: [{ key: 'endpoint', label: 'Endpoint', required: true }, { key: 'region', label: 'Region' }, { key: 'bucket', label: 'Bucket', required: true }, { key: 'access_key', label: 'Access key ID', required: true, secret: true }, { key: 'secret_key', label: 'Secret', required: true, secret: true }, { key: 'storage_class', label: 'Storage class' }] }];
  const b2 = { id: 'b2', provider: 'Backblaze', name: 'B2', backend: 's3', regions: ['us-west-004', 'eu-central-003'], endpoint_template: 's3.{region}.backblazeb2.com', endpoint_params: ['region'] };
  answers['POST /api/recommend'] = { best: [b2], ranking: [{ plan: { ...b2, id: 'aws-glacier-ir' }, cost: { total_usd: 1 } }, { plan: b2, cost: { total_usd: 4.1 } }], monthly_usd: 1, references: [] };
  answers['POST /api/test-destination'] = { ok: true, exists: false };
  answers['POST /api/setup'] = { repo_id: 'r', recovery_key: 'AAAAA-BBBBB' };
  answers['PUT /api/autostart'] = { enabled: true };
  answers['POST /api/backup'] = {};
  document.body.replaceChildren();
  const root = new Node('main'), went = [];
  const stop = startView(root, { guard() {}, unguard() {}, wizardDone() {}, go: (h) => went.push(h) });
  const type = (label, value) => {
    const input = find(root, (n) => n.tag === 'input' && n.attrs.type !== 'radio')
      .find((n) => [...root.all()].some((l) => l.tag === 'label' && l.attrs.for === n.id && l.text.startsWith(label)));
    assert.ok(input, label);
    input.value = value;
    input.dispatchEvent(new Event('input'));
  };
  await press(root, 'Start the simple setup');
  assert.match(root.text, /All my personal files/);
  await new Promise((r) => setTimeout(r, 450));
  assert.match(root.text, /That is 400 GB/);
  await press(root, 'Next');
  assert.match(root.text, /Backblaze B2 \(Recommended\): about \$4\.10 a month/);
  assert.match(root.text, /Prices are for 600 GB/);
  assert.match(root.text, /Create a Bucket/);
  assert.doesNotMatch(root.text, /Storage class|Region \(|glacier/i);
  await press(root, 'Check and go on');
  assert.equal(last('POST /api/test-destination')?.params?.bucket === 'mine', false);
  assert.match(root.text, /Where should the safe copy go/); // details are missing
  type('Endpoint', 's3.us-west-004.backblazeb2.com'); type('Name of the bucket', 'mine'); type('keyID', 'k'); type('applicationKey', 's');
  await press(root, 'Check and go on');
  await settle();
  assert.match(root.text, /Nobody can give you new ones/);
  const no = Number(/type word (\d)/.exec(root.text)[1]), count = () => sent.filter(([r]) => r === 'POST /api/setup').length, setups = count();
  type('To check your paper', 'wrong');
  await press(root, 'Go on');
  assert.match(root.text, /That is not word/);
  assert.equal(count(), setups);
  type('To check your paper', ['babab', 'cecec', 'didid'][no - 1]);
  await press(root, 'Go on');
  await settle();
  const made = last('POST /api/setup');
  assert.deepEqual([made.simple, made.passphrase, made.sources, made.excludes, made.history, made.schedule.every_minutes, made.destinations[0].params.bucket],
    [true, 'babab-cecec-didid', ['/home/a'], ['group:games'], 'long', 60, 'mine']);
  assert.match(root.text, /Everything is ready[^]*AAAAA/);
  await press(root, 'Start the first backup');
  assert.deepEqual(last('PUT /api/autostart'), { enabled: true });
  assert.deepEqual(went, ['#/']);
  stop();
  Object.assign(answers, before);
}

// Getting files back asks only for what the kit does not hold, and never for a write.
{
  const { startView } = await load('views/simple.js');
  const before = { ...answers };
  answers['GET /api/suggest'] = { sources: [], history: [] };
  answers['GET /api/storage-types'] = [{ name: 's3', title: 'S3', fields: [{ key: 'bucket', label: 'Bucket', required: true }, { key: 'access_key', label: 'Access key ID', required: true, secret: true }] }];
  answers['POST /api/kit/read'] = { repo_id: 'r', host: 'PC', made: '2026-12-01T10:00:00Z', redundancy: { data: 1, parity: 0 }, destinations: [{ name: 'cloud', plan_id: 'b2', type: 's3', params: { bucket: 'mine' }, secrets: { access_key: 'reader' } }], copies: [] };
  answers['POST /api/test-destination'] = { ok: true, exists: true };
  answers['POST /api/setup'] = { repo_id: 'r', snapshots: 3 };
  document.body.replaceChildren();
  const root = new Node('main'), went = [];
  startView(root, { guard() {}, unguard() {}, wizardDone() {}, go: (h) => went.push(h) });
  await press(root, 'Get my files back');
  await press(root, 'Continue');
  assert.match(root.text, /Open your recovery kit or paste its code first/);
  const code = find(root, (n) => n.tag === 'textarea')[0];
  code.value = 'STOWAWAY-KIT-1:x.';
  code.dispatchEvent(new Event('input'));
  await settle();
  assert.deepEqual(last('POST /api/kit/read'), { text: 'STOWAWAY-KIT-1:x.' });
  assert.match(root.text, /This is the kit of PC/);
  await press(root, 'Continue');
  await settle();
  const tried = last('POST /api/test-destination');
  assert.deepEqual([tried.read_only, tried.params.bucket, tried.secrets.access_key], [true, 'mine', 'reader']);
  const pass = find(root, (n) => n.tag === 'input' && n.attrs.type === 'password')[0];
  pass.value = 'the words';
  pass.dispatchEvent(new Event('input'));
  await press(root, 'Open the backup');
  await settle();
  const made = last('POST /api/setup');
  assert.deepEqual([made.restore_only, made.existing, made.passphrase, made.sources, made.schedule], [true, true, 'the words', [], { mode: 'manual' }]);
  assert.match(root.text, /3 backup points/);
  await press(root, 'Choose files');
  assert.deepEqual(went, ['#/files']);

  // The kit says when its key could delete the backup.
  const { kitDialog } = await load('kit.js');
  const place = { name: 'cloud', type: 's3', title: 'Backblaze B2', rows: [{ label: 'Bucket', value: 'mine' }], needs: ['Access key ID'], has_key: false, can_write: false };
  const kit = { code: 'STOWAWAY-KIT-1:x.', text: 't', repo_id: 'abc', host: 'PC', made: '2026-12-01T10:00:00Z', redundancy: { data: 1, parity: 0 }, places: [place], copies: [], qr: { size: 21, path: 'M0 0h1v1H0z' } };
  answers['POST /api/kit'] = ({ secrets }) => (secrets.cloud ? { ...kit, places: [{ ...place, needs: [], has_key: true, can_write: true }] } : kit);
  kitDialog();
  await settle();
  assert.match(document.body.text, /Not in this kit[^]*STOWAWAY-KIT-1:x\./);
  assert.doesNotMatch(document.body.text, /do more than read/);
  const key = find(document.body, (n) => n.tag === 'input' && n.attrs.type === 'password')[0];
  key.value = 'writer';
  key.dispatchEvent(new Event('input'));
  await press(document.body, 'Test and add');
  await settle();
  assert.deepEqual(last('POST /api/kit'), { secrets: { cloud: { access_key: 'writer' } } });
  assert.match(document.body.text, /This key can do more than read/);
  await press(document.body, 'Leave the key out');
  assert.deepEqual(last('POST /api/kit'), { secrets: {} });
  assert.doesNotMatch(document.body.text, /do more than read/);
  document.body.replaceChildren();
  for (const k of Object.keys(answers)) delete answers[k];
  Object.assign(answers, before);
}

// The calculator never says that it sets something, and compares with the own size.
{
  const { whatIf, fromSlider, toSlider, lastWithin, placeMarks } = await load('whatif.js');
  // Marks: the last place within a price, and labels that never cover each other.
  for (const limit of [-1, 0, 437, 999, 1000]) assert.equal(await lastWithin(5, async (v) => (v <= limit ? 5 : 6)), limit);
  for (const width of [260, 340, 670]) for (let own = 0; own <= 1; own += 0.05) {
    const label = (at, w, side) => ({ at, width: w, side });
    const all = placeMarks([label(own, 140, 'below'), label(0.765, 215, 'above'), ...[0.52, 0.68, 0.88, 0.95, 0.23].map((at) => label(at, 90))], width);
    for (const side of ['above', 'below']) {
      const row = all.filter((m) => m.side === side).sort((a, b) => a.left - b.left);
      assert.ok(row.every((m, i) => m.left >= 0 && m.right <= width && (!i || m.left > row[i - 1].right)), `${width} ${own}`);
    }
    assert.ok(all.length >= 2);
  }
  for (const gb of [1, 100, 1000, 20000]) assert.ok(Math.abs(fromSlider(toSlider(gb)) / gb - 1) < 0.02, `${gb}`);
  const plan = (provider) => ({ plan: { id: provider, provider, name: '' } });
  answers['POST /api/recommend'] = ({ size_gb: g }) => ({ best: [plan(g > 1500 ? 'Bigbox' : 'Small')], monthly_usd: g / 100, ranking: [], references: [{ name: 'Backblaze Computer Backup', monthly_usd: 8.25, notes: 'One computer.' }] });
  const from = sent.length, el = whatIf({ ownGB: 700 });
  assert.equal(sent.length, from); // nothing is asked while it is closed
  el.open = true;
  el.dispatchEvent(new Event('toggle'));
  await settle();
  assert.match(el.text, /changes nothing: your backup stays at 700 GB/);
  assert.match(el.text, /700 GByour backupSmall/);
  for (let i = 0; i < 40 && !/Backblaze is cheaper/.test(el.text); i++) await settle();
  assert.match(el.text, /above 82\d GB, Backblaze is cheaper/);
  const slider = find(el, (n) => n.attrs.type === 'range')[0];
  slider.value = toSlider(2000);
  slider.dispatchEvent(new Event('input'));
  await new Promise((r) => setTimeout(r, 250));
  assert.match(el.text, /\$20\.00 a month with Bigbox[^]*\$13\.00 a month more than your backup, 700 GB/);
  await press(el, 'Back to my size');
  assert.match(el.text, /\$7\.00 a month with Small/);
  // The price follows while the slider still moves, and ends at the last place.
  const seen = new Set();
  for (let v = 300; v <= 900; v += 20) {
    slider.value = v;
    slider.dispatchEvent(new Event('input'));
    await settle();
    seen.add(/cost (\S+) a month/.exec(el.text)[1]);
  }
  assert.ok(seen.size > 20, `${seen.size}`);
  // Views of earlier tests may still ask for something, but nothing is changed.
  assert.deepEqual(sent.slice(from).filter(([r]) => /^(PUT|DELETE)|setup|backup/.test(r)), []);
}

// Taking over a file: only real differences are named, and the storage is not touched.
{
  const { changes, applySettings } = await load('settingsfile.js');
  const now = { sources: ['/a'], excludes: null, retention: { daily: 7, weekly: 0 }, trash_days: 7, destinations: [{ name: 'here' }] };
  const next = { sources: ['/a'], excludes: [], retention: { daily: 7 }, trash_days: 9, destinations: [{ name: 'there' }], simple: false };
  assert.deepEqual(changes(now, next).map(([k]) => k), ['trash_days']);
  answers['GET /api/config'] = now;
  answers['PUT /api/config'] = {};
  await applySettings(next);
  assert.deepEqual([last('PUT /api/config').trash_days, last('PUT /api/config').destinations], [9, [{ name: 'here' }]]);
}

// A restore reads from the copy that was chosen.
{
  const { restoreDialog } = await load('views/files.js');
  answers['GET /api/status'] = { copies: [{ name: 'drive' }] };
  answers['GET /api/suggest'] = { home: '/h' };
  answers['POST /api/restore'] = { id: 'x', kind: 'restore', state: 'failed', error: 'no', progress: {} };
  document.body.replaceChildren();
  await restoreDialog({ id: 's', time: '2026-01-01T00:00:00Z' }, []);
  await press(document.body, 'Restore');
  assert.equal(last('POST /api/restore').from, undefined);
  const from = find(document.body, (n) => n.tag === 'select')[0];
  from.value = 'drive';
  from.dispatchEvent(new Event('change'));
  await press(document.body, 'Restore');
  assert.equal(last('POST /api/restore').from, 'drive');
}

// The API client against the mock server, which wants the cookie and the key.
{
  const port = 20000 + Math.floor(Math.random() * 20000);
  const mock = spawn(process.execPath, [fileURLToPath(new URL('./mock.mjs', import.meta.url))], { env: { ...process.env, PORT: String(port) } });
  process.on('exit', () => mock.kill());
  await new Promise((resolve, reject) => { mock.stdout.once('data', resolve); mock.once('exit', reject); });
  const base = `http://127.0.0.1:${port}`;
  const signIn = await realFetch(`${base}/?state=healthy`, { redirect: 'manual' });
  const cookie = signIn.headers.get('set-cookie').split(';')[0];
  const key = signIn.headers.get('location').split('#key=')[1];
  const status = async (headers) => (await realFetch(`${base}/api/status`, { headers })).status;
  assert.equal(await status({ cookie }), 401);
  assert.equal(await status({ 'X-Stowaway-Key': key }), 401);
  assert.equal(await status({ cookie, 'X-Stowaway-Key': key }), 200);
  assert.equal(await status({ cookie, 'X-Stowaway-Key': key, 'Sec-Fetch-Site': 'same-site' }), 403);

  const stored = new Map();
  globalThis.localStorage = { getItem: (k) => stored.get(k) ?? null, setItem: (k, v) => stored.set(k, v) };
  globalThis.location = { hash: `#key=${key}`, pathname: '/', search: '' };
  let address;
  globalThis.history = { replaceState: (_, __, url) => { address = url; } };
  globalThis.fetch = (path, init) => realFetch(base + path, { ...init, headers: { ...init.headers, cookie } });
  const api = await import(`${pathToFileURL(join(process.argv[2], 'api.js'))}?against-mock`);
  assert.equal(api.takeKey(), true);
  assert.equal(address, '/');
  assert.equal(stored.get('stowaway-key'), key);
  assert.equal((await api.get('/api/status')).configured, true);
  const space = await api.post('/api/usage', { sources: ['a'], excludes: ['group:games'] });
  assert.equal(space.groups.find((g) => g.id === 'games').left_out, true);
  await api.post('/api/copies', { name: 'x', type: 'local', params: { path: 'D:/x' } });
  assert.ok((await api.get('/api/status')).copies.some((c) => c.name === 'x'));

  const event = await new Promise((resolve) => api.subscribe((type, data) => resolve([type, data.configured])));
  assert.deepEqual(event, ['status', true]);
  api.disconnect();

  const snap = (await api.get('/api/snapshots'))[0].id;
  let href;
  const create = document.createElement;
  document.createElement = (t) => { const n = create(t); if (t === 'a') n.click = () => { href = n.attrs.href; }; return n; };
  await api.download(`/api/snapshots/${snap}/file?path=%2Fa`);
  document.createElement = create;
  const fetched = async (url, headers) => (await realFetch(base + url, { headers })).status;
  assert.equal(await fetched(href, { cookie }), 200);
  assert.equal(await fetched(href, {}), 401);
  assert.equal(await fetched(href.replace('%2Fa', '%2Fb'), { cookie }), 401);
  mock.kill();
}

// A stream that ends is opened again, with the key.
{
  let opened = 0;
  globalThis.fetch = async (path, init) => {
    opened++;
    assert.equal(init.headers['X-Stowaway-Key'], localStorage.getItem('stowaway-key'));
    return new Response(`event: log\ndata: "${opened}"\n\n`);
  };
  const api = await import(`${pathToFileURL(join(process.argv[2], 'api.js'))}?reconnect`);
  const got = await new Promise((resolve) => {
    const seen = [];
    api.subscribe((_, data) => { if (seen.push(data) === 2) resolve(seen); });
  });
  assert.ok(Number(got[1]) > Number(got[0])); // streams of earlier views count too
  api.disconnect();
}
process.exit(0);
