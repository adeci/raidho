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
  }

  async load() {
    if (this.hash !== location.hash) {
      this.hash = location.hash;
      this.stack = [];
      this.before = 0;
    }
    const res = await get("/api/requests" + query({ ...filterQuery(this.view), limit: PAGE, before: this.before || "" }));
    fill(this.target, requestsTable(res.attempts));
    this.search.apply();
    const older = res.next_before;
    fill(this.el,
      h("button.btn.small", { type: "button", disabled: !this.stack.length, onclick: () => { this.before = this.stack.pop(); this.load(); } }, "newer"),
      h("button.btn.small", { type: "button", disabled: !older, onclick: () => { this.stack.push(this.before); this.before = older; this.load(); } }, "older"),
      h("span", this.stack.length ? `page ${this.stack.length + 1}` : "newest first"));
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
    fill(this.controls,
      h("div.f", "time", h("span.when", rangePicker(range(view), r => setParams(view, { since: r.since, from: r.from, to: r.to })), this.reload)),
      group ? h("div.f", "group by", seg("group by", GROUPS.map(g => [g, g]), group, g => setParams(view, { by: g }))) : null,
      ["key", "model", "account"].map(k => h("div.f", k, new Combo(k, lists[k], p.get(k) || "", v => setParams(view, { [k]: v })).el)));
    buttons()[focused]?.focus();
  }
}

export class UsageView extends Filtered {
  constructor(search, refresh) {
    super("usage", "u", search, refresh);
  }

  async load(lists) {
    const by = params().get("by") || "key";
    this.filters(lists, by);
    const u = await get("/api/usage" + query({ ...filterQuery("usage"), by }));
    fill($("#u-title"), `Usage by ${by}`, h("small", `${stamp(u.since)} to ${stamp(u.until)}`));
    fill($("#u-groups"), usageTable(u.groups, u.total, by, by === "day" ? null : g => {
      const p = params();
      p.set(by, g.label);
      p.set("by", GROUPS.find(x => x !== by && !p.get(x)) || "day");
      location.hash = `#usage?${p}`;
    }));
    await this.pager.load();
  }
}

export class RequestsView extends Filtered {
  constructor(search, refresh) {
    super("requests", "r", search, refresh);
  }

  async load(lists) {
    this.filters(lists, null);
    await this.pager.load();
  }
}
