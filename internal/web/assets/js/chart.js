import { h, fill } from "./dom.js";
import { int, tok, usd, hm, ms, shortDate, tzAbbr, zonedParts, timeFormatSig } from "./fmt.js";
import { renderBarChart } from "./spline.js";

// Colors are CSS variables, so a theme switch restyles without a redraw.
const SHADES = {
  claude: ["var(--claude)", "var(--claude-2)", "var(--claude-3)"],
  codex: ["var(--codex)", "var(--codex-2)", "var(--codex-3)"],
  grok: ["var(--grok)", "var(--grok-2)", "var(--grok-3)"],
  api: ["var(--api)", "var(--api-2)", "var(--api-3)"],
  local: ["var(--local)", "var(--local-2)", "var(--local-3)"],
};
const REJECTED = ["rejected", "var(--rejected)"];
const FAILED = "var(--bad)";
const SPAN_ORDER = { "1h": 0, "6h": 1, "24h": 2, "7d": 3, "30d": 4 };

const reducedMQ = typeof window !== "undefined" && typeof window.matchMedia === "function"
  ? window.matchMedia("(prefers-reduced-motion: reduce)")
  : null;

const axisState = new WeakMap();
const stripState = new WeakMap();
const actSpan = new WeakMap();
const legendState = new WeakMap();

export function palette(ups) {
  const seen = {};
  const out = new Map();
  for (const u of ups) {
    const i = (seen[u.el] = (seen[u.el] ?? -1) + 1);
    const shades = SHADES[u.el] || SHADES.api;
    out.set(u.name, shades[i % shades.length]);
  }
  return out;
}

export function elementShade(el, idx = 0) {
  const shades = SHADES[el] || SHADES.api;
  return shades[idx % shades.length];
}

// Keys match the ledger's event counts.
const EVENTS = [
  ["overloaded", "var(--bad)", "529, 503, capacity errors"],
  ["quota", "var(--warn)", "429, usage limit"],
  ["policy", "var(--accent)", "refusals, content filters, client gate"],
  ["saturated", "var(--info)", "every account cooling"],
];

const UNIT_LABEL = { "1h": "3m", "6h": "10m", "24h": "30m", "7d": "3h", "30d": "day" };

function unitFor(span, bucketMS) {
  if (bucketMS) {
    if (bucketMS >= 86400e3) return "day";
    if (bucketMS >= 3600e3) return `${Math.round(bucketMS / 3600e3)}h`;
    if (bucketMS > 60e3) return `${Math.round(bucketMS / 60e3)}m`;
    return "min";
  }
  return UNIT_LABEL[span] || "min";
}

function serverDay(t) {
  const p = zonedParts(t);
  return p ? `${String(p.y).padStart(4, "0")}-${String(p.mo + 1).padStart(2, "0")}-${String(p.d).padStart(2, "0")}` : "—";
}

export function bucketLabel(t, bucketMS) {
  if (bucketMS >= 86400e3) return serverDay(t);
  const abbr = tzAbbr(t);
  const suf = abbr ? ` ${abbr}` : "";
  if (bucketMS >= 3600e3) return `${shortDate(t)} ${hm(t)}${suf}`;
  if (bucketMS > 60e3) return `${hm(t)}–${hm(ms(t) + bucketMS)}${suf}`;
  return `${hm(t)}${suf}`;
}

const tsOf = b => (b && typeof b === "object" ? b.t : b);

export function spanDir(prevSpan, nextSpan) {
  if (!prevSpan || !nextSpan || prevSpan === nextSpan) return 0;
  const a = SPAN_ORDER[prevSpan];
  const b = SPAN_ORDER[nextSpan];
  if (a == null || b == null || a === b) return 0;
  return b > a ? 1 : -1;
}

export function axisTicks(span, buckets) {
  switch (span) {
    case "1h": return ["−60m", "−45m", "−30m", "−15m", "now"];
    case "6h": return ["−6h", "−4h", "−2h", "now"];
    case "24h": return ["−24h", "−18h", "−12h", "−6h", "now"];
    case "7d": {
      const n = buckets.length;
      if (n < 4) return ["−7d", "now"];
      return [0, Math.floor(n / 4), Math.floor(n / 2), Math.floor((3 * n) / 4)]
        .map(i => shortDate(tsOf(buckets[i]))).concat("now");
    }
    case "30d": return ["−30d", "−20d", "−10d", "today"];
    default: return ["−60m", "−45m", "−30m", "−15m", "now"];
  }
}

export function renderAxisTicks(el, ticks, dir = 0) {
  if (!el) return;
  const list = Array.isArray(ticks) ? ticks : [];
  const sig = list.join("|");
  const prev = axisState.get(el);
  if (prev && prev.sig === sig) return;
  const hadTicks = !!(prev && prev.sig);
  axisState.set(el, { sig });
  fill(el, list.map(t => h("span", t)));
  el.classList.remove("axis-in-wider", "axis-in-narrower");
  if (hadTicks && list.length && dir !== 0 && !reducedMQ?.matches && typeof document !== "undefined" && !document.hidden) {
    void el.offsetWidth;
    el.classList.add(dir > 0 ? "axis-in-wider" : "axis-in-narrower");
  }
}

const evOf = (m, k) => m?.events?.[k] || 0;

function metricValue(m, name, metric) {
  if (metric === "tok") return m.tokens_by_upstream?.[name] || 0;
  if (metric === "$") return m.cost_by_upstream?.[name] || 0;
  return m.attempts?.[name] || 0;
}

export function formatMetric(metric, v) {
  if (metric === "tok") return tok(v);
  if (metric === "$") return usd(v);
  return int(v);
}

// buckets are oldest first. drawActivity returns { peak, unit, formattedPeak }.
export function drawActivity(svg, strip, axisEl, activity, colors, metric = "req", opts = {}) {
  const span = activity?.span || "1h";
  const bucketMS = activity?.bucket_ms || 180e3;
  const buckets = activity?.buckets || [];
  const prevSpan = actSpan.get(svg);
  const dir = spanDir(prevSpan, span);
  actSpan.set(svg, span);

  const series = [...colors].map(([name, color]) => ({
    key: name,
    label: name,
    color,
    values: buckets.map(m => metricValue(m, name, metric)),
  }));
  if (metric === "req" && buckets.some(m => m.rejected)) {
    series.push({
      key: REJECTED[0],
      label: REJECTED[0],
      color: REJECTED[1],
      values: buckets.map(m => m.rejected || 0),
    });
  }

  const fmt = v => formatMetric(metric, v);
  const stripSpecs = buckets.map(m => {
    const leadEv = EVENTS.reduce((best, [k]) => (evOf(m, k) > (best ? evOf(m, best) : 0) ? k : best), "");
    const lead = leadEv || (m.failed ? "failed" : "");
    const desc = [];
    if (m.failed) desc.push(`failed ${m.failed}`);
    for (const [k] of EVENTS) {
      const n = evOf(m, k);
      if (n) desc.push(`${k} ${n}`);
    }
    return {
      lead,
      title: `${bucketLabel(tsOf(m), bucketMS)} · ${desc.length ? desc.join(" · ") : "no events"}`,
    };
  });
  const stripSig = `${timeFormatSig()}|${buckets.length}|${stripSpecs.map(it => `${it.lead}:${it.title}`).join("\0")}`;
  let st = strip ? stripState.get(strip) : null;
  if (strip && (!st || st.sig !== stripSig || (buckets.length > 0 && !st.nodes[0]?.isConnected))) {
    const spanChanged = !!(st && (st.count !== buckets.length || (st.span && st.span !== span)));
    const nodes = stripSpecs.map(it => h("i", { class: it.lead || null, title: it.title }));
    fill(strip, nodes);
    strip.classList.remove("strip-swap");
    if (spanChanged && !reducedMQ?.matches && typeof document !== "undefined" && !document.hidden) {
      void strip.offsetWidth;
      strip.classList.add("strip-swap");
    }
    st = { sig: stripSig, span, count: buckets.length, nodes, activeCell: -1 };
    stripState.set(strip, st);
  }

  const niceKind = metric === "$" ? "cost" : metric === "tok" ? "tok" : "req";
  const { peak } = renderBarChart(svg, {
    idPrefix: "act",
    count: buckets.length,
    series,
    W: 600,
    H: 224,
    padTop: 12,
    padBottom: 4,
    niceScale: niceKind,
    duration: opts.duration ?? 360,
    unitKey: metric,
    formatValue: fmt,
    formatBucket: idx => bucketLabel(tsOf(buckets[idx]), bucketMS),
    formatExtra: idx => {
      const m = buckets[idx];
      if (!m) return null;
      const parts = [];
      if (m.failed) parts.push(h("span.bad", `${int(m.failed)} failed`));
      for (const [k, color] of EVENTS) {
        const n = evOf(m, k);
        if (n) parts.push(h("span", { style: { color } }, `${int(n)} ${k}`));
      }
      if (!parts.length) return null;
      const out = [];
      parts.forEach((p, i) => {
        if (i) out.push(" · ");
        out.push(p);
      });
      return out;
    },
    emptyHoverText: metric === "tok" ? "no tokens" : metric === "$" ? "no cost" : "no attempts",
    showYLabels: true,
    onHover: idx => {
      const cur = strip ? stripState.get(strip) : null;
      if (!cur) return;
      if (cur.activeCell >= 0 && cur.nodes[cur.activeCell]) cur.nodes[cur.activeCell].classList.remove("active");
      cur.activeCell = idx;
      if (idx >= 0 && cur.nodes[idx]) cur.nodes[idx].classList.add("active");
    },
  });

  const metricName = metric === "tok" ? "tokens" : metric === "$" ? "API-equivalent cost" : "attempts";
  svg.setAttribute("aria-label", `Activity (${metricName}) over the last ${span}`);
  renderAxisTicks(axisEl, axisTicks(span, buckets), dir);
  return { peak, unit: unitFor(span, bucketMS), formattedPeak: fmt(peak) };
}

const KINDS = [["claude", "claude"], ["codex", "codex"], ["grok", "grok"], ["api", "API"], ["local", "local"]];

export function legend(el, ups, buckets, metric = "req") {
  if (!el) return;
  const present = new Set(ups.map(u => u.el));
  const kinds = KINDS.filter(([k]) => present.has(k));
  const hasRej = metric === "req" && buckets.some(m => m.rejected);
  const hasFail = buckets.some(m => m.failed);
  const evs = EVENTS.filter(([k]) => buckets.some(m => evOf(m, k)));
  const sig = `${kinds.map(([k]) => k).join(",")}|${hasRej ? 1 : 0}|${hasFail ? 1 : 0}|${evs.map(([k]) => k).join(",")}`;
  if (legendState.get(el) === sig) return;
  legendState.set(el, sig);
  fill(el,
    kinds.map(([k, label]) => h("span", h("i", { style: { background: `var(--${k})` } }), label)),
    hasRej ? h("span", h("i", { style: { background: REJECTED[1] } }), REJECTED[0]) : null,
    hasFail ? h("span", h("i", { style: { background: FAILED, height: "3px", verticalAlign: "2px" } }), "failed") : null,
    evs.map(([k, color, title]) => h("span", { title }, h("i", { style: { background: color } }), k)));
}
