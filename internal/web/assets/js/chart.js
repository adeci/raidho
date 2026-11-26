import { h, fill } from "./dom.js";
import { int, tok, usd, hm, ms, day, shortDate } from "./fmt.js";
import { renderSplineChart } from "./spline.js";

// Colors are CSS variables, so a theme switch restyles without a redraw.
export const SHADES = {
  claude: ["var(--claude)", "var(--claude-2)", "var(--claude-3)"],
  codex: ["var(--codex)", "var(--codex-2)", "var(--codex-3)"],
  grok: ["var(--grok)", "var(--grok-2)", "var(--grok-3)"],
  api: ["var(--api)", "var(--api-2)", "var(--api-3)"],
  local: ["var(--local)", "var(--local-2)", "var(--local-3)"],
};
const REJECTED = ["rejected", "var(--rejected)"];
const FAILED = "var(--bad)";

// palette gives each {name, el} upstream a shade of its element's color.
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
  ["policy", "var(--accent)", "refusals, content filters"],
  ["saturated", "var(--info)", "every account cooling"],
];

const UNIT_LABEL = { "1h": "3m", "6h": "10m", "24h": "30m", "7d": "3h", "30d": "day" };

export function unitFor(span, bucketMS) {
  if (bucketMS) {
    if (bucketMS >= 86400e3) return "day";
    if (bucketMS >= 3600e3) return `${Math.round(bucketMS / 3600e3)}h`;
    if (bucketMS > 60e3) return `${Math.round(bucketMS / 60e3)}m`;
    return "min";
  }
  return UNIT_LABEL[span] || "min";
}

export function bucketLabel(t, bucketMS) {
  if (bucketMS >= 86400e3) return day(t);
  if (bucketMS >= 3600e3) return `${shortDate(t)} ${hm(t)}`;
  if (bucketMS > 60e3) return `${hm(t)}–${hm(ms(t) + bucketMS)}`;
  return hm(t);
}

const tsOf = b => (b && typeof b === "object" ? (b.t ?? b.start) : b);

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

const evOf = (m, k) => (m?.events ? m.events[k] : m?.[k]) || 0;

function metricValue(m, name, metric) {
  if (metric === "tok") return m.tokens_by_upstream?.[name] || 0;
  if (metric === "$") return m.cost_by_upstream?.[name] || 0;
  return m.attempts?.[name] ?? m.by_upstream?.[name] ?? 0;
}

export function formatMetric(metric, v) {
  if (metric === "tok") return tok(v);
  if (metric === "$") return usd(v);
  return int(v);
}

function addMap(dst, src) {
  if (!src) return;
  for (const [k, v] of Object.entries(src)) {
    const n = Number(v) || 0;
    if (n) dst[k] = (dst[k] || 0) + n;
  }
}

// rebinActivity visually aggregates 1h's 60×1m buckets into 20×3m buckets
// (preserving 100% accurate totals and exact 3-minute hover breakdowns) so the
// 1h spline reads as smooth waves instead of 60 narrow 1-minute needles.
export function rebinActivity(activity) {
  const span = activity?.span || "1h";
  const bucketMS = activity?.bucket_ms || 60e3;
  const raw = activity?.buckets || [];
  if (span !== "1h" || bucketMS !== 60e3 || raw.length < 3) {
    return { span, bucket_ms: bucketMS, buckets: raw };
  }
  const group = 3;
  const buckets = [];
  for (let i = 0; i < raw.length; i += group) {
    const slice = raw.slice(i, i + group);
    const attempts = {};
    const tokens_by_upstream = {};
    const cost_by_upstream = {};
    const events = {};
    let rejected = 0;
    let failed = 0;
    for (const m of slice) {
      addMap(attempts, m.attempts || m.by_upstream);
      addMap(tokens_by_upstream, m.tokens_by_upstream);
      addMap(cost_by_upstream, m.cost_by_upstream);
      rejected += m.rejected || 0;
      failed += m.failed || 0;
      for (const [k] of EVENTS) {
        const n = evOf(m, k);
        if (n) events[k] = (events[k] || 0) + n;
      }
    }
    buckets.push({
      t: tsOf(slice[0]),
      attempts,
      tokens_by_upstream,
      cost_by_upstream,
      rejected,
      failed,
      events,
    });
  }
  return { span, bucket_ms: bucketMS * group, buckets };
}

// buckets are oldest first. drawActivity returns { peak, unit, formattedPeak }.
export function drawActivity(svg, strip, axisEl, activity, colors, metric = "req") {
  const binned = rebinActivity(activity);
  const span = binned.span;
  const bucketMS = binned.bucket_ms;
  const buckets = binned.buckets;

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
  const stripNodes = buckets.map(m => {
    const leadEv = EVENTS.reduce((best, [k]) => (evOf(m, k) > (best ? evOf(m, best) : 0) ? k : best), "");
    const lead = leadEv || (m.failed ? "failed" : "");
    const desc = [];
    if (m.failed) desc.push(`failed ${m.failed}`);
    for (const [k] of EVENTS) {
      const n = evOf(m, k);
      if (n) desc.push(`${k} ${n}`);
    }
    return h("i", {
      class: lead || null,
      title: `${bucketLabel(tsOf(m), bucketMS)} · ${desc.length ? desc.join(" · ") : "no events"}`,
    });
  });
  fill(strip, stripNodes);

  let activeCell = -1;
  const { peak } = renderSplineChart(svg, {
    idPrefix: "act",
    mode: "stacked",
    count: buckets.length,
    series,
    W: 600,
    H: 224,
    padTop: 8,
    padBottom: 4,
    smooth: true,
    headroom: 1.12,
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
      if (activeCell >= 0 && stripNodes[activeCell]) stripNodes[activeCell].classList.remove("active");
      activeCell = idx;
      if (idx >= 0 && stripNodes[idx]) stripNodes[idx].classList.add("active");
    },
  });

  const metricName = metric === "tok" ? "tokens" : metric === "$" ? "API-equivalent cost" : "attempts";
  svg.setAttribute("aria-label", `Activity (${metricName}) over the last ${span}`);
  fill(axisEl, axisTicks(span, buckets).map(t => h("span", t)));
  return { peak, unit: unitFor(span, bucketMS), formattedPeak: fmt(peak) };
}

const KINDS = [["claude", "claude"], ["codex", "codex"], ["grok", "grok"], ["api", "API"], ["local", "local"]];

export function legend(el, ups, buckets, metric = "req") {
  const present = new Set(ups.map(u => u.el));
  fill(el,
    KINDS.filter(([k]) => present.has(k)).map(([k, label]) => h("span", h("i", { style: { background: `var(--${k})` } }), label)),
    metric === "req" && buckets.some(m => m.rejected) ? h("span", h("i", { style: { background: REJECTED[1] } }), REJECTED[0]) : null,
    buckets.some(m => m.failed) ? h("span", h("i", { style: { background: FAILED, height: "3px", verticalAlign: "2px" } }), "failed") : null,
    EVENTS.filter(([k]) => buckets.some(m => evOf(m, k))).map(([k, color, title]) => h("span", { title }, h("i", { style: { background: color } }), k)));
}
