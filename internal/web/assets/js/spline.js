import { h, s, fill } from "./dom.js";

const f2 = n => (Math.abs(n) < 1e-6 ? "0" : n.toFixed(2));

// Fritsch-Carlson monotone cubic Hermite slopes; never overshoots extrema or dips below zero.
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
      // Fritsch-Butland weighted harmonic mean for non-uniform spacing.
      const w1 = 2 * dx[i] + dx[i - 1];
      const w2 = dx[i] + 2 * dx[i - 1];
      m[i] = (w1 + w2) / (w1 / d[i - 1] + w2 / d[i]);
    }
  }

  // Fritsch-Carlson circle clamp (a^2 + b^2 <= 9) guarantees monotonicity.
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

// Symmetric mass-preserving binomial filter (reflective ends); linearity keeps stacked curves non-crossing.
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

// Sum per-series values and tangents so Hermite linearity keeps stacked layers non-crossing.
function buildStackedCurves(xs, valueSeries) {
  const n = xs.length;
  const cumY = new Array(n).fill(0);
  const cumM = new Array(n).fill(0);
  const layers = [];
  for (const raw of valueSeries) {
    const vals = raw.map(v => Math.max(0, Number(v) || 0));
    const m = monotoneTangents(xs, vals);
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

// Contiguous spans with positive segments; skips flat zero stretches so baselines stay unstroked.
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

// Shared fixed-position floating tooltip clamped inside the viewport so it
// never clips against bounded containers or induces horizontal scrollbars.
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

// Per-container hover state so 10s polls refresh data without duplicating
// pointer listeners or losing hover tracking.
const controllers = new WeakMap();

function ensureController(wrap, svg) {
  let c = controllers.get(wrap);
  if (c) return c;
  wrap.classList.add("spline-wrap");
  const yLabels = h("div.spline-ylabels", { "aria-hidden": "true" });
  const crosshair = h("div.spline-crosshair", { hidden: true, "aria-hidden": "true" });
  const dots = h("div.spline-dots", { hidden: true, "aria-hidden": "true" });
  wrap.append(yLabels, crosshair, dots);

  c = { wrap, svg, yLabels, crosshair, dots, state: null, hoverIdx: -1, lastClientX: 0, lastClientY: 0, touchPinned: false, isTouch: false };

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
    const rows = [];
    let total = 0;
    for (const item of st.hoverSeries) {
      const val = item.vals[idx] || 0;
      if (val <= 0) continue;
      total += val;
      const yVal = item.dotYs[idx];
      const yPct = (yVal / st.H) * 100;
      dotNodes.push(h("i.spline-dot", {
        class: item.dimmed ? "dim" : item.focused ? "focus" : null,
        style: {
          left: `${xPct.toFixed(3)}%`,
          top: `${yPct.toFixed(3)}%`,
          background: item.color,
        },
      }));
      rows.push({
        label: item.label,
        color: item.color,
        val,
        dimmed: item.dimmed,
        focused: item.focused,
      });
    }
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
  c.renderHover = renderHover;
  c.clearHover = clearHover;

  controllers.set(wrap, c);
  return c;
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

  // Peak uses exact unsmoothed bucket values so header readouts and gridlines
  // remain truthful; headroom (~12%) keeps the tallest wave clear of the ceiling.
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

  const hoverSeries = [];
  let patchedOverlay = false;

  if (mode === "overlay" && ctrl?.overlayCache) {
    const overlaySig = `${idPrefix}|${n}|${W}|${H}|${scale}|${active.map(sr => `${sr.key}:${sr.color}:${sr.vals.join(",")}`).join(";")}`;
    if (ctrl.overlayCache.sig === overlaySig) {
      patchedOverlay = true;
      for (const sr of active) {
        const rec = ctrl.overlayCache.byKey.get(sr.key);
        if (!rec) { patchedOverlay = false; hoverSeries.length = 0; break; }
        const areaOp = sr.focused ? 1 : sr.dimmed ? 0.12 : 0.56;
        const strokeOp = sr.focused ? 1 : sr.dimmed ? 0.18 : 0.88;
        const strokeW = sr.focused ? 2.1 : sr.dimmed ? 1.2 : 1.65;
        if (rec.areaPath) rec.areaPath.style.opacity = String(areaOp);
        if (rec.strokePath) {
          rec.strokePath.style.strokeOpacity = String(strokeOp);
          rec.strokePath.setAttribute("stroke-width", String(strokeW));
        }
        hoverSeries.push({ label: sr.label, color: sr.color, vals: sr.vals, dotYs: rec.ys, dimmed: !!sr.dimmed, focused: !!sr.focused });
      }
    }
  }

  if (!patchedOverlay) {
    if (ctrl) ctrl.overlayCache = null;
    const defs = s("defs");
    const grid = s("g", { class: "spline-grid" });
    grid.append(
      s("line", { x1: 0, x2: W, y1: f2(yPeak), y2: f2(yPeak), style: { stroke: "var(--grid)" }, "stroke-dasharray": "2 3", "vector-effect": "non-scaling-stroke" }),
      s("line", { x1: 0, x2: W, y1: f2(yHalf), y2: f2(yHalf), style: { stroke: "var(--grid)" }, "stroke-dasharray": "2 3", "vector-effect": "non-scaling-stroke" }),
      s("line", { x1: 0, x2: W, y1: f2(baseline), y2: f2(baseline), style: { stroke: "var(--rule)" }, "vector-effect": "non-scaling-stroke" }),
    );

    const areaGroup = s("g", { class: "spline-areas" });
    const innerStrokeGroup = s("g", { class: "spline-strokes-inner" });
    const strokeGroup = s("g", { class: "spline-strokes" });

    if (mode === "stacked") {
      const layers = buildStackedCurves(xs, active.map(sr => sr.plotVals));
      const toY = v => baseline - (v / scale) * plotH;
      const toM = m => -(m / scale) * plotH;

      const topLayer = new Array(Math.max(1, n - 1)).fill(-1);
      if (n === 1) {
        for (let k = layers.length - 1; k >= 0; k--) {
          if (layers[k].vals[0] > 0) { topLayer[0] = k; break; }
        }
      } else {
        for (let i = 0; i < n - 1; i++) {
          for (let k = layers.length - 1; k >= 0; k--) {
            if (layers[k].vals[i] > 0 || layers[k].vals[i + 1] > 0) {
              topLayer[i] = k;
              break;
            }
          }
        }
      }

      layers.forEach((layer, idx) => {
        const sr = active[idx];
        const gradId = `${idPrefix}-g-${idx}`;
        defs.append(s("linearGradient", {
          id: gradId,
          gradientUnits: "userSpaceOnUse",
          x1: 0, y1: f2(padTop), x2: 0, y2: f2(baseline),
        },
          s("stop", { offset: "0%", style: { stopColor: sr.color, stopOpacity: 0.34 } }),
          s("stop", { offset: "100%", style: { stopColor: sr.color, stopOpacity: 0.08 } })));

        const loY = layer.loY.map(toY);
        const loM = layer.loM.map(toM);
        const hiY = layer.hiY.map(toY);
        const hiM = layer.hiM.map(toM);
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
        // Preserve exact unsmoothed bucket values in hover readouts while
        // snapping the dot onto the rendered wave.
        hoverSeries.push({ label: sr.label, color: sr.color, vals: sr.vals, dotYs: hiY, dimmed: false, focused: false });
      });
    } else {
      // Draw highest-ranked series last (on top) with stable DOM order so
      // focusing/dimming animates opacity cleanly in place.
      const ordered = active
        .map((sr, origIdx) => ({ sr, origIdx }))
        .sort((a, b) => b.origIdx - a.origIdx);

      const byKey = new Map();
      for (const { sr, origIdx } of ordered) {
        const gradId = `${idPrefix}-g-${origIdx}`;
        const areaOp = sr.focused ? 1 : sr.dimmed ? 0.12 : 0.56;
        const strokeOp = sr.focused ? 1 : sr.dimmed ? 0.18 : 0.88;
        const strokeW = sr.focused ? 2.1 : sr.dimmed ? 1.2 : 1.65;

        defs.append(s("linearGradient", {
          id: gradId,
          gradientUnits: "userSpaceOnUse",
          x1: 0, y1: f2(padTop), x2: 0, y2: f2(baseline),
        },
          s("stop", { offset: "0%", style: { stopColor: sr.color, stopOpacity: 0.28 } }),
          s("stop", { offset: "100%", style: { stopColor: sr.color, stopOpacity: 0.025 } })));

        const ys = sr.plotVals.map(v => baseline - (v / scale) * plotH);
        const tangents = monotoneTangents(xs, ys);
        const { area, stroke } = bandPaths(xs, sr.plotVals, null, null, ys, tangents, baseline);
        const areaPath = area ? s("path", { d: area, fill: `url(#${gradId})`, style: { opacity: areaOp } }) : null;
        const strokePath = stroke ? s("path", {
          d: stroke,
          fill: "none",
          style: { stroke: sr.color, strokeOpacity: strokeOp },
          "stroke-width": strokeW,
          "stroke-linecap": "round",
          "stroke-linejoin": "round",
          "vector-effect": "non-scaling-stroke",
        }) : null;
        if (areaPath) areaGroup.append(areaPath);
        if (strokePath) strokeGroup.append(strokePath);
        byKey.set(sr.key, { areaPath, strokePath, ys });
        hoverSeries.push({ label: sr.label, color: sr.color, vals: sr.vals, dotYs: ys, dimmed: !!sr.dimmed, focused: !!sr.focused });
      }
      if (ctrl) {
        const overlaySig = `${idPrefix}|${n}|${W}|${H}|${scale}|${active.map(sr => `${sr.key}:${sr.color}:${sr.vals.join(",")}`).join(";")}`;
        ctrl.overlayCache = { sig: overlaySig, byKey };
      }
    }

    fill(svg, defs, grid, areaGroup, innerStrokeGroup, strokeGroup);
  }

  if (ctrl) {
    ctrl.state = {
      n, xs, W, H, padTop, baseline,
      hoverSeries, formatValue, formatBucket, formatExtra, emptyHoverText, onHover,
    };
    if (showYLabels && peak > 0) {
      const topLbl = formatValue(peak);
      const midLbl = formatValue(peak / 2);
      fill(ctrl.yLabels,
        h("span.spline-ylab", { style: { top: `${((yPeak / H) * 100).toFixed(2)}%` } }, topLbl),
        midLbl !== topLbl && midLbl !== "0" && midLbl !== "$0"
          ? h("span.spline-ylab", { style: { top: `${((yHalf / H) * 100).toFixed(2)}%` } }, midLbl)
          : null);
    } else {
      fill(ctrl.yLabels, null);
    }
    if (ctrl.hoverIdx >= 0 && ctrl.hoverIdx < n && (wrap.matches(":hover") || ctrl.touchPinned)) {
      const r = svg.getBoundingClientRect();
      if (r.width > 0 && r.height > 0 && r.bottom > 0 && r.top < window.innerHeight) {
        ctrl.renderHover(ctrl.hoverIdx, ctrl.lastClientX, ctrl.lastClientY, ctrl.isTouch);
      } else {
        ctrl.clearHover();
      }
    } else if (ctrl.hoverIdx >= 0) {
      ctrl.clearHover();
    }
  }

  return { peak, scale };
}
