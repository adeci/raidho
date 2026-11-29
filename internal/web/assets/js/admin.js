import { $, fill, tick, showView, initClockToggle, syncClockToggle } from "./dom.js";
import { get, post, onConn, conn } from "./api.js";
import { setServerTime, onTimeFormatChange } from "./fmt.js";
import { keysView } from "./admin-keys.js";
import { accountsView } from "./admin-accounts.js";
import { upstreamsView, catalogView } from "./admin-upstreams.js";

const VIEWS = { keys: keysView, accounts: accountsView, upstreams: upstreamsView, catalog: catalogView };
const EVERY = { keys: 15e3, accounts: 5e3, upstreams: 60e3, catalog: 30e3 };

const view = () => {
  const name = location.hash.slice(1);
  return name in VIEWS ? name : "keys";
};

function status(el, message, ok) {
  el.className = message ? "status " + (ok ? "ok" : "error") : "status";
  el.textContent = message;
}

// act resolves to the answer, true for an empty one, or null on failure.
async function act(el, fn, done) {
  try {
    const res = (await fn()) ?? true;
    const ok = !(res && typeof res === "object" && (res.error || res.models_error));
    status(el, typeof done === "function" ? done(res) : done || "", ok);
    await refresh(true);
    return res;
  } catch (e) {
    if (e.status === 401) showLogin("Session expired.");
    else status(el, e.message, false);
    return null;
  }
}

const ctx = { status, act, refresh, onUnauthorized: () => showLogin("Session expired.") };

let timer = 0;
let gen = 0;
let ctrl = null;
async function refresh(force = false) {
  clearTimeout(timer);
  timer = 0;
  ctrl?.abort();
  const ac = (ctrl = new AbortController());
  const id = ++gen;
  const name = view();
  try {
    const res = await VIEWS[name].load(ctx, ac.signal, force);
    if (id !== gen) return;
    if (res) setServerTime(res);
  } catch (e) {
    if (id !== gen || e?.name === "AbortError") return;
    if (e.status === 401) return showLogin("Session expired.");
  }
  if (id === gen && !document.hidden && !$("#admin").hidden && name === view()) {
    clearTimeout(timer);
    timer = setTimeout(() => refresh(), EVERY[name]);
  }
}

function showLogin(message) {
  clearTimeout(timer);
  timer = 0;
  ctrl?.abort();
  ctrl = null;
  gen++;
  accountsView.cancel();
  $("#admin").hidden = true;
  $("#login").hidden = false;
  fill($("#login-status"), message);
  $("#password").focus();
}

function showAdmin() {
  $("#login").hidden = true;
  $("#admin").hidden = false;
  showView(view());
  refresh();
}

$("#login-form").addEventListener("submit", async e => {
  e.preventDefault();
  const button = e.target.querySelector("button");
  button.disabled = true;
  fill($("#login-status"), "checking…");
  try {
    await post("/api/admin/login", { password: $("#password").value });
    $("#password").value = "";
    showAdmin();
  } catch (err) {
    fill($("#login-status"), err.message);
  } finally {
    button.disabled = false;
  }
});

$("#logout").addEventListener("click", async () => {
  await post("/api/admin/logout").catch(() => {});
  showLogin("Logged out.");
});

onConn(() => {
  const el = $("#conn");
  el.className = "conn " + (conn.error ? "down" : "ok");
  el.textContent = conn.error ? "disconnected" : "connected";
  el.title = conn.error || "";
});
initClockToggle();
onTimeFormatChange(() => {
  syncClockToggle();
  if ($("#admin").hidden) return;
  VIEWS[view()]?.redrawTimes?.(ctx);
});
window.addEventListener("hashchange", () => { showView(view()); if (!$("#admin").hidden) refresh(); });
document.addEventListener("visibilitychange", () => {
  if (document.hidden) {
    clearTimeout(timer);
    timer = 0;
  } else if (!$("#admin").hidden) {
    refresh();
  }
});
// A quota window that resets redraws the view: from then on it reads as reset.
setInterval(() => { if (tick() && !document.hidden && !$("#admin").hidden) refresh(); }, 1000);

get("/api/admin/session").then(showAdmin, e => showLogin(e.status === 401 ? "" : e.message));
