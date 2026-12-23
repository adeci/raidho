import { h, s, fill } from "./dom.js";
import { morphNumber, morphReset } from "./morph.js";

const f2 = n => (Math.abs(n) < 1e-6 ? "0" : n.toFixed(2));
const ACTIVE_EPS = 1e-7;
const BAR_MIN_PX = 0.05;
const MAX_UNION_KNOTS = 140;
const NICE_STEPS = [1, 1.25, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10];
const LOG_NICE_STEPS = [1, 2, 5, 10];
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
      if (keep) {
        merged[merged.length - 1].p = p;
        merged[merged.length - 1].keep = true;
      }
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

// Clean 1-2-5 instrument ceiling with ~8-25% headroom and crisp half-ticks.
export function niceCeiling(peak, kind = "req") {
  if (!Number.isFinite(peak) || peak <= 0) return 0;
  if (kind === "cost") {
    const target = (peak / 1e6) * 1.08;
    const pow = 10 ** Math.floor(Math.log10(target));
    const norm = target / pow;
    const step = NICE_STEPS.find(st => st >= norm - 1e-12) || 10;
    const micros = step * pow * 1e6;
    return micros >= 1 ? Math.round(micros) : micros;
  }
  const target = Math.max(2, peak * 1.08);
  const exp = Math.floor(Math.log10(target));
  for (let attempt = 0; attempt < 2; attempt++) {
    const pow = 10 ** (exp + attempt);
    for (const step of NICE_STEPS) {
      const cand = Math.round(step * pow * 1e9) / 1e9;
      if (cand < target - 1e-12) continue;
      if (Math.abs(cand - Math.round(cand)) < 1e-9 && Math.round(cand) % 2 === 0) {
        return Math.round(cand);
      }
    }
  }
  return Math.ceil(target / 2) * 2;
}

function niceLogCeiling(peak, kind = "req") {
  if (!Number.isFinite(peak) || peak <= 0) return 1;
  if (kind === "cost") {
    const target = (peak / 1e6) * 1.08;
    const pow = 10 ** Math.floor(Math.log10(target));
    const step = LOG_NICE_STEPS.find(st => st >= target / pow - 1e-12) || 10;
    const micros = step * pow * 1e6;
    return micros >= 1 ? Math.round(micros) : micros;
  }
  const target = Math.max(2, peak * 1.08);
  const pow = 10 ** Math.floor(Math.log10(target));
  const step = LOG_NICE_STEPS.find(st => st >= target / pow - 1e-12) || 10;
  return Math.round(step * pow);
}

function logScaleSpec(peak, minPos, kind = "req") {
  const scale = niceLogCeiling(peak, kind);
  const kindMin = kind === "cost" ? 100 : 1;
  const minBySpan = scale / 1e5;
  const rawU = Math.max(kindMin, minBySpan, Math.min(minPos > 0 ? minPos * 0.25 : kindMin, scale / 100));
  const u = Math.max(kindMin, 10 ** Math.floor(Math.log10(Math.max(kindMin, rawU))));
  const logMax = Math.log10(1 + scale / u);
  const toNorm = v => (v > 0 ? Math.min(1, Math.log10(1 + v / u) / logMax) : 0);

  let midVal = 0;
  let midNorm = 0;
  let bestDist = Infinity;
  const minExp = Math.floor(Math.log10(u));
  const maxExp = Math.ceil(Math.log10(scale));
  for (let exp = minExp; exp <= maxExp; exp++) {
    const p10 = 10 ** exp;
    if (p10 <= u * 1.01 || p10 >= scale * 0.99) continue;
    const norm = toNorm(p10);
    if (norm < 0.22 || norm > 0.78) continue;
    const dist = Math.abs(norm - 0.5);
    if (dist < bestDist) {
      bestDist = dist;
      midVal = p10;
      midNorm = norm;
    }
  }
  if (!midVal) {
    for (let exp = minExp; exp <= maxExp; exp++) {
      for (const mult of [1, 2, 5]) {
        const cand = mult * (10 ** exp);
        if (cand <= 0 || cand >= scale * 0.95) continue;
        const norm = toNorm(cand);
        if (norm < 0.22 || norm > 0.78) continue;
        const dist = Math.abs(norm - 0.5);
        if (dist < bestDist) {
          bestDist = dist;
          midVal = cand;
          midNorm = norm;
        }
      }
    }
  }
  return { scale, u, logMax, toNorm, midVal, midNorm };
}

function formatNiceTick(v, kind) {
  if (kind === "cost") {
    const d = v / 1e6;
    if (d === 0) return "$0";
    const a = Math.abs(d);
    if (a >= 1000) return "$" + Math.round(d).toLocaleString("en-US");
    if (a >= 1) {
      return Math.abs(d - Math.round(d)) < 1e-6 ? "$" + Math.round(d) : "$" + d.toFixed(2);
    }
    if (a >= 0.01) {
      if (Math.abs(d * 100 - Math.round(d * 100)) < 1e-4) return "$" + d.toFixed(2);
      if (Math.abs(d * 1000 - Math.round(d * 1000)) < 1e-4) return "$" + d.toFixed(3);
      return "$" + d.toFixed(4).replace(/0+$/, "");
    }
    return "$" + d.toFixed(5).replace(/\.?0+$/, "");
  }
  if (kind === "tok") {
    const a = Math.abs(v);
    const trim = (x, dec) => x.toFixed(dec).replace(/\.?0+$/, "");
    if (a >= 999.95e6) return trim(v / 1e9, 2) + "B";
    if (a >= 999.5e3) return trim(v / 1e6, 2) + "M";
    if (a >= 999.5) return trim(v / 1e3, 2) + "k";
    return String(Math.round(v));
  }
  return Math.round(v).toLocaleString("en-US");
}

// Reflective binomial filter; linearity preserves mass and non-crossing stacks.
function smoothSeries(vals, mode = true) {
  const n = vals.length;
  const clean = Array.from({ length: n }, (_, i) => Math.max(0, Number(vals[i]) || 0));
  if (!mode || n < 3) return clean;
  const weights = (mode === "wide" || (mode === true && n >= 30)) && n >= 5
    ? [0.06, 0.24, 0.40, 0.24, 0.06]
    : [0.18, 0.64, 0.18];
  const half = (weights.length - 1) >> 1;
  const out = new Array(n);
  for (let i = 0; i < n; i++) {
    let acc = 0;
    for (let k = -half; k <= half; k++) {
      let j = i + k;
      if (j < 0) j = -j - 1;
      else if (j >= n) j = 2 * n - 1 - j;
      acc += weights[k + half] * clean[j];
    }
    out[i] = acc;
  }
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

function computeTopLayer(layers, n, eps = ACTIVE_EPS, opacities = null) {
  if (n === 0) return [];
  const topLayer = new Array(Math.max(1, n - 1)).fill(-1);
  if (n === 1) {
    for (let k = layers.length - 1; k >= 0; k--) {
      if (layers[k].vals[0] > eps && (!opacities || opacities[k] > 0)) { topLayer[0] = k; break; }
    }
  } else {
    for (let i = 0; i < n - 1; i++) {
      for (let k = layers.length - 1; k >= 0; k--) {
        if ((layers[k].vals[i] > eps || layers[k].vals[i + 1] > eps) && (!opacities || opacities[k] > 0)) {
          topLayer[i] = k;
          break;
        }
      }
    }
  }
  return topLayer;
}

function activeRuns(vals, eps = ACTIVE_EPS) {
  const n = vals.length;
  const runs = [];
  let start = -1;
  for (let i = 0; i < n - 1; i++) {
    const on = vals[i] > eps || vals[i + 1] > eps;
    if (on && start < 0) start = i;
    if (!on && start >= 0) {
      runs.push([start, i]);
      start = -1;
    }
  }
  if (start >= 0) runs.push([start, n - 1]);
  return runs;
}

function maskRuns(mask) {
  const runs = [];
  let start = -1;
  for (let i = 0; i < mask.length; i++) {
    if (mask[i] && start < 0) start = i;
    if (!mask[i] && start >= 0) {
      runs.push([start, i]);
      start = -1;
    }
  }
  if (start >= 0) runs.push([start, mask.length]);
  return runs;
}

function areaFromRuns(xs, runs, loY, loSegs, hiY, hiSegs, baseline) {
  let area = "";
  for (const [a, b] of runs) {
    let top = `M${f2(xs[a])} ${f2(hiY[a])}`;
    for (let i = a; i < b; i++) top += segForward(hiSegs[i]);
    if (loSegs) {
      area += top + `L${f2(xs[b])} ${f2(loY[b])}`;
      for (let i = b - 1; i >= a; i--) area += segBackward(loSegs[i]);
      area += "Z";
    } else {
      area += top + `L${f2(xs[b])} ${f2(baseline)}L${f2(xs[a])} ${f2(baseline)}Z`;
    }
  }
  return area;
}

function strokeFromRuns(xs, ys, segs, runs) {
  let d = "";
  for (const [a, b] of runs) {
    d += `M${f2(xs[a])} ${f2(ys[a])}`;
    for (let i = a; i < b; i++) d += segForward(segs[i]);
  }
  return d;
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
    if (vals[0] <= ACTIVE_EPS) return { area: "", stroke: "" };
    const x0 = Math.max(0, xs[0] - 4), x1 = xs[0] + 4;
    return {
      area: `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}L${f2(x1)} ${f2(loY ? loY[0] : baseline)}L${f2(x0)} ${f2(loY ? loY[0] : baseline)}Z`,
      stroke: `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}`,
    };
  }
  const hiSegs = monotoneSegments(xs, hiY, hiM);
  const loSegs = loY ? monotoneSegments(xs, loY, loM) : null;
  const runs = activeRuns(vals, ACTIVE_EPS);
  return {
    area: areaFromRuns(xs, runs, loY, loSegs, hiY, hiSegs, baseline),
    stroke: strokeFromRuns(xs, hiY, hiSegs, runs),
  };
}

function stackedLayerPaths(xs, layer, layerIdx, topLayer, loY, loM, hiY, hiM) {
  const n = xs.length;
  if (n === 0) return { area: "", innerStroke: "", topStroke: "" };
  if (n === 1) {
    if (layer.vals[0] <= ACTIVE_EPS) return { area: "", innerStroke: "", topStroke: "" };
    const x0 = Math.max(0, xs[0] - 4), x1 = xs[0] + 4;
    const area = `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}L${f2(x1)} ${f2(loY[0])}L${f2(x0)} ${f2(loY[0])}Z`;
    const line = `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}`;
    const isTop = topLayer[0] === layerIdx;
    return { area, innerStroke: isTop ? "" : line, topStroke: isTop ? line : "" };
  }
  const hiSegs = monotoneSegments(xs, hiY, hiM);
  const loSegs = monotoneSegments(xs, loY, loM);
  const runs = activeRuns(layer.vals, ACTIVE_EPS);
  const area = areaFromRuns(xs, runs, loY, loSegs, hiY, hiSegs, 0);
  const innerStroke = strokeRuns(xs, hiY, hiSegs, i => (layer.vals[i] > ACTIVE_EPS || layer.vals[i + 1] > ACTIVE_EPS) && topLayer[i] !== layerIdx);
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
  const beam = h("div.bar-beam", { hidden: true, "aria-hidden": "true" });
  const yTop = h("span.spline-ylab", { hidden: true });
  const yMid = h("span.spline-ylab", { hidden: true });
  const yLabels = h("div.spline-ylabels", { "aria-hidden": "true" }, yTop, yMid);
  const crosshair = h("div.spline-crosshair", { hidden: true, "aria-hidden": "true" });
  const dots = h("div.spline-dots", { hidden: true, "aria-hidden": "true" });
  wrap.insertBefore(beam, svg);
  wrap.append(yLabels, crosshair, dots);

  c = {
    wrap, svg, beam, yLabels, yTop, yMid, crosshair, dots,
    state: null, hoverIdx: -1, lastClientX: 0, lastClientY: 0,
    touchPinned: false, isTouch: false,
    dotByKey: null,
    anim: null,
    lastModel: null,
    overlayCache: null,
    stackedCache: null,
    barCache: null,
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
    const isBeam = st.hoverMode === "beam";
    const topPct = `${((st.padTop / st.H) * 100).toFixed(3)}%`;
    const botPct = `${(((st.H - st.baseline) / st.H) * 100).toFixed(3)}%`;
    let xPct = 0;
    if (isBeam) {
      c.crosshair.hidden = true;
      c.dots.hidden = true;
      c.dotByKey = null;
      c.beam.hidden = false;
      c.beam.style.left = `${((idx / st.n) * 100).toFixed(4)}%`;
      c.beam.style.width = `${((1 / st.n) * 100).toFixed(4)}%`;
      c.beam.style.top = topPct;
      c.beam.style.bottom = botPct;
    } else {
      c.beam.hidden = true;
      xPct = (st.xs[idx] / st.W) * 100;
      c.crosshair.hidden = false;
      c.crosshair.style.left = `${xPct.toFixed(3)}%`;
      c.crosshair.style.top = topPct;
      c.crosshair.style.bottom = botPct;
    }

    const dotNodes = [];
    const dotByKey = new Map();
    const rows = [];
    let total = 0;
    for (const item of st.hoverSeries) {
      const val = item.vals[idx] || 0;
      if (val <= 0) continue;
      total += val;
      if (!isBeam && item.dotYs) {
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
      }
      rows.push({
        label: item.label,
        color: item.color,
        val,
        dimmed: item.dimmed,
        focused: item.focused,
      });
    }
    if (!isBeam) {
      c.dotByKey = dotByKey;
      c.dots.hidden = dotNodes.length === 0;
      fill(c.dots, dotNodes);
    }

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
    c.beam.hidden = true;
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
    yHalf != null ? s("line", { x1: 0, x2: W, y1: f2(yHalf), y2: f2(yHalf), style: { stroke: "var(--grid)" }, "stroke-dasharray": "2 3", "vector-effect": "non-scaling-stroke" }) : null,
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

function buildModel(mode, n, W, H, padTop, baseline, plotH, xs, scale, peak, active, logSpec = null) {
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
    // Draw largest series in back and smaller foreground curves in front so
    // low-volume series keep crisp visible color above large area fills.
    series = active.map(sr => {
      const normVals = logSpec
        ? sr.plotVals.map(v => Math.max(0, Math.min(1, v)))
        : sr.plotVals.map(v => Math.max(0, v / scale));
      return {
        key: sr.key,
        label: sr.label,
        color: sr.color,
        normVals,
        tangents: monotoneTangents(xs, normVals),
        opacity: sr.focused ? 1 : sr.dimmed ? 0.12 : (logSpec ? 0.36 : 0.56),
        strokeOpacity: sr.focused ? 1 : sr.dimmed ? 0.18 : 0.90,
        strokeWidth: sr.focused ? 2.1 : sr.dimmed ? 1.1 : 1.6,
      };
    });
  }
  return { kind: "spline", mode, n, W, H, padTop, baseline, plotH, xs, x0, x1, pGrid, scale, peak, series };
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

function makeStrokePath(color, strokeOpacity, strokeWidth, d = "") {
  return s("path", {
    d,
    fill: "none",
    style: { stroke: color, strokeOpacity },
    "stroke-width": strokeWidth,
    "stroke-linecap": "round",
    "stroke-linejoin": "round",
    "vector-effect": "non-scaling-stroke",
  });
}

function commitCanonical(svg, ctrl, idPrefix, model, dataSig, yPeak, yHalf, pre) {
  const { mode, n, W, padTop, baseline, plotH, xs, series } = model;
  svg.classList.remove("spline-morphing");
  if (ctrl) {
    ctrl.overlayCache = null;
    ctrl.stackedCache = null;
    ctrl.barCache = null;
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
    const topLayer = computeTopLayer(layers, n, ACTIVE_EPS);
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
      if (innerStroke) innerStrokeGroup.append(makeStrokePath(sr.color, 0.55, 0.9, innerStroke));
      if (topStroke) strokeGroup.append(makeStrokePath(sr.color, 0.94, 1.6, topStroke));
    });
    if (ctrl) ctrl.stackedCache = { sig: dataSig, dotYsByKey };
  } else {
    const byKey = new Map();
    series.forEach((sr, idx) => {
      const gradId = `${idPrefix}-g-${idx}`;
      defs.append(makeGrad(gradId, padTop, baseline, sr.color, 0.30, 0.02));
      const ys = pre?.ysByKey?.get(sr.key) || sr.normVals.map(v => baseline - v * plotH);
      const tangents = sr.tangents.map(m => -m * plotH);
      const { area, stroke } = bandPaths(xs, sr.normVals, null, null, ys, tangents, baseline);
      const areaPath = area ? s("path", { d: area, fill: `url(#${gradId})`, style: { opacity: sr.opacity } }) : null;
      const strokePath = stroke ? makeStrokePath(sr.color, sr.strokeOpacity, sr.strokeWidth, stroke) : null;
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
      strokePaths: [],
      strokePath: null,
      enterStrokePath: null,
      exitStrokePath: null,
      stayInnerPath: null,
      exitInnerPath: null,
      enterInnerPath: null,
      stayTopPath: null,
      exitTopPath: null,
      enterTopPath: null,
    };
  });

  const segCount = m > 1 ? m - 1 : m === 1 ? 1 : 0;
  const segActive = (vals, op, i) => op > 0 && (
    m === 1 ? vals[0] > ACTIVE_EPS : (vals[i] > ACTIVE_EPS || vals[i + 1] > ACTIVE_EPS)
  );

  // Precompute static segment roles so strokes crossfade cleanly to canonical endpoints.
  if (to.mode === "stacked") {
    const topA = new Array(segCount).fill(-1);
    const topB = new Array(segCount).fill(-1);
    for (let i = 0; i < segCount; i++) {
      for (let k = items.length - 1; k >= 0; k--) {
        if (segActive(items[k].valsA, items[k].fromOp, i)) { topA[i] = k; break; }
      }
      for (let k = items.length - 1; k >= 0; k--) {
        if (segActive(items[k].valsB, items[k].toOp, i)) { topB[i] = k; break; }
      }
    }
    for (let k = 0; k < items.length; k++) {
      const it = items[k];
      const areaMask = new Array(segCount);
      const stayTop = new Array(segCount);
      const exitTop = new Array(segCount);
      const enterTop = new Array(segCount);
      const stayInner = new Array(segCount);
      const exitInner = new Array(segCount);
      const enterInner = new Array(segCount);
      for (let i = 0; i < segCount; i++) {
        const onA = segActive(it.valsA, it.fromOp, i);
        const onB = segActive(it.valsB, it.toOp, i);
        const rA = !onA ? 0 : (topA[i] === k ? 2 : 1);
        const rB = !onB ? 0 : (topB[i] === k ? 2 : 1);
        areaMask[i] = rA !== 0 || rB !== 0;
        stayTop[i] = rA === 2 && rB === 2;
        exitTop[i] = rA === 2 && rB !== 2;
        enterTop[i] = rA !== 2 && rB === 2;
        stayInner[i] = rA === 1 && rB === 1;
        exitInner[i] = rA === 1 && rB !== 1;
        enterInner[i] = rA !== 1 && rB === 1;
      }
      it.areaRuns = maskRuns(areaMask);
      it.stayTopRuns = maskRuns(stayTop);
      it.exitTopRuns = maskRuns(exitTop);
      it.enterTopRuns = maskRuns(enterTop);
      it.stayInnerRuns = maskRuns(stayInner);
      it.exitInnerRuns = maskRuns(exitInner);
      it.enterInnerRuns = maskRuns(enterInner);
    }
  } else {
    for (const it of items) {
      const areaMask = new Array(segCount);
      const stay = new Array(segCount);
      const enter = new Array(segCount);
      const exit = new Array(segCount);
      for (let i = 0; i < segCount; i++) {
        const onA = segActive(it.valsA, it.fromStrokeOp, i);
        const onB = segActive(it.valsB, it.toStrokeOp, i);
        const areaA = segActive(it.valsA, it.fromOp, i);
        const areaB = segActive(it.valsB, it.toOp, i);
        areaMask[i] = areaA || areaB;
        stay[i] = onA && onB;
        enter[i] = !onA && onB;
        exit[i] = onA && !onB;
      }
      it.areaRuns = maskRuns(areaMask);
      it.stayRuns = maskRuns(stay);
      it.enterRuns = maskRuns(enter);
      it.exitRuns = maskRuns(exit);
    }
  }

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
      if (v > ACTIVE_EPS) anyPos = true;
    }
    if (!anyPos && opacity < 1e-4 && strokeOpacity < 1e-4) continue;
    series.push({
      key: it.key,
      label: it.label,
      color: it.colorApplied ? it.toColor : it.fromColor,
      normVals,
      tangents,
      opacity,
      strokeOpacity,
      strokeWidth,
    });
  }

  return {
    kind: "spline", mode, n: m, W, H, padTop, baseline, plotH,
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
    const addStroke = (group, op, width) => {
      const p = makeStrokePath(it.fromColor, op, width);
      group.append(p);
      it.strokePaths.push(p);
      return p;
    };
    if (mode === "stacked") {
      if (it.areaRuns.length) {
        const grad = makeGrad(gradId, padTop, baseline, it.fromColor, 0.34, 0.08);
        it.stops = [...grad.children];
        defs.append(grad);
        it.areaPath = s("path", { d: "", fill: `url(#${gradId})`, style: { opacity: it.fromOp } });
        areaGroup.append(it.areaPath);
      }
      if (it.stayInnerRuns.length) it.stayInnerPath = addStroke(innerStrokeGroup, 0.55 * it.fromOp, 0.9);
      if (it.exitInnerRuns.length) it.exitInnerPath = addStroke(innerStrokeGroup, 0.55 * it.fromOp, 0.9);
      if (it.enterInnerRuns.length) it.enterInnerPath = addStroke(innerStrokeGroup, 0, 0.9);
      if (it.stayTopRuns.length) it.stayTopPath = addStroke(strokeGroup, 0.94 * it.fromOp, 1.6);
      if (it.exitTopRuns.length) it.exitTopPath = addStroke(strokeGroup, 0.94 * it.fromOp, 1.6);
      if (it.enterTopRuns.length) it.enterTopPath = addStroke(strokeGroup, 0, 1.6);
    } else {
      if (it.areaRuns.length) {
        const grad = makeGrad(gradId, padTop, baseline, it.fromColor, 0.30, 0.02);
        it.stops = [...grad.children];
        defs.append(grad);
        it.areaPath = s("path", { d: "", fill: `url(#${gradId})`, style: { opacity: it.fromOp } });
        areaGroup.append(it.areaPath);
      }
      if (it.stayRuns.length) it.strokePath = addStroke(strokeGroup, it.fromStrokeOp, it.fromStrokeW);
      if (it.exitRuns.length) it.exitStrokePath = addStroke(strokeGroup, it.fromStrokeOp, it.fromStrokeW);
      if (it.enterRuns.length) it.enterStrokePath = addStroke(strokeGroup, 0, it.fromStrokeW);
    }
  });

  ctrl.overlayCache = null;
  ctrl.stackedCache = null;
  ctrl.barCache = null;
  svg.classList.add("spline-morphing");
  fill(svg, defs, grid, areaGroup, innerStrokeGroup, strokeGroup);

  const m = plan.m;
  const xsT = plan.sameGrid ? plan.xsFixed : new Array(m);
  const valsAtT = plan.items.map(() => new Array(m));
  const tangentsAtT = plan.items.map(() => new Array(m));
  const opsAtT = new Array(plan.items.length);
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
        for (const p of it.strokePaths) p.style.stroke = it.toColor;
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
    const fadeOut = 1 - e;

    if (mode === "stacked") {
      const layers = buildStackedCurves(xsT, valsAtT, tangentsAtT);
      for (let k = 0; k < plan.items.length; k++) {
        const it = plan.items[k];
        const layer = layers[k];
        const op = opsAtT[k];
        const loY = layer.loY.map(toY);
        const hiY = layer.hiY.map(toY);
        const setRole = (path, d, strokeOp) => {
          if (!path) return;
          path.setAttribute("d", d);
          path.style.strokeOpacity = String(strokeOp);
        };
        if (m === 1) {
          const x0 = Math.max(0, xsT[0] - 4), x1 = xsT[0] + 4;
          const barArea = `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}L${f2(x1)} ${f2(loY[0])}L${f2(x0)} ${f2(loY[0])}Z`;
          const barLine = `M${f2(x0)} ${f2(hiY[0])}L${f2(x1)} ${f2(hiY[0])}`;
          if (it.areaPath) {
            it.areaPath.setAttribute("d", barArea);
            it.areaPath.style.opacity = String(op);
          }
          setRole(it.stayInnerPath, barLine, 0.55 * op);
          setRole(it.exitInnerPath, barLine, 0.55 * it.fromOp * fadeOut);
          setRole(it.enterInnerPath, barLine, 0.55 * it.toOp * e);
          setRole(it.stayTopPath, barLine, 0.94 * op);
          setRole(it.exitTopPath, barLine, 0.94 * it.fromOp * fadeOut);
          setRole(it.enterTopPath, barLine, 0.94 * it.toOp * e);
        } else if (m > 1 && (it.areaPath || it.strokePaths.length)) {
          const hiM = layer.hiM.map(toM);
          const hiSegs = monotoneSegments(xsT, hiY, hiM);
          if (it.areaPath) {
            const loM = layer.loM.map(toM);
            const loSegs = monotoneSegments(xsT, loY, loM);
            it.areaPath.setAttribute("d", areaFromRuns(xsT, it.areaRuns, loY, loSegs, hiY, hiSegs, 0));
            it.areaPath.style.opacity = String(op);
          }
          if (it.stayInnerPath) setRole(it.stayInnerPath, strokeFromRuns(xsT, hiY, hiSegs, it.stayInnerRuns), 0.55 * op);
          if (it.exitInnerPath) setRole(it.exitInnerPath, strokeFromRuns(xsT, hiY, hiSegs, it.exitInnerRuns), 0.55 * it.fromOp * fadeOut);
          if (it.enterInnerPath) setRole(it.enterInnerPath, strokeFromRuns(xsT, hiY, hiSegs, it.enterInnerRuns), 0.55 * it.toOp * e);
          if (it.stayTopPath) setRole(it.stayTopPath, strokeFromRuns(xsT, hiY, hiSegs, it.stayTopRuns), 0.94 * op);
          if (it.exitTopPath) setRole(it.exitTopPath, strokeFromRuns(xsT, hiY, hiSegs, it.exitTopRuns), 0.94 * it.fromOp * fadeOut);
          if (it.enterTopPath) setRole(it.enterTopPath, strokeFromRuns(xsT, hiY, hiSegs, it.enterTopRuns), 0.94 * it.toOp * e);
        }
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
        const strokeW = (it.fromStrokeW + (it.toStrokeW - it.fromStrokeW) * e).toFixed(2);
        const ys = vals.map(toY);
        const setStroke = (path, d, op) => {
          if (!path) return;
          path.setAttribute("d", d);
          path.style.strokeOpacity = String(op);
          path.setAttribute("stroke-width", strokeW);
        };
        if (m === 1) {
          const x0 = Math.max(0, xsT[0] - 4), x1 = xsT[0] + 4;
          const barArea = `M${f2(x0)} ${f2(ys[0])}L${f2(x1)} ${f2(ys[0])}L${f2(x1)} ${f2(baseline)}L${f2(x0)} ${f2(baseline)}Z`;
          const barLine = `M${f2(x0)} ${f2(ys[0])}L${f2(x1)} ${f2(ys[0])}`;
          if (it.areaPath) {
            it.areaPath.setAttribute("d", barArea);
            it.areaPath.style.opacity = String(areaOp);
          }
          setStroke(it.strokePath, barLine, strokeOp);
          setStroke(it.exitStrokePath, barLine, it.fromStrokeOp * fadeOut);
          setStroke(it.enterStrokePath, barLine, it.toStrokeOp * e);
        } else if (m > 1 && (it.areaPath || it.strokePaths.length)) {
          const yTangents = tangents.map(toM);
          const hiSegs = monotoneSegments(xsT, ys, yTangents);
          if (it.areaPath) {
            it.areaPath.setAttribute("d", areaFromRuns(xsT, it.areaRuns, null, null, ys, hiSegs, baseline));
            it.areaPath.style.opacity = String(areaOp);
          }
          if (it.strokePath) setStroke(it.strokePath, strokeFromRuns(xsT, ys, hiSegs, it.stayRuns), strokeOp);
          if (it.exitStrokePath) setStroke(it.exitStrokePath, strokeFromRuns(xsT, ys, hiSegs, it.exitRuns), it.fromStrokeOp * fadeOut);
          if (it.enterStrokePath) setStroke(it.enterStrokePath, strokeFromRuns(xsT, ys, hiSegs, it.enterRuns), it.toStrokeOp * e);
        }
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
    kind: "spline",
    mode, W, H, padTop, baseline, plotH,
    m, sameGrid: plan.sameGrid, pGrid: plan.pGrid, xsFixed: plan.xsFixed,
    x0A: plan.x0A, x1A: plan.x1A, x0B: plan.x0B, x1B: plan.x1B,
    items: plan.items,
    dataSig, focusSig, toModel, duration,
    lastE: 0,
    start: performance.now(),
    rafId: 0,
    paint: paintFrame,
    snapshot() { return snapshotModel(anim); },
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

function syncCtrlHover(ctrl, wrap, svg, prevN, n) {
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
}

function updateYLabels(ctrl, showYLabels, topVal, midVal, yPeak, yHalf, H, formatLabel, duration, unitKey) {
  const unitChanged = unitKey != null && ctrl.lastUnitKey != null && ctrl.lastUnitKey !== unitKey;
  if (unitKey != null) ctrl.lastUnitKey = unitKey;

  if (showYLabels && topVal > 0) {
    const topLbl = formatLabel(topVal);
    const midLbl = midVal > 0 ? formatLabel(midVal) : "";
    const topPos = `max(7px, ${((yPeak / H) * 100).toFixed(2)}%)`;
    const midPct = yHalf != null ? `${((yHalf / H) * 100).toFixed(2)}%` : "";
    const numOpts = { duration: Math.min(duration, 320), ...(unitChanged ? { dir: 1 } : null) };

    if (ctrl.yTop.style.top !== topPos) ctrl.yTop.style.top = topPos;
    ctrl.yTop.hidden = false;
    morphNumber(ctrl.yTop, topLbl, topVal, numOpts);

    const showMid = yHalf != null && midVal > 0 && midLbl !== topLbl && midLbl !== "0" && midLbl !== "$0";
    if (showMid) {
      if (ctrl.yMid.style.top !== midPct) ctrl.yMid.style.top = midPct;
      ctrl.yMid.hidden = false;
      morphNumber(ctrl.yMid, midLbl, midVal, numOpts);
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
    niceScale = null,
    yScale = "linear",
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

  const useLog = mode === "overlay" && yScale === "log";
  const rawActive = series
    .map(sr => ({
      ...sr,
      vals: Array.from({ length: n }, (_, i) => Math.max(0, Number(sr.values?.[i]) || 0)),
    }))
    .filter(sr => sr.vals.some(v => v > 0));

  let peak = 0;
  let minPos = Infinity;
  if (mode === "stacked") {
    for (let i = 0; i < n; i++) {
      let sum = 0;
      for (const sr of rawActive) sum += sr.vals[i];
      if (sum > peak) peak = sum;
    }
  } else {
    for (const sr of rawActive) {
      for (const v of sr.vals) {
        if (v > peak) peak = v;
        if (v > 0 && v < minPos) minPos = v;
      }
    }
  }
  const logSpec = useLog && peak > 0 ? logScaleSpec(peak, Number.isFinite(minPos) ? minPos : 0, niceScale || "req") : null;
  const active = rawActive.map(sr => ({
    ...sr,
    plotVals: logSpec
      ? (smooth ? smoothSeries(sr.vals.map(logSpec.toNorm), "narrow") : sr.vals.map(logSpec.toNorm))
      : (smooth ? smoothSeries(sr.vals, smooth) : sr.vals),
  }));

  const scale = logSpec
    ? logSpec.scale
    : peak > 0 ? (niceScale ? niceCeiling(peak, niceScale) : peak * headroom) : 1;
  const yLabelVal = peak > 0 ? (logSpec ? logSpec.scale : niceScale ? scale : peak) : 0;
  const yMidVal = peak > 0 ? (logSpec ? logSpec.midVal : yLabelVal / 2) : 0;
  const yPeak = peak > 0 ? (logSpec || niceScale ? padTop : baseline - (peak / scale) * plotH) : padTop;
  const yHalf = peak > 0
    ? (logSpec
      ? (logSpec.midVal > 0 ? baseline - logSpec.midNorm * plotH : null)
      : (niceScale ? padTop + plotH * 0.5 : baseline - ((peak * 0.5) / scale) * plotH))
    : baseline - plotH * 0.5;
  const tickFmt = niceScale ? (v => formatNiceTick(v, niceScale)) : formatValue;

  const wrap = svg.parentElement;
  const ctrl = wrap ? ensureController(wrap, svg) : null;
  const prevN = ctrl?.state?.n ?? -1;
  const logSig = logSpec ? `log:${logSpec.u}` : "lin";
  const dataSig = `${idPrefix}|${mode}|${logSig}|${n}|${W}|${H}|${padTop}|${baseline}|${scale}|${String(smooth)}|${active.map(sr => `${sr.key}:${sr.color}:${sr.vals.join(",")}`).join(";")}`;
  const focusSig = mode === "overlay" ? active.map(sr => (sr.focused ? "2" : sr.dimmed ? "1" : "0")).join("") : "";

  // Let an identical in-flight morph finish without restarting ease-out.
  if (ctrl?.anim && ctrl.anim.kind === "spline" && ctrl.anim.dataSig === dataSig && ctrl.anim.focusSig === focusSig) {
    const running = ctrl.anim;
    const pre = computeCanonicalHover(running.toModel, active);
    ctrl.state = {
      hoverMode: "crosshair", n, xs, W, H, padTop, baseline,
      hoverSeries: pre.hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
    };
    syncCtrlHover(ctrl, wrap, svg, prevN, n);
    if (ctrl.hoverIdx >= 0 && ctrl.dotByKey?.size) running.paint(running.lastE);
    updateYLabels(ctrl, showYLabels, yLabelVal, yMidVal, yPeak, yHalf, H, tickFmt, duration, unitKey);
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
    fromModel = prevAnim.snapshot();
  }

  let hoverSeries = null;
  let skippedRebuild = false;

  if (!wasAnimating && ctrl) {
    if (mode === "overlay" && ctrl.overlayCache?.sig === dataSig) {
      skippedRebuild = true;
      hoverSeries = [];
      const modelByKey = new Map((ctrl.lastModel?.series || []).map(sm => [sm.key, sm]));
      for (const sr of active) {
        const rec = ctrl.overlayCache.byKey.get(sr.key);
        if (!rec) { skippedRebuild = false; hoverSeries = null; break; }
        const areaOp = sr.focused ? 1 : sr.dimmed ? 0.12 : (logSpec ? 0.36 : 0.56);
        const strokeOp = sr.focused ? 1 : sr.dimmed ? 0.18 : 0.90;
        const strokeW = sr.focused ? 2.1 : sr.dimmed ? 1.1 : 1.6;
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
    const toModel = buildModel(mode, n, W, H, padTop, baseline, plotH, xs, scale, peak, active, logSpec);
    const pre = computeCanonicalHover(toModel, active);
    hoverSeries = pre.hoverSeries;

    if (ctrl) {
      ctrl.state = {
        hoverMode: "crosshair", n, xs, W, H, padTop, baseline,
        hoverSeries: pre.hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
      };
      syncCtrlHover(ctrl, wrap, svg, prevN, n);
    }

    const canAnimate = !!(
      ctrl
      && fromModel
      && fromModel.kind === "spline"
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
      hoverMode: "crosshair", n, xs, W, H, padTop, baseline,
      hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
    };
    syncCtrlHover(ctrl, wrap, svg, prevN, n);
  }

  if (ctrl) {
    updateYLabels(ctrl, showYLabels, yLabelVal, yMidVal, yPeak, yHalf, H, tickFmt, duration, unitKey);
  }

  return { peak, scale };
}

function roundedTopRectPath(x, y, w, h, r) {
  if (w <= 0 || h <= 0) return "";
  const cr = Math.max(0, Math.min(r, w * 0.5, h));
  if (cr < 0.15) {
    return `M${f2(x)} ${f2(y)}H${f2(x + w)}V${f2(y + h)}H${f2(x)}Z`;
  }
  return `M${f2(x)} ${f2(y + h)}V${f2(y + cr)}Q${f2(x)} ${f2(y)} ${f2(x + cr)} ${f2(y)}H${f2(x + w - cr)}Q${f2(x + w)} ${f2(y)} ${f2(x + w)} ${f2(y + cr)}V${f2(y + h)}Z`;
}

function capHighlightPath(x, yTop, yBot, barW, r) {
  const segH = yBot - yTop;
  if (segH <= 0.02 || barW <= 0) return "";
  const inset = Math.min(barW * 0.25, Math.max(0.5, r * 0.65));
  const y = yTop + Math.min(0.55, segH * 0.5);
  return `M${f2(x + inset)} ${f2(y)}H${f2(x + barW - inset)}`;
}

function sampleBarsAt(vals, nB) {
  const nA = vals.length;
  if (nA === 0 || nB === 0) return new Array(nB).fill(0);
  if (nA === 1) return new Array(nB).fill(vals[0]);
  const out = new Array(nB);
  for (let j = 0; j < nB; j++) {
    const u = ((j + 0.5) / nB) * nA - 0.5;
    if (u <= 0) out[j] = vals[0];
    else if (u >= nA - 1) out[j] = vals[nA - 1];
    else {
      const lo = Math.floor(u);
      const frac = u - lo;
      out[j] = vals[lo] + (vals[lo + 1] - vals[lo]) * frac;
    }
  }
  return out;
}

function layoutBarColumns(n, W, padTop, baseline, plotH, valsBySeries, opsBySeries, topA = null, topB = null) {
  const K = valsBySeries.length;
  const isMorph = topA !== null;
  const bodyD = new Array(K).fill("");
  const capD = isMorph ? null : new Array(K).fill("");
  const stayCapD = isMorph ? new Array(K).fill("") : null;
  const enterCapD = isMorph ? new Array(K).fill("") : null;
  const exitCapD = isMorph ? new Array(K).fill("") : null;
  if (n === 0 || K === 0) return { bodyD, capD, stayCapD, enterCapD, exitCapD };

  const slotW = W / n;
  const gap = Math.min(4, Math.max(1.5, slotW * 0.22));
  const barW = Math.max(1, slotW - gap);
  const rMax = Math.min(2.5, barW * 0.35);
  const segGap = 1.2;

  for (let i = 0; i < n; i++) {
    const x = i * slotW + gap * 0.5;
    let totalH = 0;
    let topVis = -1;
    for (let k = 0; k < K; k++) {
      if (opsBySeries && opsBySeries[k] <= 1e-4) continue;
      const rh = Math.max(0, valsBySeries[k][i]) * plotH;
      if (rh > BAR_MIN_PX) {
        totalH += rh;
        topVis = k;
      }
    }
    if (topVis < 0) continue;

    let cumH = 0;
    let belowH = 0;
    for (let k = 0; k < K; k++) {
      if (opsBySeries && opsBySeries[k] <= 1e-4) continue;
      const rawH = Math.max(0, valsBySeries[k][i]) * plotH;
      if (rawH <= BAR_MIN_PX) continue;
      const gBot = belowH > 0 ? Math.min(segGap, rawH * 0.35, belowH * 0.5) : 0;
      const yBot = baseline - cumH - gBot;
      const yTop = Math.max(padTop, baseline - (cumH + rawH));
      const segH = yBot - yTop;
      const aboveH = Math.max(0, totalH - (cumH + rawH));
      if (segH > 0) {
        const capR = Math.min(rMax, segH * 0.5);
        const r = aboveH <= BAR_MIN_PX ? capR : aboveH < 4 ? capR * (1 - aboveH / 4) : 0;
        bodyD[k] += roundedTopRectPath(x, yTop, barW, segH, r);
        if (isMorph) {
          const wasTop = topA[i] === k;
          const willTop = topB[i] === k;
          if (wasTop && willTop) stayCapD[k] += capHighlightPath(x, yTop, yBot, barW, r);
          else if (!wasTop && willTop) enterCapD[k] += capHighlightPath(x, yTop, yBot, barW, r);
          else if (wasTop && !willTop) exitCapD[k] += capHighlightPath(x, yTop, yBot, barW, r);
        } else if (k === topVis) {
          capD[k] += capHighlightPath(x, yTop, yBot, barW, r);
        }
      }
      cumH += rawH;
      belowH = rawH;
    }
  }
  return { bodyD, capD, stayCapD, enterCapD, exitCapD };
}

function barTrendPaths(n, W, padTop, baseline, plotH, valsBySeries, opsBySeries) {
  const K = valsBySeries.length;
  if (n < 2 || K === 0) return { stroke: "", area: "" };
  const totals = new Array(n).fill(0);
  let peak = 0;
  for (let i = 0; i < n; i++) {
    let sum = 0;
    for (let k = 0; k < K; k++) {
      const op = opsBySeries ? opsBySeries[k] : 1;
      if (op <= 1e-4) continue;
      sum += op * Math.max(0, valsBySeries[k][i]);
    }
    totals[i] = sum;
    if (sum > peak) peak = sum;
  }
  if (peak <= 0.002) return { stroke: "", area: "" };
  const sm = smoothSeries(totals, "wide");
  const runs = activeRuns(sm, 0.0015);
  if (!runs.length) return { stroke: "", area: "" };
  const xs = new Array(n);
  const ys = new Array(n);
  for (let i = 0; i < n; i++) {
    xs[i] = ((i + 0.5) / n) * W;
    ys[i] = Math.max(padTop, baseline - sm[i] * plotH);
  }
  const ms = monotoneTangents(xs, ys);
  const segs = monotoneSegments(xs, ys, ms);
  return {
    stroke: strokeFromRuns(xs, ys, segs, runs),
    area: areaFromRuns(xs, runs, null, null, ys, segs, baseline),
  };
}

function buildBarModel(n, W, H, padTop, baseline, plotH, scale, peak, active, trend = true) {
  return {
    kind: "bar",
    n, W, H, padTop, baseline, plotH, scale, peak, trend: !!trend,
    series: active.map(sr => ({
      key: sr.key,
      label: sr.label,
      color: sr.color,
      normVals: sr.vals.map(v => Math.max(0, v / scale)),
      opacity: 1,
    })),
  };
}

function commitBarCanonical(svg, ctrl, idPrefix, model, dataSig, yPeak, yHalf) {
  const { n, W, padTop, baseline, plotH, series, trend } = model;
  svg.classList.remove("spline-morphing");
  if (ctrl) {
    ctrl.overlayCache = null;
    ctrl.stackedCache = null;
    ctrl.barCache = null;
  }

  const defs = s("defs");
  const grid = makeGrid(W, yPeak, yHalf, baseline);
  const trendGroup = s("g", { class: "bar-trend" });
  const bodyGroup = s("g", { class: "bar-bodies" });
  const capGroup = s("g", { class: "bar-caps" });

  const normSeries = series.map(sr => sr.normVals);
  const { bodyD, capD } = layoutBarColumns(n, W, padTop, baseline, plotH, normSeries, null, null, null);

  if (trend) {
    const { stroke, area } = barTrendPaths(n, W, padTop, baseline, plotH, normSeries, null);
    if (area || stroke) {
      const veilId = `${idPrefix}-bv`;
      defs.append(makeGrad(veilId, padTop, baseline, "var(--brand)", 0.14, 0.01));
      if (area) trendGroup.append(s("path", { d: area, fill: `url(#${veilId})` }));
      if (stroke) trendGroup.append(makeStrokePath("var(--brand)", 0.55, 1.35, stroke));
    }
  }

  series.forEach((sr, idx) => {
    const gradId = `${idPrefix}-b-${idx}`;
    defs.append(makeGrad(gradId, padTop, baseline, sr.color, 0.88, 0.50));
    if (bodyD[idx]) bodyGroup.append(s("path", { d: bodyD[idx], fill: `url(#${gradId})` }));
    if (capD[idx]) capGroup.append(makeStrokePath(sr.color, 0.88, 1.15, capD[idx]));
  });

  fill(svg, defs, grid, trendGroup, bodyGroup, capGroup);
  if (ctrl) {
    ctrl.lastModel = model;
    ctrl.barCache = { sig: dataSig };
  }
}

function buildBarMorphPlan(from, to) {
  const fromEmpty = from.series.length === 0 || from.n === 0;
  const toEmpty = to.series.length === 0 || to.n === 0;
  const m = toEmpty ? from.n : to.n;
  const zeros = new Array(m).fill(0);

  const sampleFrom = sr => {
    if (fromEmpty || m === 0) return zeros;
    return from.n === m ? sr.normVals : sampleBarsAt(sr.normVals, m);
  };
  const sampleTo = sr => (toEmpty || m === 0 ? zeros : sr.normVals);

  const fromByKey = new Map(from.series.map(sr => [sr.key, sr]));
  const toByKey = new Map(to.series.map(sr => [sr.key, sr]));
  const keys = to.series.map(sr => sr.key);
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

  const items = keys.map(key => {
    const sf = fromByKey.get(key) || null;
    const st = toByKey.get(key) || null;
    const ref = st || sf;
    return {
      key,
      label: ref.label,
      color: ref.color,
      fromColor: sf ? sf.color : st.color,
      toColor: st ? st.color : sf.color,
      colorApplied: false,
      valsA: sf ? sampleFrom(sf) : zeros,
      valsB: st ? sampleTo(st) : zeros,
      fromOp: sf ? sf.opacity : 0,
      toOp: st ? st.opacity : 0,
      stops: null,
      bodyPath: null,
      capPaths: [],
      stayCapPath: null,
      enterCapPath: null,
      exitCapPath: null,
    };
  });

  const { plotH } = to;
  const topA = new Array(m).fill(-1);
  const topB = new Array(m).fill(-1);
  for (let i = 0; i < m; i++) {
    for (let k = items.length - 1; k >= 0; k--) {
      if (items[k].fromOp > 1e-4 && items[k].valsA[i] * plotH > BAR_MIN_PX) { topA[i] = k; break; }
    }
    for (let k = items.length - 1; k >= 0; k--) {
      if (items[k].toOp > 1e-4 && items[k].valsB[i] * plotH > BAR_MIN_PX) { topB[i] = k; break; }
    }
  }

  for (let k = 0; k < items.length; k++) {
    let hasStay = false;
    let hasEnter = false;
    let hasExit = false;
    for (let i = 0; i < m; i++) {
      const a = topA[i] === k;
      const b = topB[i] === k;
      if (a && b) hasStay = true;
      else if (!a && b) hasEnter = true;
      else if (a && !b) hasExit = true;
    }
    items[k].hasStay = hasStay;
    items[k].hasEnter = hasEnter;
    items[k].hasExit = hasExit;
  }

  return { m, items, topA, topB };
}

function snapshotBarModel(anim) {
  const e = anim.lastE;
  const { m, W, H, padTop, baseline, plotH } = anim;
  const series = [];
  for (const it of anim.items) {
    const opacity = it.fromOp + (it.toOp - it.fromOp) * e;
    const normVals = new Array(m);
    let anyPos = false;
    for (let j = 0; j < m; j++) {
      const v = Math.max(0, it.valsA[j] + (it.valsB[j] - it.valsA[j]) * e);
      normVals[j] = v;
      if (v > ACTIVE_EPS) anyPos = true;
    }
    if (!anyPos && opacity < 1e-4) continue;
    series.push({
      key: it.key,
      label: it.label,
      color: it.colorApplied ? it.toColor : it.fromColor,
      normVals,
      opacity,
    });
  }
  return {
    kind: "bar",
    n: m, W, H, padTop, baseline, plotH,
    scale: anim.toModel.scale,
    peak: series.length ? Math.max(anim.toModel.peak, 1e-9) : 0,
    trend: anim.toModel.trend,
    series,
  };
}

function startBarMorph(svg, ctrl, idPrefix, fromModel, toModel, dataSig, yPeak, yHalf, duration) {
  ensureVisListener();
  const plan = buildBarMorphPlan(fromModel, toModel);
  const { W, H, padTop, baseline, plotH, trend } = toModel;

  const defs = s("defs");
  const grid = makeGrid(W, yPeak, yHalf, baseline);
  const trendGroup = s("g", { class: "bar-trend" });
  const bodyGroup = s("g", { class: "bar-bodies" });
  const capGroup = s("g", { class: "bar-caps" });
  let trendArea = null;
  let trendLine = null;
  if (trend) {
    const veilId = `${idPrefix}-bvm`;
    defs.append(makeGrad(veilId, padTop, baseline, "var(--brand)", 0.14, 0.01));
    trendArea = s("path", { d: "", fill: `url(#${veilId})` });
    trendLine = makeStrokePath("var(--brand)", 0.55, 1.35);
    trendGroup.append(trendArea, trendLine);
  }

  plan.items.forEach((it, idx) => {
    const gradId = `${idPrefix}-bm-${idx}`;
    const grad = makeGrad(gradId, padTop, baseline, it.fromColor, 0.88, 0.50);
    it.stops = [...grad.children];
    defs.append(grad);
    it.bodyPath = s("path", { d: "", fill: `url(#${gradId})`, style: { opacity: it.fromOp } });
    bodyGroup.append(it.bodyPath);
    const addCap = op => {
      const p = makeStrokePath(it.fromColor, op, 1.15);
      capGroup.append(p);
      it.capPaths.push(p);
      return p;
    };
    if (it.hasStay) it.stayCapPath = addCap(0.88 * it.fromOp);
    if (it.hasExit) it.exitCapPath = addCap(0.88 * it.fromOp);
    if (it.hasEnter) it.enterCapPath = addCap(0);
  });

  ctrl.overlayCache = null;
  ctrl.stackedCache = null;
  ctrl.barCache = null;
  svg.classList.add("spline-morphing");
  fill(svg, defs, grid, trendGroup, bodyGroup, capGroup);

  const m = plan.m;
  const valsAtT = plan.items.map(() => new Array(m));
  const opsAtT = new Array(plan.items.length);

  let anim;
  const paintFrame = e => {
    anim.lastE = e;
    const fadeOut = 1 - e;
    for (let k = 0; k < plan.items.length; k++) {
      const it = plan.items[k];
      if (e > 0 && !it.colorApplied && it.fromColor !== it.toColor) {
        it.colorApplied = true;
        for (const p of it.capPaths) p.style.stroke = it.toColor;
        if (it.stops) for (const stEl of it.stops) stEl.style.stopColor = it.toColor;
      }
      const dstV = valsAtT[k];
      for (let j = 0; j < m; j++) {
        dstV[j] = Math.max(0, it.valsA[j] + (it.valsB[j] - it.valsA[j]) * e);
      }
      opsAtT[k] = it.fromOp + (it.toOp - it.fromOp) * e;
    }

    const { bodyD, stayCapD, enterCapD, exitCapD } = layoutBarColumns(
      m, W, padTop, baseline, plotH, valsAtT, opsAtT, plan.topA, plan.topB,
    );

    for (let k = 0; k < plan.items.length; k++) {
      const it = plan.items[k];
      const op = opsAtT[k];
      it.bodyPath.setAttribute("d", bodyD[k]);
      it.bodyPath.style.opacity = String(op);
      if (it.stayCapPath) {
        it.stayCapPath.setAttribute("d", stayCapD[k]);
        it.stayCapPath.style.strokeOpacity = String(0.88 * op);
      }
      if (it.exitCapPath) {
        it.exitCapPath.setAttribute("d", exitCapD[k]);
        it.exitCapPath.style.strokeOpacity = String(0.88 * it.fromOp * fadeOut);
      }
      if (it.enterCapPath) {
        it.enterCapPath.setAttribute("d", enterCapD[k]);
        it.enterCapPath.style.strokeOpacity = String(0.88 * it.toOp * e);
      }
    }
    if (trendLine) {
      const { stroke, area } = barTrendPaths(m, W, padTop, baseline, plotH, valsAtT, opsAtT);
      trendArea.setAttribute("d", area);
      trendLine.setAttribute("d", stroke);
    }
  };

  anim = {
    kind: "bar",
    W, H, padTop, baseline, plotH, m,
    items: plan.items,
    dataSig, focusSig: "", toModel, duration,
    lastE: 0,
    start: performance.now(),
    rafId: 0,
    paint: paintFrame,
    snapshot() { return snapshotBarModel(anim); },
    finish() {
      cancelAnimationFrame(anim.rafId);
      activeAnims.delete(anim);
      if (ctrl.anim === anim) ctrl.anim = null;
      if (svg.isConnected) {
        commitBarCanonical(svg, ctrl, idPrefix, toModel, dataSig, yPeak, yHalf);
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

export function renderBarChart(svg, opts) {
  const {
    idPrefix = "bar",
    count = 0,
    series = [],
    W = 600,
    H = 224,
    padTop = 12,
    padBottom = 4,
    niceScale = "req",
    headroom = 1.12,
    trend = true,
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
    .map(sr => ({
      ...sr,
      vals: Array.from({ length: n }, (_, i) => Math.max(0, Number(sr.values?.[i]) || 0)),
    }))
    .filter(sr => sr.vals.some(v => v > 0));

  let peak = 0;
  for (let i = 0; i < n; i++) {
    let sum = 0;
    for (const sr of active) sum += sr.vals[i];
    if (sum > peak) peak = sum;
  }

  const scale = peak > 0 ? (niceScale ? niceCeiling(peak, niceScale) : peak * headroom) : 1;
  const yLabelVal = peak > 0 ? (niceScale ? scale : peak) : 0;
  const yPeak = peak > 0 ? (niceScale ? padTop : baseline - (peak / scale) * plotH) : padTop;
  const yHalf = peak > 0 ? (niceScale ? padTop + plotH * 0.5 : baseline - ((peak * 0.5) / scale) * plotH) : baseline - plotH * 0.5;
  const yMidVal = peak > 0 ? yLabelVal / 2 : 0;
  const tickFmt = niceScale ? (v => formatNiceTick(v, niceScale)) : formatValue;

  const hoverSeries = active.map(sr => ({
    key: sr.key,
    label: sr.label,
    color: sr.color,
    vals: sr.vals,
    dotYs: null,
    dimmed: false,
    focused: false,
  }));

  const wrap = svg.parentElement;
  const ctrl = wrap ? ensureController(wrap, svg) : null;
  const prevN = ctrl?.state?.n ?? -1;
  const dataSig = `bar|${idPrefix}|${n}|${W}|${H}|${padTop}|${baseline}|${scale}|${active.map(sr => `${sr.key}:${sr.color}:${sr.vals.join(",")}`).join(";")}`;

  const nextState = {
    hoverMode: "beam", n, xs, W, H, padTop, baseline,
    hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
  };

  if (ctrl?.anim && ctrl.anim.kind === "bar" && ctrl.anim.dataSig === dataSig) {
    ctrl.state = nextState;
    syncCtrlHover(ctrl, wrap, svg, prevN, n);
    updateYLabels(ctrl, showYLabels, yLabelVal, yMidVal, yPeak, yHalf, H, tickFmt, duration, unitKey);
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
    fromModel = prevAnim.snapshot();
  }

  if (!wasAnimating && ctrl && ctrl.barCache?.sig === dataSig) {
    ctrl.state = nextState;
    syncCtrlHover(ctrl, wrap, svg, prevN, n);
    updateYLabels(ctrl, showYLabels, yLabelVal, yMidVal, yPeak, yHalf, H, tickFmt, duration, unitKey);
    return { peak, scale };
  }

  const toModel = buildBarModel(n, W, H, padTop, baseline, plotH, scale, peak, active, trend);
  if (ctrl) {
    ctrl.state = nextState;
    syncCtrlHover(ctrl, wrap, svg, prevN, n);
  }

  const canAnimate = !!(
    ctrl
    && fromModel
    && fromModel.kind === "bar"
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
    startBarMorph(svg, ctrl, idPrefix, fromModel, toModel, dataSig, yPeak, yHalf, duration);
  } else {
    commitBarCanonical(svg, ctrl, idPrefix, toModel, dataSig, yPeak, yHalf);
  }

  if (ctrl) {
    updateYLabels(ctrl, showYLabels, yLabelVal, yMidVal, yPeak, yHalf, H, tickFmt, duration, unitKey);
  }

  return { peak, scale };
}
