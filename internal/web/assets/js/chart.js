import { s, h, fill } from "./dom.js";
import { hm, ms, day, shortDate } from "./fmt.js";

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

// Keys match the ledger's event counts.
const EVENTS = [
  ["overloaded", "var(--bad)", "529, 503, capacity errors"],
  ["quota", "var(--warn)", "429, usage limit"],
  ["policy", "var(--accent)", "refusals, content filters"],
  ["saturated", "var(--info)", "every account cooling"],
];

const UNIT_LABEL = { "1h": "min", "6h": "10m", "24h": "30m", "7d": "3h", "30d": "day" };

function unitFor(span, bucketMS) {
  if (UNIT_LABEL[span]) return UNIT_LABEL[span];
  if (bucketMS >= 86400e3) return "day";
  if (bucketMS >= 3600e3) return `${Math.round(bucketMS / 3600e3)}h`;
  if (bucketMS > 60e3) return `${Math.round(bucketMS / 60e3)}m`;
  return "min";
}

function bucketLabel(t, bucketMS) {
  if (bucketMS >= 86400e3) return day(t);
  if (bucketMS >= 3600e3) return `${shortDate(t)} ${hm(t)}`;
  if (bucketMS > 60e3) return `${hm(t)}–${hm(ms(t) + bucketMS)}`;
  return hm(t);
}

function axisTicks(span, buckets) {
  switch (span) {
    case "1h": return ["−60m", "−45m", "−30m", "−15m", "now"];
    case "6h": return ["−6h", "−4h", "−2h", "now"];
    case "24h": return ["−24h", "−18h", "−12h", "−6h", "now"];
    case "7d": {
      const n = buckets.length;
      if (n < 4) return ["−7d", "now"];
      return [0, Math.floor(n / 4), Math.floor(n / 2), Math.floor((3 * n) / 4)]
        .map(i => shortDate(buckets[i].t)).concat("now");
    }
    case "30d": return ["−30d", "−20d", "−10d", "today"];
    default: return ["−60m", "−45m", "−30m", "−15m", "now"];
  }
}

// stack lists a bucket's bar segments: attempts per upstream, then rejections.
const stack = (m, colors) => [...colors].map(([name, color]) => [name, color, m.attempts?.[name] || 0])
  .concat([[...REJECTED, m.rejected || 0]]).filter(p => p[2] > 0);

// buckets are oldest first. drawActivity returns { peak, unit }.
export function drawActivity(svg, strip, axisEl, activity, colors) {
  const W = 600, H = 150, top = 8;
  const span = activity.span || "1h";
  const bucketMS = activity.bucket_ms || 60e3;
  const buckets = activity.buckets || [];
  const peak = Math.max(0, ...buckets.map(m => stack(m, colors).reduce((n, p) => n + p[2], 0)));
  const scale = Math.max(1, peak);
  const bw = W / Math.max(1, buckets.length);
  const kids = [0.5, 1].map(f => s("line", { x1: 0, x2: W, y1: H - (H - top) * f, y2: H - (H - top) * f, style: { stroke: "var(--grid)" }, "vector-effect": "non-scaling-stroke" }));
  buckets.forEach((m, i) => {
    const parts = stack(m, colors);
    const when = bucketLabel(m.t, bucketMS);
    const g = s("g", null, s("title", null, `${when} · ${parts.length ? parts.map(p => `${p[0]} ${p[2]}`).join(" · ") : "no attempts"}${m.failed ? ` · ${m.failed} failed` : ""}`));
    let y = H;
    for (const [, color, n] of parts) {
      const bh = (n / scale) * (H - top);
      g.append(s("rect", { x: i * bw + 1, y: y - bh, width: Math.max(1, bw - 2), height: bh, style: { fill: color }, opacity: 0.85 }));
      y -= bh;
    }
    if (m.failed) g.append(s("rect", { x: i * bw + 1, y: Math.max(0, y - 5), width: Math.max(1, bw - 2), height: 3, style: { fill: FAILED } }));
    kids.push(g);
  });
  svg.setAttribute("aria-label", `Activity over the last ${span}`);
  fill(svg, kids);
  fill(strip, buckets.map(m => {
    const ev = m.events || {};
    const lead = EVENTS.reduce((best, [k]) => (ev[k] > (best ? ev[best] : 0) ? k : best), "");
    const desc = EVENTS.filter(([k]) => ev[k]).map(([k]) => `${k} ${ev[k]}`);
    return h("i", { class: lead || null, title: `${bucketLabel(m.t, bucketMS)} · ${desc.length ? desc.join(" · ") : "no events"}` });
  }));
  fill(axisEl, axisTicks(span, buckets).map(t => h("span", t)));
  return { peak, unit: unitFor(span, bucketMS) };
}

const KINDS = [["claude", "claude"], ["codex", "codex"], ["grok", "grok"], ["api", "API"], ["local", "local"]];

export function legend(el, ups, buckets) {
  const present = new Set(ups.map(u => u.el));
  fill(el,
    KINDS.filter(([k]) => present.has(k)).map(([k, label]) => h("span", h("i", { style: { background: `var(--${k})` } }), label)),
    buckets.some(m => m.rejected) ? h("span", h("i", { style: { background: REJECTED[1] } }), REJECTED[0]) : null,
    buckets.some(m => m.failed) ? h("span", h("i", { style: { background: FAILED, height: "3px", verticalAlign: "2px" } }), "failed") : null,
    EVENTS.filter(([k]) => buckets.some(m => m.events?.[k])).map(([k, color, title]) => h("span", { title }, h("i", { style: { background: color } }), k)));
}
