import { s, h, fill, glyph, element } from "./dom.js";
import { stateSpan, windowNow, windowLevel, windowHours, splitWindows, resetsIn, windowLabel, shortWinTag } from "./tables.js";
import { now, ms, span, when, pct, int, until, ago, timeFormatSig } from "./fmt.js";
import { showTooltip, hideTooltip } from "./spline.js";
import { morphNumber } from "./morph.js";

// The pool clock is a unified 270° runway dial (0% … 100% clockwise from 12
// o'clock to 9 o'clock). Because 0%→100% of a weekly quota and 0d→7d until
// reset share the exact same linear scale, an outer 1d–7d chapter ring pairs
// with a reset-time diamond on each account's track: a bar reaching past its
// diamond has enough quota to last until reset; stopping short shows a dashed
// amber shortfall. The open top-left quadrant holds untruncated account labels.
const C = 170, HOUR = 3600e3;
const SWEEP = 270;
const RINGS_OUT = 100, RINGS_IN = 30;
// Past six rings an alias no longer fits beside its ring, so the dial keeps
// the accounts with the least left; the table beside it lists them all.
const MAX_RINGS = 6;
const RANK = { auth_error: 0, cooling: 1, healthy: 2, disabled: 3 };
const PROVIDER_ORDER = { claude: 0, codex: 1, grok: 2 };
const STALE = 30 * 60e3;
const SETTLE_MS = 1020;

const rad = deg => ((deg - 90) * Math.PI) / 180;
const pt = (r, deg) => [C + r * Math.cos(rad(deg)), C + r * Math.sin(rad(deg))];
const f2 = n => n.toFixed(2);
function arc(r, d0, d1) {
  const [x0, y0] = pt(r, d0), [x1, y1] = pt(r, d1);
  return `M${f2(x0)} ${f2(y0)} A${r} ${r} 0 ${Math.abs(d1 - d0) > 180 ? 1 : 0} 1 ${f2(x1)} ${f2(y1)}`;
}
// Dial text is var(--muted) unless styled otherwise; see app.css.
const label = (x, y, text, attrs) => s("text", { x: f2(x), y: f2(y), "text-anchor": "middle", "font-size": 9.5, ...attrs }, text);

const leftOf = w => (w ? Math.min(1, Math.max(0, 1 - w.used)) : null);

function cycleLeftFrac(w, t0) {
  if (!w || w.reset || !w.resets_at) return null;
  const totalHrs = windowHours(w, t0);
  if (!(totalHrs > 0)) return null;
  const remHrs = Math.max(0, (ms(w.resets_at) - t0) / HOUR);
  return Math.min(1, Math.max(0, remHrs / totalHrs));
}

function isSevenDayWindow(w, t0) {
  if (!w) return false;
  const hrs = windowHours(w, t0);
  return hrs >= 144 && hrs <= 192;
}

// Splits shared windows into primary (longest) and optional sub (shortest),
// keeping tightest t for ranking.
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

const ranked = (accounts, t0) => accounts.map(a => read(a, t0)).sort((x, y) =>
  (RANK[x.a.state] ?? 3) - (RANK[y.a.state] ?? 3) || (x.left ?? 2) - (y.left ?? 2) || x.a.alias.localeCompare(y.a.alias, undefined, { numeric: true }));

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
const reducedMotion = () => typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches;
let svgSeq = 0;

function arcOffset(left) {
  if (!(left > 0)) return "101";
  return (100 - Math.max(0.8, Math.min(100, left * 100))).toFixed(2);
}

function accountTooltip(item, liveRec, t0, touchHint = false) {
  const { a, ws, primary } = item;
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
    const tFrac = cycleLeftFrac(primary, t0);
    const qLeft = leftOf(primary);
    if (tFrac != null && qLeft != null) {
      const delta = Math.round((qLeft - tFrac) * 100);
      const paceTxt = delta < -1 ? `${delta}% behind reset` : delta > 1 ? `+${delta}% ahead of reset` : "on pace for reset";
      rows.push(h("div.tip-row", h("span.tip-name.dim", "runway"), h("span.tip-val", { class: delta < -1 ? "warn" : "ok" }, paceTxt)));
    }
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
  return [h("div.tip-head", head), ...rows, h("div.tip-hint", touchHint ? "tap again for requests" : "click to view requests")];
}

function clearHover(st) {
  if (!st) return;
  st.hoveredAlias = null;
  st.touchAlias = null;
  for (const ring of st.ringByAlias.values()) {
    ring.classList.remove("is-hover", "is-dim");
  }
  for (const row of st.rowByAlias.values()) {
    row.classList.remove("is-hover");
  }
}

function setHover(st, alias, clientX, clientY, isTouch = false) {
  if (!st) return;
  const item = st.itemByAlias.get(alias);
  if (!item) return;
  st.hoveredAlias = alias;
  st.touchAlias = isTouch ? alias : null;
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
  showTooltip(clientX, clientY, accountTooltip(item, st.activeMap.get(alias), st.t0, isTouch), {
    owner: st.el,
    isTouch,
    onDismiss: () => clearHover(st),
  });
}

function openAccountRequests(el, alias) {
  hideTooltip(el);
  location.hash = `#requests?account=${encodeURIComponent(alias)}`;
}

function dial(showWeekChapter) {
  const kids = [];
  // Inner quota scale (0% … 100% over 270°): 5% minor, 25% major, 10%/30% thresholds.
  const tickIn = showWeekChapter ? 116 : 134;
  const tickMaj = showWeekChapter ? 124 : 145;
  const tickThr = showWeekChapter ? 123 : 143;
  const tickMin = showWeekChapter ? 120 : 140;
  const pctR = showWeekChapter ? 135 : 156;
  for (let p = 5; p <= 100; p += 5) {
    const major = p % 25 === 0;
    const thresh = p === 10 || p === 30;
    const deg = (p / 100) * SWEEP;
    const [x0, y0] = pt(tickIn, deg), [x1, y1] = pt(major ? tickMaj : thresh ? tickThr : tickMin, deg);
    const stroke = p === 10 ? "var(--bad)" : p === 30 ? "var(--warn)" : major ? "var(--dial-tick-major)" : "var(--dial-tick)";
    kids.push(s("line", { x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke }, "stroke-width": major || thresh ? 1.4 : 1 }));
  }
  for (const p of [25, 50, 75, 100]) {
    const [x, y] = pt(p === 100 && showWeekChapter ? 134 : pctR, (p / 100) * SWEEP);
    kids.push(label(x, y + 3.4, `${p}%`, { "font-size": showWeekChapter ? 9 : 9.6 }));
  }

  // Outer 7-day chapter ring (1d … 7d aligned 1:1 with 0% … 100%).
  if (showWeekChapter) {
    kids.push(s("path", { d: arc(147, 0, SWEEP), fill: "none", style: { stroke: "var(--dial-ring)" }, "stroke-width": 1 }));
    for (let d = 1; d <= 7; d++) {
      const deg = (d / 7) * SWEEP;
      const [x0, y0] = pt(147, deg), [x1, y1] = pt(154, deg);
      const [lx, ly] = pt(163, deg);
      kids.push(
        s("line", { x1: f2(x0), y1: f2(y0), x2: f2(x1), y2: f2(y1), style: { stroke: "var(--brand-dim)" }, "stroke-width": 1.3 }),
        label(lx, ly + 3.2, `${d}d`, { "font-size": 9, style: { fill: "var(--brand)" } })
      );
    }
  }

  // Inner boundary arc + clean top-left account bay header.
  kids.push(
    s("path", { d: arc(112, 0, SWEEP), fill: "none", style: { stroke: "var(--dial-ring)" }, "stroke-width": 1 }),
    label(C - 8, 57, "accounts", { "text-anchor": "end", "font-size": 8.4, style: { fill: "var(--muted)", letterSpacing: "0.06em" } }),
    s("line", { x1: C - 84, y1: 62, x2: C - 6, y2: 62, style: { stroke: "var(--rule)" }, "stroke-width": 1 })
  );
  return kids;
}

// ringLabel sits in the open top-left quadrant (9 → 12 o'clock) with ample room.
function ringLabel(a, r, size) {
  const room = 136;
  const font = Math.max(8, Math.min(size, room / (0.62 * Math.max(1, a.alias.length))));
  const fit = Math.floor(room / (0.62 * font));
  const text = a.alias.length <= fit ? a.alias
    : a.alias.slice(0, Math.ceil((fit - 1) / 2)) + "…" + a.alias.slice(a.alias.length - Math.floor((fit - 1) / 2));
  return s("text", { class: "clk-label", x: C - 7, y: f2(C - r + 0.35 * font), "text-anchor": "end", "font-size": f2(font),
    style: { fill: a.state === "cooling" ? "var(--warn)" : "var(--ring-label)" } }, text);
}

function diamondTransform(r, deg) {
  const [dx, dy] = pt(r, deg);
  return { dx, dy, x: f2(dx - 3.4), y: f2(dy - 3.4), rot: `rotate(${(deg + 45).toFixed(1)} ${f2(dx)} ${f2(dy)})` };
}

function ringBand(r, width, a, w, t0, healthyColor, cls, opts = {}) {
  const { withEmber = false, withRunway = false, filters = null } = opts;
  const left = leftOf(w);
  const tint = winTint(a, w, healthyColor);
  const fullD = arc(r, 0, SWEEP);
  const off = arcOffset(left);
  const vis = left > 0 ? "visible" : "hidden";
  const qDeg = Math.max(0.8, (left || 0) * SWEEP);
  const activeD = left > 0 ? arc(r, 0, qDeg) : "";
  const [tx, ty] = pt(r, qDeg);

  const track = s("path", { class: "clk-track", d: fullD, fill: "none", style: { stroke: "var(--ring-track)" }, "stroke-width": f2(width) });

  let emberUnder = null, emberOver = null, emberHalo = null, emberCore = null, emberTipGlow = null, emberTipDot = null;
  if (withEmber && filters) {
    emberHalo = s("path", {
      class: "clk-energy-anim clk-ember-halo",
      d: activeD,
      fill: "none",
      filter: `url(#${filters.fWide})`,
      visibility: vis,
      "stroke-width": f2(width + 6.2),
      "stroke-linecap": "round",
      "aria-hidden": "true",
    });
    emberUnder = s("g", { class: "clk-energy-env" }, emberHalo);

    emberCore = s("path", {
      class: "clk-energy-anim clk-ember-core",
      d: activeD,
      fill: "none",
      visibility: vis,
      "stroke-width": f2(Math.max(1.8, width * 0.34)),
      "aria-hidden": "true",
    });
    emberTipGlow = s("circle", {
      class: "clk-energy-anim clk-ember-tip",
      cx: f2(tx), cy: f2(ty), r: f2(width * 1.02),
      filter: `url(#${filters.fSoft})`,
      visibility: vis,
      "aria-hidden": "true",
    });
    emberTipDot = s("circle", {
      class: "clk-energy-anim clk-ember-tip",
      cx: f2(tx), cy: f2(ty), r: f2(Math.max(2, width * 0.38)),
      visibility: vis,
      "aria-hidden": "true",
    });
    emberOver = s("g", { class: "clk-energy-env" }, emberCore, emberTipGlow, emberTipDot);
  }

  const main = s("path", {
    class: `clk-arc ${cls}`,
    d: fullD,
    pathLength: "100",
    fill: "none",
    "stroke-dasharray": "100 102",
    visibility: vis,
    style: { stroke: tint, strokeDashoffset: off },
    "stroke-width": f2(width),
  });

  // Runway reset diamond + amber shortfall gap when quota left < cycle time left.
  let shortfall = null, diamond = null;
  let shortD = "", shortVis = "hidden", diaVis = "hidden", diaCol = "var(--brand)", diaKey = "";
  if (withRunway) {
    const tFrac = cycleLeftFrac(w, t0);
    if (tFrac != null) {
      const tDeg = tFrac * SWEEP;
      const behind = left != null && left < tFrac - 0.015;
      if (behind) {
        shortD = arc(r, Math.max(0.5, left * SWEEP), tDeg);
        shortVis = "visible";
      }
      diaVis = "visible";
      diaCol = behind ? "var(--warn)" : "var(--brand)";
      const dm = diamondTransform(r, tDeg);
      diaKey = `${dm.x}:${dm.y}:${diaCol}`;
      shortfall = s("path", {
        class: "clk-shortfall",
        d: shortD,
        fill: "none",
        visibility: shortVis,
        "stroke-width": f2(width),
        "stroke-dasharray": "2.6 2.2",
        "aria-hidden": "true",
      });
      diamond = s("rect", {
        class: "clk-reset-mark",
        x: dm.x, y: dm.y, width: 6.8, height: 6.8, rx: 1,
        transform: dm.rot,
        visibility: diaVis,
        style: { fill: diaCol },
        "aria-hidden": "true",
      });
    } else {
      shortfall = s("path", { class: "clk-shortfall", d: "", fill: "none", visibility: "hidden", "stroke-width": f2(width), "stroke-dasharray": "2.6 2.2", "aria-hidden": "true" });
      diamond = s("rect", { class: "clk-reset-mark", x: 0, y: 0, width: 6.8, height: 6.8, rx: 1, visibility: "hidden", style: { fill: "var(--brand)" }, "aria-hidden": "true" });
    }
  }

  const nodes = [track, emberUnder, main, emberOver, shortfall, diamond].filter(Boolean);
  return {
    nodes,
    tint,
    ref: {
      r, healthyColor, main, off, tint, vis, activeD,
      emberHalo, emberCore, emberTipGlow, emberTipDot,
      shortfall, diamond, shortD, shortVis, diaVis, diaKey,
    },
  };
}

function patchRingBand(ref, a, w, t0) {
  const left = leftOf(w);
  const tint = winTint(a, w, ref.healthyColor);
  const off = arcOffset(left);
  const vis = left > 0 ? "visible" : "hidden";
  if (off !== ref.off) {
    ref.main.style.strokeDashoffset = off;
    ref.off = off;
  }
  if (tint !== ref.tint) {
    ref.main.style.stroke = tint;
    ref.tint = tint;
  }
  if (vis !== ref.vis) {
    ref.main.setAttribute("visibility", vis);
    ref.emberHalo?.setAttribute("visibility", vis);
    ref.emberCore?.setAttribute("visibility", vis);
    ref.emberTipGlow?.setAttribute("visibility", vis);
    ref.emberTipDot?.setAttribute("visibility", vis);
    ref.vis = vis;
  }
  if (ref.emberHalo) {
    const qDeg = Math.max(0.8, (left || 0) * SWEEP);
    const activeD = left > 0 ? arc(ref.r, 0, qDeg) : "";
    if (activeD !== ref.activeD) {
      ref.emberHalo.setAttribute("d", activeD);
      ref.emberCore.setAttribute("d", activeD);
      if (left > 0) {
        const [tx, ty] = pt(ref.r, qDeg);
        const fx = f2(tx), fy = f2(ty);
        ref.emberTipGlow.setAttribute("cx", fx);
        ref.emberTipGlow.setAttribute("cy", fy);
        ref.emberTipDot.setAttribute("cx", fx);
        ref.emberTipDot.setAttribute("cy", fy);
      }
      ref.activeD = activeD;
    }
  }
  if (ref.diamond) {
    const tFrac = cycleLeftFrac(w, t0);
    if (tFrac != null) {
      const tDeg = tFrac * SWEEP;
      const behind = left != null && left < tFrac - 0.015;
      const shortD = behind ? arc(ref.r, Math.max(0.5, left * SWEEP), tDeg) : "";
      const shortVis = behind ? "visible" : "hidden";
      if (shortD !== ref.shortD) {
        ref.shortfall.setAttribute("d", shortD);
        ref.shortD = shortD;
      }
      if (shortVis !== ref.shortVis) {
        ref.shortfall.setAttribute("visibility", shortVis);
        ref.shortVis = shortVis;
      }
      const diaCol = behind ? "var(--warn)" : "var(--brand)";
      const dm = diamondTransform(ref.r, tDeg);
      const diaKey = `${dm.x}:${dm.y}:${diaCol}`;
      if (diaKey !== ref.diaKey) {
        ref.diamond.setAttribute("x", dm.x);
        ref.diamond.setAttribute("y", dm.y);
        ref.diamond.setAttribute("transform", dm.rot);
        ref.diamond.style.fill = diaCol;
        ref.diaKey = diaKey;
      }
      if (ref.diaVis !== "visible") {
        ref.diamond.setAttribute("visibility", "visible");
        ref.diaVis = "visible";
      }
    } else {
      if (ref.shortVis !== "hidden") {
        ref.shortfall.setAttribute("visibility", "hidden");
        ref.shortVis = "hidden";
      }
      if (ref.diaVis !== "hidden") {
        ref.diamond.setAttribute("visibility", "hidden");
        ref.diaVis = "hidden";
      }
    }
  }
  return tint;
}

function rings(items, t0, filters, st) {
  const kids = [];
  const pitch = Math.min(18, (RINGS_OUT - RINGS_IN) / Math.max(items.length, 1));
  const mainW = Math.min(6.4, Math.max(4.8, pitch * 0.4));
  const subW = Math.min(2.6, Math.max(2.1, pitch * 0.18));
  const gap = Math.min(1.8, Math.max(1.4, pitch * 0.11));
  const pairH = mainW + gap + subW;
  const size = Math.min(9.6, pitch * 0.72);
  items.forEach(({ a, primary, sub }, i) => {
    const rMid = RINGS_OUT - pitch * (i + 0.5);
    const rMain = sub ? rMid + pairH / 2 - mainW / 2 : rMid;
    const rSub = rMid - pairH / 2 + subW / 2;

    const mainBand = ringBand(rMain, mainW, a, primary, t0, "var(--ok)", "clk-arc-main", { withEmber: true, withRunway: true, filters });
    const subBand = sub ? ringBand(rSub, subW, a, sub, t0, "var(--accent)", "clk-arc-sub") : null;
    const lbl = ringLabel(a, rMid, size);

    const parts = [
      s("path", { class: "clk-hit", d: arc(rMid, 0, SWEEP), fill: "none", stroke: "transparent", "stroke-width": f2(Math.max(pitch, 13)) }),
      ...mainBand.nodes,
      ...(subBand ? subBand.nodes : []),
      lbl,
    ];

    const ringG = s("g", {
      class: "clk-ring is-settled",
      "data-account": a.alias,
      role: "button",
      tabindex: "0",
      "aria-label": `${a.alias}: view requests`,
      style: { "--ring-tint": mainBand.tint },
    }, parts);

    const onMove = e => { if (e.pointerType === "mouse") setHover(st, a.alias, e.clientX, e.clientY, false); };
    const onLeave = e => {
      if (e.pointerType !== "mouse") return;
      clearHover(st);
      hideTooltip(st.el);
    };
    ringG.addEventListener("pointerenter", onMove);
    ringG.addEventListener("pointermove", onMove);
    ringG.addEventListener("pointerleave", onLeave);
    ringG.addEventListener("pointercancel", onLeave);
    ringG.addEventListener("pointerdown", e => {
      if (e.pointerType === "mouse") return;
      e.stopPropagation();
      if (st.touchAlias === a.alias) {
        st.suppressClick = null;
        return;
      }
      st.suppressClick = a.alias;
      setHover(st, a.alias, e.clientX, e.clientY, true);
    });
    ringG.addEventListener("focus", () => {
      try { if (!ringG.matches(":focus-visible")) return; } catch {}
      const r = ringG.getBoundingClientRect();
      if (r.width > 0) setHover(st, a.alias, r.left + r.width * 0.75, r.top + r.height * 0.35, false);
    });
    ringG.addEventListener("blur", () => {
      if (!st.touchAlias) {
        clearHover(st);
        hideTooltip(st.el);
      }
    });
    ringG.addEventListener("click", () => {
      if (st.suppressClick === a.alias) {
        st.suppressClick = null;
        return;
      }
      clearHover(st);
      openAccountRequests(st.el, a.alias);
    });
    ringG.addEventListener("keydown", e => {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        openAccountRequests(st.el, a.alias);
      }
    });

    st.ringByAlias.set(a.alias, ringG);
    st.ringRefs.set(a.alias, {
      ringG,
      ringTint: mainBand.tint,
      mainBand: mainBand.ref,
      subBand: subBand ? subBand.ref : null,
      labelEl: lbl,
      labelFill: a.state === "cooling" ? "var(--warn)" : "var(--ring-label)",
    });
    kids.push(ringG);
  });
  return kids;
}

const resetKeyOf = w => `${timeFormatSig()}|${w.reset ? `reset:${w.resets_at || ""}` : `at:${w.resets_at || ""}`}`;

function patchWinLine(ref, w, t0) {
  const level = windowLevel(w);
  ref.pctEl.classList.toggle("bad", level === "out");
  ref.pctEl.classList.toggle("warn", level === "low");
  const left = leftOf(w);
  morphNumber(ref.pctEl, pct(left), Math.round((left ?? 0) * 100), { duration: 240 });
  const soon = !w.reset && w.resets_at && ms(w.resets_at) - t0 <= 12 * HOUR;
  ref.rstEl.classList.toggle("soon", !!soon);
  const rk = resetKeyOf(w);
  if (ref.rstKey !== rk) {
    ref.rstKey = rk;
    fill(ref.rstEl, resetsIn(w) || "");
  }
}

function makeWinLine(w, t0, sub = false) {
  const pctEl = h("span.clk-pct");
  const rstEl = h("span.clk-rst");
  const el = h("div.clk-win", { class: sub ? "clk-sub" : null },
    sub ? h("span.clk-tag", shortWinTag(w.name)) : null,
    pctEl,
    rstEl);
  const ref = { el, pctEl, rstEl, rstKey: null };
  patchWinLine(ref, w, t0);
  return ref;
}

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
      const subEl = a.state === "healthy" ? null : h("div.sub", stateSpan(a));
      const stateKey = a.state === "healthy" ? "healthy" : `${a.state}:${a.cooling_until || ""}`;
      const name = h("td.clk-acct",
        h("div.clk-acct-row",
          glyph(element(a.kind)),
          h("span.clk-alias", a.alias),
          h("i.clk-live-dot", { "aria-hidden": "true" })),
        subEl);

      const rowAttrs = {
        class: stale ? "stale click" : "click",
        "data-account": a.alias,
        role: "button",
        tabindex: "0",
        "aria-label": `${a.alias}: view requests`,
        onpointerenter: e => { if (e.pointerType === "mouse") setHover(st, a.alias, e.clientX, e.clientY, false); },
        onpointermove: e => { if (e.pointerType === "mouse") setHover(st, a.alias, e.clientX, e.clientY, false); },
        onpointerleave: e => { if (e.pointerType === "mouse") { clearHover(st); hideTooltip(st.el); } },
        onpointercancel: e => { if (e.pointerType === "mouse") { clearHover(st); hideTooltip(st.el); } },
        onfocus: e => {
          try { if (!e.currentTarget.matches(":focus-visible")) return; } catch {}
          const r = e.currentTarget.getBoundingClientRect();
          if (r.width > 0) setHover(st, a.alias, r.left + r.width * 0.5, r.top, false);
        },
        onblur: () => { if (!st.touchAlias) { clearHover(st); hideTooltip(st.el); } },
        onclick: () => { clearHover(st); openAccountRequests(st.el, a.alias); },
        onkeydown: e => {
          if (e.key === "Enter" || e.key === " ") {
            e.preventDefault();
            clearHover(st);
            openAccountRequests(st.el, a.alias);
          }
        },
      };

      let tr;
      let shortRef = null;
      let longRef = null;
      let extraRefs = [];
      if (!ws.length) {
        tr = h("tr", rowAttrs, name, h("td.dim.n.clk-q", { colspan: 2 }, "no quota reading"));
      } else {
        const { shortWin, longWin, extraWins } = splitWindows(ws, t0);
        shortRef = shortWin ? makeWinLine(shortWin, t0, false) : null;
        longRef = longWin ? makeWinLine(longWin, t0, false) : null;
        extraRefs = extraWins.map(w => makeWinLine(w, t0, true));
        const cell5h = h("td.n.clk-q.clk-5h",
          shortRef ? shortRef.el : h("div.clk-win.clk-none", h("span.dim", "—")));
        const cell7d = h("td.n.clk-q.clk-7d",
          longRef ? longRef.el : (!extraRefs.length ? h("div.clk-win.clk-none", h("span.dim", "—")) : null),
          extraRefs.map(r => r.el));
        tr = h("tr", rowAttrs, name, cell5h, cell7d);
      }
      st.rowByAlias.set(a.alias, tr);
      st.rowRefs.set(a.alias, { tr, nameTd: name, subEl, stateKey, shortRef, longRef, extraRefs });
      return tr;
    })));
}

function patchTableRow(ref, item, t0) {
  const { a, ws } = item;
  const obsAt = a.quota?.observed_at || a.quota?.polled_at;
  ref.tr.classList.toggle("stale", !!(obsAt && t0 - ms(obsAt) > STALE));
  const stateKey = a.state === "healthy" ? "healthy" : `${a.state}:${a.cooling_until || ""}`;
  if (stateKey !== ref.stateKey) {
    ref.stateKey = stateKey;
    ref.subEl?.remove();
    ref.subEl = a.state === "healthy" ? null : h("div.sub", stateSpan(a));
    if (ref.subEl) ref.nameTd.append(ref.subEl);
  }
  if (!ws.length) return;
  const { shortWin, longWin, extraWins } = splitWindows(ws, t0);
  if (ref.shortRef && shortWin) patchWinLine(ref.shortRef, shortWin, t0);
  if (ref.longRef && longWin) patchWinLine(ref.longRef, longWin, t0);
  extraWins.forEach((w, idx) => {
    if (ref.extraRefs[idx]) patchWinLine(ref.extraRefs[idx], w, t0);
  });
}

function settleHub(st) {
  if (st.hubTimer) {
    clearTimeout(st.hubTimer);
    st.hubTimer = 0;
  }
  if (!st.hubNumG) return;
  st.hubNumG.classList.remove("is-anim");
  for (const out of st.hubNumG.querySelectorAll(".clk-hub-out")) out.remove();
  if (st.hubCur) {
    st.hubCur.style.transform = "";
    st.hubCur.style.opacity = "";
  }
}

function updateHubNum(st, healthy, total) {
  const text = `${healthy}/${total}`;
  const aria = `Pool clock: ${healthy} of ${total} accounts ready`;
  if (st.svg.getAttribute("aria-label") !== aria) st.svg.setAttribute("aria-label", aria);
  if (text === st.hubText) return;
  settleHub(st);
  if (reducedMotion() || document.hidden || !st.hubCur || st.hubHealthy == null) {
    st.hubCur.textContent = text;
    st.hubText = text;
    st.hubHealthy = healthy;
    return;
  }
  const dir = healthy > st.hubHealthy ? 1 : healthy < st.hubHealthy ? -1 : 1;
  const out = st.hubCur;
  out.setAttribute("class", "clk-hub-out");
  out.style.transform = "translateY(0px)";
  out.style.opacity = "1";
  const cur = s("text", { class: "clk-hub-cur", x: C, y: C - 1.5, "text-anchor": "middle" }, text);
  cur.style.transform = `translateY(${dir * 15}px)`;
  cur.style.opacity = "0";
  st.hubNumG.append(cur);
  void st.svg.getBoundingClientRect();
  st.hubNumG.classList.add("is-anim");
  out.style.transform = `translateY(${-dir * 15}px)`;
  out.style.opacity = "0";
  cur.style.transform = "translateY(0px)";
  cur.style.opacity = "1";
  st.hubCur = cur;
  st.hubText = text;
  st.hubHealthy = healthy;
  st.hubTimer = setTimeout(() => settleHub(st), 340);
}

function itemRowSig(it, t0) {
  if (!it.ws.length) return `${it.a.alias}:${it.a.kind}:empty`;
  const { shortWin, longWin, extraWins } = splitWindows(it.ws, t0);
  return `${it.a.alias}:${it.a.kind}:${shortWin ? 1 : 0}:${longWin ? 1 : 0}:${extraWins.map(w => w.name).join(",")}`;
}

function legend(items, dialed, rest, t0) {
  const subNames = [...new Set(dialed.filter(it => it.sub).map(it => it.sub.name))];
  const hasReset = dialed.some(it => cycleLeftFrac(it.primary, t0) != null);
  const hasShortfall = dialed.some(it => {
    const f = cycleLeftFrac(it.primary, t0);
    const l = leftOf(it.primary);
    return f != null && l != null && l < f - 0.015;
  });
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
    dialed.length ? h("span", h("i", { style: { background: "var(--ok)" } }), subNames.length ? "% left (main)" : "% left") : null,
    subNames.length ? h("span", h("i", { style: { background: "var(--accent)", height: "4px", verticalAlign: "2px" } }), subNames.length === 1 ? `${subNames[0]} window` : "short window") : null,
    hasReset ? h("span", h("i.clk-leg-dia"), "reset time (bar past mark = on pace)") : null,
    hasShortfall ? h("span", h("i.clk-leg-short"), "shortfall") : null,
    hasWarn ? h("span", h("i", { style: { background: "var(--warn)" } }), "under 30% or cooling") : null,
    hasBad ? h("span", h("i", { style: { background: "var(--bad)" } }), "under 10% / depleted") : null,
    ageEl,
    rest.length ? h("span", `the dial shows the ${dialed.length} with the least left${floor > 0 ? `; the rest have ${pct(floor)} or more` : ""}`) : null);
}

function clearSettleTimers(st) {
  if (!st?.settleTimers) return;
  for (const t of st.settleTimers.values()) clearTimeout(t);
  st.settleTimers.clear();
}

// Smoothly toggles active/idle state without snapping running keyframes.
// On idle, the outer opacity envelope cools down over ~960ms while the inner
// breathing glow keeps running, then pauses once invisible for 0% idle GPU.
function setEnvelopeState(st, node, key, active, classes) {
  if (!node) return;
  const prevTimer = st.settleTimers.get(key);
  if (prevTimer) {
    clearTimeout(prevTimer);
    st.settleTimers.delete(key);
  }
  for (const [cls, on] of classes) node.classList.toggle(cls, !!on);
  if (active) {
    node.classList.remove("is-settled");
  } else if (!node.classList.contains("is-settled")) {
    if (reducedMotion() || document.hidden) {
      node.classList.add("is-settled");
    } else {
      const t = setTimeout(() => {
        node.classList.add("is-settled");
        st.settleTimers.delete(key);
      }, SETTLE_MS);
      st.settleTimers.set(key, t);
    }
  }
}

// Updates live waiting/streaming classes in place without rebuilding the SVG.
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
    const active = streaming || waiting;
    if (rec) {
      totalLive += (rec.waiting || 0) + (rec.streaming || 0);
      if (streaming) anyStreaming = true;
    }
    const ring = st.ringByAlias.get(alias);
    if (ring) {
      setEnvelopeState(st, ring, `ring:${alias}`, active, [
        ["live-active", active],
        ["live-stream", streaming],
        ["live-wait", waiting],
      ]);
    }
    const row = st.rowByAlias.get(alias);
    if (row) {
      row.classList.toggle("live-stream", streaming);
      row.classList.toggle("live-wait", waiting);
    }
  }

  if (st.hubGroup) {
    const hubActive = totalLive > 0;
    setEnvelopeState(st, st.hubGroup, "hub", hubActive, [
      ["is-live", hubActive],
      ["is-streaming", anyStreaming],
      ["is-waiting", hubActive && !anyStreaming],
    ]);
  }

  if (st.hoveredAlias && (st.touchAlias === st.hoveredAlias || (!st.touchAlias && st.el.matches(":hover")))) {
    const item = st.itemByAlias.get(st.hoveredAlias);
    if (item) {
      const isTouch = st.touchAlias === st.hoveredAlias;
      showTooltip(st.lastX, st.lastY, accountTooltip(item, map.get(st.hoveredAlias), st.t0, isTouch), {
        owner: st.el,
        isTouch,
        onDismiss: () => clearHover(st),
      });
    }
  }
}

export function drawClock(el, { accounts, active }) {
  const prev = clockStates.get(el);
  const t0 = now();
  const byTight = ranked(accounts, t0);
  const able = byTight.filter(onDial);
  const dialed = able.slice(0, MAX_RINGS).sort(cmpProvider);
  const rest = able.slice(MAX_RINGS);
  const items = [...byTight].sort(cmpProvider);
  const healthy = accounts.filter(a => a.state === "healthy").length;
  const showWeekChapter = dialed.some(it => isSevenDayWindow(it.primary, t0));

  const dialedSig = `${showWeekChapter ? 1 : 0}|` + dialed.map(it => `${it.a.alias}:${it.sub ? 1 : 0}`).join("|");
  const tableSig = items.map(it => itemRowSig(it, t0)).join("|");

  if (prev && prev.svg?.isConnected && prev.dialedSig === dialedSig && prev.tableSig === tableSig) {
    prev.t0 = t0;
    prev.itemByAlias = new Map(items.map(it => [it.a.alias, it]));
    prev.activeMap = active instanceof Map ? active : new Map();

    for (const it of dialed) {
      const ref = prev.ringRefs.get(it.a.alias);
      if (!ref) continue;
      const nextTint = patchRingBand(ref.mainBand, it.a, it.primary, t0);
      if (nextTint !== ref.ringTint) {
        ref.ringG.style.setProperty("--ring-tint", nextTint);
        ref.ringTint = nextTint;
      }
      if (ref.subBand && it.sub) patchRingBand(ref.subBand, it.a, it.sub, t0);
      const fillCol = it.a.state === "cooling" ? "var(--warn)" : "var(--ring-label)";
      if (fillCol !== ref.labelFill) {
        ref.labelEl.style.fill = fillCol;
        ref.labelFill = fillCol;
      }
    }

    updateHubNum(prev, healthy, accounts.length);

    for (const it of items) {
      const rowRef = prev.rowRefs.get(it.a.alias);
      if (rowRef) patchTableRow(rowRef, it, t0);
    }

    const nextLegend = legend(items, dialed, rest, t0);
    prev.legendEl.replaceWith(nextLegend);
    prev.legendEl = nextLegend;

    setPoolLive(el, prev.activeMap);
    return;
  }

  if (prev?.hubTimer) clearTimeout(prev.hubTimer);
  clearSettleTimers(prev);

  const focusedEl = el.contains(document.activeElement)
    ? document.activeElement?.closest?.("[data-account]")
    : null;
  const focusedAlias = focusedEl?.dataset?.account || null;
  const focusKind = focusedEl ? (focusedEl.tagName.toLowerCase() === "tr" ? "row" : "ring") : null;
  const keepTouch = !!(prev?.touchAlias && prev.hoveredAlias === prev.touchAlias);
  const keepHover = prev?.hoveredAlias && (keepTouch || (!prev.touchAlias && (el.matches(":hover") || focusedAlias === prev.hoveredAlias)))
    ? { alias: prev.hoveredAlias, x: prev.lastX, y: prev.lastY, isTouch: keepTouch }
    : null;

  const st = {
    el,
    t0,
    dialedSig,
    tableSig,
    svg: null,
    ringByAlias: new Map(),
    ringRefs: new Map(),
    rowByAlias: new Map(),
    rowRefs: new Map(),
    settleTimers: new Map(),
    itemByAlias: new Map(items.map(it => [it.a.alias, it])),
    activeMap: active instanceof Map ? active : new Map(),
    hubGroup: null,
    hubNumG: null,
    hubCur: null,
    hubText: `${healthy}/${accounts.length}`,
    hubHealthy: healthy,
    hubTimer: 0,
    legendEl: null,
    hoveredAlias: null,
    touchAlias: null,
    suppressClick: null,
    lastX: 0,
    lastY: 0,
  };

  const id = ++svgSeq;
  const clipId = `clk-hub-clip-${id}`;
  const filters = { fSoft: `clk-glow-soft-${id}`, fWide: `clk-glow-wide-${id}` };
  const defs = s("defs", null,
    s("clipPath", { id: clipId }, s("rect", { x: C - 30, y: C - 16, width: 60, height: 19 })),
    s("filter", { id: filters.fSoft, filterUnits: "userSpaceOnUse", x: -12, y: -12, width: 364, height: 364 },
      s("feGaussianBlur", { stdDeviation: 3.2 })),
    s("filter", { id: filters.fWide, filterUnits: "userSpaceOnUse", x: -12, y: -12, width: 364, height: 364 },
      s("feGaussianBlur", { stdDeviation: 5.2 }))
  );

  const hubCur = s("text", { class: "clk-hub-cur", x: C, y: C - 1.5, "text-anchor": "middle" }, st.hubText);
  const hubNumG = s("g", { class: "clk-hub-num", "clip-path": `url(#${clipId})` }, hubCur);
  const hubGroup = s("g", { class: "clk-hub is-settled" },
    s("g", { class: "clk-hub-env" },
      s("circle", { class: "clk-hub-glow", cx: C, cy: C, r: 26.5, fill: "none", filter: `url(#${filters.fSoft})` })),
    s("circle", { class: "clk-hub-bg", cx: C, cy: C, r: 24 }),
    hubNumG,
    label(C, C + 10.5, "ready", { "font-size": 8.5 }));
  st.hubGroup = hubGroup;
  st.hubNumG = hubNumG;
  st.hubCur = hubCur;

  const svg = s("svg", { viewBox: "-6 -6 352 352", role: "img", "aria-label": `Pool clock: ${healthy} of ${accounts.length} accounts ready` },
    defs,
    dial(showWeekChapter),
    rings(dialed, t0, filters, st),
    s("line", { x1: C, y1: C - 24, x2: C, y2: 18, style: { stroke: "var(--accent)" }, "stroke-width": 1.5 }),
    label(C, 11.5, showWeekChapter ? "0% · now" : "0%", { "font-size": 9, style: { fill: "var(--accent)" } }),
    hubGroup);
  svg.addEventListener("pointerdown", e => {
    if (e.pointerType === "mouse") return;
    if (e.target.closest?.(".clk-ring")) return;
    if (st.touchAlias) {
      clearHover(st);
      hideTooltip(st.el);
    }
  });
  st.svg = svg;

  const legendEl = legend(items, dialed, rest, t0);
  st.legendEl = legendEl;

  // The table scrolls on its own; a redraw keeps its place.
  const top = el.querySelector(".tbl")?.scrollTop || 0;
  fill(el, svg, h("div.key", h("div.tbl", table(items, t0, st)), legendEl));
  el.querySelector(".tbl").scrollTop = top;
  clockStates.set(el, st);
  setPoolLive(el, st.activeMap);

  if (focusedAlias) {
    const target = focusKind === "row" ? st.rowByAlias.get(focusedAlias) : st.ringByAlias.get(focusedAlias);
    target?.focus?.({ preventScroll: true });
  }
  if (keepHover && st.itemByAlias.has(keepHover.alias)) {
    setHover(st, keepHover.alias, keepHover.x, keepHover.y, keepHover.isTouch);
  } else {
    hideTooltip(el);
  }
}
