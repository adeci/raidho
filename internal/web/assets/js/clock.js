import { s, h, fill, glyph, element } from "./dom.js";
import { stateSpan, windowNow, windowLevel, windowHours, splitWindows, resetsIn, windowLabel, shortWinTag } from "./tables.js";
import { now, ms, span, when, pct, int, plural, hm, until, ago } from "./fmt.js";
import { showTooltip, hideTooltip } from "./spline.js";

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
const RANK = { auth_error: 0, cooling: 1, healthy: 2, disabled: 3 };
const PROVIDER_ORDER = { claude: 0, codex: 1, grok: 2 };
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

// ranked picks the accounts with the least headroom first when >6 accounts
// compete for dial rings.
const ranked = (accounts, t0) => accounts.map(a => read(a, t0)).sort((x, y) =>
  (RANK[x.a.state] ?? 3) - (RANK[y.a.state] ?? 3) || (x.left ?? 2) - (y.left ?? 2) || x.a.alias.localeCompare(y.a.alias, undefined, { numeric: true }));

// cmpProvider groups accounts cleanly by provider (claude, codex, grok, then
// alphabetical fallback) and alias so same-provider accounts always sit adjacent.
function cmpProvider(x, y) {
  const px = PROVIDER_ORDER[x.a.kind] ?? 99;
  const py = PROVIDER_ORDER[y.a.kind] ?? 99;
  return px - py
    || String(x.a.kind || "").localeCompare(String(y.a.kind || ""))
    || x.a.alias.localeCompare(y.a.alias, undefined, { numeric: true });
}

// A failed login or a disabled account takes no traffic, whatever its quota.
const onDial = it => it.a.state === "healthy" || it.a.state === "cooling";
function winTint(a, w, healthy) {
  const lv = w ? windowLevel(w) : null;
  if (lv === "out") return "var(--bad)";
  if (a.state === "cooling" || lv === "low") return "var(--warn)";
  return healthy;
}

const clockStates = new WeakMap();

function accountTooltip(item, liveRec, t0) {
  const { a, ws } = item;
  const head = a.plan ? `${a.alias} · ${a.plan}` : a.alias;
  const rows = [];
  if (a.state !== "healthy") {
    const extra = a.state === "cooling" && a.cooling_until ? ` · ${until(a.cooling_until)}` : "";
    const cls = a.state === "cooling" ? "warn" : a.state === "auth_error" ? "bad" : "dim";
    rows.push(h("div.tip-row", h("span.tip-name.dim", "state"), h("span.tip-val", { class: cls }, a.state.replace("_", " ") + extra)));
  }
  if (!ws.length) {
    rows.push(h("div.tip-row", h("span.tip-name.dim", "quota"), h("span.tip-val.dim", "no reading")));
  } else {
    const { shortWin, longWin, extraWins } = splitWindows(ws, t0);
    const qRow = w => {
      const lv = windowLevel(w);
      const cls = lv === "out" ? "bad" : lv === "low" ? "warn" : null;
      const rst = w.reset ? "reset" : w.resets_at ? `${span(ms(w.resets_at) - t0)} (${when(w.resets_at)})` : "";
      const val = `${pct(leftOf(w))}${rst ? ` · ${rst}` : ""}`;
      return h("div.tip-row", h("span.tip-name.dim", windowLabel(w.name)), h("span.tip-val", { class: cls }, val));
    };
    if (shortWin) rows.push(qRow(shortWin));
    if (longWin) rows.push(qRow(longWin));
    for (const w of extraWins) rows.push(qRow(w));
  }
  const obsAt = a.quota?.observed_at || a.quota?.polled_at || "";
  if (obsAt) {
    const stale = t0 - ms(obsAt) > STALE;
    const obsAgo = ago(obsAt);
    rows.push(h("div.tip-row", h("span.tip-name.dim", "updated"), h("span.tip-val", { class: stale ? "warn" : "dim" }, obsAgo)));
    const polledAt = a.quota?.polled_at || "";
    if (polledAt) {
      const pollAgo = ago(polledAt);
      if (pollAgo !== obsAgo) {
        const pollStale = t0 - ms(polledAt) > STALE;
        rows.push(h("div.tip-row", h("span.tip-name.dim", "polled"), h("span.tip-val", { class: pollStale ? "warn" : "dim" }, pollAgo)));
      }
    }
  }
  const streaming = liveRec?.streaming || 0;
  const waiting = liveRec?.waiting || 0;
  const totalLive = streaming + waiting;
  if (totalLive > 0) {
    const txt = [streaming ? `${int(streaming)} streaming` : null, waiting ? `${int(waiting)} waiting` : null].filter(Boolean).join(", ");
    rows.push(h("div.tip-row", h("span.tip-name.dim", "in flight"), h("span.tip-val", { class: streaming ? "ok" : "warn" }, txt)));
  } else {
    rows.push(h("div.tip-row", h("span.tip-name.dim", "in flight"), h("span.tip-val.dim", "0")));
  }
  return [h("div.tip-head", head), ...rows, h("div.tip-hint", "click to view requests")];
}

function clearHover(st) {
  if (!st) return;
  st.hoveredAlias = null;
  for (const ring of st.ringByAlias.values()) {
    ring.classList.remove("is-hover", "is-dim");
  }
  for (const row of st.rowByAlias.values()) {
    row.classList.remove("is-hover");
  }
}

function setHover(st, alias, clientX, clientY) {
  if (!st) return;
  const item = st.itemByAlias.get(alias);
  if (!item) return;
  st.hoveredAlias = alias;
  st.lastX = clientX;
  st.lastY = clientY;
  const onClock = st.ringByAlias.has(alias);
  for (const [k, ring] of st.ringByAlias) {
    ring.classList.toggle("is-hover", k === alias);
    ring.classList.toggle("is-dim", onClock && k !== alias);
  }
  for (const [k, row] of st.rowByAlias) {
    row.classList.toggle("is-hover", k === alias);
  }
  showTooltip(clientX, clientY, accountTooltip(item, st.activeMap.get(alias), st.t0), {
    owner: st.el,
    onDismiss: () => clearHover(st),
  });
}

function openAccountRequests(el, alias) {
  hideTooltip(el);
  location.hash = `#requests?account=${encodeURIComponent(alias)}`;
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
  // Right hemisphere (0% … 100%): 5% minor ticks, 25% major ticks,
  // with crisp threshold markers at 10% (critical) and 30% (warning).
  for (let p = 5; p < 100; p += 5) {
    const major = p % 25 === 0;
    const thresh = p === 10 || p === 30;
    const hrs = (p / 100) * 12;
    const [x0, y0] = pt(157, hrs), [x1, y1] = pt(major ? 165 : thresh ? 164 : 162, hrs);
    const stroke = p === 10 ? "var(--bad)" : p === 30 ? "var(--warn)" : major ? "var(--dial-tick-major)" : "var(--dial-tick)";
    kids.push(s("line", { x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke }, "stroke-width": major || thresh ? 1.4 : 1 }));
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
function traffic(quarters, colors, el) {
  const max = Math.max(0, ...quarters.map(q => Object.values(q.attempts || {}).reduce((a, b) => a + b, 0)));
  const kids = [];
  if (!max) return { kids, max };
  quarters.slice(-48).reverse().forEach((q, i) => {
    const hrs = -(i + 0.5) / 4;
    const parts = [...colors].map(([name, color]) => [name, color, q.attempts?.[name] || 0]).filter(p => p[2] > 0);
    if (!parts.length) return;
    const total = parts.reduce((acc, p) => acc + p[2], 0);
    const windowLbl = `${hm(q.t)}–${hm(ms(q.t) + 15 * 60e3)}`;
    let r = TRAFFIC_IN;
    const segs = [];
    for (const [, color, n] of parts) {
      const len = (n / max) * TRAFFIC_LEN;
      const [x0, y0] = pt(r, hrs), [x1, y1] = pt(r + len, hrs);
      segs.push(s("line", { class: "clk-bar-seg", x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke: color }, "stroke-width": 4.2 }));
      r += len;
    }
    const [hx0, hy0] = pt(TRAFFIC_IN - 2, hrs);
    const [hx1, hy1] = pt(Math.max(r + 2, TRAFFIC_IN + 12), hrs);
    const barG = s("g", { class: "clk-bar" },
      s("line", { x1: f2(hx0), y1: f2(hy0), x2: f2(hx1), y2: f2(hy1), stroke: "transparent", "stroke-width": 7.5 }),
      segs);
    const showBarTip = e => {
      barG.classList.add("is-hover");
      showTooltip(e.clientX, e.clientY, [
        h("div.tip-head", windowLbl),
        ...parts.map(([name, color, n]) => h("div.tip-row",
          h("i.tip-dot", { style: { background: color } }),
          h("span.tip-name", name),
          h("span.tip-val", plural(n, "attempt")))),
        parts.length > 1 ? h("div.tip-total", h("span", "total"), h("span.tip-val", plural(total, "attempt"))) : null,
      ], { owner: el, onDismiss: () => barG.classList.remove("is-hover") });
    };
    const hideBarTip = () => {
      barG.classList.remove("is-hover");
      hideTooltip(el);
    };
    barG.addEventListener("pointerenter", showBarTip);
    barG.addEventListener("pointermove", showBarTip);
    barG.addEventListener("pointerleave", hideBarTip);
    barG.addEventListener("pointercancel", hideBarTip);
    kids.push(barG);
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
  return s("text", { class: "clk-label", x: C - 4, y: f2(C - r + 0.35 * font), "text-anchor": "end", "font-size": f2(font),
    style: { fill: a.state === "cooling" ? "var(--warn)" : "var(--ring-label)" } }, text);
}

// ringBand plots a single concentric arc (track + optional live glow/flow + headroom) for one window.
function ringBand(r, width, a, w, healthyColor, cls, withGlow = false) {
  const left = leftOf(w);
  const tint = winTint(a, w, healthyColor);
  const out = [s("path", { class: "clk-track", d: arc(r, 0, 12), fill: "none", style: { stroke: "var(--ring-track)" }, "stroke-width": f2(width) })];
  if (left > 0) {
    const d = arc(r, 0, Math.max(0.1, left * 12));
    if (withGlow) {
      out.push(s("path", { class: "clk-arc-glow", d, fill: "none", style: { stroke: tint }, "stroke-width": f2(width + 3.6) }));
    }
    out.push(s("path", { class: `clk-arc ${cls}`, d, fill: "none", style: { stroke: tint }, "stroke-width": f2(width) }));
    if (withGlow) {
      out.push(s("path", {
        class: "clk-arc-flow",
        d,
        pathLength: "100",
        fill: "none",
        "stroke-width": f2(Math.max(2, width - 1.4)),
        "stroke-linecap": "butt",
        "aria-hidden": "true",
      }));
    }
  }
  return out;
}

function rings(items, st) {
  const kids = [];
  const pitch = Math.min(18, (RINGS_OUT - RINGS_IN) / Math.max(items.length, 1));
  const mainW = Math.min(6, Math.max(4.6, pitch * 0.4));
  const subW = Math.min(2.6, Math.max(2.1, pitch * 0.18));
  const gap = Math.min(1.8, Math.max(1.4, pitch * 0.11));
  const pairH = mainW + gap + subW;
  const size = Math.min(9.5, pitch * 0.72);
  items.forEach(({ a, primary, sub }, i) => {
    const rMid = RINGS_OUT - pitch * (i + 0.5);
    const rMain = sub ? rMid + pairH / 2 - mainW / 2 : rMid;
    const rSub = rMid - pairH / 2 + subW / 2;

    const parts = [
      s("path", { class: "clk-hit", d: arc(rMid, 0, 12), fill: "none", stroke: "transparent", "stroke-width": f2(Math.max(pitch, 13)) }),
      ...ringBand(rMain, mainW, a, primary, "var(--ok)", "clk-arc-main", true),
    ];
    if (sub) {
      parts.push(...ringBand(rSub, subW, a, sub, "var(--accent)", "clk-arc-sub", false));
    }
    parts.push(ringLabel(a, rMid, size));

    const ringG = s("g", {
      class: "clk-ring",
      "data-account": a.alias,
      role: "button",
      tabindex: "0",
      "aria-label": `${a.alias}: view requests`,
    }, parts);

    const onMove = e => setHover(st, a.alias, e.clientX, e.clientY);
    const onLeave = () => {
      clearHover(st);
      hideTooltip(st.el);
    };
    ringG.addEventListener("pointerenter", onMove);
    ringG.addEventListener("pointermove", onMove);
    ringG.addEventListener("pointerleave", onLeave);
    ringG.addEventListener("pointercancel", onLeave);
    ringG.addEventListener("focus", () => {
      const r = ringG.getBoundingClientRect();
      if (r.width > 0) setHover(st, a.alias, r.left + r.width * 0.75, r.top + r.height * 0.35);
    });
    ringG.addEventListener("blur", onLeave);
    ringG.addEventListener("click", () => openAccountRequests(st.el, a.alias));
    ringG.addEventListener("keydown", e => {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        openAccountRequests(st.el, a.alias);
      }
    });

    st.ringByAlias.set(a.alias, ringG);
    kids.push(ringG);
  });
  return kids;
}

function winLine(w, t0, sub = false) {
  const level = windowLevel(w);
  const pctCls = level === "out" ? "bad" : level === "low" ? "warn" : null;
  const soon = !w.reset && w.resets_at && ms(w.resets_at) - t0 <= 12 * HOUR;
  const rst = resetsIn(w);
  return h("div.clk-win", { class: sub ? "clk-sub" : null },
    sub ? h("span.clk-tag", shortWinTag(w.name)) : null,
    h("span.clk-pct", { class: pctCls }, pct(leftOf(w))),
    h("span.clk-rst", { class: soon ? "soon" : null }, rst || ""));
}

// table lists every account grouped by provider and alias, 1 crisp row per
// account with laser-aligned 5h and 7d columns (scoped sub-windows stacked
// cleanly under 7d).
function table(items, t0, st) {
  if (!items.length) return h("p.empty", "No subscription accounts.");
  return h("table",
    h("thead", h("tr",
      h("th.clk-acct", "account"),
      h("th.n.clk-5h", { title: "short burst window (% left and time to reset)" }, "5h"),
      h("th.n.clk-7d", { title: "primary weekly window (% left and time to reset)" }, "7d"))),
    h("tbody", items.map(({ a, ws }) => {
      const obsAt = a.quota?.observed_at || a.quota?.polled_at;
      const stale = obsAt && t0 - ms(obsAt) > STALE;
      const name = h("td.clk-acct",
        h("div.clk-acct-row",
          glyph(element(a.kind)),
          h("span.clk-alias", a.alias),
          h("i.clk-live-dot", { "aria-hidden": "true" })),
        a.state === "healthy" ? null : h("div.sub", stateSpan(a)));

      const rowAttrs = {
        class: stale ? "stale click" : "click",
        "data-account": a.alias,
        role: "button",
        tabindex: "0",
        "aria-label": `${a.alias}: view requests`,
        onpointerenter: e => setHover(st, a.alias, e.clientX, e.clientY),
        onpointermove: e => setHover(st, a.alias, e.clientX, e.clientY),
        onpointerleave: () => { clearHover(st); hideTooltip(st.el); },
        onpointercancel: () => { clearHover(st); hideTooltip(st.el); },
        onfocus: e => {
          const r = e.currentTarget.getBoundingClientRect();
          if (r.width > 0) setHover(st, a.alias, r.left + r.width * 0.5, r.top);
        },
        onblur: () => { clearHover(st); hideTooltip(st.el); },
        onclick: () => openAccountRequests(st.el, a.alias),
        onkeydown: e => {
          if (e.key === "Enter" || e.key === " ") {
            e.preventDefault();
            openAccountRequests(st.el, a.alias);
          }
        },
      };

      let tr;
      if (!ws.length) {
        tr = h("tr", rowAttrs, name, h("td.dim.n.clk-q", { colspan: 2 }, "no quota reading"));
      } else {
        const { shortWin, longWin, extraWins } = splitWindows(ws, t0);
        const cell5h = h("td.n.clk-q.clk-5h",
          shortWin ? winLine(shortWin, t0, false) : h("div.clk-win.clk-none", h("span.dim", "—")));
        const cell7d = h("td.n.clk-q.clk-7d",
          longWin ? winLine(longWin, t0, false) : (!extraWins.length ? h("div.clk-win.clk-none", h("span.dim", "—")) : null),
          extraWins.map(w => winLine(w, t0, true)));
        tr = h("tr", rowAttrs, name, cell5h, cell7d);
      }
      st.rowByAlias.set(a.alias, tr);
      return tr;
    })));
}

// legend explains the dial; rest are the accounts it leaves out.
function legend(trafficMax, items, dialed, rest, t0) {
  const subNames = [...new Set(dialed.filter(it => it.sub).map(it => it.sub.name))];
  const levels = new Set(items.flatMap(it => it.ws.map(windowLevel)));
  const hasWarn = levels.has("low") || items.some(it => it.a.state === "cooling");
  const hasBad = levels.has("out");
  const floor = rest.every(it => it.t) ? Math.min(...rest.map(it => it.left)) : 0;
  const obs = items.map(it => ms(it.a.quota?.observed_at || it.a.quota?.polled_at)).filter(Boolean);
  let ageEl = null;
  if (obs.length) {
    const newest = Math.max(...obs);
    const oldest = Math.min(...obs);
    const newTxt = ago(newest);
    const oldTxt = ago(oldest);
    const newStale = t0 - newest > STALE;
    const oldStale = t0 - oldest > STALE;
    ageEl = newTxt === oldTxt
      ? h("span", { class: oldStale ? "warn" : null }, `quota updated ${newTxt}`)
      : h("span",
        h("span", { class: newStale ? "warn" : null }, `quota updated ${newTxt}`),
        " · ",
        h("span", { class: oldStale ? "warn" : null }, `oldest ${oldTxt}`));
  }
  return h("div.legend",
    h("span", trafficMax ? ["past 12 h · max ", h("b", int(trafficMax)), " / 15m"] : "no traffic in 12 h"),
    dialed.length ? h("span", h("i", { style: { background: "var(--ok)" } }), subNames.length ? "% left (main window)" : "% left") : null,
    subNames.length ? h("span", h("i", { style: { background: "var(--accent)", height: "4px", verticalAlign: "2px" } }), subNames.length === 1 ? `${subNames[0]} window` : "short window") : null,
    hasWarn ? h("span", h("i", { style: { background: "var(--warn)" } }), "under 30% or cooling") : null,
    hasBad ? h("span", h("i", { style: { background: "var(--bad)" } }), "under 10% / depleted") : null,
    ageEl,
    rest.length ? h("span", `the dial shows the ${dialed.length} with the least left${floor > 0 ? `; the rest have ${pct(floor)} or more` : ""}`) : null);
}

// setPoolLive updates per-account live waiting/streaming classes and the center
// hub badge in place without rebuilding the SVG.
export function setPoolLive(el, activeMap) {
  const st = clockStates.get(el);
  if (!st) return;
  const map = activeMap instanceof Map ? activeMap : new Map();
  st.activeMap = map;

  let totalLive = 0;
  let anyStreaming = false;

  for (const alias of st.itemByAlias.keys()) {
    const rec = map.get(alias);
    const streaming = (rec?.streaming || 0) > 0;
    const waiting = !streaming && (rec?.waiting || 0) > 0;
    if (rec) {
      totalLive += (rec.waiting || 0) + (rec.streaming || 0);
      if (streaming) anyStreaming = true;
    }
    const ring = st.ringByAlias.get(alias);
    if (ring) {
      ring.classList.toggle("live-stream", streaming);
      ring.classList.toggle("live-wait", waiting);
    }
    const row = st.rowByAlias.get(alias);
    if (row) {
      row.classList.toggle("live-stream", streaming);
      row.classList.toggle("live-wait", waiting);
    }
  }

  if (st.hubGroup) {
    st.hubGroup.classList.toggle("is-live", totalLive > 0);
    st.hubGroup.classList.toggle("is-streaming", anyStreaming);
    st.hubGroup.classList.toggle("is-waiting", totalLive > 0 && !anyStreaming);
  }
  if (st.hubLive) {
    st.hubLive.textContent = totalLive > 0 ? `${int(totalLive)} live` : "";
  }

  if (st.hoveredAlias && st.el.matches(":hover")) {
    const item = st.itemByAlias.get(st.hoveredAlias);
    if (item) {
      showTooltip(st.lastX, st.lastY, accountTooltip(item, map.get(st.hoveredAlias), st.t0), {
        owner: st.el,
        onDismiss: () => clearHover(st),
      });
    }
  }
}

export function drawClock(el, { quarters, colors, accounts, active }) {
  const prev = clockStates.get(el);
  const focusedEl = el.contains(document.activeElement)
    ? document.activeElement?.closest?.("[data-account]")
    : null;
  const focusedAlias = focusedEl?.dataset?.account || null;
  const focusKind = focusedEl ? (focusedEl.tagName.toLowerCase() === "tr" ? "row" : "ring") : null;
  const keepHover = prev?.hoveredAlias && (el.matches(":hover") || focusedAlias === prev.hoveredAlias)
    ? { alias: prev.hoveredAlias, x: prev.lastX, y: prev.lastY }
    : null;

  const t0 = now();
  const byTight = ranked(accounts, t0);
  const able = byTight.filter(onDial);
  const dialed = able.slice(0, MAX_RINGS).sort(cmpProvider);
  const rest = able.slice(MAX_RINGS);
  const items = [...byTight].sort(cmpProvider);
  const healthy = accounts.filter(a => a.state === "healthy").length;

  const st = {
    el,
    t0,
    ringByAlias: new Map(),
    rowByAlias: new Map(),
    itemByAlias: new Map(items.map(it => [it.a.alias, it])),
    activeMap: active instanceof Map ? active : new Map(),
    hubGroup: null,
    hubLive: null,
    hoveredAlias: null,
    lastX: 0,
    lastY: 0,
  };

  const t = traffic(quarters, colors, el);
  const hubLive = s("text", { class: "clk-hub-live", x: C, y: C - 12.5, "text-anchor": "middle", "font-size": 7.5 });
  const hubGroup = s("g", { class: "clk-hub" },
    s("circle", { class: "clk-hub-glow", cx: C, cy: C, r: 26.5, fill: "none" }),
    s("circle", { class: "clk-hub-bg", cx: C, cy: C, r: 24 }),
    hubLive,
    s("text", { x: C, y: C + 2, "text-anchor": "middle", style: { fill: "var(--text)" }, "font-size": 14 }, `${healthy}/${accounts.length}`),
    label(C, C + 14, "ready", { "font-size": 8.5 }));
  st.hubGroup = hubGroup;
  st.hubLive = hubLive;

  const svg = s("svg", { viewBox: "0 0 340 340", role: "img", "aria-label": `Pool clock: ${healthy} of ${accounts.length} accounts ready` },
    dial(), t.kids, rings(dialed, st),
    s("line", { x1: C, y1: C - 24, x2: C, y2: 18, style: { stroke: "var(--accent)" }, "stroke-width": 1.5 }),
    label(C, 13, "now", { style: { fill: "var(--accent)" } }),
    hubGroup);

  // The table scrolls on its own; a redraw keeps its place.
  const top = el.querySelector(".tbl")?.scrollTop || 0;
  fill(el, svg, h("div.key", h("div.tbl", table(items, t0, st)), legend(t.max, items, dialed, rest, t0)));
  el.querySelector(".tbl").scrollTop = top;
  clockStates.set(el, st);
  setPoolLive(el, st.activeMap);

  if (focusedAlias) {
    const target = focusKind === "row" ? st.rowByAlias.get(focusedAlias) : st.ringByAlias.get(focusedAlias);
    target?.focus?.({ preventScroll: true });
  }
  if (keepHover && st.itemByAlias.has(keepHover.alias)) {
    setHover(st, keepHover.alias, keepHover.x, keepHover.y);
  } else {
    hideTooltip(el);
  }
}
