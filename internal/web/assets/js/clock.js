import { s, h, fill, glyph, element, diamond } from "./dom.js";
import { stateSpan, windowNow, windowLevel, resetsIn } from "./tables.js";
import { now, ms, when, pct, int, hm, ago } from "./fmt.js";

// The pool clock is a 24 h dial with now at the top. The left half shows the
// past 12 h of traffic. On the right half each subscription account that can
// take traffic has a ring as long as the share left in its tightest shared
// quota window, with a diamond where any of its windows resets within 12 h.
const C = 170, HOUR = 3600e3;
const TRAFFIC_IN = 113, TRAFFIC_LEN = 27, RINGS_OUT = 100, RINGS_IN = 30;
// Past six rings an alias no longer fits beside its ring, so the dial keeps
// the accounts with the least left; the table beside it lists them all.
const MAX_RINGS = 6;
const LEVEL = { low: "var(--warn)", out: "var(--bad)" };
const RANK = { auth_error: 0, cooling: 1, healthy: 2, disabled: 3 };
const STALE = 30 * 60e3;

const ang = hrs => ((-90 + hrs * 15) * Math.PI) / 180;
const pt = (r, hrs) => [C + r * Math.cos(ang(hrs)), C + r * Math.sin(ang(hrs))];
const f2 = n => n.toFixed(2);
function arc(r, h0, h1) {
  const [x0, y0] = pt(r, h0), [x1, y1] = pt(r, h1);
  return `M${f2(x0)} ${f2(y0)} A${r} ${r} 0 ${h1 - h0 > 12 ? 1 : 0} 1 ${f2(x1)} ${f2(y1)}`;
}
// Dial text is var(--muted) unless styled otherwise; see app.css.
const label = (x, y, text, attrs) => s("text", { x: f2(x), y: f2(y), "text-anchor": "middle", "font-size": 10, ...attrs }, text);

// read takes an account's quota windows as of now and, of the shared ones,
// the tightest: the one with the least left.
function read(a) {
  const ws = (a.quota?.windows || []).map(windowNow);
  let t = null;
  for (const w of ws) if (w.shared && (!t || w.used > t.used)) t = w;
  return { a, ws, t, left: t && Math.min(1, Math.max(0, 1 - t.used)) };
}

// ranked puts the accounts with the least headroom first: failed logins,
// cooling, then the rest by the share left; disabled ones last.
const ranked = accounts => accounts.map(read).sort((x, y) =>
  (RANK[x.a.state] ?? 3) - (RANK[y.a.state] ?? 3) || (x.left ?? 2) - (y.left ?? 2) || x.a.alias.localeCompare(y.a.alias));

// A failed login or a disabled account takes no traffic, whatever its quota.
const onDial = it => it.a.state === "healthy" || it.a.state === "cooling";
const tint = it => (it.a.state === "cooling" ? "var(--warn)" : LEVEL[windowLevel(it.t)] || "var(--ok)");

// marks lists an account's resets within 12 h: windows that reset together
// share a mark, and the end of cooling gets one unless a window reset is it.
function marks({ a, ws }, t0) {
  const out = [];
  const ahead = t => (ms(t) - t0) / HOUR;
  const near = hrs => out.find(m => Math.abs(m.hrs - hrs) < 0.05);
  for (const w of ws) {
    const hrs = ahead(w.resets_at);
    if (w.reset || !w.resets_at || hrs > 12) continue;
    const same = near(hrs);
    if (same) same.names.push(w.name);
    else out.push({ hrs, names: [w.name] });
  }
  const end = ahead(a.cooling_until);
  if (a.state === "cooling" && a.cooling_until && end > 0 && end <= 12 && !near(end)) out.push({ hrs: end, names: [] });
  return out;
}

function dial() {
  const kids = [];
  // Major ticks reach outward, clear of the hour labels inside them; now has
  // a line of its own.
  for (let q = -24; q < 24; q++) {
    if (!q) continue;
    const major = q % 6 === 0;
    const [x0, y0] = pt(157, q / 2), [x1, y1] = pt(major ? 165 : 162, q / 2);
    kids.push(s("line", { x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke: major ? "var(--dial-tick-major)" : "var(--dial-tick)" }, "stroke-width": major ? 1.4 : 1 }));
  }
  for (const hr of [-9, -6, -3, 3, 6, 9, 12]) {
    const [x, y] = pt(147, hr);
    kids.push(label(x, y + 3.5, hr === 12 ? "±12h" : (hr > 0 ? "+" : "−") + Math.abs(hr) + "h"));
  }
  kids.push(s("circle", { cx: C, cy: C, r: 109, fill: "none", style: { stroke: "var(--dial-ring)" } }));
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

function rings(items, t0) {
  const kids = [];
  const pitch = Math.min(16, (RINGS_OUT - RINGS_IN) / Math.max(items.length, 1));
  const width = Math.max(2.5, pitch * 0.62);
  const d = Math.max(2.6, Math.min(4, width * 0.55));
  const size = Math.min(9.5, pitch * 0.8);
  items.forEach((it, i) => {
    const { a, t, left } = it;
    const r = RINGS_OUT - pitch * (i + 0.5);
    const what = `${a.alias}: ${t ? `${pct(left)} left in ${t.name}` : "no quota reading"}${a.state === "cooling" ? ", cooling" : ""}`;
    kids.push(s("path", { d: arc(r, 0, 12), fill: "none", style: { stroke: "var(--ring-track)" }, "stroke-width": width }, s("title", null, what)));
    if (left > 0) {
      kids.push(s("path", { d: arc(r, 0, Math.max(0.1, left * 12)), fill: "none", style: { stroke: tint(it) }, "stroke-width": width }, s("title", null, what)));
    }
    for (const m of marks(it, t0)) {
      const [x, y] = pt(r, m.hrs);
      const at = when(t0 + m.hrs * HOUR);
      const title = m.names.length ? `${a.alias}: ${m.names.join(" and ")} ${m.names.length > 1 ? "reset" : "resets"} ${at}` : `${a.alias}: cooling ends ${at}`;
      kids.push(s("rect", { x: f2(x - d), y: f2(y - d), width: f2(2 * d), height: f2(2 * d), style: { fill: "var(--accent)", stroke: "var(--bg)" }, "stroke-width": 1, transform: `rotate(45 ${f2(x)} ${f2(y)})` },
        s("title", null, title)));
    }
    kids.push(ringLabel(a, r, size));
  });
  return kids;
}

function windowRow(w, t0) {
  const level = windowLevel(w);
  const soon = !w.reset && w.resets_at && ms(w.resets_at) - t0 <= 12 * HOUR;
  return [
    h("td.m", { class: w.shared ? null : "dim", title: w.shared ? w.name : `${w.name}: does not limit the whole account` }, w.name),
    h("td.n", { class: level === "out" ? "bad" : level === "low" ? "warn" : null }, pct(Math.max(0, 1 - w.used))),
    h("td.n.dim", { title: w.resets_at && !w.reset ? when(w.resets_at) : null }, soon ? diamond() : null, resetsIn(w)),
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
function legend(trafficMax, dialed, rest, t0) {
  const tints = new Set(dialed.filter(it => it.left > 0).map(tint));
  const floor = rest.every(it => it.t) ? Math.min(...rest.map(it => it.left)) : 0;
  return h("div.legend",
    h("span", trafficMax ? ["attempts / 15 min, max ", h("b", int(trafficMax))] : "no traffic in 12 h"),
    dialed.length ? h("span", h("i", { style: { background: "var(--ok)" } }), "left in the tightest window") : null,
    tints.has("var(--warn)") ? h("span", h("i", { style: { background: "var(--warn)" } }), "under 25% or cooling") : null,
    tints.has("var(--bad)") ? h("span", h("i", { style: { background: "var(--bad)" } }), "rejected") : null,
    dialed.some(it => marks(it, t0).length) ? h("span", diamond(), "reset within 12 h") : null,
    rest.length ? h("span", `the dial shows the ${dialed.length} with the least left${floor > 0 ? `; the rest have ${pct(floor)} or more` : ""}`) : null);
}

export function drawClock(el, { quarters, colors, accounts }) {
  const t0 = now();
  const items = ranked(accounts);
  const able = items.filter(onDial);
  const dialed = able.slice(0, MAX_RINGS);
  const healthy = accounts.filter(a => a.state === "healthy").length;
  const t = traffic(quarters, colors);
  const svg = s("svg", { viewBox: "0 0 340 340", role: "img", "aria-label": `Pool clock: ${healthy} of ${accounts.length} accounts ready` },
    dial(), t.kids, rings(dialed, t0),
    s("line", { x1: C, y1: C - 24, x2: C, y2: 8, style: { stroke: "var(--accent)" }, "stroke-width": 1.5 }),
    label(C, 13, "now", { style: { fill: "var(--accent)" } }),
    s("circle", { cx: C, cy: C, r: 24, style: { fill: "var(--panel)", stroke: "var(--brand)" } }),
    s("text", { x: C, y: C + 2, "text-anchor": "middle", style: { fill: "var(--text)" }, "font-size": 14 }, `${healthy}/${accounts.length}`),
    label(C, C + 14, "ready", { "font-size": 8.5 }));
  // The table scrolls on its own; a redraw keeps its place.
  const top = el.querySelector(".tbl")?.scrollTop || 0;
  fill(el, svg, h("div.key", h("div.tbl", table(items, t0)), legend(t.max, dialed, able.slice(MAX_RINGS), t0)));
  el.querySelector(".tbl").scrollTop = top;
}
