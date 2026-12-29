import { h, replace } from './dom.js';
import { get, subscribe, whenLocked, disconnect, takeKey } from './api.js';
import { button, failure, loading } from './ui.js';
import { inWindow, tellWindow } from './host.js';
import { dashboardView } from './views/dashboard.js';
import { startOverView } from './views/setup.js';
import { startView } from './views/simple.js';
import { filesView } from './views/files.js';
import { costView } from './views/cost.js';
import { activityView } from './views/activity.js';
import { settingsView } from './views/settings.js';

const routes = {
  '': ['Overview', dashboardView],
  files: ['Files', filesView],
  cost: ['Cost', costView],
  activity: ['Activity', activityView],
  settings: ['Settings', settingsView],
};
const main = document.getElementById('main');
const nav = document.getElementById('nav');
let cleanup = null, locked = false, wizard = false, startingOver = false, guardText = '', currentHash = '';

const app = {
  status: null,
  async refresh() {
    app.status = await get('/api/status');
    document.getElementById('version').textContent = app.status.version ? `v${app.status.version}` : '';
    return app.status;
  },
  guard(text) { guardText = text; tellWindow(`guard ${text}`); },
  unguard() { guardText = ''; tellWindow('guard'); },
  // Also redraws when the address is already there, as after the setup wizard.
  go(hash) { if (location.hash === hash) show(); else location.hash = hash; },
  wizardDone() { wizard = false; startingOver = false; nav.hidden = false; app.refresh().then(() => drawNav('')).catch(() => {}); },
};

window.addEventListener('beforeunload', (e) => { if (guardText) { e.preventDefault(); e.returnValue = guardText; } });

whenLocked(() => {
  if (locked) return;
  locked = true;
  app.unguard(); // what it was about is gone
  guardText = '';
  cleanup?.();
  disconnect();
  document.querySelectorAll('dialog').forEach((d) => d.remove());
  nav.hidden = true;
  document.title = 'Session ended · Stowaway';
  replace(main, h('div', { class: 'locked' },
    h('h1', 'This page is locked'),
    h('p', { class: 'lead' }, 'The session has ended, which is normal after Stowaway restarts. Your backups are not affected.'),
    inWindow && h('div', { class: 'actions' }, button('Open it again', () => tellWindow('again'))),
    h('p', 'Open Stowaway again: from its icon next to the clock, from the start menu, or in a terminal with'),
    h('p', { class: 'command' }, 'stowaway ui')));
  tellWindow('locked'); // it signs in again by itself
});

function drawNav(name) {
  const more = ['cost', 'activity'], few = (app.status.simple || app.status.restore_only) && !more.includes(name);
  replace(nav, Object.entries(routes).filter(([key]) => !few || !more.includes(key)).map(([key, [label]]) =>
    h('a', { href: `#/${key}`, 'aria-current': key === (routes[name] ? name : '') ? 'page' : null }, label)));
}

function show() {
  if (locked) return;
  const [name, ...rest] = location.hash.replace(/^#\/?/, '').split('/');
  if (name === 'main') return; // the skip link
  if (guardText && !window.confirm(`${guardText} Leave this page anyway?`)) { history.replaceState(null, '', currentHash || '#/'); return; }
  currentHash = location.hash;
  app.unguard();
  // Leaving the address of a restarted wizard gives it up.
  if (startingOver && name !== 'setup') { startingOver = false; wizard = false; }
  const setup = !app.status.configured || wizard;
  const again = !setup && name === 'setup';
  const [title, view] = setup ? ['Set up', (el, a) => startView(el, a, { replaceExisting: startingOver })]
    : again ? ['Set up', (el, a) => startOverView(el, a, () => { startingOver = true; wizard = true; show(); })]
      : routes[name] || routes[''];
  cleanup?.();
  cleanup = null;
  document.querySelectorAll('dialog').forEach((d) => d.close());
  wizard = setup;
  nav.hidden = setup;
  drawNav(name);
  document.title = `${title} · Stowaway`;
  replace(main);
  cleanup = view(main, app, rest);
}

document.querySelector('.skip').addEventListener('click', (e) => { e.preventDefault(); main.focus(); });
window.addEventListener('hashchange', () => {
  if (takeKey()) { location.reload(); return; } // a login link opened in this tab
  show(); window.scrollTo(0, 0);
});

const themeButton = document.getElementById('theme');
const dark = () => (document.documentElement.dataset.theme || (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')) === 'dark';
const labelTheme = () => { themeButton.textContent = dark() ? 'Light theme' : 'Dark theme'; tellWindow(`theme ${dark() ? 'dark' : 'light'}`); };
themeButton.addEventListener('click', () => {
  const next = dark() ? 'light' : 'dark';
  document.documentElement.dataset.theme = next;
  try { localStorage.setItem('stowaway-theme', next); } catch { /* not kept */ }
  labelTheme();
});
labelTheme();
if (inWindow) themeButton.after(button('Open in the browser', () => tellWindow('browser'), 'link small-text'));

async function boot() {
  takeKey(); // before the address is read as a page
  replace(main, loading('Opening your manifest…'));
  try {
    await app.refresh();
  } catch (e) {
    if (!locked) replace(main, failure(e, boot));
    return;
  }
  subscribe((type, data) => {
    if (type === 'status') {
      const was = app.status.configured;
      app.status = data;
      if (was !== data.configured && !wizard) show();
    }
  });
  show();
}
boot();
