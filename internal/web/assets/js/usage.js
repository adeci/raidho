import { $, h, s, fill, seg } from "./dom.js";
import { get, query } from "./api.js";
import { stamp } from "./fmt.js";
import { usageTable, requestsTable } from "./tables.js";
import { Combo } from "./pop.js";
import { rangePicker } from "./range.js";
import { Heatmap, dayRange, selectedDayFromRange } from "./heatmap.js";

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
  }

  // Redraws only when the hash or the lists change, and never under an open
  // popover. Focus stays on the same control.
  filters(lists, group) {
    const sig = location.hash + JSON.stringify(lists);
    if (this.sig === sig || this.controls.querySelector(".pop:not([hidden])")) return;
    this.sig = sig;
    const view = this.view, p = params();
    const buttons = () => [...this.controls.querySelectorAll("button")];
    const focused = buttons().indexOf(document.activeElement);
    const hasFilter = !!(p.get("key") || p.get("model") || p.get("account") || (view === "requests" && p.get("scrubbed") === "1"));
    fill(this.controls,
      h("div.f", "time", h("span.when", rangePicker(range(view), r => setParams(view, { since: r.since, from: r.from, to: r.to })), this.reload)),
      group ? h("div.f", "group by", seg("group by", GROUPS.map(g => [g, g]), group, g => setParams(view, { by: g }))) : null,
      ["key", "model", "account"].map(k => h("div.f", k, new Combo(k, lists[k], p.get(k) || "", v => setParams(view, { [k]: v })).el)),
      hasFilter ? h("button.btn.clear-btn", {
        type: "button",
        title: view === "requests" ? "Clear filters" : "Clear key, model and account filters",
        onclick: () => setParams(view, view === "requests" ? { key: "", model: "", account: "", scrubbed: "" } : { key: "", model: "", account: "" }),
      }, "clear") : null);
    buttons()[focused]?.focus();
  }
}

export class UsageView extends Filtered {
  constructor(search, refresh) {
    super("usage", "u", search, refresh);
    this.prevRange = null;
    this.heatmap = new Heatmap(dayStr => this.pickDay(dayStr));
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
    fill($("#u-title"), `Usage by ${by}`, h("small", `${stamp(u.since)} to ${stamp(u.until)}`));
    fill($("#u-groups"), usageTable(u.groups, u.total, by, by === "day" ? null : g => {
      const np = params();
      np.set(by, g.label);
      np.set("by", GROUPS.find(x => x !== by && !np.get(x)) || "day");
      location.hash = `#usage?${np}`;
    }));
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
