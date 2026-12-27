// Sizes are decimal (1 GB = 1e9 bytes), matching how storage is billed.
export function bytes(n) {
  if (!Number.isFinite(n)) return '–';
  const u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0;
  while (Math.abs(n) >= 999.5 && i < u.length - 1) { n /= 1000; i++; }
  const d = i === 0 || n >= 100 ? 0 : n >= 10 ? 1 : 2;
  return `${Number(n.toFixed(d))} ${u[i]}`;
}
export const gb = (n) => bytes(n * 1e9);
export const num = (n) => new Intl.NumberFormat('en-US').format(n ?? 0);
export const plural = (n, one, many = one + 's') => `${num(n)} ${n === 1 ? one : many}`;

export function money(v) {
  if (!Number.isFinite(v)) return '–';
  if (v === 0) return '$0';
  if (v < 0.005) return 'under $0.01';
  return new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD', maximumFractionDigits: v >= 1000 ? 0 : 2, minimumFractionDigits: v >= 1000 ? 0 : 2 }).format(v);
}

const valid = (t) => t && !String(t).startsWith('0001') && !Number.isNaN(Date.parse(t));
export const hasTime = valid;
export const dateTime = (t) => valid(t) ? new Date(t).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' }) : 'never';
export const time = (t) => valid(t) ? new Date(t).toLocaleTimeString(undefined, { timeStyle: 'short' }) : '–';
export const day = (t) => new Date(t).toLocaleDateString(undefined, { weekday: 'short', day: 'numeric', month: 'short', year: 'numeric' });
export const dayKey = (t) => { const d = new Date(t); return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`; };

export function ago(t) {
  if (!valid(t)) return 'never';
  const s = (Date.now() - Date.parse(t)) / 1000;
  const future = s < 0;
  const a = Math.abs(s);
  if (a < 60) return future ? 'in under a minute' : 'just now';
  const [n, u] = a < 3600 ? [a / 60, 'minute'] : a < 86400 ? [a / 3600, 'hour'] : [a / 86400, 'day'];
  const txt = plural(Math.round(n), u);
  return future ? `in ${txt}` : `${txt} ago`;
}

export function duration(sec) {
  if (!Number.isFinite(sec) || sec < 0) return '–';
  if (sec < 60) return `${Math.max(1, Math.round(sec))} s`;
  if (sec < 3600) return `${Math.round(sec / 60)} min`;
  const hh = Math.floor(sec / 3600);
  if (hh < 48) return `${hh} h ${Math.round((sec % 3600) / 60)} min`;
  return `${Math.round(sec / 86400)} days`;
}

// Snapshot paths look like /C/Users/me on Windows.
export function osPath(p) {
  const m = /^\/([A-Za-z])(\/.*)?$/.exec(p);
  return m ? `${m[1]}:${(m[2] || '/').replaceAll('/', '\\')}` : p;
}
