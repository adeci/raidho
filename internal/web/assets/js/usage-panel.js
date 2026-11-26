import { $, h, s, fill, glyph } from "./dom.js";
import { int, tok, usd, money, pct, stamp } from "./fmt.js";
import { elOf } from "./tables.js";
import { palette, elementShade, bucketLabel, axisTicks, formatMetric } from "./chart.js";
import { renderSplineChart, showTooltip, hideTooltip } from "./spline.js";

const BY_KEY = "raidho-usage-by";
const METRIC_KEY = "raidho-usage-metric";
const SPAN_KEY = "raidho-usage-span";

const BY_OPTS = [["key", "by key"], ["model", "by model"]];
const METRIC_OPTS = [["$", "$"], ["tok", "tok"], ["req", "req"]];
const SPAN_OPTS = [["24h", "24h"], ["7d", "7d"], ["30d", "30d"]];

const SERIES_PALETTE = [
  "var(--s1)",
  "var(--s2)",
  "var(--s3)",
  "var(--s4)",
  "var(--s5)",
  "var(--s6)",
];
const OTHER_COLOR = "var(--s-other)";
const TOP_N = 6;

function loadChoice(key, valid, fallback) {
  try {
    const v = localStorage.getItem(key);
    if (valid.includes(v)) return v;
  } catch {}
  return fallback;
}

function saveChoice(key, value) {
  try { localStorage.setItem(key, value); } catch {}
}

function metricVal(row, metric) {
  if (!row) return 0;
  if (metric === "tok") return row.tokens || 0;
  if (metric === "req") return row.requests || 0;
  return row.cost_micros || 0;
}

function seriesOf(item, metric) {
  if (metric === "tok") return item.series_tok || [];
  if (metric === "req") return item.series_req || [];
  return item.series_cost || [];
}

function cmpMetric(a, b, metric, nameKey) {
  if (metric === "tok") {
    return (b.tokens - a.tokens) || (b.cost_micros - a.cost_micros) || (b.requests - a.requests) || a[nameKey].localeCompare(b[nameKey]);
  }
  if (metric === "req") {
    return (b.requests - a.requests) || (b.tokens - a.tokens) || (b.cost_micros - a.cost_micros) || a[nameKey].localeCompare(b[nameKey]);
  }
  return (b.cost_micros - a.cost_micros) || (b.tokens - a.tokens) || (b.requests - a.requests) || a[nameKey].localeCompare(b[nameKey]);
}

function pct1(f) {
  if (!Number.isFinite(f) || f <= 0) return "0%";
  const p = f * 100;
  if (p < 0.1) return "<0.1%";
  if (p >= 99.95) return "100%";
  return `${p.toFixed(1)}%`;
}

function cacheRate(item) {
  const prompt = (item.input || 0) + (item.cache_read || 0) + (item.cache_write || 0);
  return prompt > 0 ? pct((item.cache_read || 0) / prompt) : "—";
}

function shortModelName(label, upstream) {
  if (upstream && label.startsWith(upstream + "/")) {
    return label.slice(upstream.length + 1);
  }
  return label;
}

const shortLeafLabel = leaf => shortModelName(leaf.label, leaf.upstream);

function sameFocus(a, b) {
  if (!a || !b || a.kind !== b.kind) return false;
  if (a.kind === "item") return a.key === b.key;
  if (a.kind === "provider") return a.provider === b.provider;
  if (a.kind === "leaf") return a.parent === b.parent && a.model === b.model;
  return false;
}

function focusLabel(f) {
  if (!f) return "";
  if (f.kind === "item") return f.key;
  if (f.kind === "provider") return f.provider;
  if (f.kind === "leaf") return `${f.parent} › ${f.model}`;
  return "";
}

function initSeg(el, opts, current, onPick) {
  fill(el, opts.map(([value, text]) => h("button", {
    type: "button",
    "data-val": value,
    "aria-pressed": String(value === current),
    onclick: () => onPick(value),
  }, text)));
}

function syncSeg(el, current) {
  for (const b of el.children) {
    b.setAttribute("aria-pressed", String(b.dataset.val === current));
  }
}

export class UsagePanel {
  constructor(onFetch) {
    this.onFetch = onFetch;
    this.byEl = $("#u-by");
    this.metricEl = $("#u-metric");
    this.spanEl = $("#u-span");
    this.focusEl = $("#u-focus");
    this.moreEl = $("#u-more");
    this.flameEl = $("#u-flame");
    this.tableEl = $("#u-table");
    this.chartEl = $("#u-chart");

    this.by = loadChoice(BY_KEY, ["key", "model"], "key");
    this.metric = loadChoice(METRIC_KEY, ["$", "tok", "req"], "$");
    this.span = loadChoice(SPAN_KEY, ["24h", "7d", "30d"], "7d");
    this.focus = null;
    this.data = null;

    // Build stable chart scaffolding once so hover listeners persist across polls.
    this.legendEl = h("div.usage-legend", { "aria-label": "Plotted series" });
    this.svgEl = s("svg", { id: "u-spline", viewBox: "0 0 600 204", preserveAspectRatio: "none", role: "img", "aria-label": "Usage trend over time" });
    this.plotEl = h("div.usage-plot", this.svgEl);
    this.axisEl = h("div.axis.usage-axis", { "aria-hidden": "true" });
    fill(this.chartEl, this.legendEl, this.plotEl, this.axisEl);

    initSeg(this.byEl, BY_OPTS, this.by, v => {
      if (this.by === v) return;
      this.by = v;
      saveChoice(BY_KEY, v);
      syncSeg(this.byEl, v);
      this.focus = null;
      this.updateMoreLink();
      this.onFetch();
    });

    initSeg(this.metricEl, METRIC_OPTS, this.metric, v => {
      if (this.metric === v) return;
      this.metric = v;
      saveChoice(METRIC_KEY, v);
      syncSeg(this.metricEl, v);
      this.redraw();
    });

    initSeg(this.spanEl, SPAN_OPTS, this.span, v => {
      if (this.span === v) return;
      this.span = v;
      saveChoice(SPAN_KEY, v);
      syncSeg(this.spanEl, v);
      this.updateMoreLink();
      this.onFetch();
    });

    this.updateMoreLink();

    document.addEventListener("keydown", e => {
      if (e.key !== "Escape" || !this.focus) return;
      if (e.target?.closest?.("input, textarea, select")) return;
      this.focus = null;
      this.redraw();
    });

    // Re-evaluate inline flame label thresholds cleanly when viewport resizes.
    if (typeof ResizeObserver !== "undefined") {
      let lastW = 0;
      const ro = new ResizeObserver(entries => {
        const w = Math.round(entries[0]?.contentRect?.width || 0);
        if (w > 0 && Math.abs(w - lastW) >= 24) {
          lastW = w;
          if (this.data) {
            const sorted = this.sortedItems();
            this.renderFlame(sorted, this.colorMap(sorted));
          }
        }
      });
      ro.observe(this.flameEl);
    }

    this.redraw();
  }

  params() {
    return { span: this.span, by: this.by };
  }

  updateMoreLink() {
    const href = `#usage?by=${this.by}&since=${this.span}`;
    fill(this.moreEl, h("a", { href }, "more"));
  }

  toggleFocus(next) {
    this.focus = sameFocus(this.focus, next) ? null : next;
    this.redraw();
  }

  render(data) {
    this.data = data;
    this.pruneFocus();
    this.redraw();
  }

  sortedItems() {
    const raw = Array.isArray(this.data?.items) ? this.data.items : [];
    return [...raw].sort((a, b) => cmpMetric(a, b, this.metric, "key"));
  }

  colorMap(sorted) {
    const map = new Map();
    sorted.forEach((it, idx) => {
      map.set(it.key, idx < TOP_N ? SERIES_PALETTE[idx] : OTHER_COLOR);
    });
    return map;
  }

  pruneFocus() {
    const f = this.focus;
    if (!f || !this.data) return;
    const items = this.data.items || [];
    const flame = this.data.flame || [];
    if (f.kind === "item") {
      if (!items.some(it => it.key === f.key)) this.focus = null;
    } else if (f.kind === "provider") {
      if (!flame.some(g => g.label === f.provider)) this.focus = null;
    } else if (f.kind === "leaf") {
      const grp = flame.find(g => g.label === f.parent);
      if (!grp || !(grp.children || []).some(c => c.label === f.model)) this.focus = null;
    }
  }

  isItemFocused(item) {
    const f = this.focus;
    if (!f) return false;
    if (this.by === "key") {
      return (f.kind === "item" && f.key === item.key) || (f.kind === "leaf" && f.parent === item.key);
    }
    return (f.kind === "item" && f.key === item.key) || (f.kind === "provider" && item.upstream === f.provider);
  }

  redraw() {
    this.renderFocusPill();
    const sorted = this.sortedItems();
    const colors = this.colorMap(sorted);
    this.renderFlame(sorted, colors);
    this.renderTable(sorted, colors);
    this.renderChart(sorted, colors);
  }

  renderFocusPill() {
    if (!this.focus) {
      this.focusEl.hidden = true;
      fill(this.focusEl, null);
      return;
    }
    const label = focusLabel(this.focus);
    this.focusEl.hidden = false;
    fill(this.focusEl, h("button.focus-pill", {
      type: "button",
      title: `Focused: ${label} — click or press Esc to clear`,
      onclick: () => {
        this.focus = null;
        this.redraw();
      },
    }, h("span.fp-txt", label), h("span.fp-x", { "aria-hidden": "true" }, "×")));
  }

  renderFlame(sorted, itemColors) {
    hideTooltip(this.flameEl);
    const span = this.data?.span || this.span;
    const by = this.data?.by || this.by;
    const metric = this.metric;
    const rawFlame = Array.isArray(this.data?.flame) ? this.data.flame : [];

    if (!this.data) {
      fill(this.flameEl, h("div.flame-empty", "Loading usage…"));
      return;
    }

    const groups = rawFlame
      .filter(g => metricVal(g, metric) > 0)
      .sort((a, b) => cmpMetric(a, b, metric, "label"));
    const total = groups.reduce((acc, g) => acc + metricVal(g, metric), 0);

    if (!total) {
      const msg = sorted.length > 0 && metric === "$"
        ? `No priced usage in the last ${span} — switch to tok or req.`
        : `No usage in the last ${span}.`;
      fill(this.flameEl, h("div.flame-empty", msg));
      return;
    }

    const trackW = Math.max(320, (this.flameEl.clientWidth || 1000) - 6 - Math.max(0, groups.length - 1));
    const providerColors = by === "model"
      ? palette(groups.map(g => ({ name: g.label, el: elOf(g.upstream || g.label) })))
      : null;

    const showTip = (e, title, rows, hint) => {
      showTooltip(e.clientX, e.clientY, [
        h("div.tip-head", title),
        ...rows.map(([k, v, cls]) => h("div.tip-row",
          h("span.tip-name.dim", k),
          h("span.tip-val", { class: cls || null }, v))),
        h("div.tip-hint", hint),
      ], { owner: this.flameEl });
    };
    const clearTip = () => hideTooltip(this.flameEl);

    const groupNodes = groups.map(g => {
      const gVal = metricVal(g, metric);
      const gShare = gVal / total;
      const gPx = gShare * trackW;
      const gColor = by === "key"
        ? (itemColors.get(g.label) || OTHER_COLOR)
        : (providerColors.get(g.label) || elementShade(elOf(g.upstream || g.label), 0));

      const f = this.focus;
      const gFocused = by === "key"
        ? (f?.kind === "item" && f.key === g.label)
        : (f?.kind === "provider" && f.provider === g.label);
      const gRelated = by === "key"
        ? (f?.kind === "leaf" && f.parent === g.label)
        : (f?.kind === "item" && (g.children || []).some(c => c.label === f.key));
      const gDim = !!f && !gFocused && !gRelated;

      const gLabels = gPx >= 112
        ? [h("span.fl-name", g.label), h("span.fl-sep", "·"), h("span.fl-pct", pct(gShare))]
        : gPx >= 48
          ? [h("span.fl-name", g.label)]
          : null;

      const gRows = [
        ["cost", usd(g.cost_micros), "cost"],
        ["tokens", tok(g.tokens)],
        ["requests", int(g.requests)],
        ["share", pct1(gShare)],
      ];
      if (g.revoked_at) gRows.push(["status", `revoked ${stamp(g.revoked_at)}`, "dim"]);

      const gTarget = by === "key" ? { kind: "item", key: g.label } : { kind: "provider", provider: g.label };
      const gBtn = h("button.flame-cell.tier1", {
        type: "button",
        class: gFocused ? "is-focus" : gDim ? "is-dim" : gRelated ? "is-rel" : null,
        "aria-pressed": String(gFocused),
        "aria-label": `${g.label}: ${formatMetric(metric, gVal)} (${pct1(gShare)})`,
        style: { "--fc": gColor },
        onclick: () => this.toggleFocus(gTarget),
        onpointerenter: e => showTip(e, g.label, gRows, gFocused ? "click to clear focus" : "click to focus"),
        onpointermove: e => showTip(e, g.label, gRows, gFocused ? "click to clear focus" : "click to focus"),
        onpointerleave: clearTip,
      }, gLabels);

      const children = (g.children || [])
        .filter(c => metricVal(c, metric) > 0)
        .sort((a, b) => cmpMetric(a, b, metric, "label"));
      const childSum = children.reduce((acc, c) => acc + metricVal(c, metric), 0);
      const tightChildren = children.length > 1 && gPx < children.length * 4;
      const childTrackW = Math.max(0, gPx - (tightChildren ? 0 : Math.max(0, children.length - 1)));
      const seenEl = {};

      const childNodes = children.length
        ? children.map((c, ci) => {
          const cVal = metricVal(c, metric);
          const cShareTotal = cVal / total;
          const cShareParent = childSum > 0 ? cVal / childSum : 0;
          const cPx = cShareParent * childTrackW;
          const el = elOf(c.upstream || g.upstream || g.label);
          const shadeIdx = (seenEl[el] = (seenEl[el] ?? -1) + 1);
          const cColor = elementShade(el, shadeIdx);

          const cFocused = by === "key"
            ? ((f?.kind === "leaf" && f.parent === g.label && f.model === c.label) || (f?.kind === "item" && f.key === g.label))
            : ((f?.kind === "item" && f.key === c.label) || (f?.kind === "provider" && f.provider === g.label));
          const cDim = !!f && !cFocused;

          const short = shortLeafLabel(c);
          const cLabels = cPx >= 112
            ? [h("span.fl-name", short), h("span.fl-sep", "·"), h("span.fl-pct", pct(cShareTotal))]
            : cPx >= 48
              ? [h("span.fl-name", short)]
              : null;

          const cRows = [
            ["cost", usd(c.cost_micros), "cost"],
            ["tokens", tok(c.tokens)],
            ["requests", int(c.requests)],
            ["of total", pct1(cShareTotal)],
            [`of ${g.label}`, pct1(cShareParent)],
          ];
          const cTarget = by === "key"
            ? { kind: "leaf", parent: g.label, model: c.label }
            : { kind: "item", key: c.label };
          const cDirect = sameFocus(f, cTarget);

          return h("button.flame-cell.tier2", {
            type: "button",
            class: `tint-${ci % 3}${cFocused ? " is-focus" : ""}${cDim ? " is-dim" : ""}`,
            "aria-pressed": String(cDirect),
            "aria-label": `${g.label} › ${c.label}: ${formatMetric(metric, cVal)} (${pct1(cShareTotal)})`,
            style: { flex: `${cVal} 1 0%`, "--fc": cColor },
            onclick: () => this.toggleFocus(cTarget),
            onpointerenter: e => showTip(e, `${g.label} › ${c.label}`, cRows, cDirect ? "click to clear focus" : "click to focus"),
            onpointermove: e => showTip(e, `${g.label} › ${c.label}`, cRows, cDirect ? "click to clear focus" : "click to focus"),
            onpointerleave: clearTip,
          }, cLabels);
        })
        : [h("div.flame-empty-sub", { "aria-hidden": "true" })];

      return h("div.flame-group", { style: { flex: `${gVal} 1 0%` } },
        gBtn,
        h("div.flame-children", { class: tightChildren ? "tight" : null }, childNodes));
    });

    fill(this.flameEl, h("div.flame-track", groupNodes));
  }

  renderTable(sorted, itemColors) {
    const prevTop = this.tableEl.scrollTop;
    const by = this.data?.by || this.by;
    const span = this.data?.span || this.span;
    const metric = this.metric;
    const maxVal = Math.max(0, ...sorted.map(it => metricVal(it, metric)));

    const head = h("thead", h("tr",
      h("th.u-col-name", by === "model" ? "model" : "key"),
      h("th.n.u-col-req", { class: metric === "req" ? "is-active" : null }, "req"),
      h("th.n.u-col-tok", { class: metric === "tok" ? "is-active" : null }, "tokens"),
      h("th.n.u-col-cache", { title: "share of prompt tokens read from cache" }, "cache"),
      h("th.n.u-col-cost", { class: metric === "$" ? "is-active" : null }, "cost")));

    const barAttrs = (val, color, active) => {
      if (!active || maxVal <= 0 || val <= 0) return {};
      const w = Math.min(100, (val / maxVal) * 100);
      return { class: "u-bar-cell", style: { "--bar-w": `${w.toFixed(1)}%`, "--bar-c": color } };
    };

    const bodyRows = sorted.length
      ? sorted.map(it => {
        const color = itemColors.get(it.key) || OTHER_COLOR;
        const focused = this.isItemFocused(it);
        const dimmed = !!this.focus && !focused;
        const rowCls = [
          "click",
          it.revoked_at ? "gone" : "",
          focused ? "is-focus" : "",
          dimmed ? "is-dim" : "",
        ].filter(Boolean).join(" ");

        const drillBy = by === "key" ? "model" : "key";
        const drillHref = `#usage?by=${drillBy}&since=${span}&${by}=${encodeURIComponent(it.key)}`;

        const nameTitle = it.revoked_at
          ? `${it.key} · revoked ${stamp(it.revoked_at)}`
          : it.upstream ? `${it.key} (${it.upstream})` : it.key;

        const nameCell = h("td.m.u-col-name", { title: nameTitle },
          h("div.u-name",
            h("i.u-swatch", { style: { background: color } }),
            by === "model" && it.upstream ? glyph(elOf(it.upstream)) : null,
            h("span.u-label", it.key),
            it.revoked_at ? h("span.tag.revoked", "revoked") : null,
            h("a.u-drill", {
              href: drillHref,
              title: `Inspect ${it.key} in Usage`,
              "aria-label": `Inspect ${it.key} in Usage`,
              onclick: e => e.stopPropagation(),
            }, "↗")));

        const costText = !it.attempts && !it.requests ? "—" : money(it.cost_micros, it.unpriced);
        const costBar = barAttrs(it.cost_micros, color, metric === "$");
        const costCls = ["n", "u-col-cost", costText === "—" ? "dim" : "cost", costBar.class || ""].filter(Boolean).join(" ");

        const reqBar = barAttrs(it.requests, color, metric === "req");
        const tokBar = barAttrs(it.tokens, color, metric === "tok");

        return h("tr", {
          class: rowCls,
          onclick: () => this.toggleFocus({ kind: "item", key: it.key }),
        },
          nameCell,
          h("td.n.u-col-req", { class: reqBar.class || null, style: reqBar.style || null }, int(it.requests)),
          h("td.n.u-col-tok", { class: tokBar.class || null, style: tokBar.style || null }, tok(it.tokens)),
          h("td.n.dim.u-col-cache", cacheRate(it)),
          h("td", {
            class: costCls,
            style: costBar.style || null,
            title: it.unpriced ? `${int(it.unpriced)} unpriced` : null,
          }, costText));
      })
      : [h("tr", h("td.empty", { colspan: 5 }, this.data ? `No usage in the last ${span}.` : "Loading…"))];

    fill(this.tableEl, h("table.usage-table", head, h("tbody", bodyRows)));
    this.tableEl.scrollTop = prevTop;
  }

  renderChart(sorted, itemColors) {
    const span = this.data?.span || this.span;
    const by = this.data?.by || this.by;
    const metric = this.metric;
    const buckets = Array.isArray(this.data?.buckets) ? this.data.buckets : [];
    const bucketMS = this.data?.bucket_ms || (span === "24h" ? 1800e3 : span === "30d" ? 86400e3 : 10800e3);

    // Plot top 6 items; if a lower-ranked item is explicitly focused, include
    // it too so clicking any table row or flame span spotlights its real curve.
    let plotted = sorted.slice(0, TOP_N);
    if (this.focus && !plotted.some(it => this.isItemFocused(it))) {
      const extra = sorted.slice(TOP_N).find(it => this.isItemFocused(it));
      if (extra) plotted = [...plotted.slice(0, TOP_N - 1), extra];
    }

    const fmt = v => formatMetric(metric, v);
    const hasFocus = !!this.focus;

    const series = plotted.map(it => {
      const focused = this.isItemFocused(it);
      return {
        key: it.key,
        label: it.key,
        upstream: it.upstream,
        color: itemColors.get(it.key) || "var(--accent)",
        values: seriesOf(it, metric),
        focused,
        dimmed: hasFocus && !focused,
      };
    });

    if (series.length) {
      fill(this.legendEl, series.map(sr => {
        const direct = this.focus?.kind === "item" && this.focus.key === sr.key;
        const chipLabel = by === "model" ? shortModelName(sr.label, sr.upstream) : sr.label;
        return h("button.u-chip", {
          type: "button",
          class: sr.focused ? "is-focus" : sr.dimmed ? "is-dim" : null,
          "aria-pressed": String(direct),
          title: sr.label,
          onclick: () => this.toggleFocus({ kind: "item", key: sr.key }),
        }, h("i", { style: { background: sr.color } }), h("span", chipLabel));
      }));
    } else {
      fill(this.legendEl, h("span.dim", this.data ? `no ${by === "model" ? "model" : "key"} series` : "loading…"));
    }

    renderSplineChart(this.svgEl, {
      idPrefix: "usg",
      mode: "overlay",
      count: buckets.length,
      series,
      W: 600,
      H: 204,
      padTop: 12,
      padBottom: 4,
      formatValue: fmt,
      formatBucket: idx => bucketLabel(buckets[idx], bucketMS),
      emptyHoverText: metric === "tok" ? "no tokens" : metric === "req" ? "no requests" : "no cost",
      showYLabels: true,
    });

    const metricName = metric === "tok" ? "tokens" : metric === "req" ? "requests" : "cost";
    this.svgEl.setAttribute("aria-label", `Usage ${metricName} by ${by} over the last ${span}`);
    fill(this.axisEl, buckets.length ? axisTicks(span, buckets).map(t => h("span", t)) : []);
  }
}
