// skew aligns now() with the server clock, so countdowns match the server.
let skew = 0;
export const setServerNow = t => { if (t) skew = new Date(t).getTime() - Date.now(); };
export const now = () => Date.now() + skew;
export const ms = t => (t ? new Date(t).getTime() : 0);

export const int = n => (n === null || n === undefined ? "—" : Math.round(n).toLocaleString("en-US"));
export const plural = (n, one, many = one + "s") => `${int(n)} ${n === 1 ? one : many}`;

// tok rounds into the next unit rather than print 1000k or 1000.0M.
export function tok(n) {
  if (n === null || n === undefined) return "—";
  const a = Math.abs(n);
  if (a >= 999.95e6) return (n / 1e9).toFixed(2) + "B";
  if (a >= 999.5e3) return (n / 1e6).toFixed(1) + "M";
  if (a >= 1e4) return Math.round(n / 1e3) + "k";
  if (a >= 1e3) return (n / 1e3).toFixed(1) + "k";
  return String(Math.round(n));
}

// usd formats micro-USD; null means unpriced.
export function usd(micros) {
  if (micros === null || micros === undefined) return "—";
  const v = micros / 1e6;
  if (v === 0) return "$0";
  if (Math.abs(v) < 0.01) return "$" + v.toFixed(4);
  if (Math.abs(v) < 1) return "$" + v.toFixed(3);
  if (Math.abs(v) < 1000) return "$" + v.toFixed(2);
  return "$" + Math.round(v).toLocaleString("en-US");
}

// money shows "—" rather than $0 when every row with tokens lacks a price.
export const money = (micros, unpriced) => (!micros && unpriced ? "—" : usd(micros));

// perM formats USD per million tokens.
export function perM(v) {
  if (v === null || v === undefined) return "—";
  if (v === 0) return "$0";
  return "$" + (v < 1 ? +v.toPrecision(2) : +v.toFixed(2));
}

export const pct = f => (f === null || f === undefined ? "—" : Math.round(f * 100) + "%");

// span formats a duration in ms.
export function span(d) {
  const s = Math.max(0, Math.round(d / 1000));
  if (s < 60) return s + "s";
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, "0")}s`;
  const hrs = Math.floor(m / 60);
  if (hrs < 24) return `${hrs}h ${String(m % 60).padStart(2, "0")}m`;
  return `${Math.floor(hrs / 24)}d ${hrs % 24}h`;
}

export const until = t => (t ? span(ms(t) - now()) : "—");

// ago formats a past timestamp as a concise relative age.
export function ago(t) {
  const ts = ms(t);
  if (!ts) return "never";
  const s = Math.max(0, Math.floor((now() - ts) / 1000));
  if (s < 60) return "just now";
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ago`;
  const hrs = Math.floor(m / 60);
  if (hrs < 24) return `${hrs}h ago`;
  return `${Math.floor(hrs / 24)}d ago`;
}

export function dur(d) {
  if (d === null || d === undefined) return "—";
  if (d < 1000) return Math.round(d) + "ms";
  if (d < 60e3) return (d / 1000).toFixed(1) + "s";
  return span(d);
}

const two = n => String(n).padStart(2, "0");
export const hm = t => { const d = new Date(ms(t)); return `${two(d.getHours())}:${two(d.getMinutes())}`; };
export const hms = t => { const d = new Date(ms(t)); return `${hm(d)}:${two(d.getSeconds())}`; };
export const day = t => { const d = new Date(ms(t)); return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())}`; };
export const shortDate = t => new Date(ms(t)).toLocaleDateString("en-US", { month: "short", day: "numeric" });
export const stamp = t => (t ? `${day(t)} ${hm(t)}` : "—");
export const stampSec = t => (t ? `${day(t)} ${hms(t)}` : "—");

export function when(t) {
  const d = new Date(ms(t));
  if (d.toDateString() === new Date(now()).toDateString()) return hm(d);
  return d.toLocaleDateString("en-GB", { weekday: "short" }) + " " + hm(d);
}
