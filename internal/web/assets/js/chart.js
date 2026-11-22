import { s, h, fill } from "./dom.js";
import { hm } from "./fmt.js";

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

// stack lists a minute's bar segments: attempts per upstream, then rejections.
const stack = (m, colors) => [...colors].map(([name, color]) => [name, color, m.attempts[name] || 0])
  .concat([[...REJECTED, m.rejected]]).filter(p => p[2] > 0);

// minutes are oldest first. drawMinutes returns the busiest minute's count.
export function drawMinutes(svg, strip, minutes, colors) {
  const W = 600, H = 150, top = 8;
  const max = Math.max(1, ...minutes.map(m => stack(m, colors).reduce((n, p) => n + p[2], 0)));
  const bw = W / minutes.length;
  const kids = [0.5, 1].map(f => s("line", { x1: 0, x2: W, y1: H - (H - top) * f, y2: H - (H - top) * f, style: { stroke: "var(--grid)" }, "vector-effect": "non-scaling-stroke" }));
  minutes.forEach((m, i) => {
    const parts = stack(m, colors);
    const g = s("g", null, s("title", null, `${hm(m.t)} · ${parts.length ? parts.map(p => `${p[0]} ${p[2]}`).join(" · ") : "no attempts"}${m.failed ? ` · ${m.failed} failed` : ""}`));
    let y = H;
    for (const [, color, n] of parts) {
      const bh = (n / max) * (H - top);
      g.append(s("rect", { x: i * bw + 1, y: y - bh, width: bw - 2, height: bh, style: { fill: color }, opacity: 0.85 }));
      y -= bh;
    }
    if (m.failed) g.append(s("rect", { x: i * bw + 1, y: Math.max(0, y - 5), width: bw - 2, height: 3, style: { fill: FAILED } }));
    kids.push(g);
  });
  fill(svg, kids);
  fill(strip, minutes.map(m => {
    const lead = EVENTS.reduce((best, [k]) => (m.events[k] > (best ? m.events[best] : 0) ? k : best), "");
    const desc = EVENTS.filter(([k]) => m.events[k]).map(([k]) => `${k} ${m.events[k]}`);
    return h("i", { class: lead || null, title: `${hm(m.t)} · ${desc.length ? desc.join(" · ") : "no events"}` });
  }));
  return max;
}

const KINDS = [["claude", "claude"], ["codex", "codex"], ["grok", "grok"], ["api", "API"], ["local", "local"]];

export function legend(el, ups, minutes) {
  const present = new Set(ups.map(u => u.el));
  fill(el,
    KINDS.filter(([k]) => present.has(k)).map(([k, label]) => h("span", h("i", { style: { background: `var(--${k})` } }), label)),
    minutes.some(m => m.rejected) ? h("span", h("i", { style: { background: REJECTED[1] } }), REJECTED[0]) : null,
    h("span", h("i", { style: { background: FAILED, height: "3px" } }), "failed"),
    EVENTS.map(([k, color, title]) => h("span", { title }, h("i", { style: { background: color } }), k)));
}
