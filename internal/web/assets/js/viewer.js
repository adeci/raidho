import { $, h, fill, tick, showView, element, initClockToggle, syncClockToggle } from "./dom.js";
import { get, post, query, conn, onConn, onAssetsChange } from "./api.js";
import { setServerTime, onTimeFormatChange, ago, span } from "./fmt.js";
import { activitySpan, initActivitySpan, initActivityMetric, initUsagePanel, usageSeriesParams, renderOverview, redrawOverviewTimes, renderUsageSeries, renderSide, setInFlight, setFeedLive, setLiveTotals } from "./overview.js";
import { accountsTable, modelsTable, keysTable, keyLabels, learn, elOf, formatQuotaRefresh } from "./tables.js";
import { Feed } from "./feed.js";
import { UsageView, RequestsView } from "./usage.js";
import { Search } from "./search.js";

// Refresh interval per view in ms while the page is visible.
const EVERY = { overview: 10e3, usage: 30e3, accounts: 5e3, models: 60e3, keys: 15e3, requests: 15e3 };

const data = { accounts: [], models: [], keys: [], upstreams: [], at: {} };
let feed = null;
let refreshBusy = false;
let refreshClear = 0;

function setAdmin(flag) {
  const show = !!flag;
  for (const el of document.querySelectorAll("[data-admin-quota]")) el.hidden = !show;
}

function setRefreshMsg(text, tone = "", detail = "", autoClear = true) {
  clearTimeout(refreshClear);
  refreshClear = 0;
  for (const el of document.querySelectorAll("[data-refresh-msg]")) {
    el.className = "refresh-msg" + (tone ? " " + tone : "");
    el.textContent = text;
    el.title = detail || "";
  }
  if (text && autoClear) {
    refreshClear = setTimeout(() => setRefreshMsg(""), 8000);
  }
}

async function refreshQuotas() {
  if (refreshBusy) return;
  refreshBusy = true;
  const btns = [...document.querySelectorAll("[data-refresh-quota]")];
  for (const b of btns) {
    b.disabled = true;
    b.textContent = "Refreshing…";
  }
  setRefreshMsg("", "", "", false);
  try {
    let result;
    try {
      const res = await post("/api/admin/accounts/refresh-quota");
      result = formatQuotaRefresh(res);
    } catch (e) {
      if (e?.status === 401) {
        setAdmin(false);
        setRefreshMsg("", "", "", false);
      } else {
        setRefreshMsg(e?.message || "Refresh failed", "error", "", true);
      }
      return;
    }
    data.at.accounts = 0;
    try { await refresh(); } catch {}
    setRefreshMsg(result.text, result.tone, result.detail, true);
  } finally {
    refreshBusy = false;
    for (const b of btns) {
      b.disabled = false;
      b.textContent = "Refresh quota";
    }
  }
}

// fetchList returns the cached list unless it is older than maxAge ms.
async function fetchList(name, maxAge, signal) {
  if (Date.now() - (data.at[name] || 0) < maxAge) return data[name];
  const res = await get("/api/" + name, { signal });
  setServerTime(res);
  data[name] = res[name];
  data.at[name] = Date.now();
  if (name === "accounts") {
    setAdmin(!!res.admin);
    if (learn(res.accounts)) feed?.redraw();
  }
  if (name === "models") data.upstreams = res.upstreams;
  return data[name];
}

const byValue = (a, b) => a.value.localeCompare(b.value);
const lists = () => {
  const labels = keyLabels(data.keys);
  const key = [...data.keys]
    .sort((a, b) => !!a.revoked_at - !!b.revoked_at || (labels.get(a.id) || a.name).localeCompare(labels.get(b.id) || b.name))
    .map(k => {
      const value = labels.get(k.id) || k.name;
      return k.revoked_at ? { value, text: `${value} (revoked)` } : { value };
    });
  return {
    key,
    model: [...new Map(data.models.map(m => [m.id, { value: m.id, el: elOf(m.upstream) }])).values()].sort(byValue),
    account: data.accounts.map(a => ({ value: a.alias, el: element(a.kind, a.auth) })).sort(byValue),
  };
};
const allLists = signal => Promise.all([fetchList("accounts", 60e3, signal), fetchList("models", 60e3, signal), fetchList("keys", 60e3, signal)]);

const searches = {};
for (const name of ["usage", "accounts", "models", "keys", "requests"]) searches[name] = new Search($(`[data-view="${name}"]`));
const usage = new UsageView(searches.usage, refresh);
const requests = new RequestsView(searches.requests, refresh);

let keysRevokedOpen = false;
let usageCtrl = null;
let usageGen = 0;

async function fetchUsageSeries(signal) {
  usageCtrl?.abort();
  const ac = (usageCtrl = new AbortController());
  const onAbort = () => ac.abort();
  signal?.addEventListener("abort", onAbort, { once: true });
  const id = ++usageGen;
  try {
    const res = await get("/api/usage/series" + query(usageSeriesParams()), { signal: ac.signal });
    if (id !== usageGen || ac.signal.aborted) return null;
    return res;
  } catch (e) {
    if (e?.name === "AbortError") {
      if (signal?.aborted) throw e;
      return null;
    }
    throw e;
  } finally {
    signal?.removeEventListener("abort", onAbort);
  }
}

const LOAD = {
  async overview(signal) {
    const [o, accounts, series] = await Promise.all([
      get("/api/overview" + query({ span: activitySpan() }), { signal }),
      fetchList("accounts", 0, signal),
      fetchUsageSeries(signal).catch(e => {
        if (e?.name === "AbortError") throw e;
        return null;
      }),
    ]);
    if (signal?.aborted) return;
    setServerTime(o);
    renderOverview(o, accounts);
    feed?.reconcile(o);
    if (series) renderUsageSeries(series);
    footer(o.prices, o.catalog);
    const models = await fetchList("models", 30e3, signal);
    if (signal?.aborted) return;
    renderSide(models);
  },
  async usage(signal) {
    await allLists(signal);
    await usage.load(lists(), signal);
  },
  async requests(signal) {
    await allLists(signal);
    await requests.load(lists(), signal);
  },
  async accounts(signal) {
    const accounts = await fetchList("accounts", 0, signal);
    if (signal?.aborted) return;
    fill($("#a-table"), accountsTable(accounts));
  },
  async models(signal) {
    await fetchList("accounts", 60e3, signal);
    const [models, prices] = await Promise.all([fetchList("models", 0, signal), get("/api/prices", { signal })]);
    if (signal?.aborted) return;
    fill($("#m-table"), modelsTable(models));
    footer(prices.status, data.upstreams);
  },
  async keys(signal) {
    const keys = await fetchList("keys", 0, signal);
    if (signal?.aborted) return;
    fill($("#k-table"), keysTable(keys, {
      revokedOpen: keysRevokedOpen,
      onToggleRevoked: open => {
        if (!searches.keys.input.value.trim()) keysRevokedOpen = open;
      },
    }));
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
let gen = 0;
let ctrl = null;
async function refresh() {
  clearTimeout(timer);
  timer = 0;
  ctrl?.abort();
  const ac = (ctrl = new AbortController());
  const id = ++gen;
  const name = view();
  try {
    await LOAD[name](ac.signal);
    if (id !== gen) return;
    searches[name]?.apply();
    $("#error")?.remove();
  } catch (e) {
    if (id !== gen || e?.name === "AbortError") return;
    const el = $("#error") || $("main").insertAdjacentElement("afterbegin", h("p.error", { id: "error", role: "alert" }));
    fill(el, `Could not load ${name}: ${e.message}`);
  }
  if (id === gen && !document.hidden && name === view()) {
    clearTimeout(timer);
    timer = setTimeout(refresh, EVERY[name]);
  }
}

// Age goes in the tooltip: a ticking "updated 3s ago" only distracts.
function connState() {
  const el = $("#conn");
  const cls = "conn " + (conn.error ? "down" : conn.at ? "ok" : "");
  const txt = conn.error ? "disconnected" : conn.at ? "live" : "connecting";
  const tip = conn.error || (conn.at ? `updated ${span(Date.now() - conn.at)} ago` : "");
  if (el.className !== cls) el.className = cls;
  if (el.textContent !== txt) el.textContent = txt;
  if (el.title !== tip) el.title = tip;
}

const RELOAD_GUARD_KEY = "raidho-asset-reload-at";
const RELOAD_GUARD_MS = 30_000;
let pendingAssetReload = false;

function maybeReloadForAssets() {
  if (!pendingAssetReload || document.hidden) return;
  if (document.activeElement?.closest?.("input, textarea, select")) return;
  const t = Date.now();
  try {
    const prev = Number(sessionStorage.getItem(RELOAD_GUARD_KEY)) || 0;
    if (prev && t - prev < RELOAD_GUARD_MS) return;
    sessionStorage.setItem(RELOAD_GUARD_KEY, String(t));
  } catch {}
  pendingAssetReload = false;
  location.reload();
}

onAssetsChange(() => {
  pendingAssetReload = true;
  maybeReloadForAssets();
});
document.addEventListener("focusout", () => {
  if (pendingAssetReload) setTimeout(maybeReloadForAssets, 0);
});

onConn(connState);
initClockToggle();
onTimeFormatChange(() => {
  syncClockToggle();
  redrawOverviewTimes();
  feed?.redraw();
  const name = view();
  if (name === "accounts" && data.at.accounts) {
    fill($("#a-table"), accountsTable(data.accounts));
    searches.accounts?.apply();
  } else if (name === "keys" && data.at.keys) {
    fill($("#k-table"), keysTable(data.keys, {
      revokedOpen: keysRevokedOpen,
      onToggleRevoked: open => {
        if (!searches.keys.input.value.trim()) keysRevokedOpen = open;
      },
    }));
    searches.keys?.apply();
  } else if (name === "usage") {
    usage.redrawTimes();
  } else if (name === "requests") {
    requests.redrawTimes();
  }
});
initActivityMetric();
initActivitySpan(() => refresh());
initUsagePanel(async () => {
  try {
    const res = await fetchUsageSeries();
    if (res) {
      renderUsageSeries(res);
      $("#error")?.remove();
    }
  } catch (e) {
    if (e?.name === "AbortError") return;
    const el = $("#error") || $("main").insertAdjacentElement("afterbegin", h("p.error", { id: "error", role: "alert" }));
    fill(el, `Could not load usage: ${e.message}`);
  }
});
feed = new Feed($("#feed"), $("#feed-em"), setInFlight, setFeedLive, setLiveTotals);
for (const btn of document.querySelectorAll("[data-refresh-quota]")) btn.addEventListener("click", refreshQuotas);
document.addEventListener("keydown", e => {
  const search = searches[view()];
  if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey || !search || e.target.closest?.("input")) return;
  e.preventDefault();
  search.input.focus();
  search.input.select();
});
function activateView() {
  const name = view();
  showView(name);
  if (name === "usage") usage.onShow();
}
window.addEventListener("hashchange", () => { activateView(); refresh(); });
window.addEventListener("online", () => {
  feed.ensureLive();
  if (!document.hidden) refresh();
});
document.addEventListener("visibilitychange", () => {
  if (document.hidden) {
    clearTimeout(timer);
    timer = 0;
  } else {
    maybeReloadForAssets();
    feed.ensureLive();
    refresh();
  }
});
// A quota window that resets redraws the view: from then on it reads as reset.
setInterval(() => {
  if (tick() && !document.hidden) refresh();
  connState();
}, 1000);
activateView();
refresh();
