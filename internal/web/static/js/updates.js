// New versions of Stowaway itself.
import { h, replace } from './dom.js';
import { get, post } from './api.js';
import * as fmt from './format.js';
import { action, radios, notice, loading } from './ui.js';

const BUSY = { waiting: 'The update starts as soon as nothing else is running.', downloading: 'Downloading the update…', installing: 'Installing. Stowaway opens again by itself in a moment.' };
// Why a version that installs by itself has not done so yet.
const WAITING = {
  page: 'It installs by itself a few minutes after you close this page. To have it now, choose Update now.',
  job: 'It installs by itself when the running job is done.',
  later: 'It installs by itself later. To have it now, choose Update now.',
};

export function updatesView(cfg, save) {
  const state = h('div', { 'aria-live': 'polite' }, loading('Looking…'));
  const el = h('div', state);
  let timer = null, stopped = false;
  const refresh = async () => {
    try { if (!stopped) draw(await get('/api/update')); } catch { /* it is being replaced right now */ }
  };
  const draw = (u) => {
    clearTimeout(timer);
    if (u.busy && !stopped) timer = setTimeout(refresh, 1500);
    const check = action('Check now', async () => draw(await post('/api/update/check', {})), 'quiet');
    replace(state,
      h('p', `This is version ${u.version}.`, !u.available && u.checked && ` No newer one as of ${fmt.dateTime(u.checked)}.`),
      !u.source ? h('p', { class: 'help' }, 'This copy was made without a place to get updates from, so it does not look for any.')
        : u.busy ? h('p', BUSY[u.busy] || 'Updating…')
          : u.available ? [
            u.failed === u.available ? notice('bad', `Version ${u.available} did not work on this computer, so the previous one was put back. Your backups are not affected.`)
              : notice('info', `Version ${u.available} is available.`),
            u.notes && h('p', u.notes),
            WAITING[u.waiting] && h('p', { class: 'help' }, WAITING[u.waiting]),
            u.can_install ? h('div', { class: 'actions' }, action(u.failed === u.available ? 'Try again' : 'Update now', async () => draw(await post('/api/update/install', {}))), check)
              : [h('p', 'This copy was not put here by the installer, so it cannot replace itself. Download the new version from where you got this one.'), h('div', { class: 'actions' }, check)],
          ] : h('div', { class: 'actions' }, check),
      u.error && !u.busy && h('p', { class: 'help' }, u.error));
    if (u.source && !el.choice) {
      el.append(el.choice = h('div',
        radios('New versions', [
          ['auto', 'Install by themselves (Recommended)', 'About once a day Stowaway looks for a new version. It installs it while no job is running, and goes back to the old one if the new one does not start.'],
          ['notify', 'Only tell me', 'You choose when to install.'],
          ['off', 'Do not look', 'You then also miss repairs of security faults.'],
        ], cfg.updates || 'auto', (v) => { cfg.updates = v; }),
        h('p', { class: 'help' }, 'Every update is checked against the signature of the people who make Stowaway. The request says nothing about you or your backups.'),
        save('Save updates', ['updates'])));
    }
  };
  refresh();
  el.stop = () => { stopped = true; clearTimeout(timer); };
  return el;
}
