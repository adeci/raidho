import { h, s, fill } from "./dom.js";
import { morphNumber, morphReset } from "./morph.js";

const f2 = n => (Math.abs(n) < 1e-6 ? "0" : n.toFixed(2));
const MAX_UNION_KNOTS = 140;
const BX_C = 3 * 0.22;
const BX_B = 3 * (0.36 - 0.22) - BX_C;
const BX_A = 1 - BX_C - BX_B;
const BY_C = 3;
const BY_B = -3;
const BY_A = 1;

const reducedMQ = typeof window !== "undefined" && typeof window.matchMedia === "function"
  ? window.matchMedia("(prefers-reduced-motion: reduce)")
  : null;

// Cubic-bezier(0.22, 1, 0.36, 1) solver.
function easeOut(t) {
  if (t <= 0) return 0;
  if (t >= 1) return 1;
  let u = t;
  for (let i = 0; i < 6; i++) {
    const x = ((BX_A * u + BX_B) * u + BX_C) * u - t;
    if (Math.abs(x) < 1e-7) break;
    const dx = (3 * BX_A * u + 2 * BX_B) * u + BX_C;
    if (Math.abs(dx) < 1e-6) break;
    u = Math.max(0, Math.min(1, u - x / dx));
  }
  return ((BY_A * u + BY_B) * u + BY_C) * u;
}

// Fritsch-Carlson monotone cubic Hermite slopes.
function monotoneTangents(xs, ys) {
  const n = xs.length;
  const m = new Array(n).fill(0);
  if (n < 2) return m;

  const dx = new Array(n - 1);
  const d = new Array(n - 1);
  for (let i = 0; i < n - 1; i++) {
    dx[i] = xs[i + 1] - xs[i];
    d[i] = dx[i] !== 0 ? (ys[i + 1] - ys[i]) / dx[i] : 0;
  }

  m[0] = d[0];
  m[n - 1] = d[n - 2];

  for (let i = 1; i < n - 1; i++) {
    if (d[i - 1] === 0 || d[i] === 0 || d[i - 1] * d[i] <= 0) {
      m[i] = 0;
    } else {
      const w1 = 2 * dx[i] + dx[i - 1];
      const w2 = dx[i] + 2 * dx[i - 1];
      m[i] = (w1 + w2) / (w1 / d[i - 1] + w2 / d[i]);
    }
  }

  for (let i = 0; i < n - 1; i++) {
    if (d[i] === 0) {
      m[i] = 0;
      m[i + 1] = 0;
      continue;
    }
    let a = m[i] / d[i];
    let b = m[i + 1] / d[i];
    if (a < 0) { m[i] = 0; a = 0; }
    if (b < 0) { m[i + 1] = 0; b = 0; }
    const r2 = a * a + b * b;
    if (r2 > 9) {
      const tau = 3 / Math.sqrt(r2);
      m[i] = tau * a * d[i];
      m[i + 1] = tau * b * d[i];
    }
  }

  return m;
}

function evalHermiteWithDeriv(xs, ys, tangents, x) {
  const n = xs.length;
  if (n === 0) return { val: 0, slope: 0 };
  if (n === 1) return { val: Math.max(0, ys[0]), slope: 0 };
  if (x <= xs[0]) return { val: Math.max(0, ys[0]), slope: x < xs[0] - 1e-12 ? 0 : tangents[0] };
  if (x >= xs[n - 1]) return { val: Math.max(0, ys[n - 1]), slope: x > xs[n - 1] + 1e-12 ? 0 : tangents[n - 1] };
  let lo = 0;
  let hi = n - 1;
  while (hi - lo > 1) {
    const mid = (lo + hi) >> 1;
    if (xs[mid] <= x) lo = mid;
    else hi = mid;
  }
  const h = xs[hi] - xs[lo];
  if (h <= 0) return { val: Math.max(0, ys[lo]), slope: 0 };
  const u = (x - xs[lo]) / h;
  const u2 = u * u;
  const u3 = u2 * u;
  const y0 = ys[lo], y1 = ys[hi];
  const m0 = tangents[lo], m1 = tangents[hi];
  const raw = (2 * u3 - 3 * u2 + 1) * y0
    + (u3 - 2 * u2 + u) * h * m0
    + (-2 * u3 + 3 * u2) * y1
    + (u3 - u2) * h * m1;
  const slope = ((6 * u2 - 6 * u) * (y0 - y1)) / h
    + (3 * u2 - 4 * u + 1) * m0
    + (3 * u2 - 2 * u) * m1;
  return { val: Math.max(0, raw), slope: y0 === 0 && y1 === 0 ? 0 : slope };
}

function unionPGrid(pA, pB, maxKnots = MAX_UNION_KNOTS) {
  const merged = [];
  let i = 0;
  let j = 0;
  const push = (p, keep) => {
    if (merged.length && Math.abs(p - merged[merged.length - 1].p) < 1e-9) {
      if (keep) merged[merged.length - 1].keep = true;
      return;
    }
    merged.push({ p, keep });
  };
  while (i < pA.length || j < pB.length) {
    if (j >= pB.length || (i < pA.length && pA[i] < pB[j])) push(pA[i++], false);
    else push(pB[j++], true);
  }
  if (merged.length) {
    merged[0].p = 0;
    merged[0].keep = true;
    merged[merged.length - 1].p = 1;
    merged[merged.length - 1].keep = true;
  }
  while (merged.length > maxKnots) {
    let bestIdx = -1;
    let bestGap = Infinity;
    for (let k = 1; k < merged.length - 1; k++) {
      if (merged[k].keep) continue;
      const gap = merged[k + 1].p - merged[k - 1].p;
      if (gap < bestGap) { bestGap = gap; bestIdx = k; }
    }
    if (bestIdx < 0) break;
    merged.splice(bestIdx, 1);
  }
  return merged.map(it => it.p);
}

function sampleCurveOnP(xs, ys, tangents, x0, span, pGrid) {
  const m = pGrid.length;
  const vals = new Array(m);
  const derivs = new Array(m);
  for (let j = 0; j < m; j++) {
    const { val, slope } = evalHermiteWithDeriv(xs, ys, tangents, x0 + span * pGrid[j]);
    vals[j] = val;
    derivs[j] = slope * span;
  }
  return { vals, derivs };
}

function monotoneSegments(xs, ys, tangents) {
  const segs = [];
  for (let i = 0; i < xs.length - 1; i++) {
    const x0 = xs[i], x1 = xs[i + 1];
    const y0 = ys[i], y1 = ys[i + 1];
    const dx = x1 - x0;
    const flat = Math.abs(y1 - y0) < 1e-9 && Math.abs(tangents[i]) < 1e-9 && Math.abs(tangents[i + 1]) < 1e-9;
    segs.push({
      x0, y0, x1, y1, flat,
      cx1: x0 + dx / 3,
      cy1: y0 + (tangents[i] * dx) / 3,
      cx2: x1 - dx / 3,
      cy2: y1 - (tangents[i + 1] * dx) / 3,
    });
  }
  return segs;
}

function segForward(seg) {
  if (seg.flat) return `L${f2(seg.x1)} ${f2(seg.y1)}`;
  return `C${f2(seg.cx1)} ${f2(seg.cy1)},${f2(seg.cx2)} ${f2(seg.cy2)},${f2(seg.x1)} ${f2(seg.y1)}`;
}

function segBackward(seg) {
  if (seg.flat) return `L${f2(seg.x0)} ${f2(seg.y0)}`;
  return `C${f2(seg.cx2)} ${f2(seg.cy2)},${f2(seg.cx1)} ${f2(seg.cy1)},${f2(seg.x0)} ${f2(seg.y0)}`;
}

// Reflective binomial filter; linearity preserves non-crossing stacks.
function smoothSeries(vals, weights = [0.15, 0.70, 0.15]) {
  const n = vals.length;
  const clean = Array.from({ length: n }, (_, i) => Math.max(0, Number(vals[i]) || 0));
  if (n < 3) return clean;
  const [w0, w1, w2] = weights;
  const out = new Array(n);
  out[0] = (w0 + w1) * clean[0] + w2 * clean[1];
  for (let i = 1; i < n - 1; i++) {
    out[i] = w0 * clean[i - 1] + w1 * clean[i] + w2 * clean[i + 1];
  }
  out[n - 1] = w0 * clean[n - 2] + (w1 + w2) * clean[n - 1];
  return out;
}

// Sum per-series values and tangents so stacked layers never cross.
function buildStackedCurves(xs, valueSeries, tangentSeries = null) {
  const n = xs.length;
  const cumY = new Array(n).fill(0);
  const cumM = new Array(n).fill(0);
  const layers = [];
  for (let k = 0; k < valueSeries.length; k++) {
    const vals = valueSeries[k].map(v => Math.max(0, Number(v) || 0));
    const m = tangentSeries ? tangentSeries[k] : monotoneTangents(xs, vals);
    const loY = cumY.slice();
    const loM = cumM.slice();
    for (let i = 0; i < n; i++) {
      cumY[i] += vals[i];
      cumM[i] += m[i];
    }
    layers.push({ vals, loY, loM, hiY: cumY.slice(), hiM: cumM.slice() });
  }
  return layers;
}

function computeTopLayer(layers, n, eps = 0, opacities = null) {
  const topLayer = new Array(Math.max(1, n - 1)).fill(-1);
  if (n === 1) {
    for (let k = layers.length - 1; k >= 0; k--) {
      if (layers[k].vals[0] > eps && (!opacities || opacities[k] >= 0.5)) { topLayer[0] = k; break; }
    }
  } else {
    for (let i = 0; i < n - 1; i++) {
      for (let k = layers.length - 1; k >= 0; k--) {
        if ((layers[k].vals[i] > eps || layers[k].vals[i + 1] > eps) && (!opacities || opacities[k] >= 0.5)) {
          topLayer[i] = k;
          break;
        }
      }
    }
  }
  return topLayer;
}

function activeRuns(vals) {
  const n = vals.length;
  const runs = [];
  let start = -1;
  for (let i = 0; i < n - 1; i++) {
    const on = vals[i] > 0 || vals[i + 1] > 0;
    if (on && start < 0) start = i;
    if (!on && start >= 0) {
      runs.push([start, i]);
      start = -1;
    }
  }
  if (start >= 0) runs.push([start, n - 1]);
  return runs;
}

function strokeRuns(xs, ys, segs, pred) {
  const n = xs.length;
  let d = "";
  let inRun = false;
  for (let i = 0; i < n - 1; i++) {
    if (pred(i)) {
      if (!inRun) {
        d += `M${f2(xs[i])} ${f2(ys[i])}`;
        inRun = true;
      }
      d += segForward(segs[i]);
    } else {
      inRun = false;
    }
  }
  return d;
}

function bandPaths(xs, vals, loY, loM, hiY, hiM, baseline) {
  const n = xs.length;
  if (n === 0) return { area: "", stroke: "" };
  if (n === 1) {
    if (vals[0] <= 0) return { area: "", stroke: "" };
    const x0 = Math.max(0, xs[0] - 4), x1 = xs[0] + 4;
    return {
      area: `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}L${f2(x1)} ${f2(loY ? loY[0] : baseline)}L${f2(x0)} ${f2(loY ? loY[0] : baseline)}Z`,
      stroke: `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}`,
    };
  }
  const hiSegs = monotoneSegments(xs, hiY, hiM);
  const loSegs = loY ? monotoneSegments(xs, loY, loM) : null;
  const runs = activeRuns(vals);
  let area = "";
  let stroke = "";
  for (const [a, b] of runs) {
    let top = `M${f2(xs[a])} ${f2(hiY[a])}`;
    for (let i = a; i < b; i++) top += segForward(hiSegs[i]);
    stroke += top;

    if (loSegs) {
      area += top + `L${f2(xs[b])} ${f2(loY[b])}`;
      for (let i = b - 1; i >= a; i--) area += segBackward(loSegs[i]);
      area += "Z";
    } else {
      area += top + `L${f2(xs[b])} ${f2(baseline)}L${f2(xs[a])} ${f2(baseline)}Z`;
    }
  }
  return { area, stroke };
}

function stackedLayerPaths(xs, layer, layerIdx, topLayer, loY, loM, hiY, hiM) {
  const n = xs.length;
  if (n === 0) return { area: "", innerStroke: "", topStroke: "" };
  if (n === 1) {
    if (layer.vals[0] <= 0) return { area: "", innerStroke: "", topStroke: "" };
    const x0 = Math.max(0, xs[0] - 4), x1 = xs[0] + 4;
    const area = `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}L${f2(x1)} ${f2(loY[0])}L${f2(x0)} ${f2(loY[0])}Z`;
    const line = `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}`;
    const isTop = topLayer[0] === layerIdx;
    return { area, innerStroke: isTop ? "" : line, topStroke: isTop ? line : "" };
  }
  const hiSegs = monotoneSegments(xs, hiY, hiM);
  const loSegs = monotoneSegments(xs, loY, loM);
  const runs = activeRuns(layer.vals);
  let area = "";
  for (const [a, b] of runs) {
    let top = `M${f2(xs[a])} ${f2(hiY[a])}`;
    for (let i = a; i < b; i++) top += segForward(hiSegs[i]);
    area += top + `L${f2(xs[b])} ${f2(loY[b])}`;
    for (let i = b - 1; i >= a; i--) area += segBackward(loSegs[i]);
    area += "Z";
  }
  const innerStroke = strokeRuns(xs, hiY, hiSegs, i => (layer.vals[i] > 0 || layer.vals[i + 1] > 0) && topLayer[i] !== layerIdx);
  const topStroke = strokeRuns(xs, hiY, hiSegs, i => topLayer[i] === layerIdx);
  return { area, innerStroke, topStroke };
}

let tipEl = null;
let tipOwner = null;
let tipOnDismiss = null;
let tipWired = false;
const hoveredCtrls = new Set();

function ownerContains(target) {
  if (!target || !tipOwner) return false;
  const node = tipOwner instanceof Node ? tipOwner : tipOwner.wrap;
  return !!(node && node.contains(target));
}

function ensureTooltip() {
  if (tipEl) return tipEl;
  tipEl = h("div.chart-tip", { role: "tooltip", hidden: true });
  document.body.append(tipEl);
  if (!tipWired) {
    tipWired = true;
    const dismiss = () => {
      for (const ctrl of [...hoveredCtrls]) ctrl.clearHover();
      const cb = tipOnDismiss;
      hideTooltip();
      cb?.();
    };
    window.addEventListener("scroll", dismiss, { passive: true, capture: true });
    window.addEventListener("blur", dismiss);
    window.addEventListener("resize", dismiss, { passive: true });
    document.addEventListener("pointerdown", e => {
      if ((!tipEl || tipEl.hidden) && !hoveredCtrls.size) return;
      if (ownerContains(e.target)) return;
      dismiss();
    }, { passive: true, capture: true });
  }
  return tipEl;
}

export function showTooltip(clientX, clientY, content, { owner = null, onDismiss = null, offsetX = 14, offsetY = 12, preferAbove = false, isTouch = false } = {}) {
  if (typeof document === "undefined") return;
  const el = ensureTooltip();
  tipOwner = owner;
  tipOnDismiss = onDismiss;
  fill(el, content);
  el.hidden = false;
  const pad = 8;
  const vw = Math.min(window.innerWidth, document.documentElement.clientWidth || window.innerWidth);
  const vh = Math.min(window.innerHeight, document.documentElement.clientHeight || window.innerHeight);
  const w = el.offsetWidth;
  const hgt = el.offsetHeight;
  let left;
  let top;
  if (isTouch) {
    left = Math.max(pad, Math.min(vw - w - pad, clientX - w / 2));
    const gap = 24;
    top = clientY - hgt - gap;
    if (top < pad) top = clientY + gap;
    top = Math.max(pad, Math.min(vh - hgt - pad, top));
  } else {
    left = clientX + offsetX;
    if (left + w > vw - pad) left = clientX - offsetX - w;
    left = Math.max(pad, Math.min(vw - w - pad, left));
    top = preferAbove ? clientY - hgt - offsetY : clientY + offsetY;
    if (top + hgt > vh - pad) top = clientY - hgt - offsetY;
    if (top < pad) top = clientY + offsetY;
    top = Math.max(pad, Math.min(vh - hgt - pad, top));
  }
  el.style.transform = `translate3d(${Math.round(left)}px, ${Math.round(top)}px, 0)`;
}

export function hideTooltip(owner = null) {
  if (!tipEl) return;
  if (owner && tipOwner && tipOwner !== owner) return;
  tipEl.hidden = true;
  if (!owner || tipOwner === owner) {
    tipOwner = null;
    tipOnDismiss = null;
  }
}

const activeAnims = new Set();
let visWired = false;

function ensureVisListener() {
  if (visWired || typeof document === "undefined") return;
  visWired = true;
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) return;
    for (const anim of [...activeAnims]) anim.finish();
  });
}

const controllers = new WeakMap();

function ensureController(wrap, svg) {
  let c = controllers.get(wrap);
  if (c) return c;
  wrap.classList.add("spline-wrap");
  const yTop = h("span.spline-ylab", { hidden: true });
  const yMid = h("span.spline-ylab", { hidden: true });
  const yLabels = h("div.spline-ylabels", { "aria-hidden": "true" }, yTop, yMid);
  const crosshair = h("div.spline-crosshair", { hidden: true, "aria-hidden": "true" });
  const dots = h("div.spline-dots", { hidden: true, "aria-hidden": "true" });
  wrap.append(yLabels, crosshair, dots);

  c = {
    wrap, svg, yLabels, yTop, yMid, crosshair, dots,
    state: null, hoverIdx: -1, lastClientX: 0, lastClientY: 0,
    touchPinned: false, isTouch: false,
    dotByKey: null,
    anim: null,
    lastModel: null,
    overlayCache: null,
    stackedCache: null,
    lastUnitKey: null,
  };

  const idxFromClientX = clientX => {
    const st = c.state;
    if (!st || !st.n) return -1;
    const rect = svg.getBoundingClientRect();
    if (rect.width <= 0) return -1;
    const relX = (clientX - rect.left) / rect.width;
    if (relX < 0 || relX > 1) return -1;
    return Math.min(st.n - 1, Math.max(0, Math.floor(relX * st.n)));
  };

  const renderHover = (idx, clientX, clientY, isTouch = c.isTouch) => {
    const st = c.state;
    if (!st || idx < 0 || idx >= st.n) {
      clearHover();
      return;
    }
    c.hoverIdx = idx;
    hoveredCtrls.add(c);
    const xPct = (st.xs[idx] / st.W) * 100;
    c.crosshair.hidden = false;
    c.crosshair.style.left = `${xPct.toFixed(3)}%`;
    c.crosshair.style.top = `${((st.padTop / st.H) * 100).toFixed(3)}%`;
    c.crosshair.style.bottom = `${(((st.H - st.baseline) / st.H) * 100).toFixed(3)}%`;

    const dotNodes = [];
    const dotByKey = new Map();
    const rows = [];
    let total = 0;
    for (const item of st.hoverSeries) {
      const val = item.vals[idx] || 0;
      if (val <= 0) continue;
      total += val;
      const yVal = item.dotYs[idx];
      const yPct = (yVal / st.H) * 100;
      const dot = h("i.spline-dot", {
        class: item.dimmed ? "dim" : item.focused ? "focus" : null,
        style: {
          left: `${xPct.toFixed(3)}%`,
          top: `${yPct.toFixed(3)}%`,
          background: item.color,
        },
      });
      dotNodes.push(dot);
      if (item.key != null) dotByKey.set(item.key, dot);
      rows.push({
        label: item.label,
        color: item.color,
        val,
        dimmed: item.dimmed,
        focused: item.focused,
      });
    }
    c.dotByKey = dotByKey;
    c.dots.hidden = dotNodes.length === 0;
    fill(c.dots, dotNodes);

    rows.sort((a, b) => Number(!!b.focused) - Number(!!a.focused) || b.val - a.val);
    const tipRows = rows.length
      ? rows.map(r => h("div.tip-row", { class: r.dimmed ? "dim" : r.focused ? "focus" : null },
        h("i.tip-dot", { style: { background: r.color } }),
        h("span.tip-name", r.label),
        h("span.tip-val", st.formatValue(r.val))))
      : [h("div.tip-empty", st.emptyHoverText)];
    if (rows.length > 1) {
      tipRows.push(h("div.tip-total", h("span", "total"), h("span.tip-val", st.formatValue(total))));
    }
    const extra = st.formatExtra ? st.formatExtra(idx) : null;
    const tipContent = [
      h("div.tip-head", st.formatBucket(idx)),
      ...tipRows,
      extra ? h("div.tip-extra", extra) : null,
    ];
    showTooltip(clientX, clientY, tipContent, { owner: c, isTouch });
    st.onHover?.(idx);
  };

  const clearHover = () => {
    hoveredCtrls.delete(c);
    c.touchPinned = false;
    c.isTouch = false;
    c.dotByKey = null;
    if (c.hoverIdx !== -1) {
      c.hoverIdx = -1;
      c.state?.onHover?.(-1);
    }
    c.crosshair.hidden = true;
    c.dots.hidden = true;
    hideTooltip(c);
  };

  wrap.addEventListener("pointerdown", e => {
    if (e.pointerType === "mouse") return;
    const idx = idxFromClientX(e.clientX);
    if (idx < 0) return;
    if (c.touchPinned && c.hoverIdx === idx) {
      clearHover();
      return;
    }
    c.touchPinned = true;
    c.isTouch = true;
    c.lastClientX = e.clientX;
    c.lastClientY = e.clientY;
    renderHover(idx, e.clientX, e.clientY, true);
  });
  wrap.addEventListener("pointermove", e => {
    const isTouch = e.pointerType !== "mouse";
    if (isTouch && !c.touchPinned) return;
    const idx = idxFromClientX(e.clientX);
    if (idx < 0) {
      if (!isTouch) clearHover();
      return;
    }
    c.isTouch = isTouch;
    c.lastClientX = e.clientX;
    c.lastClientY = e.clientY;
    renderHover(idx, e.clientX, e.clientY, isTouch);
  });
  wrap.addEventListener("pointerleave", e => {
    if (e.pointerType !== "mouse" && c.touchPinned) return;
    clearHover();
  });
  wrap.addEventListener("pointercancel", clearHover);
  c.idxFromClientX = idxFromClientX;
  c.renderHover = renderHover;
  c.clearHover = clearHover;

  controllers.set(wrap, c);
  return c;
}

function makeGrid(W, yPeak, yHalf, baseline) {
  return s("g", { class: "spline-grid" },
    s("line", { x1: 0, x2: W, y1: f2(yPeak), y2: f2(yPeak), style: { stroke: "var(--grid)" }, "stroke-dasharray": "2 3", "vector-effect": "non-scaling-stroke" }),
    s("line", { x1: 0, x2: W, y1: f2(yHalf), y2: f2(yHalf), style: { stroke: "var(--grid)" }, "stroke-dasharray": "2 3", "vector-effect": "non-scaling-stroke" }),
    s("line", { x1: 0, x2: W, y1: f2(baseline), y2: f2(baseline), style: { stroke: "var(--rule)" }, "vector-effect": "non-scaling-stroke" }));
}

function makeGrad(id, padTop, baseline, color, op0, op1) {
  return s("linearGradient", {
    id,
    gradientUnits: "userSpaceOnUse",
    x1: 0, y1: f2(padTop), x2: 0, y2: f2(baseline),
  },
    s("stop", { offset: "0%", style: { stopColor: color, stopOpacity: op0 } }),
    s("stop", { offset: "100%", style: { stopColor: color, stopOpacity: op1 } }));
}

function sameXs(a, b) {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (Math.abs(a[i] - b[i]) > 1e-6) return false;
  }
  return true;
}

function buildModel(mode, n, W, H, padTop, baseline, plotH, xs, scale, peak, active) {
  const x0 = n > 1 ? xs[0] : n === 1 ? Math.max(0, xs[0] - 4) : 0;
  const x1 = n > 1 ? xs[n - 1] : n === 1 ? Math.min(W, xs[0] + 4) : W;
  const spanX = x1 - x0 || 1;
  const pGrid = n > 1 ? xs.map(x => (x - x0) / spanX) : n === 1 ? [0, 1] : [];
  if (n > 1) {
    pGrid[0] = 0;
    pGrid[n - 1] = 1;
  }
  let series;
  if (mode === "stacked") {
    series = active.map(sr => {
      const normVals = sr.plotVals.map(v => Math.max(0, v / scale));
      return {
        key: sr.key,
        label: sr.label,
        color: sr.color,
        normVals,
        tangents: monotoneTangents(xs, normVals),
        opacity: 1,
        strokeOpacity: 1,
        strokeWidth: 1.6,
      };
    });
  } else {
    series = [];
    for (let i = active.length - 1; i >= 0; i--) {
      const sr = active[i];
      const normVals = sr.plotVals.map(v => Math.max(0, v / scale));
      series.push({
        key: sr.key,
        label: sr.label,
        color: sr.color,
        normVals,
        tangents: monotoneTangents(xs, normVals),
        opacity: sr.focused ? 1 : sr.dimmed ? 0.12 : 0.56,
        strokeOpacity: sr.focused ? 1 : sr.dimmed ? 0.18 : 0.88,
        strokeWidth: sr.focused ? 2.1 : sr.dimmed ? 1.2 : 1.65,
      });
    }
  }
  return { mode, n, W, H, padTop, baseline, plotH, xs, x0, x1, pGrid, scale, peak, series };
}

function computeCanonicalHover(model, active) {
  const { mode, xs, baseline, plotH, series } = model;
  const hoverSeries = [];
  if (mode === "stacked") {
    const layers = buildStackedCurves(xs, series.map(sr => sr.normVals), series.map(sr => sr.tangents));
    const toY = v => baseline - v * plotH;
    layers.forEach((layer, idx) => {
      const sr = active[idx];
      hoverSeries.push({
        key: sr.key,
        label: sr.label,
        color: sr.color,
        vals: sr.vals,
        dotYs: layer.hiY.map(toY),
        dimmed: false,
        focused: false,
      });
    });
    return { hoverSeries, layers };
  }
  const activeByKey = new Map(active.map(sr => [sr.key, sr]));
  const ysByKey = new Map();
  for (const sm of series) {
    const sr = activeByKey.get(sm.key);
    const ys = sm.normVals.map(v => baseline - v * plotH);
    ysByKey.set(sm.key, ys);
    hoverSeries.push({
      key: sr.key,
      label: sr.label,
      color: sr.color,
      vals: sr.vals,
      dotYs: ys,
      dimmed: !!sr.dimmed,
      focused: !!sr.focused,
    });
  }
  return { hoverSeries, ysByKey };
}

function syncCanonicalDots(ctrl) {
  if (!ctrl || ctrl.hoverIdx < 0 || !ctrl.dotByKey?.size || !ctrl.state) return;
  const st = ctrl.state;
  if (ctrl.hoverIdx >= st.n) return;
  for (const item of st.hoverSeries) {
    const dot = ctrl.dotByKey.get(item.key);
    if (dot) dot.style.top = `${((item.dotYs[ctrl.hoverIdx] / st.H) * 100).toFixed(3)}%`;
  }
}

function commitCanonical(svg, ctrl, idPrefix, model, dataSig, yPeak, yHalf, pre) {
  const { mode, n, W, padTop, baseline, plotH, xs, series } = model;
  svg.classList.remove("spline-morphing");
  if (ctrl) {
    ctrl.overlayCache = null;
    ctrl.stackedCache = null;
  }

  const defs = s("defs");
  const grid = makeGrid(W, yPeak, yHalf, baseline);
  const areaGroup = s("g", { class: "spline-areas" });
  const innerStrokeGroup = s("g", { class: "spline-strokes-inner" });
  const strokeGroup = s("g", { class: "spline-strokes" });

  if (mode === "stacked") {
    const layers = pre?.layers || buildStackedCurves(xs, series.map(sr => sr.normVals), series.map(sr => sr.tangents));
    const toY = v => baseline - v * plotH;
    const toM = m => -m * plotH;
    const topLayer = computeTopLayer(layers, n, 0.5 / plotH);
    const dotYsByKey = new Map();

    layers.forEach((layer, idx) => {
      const sr = series[idx];
      const gradId = `${idPrefix}-g-${idx}`;
      defs.append(makeGrad(gradId, padTop, baseline, sr.color, 0.34, 0.08));
      const loY = layer.loY.map(toY);
      const loM = layer.loM.map(toM);
      const hiY = layer.hiY.map(toY);
      const hiM = layer.hiM.map(toM);
      dotYsByKey.set(sr.key, hiY);
      const { area, innerStroke, topStroke } = stackedLayerPaths(xs, layer, idx, topLayer, loY, loM, hiY, hiM);
      if (area) areaGroup.append(s("path", { d: area, fill: `url(#${gradId})` }));
      if (innerStroke) {
        innerStrokeGroup.append(s("path", {
          d: innerStroke,
          fill: "none",
          style: { stroke: sr.color, strokeOpacity: 0.55 },
          "stroke-width": 0.9,
          "stroke-linecap": "round",
          "stroke-linejoin": "round",
          "vector-effect": "non-scaling-stroke",
        }));
      }
      if (topStroke) {
        strokeGroup.append(s("path", {
          d: topStroke,
          fill: "none",
          style: { stroke: sr.color, strokeOpacity: 0.94 },
          "stroke-width": 1.6,
          "stroke-linecap": "round",
          "stroke-linejoin": "round",
          "vector-effect": "non-scaling-stroke",
        }));
      }
    });
    if (ctrl) ctrl.stackedCache = { sig: dataSig, dotYsByKey };
  } else {
    const byKey = new Map();
    series.forEach((sr, idx) => {
      const gradId = `${idPrefix}-g-${idx}`;
      defs.append(makeGrad(gradId, padTop, baseline, sr.color, 0.28, 0.025));
      const ys = pre?.ysByKey?.get(sr.key) || sr.normVals.map(v => baseline - v * plotH);
      const tangents = sr.tangents.map(m => -m * plotH);
      const { area, stroke } = bandPaths(xs, sr.normVals, null, null, ys, tangents, baseline);
      const areaPath = area ? s("path", { d: area, fill: `url(#${gradId})`, style: { opacity: sr.opacity } }) : null;
      const strokePath = stroke ? s("path", {
        d: stroke,
        fill: "none",
        style: { stroke: sr.color, strokeOpacity: sr.strokeOpacity },
        "stroke-width": sr.strokeWidth,
        "stroke-linecap": "round",
        "stroke-linejoin": "round",
        "vector-effect": "non-scaling-stroke",
      }) : null;
      if (areaPath) areaGroup.append(areaPath);
      if (strokePath) strokeGroup.append(strokePath);
      byKey.set(sr.key, { areaPath, strokePath, ys });
    });
    if (ctrl) ctrl.overlayCache = { sig: dataSig, byKey };
  }

  fill(svg, defs, grid, areaGroup, innerStrokeGroup, strokeGroup);
  if (ctrl) {
    ctrl.lastModel = model;
    syncCanonicalDots(ctrl);
  }
}

function buildMorphPlan(from, to) {
  const fromEmpty = from.series.length === 0 || from.n === 0;
  const toEmpty = to.series.length === 0 || to.n === 0;

  let sameGrid = false;
  let m;
  let pGrid;
  let xsFixed = null;
  let x0A;
  let x1A;
  let x0B;
  let x1B;
  let sampleFrom;
  let sampleTo;

  if (fromEmpty) {
    sameGrid = true;
    m = to.n;
    pGrid = to.pGrid;
    xsFixed = to.xs;
    x0A = x0B = to.x0;
    x1A = x1B = to.x1;
    const spanB = x1B - x0B || 1;
    const zeros = new Array(m).fill(0);
    sampleFrom = () => ({ vals: zeros, derivs: zeros });
    sampleTo = sr => ({ vals: sr.normVals, derivs: sr.tangents.map(sl => sl * spanB) });
  } else if (toEmpty) {
    sameGrid = true;
    m = from.n;
    pGrid = from.pGrid;
    xsFixed = from.xs;
    x0A = x0B = from.x0;
    x1A = x1B = from.x1;
    const spanA = x1A - x0A || 1;
    const zeros = new Array(m).fill(0);
    sampleFrom = sr => ({ vals: sr.normVals, derivs: sr.tangents.map(sl => sl * spanA) });
    sampleTo = () => ({ vals: zeros, derivs: zeros });
  } else if (from.n === to.n && from.n > 1 && sameXs(from.xs, to.xs)) {
    sameGrid = true;
    m = to.n;
    pGrid = to.pGrid;
    xsFixed = to.xs;
    x0A = x0B = to.x0;
    x1A = x1B = to.x1;
    const span = x1B - x0B || 1;
    sampleFrom = sr => ({ vals: sr.normVals, derivs: sr.tangents.map(sl => sl * span) });
    sampleTo = sr => ({ vals: sr.normVals, derivs: sr.tangents.map(sl => sl * span) });
  } else {
    pGrid = unionPGrid(from.pGrid, to.pGrid, MAX_UNION_KNOTS);
    m = pGrid.length;
    x0A = from.x0;
    x1A = from.x1;
    x0B = to.x0;
    x1B = to.x1;
    const spanA = x1A - x0A || 1;
    const spanB = x1B - x0B || 1;
    sampleFrom = sr => sampleCurveOnP(from.xs, sr.normVals, sr.tangents, x0A, spanA, pGrid);
    sampleTo = sr => sampleCurveOnP(to.xs, sr.normVals, sr.tangents, x0B, spanB, pGrid);
  }

  const fromByKey = new Map(from.series.map(sr => [sr.key, sr]));
  const toByKey = new Map(to.series.map(sr => [sr.key, sr]));
  const zeros = new Array(m).fill(0);

  let keys;
  if (to.mode === "stacked") {
    keys = to.series.map(sr => sr.key);
    for (let i = 0; i < from.series.length; i++) {
      const k = from.series[i].key;
      if (toByKey.has(k)) continue;
      let insertAt = keys.length;
      for (let j = i + 1; j < from.series.length; j++) {
        const idx = keys.indexOf(from.series[j].key);
        if (idx >= 0) { insertAt = idx; break; }
      }
      keys.splice(insertAt, 0, k);
    }
  } else {
    keys = [];
    for (const sr of from.series) {
      if (!toByKey.has(sr.key)) keys.push(sr.key);
    }
    for (const sr of to.series) keys.push(sr.key);
  }

  const items = keys.map(key => {
    const sf = fromByKey.get(key) || null;
    const st = toByKey.get(key) || null;
    const ref = st || sf;
    const a = sf ? sampleFrom(sf) : { vals: zeros, derivs: zeros };
    const b = st ? sampleTo(st) : { vals: zeros, derivs: zeros };
    return {
      key,
      label: ref.label,
      color: ref.color,
      fromColor: sf ? sf.color : st.color,
      toColor: st ? st.color : sf.color,
      colorApplied: false,
      valsA: a.vals,
      derivsA: a.derivs,
      valsB: b.vals,
      derivsB: b.derivs,
      fromOp: sf ? sf.opacity : 0,
      toOp: st ? st.opacity : 0,
      fromStrokeOp: sf ? sf.strokeOpacity : 0,
      toStrokeOp: st ? st.strokeOpacity : 0,
      fromStrokeW: sf ? sf.strokeWidth : st.strokeWidth,
      toStrokeW: st ? st.strokeWidth : sf.strokeWidth,
      stops: null,
      areaPath: null,
      innerPath: null,
      strokePath: null,
    };
  });

  return { sameGrid, m, pGrid, xsFixed, x0A, x1A, x0B, x1B, items };
}

function snapshotModel(anim) {
  const e = anim.lastE;
  const { m, sameGrid, pGrid, xsFixed, x0A, x1A, x0B, x1B, mode, W, H, padTop, baseline, plotH } = anim;
  const x0 = x0A + (x0B - x0A) * e;
  const x1 = x1A + (x1B - x1A) * e;
  const spanT = x1 - x0 || 1;
  const invSpanT = 1 / spanT;
  const xs = sameGrid ? xsFixed.slice() : pGrid.map(p => x0 + spanT * p);
  const series = [];

  for (const it of anim.items) {
    const opacity = it.fromOp + (it.toOp - it.fromOp) * e;
    const strokeOpacity = mode === "overlay"
      ? it.fromStrokeOp + (it.toStrokeOp - it.fromStrokeOp) * e
      : opacity;
    const strokeWidth = mode === "overlay"
      ? it.fromStrokeW + (it.toStrokeW - it.fromStrokeW) * e
      : 1.6;
    const normVals = new Array(m);
    const tangents = new Array(m);
    let anyPos = false;
    for (let j = 0; j < m; j++) {
      const v = Math.max(0, it.valsA[j] + (it.valsB[j] - it.valsA[j]) * e);
      normVals[j] = v;
      tangents[j] = (it.derivsA[j] + (it.derivsB[j] - it.derivsA[j]) * e) * invSpanT;
      if (v > 0) anyPos = true;
    }
    if (!anyPos && opacity < 1e-4 && strokeOpacity < 1e-4) continue;
    series.push({
      key: it.key,
      label: it.label,
      color: it.color,
      normVals,
      tangents,
      opacity,
      strokeOpacity,
      strokeWidth,
    });
  }

  return {
    mode, n: m, W, H, padTop, baseline, plotH,
    xs, x0, x1, pGrid: pGrid.slice(),
    scale: anim.toModel.scale,
    peak: series.length ? Math.max(anim.toModel.peak, 1e-9) : 0,
    series,
  };
}

function startMorph(svg, ctrl, idPrefix, fromModel, toModel, dataSig, focusSig, yPeak, yHalf, pre, duration) {
  ensureVisListener();
  const plan = buildMorphPlan(fromModel, toModel);
  const { mode, W, H, padTop, baseline, plotH } = toModel;

  const defs = s("defs");
  const grid = makeGrid(W, yPeak, yHalf, baseline);
  const areaGroup = s("g", { class: "spline-areas" });
  const innerStrokeGroup = s("g", { class: "spline-strokes-inner" });
  const strokeGroup = s("g", { class: "spline-strokes" });

  plan.items.forEach((it, idx) => {
    const gradId = `${idPrefix}-m-${idx}`;
    if (mode === "stacked") {
      const grad = makeGrad(gradId, padTop, baseline, it.fromColor, 0.34, 0.08);
      it.stops = [...grad.children];
      defs.append(grad);
      it.areaPath = s("path", { d: "", fill: `url(#${gradId})` });
      it.innerPath = s("path", {
        d: "",
        fill: "none",
        style: { stroke: it.fromColor, strokeOpacity: 0.55 },
        "stroke-width": 0.9,
        "stroke-linecap": "round",
        "stroke-linejoin": "round",
        "vector-effect": "non-scaling-stroke",
      });
      it.strokePath = s("path", {
        d: "",
        fill: "none",
        style: { stroke: it.fromColor, strokeOpacity: 0.94 },
        "stroke-width": 1.6,
        "stroke-linecap": "round",
        "stroke-linejoin": "round",
        "vector-effect": "non-scaling-stroke",
      });
      areaGroup.append(it.areaPath);
      innerStrokeGroup.append(it.innerPath);
      strokeGroup.append(it.strokePath);
    } else {
      const grad = makeGrad(gradId, padTop, baseline, it.fromColor, 0.28, 0.025);
      it.stops = [...grad.children];
      defs.append(grad);
      it.areaPath = s("path", { d: "", fill: `url(#${gradId})`, style: { opacity: it.fromOp } });
      it.strokePath = s("path", {
        d: "",
        fill: "none",
        style: { stroke: it.fromColor, strokeOpacity: it.fromStrokeOp },
        "stroke-width": it.fromStrokeW,
        "stroke-linecap": "round",
        "stroke-linejoin": "round",
        "vector-effect": "non-scaling-stroke",
      });
      areaGroup.append(it.areaPath);
      strokeGroup.append(it.strokePath);
    }
  });

  ctrl.overlayCache = null;
  ctrl.stackedCache = null;
  svg.classList.add("spline-morphing");
  fill(svg, defs, grid, areaGroup, innerStrokeGroup, strokeGroup);

  const m = plan.m;
  const xsT = plan.sameGrid ? plan.xsFixed : new Array(m);
  const valsAtT = plan.items.map(() => new Array(m));
  const tangentsAtT = plan.items.map(() => new Array(m));
  const opsAtT = new Array(plan.items.length);
  const topEps = 0.5 / plotH;
  const toY = v => baseline - v * plotH;
  const toM = sl => -sl * plotH;

  let anim;
  const paintFrame = e => {
    anim.lastE = e;
    const x0T = plan.x0A + (plan.x0B - plan.x0A) * e;
    const x1T = plan.x1A + (plan.x1B - plan.x1A) * e;
    const spanT = x1T - x0T || 1;
    const invSpanT = 1 / spanT;
    if (!plan.sameGrid) {
      for (let j = 0; j < m; j++) xsT[j] = x0T + spanT * plan.pGrid[j];
    }
    for (let k = 0; k < plan.items.length; k++) {
      const it = plan.items[k];
      if (e > 0 && !it.colorApplied && it.fromColor !== it.toColor) {
        it.colorApplied = true;
        if (it.strokePath) it.strokePath.style.stroke = it.toColor;
        if (it.innerPath) it.innerPath.style.stroke = it.toColor;
        if (it.stops) for (const stEl of it.stops) stEl.style.stopColor = it.toColor;
      }
      const dstV = valsAtT[k];
      const dstM = tangentsAtT[k];
      for (let j = 0; j < m; j++) {
        dstV[j] = Math.max(0, it.valsA[j] + (it.valsB[j] - it.valsA[j]) * e);
        dstM[j] = (it.derivsA[j] + (it.derivsB[j] - it.derivsA[j]) * e) * invSpanT;
      }
      opsAtT[k] = it.fromOp + (it.toOp - it.fromOp) * e;
    }

    const syncDots = ctrl.hoverIdx >= 0 && ctrl.dotByKey?.size && ctrl.state && ctrl.hoverIdx < ctrl.state.n;
    const hoverX = syncDots ? ctrl.state.xs[ctrl.hoverIdx] : 0;

    if (mode === "stacked") {
      const layers = buildStackedCurves(xsT, valsAtT, tangentsAtT);
      const topLayer = computeTopLayer(layers, m, topEps, opsAtT);
      for (let k = 0; k < plan.items.length; k++) {
        const it = plan.items[k];
        const layer = layers[k];
        const op = opsAtT[k];
        const loY = layer.loY.map(toY);
        const loM = layer.loM.map(toM);
        const hiY = layer.hiY.map(toY);
        const hiM = layer.hiM.map(toM);
        const { area, innerStroke, topStroke } = stackedLayerPaths(xsT, layer, k, topLayer, loY, loM, hiY, hiM);
        it.areaPath.setAttribute("d", area);
        it.areaPath.style.opacity = String(op);
        it.innerPath.setAttribute("d", innerStroke);
        it.innerPath.style.strokeOpacity = String(0.55 * op);
        it.strokePath.setAttribute("d", topStroke);
        it.strokePath.style.strokeOpacity = String(0.94 * op);
        if (syncDots) {
          const dot = ctrl.dotByKey.get(it.key);
          if (dot) {
            const y = plan.sameGrid && m === ctrl.state.n
              ? hiY[ctrl.hoverIdx]
              : baseline - evalHermiteWithDeriv(xsT, layer.hiY, layer.hiM, hoverX).val * plotH;
            dot.style.top = `${((y / H) * 100).toFixed(3)}%`;
          }
        }
      }
    } else {
      for (let k = 0; k < plan.items.length; k++) {
        const it = plan.items[k];
        const vals = valsAtT[k];
        const tangents = tangentsAtT[k];
        const areaOp = opsAtT[k];
        const strokeOp = it.fromStrokeOp + (it.toStrokeOp - it.fromStrokeOp) * e;
        const strokeW = it.fromStrokeW + (it.toStrokeW - it.fromStrokeW) * e;
        const ys = vals.map(toY);
        const yTangents = tangents.map(toM);
        const { area, stroke } = bandPaths(xsT, vals, null, null, ys, yTangents, baseline);
        it.areaPath.setAttribute("d", area);
        it.areaPath.style.opacity = String(areaOp);
        it.strokePath.setAttribute("d", stroke);
        it.strokePath.style.strokeOpacity = String(strokeOp);
        it.strokePath.setAttribute("stroke-width", strokeW.toFixed(2));
        if (syncDots) {
          const dot = ctrl.dotByKey.get(it.key);
          if (dot) {
            const y = plan.sameGrid && m === ctrl.state.n
              ? ys[ctrl.hoverIdx]
              : baseline - evalHermiteWithDeriv(xsT, vals, tangents, hoverX).val * plotH;
            dot.style.top = `${((y / H) * 100).toFixed(3)}%`;
          }
        }
      }
    }
  };

  anim = {
    mode, W, H, padTop, baseline, plotH,
    m, sameGrid: plan.sameGrid, pGrid: plan.pGrid, xsFixed: plan.xsFixed,
    x0A: plan.x0A, x1A: plan.x1A, x0B: plan.x0B, x1B: plan.x1B,
    items: plan.items,
    dataSig, focusSig, toModel, duration,
    lastE: 0,
    start: performance.now(),
    rafId: 0,
    paint: paintFrame,
    finish() {
      cancelAnimationFrame(anim.rafId);
      activeAnims.delete(anim);
      if (ctrl.anim === anim) ctrl.anim = null;
      if (svg.isConnected) {
        commitCanonical(svg, ctrl, idPrefix, toModel, dataSig, yPeak, yHalf, pre);
      } else {
        ctrl.lastModel = toModel;
        svg.classList.remove("spline-morphing");
      }
    },
  };

  ctrl.anim = anim;
  activeAnims.add(anim);
  paintFrame(0);

  const tick = ts => {
    if (ctrl.anim !== anim) return;
    if (!svg.isConnected) {
      activeAnims.delete(anim);
      ctrl.anim = null;
      ctrl.lastModel = toModel;
      svg.classList.remove("spline-morphing");
      return;
    }
    const rawT = duration > 0 ? Math.max(0, Math.min(1, (ts - anim.start) / duration)) : 1;
    if (document.hidden || rawT >= 1) {
      anim.finish();
      return;
    }
    paintFrame(easeOut(rawT));
    anim.rafId = requestAnimationFrame(tick);
  };

  anim.rafId = requestAnimationFrame(tick);
}

function updateYLabels(ctrl, showYLabels, peak, yPeak, yHalf, H, formatValue, duration, unitKey) {
  const unitChanged = unitKey != null && ctrl.lastUnitKey != null && ctrl.lastUnitKey !== unitKey;
  if (unitKey != null) ctrl.lastUnitKey = unitKey;

  if (showYLabels && peak > 0) {
    const topLbl = formatValue(peak);
    const midLbl = formatValue(peak / 2);
    const topPct = `${((yPeak / H) * 100).toFixed(2)}%`;
    const midPct = `${((yHalf / H) * 100).toFixed(2)}%`;
    const numOpts = { duration: Math.min(duration, 320), ...(unitChanged ? { dir: 1 } : null) };

    if (ctrl.yTop.style.top !== topPct) ctrl.yTop.style.top = topPct;
    ctrl.yTop.hidden = false;
    morphNumber(ctrl.yTop, topLbl, peak, numOpts);

    const showMid = midLbl !== topLbl && midLbl !== "0" && midLbl !== "$0";
    if (showMid) {
      if (ctrl.yMid.style.top !== midPct) ctrl.yMid.style.top = midPct;
      ctrl.yMid.hidden = false;
      morphNumber(ctrl.yMid, midLbl, peak / 2, numOpts);
    } else {
      ctrl.yMid.hidden = true;
      morphReset(ctrl.yMid);
      ctrl.yMid.textContent = "";
    }
  } else {
    ctrl.yTop.hidden = true;
    ctrl.yMid.hidden = true;
    morphReset(ctrl.yTop);
    morphReset(ctrl.yMid);
    ctrl.yTop.textContent = "";
    ctrl.yMid.textContent = "";
  }
}

export function renderSplineChart(svg, opts) {
  const {
    idPrefix = "sp",
    mode = "overlay",
    count = 0,
    series = [],
    W = 600,
    H = 224,
    padTop = 8,
    padBottom = 4,
    smooth = true,
    headroom = 1.12,
    duration = 360,
    unitKey = null,
    formatValue = v => String(v),
    formatBucket = i => String(i),
    formatExtra = null,
    emptyHoverText = "no data",
    showYLabels = true,
    onHover = null,
  } = opts;

  const baseline = H - padBottom;
  const plotH = Math.max(1, baseline - padTop);
  const n = Math.max(0, count);
  const xs = Array.from({ length: n }, (_, i) => ((i + 0.5) / Math.max(1, n)) * W);

  svg.setAttribute("viewBox", `0 0 ${W} ${H}`);
  svg.setAttribute("preserveAspectRatio", "none");

  const active = series
    .map(sr => {
      const vals = Array.from({ length: n }, (_, i) => Math.max(0, Number(sr.values?.[i]) || 0));
      return {
        ...sr,
        vals,
        plotVals: smooth ? smoothSeries(vals) : vals,
      };
    })
    .filter(sr => sr.vals.some(v => v > 0));

  let peak = 0;
  if (mode === "stacked") {
    for (let i = 0; i < n; i++) {
      let sum = 0;
      for (const sr of active) sum += sr.vals[i];
      if (sum > peak) peak = sum;
    }
  } else {
    for (const sr of active) {
      for (const v of sr.vals) if (v > peak) peak = v;
    }
  }
  const scale = peak > 0 ? peak * headroom : 1;
  const yPeak = peak > 0 ? baseline - (peak / scale) * plotH : padTop;
  const yHalf = peak > 0 ? baseline - ((peak * 0.5) / scale) * plotH : baseline - plotH * 0.5;

  const wrap = svg.parentElement;
  const ctrl = wrap ? ensureController(wrap, svg) : null;
  const prevN = ctrl?.state?.n ?? -1;
  const dataSig = `${idPrefix}|${mode}|${n}|${W}|${H}|${padTop}|${baseline}|${scale}|${smooth ? 1 : 0}|${active.map(sr => `${sr.key}:${sr.color}:${sr.vals.join(",")}`).join(";")}`;
  const focusSig = mode === "overlay" ? active.map(sr => (sr.focused ? "2" : sr.dimmed ? "1" : "0")).join("") : "";

  const syncHover = () => {
    if (!ctrl) return;
    if (ctrl.hoverIdx >= 0 && (wrap.matches(":hover") || ctrl.touchPinned)) {
      const r = svg.getBoundingClientRect();
      if (r.width > 0 && r.height > 0 && r.bottom > 0 && r.top < window.innerHeight) {
        const idx = prevN >= 0 && prevN !== n ? ctrl.idxFromClientX(ctrl.lastClientX) : ctrl.hoverIdx;
        if (idx >= 0 && idx < n) {
          ctrl.renderHover(idx, ctrl.lastClientX, ctrl.lastClientY, ctrl.isTouch);
        } else {
          ctrl.clearHover();
        }
      } else {
        ctrl.clearHover();
      }
    } else if (ctrl.hoverIdx >= 0) {
      ctrl.clearHover();
    }
  };

  // Let an identical in-flight morph finish without restarting ease-out.
  if (ctrl?.anim && ctrl.anim.dataSig === dataSig && ctrl.anim.focusSig === focusSig) {
    const running = ctrl.anim;
    const pre = computeCanonicalHover(running.toModel, active);
    ctrl.state = {
      n, xs, W, H, padTop, baseline,
      hoverSeries: pre.hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
    };
    syncHover();
    if (ctrl.hoverIdx >= 0 && ctrl.dotByKey?.size) running.paint(running.lastE);
    updateYLabels(ctrl, showYLabels, peak, yPeak, yHalf, H, formatValue, duration, unitKey);
    return { peak, scale };
  }

  let wasAnimating = false;
  let fromModel = ctrl?.lastModel || null;
  if (ctrl?.anim) {
    wasAnimating = true;
    const prevAnim = ctrl.anim;
    cancelAnimationFrame(prevAnim.rafId);
    activeAnims.delete(prevAnim);
    ctrl.anim = null;
    fromModel = snapshotModel(prevAnim);
  }

  let hoverSeries = null;
  let skippedRebuild = false;

  if (!wasAnimating && ctrl) {
    if (mode === "overlay" && ctrl.overlayCache?.sig === dataSig) {
      skippedRebuild = true;
      hoverSeries = [];
      const modelByKey = new Map((ctrl.lastModel?.series || []).map(sm => [sm.key, sm]));
      for (let i = active.length - 1; i >= 0; i--) {
        const sr = active[i];
        const rec = ctrl.overlayCache.byKey.get(sr.key);
        if (!rec) { skippedRebuild = false; hoverSeries = null; break; }
        const areaOp = sr.focused ? 1 : sr.dimmed ? 0.12 : 0.56;
        const strokeOp = sr.focused ? 1 : sr.dimmed ? 0.18 : 0.88;
        const strokeW = sr.focused ? 2.1 : sr.dimmed ? 1.2 : 1.65;
        if (rec.areaPath) rec.areaPath.style.opacity = String(areaOp);
        if (rec.strokePath) {
          rec.strokePath.style.strokeOpacity = String(strokeOp);
          rec.strokePath.setAttribute("stroke-width", String(strokeW));
        }
        const sm = modelByKey.get(sr.key);
        if (sm) {
          sm.opacity = areaOp;
          sm.strokeOpacity = strokeOp;
          sm.strokeWidth = strokeW;
        }
        hoverSeries.push({ key: sr.key, label: sr.label, color: sr.color, vals: sr.vals, dotYs: rec.ys, dimmed: !!sr.dimmed, focused: !!sr.focused });
      }
    } else if (mode === "stacked" && ctrl.stackedCache?.sig === dataSig) {
      skippedRebuild = true;
      hoverSeries = [];
      for (const sr of active) {
        const dotYs = ctrl.stackedCache.dotYsByKey.get(sr.key);
        if (!dotYs) { skippedRebuild = false; hoverSeries = null; break; }
        hoverSeries.push({ key: sr.key, label: sr.label, color: sr.color, vals: sr.vals, dotYs, dimmed: false, focused: false });
      }
    }
  }

  if (!skippedRebuild) {
    const toModel = buildModel(mode, n, W, H, padTop, baseline, plotH, xs, scale, peak, active);
    const pre = computeCanonicalHover(toModel, active);
    hoverSeries = pre.hoverSeries;

    if (ctrl) {
      ctrl.state = {
        n, xs, W, H, padTop, baseline,
        hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
      };
      syncHover();
    }

    const canAnimate = !!(
      ctrl
      && fromModel
      && fromModel.mode === toModel.mode
      && fromModel.W === toModel.W
      && fromModel.H === toModel.H
      && (fromModel.series.length > 0 || toModel.series.length > 0)
      && duration > 0
      && !reducedMQ?.matches
      && typeof document !== "undefined" && !document.hidden
      && typeof requestAnimationFrame === "function"
      && svg.isConnected
      && svg.getClientRects().length > 0
    );

    if (canAnimate) {
      startMorph(svg, ctrl, idPrefix, fromModel, toModel, dataSig, focusSig, yPeak, yHalf, pre, duration);
    } else {
      commitCanonical(svg, ctrl, idPrefix, toModel, dataSig, yPeak, yHalf, pre);
    }
  } else if (ctrl) {
    ctrl.state = {
      n, xs, W, H, padTop, baseline,
      hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
    };
    syncHover();
  }

  if (ctrl) {
    updateYLabels(ctrl, showYLabels, peak, yPeak, yHalf, H, formatValue, duration, unitKey);
  }

  return { peak, scale };
}
