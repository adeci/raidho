import { $, h, s, fill, seg } from "./dom.js";
import { get, query } from "./api.js";
import { int, tok, money, stamp } from "./fmt.js";
import { usageTable, requestsTable } from "./tables.js";
import { Combo } from "./pop.js";
import { rangePicker } from "./range.js";
import { Heatmap, dayRange, selectedDayFromRange } from "./heatmap.js";
import { morphNumber, morphReset } from "./morph.js";

const GROUPS = ["key", "model", "account", "day"];
const PAGE = 50;

// The filters live in the URL hash: #usage?since=24h&by=model&key=ci, or
// from= and to= in RFC 3339 for an absolute range.
const params = () => new URLSearchParams(location.hash.split("?")[1] || "");

function setParams(view, values) {
  const p = params();
  for (const [k, v] of Object.entries(values)) {
    if (v) p.set(k, v);
    else p.delete(k);
  }
  const qs = p.toString();
  location.hash = qs ? `#${view}?${qs}` : `#${view}`;
}

const defaultSince = view => (view === "usage" ? "24h" : "1h");

function range(view) {
  const p = params();
  return p.get("from") ? { from: p.get("from"), to: p.get("to") || "" } : { since: p.get("since") || defaultSince(view) };
}

function filterQuery(view) {
  const p = params();
  const q = { ...range(view), key: p.get("key"), model: p.get("model"), account: p.get("account") };
  if (view === "requests" && p.get("scrubbed") === "1") q.scrubbed = "1";
  return q;
}

const reloadIcon = () => s("svg", { viewBox: "0 0 16 16", "aria-hidden": "true" },
  s("path", { class: "line", d: "M13.5 8a5.5 5.5 0 1 1-1.6-3.9L13.5 5.5" }), s("path", { class: "line", d: "M13.5 2.5v3h-3" }));

class Pager {
  constructor(el, target, view, search) {
    this.el = el;
    this.target = target;
    this.view = view;
    this.search = search;
    this.stack = [];
    this.before = 0;
    this.pending = null;
    this.hash = "";
    this.ctrl = null;
    this.gen = 0;
    this.lastAttempts = null;
  }

  redrawTimes() {
    if (!this.lastAttempts) return;
    fill(this.target, requestsTable(this.lastAttempts));
    this.search.apply();
  }

  async page(nextBefore, nextStack) {
    this.ctrl?.abort();
    const ac = (this.ctrl = new AbortController());
    const pending = (this.pending = { before: nextBefore, stack: nextStack });
    try {
      await this.load(ac.signal, pending);
      $("#error")?.remove();
    } catch (e) {
      if (e?.name === "AbortError") return;
      const el = $("#error") || $("main").insertAdjacentElement("afterbegin", h("p.error", { id: "error", role: "alert" }));
      fill(el, `Could not load ${this.view}: ${e.message}`);
    } finally {
      if (this.pending === pending && !ac.signal.aborted) this.pending = null;
    }
  }

  async load(signal, target) {
    if (this.hash !== location.hash) {
      this.hash = location.hash;
      this.stack = [];
      this.before = 0;
      this.pending = null;
    }
    if (!target && this.ctrl) {
      this.ctrl.abort();
      this.ctrl = null;
    }
    const id = ++this.gen;
    const use = target || this.pending || { before: this.before, stack: this.stack };
    const before = use.before;
    const stack = use.stack;
    let res;
    try {
      res = await get("/api/requests" + query({ ...filterQuery(this.view), limit: PAGE, before: before || "" }), { signal });
    } catch (e) {
      if (e?.name !== "AbortError" && id === this.gen) this.pending = null;
      throw e;
    }
    if (signal?.aborted || id !== this.gen) return;
    this.before = before;
    this.stack = stack;
    this.pending = null;
    this.lastAttempts = res.attempts;
    fill(this.target, requestsTable(res.attempts));
    this.search.apply();
    const older = res.next_before;
    const curBefore = this.before;
    const curStack = [...this.stack];
    fill(this.el,
      h("button.btn.small", { type: "button", disabled: !curStack.length, onclick: () => this.page(curStack[curStack.length - 1], curStack.slice(0, -1)) }, "newer"),
      h("button.btn.small", { type: "button", disabled: !older, onclick: () => this.page(older, [...curStack, curBefore]) }, "older"),
      h("span", curStack.length ? `page ${curStack.length + 1}` : "newest first"));
  }
}

// Filtered is a view with time, key, model and account filters.
class Filtered {
  constructor(view, id, search, refresh) {
    this.view = view;
    this.controls = $(`[data-view="${view}"] .controls`);
    this.pager = new Pager($(`#${id}-pager`), $(`#${id}-rows`), view, search);
    this.reload = h("button.btn.icon", { type: "button", title: "Refresh", "aria-label": "Refresh", onclick: () => refresh() }, reloadIcon());
    this.lastLists = null;
    this.lastGroup = null;
    this.rangeEl = null;
  }

  redrawTimes() {
    this.rangeEl?.refreshTimes?.();
    this.pager.redrawTimes();
  }

  // Redraws only when the hash or the lists change, and never under an open
  // popover. Focus stays on the same control.
  filters(lists, group) {
    this.lastLists = lists;
    this.lastGroup = group;
    const sig = location.hash + JSON.stringify(lists);
    if (this.sig === sig || this.controls.querySelector(".pop:not([hidden])")) return;
    this.sig = sig;
    const view = this.view, p = params();
    const buttons = () => [...this.controls.querySelectorAll("button")];
    const focused = buttons().indexOf(document.activeElement);
    const hasFilter = !!(p.get("key") || p.get("model") || p.get("account") || (view === "requests" && p.get("scrubbed") === "1"));
    this.rangeEl = rangePicker(range(view), r => setParams(view, { since: r.since, from: r.from, to: r.to }));
    fill(this.controls,
      h("div.f.f-time", "time", h("span.when", this.rangeEl, this.reload)),
      group ? h("div.f.f-group", "group by", seg("group by", GROUPS.map(g => [g, g]), group, g => setParams(view, { by: g }))) : null,
      ["key", "model", "account"].map(k => h("div.f.f-pick", k, new Combo(k, lists[k], p.get(k) || "", v => setParams(view, { [k]: v })).el)),
      hasFilter ? h("button.btn.clear-btn", {
        type: "button",
        title: view === "requests" ? "Clear filters" : "Clear key, model and account filters",
        onclick: () => setParams(view, view === "requests" ? { key: "", model: "", account: "", scrubbed: "" } : { key: "", model: "", account: "" }),
      }, "clear") : null);
    buttons()[focused]?.focus();
  }
}

function patchUsageRow(rec, g, onPick, dur) {
  rec.item = g;
  const pickable = !rec.foot && onPick && !g.label.startsWith("(");
  rec.onPick = pickable ? onPick : null;
  rec.tr.classList.toggle("click", !!pickable);
  morphNumber(rec.reqTd, int(g.requests), g.requests, { duration: dur });
  morphNumber(rec.attTd, int(g.attempts), g.attempts, { duration: dur });
  morphNumber(rec.sessTd, int(g.sessions), g.sessions, { duration: dur });
  morphNumber(rec.inTd, tok(g.input), g.input, { duration: dur });
  morphNumber(rec.crSpan, tok(g.cache_read), g.cache_read, { duration: dur });
  const cw = (g.cache_write || 0) + (g.cache_write_long || 0);
  morphNumber(rec.cwSpan, tok(cw), cw, { duration: dur });
  morphNumber(rec.outTd, tok(g.output), g.output, { duration: dur });
  rec.failTd.classList.toggle("bad", !!g.failed);
  rec.failTd.classList.toggle("dim", !g.failed);
  morphNumber(rec.failTd, int(g.failed), g.failed, { duration: dur });
  const costText = !g.attempts ? "—" : money(g.cost_micros, g.unpriced);
  rec.costSpan.classList.toggle("dim", costText === "—");
  rec.costSpan.classList.toggle("cost", costText !== "—");
  morphNumber(rec.costSpan, costText, g.attempts ? g.cost_micros : NaN, { duration: dur });
  rec.unpDiv.hidden = !g.unpriced;
  if (g.unpriced) morphNumber(rec.unpNum, int(g.unpriced), g.unpriced, { duration: dur });
  else morphReset(rec.unpNum);
}

function makeUsageRow(g, foot, onPick, dur) {
  const reqTd = h("td.n.ug-req");
  const attTd = h("td.n.ug-att");
  const sessTd = h("td.n.ug-sess");
  const inTd = h("td.n.ug-in");
  const crSpan = h("span");
  const cwSpan = h("span");
  const cacheTd = h("td.n.dim.ug-cache", crSpan, " / ", cwSpan);
  const outTd = h("td.n.ug-out");
  const failTd = h("td.n.ug-fail");
  const costSpan = h("span");
  const unpNum = h("span");
  const unpDiv = h("div.unpriced", { title: "no price; not in the total", hidden: true }, unpNum, " unpriced");
  const costTd = h("td.n.ug-cost", costSpan, unpDiv);
  const rec = { tr: null, foot, item: g, onPick: null, reqTd, attTd, sessTd, inTd, crSpan, cwSpan, outTd, failTd, costSpan, unpDiv, unpNum };
  rec.tr = h("tr", { onclick: () => rec.onPick?.(rec.item) },
    h("td.m.ug-name", foot ? "total" : g.label), reqTd, attTd, sessTd, inTd, cacheTd, outTd, failTd, costTd);
  patchUsageRow(rec, g, onPick, dur);
  return rec;
}

export class UsageView extends Filtered {
  constructor(search, refresh) {
    super("usage", "u", search, refresh);
    this.prevRange = null;
    this.groupsCache = null;
    this.lastUsage = null;
    this.heatmap = new Heatmap(dayStr => this.pickDay(dayStr));
  }

  redrawTimes() {
    super.redrawTimes();
    if (this.lastUsage) {
      const { u, by } = this.lastUsage;
      fill($("#u-title"), `Usage by ${by}`, h("small", `${stamp(u.since)} to ${stamp(u.until)}`));
    }
    this.heatmap.refreshTZ();
  }

  onShow() {
    this.heatmap.ensureScrolled();
  }

  pickDay(dayStr) {
    const cur = range("usage");
    const curDay = selectedDayFromRange(cur, this.heatmap.tz);
    if (curDay === dayStr) {
      const restore = this.prevRange || { since: defaultSince("usage"), from: "", to: "" };
      this.prevRange = null;
      setParams("usage", restore);
      return;
    }
    if (!curDay) {
      this.prevRange = { since: cur.since || "", from: cur.from || "", to: cur.to || "" };
    }
    const { from, to } = dayRange(dayStr, this.heatmap.tz);
    setParams("usage", { since: "", from, to });
  }

  renderGroups(groups, total, by, onPick) {
    const el = $("#u-groups");
    if (!groups.length) {
      this.groupsCache = null;
      fill(el, usageTable(groups, total, by, onPick));
      return;
    }
    const keySig = `${by}|${groups.map(g => g.label).join("\0")}`;
    const c = this.groupsCache;
    if (c && c.table.isConnected) {
      if (c.byTh.textContent !== by) c.byTh.textContent = by;
      if (c.keySig === keySig) {
        groups.forEach((g, i) => patchUsageRow(c.rows[i], g, onPick, 220));
      } else {
        c.rows = groups.map(g => makeUsageRow(g, false, onPick, 220));
        c.tbody.replaceChildren(...c.rows.map(r => r.tr));
        c.keySig = keySig;
      }
      patchUsageRow(c.foot, total, null, 240);
      return;
    }
    const byTh = h("th", by);
    const rows = groups.map(g => makeUsageRow(g, false, onPick, 220));
    const foot = makeUsageRow(total, true, null, 240);
    const tbody = h("tbody", rows.map(r => r.tr));
    const table = h("table.usage-groups",
      h("thead", h("tr", byTh, h("th.n", "requests"), h("th.n", { title: "incl. failovers" }, "attempts"),
        h("th.n", "sessions"), h("th.n", { title: "excl. cache" }, "in"), h("th.n", "cache r / w"),
        h("th.n", { title: "incl. reasoning" }, "out"), h("th.n", "failed"), h("th.n", "cost"))),
      tbody,
      h("tfoot", foot.tr));
    fill(el, table);
    this.groupsCache = { table, byTh, tbody, rows, foot, keySig };
  }

  async load(lists, signal) {
    const p = params();
    const by = p.get("by") || "key";
    this.filters(lists, by);
    const hmPromise = this.heatmap.load(
      { key: p.get("key"), model: p.get("model"), account: p.get("account") },
      range("usage"),
      signal,
    );
    const u = await get("/api/usage" + query({ ...filterQuery("usage"), by }), { signal });
    if (signal?.aborted) return;
    this.lastUsage = { u, by };
    fill($("#u-title"), `Usage by ${by}`, h("small", `${stamp(u.since)} to ${stamp(u.until)}`));
    this.renderGroups(u.groups, u.total, by, by === "day" ? null : g => {
      const np = params();
      np.set(by, g.label);
      np.set("by", GROUPS.find(x => x !== by && !np.get(x)) || "day");
      location.hash = `#usage?${np}`;
    });
    await this.pager.load(signal);
    await hmPromise;
  }
}

export class RequestsView extends Filtered {
  constructor(search, refresh) {
    super("requests", "r", search, refresh);
    this.scrubBtn = $("#r-scrubbed");
    if (this.scrubBtn) {
      this.scrubBtn.addEventListener("click", () => {
        const on = params().get("scrubbed") === "1";
        setParams("requests", { scrubbed: on ? "" : "1" });
      });
    }
  }

  async load(lists, signal) {
    this.filters(lists, null);
    if (this.scrubBtn) this.scrubBtn.setAttribute("aria-pressed", String(params().get("scrubbed") === "1"));
    await this.pager.load(signal);
  }
}
