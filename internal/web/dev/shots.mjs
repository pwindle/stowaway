// Takes the pictures in the README from the mock server, whose data is made up.
//   node --experimental-websocket shots.mjs [Chrome program]
// Writes docs/images/<page>-<light|dark>.png.
import { spawn } from 'node:child_process';
import { mkdtemp, mkdir, writeFile, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));
const out = join(here, '..', '..', '..', 'docs', 'images');
const chrome = process.argv[2] || 'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe';
const PORT = 7991, WIDTH = 1200, HEIGHT = 800;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(what, f) {
  for (let i = 0; i < 40; i++) { const v = await Promise.resolve().then(f).catch(() => null); if (v) return v; await sleep(150); }
  throw new Error(`waited in vain for ${what}`);
}

const click = (text) => `[...document.querySelectorAll('main button, main a')].find((b) => b.textContent.trim().startsWith(${JSON.stringify(text)}) && !b.disabled)?.click()`;
const shows = (text) => `document.querySelector('main').innerText.toLowerCase().includes(${JSON.stringify(text.toLowerCase())})`;
// name, mock state, address, then [what must be on the page, what to do next] in turn.
const shots = JSON.parse(await readFile(join(here, 'shots.json'), 'utf8'));

// A new tab, and the means to steer it.
async function openTab(port) {
  const tab = await (await fetch(`http://127.0.0.1:${port}/json/new?about:blank`, { method: 'PUT' })).json();
  const socket = new WebSocket(tab.webSocketDebuggerUrl);
  await new Promise((ok, no) => { socket.onopen = ok; socket.onerror = no; });
  let last = 0;
  const waiting = new Map();
  socket.onmessage = ({ data }) => { const m = JSON.parse(data); waiting.get(m.id)?.(m); waiting.delete(m.id); };
  const send = async (method, params = {}) => {
    // An answer can get lost when the page changes meanwhile.
    const m = await new Promise((ok, no) => {
      const id = ++last;
      const timer = setTimeout(() => no(new Error(`${method}: no answer`)), 5000);
      waiting.set(id, (answer) => { clearTimeout(timer); ok(answer); });
      socket.send(JSON.stringify({ id, method, params }));
    });
    if (m.error) throw new Error(`${method}: ${m.error.message}`);
    return m.result;
  };
  const run = async (expression) => (await send('Runtime.evaluate', { expression, returnByValue: true })).result.value;
  const close = async () => { socket.close(); await fetch(`http://127.0.0.1:${port}/json/close/${tab.id}`); };
  return { send, run, close };
}

const profile = await mkdtemp(join(tmpdir(), 'stowaway-shots-'));
// Without this file Chrome tests a new profile for a blank Windows password by
// signing in with one, and a few of those lock the Windows account.
await writeFile(join(profile, 'Local State'), '{"password_manager":{"os_password_blank":false,"os_password_last_changed":"99999999999999999"}}');
const mock = spawn(process.execPath, [join(here, 'mock.mjs')], { env: { ...process.env, PORT: String(PORT) }, stdio: 'ignore' });
const browser = spawn(chrome, ['--headless=new', `--user-data-dir=${profile}`, '--remote-debugging-port=0', '--no-first-run', '--hide-scrollbars', 'about:blank'], { stdio: 'ignore' });
try {
  const port = await until('Chrome', async () => (await readFile(join(profile, 'DevToolsActivePort'), 'utf8')).split('\n')[0]);
  await until('the mock server', () => fetch(`http://127.0.0.1:${PORT}/`));

  await mkdir(out, { recursive: true });
  for (const theme of ['light', 'dark']) {
    for (const { name, state, address, steps, top, height = HEIGHT } of shots) {
      const { send, run, close } = await openTab(port);
      await send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-color-scheme', value: theme }] });
      await send('Emulation.setDeviceMetricsOverride', { width: WIDTH, height, deviceScaleFactor: 1.5, mobile: false });
      await send('Page.navigate', { url: `http://127.0.0.1:${PORT}/?state=${state}` });
      await until('the page', () => run("location.host !== '' && document.querySelector('main h1') !== null"));
      if (address) await run(`location.hash = ${JSON.stringify(address)}`);
      for (const [text, press] of steps) {
        await until(`"${text}" in ${name}`, () => run(shows(text)));
        if (press) await run(click(press));
      }
      await sleep(400);
      await run(`document.activeElement?.blur(); window.scrollTo(0, ${top ? `[...document.querySelectorAll('main h1, main h2, main h3')].find((e) => e.textContent.startsWith(${JSON.stringify(top)})).getBoundingClientRect().top + scrollY - 24` : 0})`);
      await sleep(200);
      const { data } = await send('Page.captureScreenshot', { format: 'png' });
      await writeFile(join(out, `${name}-${theme}.png`), Buffer.from(data, 'base64'));
      console.log(`${name}-${theme}.png`);
      await close();
    }
  }
} finally {
  mock.kill();
  browser.kill();
  await sleep(500);
  await rm(profile, { recursive: true, force: true, maxRetries: 10, retryDelay: 300 }).catch(() => console.error(`Left behind: ${profile}`));
}
