// Moving one destination of a redundant backup somewhere else.
import { h, replace } from './dom.js';
import { post, follow } from './api.js';
import * as fmt from './format.js';
import { button, action, field, notice, fill, modal, jobProgress, confirmDialog, toast } from './ui.js';
import { priceChoices, storageChooser } from './storage.js';

export function replaceDialog(status, name, done = () => {}) {
  const names = status.destinations || [];
  const { data, parity } = status.redundancy || {};
  if (!(parity > 0)) return toast('Only a backup spread over several destinations can have one replaced.', 'bad');
  let old = names.includes(name) ? name : names[0];
  modal('Replace a destination', (close, signal) => {
    const box = h('div');
    fill(box, () => priceChoices(signal, data), ({ types, size, prices }) => {
      const out = h('div', { 'aria-live': 'polite' });
      const chooser = storageChooser(types, prices, {
        taken: () => names,
        intro: `Prices for this destination’s share, about ${fmt.gb(size)}. Choose a different company from the others, so that one failure cannot take two pieces.`,
      });
      const start = action('Replace it', async () => {
        const missing = chooser.problem();
        if (missing) return toast(missing, 'bad');
        const input = chooser.input();
        if (!(await confirmDialog('Replace this destination?', `The part kept on “${old}” is rebuilt on ${chooser.label()} from the others. Then backups use the new one. Nothing is deleted from “${old}”: if you stop paying for it, delete it yourself.`, 'Replace'))) return;
        const job = await post('/api/replace', { name: old, with: input });
        start.hidden = true;
        const prog = jobProgress(job);
        replace(out, prog, h('p', 'You can close this window. The work goes on and shows under Activity.'));
        const end = await follow(job, (j) => prog.update(j), signal);
        replace(out, notice(end.state === 'done' ? 'ok' : 'bad', end.error || end.summary || `The job ${end.state}.`));
        if (end.state !== 'done') start.hidden = false;
        done(end);
      });
      return h('div',
        field('Destination to replace', h('select', { value: old, onchange: (e) => { old = e.target.value; } }, names.map((n) => h('option', { value: n }, n)))),
        chooser.el,
        h('div', { class: 'actions' }, start, button('Close', close, 'quiet')),
        out);
    }, 'Looking up providers…');
    return box;
  }, { wide: true });
}
