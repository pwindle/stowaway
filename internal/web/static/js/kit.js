// The recovery kit: one page that says where the backup is. The passphrase is not on it.
import { h, s, replace } from './dom.js';
import { post } from './api.js';
import * as fmt from './format.js';
import { button, action, field, notice, manifest, modal, fill, toast } from './ui.js';
import { storageTypes, external } from './storage.js';
import { saveText } from './settingsfile.js';

// Dark on white in both themes, as cameras expect it, with the empty edge they need.
const qrImage = (qr) => s('svg', { viewBox: `-4 -4 ${qr.size + 8} ${qr.size + 8}`, class: 'qr', role: 'img', 'aria-label': 'QR code with the same contents as the code below', 'shape-rendering': 'crispEdges' },
  s('rect', { x: -4, y: -4, width: qr.size + 8, height: qr.size + 8, fill: '#fff' }), s('path', { d: qr.path, fill: '#000' }));

const placeView = (p) => h('div', { class: 'kit-place' },
  h('h4', `${p.title} (${p.name})`),
  manifest([...(p.rows || []).map((r) => [r.label, h('span', { class: 'breakable' }, r.value)]),
    p.has_key && ['Sign-in details', 'in the code'],
    p.needs?.length > 0 && ['Not in this kit', p.needs.join(', '), p.url && external(p.url, 'get it from the provider')]]));

export function kitSheet(kit) {
  const { data, parity } = kit.redundancy;
  return h('div', { class: 'keycard kit' },
    h('p', { class: 'stamp' }, 'Stowaway recovery kit'),
    h('p', `Says where the backup of ${kit.host || 'this computer'} is. You also need your passphrase or your recovery key, which are not on this page.`),
    h('ol', h('li', 'On any computer, install Stowaway from ', h('span', { class: 'breakable' }, 'https://github.com/pwindle/stowaway/releases')),
      h('li', 'Choose “Get my files back”, and open the saved kit or paste its code.'),
      h('li', 'Enter your passphrase or your recovery key.')),
    h('h3', 'Where the backup is'),
    data + parity > 1 && h('p', `Spread over ${data + parity} places. Any ${data} of them are enough.`),
    kit.places.map(placeView),
    kit.copies?.length > 0 && [h('h3', kit.copies.length > 1 ? 'Second copies, each complete' : 'Second copy, complete'), kit.copies.map(placeView)],
    h('h3', 'Code'),
    kit.qr ? qrImage(kit.qr) : h('p', { class: 'help' }, 'It is too long for a QR code.'),
    h('p', { class: 'help' }, 'This one line holds the whole kit. It fits into a field of a password manager.'),
    h('p', { class: 'mono small-text breakable' }, kit.code),
    h('p', { class: 'small-text' }, `Backup ${kit.repo_id.slice(0, 12)} · made ${fmt.dateTime(kit.made)}`));
}

// Asks for keys that can only read. They are optional: without them the user signs
// in to the provider and makes new ones when the day comes.
function readKeys(places, types, use) {
  const values = {}, asked = places.filter((p) => p.needs?.length > 0 || p.has_key);
  if (!asked.length) return null;
  const add = action('Test and add', async () => {
    const secrets = Object.fromEntries(Object.entries(values).map(([name, v]) => [name, Object.fromEntries(Object.entries(v).filter(([, x]) => x.trim()))]).filter(([, v]) => Object.keys(v).length));
    if (!Object.keys(secrets).length) return toast('Enter the details of the key first.', 'bad');
    await use(secrets);
  }, 'quiet');
  return h('details', { class: 'no-print' }, h('summary', 'Add a key that can only read (optional)'),
    h('p', 'With it, the kit and your passphrase are all you need: no signing in to your provider first. Make a second access key there that can only read, and enter it here. It is tried out before it is added.'),
    h('p', { class: 'help' }, 'Do not use the key that makes your backups. Whoever finds the kit could delete the backup with it.'),
    h('form', { class: 'narrow', onsubmit: (e) => { e.preventDefault(); add.click(); } },
      asked.map((p) => {
        const type = types.find((t) => t.name === p.type);
        const v = (values[p.name] = {});
        return h('div', asked.length > 1 && h('h4', p.name), p.url && h('p', external(p.url, 'Open the keys page of the provider')),
          (type?.fields || []).filter((f) => f.secret).map((f) => field(f.required ? f.label : `${f.label} (optional)`,
            h(f.key === 'private_key' ? 'textarea' : 'input', { type: 'password', rows: 4, spellcheck: 'false', autocomplete: 'new-password', oninput: (e) => { v[f.key] = e.target.value; } }))));
      }),
      h('button', { type: 'submit', class: 'visually-hidden', tabindex: '-1', 'aria-hidden': 'true' }, 'Add'),
      h('div', { class: 'actions' }, add)));
}

export function kitDialog() {
  const d = modal('Your recovery kit', (close) => {
    const box = h('div');
    const make = (secrets) => post('/api/kit', { secrets });
    const draw = (kit, types) => {
      const redraw = (next) => replace(box, draw(next, types));
      const writes = [...kit.places].filter((p) => p.can_write).map((p) => p.name);
      return h('div',
        h('p', { class: 'no-print' }, 'If this computer is lost, this page tells you, and Stowaway on another computer, where your backup is. Make a new one after you change where the backup is stored.'),
        writes.length > 0 && h('div', { class: 'no-print' }, notice('warn',
          h('p', h('strong', 'This key can do more than read.'), ` Whoever finds this kit could delete the backup in ${writes.join(' and ')}. Make a key that can only read, or leave it out.`),
          h('div', { class: 'actions' }, action('Leave the key out', async () => redraw(await make({})), 'small')))),
        kitSheet(kit),
        readKeys(kit.places, types, async (secrets) => { redraw(await make(secrets)); toast('The key works, and is in the kit now.'); }),
        notice('', 'Keep it away from this computer, for example in a password manager. The passphrase can be there, too, but not on the same sheet of paper.'),
        h('div', { class: 'actions no-print' },
          button('Save to a file', () => saveText(`stowaway-recovery-kit-${fmt.dayKey(Date.now())}.txt`, kit.text)),
          action('Copy the page', async () => { await navigator.clipboard.writeText(kit.text); toast('Copied. Paste it into your password manager.'); }, 'quiet'),
          action('Copy just the code', async () => { await navigator.clipboard.writeText(kit.code); toast('Copied. This one line holds the whole kit.'); }, 'quiet'),
          button('Print', () => window.print(), 'quiet'),
          button('Done', close, 'quiet')));
    };
    fill(box, () => Promise.all([make({}), storageTypes()]), ([kit, types]) => draw(kit, types), 'Making your recovery kit…');
    return box;
  }, { wide: true });
  d.classList.add('printable');
  return d;
}
