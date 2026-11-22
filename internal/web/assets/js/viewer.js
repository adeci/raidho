import { $, h, fill, tick, showView, element } from "./dom.js";
import { get, conn, onConn } from "./api.js";
import { setServerNow, ago, span } from "./fmt.js";
import { renderOverview, renderSide, live } from "./overview.js";
import { accountsTable, modelsTable, keysTable, learn, elOf } from "./tables.js";
import { Feed } from "./feed.js";
import { UsageView, RequestsView } from "./usage.js";
import { Search } from "./search.js";

// Refresh interval per view in ms while the page is visible.
const EVERY = { overview: 5e3, usage: 30e3, accounts: 5e3, models: 60e3, keys: 15e3, requests: 15e3 };

const data = { accounts: [], models: [], keys: [], upstreams: [], at: {} };
let feed = null;

// fetchList returns the cached list unless it is older than maxAge ms.
async function fetchList(name, maxAge) {
  if (Date.now() - (data.at[name] || 0) < maxAge) return data[name];
  const res = await get("/api/" + name);
  setServerNow(res.now);
  data[name] = res[name];
  data.at[name] = Date.now();
  if (name === "accounts" && learn(res.accounts)) feed?.redraw();
  if (name === "models") data.upstreams = res.upstreams;
  return data[name];
}

const byValue = (a, b) => a.value.localeCompare(b.value);
const lists = () => ({
  key: data.keys.map(k => ({ value: k.name })).sort(byValue),
  model: [...new Map(data.models.map(m => [m.id, { value: m.id, el: elOf(m.upstream) }])).values()].sort(byValue),
  account: data.accounts.map(a => ({ value: a.alias, el: element(a.kind, a.auth) })).sort(byValue),
});
const allLists = () => Promise.all([fetchList("accounts", 60e3), fetchList("models", 60e3), fetchList("keys", 60e3)]);

const searches = {};
for (const name of ["usage", "accounts", "models", "keys", "requests"]) searches[name] = new Search($(`[data-view="${name}"]`));
const usage = new UsageView(searches.usage, refresh);
const requests = new RequestsView(searches.requests, refresh);

const LOAD = {
  async overview() {
    const [o, accounts] = await Promise.all([get("/api/overview"), fetchList("accounts", 0)]);
    setServerNow(o.now);
    fill($("#host"), o.hostname || location.host);
    renderOverview(o, accounts);
    footer(o.prices, o.catalog);
    const [models, keys] = await Promise.all([fetchList("models", 30e3), fetchList("keys", 5e3)]);
    renderSide(models, keys);
  },
  async usage() {
    await allLists();
    await usage.load(lists());
  },
  async requests() {
    await allLists();
    await requests.load(lists());
  },
  async accounts() {
    fill($("#a-table"), accountsTable(await fetchList("accounts", 0)));
  },
  async models() {
    await fetchList("accounts", 60e3);
    const [models, prices] = await Promise.all([fetchList("models", 0), get("/api/prices")]);
    fill($("#m-table"), modelsTable(models));
    footer(prices.status, data.upstreams);
  },
  async keys() {
    fill($("#k-table"), keysTable(await fetchList("keys", 0)));
  },
};

function footer(prices, catalog) {
  const p = prices || {};
  fill($("#footer"),
    h("span", { class: p.error ? "warn" : null }, p.error
      ? `prices: fetch failed ${ago(p.error_at)} (${p.error})`
      : p.fetched_at ? `prices ${ago(p.fetched_at)}` : "no prices yet"),
    (catalog || []).filter(c => c.error).map(c => h("span.warn", `${c.upstream}: model list failed ${ago(c.error_at)} (${c.error})`)));
}

const view = () => {
  const name = location.hash.slice(1).split("?")[0];
  return name in LOAD ? name : "overview";
};

let timer = 0;
async function refresh() {
  clearTimeout(timer);
  const name = view();
  try {
    await LOAD[name]();
    searches[name]?.apply();
    $("#error")?.remove();
  } catch (e) {
    const el = $("#error") || $("main").insertAdjacentElement("afterbegin", h("p.error", { id: "error", role: "alert" }));
    fill(el, `Could not load ${name}: ${e.message}`);
  }
  if (!document.hidden && name === view()) timer = setTimeout(refresh, EVERY[name]);
}

// Age goes in the tooltip: a ticking "updated 3s ago" only distracts.
function connState() {
  const el = $("#conn");
  el.className = "conn " + (conn.error ? "down" : conn.at ? "ok" : "");
  el.textContent = conn.error ? "disconnected" : conn.at ? "live" : "connecting";
  el.title = conn.error || (conn.at ? `updated ${span(Date.now() - conn.at)} ago` : "");
}

fill($("#host"), location.host);
onConn(connState);
// The overview applies live events between its polls while it is in view.
feed = new Feed($("#feed"), $("#feed-em"), (type, x, prev) => {
  if (type === "snapshot" || (view() === "overview" && !document.hidden)) live(type, x, prev);
});
document.addEventListener("keydown", e => {
  const search = searches[view()];
  if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey || !search || e.target.closest?.("input")) return;
  e.preventDefault();
  search.input.focus();
  search.input.select();
});
window.addEventListener("hashchange", () => { showView(view()); refresh(); });
document.addEventListener("visibilitychange", () => { if (!document.hidden) refresh(); });
// A quota window that resets redraws the view: from then on it reads as reset.
setInterval(() => {
  if (tick()) refresh();
  connState();
}, 1000);
showView(view());
refresh();
