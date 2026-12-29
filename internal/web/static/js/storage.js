// Choosing and connecting storage: used by setup, by moving, and by settings.
import { h, replace } from './dom.js';
import { get, post } from './api.js';
import * as fmt from './format.js';
import { button, action, field, check, radios, notice, manifest, folderInput, toast } from './ui.js';
import { guides, guideSteps } from './guides.js';

export const storageTypes = () => get('/api/storage-types');

export const planName = (r) => {
  const { provider, name } = r.plan;
  return name.split(' ')[0] === provider.split(' ').at(-1) ? `${provider} ${name.split(' ').slice(1).join(' ')}` : `${provider} ${name}`;
};

export function planFacts(plan) {
  return [
    plan.risk && `Careful: ${plan.risk}.`,
    plan.min_retention_days > 0 && `Deleted data is still billed until ${plan.min_retention_days} days old.`,
    plan.requires_thaw && 'Restores need a waiting step before files can be read.',
    plan.vat_excluded && 'Tax is added on top of this price.',
    plan.confidence === 'secondary' && 'Price taken from a secondary source; check it before you sign up.',
  ].filter(Boolean);
}

export const external = (url, text) => /^https:\/\//.test(url || '')
  ? h('a', { href: url, target: '_blank', rel: 'noopener noreferrer' }, text, h('span', { class: 'ext', 'aria-hidden': 'true' }, ' ↗'), h('span', { class: 'visually-hidden' }, ' (opens in a new tab)'))
  : null;

// An honest comparison with the flat-rate services at this size.
// The flat-rate service that prices are compared with first.
export const mainReference = (refs) => refs?.find((r) => r.name.startsWith('Backblaze')) || refs?.[0];

export function flatComparison(monthly, references, sizeGB) {
  const refs = references || [];
  const main = mainReference(refs);
  if (!main) return null;
  const cap = (r) => { const m = /(\d+)\s*TB/.exec(r.name); return m ? Number(m[1]) * 1000 : Infinity; };
  const diff = main.monthly_usd - monthly;
  const line = Math.abs(diff) < 0.5
    ? `That is about the same as ${main.name} (${fmt.money(main.monthly_usd)} a month).`
    : diff > 0
      ? `That is ${fmt.money(diff)} a month less than ${main.name} (${fmt.money(main.monthly_usd)}).`
      : `${main.name} is cheaper for this much data: ${fmt.money(main.monthly_usd)} a month, ${fmt.money(-diff)} less than the best price here.`;
  return h('div', { class: 'compare' },
    h('p', { class: diff < -0.5 ? 'lead-warn' : 'lead-ok' }, line),
    diff < -0.5 && h('p', 'If price is all that matters, use it. What you pay the difference for here: your files are encrypted on this computer with a key only you hold, you decide how long old versions are kept, and you can change provider whenever prices change.'),
    h('table', { class: 'data compact' },
      h('caption', 'Flat-rate services, for comparison'),
      h('tbody', refs.map((r) => h('tr',
        h('th', { scope: 'row' }, r.name, h('span', { class: 'sub' }, r.notes)),
        h('td', { class: 'num' }, sizeGB > cap(r) ? 'does not fit' : `${fmt.money(r.monthly_usd)}/mo`))))));
}

const columns = [
  ['provider', 'Provider', (r) => planName(r).toLowerCase()],
  ['month', 'Per month', (r) => r.cost.total_usd],
  ['year', 'Per year', (r) => r.yearly_usd],
  ['restore', 'Full restore', (r) => r.full_restore_usd],
  ['hold', 'Minimum hold', (r) => r.plan.min_retention_days || 0],
];

// Plans that are never picked by themselves, but may be chosen.
export const isRisky = (r) => !!r.plan.risk && !!r.excluded?.includes(r.plan.risk);

// The whole ranking as a sortable table. onChoose(ranked) makes rows choosable.
export function rankingTable(ranking, { chosen, onChoose, verb = 'Choose' } = {}) {
  const usable = ranking.filter((r) => !r.excluded);
  const risky = ranking.filter(isRisky);
  const out = ranking.filter((r) => r.excluded && !isRisky(r));
  let key = 'month', dir = 1, all = false;
  const SHORT = 8;
  const more = button('', () => { all = !all; draw(); }, 'quiet small');
  const body = h('tbody');
  const choose = (r) => onChoose && button(r.plan.id === chosen ? 'Chosen' : verb, () => onChoose(r), 'small quiet',
    { 'aria-label': `${verb} ${planName(r)}`, 'aria-pressed': r.plan.id === chosen ? 'true' : 'false' });
  const heads = columns.map(([k, label]) => {
    const th = h('th', { scope: 'col', class: k === 'provider' ? '' : 'num' }, button(label, () => {
      dir = key === k ? -dir : 1; key = k; draw();
    }, 'sort'));
    th.dataset.key = k;
    return th;
  });
  function draw() {
    const by = columns.find((c) => c[0] === key)[2];
    const rows = [...usable].sort((a, b) => dir * (by(a) > by(b) ? 1 : by(a) < by(b) ? -1 : 0));
    for (const th of heads) {
      if (th.dataset.key === key) th.setAttribute('aria-sort', dir > 0 ? 'ascending' : 'descending');
      else th.removeAttribute('aria-sort');
    }
    more.hidden = rows.length <= SHORT;
    more.textContent = all ? 'Show fewer' : `Show all ${rows.length}`;
    more.setAttribute('aria-expanded', all);
    replace(body, (all ? rows : rows.slice(0, SHORT)).map((r) => h('tr', { class: r.plan.id === chosen ? 'chosen' : '' },
      h('th', { scope: 'row' }, planName(r),
        h('span', { class: 'sub' }, [r.plan.backend.toUpperCase(), r.plan.confidence === 'secondary' && 'price unconfirmed', r.plan.vat_excluded && 'plus tax'].filter(Boolean).join(' · '))),
      h('td', { class: 'num', 'data-label': 'Per month' }, fmt.money(r.cost.total_usd)),
      h('td', { class: 'num', 'data-label': 'Per year' }, fmt.money(r.yearly_usd)),
      h('td', { class: 'num', 'data-label': 'Full restore' }, fmt.money(r.full_restore_usd)),
      h('td', { class: 'num', 'data-label': 'Minimum hold' }, r.plan.min_retention_days ? `${r.plan.min_retention_days} days` : 'none'),
      onChoose && h('td', { class: 'num' }, choose(r)))));
  }
  draw();
  return h('div', { class: 'ranking' },
    usable.length ? h('div', { class: 'scroll-x' }, h('table', { class: 'data stack' },
      h('thead', h('tr', heads, onChoose && h('th', { scope: 'col' }, h('span', { class: 'visually-hidden' }, 'Action')))), body))
      : h('p', { class: 'muted' }, 'No provider matches these limits.'),
    more,
    risky.length > 0 && h('details', { open: risky.some((r) => r.plan.id === chosen) }, h('summary', `${risky.length} with a risk, never picked for you`),
      h('ul', { class: 'paths' }, risky.map((r) => h('li',
        h('span', h('strong', planName(r)), h('span', { class: 'sub' }, `${fmt.money(r.cost.total_usd)} a month. Careful: ${r.plan.risk}.`)),
        choose(r))))),
    out.length > 0 && h('details', h('summary', `${out.length} not considered, and why`),
      h('ul', { class: 'plain' }, out.map((r) => h('li', h('strong', planName(r)), `: ${r.excluded}`)))));
}

const slug = (s) => s.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'storage';
export const uniqueName = (base, taken) => {
  let n = slug(base), i = 2;
  while (taken.includes(n)) n = `${slug(base)}-${i++}`;
  return n;
};

const advanced = new Set(['prefix', 'storage_class', 'path_style', 'create_bucket', 'known_hosts', 'host_key', 'private_key_passphrase', 'processes', 'rclone_path', 'config_file']);
const multiline = new Set(['private_key', 'config']);

// What the plan already tells us about the settings.
function prefill(type, plan, region) {
  const p = {};
  if (!plan) return p;
  let tpl = plan.endpoint_template || '';
  if (region) tpl = tpl.replace('{region}', region);
  const complete = tpl && !tpl.includes('{');
  const has = (k) => type.fields.some((f) => f.key === k);
  if (region && has('region')) p.region = region;
  if (complete && has('endpoint')) p.endpoint = tpl;
  if (complete && has('url')) p.url = `https://${tpl}`;
  if (complete && has('host')) p.host = tpl;
  if (plan.id === 'hetzner-storagebox') p.port = '23';
  if (plan.backend === 'sftp') p.path = 'stowaway';
  return p;
}

// A plan without a usual region cannot be connected until the user names one.
export const needsRegion = (plan) => !!plan && !plan.default_region
  && (plan.regions?.length > 0 || (plan.endpoint_template || '').includes('{region}'));
const regionWhere = (plan) => `${plan.provider} shows it in its control panel, with your bucket or storage: it is part of the endpoint address, ${(plan.endpoint_template || 's3.{region}.example.com').replace('{region}', '<region>')}.`;
const validRegion = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

// What the endpoint field needs when the plan cannot fill it in.
function endpointHelp(plan) {
  if (!plan) return null;
  if (!plan.endpoint_template) return `Paste the address ${plan.provider} shows in its console.`;
  if (plan.endpoint_template.includes('{account_id}')) return `It contains your account ID, which ${plan.provider} shows in its control panel. Put it in place of {account_id}.`;
  return null;
}

// One destination: a form generated from the storage type, a Test button, and
// the SSH host key confirmation. given is a destination described before, whose
// secrets are still needed. simple shows only what cannot be left out; there, the
// caller has a button that calls check().
export function destinationForm({ type, plan, name, mode = 'new', readOnly = false, given, simple = false, onChange = () => {} }) {
  const names = guides[plan?.id]?.fields || {}; // what the provider calls things
  let region = plan?.default_region || '';
  let auto = prefill(type, plan, region);
  const values = {};
  for (const f of type.fields) values[f.key] = given?.params?.[f.key] ?? given?.secrets?.[f.key] ?? auto[f.key] ?? f.default ?? '';
  const inputs = {};
  const result = h('div', { 'aria-live': 'polite' });
  const form = { el: null, ok: false, exists: false };

  const touch = () => {
    if (form.ok) { form.ok = false; onChange(); }
    replace(result);
  };
  const set = (k, v) => {
    values[k] = v;
    if (inputs[k]) inputs[k].value = v;
  };

  function control(f) {
    const own = names[f.key];
    const help = (simple && own ? own[1] : [f.help, own ? own[1] : ['endpoint', 'url'].includes(f.key) && endpointHelp(plan), f.default && !f.secret && `Default: ${f.default}.`].filter(Boolean).join(' ')) || null;
    const label = own?.[0] || (f.required ? f.label : `${f.label} (optional)`);
    const oninput = (e) => {
      values[f.key] = e.target.value;
      // A Storage Box style address contains the user name.
      if (f.key === 'user' && plan?.endpoint_template?.includes('{username}') && 'host' in inputs && (!values.host || values.host === auto.host)) {
        auto.host = e.target.value ? plan.endpoint_template.replace('{username}', e.target.value) : '';
        set('host', auto.host);
      }
      touch();
    };
    if (f.key === 'path' && type.name === 'local') {
      const el = folderInput(label, values.path, (v) => { values.path = v; touch(); }, help);
      inputs.path = el.input;
      return el;
    }
    let input;
    if (multiline.has(f.key)) input = h('textarea', { rows: 4, spellcheck: 'false', oninput });
    else input = h('input', { type: f.secret ? 'password' : 'text', spellcheck: 'false', autocomplete: f.secret ? 'new-password' : 'off', oninput });
    input.value = values[f.key];
    if (f.key === 'endpoint' && plan?.endpoint_template?.includes('{')) input.placeholder = plan.endpoint_template.replace('{region}', region);
    inputs[f.key] = input;
    const el = field(label, input, help);
    if (f.secret && !multiline.has(f.key)) {
      const eye = button('Show', () => {
        input.type = input.type === 'password' ? 'text' : 'password';
        eye.textContent = input.type === 'password' ? 'Show' : 'Hide';
      }, 'quiet', { 'aria-label': `Show or hide ${f.label}` });
      const wrap = h('div', { class: 'with-button' });
      input.replaceWith(wrap);
      wrap.append(input, eye);
    }
    return el;
  }

  const mustRegion = needsRegion(plan) && !simple; // it is part of the endpoint, too
  const applyRegion = (next) => {
    region = next;
    const filled = prefill(type, plan, region);
    for (const k of ['region', 'endpoint', 'url', 'host']) {
      if (!values[k] || values[k] === auto[k]) set(k, filled[k] || '');
    }
    auto = filled;
    touch();
  };
  let regionInput = null;
  if (mustRegion && !plan.regions?.length) regionInput = h('input', { type: 'text', spellcheck: 'false', autocomplete: 'off', oninput: (e) => applyRegion(e.target.value.trim().toLowerCase()) });
  else if (!simple && (mustRegion || plan?.regions?.length > 1)) {
    regionInput = h('select', { value: region, onchange: (e) => applyRegion(e.target.value) },
      mustRegion && h('option', { value: '' }, 'Choose a region…'),
      plan.regions.map((r) => h('option', { value: r }, r)));
  }
  const regionSelect = regionInput && field(mustRegion ? 'Region (needed)' : 'Region', regionInput,
    mustRegion ? `Use the region your account or bucket is in. ${regionWhere(plan)}` : 'Pick the one closest to you.');

  // What still stands between the user and a tested connection, or ''.
  form.problem = () => {
    if (mustRegion && !validRegion.test(region)) return `Choose the region first. ${regionWhere(plan)}`;
    return form.ok ? '' : 'Test the connection first, so you know the backup can be ' + (mode === 'existing' ? 'read.' : 'written.');
  };
  const shown = type.fields.filter((f) => (simple ? names[f.key] || f.required : !advanced.has(f.key) && !(regionSelect && f.key === 'region')));
  const rest = simple ? [] : type.fields.filter((f) => advanced.has(f.key));

  form.input = () => {
    const params = {}, secrets = {};
    for (const f of type.fields) {
      const v = f.secret ? values[f.key] : values[f.key].trim();
      if (v) (f.secret ? secrets : params)[f.key] = v;
    }
    return { name, plan_id: plan?.id || '', type: type.name, params, secrets, secret_keys: Object.keys(secrets) };
  };

  async function test() {
    if (mustRegion && !validRegion.test(region)) {
      replace(result, notice('bad', form.problem()));
      regionInput.focus();
      return;
    }
    const missing = type.fields.filter((f) => f.required && !values[f.key].trim());
    if (missing.length) {
      replace(result, notice('bad', `Fill in: ${missing.map((f) => names[f.key]?.[0] || f.label).join(', ')}.`));
      inputs[missing[0].key]?.focus();
      return;
    }
    replace(result, notice('', readOnly ? 'Looking for the backup…' : 'Writing a small test file, reading it back and removing it…'));
    try {
      const r = await post('/api/test-destination', { ...form.input(), ...(readOnly && { read_only: true }) });
      form.exists = r.exists;
      const wrong = mode === 'existing' ? !r.exists : r.exists;
      form.ok = !wrong;
      replace(result, !wrong
        ? notice('ok', mode === 'existing' ? 'Connected. A backup is here.' : 'It works. Stowaway can write, read and delete here.')
        : notice('warn', mode === 'existing'
          ? 'Connected, but there is no Stowaway backup here. Check the folder or bucket name.'
          : 'Connected, but a Stowaway backup is already here. To use it, go back and choose "Connect to an existing backup".'));
      onChange();
    } catch (e) {
      if (e.code === 'host_key' && e.body.fingerprint) {
        replace(result, notice('warn',
          h('h4', 'Confirm the server’s identity'),
          h('p', `This computer has not seen ${e.body.host || 'this server'} before. Compare this fingerprint with the one your provider publishes or shows in its control panel.`),
          h('p', { class: 'mono breakable' }, e.body.fingerprint),
          h('div', { class: 'actions' },
            button('It matches', () => { set('host_key', e.body.fingerprint); test(); }, 'small'),
            button('It does not match', () => replace(result, notice('bad', 'Nothing was sent. Check the server name, and ask your provider before trying again.')), 'small quiet'))));
      } else {
        replace(result, notice('bad', e.message));
      }
    }
  }

  form.el = h('form', { class: 'dest', onsubmit: (e) => { e.preventDefault(); testButton.click(); } },
    !simple && type.help && h('p', { class: 'muted' }, type.help),
    regionSelect, shown.map(control),
    rest.length > 0 && h('details', h('summary', 'Advanced settings'), rest.map(control)),
    h('div', { class: 'actions' }, null));
  const testButton = action('Test connection', test, '');
  testButton.type = 'submit';
  testButton.hidden = simple;
  form.check = async () => { if (!form.ok) await test(); return form.ok; };
  form.el.lastChild.append(testButton);
  // Submitting the form (Enter) runs the same test.
  testButton.addEventListener('click', (e) => e.preventDefault());
  form.el.append(result);
  return form;
}

// The first thing missing in any of the forms, or ''.
export const formsProblem = (forms) => (!forms.length ? 'Connect the storage first.' : forms.map((f) => f.problem()).find(Boolean) || '');

// Storage the user already has: choose its kind, then fill in its form.
// onForm(form) is called with every new form; taken() lists names in use.
export function ownStorage(types, { label = 'Kind of storage', initial = types[0].name, taken = () => [], mode, readOnly, given, onForm }) {
  const holder = h('div');
  const pick = (chosen) => {
    const type = types.find((t) => t.name === chosen) || types[0];
    const known = given?.type === type.name ? given : undefined;
    const form = destinationForm({ type, name: known?.name || uniqueName(type.name, taken()), mode, readOnly, given: known });
    replace(holder, form.el);
    onForm(form, type.name);
  };
  const select = field(label, h('select', { value: initial, onchange: (e) => pick(e.target.value) }, types.map((t) => h('option', { value: t.name }, t.title))));
  pick(initial);
  return h('div', { class: 'own' }, select, holder);
}

// Where an existing backup is, entered by hand. known are places described before.
// The result changes with the layout: forms, one per place, and redundancy.
export function existingPlaces(types, { known = [], redundancy = { data: 1, parity: 0 }, readOnly } = {}) {
  const holder = h('div');
  const places = { el: null, forms: [], redundancy: { ...redundancy } };
  const now = `${redundancy.data}+${redundancy.parity}`;
  const draw = () => {
    const count = places.redundancy.data + places.redundancy.parity, forms = places.forms;
    forms.length = count;
    replace(holder, Array.from({ length: count }, (_, i) => ownStorage(types, {
      label: count > 1 ? `Storage ${i + 1} of ${count}` : 'Kind of storage',
      initial: known[i]?.type || 's3', given: known[i], mode: 'existing', readOnly,
      taken: () => forms.filter((f, j) => f && j !== i).map((f) => f.input().name),
      onForm: (form) => { forms[i] = form; },
    })));
  };
  draw();
  places.el = h('div', field('How was it stored?', h('select', {
    value: now,
    onchange: (e) => { const [data, parity] = e.target.value.split('+').map(Number); places.redundancy = { data, parity }; draw(); },
  }, h('option', { value: '1+0' }, 'In one place'), h('option', { value: '1+1' }, 'Mirrored in two places'), h('option', { value: '2+1' }, 'Spread over three places'),
  !['1+0', '1+1', '2+1'].includes(now) && h('option', { value: now }, `${now}, as in the settings file`))), holder);
  return places;
}

// Sign-up links and a form for one recommended plan.
export function planConnect(ranked, types, opts) {
  const { plan } = ranked;
  const type = types.find((t) => t.name === plan.backend);
  if (!type) {
    const why = `This version cannot connect to ${plan.backend.toUpperCase()} storage directly. Choose another provider, or use "I already have storage".`;
    return { el: notice('warn', why), ok: false, problem: () => why };
  }
  const form = destinationForm({ type, plan, ...opts });
  const what = plan.backend === 's3' ? ['Create a bucket (any name) and an access key limited to it.', 'Get the access key']
    : ['Create the storage and set a password or SSH key for it.', 'Open the control panel'];
  form.el = h('div', { class: 'plan-connect' },
    h('h3', planName(ranked)),
    guides[plan.id] ? h('details', { open: true }, h('summary', 'How to get the account, step by step'), guideSteps(plan.id)) : h('ol', { class: 'steps-inline' },
      h('li', external(plan.signup_url, `Sign up with ${plan.provider}`), '. You pay them directly.'),
      h('li', what[0], ' ', external(plan.keys_url, what[1])),
      h('li', 'Paste the details below and test them.')),
    plan.notes && h('details', h('summary', 'Small print for this price'), h('p', plan.notes), h('p', external(plan.source_url, 'Source'), ` · checked ${plan.verified_at}`)),
    form.el);
  return form;
}

// Prices and storage types for adding storage to a backup that exists. The
// share of one destination is the stored size divided by parts.
export async function priceChoices(signal, parts = 1) {
  const [types, cost] = await Promise.all([storageTypes(), get('/api/cost', { signal })]);
  const size = Math.max(1, cost.stored_gb / Math.max(1, parts));
  // Without prices the user can still connect storage of their own.
  const prices = await post('/api/recommend', { size_gb: size, data: 1, parity: 0, filter: {} }, { signal }).catch(() => null);
  return { types, size, prices };
}

// A provider from the price list, or storage the user already has.
export function storageChooser(types, prices, { taken, intro, initial = 'priced', ownInitial }) {
  let form = null, plan = null, source = prices ? initial : 'own';
  const pick = h('div'), connect = h('div', { class: 'connect' });
  const useForm = (next) => { form = next; };
  function draw() {
    form = null;
    replace(connect);
    if (source === 'own') {
      replace(pick, ownStorage(types, { initial: ownInitial, taken, onForm: useForm }));
      return;
    }
    replace(pick,
      h('p', { class: 'muted' }, intro),
      rankingTable(prices.ranking, { chosen: plan?.plan.id, onChoose: (r) => {
        plan = r;
        draw();
        connect.querySelector('h3')?.setAttribute('tabindex', '-1');
        connect.querySelector('h3')?.focus();
      } }));
    if (plan) {
      const f = planConnect(plan, types, { name: uniqueName(plan.plan.provider, taken()) });
      useForm(f);
      replace(connect, f.el);
    }
  }
  draw();
  const priced = () => source === 'priced';
  return {
    el: h('div', prices && radios('New storage', [['priced', 'A provider from the price list'], ['own', 'Storage I already have']], source, (v) => { source = v; draw(); }), pick, connect),
    problem: () => (priced() && !plan ? 'Choose a provider first.' : formsProblem(form ? [form] : [])),
    input: () => form.input(),
    label: () => (priced() && plan ? planName(plan) : `“${form.input().name}”`),
  };
}
