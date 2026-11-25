import { $, h, s, fill, seg } from "./dom.js";
import { get, query } from "./api.js";
import { stamp } from "./fmt.js";
import { usageTable, requestsTable } from "./tables.js";
import { Combo } from "./pop.js";
import { rangePicker } from "./range.js";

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
  location.hash = `#${view}?${p}`;
}

const defaultSince = view => (view === "usage" ? "24h" : "1h");

function range(view) {
  const p = params();
  return p.get("from") ? { from: p.get("from"), to: p.get("to") || "" } : { since: p.get("since") || defaultSince(view) };
}

function filterQuery(view) {
  const p = params();
  return { ...range(view), key: p.get("key"), model: p.get("model"), account: p.get("account") };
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
    this.hash = "";
    this.ctrl = null;
    this.gen = 0;
  }

  async page(nextBefore, nextStack) {
    this.ctrl?.abort();
    const ac = (this.ctrl = new AbortController());
    try {
      await this.load(ac.signal, { before: nextBefore, stack: nextStack });
      $("#error")?.remove();
    } catch (e) {
      if (e?.name === "AbortError") return;
      const el = $("#error") || $("main").insertAdjacentElement("afterbegin", h("p.error", { id: "error", role: "alert" }));
      fill(el, `Could not load ${this.view}: ${e.message}`);
    }
  }

  async load(signal, target) {
    if (this.hash !== location.hash) {
      this.hash = location.hash;
      this.stack = [];
      this.before = 0;
    }
    const id = ++this.gen;
    const before = target ? target.before : this.before;
    const stack = target ? target.stack : this.stack;
    const res = await get("/api/requests" + query({ ...filterQuery(this.view), limit: PAGE, before: before || "" }), { signal });
    if (signal?.aborted || id !== this.gen) return;
    this.before = before;
    this.stack = stack;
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
    const hasFilter = !!(p.get("key") || p.get("model") || p.get("account"));
    fill(this.controls,
      h("div.f", "time", h("span.when", rangePicker(range(view), r => setParams(view, { since: r.since, from: r.from, to: r.to })), this.reload)),
      group ? h("div.f", "group by", seg("group by", GROUPS.map(g => [g, g]), group, g => setParams(view, { by: g }))) : null,
      ["key", "model", "account"].map(k => h("div.f", k, new Combo(k, lists[k], p.get(k) || "", v => setParams(view, { [k]: v })).el)),
      hasFilter ? h("button.btn", { type: "button", title: "Clear key, model and account filters", onclick: () => setParams(view, { key: "", model: "", account: "" }) }, "clear") : null);
    buttons()[focused]?.focus();
  }
}

export class UsageView extends Filtered {
  constructor(search, refresh) {
    super("usage", "u", search, refresh);
  }

  async load(lists, signal) {
    const by = params().get("by") || "key";
    this.filters(lists, by);
    const u = await get("/api/usage" + query({ ...filterQuery("usage"), by }), { signal });
    if (signal?.aborted) return;
    fill($("#u-title"), `Usage by ${by}`, h("small", `${stamp(u.since)} to ${stamp(u.until)}`));
    fill($("#u-groups"), usageTable(u.groups, u.total, by, by === "day" ? null : g => {
      const p = params();
      p.set(by, g.label);
      p.set("by", GROUPS.find(x => x !== by && !p.get(x)) || "day");
      location.hash = `#usage?${p}`;
    }));
    await this.pager.load(signal);
  }
}

export class RequestsView extends Filtered {
  constructor(search, refresh) {
    super("requests", "r", search, refresh);
  }

  async load(lists, signal) {
    this.filters(lists, null);
    await this.pager.load(signal);
  }
}
