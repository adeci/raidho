// skew aligns now() with the server clock, so countdowns match the server.
let skew = 0;
export const setServerNow = t => { if (t) skew = new Date(t).getTime() - Date.now(); };
export const now = () => Date.now() + skew;
export const ms = t => (t ? new Date(t).getTime() : 0);

const CLOCK_KEY = "raidho-clock";
let serverTZ = "";
let serverAbbr = "";
let clockFmt = loadClockFmt();
const tfListeners = new Set();

function loadClockFmt() {
  if (typeof document !== "undefined") {
    const attr = document.documentElement?.dataset?.clock;
    if (attr === "12h" || attr === "24h") return attr;
  }
  try {
    const v = localStorage.getItem(CLOCK_KEY);
    if (v === "12h" || v === "24h") return v;
  } catch {}
  return "24h";
}

function applyClockAttr() {
  if (typeof document !== "undefined" && document.documentElement) {
    document.documentElement.dataset.clock = clockFmt;
  }
}
applyClockAttr();

let cachedSig = "";
let fmts = null;
let cachedServerTZ = "";
let serverPartsFmt = null;

function resetFormatters() {
  cachedSig = "";
  fmts = null;
  cachedServerTZ = "";
  serverPartsFmt = null;
}

function notifyTimeFormat() {
  for (const fn of tfListeners) fn();
}

function validTZ(tz) {
  if (!tz || typeof tz !== "string" || tz === "Local") return "";
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: tz });
    return tz;
  } catch {
    return "";
  }
}

export function setServerTime(res) {
  if (!res || typeof res !== "object") return;
  if (res.now) setServerNow(res.now);
  if (!("tz" in res) && !("tz_abbr" in res)) return;
  let changed = false;
  const nextTZ = typeof res.tz === "string" ? validTZ(res.tz) : "";
  const nextAbbr = nextTZ && typeof res.tz_abbr === "string" ? res.tz_abbr : "";
  if (nextTZ !== serverTZ) {
    serverTZ = nextTZ;
    changed = true;
  }
  if (nextAbbr !== serverAbbr) {
    serverAbbr = nextAbbr;
    changed = true;
  }
  if (changed) {
    resetFormatters();
    notifyTimeFormat();
  }
}

export const clockFormat = () => clockFmt;

export function setClockFormat(fmt) {
  const next = fmt === "12h" ? "12h" : "24h";
  if (next === clockFmt) return;
  clockFmt = next;
  applyClockAttr();
  try { localStorage.setItem(CLOCK_KEY, clockFmt); } catch {}
  resetFormatters();
  notifyTimeFormat();
}

export const toggleClockFormat = () => setClockFormat(clockFmt === "12h" ? "24h" : "12h");

export function localTimeZone() {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "";
  } catch {
    return "";
  }
}

export const serverTimeZone = () => serverTZ;

export function serverTZAbbr() {
  if (serverAbbr) return serverAbbr;
  if (!serverTZ) return "";
  try {
    const part = new Intl.DateTimeFormat("en-US", { timeZone: serverTZ, timeZoneName: "short" })
      .formatToParts(new Date(now()))
      .find(p => p.type === "timeZoneName");
    return part?.value || "";
  } catch {
    return "";
  }
}

export function onTimeFormatChange(fn) {
  tfListeners.add(fn);
  return () => tfListeners.delete(fn);
}

if (typeof window !== "undefined") {
  window.addEventListener("storage", e => {
    if (e.key !== CLOCK_KEY) return;
    const next = e.newValue === "12h" ? "12h" : "24h";
    if (next === clockFmt) return;
    clockFmt = next;
    applyClockAttr();
    resetFormatters();
    notifyTimeFormat();
  });
}

function fmtCache() {
  if (fmts && cachedSig === clockFmt) return fmts;
  const is12 = clockFmt === "12h";
  fmts = {
    hm: new Intl.DateTimeFormat("en-US", is12
      ? { hour: "numeric", minute: "2-digit", hour12: true }
      : { hour: "2-digit", minute: "2-digit", hourCycle: "h23" }),
    hms: new Intl.DateTimeFormat("en-US", is12
      ? { hour: "numeric", minute: "2-digit", second: "2-digit", hour12: true }
      : { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" }),
    shortDate: new Intl.DateTimeFormat("en-US", { month: "short", day: "numeric" }),
    tzShort: new Intl.DateTimeFormat("en-US", { timeZoneName: "short" }),
  };
  cachedSig = clockFmt;
  return fmts;
}

function serverPartsFormat() {
  if (!serverTZ) return null;
  if (serverPartsFmt && cachedServerTZ === serverTZ) return serverPartsFmt;
  serverPartsFmt = new Intl.DateTimeFormat("en-US", {
    timeZone: serverTZ,
    year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", second: "2-digit",
    hourCycle: "h23",
  });
  cachedServerTZ = serverTZ;
  return serverPartsFmt;
}

export function tzAbbr(t = null) {
  const d = t === null || t === undefined || t === "" ? new Date(now()) : toDate(t);
  if (!d) return "";
  try {
    const part = fmtCache().tzShort.formatToParts(d).find(p => p.type === "timeZoneName");
    return part?.value || "";
  } catch {
    return "";
  }
}

export const timeFormatSig = () => `${clockFmt}|${localTimeZone()}|${tzAbbr()}|${serverTimeZone()}`;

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
const cleanSpaces = s => s.replace(/[\u00a0\u202f]/g, " ").replace(/^24:/, "00:");

function toDate(t) {
  if (t === null || t === undefined || t === "") return null;
  const v = t instanceof Date ? t.getTime() : new Date(t).getTime();
  return Number.isFinite(v) ? new Date(v) : null;
}

// zonedParts extracts calendar/clock fields in serverTZ (0-indexed mo).
export function zonedParts(t) {
  const d = toDate(t);
  if (!d) return null;
  const fmt = serverPartsFormat();
  if (!fmt) {
    return {
      y: d.getFullYear(),
      mo: d.getMonth(),
      d: d.getDate(),
      H: d.getHours(),
      M: d.getMinutes(),
      S: d.getSeconds(),
    };
  }
  const out = {};
  for (const p of fmt.formatToParts(d)) {
    if (p.type !== "literal") out[p.type] = Number(p.value);
  }
  return {
    y: out.year,
    mo: out.month - 1,
    d: out.day,
    H: out.hour === 24 ? 0 : out.hour,
    M: out.minute,
    S: out.second,
  };
}

function tzOffsetMS(utcMS) {
  const p = zonedParts(utcMS);
  return Date.UTC(p.y, p.mo, p.d, p.H, p.M, p.S, 0) - utcMS;
}

// zonedDate constructs a Date for wall-clock fields in serverTZ (0-indexed mo).
export function zonedDate(y, mo, d, H = 0, M = 0, S = 0) {
  if (!serverTZ) return new Date(y, mo, d, H, M, S, 0);
  const target = Date.UTC(y, mo, d, H, M, S, 0);
  const norm = new Date(target);
  const ny = norm.getUTCFullYear(), nmo = norm.getUTCMonth(), nd = norm.getUTCDate();
  const nH = norm.getUTCHours(), nM = norm.getUTCMinutes(), nS = norm.getUTCSeconds();
  const guess = target - tzOffsetMS(target);
  let best = Infinity;
  const seen = new Set();
  for (const probe of [guess - 7200e3, guess - 3600e3, guess, guess + 3600e3]) {
    const off = tzOffsetMS(probe);
    if (seen.has(off)) continue;
    seen.add(off);
    const cand = target - off;
    const p = zonedParts(cand);
    if (p.y === ny && p.mo === nmo && p.d === nd && p.H === nH && p.M === nM && p.S === nS && cand < best) {
      best = cand;
    }
  }
  if (best !== Infinity) return new Date(best);
  return new Date(Math.max(guess, target - tzOffsetMS(guess)));
}

// parseTimestamp parses 24h ("YYYY-MM-DD HH:MM[:SS]") and 12h ("YYYY-MM-DD h:MM[:SS] AM/PM") in local time,
// accepting an optional trailing timezone token (e.g. EST, UTC, GMT-5, GMT+05:30).
export function parseTimestamp(str) {
  if (typeof str !== "string") return null;
  const m = /^(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{1,2}):(\d{2})(?::(\d{2}))?(?:\s*([AaPp][Mm]))?(?:\s+((?:GMT|UTC)[+-]\d{1,2}(?::[0-5]\d)?|[A-Z][A-Za-z]{1,4}))?)?$/.exec(str.trim());
  if (!m) return null;
  if (m[8] && /^[AaPp][Mm]$/.test(m[8])) return null;
  const y = Number(m[1]), mo = Number(m[2]) - 1, d = Number(m[3]);
  let H = m[4] ? Number(m[4]) : 0;
  const M = m[5] ? Number(m[5]) : 0;
  const S = m[6] ? Number(m[6]) : 0;
  const mer = m[7]?.toUpperCase() || "";
  if (M > 59 || S > 59) return null;
  if (mer) {
    if (H < 1 || H > 12) return null;
    if (mer === "AM") H = H === 12 ? 0 : H;
    else H = H === 12 ? 12 : H + 12;
  } else if (H > 23) {
    return null;
  }
  const dt = new Date(y, mo, d, H, M, S, 0);
  if (isNaN(dt) || dt.getFullYear() !== y || dt.getMonth() !== mo || dt.getDate() !== d) return null;
  return dt;
}

export function hm(t) {
  const d = toDate(t);
  return d ? cleanSpaces(fmtCache().hm.format(d)) : "—";
}

export function hms(t) {
  const d = toDate(t);
  return d ? cleanSpaces(fmtCache().hms.format(d)) : "—";
}

export function day(t) {
  const d = toDate(t);
  return d ? `${String(d.getFullYear()).padStart(4, "0")}-${two(d.getMonth() + 1)}-${two(d.getDate())}` : "—";
}

export function shortDate(t) {
  const d = toDate(t);
  return d ? fmtCache().shortDate.format(d) : "—";
}

export function stamp(t) {
  if (!t) return "—";
  const d = toDate(t);
  if (!d) return "—";
  const abbr = tzAbbr(d);
  return `${day(d)} ${hm(d)}${abbr ? " " + abbr : ""}`;
}

export function stampSec(t) {
  if (!t) return "—";
  const d = toDate(t);
  if (!d) return "—";
  const abbr = tzAbbr(d);
  return `${day(d)} ${hms(d)}${abbr ? " " + abbr : ""}`;
}

export function when(t) {
  if (!t) return "—";
  const d = toDate(t);
  if (!d) return "—";
  if (day(d) === day(now())) {
    const abbr = tzAbbr(d);
    return `${hms(d)}${abbr ? " " + abbr : ""}`;
  }
  return stamp(d);
}
