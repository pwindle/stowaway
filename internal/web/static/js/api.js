import { sseParser } from './sse.js';

export class ApiError extends Error {
  constructor(status, body) {
    super(body?.error || `The request failed (${status}).`);
    this.status = status;
    this.code = body?.code || '';
    this.body = body || {};
  }
}

// The session is a cookie together with this key, which the login hands over in
// the address. localStorage belongs to one port, unlike cookies.
const KEY = 'stowaway-key';
let memoryKey = '';
export function takeKey() {
  const m = /^#key=([^&]+)/.exec(globalThis.location?.hash || '');
  if (!m) return false;
  memoryKey = decodeURIComponent(m[1]);
  try { localStorage.setItem(KEY, memoryKey); } catch { /* kept for this page only */ }
  history.replaceState(null, '', location.pathname + location.search);
  return true;
}
// Read every time, so that a new login in another tab is picked up.
function sessionKey() {
  try { return localStorage.getItem(KEY) || memoryKey; } catch { return memoryKey; }
}
const keyHeader = () => (sessionKey() ? { 'X-Stowaway-Key': sessionKey() } : {});

let onLocked = () => {};
export const whenLocked = (fn) => { onLocked = fn; };

export async function api(method, path, body, opts = {}) {
  const init = { method, headers: keyHeader(), credentials: 'same-origin', signal: opts.signal };
  if (method !== 'GET') {
    init.headers['X-Stowaway'] = '1';
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body ?? {});
  }
  let res;
  try {
    res = await fetch(path, init);
  } catch (e) {
    if (e.name === 'AbortError') throw e;
    throw new ApiError(0, { error: 'Stowaway on this computer is not answering. Check that it is still running, then try again.' });
  }
  const json = await res.json().catch(() => null);
  if (res.status === 401) onLocked();
  if (!res.ok) throw new ApiError(res.status, json);
  return json;
}
export const get = (p, o) => api('GET', p, undefined, o);
export const post = (p, b, o) => api('POST', p, b, o);
export const put = (p, b, o) => api('PUT', p, b, o);
export const del = (p) => api('DELETE', p);
export const q = (params) => new URLSearchParams(params).toString();

// One event stream for the whole page. It is read with fetch, because
// EventSource cannot send the session key.
const listeners = new Set();
let stream = null;
export function subscribe(fn) {
  listeners.add(fn);
  if (!stream) connect();
  return () => listeners.delete(fn);
}
export function disconnect() { stream?.abort(); stream = null; }

const SILENCE = 45000; // the server sends a heartbeat every 15 seconds
function pause(ms, signal) {
  return new Promise((resolve) => {
    const t = setTimeout(resolve, ms);
    signal.addEventListener('abort', () => { clearTimeout(t); resolve(); }, { once: true });
  });
}
function deliver(type, text) {
  if (!['job', 'status', 'log'].includes(type)) return;
  let data;
  try { data = JSON.parse(text); } catch { data = text; }
  for (const fn of listeners) fn(type, data);
}
async function connect() {
  const own = (stream = new AbortController());
  let wait = 1000;
  while (!own.signal.aborted) {
    const attempt = new AbortController();
    const stop = () => attempt.abort();
    own.signal.addEventListener('abort', stop);
    let quiet;
    const alive = () => { clearTimeout(quiet); quiet = setTimeout(stop, SILENCE); };
    try {
      alive();
      const res = await fetch('/api/events', { headers: keyHeader(), credentials: 'same-origin', signal: attempt.signal });
      if (res.status === 401) { onLocked(); break; }
      if (!res.ok || !res.body) throw new Error(`events: ${res.status}`);
      const push = sseParser(deliver);
      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        alive();
        wait = 1000;
        push(decoder.decode(value, { stream: true }));
      }
    } catch { /* reconnect below */ }
    clearTimeout(quiet);
    own.signal.removeEventListener('abort', stop);
    if (own.signal.aborted) break;
    await pause(wait, own.signal);
    wait = Math.min(wait * 2, 30000);
  }
}

// A download cannot send headers, so it gets a ticketed address first.
export async function download(path) {
  const { url } = await post('/api/downloads', { path });
  const a = document.createElement('a');
  a.setAttribute('href', url);
  a.setAttribute('download', '');
  a.click();
}

// Follow a job until it ends. Events drive it; polling covers lost events.
export function follow(job, onUpdate, signal) {
  return new Promise((resolve, reject) => {
    let last = job;
    let timer = null;
    const done = () => { clearInterval(timer); off(); };
    const see = (j) => {
      if (!j || j.id !== job.id || last.state !== 'running') return;
      last = j;
      onUpdate?.(j);
      if (j.state !== 'running') { done(); resolve(j); }
    };
    const off = subscribe((type, data) => { if (type === 'job') see(data); });
    timer = setInterval(() => get(`/api/jobs/${encodeURIComponent(job.id)}`).then(see).catch(() => {}), 2000);
    signal?.addEventListener('abort', () => { done(); reject(new DOMException('aborted', 'AbortError')); });
    onUpdate?.(job);
    if (job.state !== 'running') { done(); resolve(job); }
  });
}
