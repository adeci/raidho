import { s, h, fill, glyph, element } from "./dom.js";
import { stateSpan, windowNow, windowLevel, resetsIn } from "./tables.js";
import { now, ms, when, span, pct, int, hm, ago } from "./fmt.js";

// The pool clock is a split-hemisphere dial with now at the top. The left half
// (−12h … now) shows the past 12 h of traffic. The right half (0% … 100%) shows
// concentric headroom rings per subscription account: the primary (longer)
// shared window as the main arc, paired with a slim inner sub-arc for a shorter
// burst window (e.g. 5h) when present.
const C = 170, HOUR = 3600e3;
const TRAFFIC_IN = 113, TRAFFIC_LEN = 27, RINGS_OUT = 100, RINGS_IN = 30;
// Past six rings an alias no longer fits beside its ring, so the dial keeps
// the accounts with the least left; the table beside it lists them all.
const MAX_RINGS = 6;
const LEVEL = { low: "var(--warn)", out: "var(--bad)" };
const RANK = { auth_error: 0, cooling: 1, healthy: 2, disabled: 3 };
const STALE = 30 * 60e3;
const UNIT_HRS = { m: 1 / 60, h: 1, d: 24, w: 168 };

const ang = hrs => ((-90 + hrs * 15) * Math.PI) / 180;
const pt = (r, hrs) => [C + r * Math.cos(ang(hrs)), C + r * Math.sin(ang(hrs))];
const f2 = n => n.toFixed(2);
function arc(r, h0, h1) {
  const [x0, y0] = pt(r, h0), [x1, y1] = pt(r, h1);
  return `M${f2(x0)} ${f2(y0)} A${r} ${r} 0 ${h1 - h0 > 12 ? 1 : 0} 1 ${f2(x1)} ${f2(y1)}`;
}
// Dial text is var(--muted) unless styled otherwise; see app.css.
const label = (x, y, text, attrs) => s("text", { x: f2(x), y: f2(y), "text-anchor": "middle", "font-size": 10, ...attrs }, text);

// windowHours orders shared windows from longest (primary, e.g. 7d/month) to
// shortest (burst sub-window, e.g. 5h).
function windowHours(w, t0) {
  if (w.name === "month") return 30 * 24;
  if (w.name === "secondary") return 7 * 24;
  if (w.name === "primary") return 5;
  const m = /^(\d+)([mhdw])$/.exec(w.name);
  if (m) return Number(m[1]) * UNIT_HRS[m[2]];
  return w.resets_at ? Math.max(0, (ms(w.resets_at) - t0) / HOUR) : 0;
}

const leftOf = w => (w ? Math.min(1, Math.max(0, 1 - w.used)) : null);

// read takes an account's quota windows as of now, splitting shared windows
// into primary (longest) and optional sub (shortest burst), while keeping the
// tightest window for ranking.
function read(a, t0) {
  const ws = (a.quota?.windows || []).map(windowNow);
  const shared = ws.filter(w => w.shared);
  let t = null;
  for (const w of shared) if (!t || w.used > t.used) t = w;
  const byLen = [...shared].sort((x, y) => windowHours(y, t0) - windowHours(x, t0));
  const primary = byLen[0] || null;
  const sub = byLen.length > 1 ? byLen[byLen.length - 1] : null;
  return { a, ws, t, left: leftOf(t), primary, sub };
}

// ranked puts the accounts with the least headroom first: failed logins,
// cooling, then the rest by the share left; disabled ones last.
const ranked = (accounts, t0) => accounts.map(a => read(a, t0)).sort((x, y) =>
  (RANK[x.a.state] ?? 3) - (RANK[y.a.state] ?? 3) || (x.left ?? 2) - (y.left ?? 2) || x.a.alias.localeCompare(y.a.alias));

// A failed login or a disabled account takes no traffic, whatever its quota.
const onDial = it => it.a.state === "healthy" || it.a.state === "cooling";
const winTint = (a, w, healthy) => (a.state === "cooling" ? "var(--warn)" : LEVEL[windowLevel(w)] || healthy);

function winTitle(a, w, t0) {
  if (!w) return `${a.alias}: no quota reading${a.state === "cooling" ? ", cooling" : ""}`;
  const reset = w.reset ? "reset" : w.resets_at ? `resets in ${span(ms(w.resets_at) - t0)}` : "";
  const extra = [reset, a.state === "cooling" ? "cooling" : ""].filter(Boolean).join(", ");
  return `${a.alias} · ${w.name}: ${pct(leftOf(w))} left${extra ? ` (${extra})` : ""}`;
}

function dial() {
  const kids = [];
  // Left hemisphere (−12h … now): 30m minor ticks, 3h major ticks.
  for (let q = -23; q < 0; q++) {
    const major = q % 6 === 0;
    const [x0, y0] = pt(157, q / 2), [x1, y1] = pt(major ? 165 : 162, q / 2);
    kids.push(s("line", { x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke: major ? "var(--dial-tick-major)" : "var(--dial-tick)" }, "stroke-width": major ? 1.4 : 1 }));
  }
  for (const hr of [-9, -6, -3]) {
    const [x, y] = pt(147, hr);
    kids.push(label(x, y + 3.5, `−${Math.abs(hr)}h`));
  }
  // Right hemisphere (0% … 100%): 5% minor ticks, 25% major ticks (amber at 25%).
  for (let p = 5; p < 100; p += 5) {
    const major = p % 25 === 0;
    const hrs = (p / 100) * 12;
    const [x0, y0] = pt(157, hrs), [x1, y1] = pt(major ? 165 : 162, hrs);
    const stroke = p === 25 ? "var(--warn)" : major ? "var(--dial-tick-major)" : "var(--dial-tick)";
    kids.push(s("line", { x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke }, "stroke-width": major ? 1.4 : 1 }));
  }
  for (const p of [25, 50, 75]) {
    const [x, y] = pt(143, (p / 100) * 12);
    kids.push(label(x, y + 3.5, `${p}%`));
  }
  // 6 o'clock meridian separates the −12h traffic rim from the 100% quota rim.
  kids.push(
    s("line", { x1: C, y1: C + 109, x2: C, y2: C + 165, style: { stroke: "var(--dial-tick-major)" }, "stroke-width": 1.4 }),
    label(C - 6, C + 150.5, "−12h", { "text-anchor": "end" }),
    label(C + 6, C + 150.5, "100%", { "text-anchor": "start" }),
    s("circle", { cx: C, cy: C, r: 109, fill: "none", style: { stroke: "var(--dial-ring)" } }));
  return kids;
}

// quarters are oldest first; the newest bar sits just left of now.
function traffic(quarters, colors) {
  const max = Math.max(0, ...quarters.map(q => Object.values(q.attempts || {}).reduce((a, b) => a + b, 0)));
  const kids = [];
  if (!max) return { kids, max };
  quarters.slice(-48).reverse().forEach((q, i) => {
    const hrs = -(i + 0.5) / 4;
    const parts = [...colors].map(([name, color]) => [name, color, q.attempts?.[name] || 0]).filter(p => p[2] > 0);
    const title = `${hm(q.t)}: ${parts.map(([name, , n]) => `${name} ${n}`).join(", ")}`;
    let r = TRAFFIC_IN;
    for (const [, color, n] of parts) {
      const len = (n / max) * TRAFFIC_LEN;
      const [x0, y0] = pt(r, hrs), [x1, y1] = pt(r + len, hrs);
      kids.push(s("line", { x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke: color }, "stroke-width": 4.2, opacity: 0.85 }, s("title", null, title)));
      r += len;
    }
  });
  return { kids, max };
}

// ringLabel sets the alias left of now, clear of the traffic: a long one
// smaller, and one still too long cut in the middle.
function ringLabel(a, r, size) {
  const room = Math.sqrt((TRAFFIC_IN - 1) ** 2 - (r + 0.4 * size) ** 2) - 4;
  const font = Math.max(7.5, Math.min(size, room / (0.6 * a.alias.length)));
  const fit = Math.floor(room / (0.6 * font));
  const text = a.alias.length <= fit ? a.alias
    : a.alias.slice(0, Math.ceil((fit - 1) / 2)) + "…" + a.alias.slice(a.alias.length - Math.floor((fit - 1) / 2));
  return s("text", { x: C - 4, y: f2(C - r + 0.35 * font), "text-anchor": "end", "font-size": f2(font),
    style: { fill: a.state === "cooling" ? "var(--warn)" : "var(--ring-label)" } }, text);
}

// ringBand plots a single concentric arc (track + headroom) for one window.
function ringBand(r, width, a, w, healthyColor, t0) {
  const what = winTitle(a, w, t0);
  const left = leftOf(w);
  const out = [s("path", { d: arc(r, 0, 12), fill: "none", style: { stroke: "var(--ring-track)" }, "stroke-width": f2(width) }, s("title", null, what))];
  if (left > 0) {
    out.push(s("path", { d: arc(r, 0, Math.max(0.1, left * 12)), fill: "none", style: { stroke: winTint(a, w, healthyColor) }, "stroke-width": f2(width) }, s("title", null, what)));
  }
  return out;
}

function rings(items, t0) {
  const kids = [];
  const pitch = Math.min(18, (RINGS_OUT - RINGS_IN) / Math.max(items.length, 1));
  const mainW = Math.min(6, Math.max(4.6, pitch * 0.4));
  const subW = Math.min(2.6, Math.max(2.1, pitch * 0.18));
  const gap = Math.min(1.8, Math.max(1.4, pitch * 0.11));
  const pairH = mainW + gap + subW;
  const size = Math.min(9.5, pitch * 0.72);
  items.forEach(({ a, primary, sub }, i) => {
    const rMid = RINGS_OUT - pitch * (i + 0.5);
    if (sub) {
      const rMain = rMid + pairH / 2 - mainW / 2;
      const rSub = rMid - pairH / 2 + subW / 2;
      kids.push(...ringBand(rMain, mainW, a, primary, "var(--ok)", t0));
      kids.push(...ringBand(rSub, subW, a, sub, "var(--accent)", t0));
    } else {
      kids.push(...ringBand(rMid, mainW, a, primary, "var(--ok)", t0));
    }
    kids.push(ringLabel(a, rMid, size));
  });
  return kids;
}

function windowRow(w, t0) {
  const level = windowLevel(w);
  const soon = !w.reset && w.resets_at && ms(w.resets_at) - t0 <= 12 * HOUR;
  return [
    h("td.m", { class: w.shared ? null : "dim", title: w.shared ? w.name : `${w.name}: does not limit the whole account` }, w.name),
    h("td.n", { class: level === "out" ? "bad" : level === "low" ? "warn" : null }, pct(Math.max(0, 1 - w.used))),
    h("td.n", { class: soon ? "soon" : "dim", title: w.resets_at && !w.reset ? when(w.resets_at) : null }, resetsIn(w)),
  ];
}

// table lists every account, least headroom first, a row per quota window as
// the upstream names it.
function table(items, t0) {
  if (!items.length) return h("p.empty", "No subscription accounts.");
  return h("table",
    h("thead", h("tr", h("th", "account"), h("th", "window"), h("th.n", "left"), h("th.n", { title: "time to the reset" }, "resets in"))),
    items.map(({ a, ws }) => {
      const stale = a.quota && t0 - ms(a.quota.observed_at) > STALE;
      const name = h("td", { rowspan: Math.max(1, ws.length), title: a.quota ? `${a.alias}: quota read ${ago(a.quota.observed_at)}` : a.alias },
        glyph(element(a.kind)), a.alias, a.state === "healthy" ? null : h("div.sub", stateSpan(a)));
      return h("tbody", { class: stale ? "stale" : null },
        ws.length
          ? ws.map((w, j) => h("tr", j ? null : name, windowRow(w, t0)))
          : h("tr", name, h("td.dim", { colspan: 3 }, "no quota reading")));
    }));
}

// legend explains the dial; rest are the accounts it leaves out.
function legend(trafficMax, items, dialed, rest) {
  const subNames = [...new Set(dialed.filter(it => it.sub).map(it => it.sub.name))];
  const levels = new Set(items.flatMap(it => it.ws.map(windowLevel)));
  const hasWarn = levels.has("low") || items.some(it => it.a.state === "cooling");
  const hasBad = levels.has("out");
  const floor = rest.every(it => it.t) ? Math.min(...rest.map(it => it.left)) : 0;
  return h("div.legend",
    h("span", trafficMax ? ["past 12 h · max ", h("b", int(trafficMax)), " / 15m"] : "no traffic in 12 h"),
    dialed.length ? h("span", h("i", { style: { background: "var(--ok)" } }), subNames.length ? "% left (main window)" : "% left") : null,
    subNames.length ? h("span", h("i", { style: { background: "var(--accent)", height: "4px", verticalAlign: "2px" } }), subNames.length === 1 ? `${subNames[0]} window` : "short window") : null,
    hasWarn ? h("span", h("i", { style: { background: "var(--warn)" } }), "under 25% or cooling") : null,
    hasBad ? h("span", h("i", { style: { background: "var(--bad)" } }), "depleted / rejected") : null,
    rest.length ? h("span", `the dial shows the ${dialed.length} with the least left${floor > 0 ? `; the rest have ${pct(floor)} or more` : ""}`) : null);
}

export function drawClock(el, { quarters, colors, accounts }) {
  const t0 = now();
  const items = ranked(accounts, t0);
  const able = items.filter(onDial);
  const dialed = able.slice(0, MAX_RINGS);
  const healthy = accounts.filter(a => a.state === "healthy").length;
  const t = traffic(quarters, colors);
  const svg = s("svg", { viewBox: "0 0 340 340", role: "img", "aria-label": `Pool clock: ${healthy} of ${accounts.length} accounts ready` },
    dial(), t.kids, rings(dialed, t0),
    s("line", { x1: C, y1: C - 24, x2: C, y2: 18, style: { stroke: "var(--accent)" }, "stroke-width": 1.5 }),
    label(C, 13, "now", { style: { fill: "var(--accent)" } }),
    s("circle", { cx: C, cy: C, r: 24, style: { fill: "var(--panel)", stroke: "var(--brand)" } }),
    s("text", { x: C, y: C + 2, "text-anchor": "middle", style: { fill: "var(--text)" }, "font-size": 14 }, `${healthy}/${accounts.length}`),
    label(C, C + 14, "ready", { "font-size": 8.5 }));
  // The table scrolls on its own; a redraw keeps its place.
  const top = el.querySelector(".tbl")?.scrollTop || 0;
  fill(el, svg, h("div.key", h("div.tbl", table(items, t0)), legend(t.max, items, dialed, able.slice(MAX_RINGS))));
  el.querySelector(".tbl").scrollTop = top;
}
