// Second copies: a complete extra backup, shown on the overview and in settings.
import { h, replace } from './dom.js';
import { post } from './api.js';
import * as fmt from './format.js';
import { button, action, notice, fill, modal, toast } from './ui.js';
import { priceChoices, storageChooser } from './storage.js';

export const syncCopy = (name, verify = false) => post('/api/copies/sync', { name, verify });

// The tag and the lines that describe one copy of the status.
export function copyFacts(c) {
  const tag = c.damaged ? ['failed', 'damaged'] : c.away ? ['', 'not connected'] : c.down && !c.current ? ['failed', 'failed']
    : c.current ? ['done', 'up to date'] : ['partial', 'behind'];
  return {
    tag,
    lines: [
      fmt.hasTime(c.synced) ? `Up to date as of ${fmt.dateTime(c.synced)}` : 'Not filled yet',
      c.damaged ? `Could not repair: ${c.damaged}` : !c.away && !c.current && c.down,
    ].filter(Boolean),
  };
}

export function copyRow(c, buttons) {
  const facts = copyFacts(c);
  return h('li',
    h('span', h('strong', c.name), facts.lines.map((t) => h('span', { class: 'sub' }, t))),
    h('span', { class: 'actions' }, h('span', { class: `tag ${facts.tag[0]}` }, facts.tag[1]), buttons));
}

export function addCopyDialog(taken, done = () => {}) {
  modal('Add a copy', (close, signal) => {
    const box = h('div');
    fill(box, () => priceChoices(signal), ({ types, size, prices }) => {
      const chooser = storageChooser(types, prices, {
        taken: () => taken, initial: 'own', ownInitial: 'local',
        intro: `Prices for a complete copy, about ${fmt.gb(size)}.`,
      });
      const out = h('div', { 'aria-live': 'polite' });
      const add = action('Add this copy', async () => {
        const missing = chooser.problem();
        if (missing) return toast(missing, 'bad');
        const input = chooser.input();
        await post('/api/copies', input);
        add.hidden = true;
        replace(out, notice('ok', h('p', 'Added. It is filled after the next backup, or now if you like.'),
          action('Bring it up to date now', async () => { await syncCopy(input.name); close(); toast('Started. It shows under Activity.'); }, 'small')));
        done();
      });
      return h('div',
        h('p', 'A second, complete backup, for example on a drive at home. It may be unplugged; it catches up when it is back.'),
        chooser.el,
        h('div', { class: 'actions' }, add, button('Close', close, 'quiet')),
        out);
    }, 'Looking up providers…');
    return box;
  }, { wide: true });
}
