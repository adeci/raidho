import { h, s, fill, glyph, elapsed } from "./dom.js";
import { plural, tok, usd, hms, dur, stamp, setServerTime } from "./fmt.js";
import { elOf, cacheShare, prompt, scrubBadge } from "./tables.js";

// Finished attempts kept below the ones in flight.
const MAX = 80;
const WATCH_MS = 5000;
const STALE_PING_MS = 35_000;
const STALE_CONNECT_MS = 15_000;
const ENSURE_STALE_MS = 20_000;
const RECONCILE_STALE_MS = 15_000;
const RETRY_BASE_MS = 1000;
const RETRY_MAX_MS = 15_000;
const STALE_GRACE_MS = 3000;
const OUTCOME_CLASS = { completed: "ok", client_closed: "dim", probe: "probe", incomplete: "warn", truncated: "warn" };

function activeSig(map) {
  if (!map.size) return "";
  return [...map.entries()]
    .sort((a, b) => a[0].localeCompare(b[0]))
    .map(([k, v]) => `${k}:${v.waiting}:${v.streaming}`)
    .join(";");
}

function localNote(a) {
  if (a.outcome === "probe") return "answered locally (health probe)";
  if (a.error_code === "client_fallback") return "refused locally (client fallback)";
  return "refused by the router";
}

// state is waiting or streaming while in flight, then the outcome, led by
// the status when it is an error and replaced by the error code if any.
function state(a) {
  const badge = a.scrub_hits > 0 ? scrubBadge(a.scrub_hits, a.scrub_action === "block" || a.error_code === "secret_blocked") : null;
  if (a.in_flight) {
    const out = a.ttft_ms != null;
    return h("span.f-state.run", { class: out ? "out" : null }, h("span.f-state-txt", out ? "streaming" : "waiting"), badge);
  }
  const fallback = a.error_code === "client_fallback";
  const failed = a.status >= 400 && !fallback;
  const label = fallback
    ? "client fallback"
    : !failed && a.outcome === "probe"
      ? "probe ok"
      : (a.error_code || (a.outcome || "ended").replaceAll("_", " "));
  const text = [failed ? a.status : null, label].filter(Boolean).join(" ");
  const cls = fallback ? "dim" : failed ? "bad" : OUTCOME_CLASS[a.outcome] || "bad";
  return h("span.f-state", { class: cls }, h("span.f-state-txt", text), badge);
}

const detailLines = a => [
  `${stamp(a.ts)}, request ${a.request_id}`,
  `${a.route}${a.stream ? ", streamed" : ""}${a.client ? " from " + a.client : ""}`,
  a.upstream ? `${a.upstream}${a.account && a.account !== a.upstream ? " account " + a.account : ""}${a.sticky ? ", " + a.sticky : ""}` : localNote(a),
  a.ttft_ms != null ? `ttft ${dur(a.ttft_ms)}${!a.in_flight && a.duration_ms != null ? " · duration " + dur(a.duration_ms) : ""}` : null,
  a.in_flight ? null : `status ${a.status || "none"}, ${a.outcome}${a.error_code ? ", " + a.error_code : ""}`,
  a.scrub_hits > 0 ? `scrubbed: ${plural(a.scrub_hits, "secret")} (${a.scrub_action === "block" || a.error_code === "secret_blocked" ? "blocked" : "redacted"})` : null,
].filter(Boolean);

const detail = a => detailLines(a).join("\n");

function cells(a) {
  const done = !a.in_flight;
  const counted = done && (a.input != null || a.output != null);
  const cost = a.cost_micros != null ? usd(a.cost_micros) : counted ? "—" : "";
  return [
    h("div.r-main",
      h("span.f-model", { title: a.model }, a.model ? [a.upstream ? glyph(elOf(a.upstream)) : s("svg", { class: "el", "aria-hidden": "true" }), a.model] : "—"),
      state(a),
      h("span.num.f-dur", done ? dur(a.duration_ms) : elapsed(a.ts)),
      h("span.num.f-cost", { class: cost === "—" ? "dim" : "cost", title: cost === "—" ? "no price" : null }, done ? cost : "")),
    h("div.r-meta",
      h("span.dim.f-ts", hms(a.ts)),
      h("span.f-key", { title: a.key }, a.key || "—"),
      h("span.f-acc", { class: a.upstream ? "x" : "x dim", title: a.account || a.upstream || localNote(a) }, a.account || a.upstream || "router"),
      h("span.num.dim.x.f-ttft", a.ttft_ms != null ? dur(a.ttft_ms) : ""),
      h("span.num.f-dur-m", done ? dur(a.duration_ms) : ""),
      h("span.num.x.f-in", counted ? tok(prompt(a)) : ""),
      h("span.num.f-out", counted ? tok(a.output) : ""),
      h("span.num.dim.x.f-cache", counted && prompt(a) ? cacheShare(a) : "")),
    h("div.r-detail", detailLines(a).map(line => h("div", line))),
  ];
}

// Feed shows the attempts in flight, oldest first, above the finished ones,
// latest first. onInFlight receives the live count of in-flight attempts on
// each snapshot, start and end event.
export class Feed {
  constructor(body, em, onInFlight, onLiveState, onTotals) {
    this.body = body;
    this.em = em;
    this.onInFlight = onInFlight;
    this.onLiveState = onLiveState;
    this.onTotals = onTotals;
    this.rows = new Map();
    this.es = null;
    this.retryTimer = 0;
    this.watchTimer = 0;
    this.staleTimer = 0;
    this.retry = RETRY_BASE_MS;
    this.state = "connecting";
    this.live = false;
    this.lastSeen = 0;
    this.lastEventSeq = 0;
    this.connectedAt = 0;
    this.missedInFlight = 0;
    this.ghostInFlight = 0;
    this.lastAttempts = null;
    this.lastCheckedEventSeq = 0;
    this.lastCount = null;
    this.lastActiveSig = null;
    this.openId = null;
    this.closed = false;
    this.expandMQ = typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? window.matchMedia("(max-width: 640px)")
      : null;
    this._onExpandChange = () => this.syncExpandable();
    this.expandMQ?.addEventListener?.("change", this._onExpandChange);
    this._onPageHide = () => this.close();
    this._onPageShow = e => {
      if (!e?.persisted) return;
      this.closed = false;
      this.startWatch();
      this.reconnect(true);
    };
    window.addEventListener("pagehide", this._onPageHide);
    window.addEventListener("pageshow", this._onPageShow);
    this.startWatch();
    this.connect();
  }

  isLive() {
    return this.live;
  }

  setLive(flag) {
    const next = !!flag;
    if (this.live === next) return;
    this.live = next;
    this.onLiveState?.(next);
  }

  clearStaleTimer() {
    if (!this.staleTimer) return;
    clearTimeout(this.staleTimer);
    this.staleTimer = 0;
  }

  emitInFlight() {
    const n = this.inFlight();
    const active = this.activeAccounts();
    const sig = activeSig(active);
    if (n === this.lastCount && sig === this.lastActiveSig) return;
    this.lastCount = n;
    this.lastActiveSig = sig;
    this.onInFlight?.(n, active);
  }

  startWatch() {
    if (this.watchTimer) return;
    this.watchTimer = setInterval(() => this.check(), WATCH_MS);
  }

  close() {
    this.closed = true;
    clearTimeout(this.retryTimer);
    this.retryTimer = 0;
    clearInterval(this.watchTimer);
    this.watchTimer = 0;
    this.clearStaleTimer();
    this.setLive(false);
    this.lastCount = null;
    this.lastActiveSig = null;
    if (this.es) {
      this.es.close();
      this.es = null;
    }
  }

  stop() {
    window.removeEventListener("pagehide", this._onPageHide);
    window.removeEventListener("pageshow", this._onPageShow);
    this.expandMQ?.removeEventListener?.("change", this._onExpandChange);
    this.close();
  }

  inFlight() {
    let n = 0;
    for (const row of this.rows.values()) if (row.entry.in_flight) n++;
    return n;
  }

  activeAccounts() {
    const out = new Map();
    for (const row of this.rows.values()) {
      const a = row.entry;
      if (!a.in_flight || !a.account) continue;
      let rec = out.get(a.account);
      if (!rec) out.set(a.account, rec = { waiting: 0, streaming: 0 });
      if (a.ttft_ms != null) rec.streaming++;
      else rec.waiting++;
    }
    return out;
  }

  connect() {
    if (this.closed) return;
    clearTimeout(this.retryTimer);
    this.retryTimer = 0;
    if (this.es) {
      this.es.close();
      this.es = null;
    }
    this.state = "connecting";
    this.connectedAt = Date.now();
    const es = new EventSource("/api/live");
    this.es = es;
    es.addEventListener("snapshot", e => {
      if (es !== this.es || this.closed) return;
      let snap;
      try { snap = JSON.parse(e.data); } catch { return; }
      this.clearStaleTimer();
      this.retry = RETRY_BASE_MS;
      this.state = "ok";
      this.lastSeen = Date.now();
      this.missedInFlight = 0;
      this.ghostInFlight = 0;
      this.lastAttempts = null;
      this.lastCheckedEventSeq = this.lastEventSeq;
      setServerTime(snap);
      this.rows.clear();
      this.body.replaceChildren();
      // Both lists come oldest first.
      for (const a of [...(snap.in_flight || []), ...(snap.recent || [])]) this.put(a, false);
      if (this.openId && !this.rows.has(this.openId)) this.openId = null;
      this.status();
      this.setLive(true);
      this.emitInFlight();
      if (snap.today && snap.month) this.onTotals?.(snap, true);
    });
    es.addEventListener("totals", e => {
      if (es !== this.es || this.closed) return;
      let msg;
      try { msg = JSON.parse(e.data); } catch { return; }
      this.lastSeen = Date.now();
      if (msg) setServerTime(msg);
      this.onTotals?.(msg, false);
    });
    es.addEventListener("ping", e => {
      if (es !== this.es || this.closed) return;
      this.lastSeen = Date.now();
      try {
        const p = JSON.parse(e.data);
        if (p) setServerTime(p);
      } catch {}
    });
    for (const type of ["start", "output", "end"]) {
      es.addEventListener(type, e => {
        if (es !== this.es || this.closed) return;
        let a;
        try { a = JSON.parse(e.data); } catch { return; }
        this.lastSeen = Date.now();
        this.lastEventSeq++;
        if (type === "start" && this.rows.get(a.id)?.entry.in_flight) return;
        this.put(a, true);
        this.emitInFlight();
      });
    }
    es.addEventListener("error", () => {
      if (es !== this.es || this.closed) return;
      this.reconnect(false);
    });
  }

  reconnect(immediate = false) {
    if (this.closed) return;
    clearTimeout(this.retryTimer);
    this.retryTimer = 0;
    if (this.es) {
      this.es.close();
      this.es = null;
    }
    if (immediate) {
      this.retry = RETRY_BASE_MS;
      this.missedInFlight = 0;
      this.ghostInFlight = 0;
      this.connect();
      return;
    }
    this.state = "reconnecting";
    this.status();
    if (!this.staleTimer) {
      this.staleTimer = setTimeout(() => {
        this.staleTimer = 0;
        if (this.closed || this.state === "ok") return;
        this.lastCount = null;
        this.lastActiveSig = "";
        this.setLive(false);
        this.onInFlight?.(null, new Map());
      }, STALE_GRACE_MS);
    }
    const delay = this.retry;
    this.retry = Math.min(this.retry * 2, RETRY_MAX_MS);
    this.retryTimer = setTimeout(() => {
      this.retryTimer = 0;
      this.connect();
    }, delay);
  }

  check() {
    if (this.closed || document.hidden) return;
    const now = Date.now();
    if (this.state === "ok" && now - this.lastSeen > STALE_PING_MS) {
      this.reconnect(true);
    } else if (this.state === "connecting" && now - this.connectedAt > STALE_CONNECT_MS) {
      this.reconnect(false);
    }
  }

  ensureLive() {
    if (this.closed) return;
    if (this.state !== "ok" || Date.now() - this.lastSeen > ENSURE_STALE_MS) {
      this.reconnect(true);
    }
  }

  reconcile(overview) {
    if (this.closed || !overview) return;
    const attempts = overview.today?.attempts;
    const inFlight = overview.in_flight || 0;
    if (this.state !== "ok") {
      if (attempts != null) this.lastAttempts = attempts;
      this.lastCheckedEventSeq = this.lastEventSeq;
      this.missedInFlight = 0;
      this.ghostInFlight = 0;
      return;
    }
    const stale = Date.now() - this.lastSeen > RECONCILE_STALE_MS;
    const liveCount = this.inFlight();
    const missing = inFlight > 0 && liveCount === 0;
    const ghost = inFlight === 0 && liveCount > 0;
    const attemptsDrift =
      attempts != null &&
      this.lastAttempts != null &&
      attempts > this.lastAttempts &&
      this.lastEventSeq === this.lastCheckedEventSeq;
    this.missedInFlight = missing ? this.missedInFlight + 1 : 0;
    this.ghostInFlight = ghost ? this.ghostInFlight + 1 : 0;
    if (attemptsDrift || ((missing || ghost) && stale) || this.missedInFlight >= 2 || this.ghostInFlight >= 2) {
      if (attempts != null) this.lastAttempts = attempts;
      this.lastCheckedEventSeq = this.lastEventSeq;
      this.missedInFlight = 0;
      this.ghostInFlight = 0;
      this.reconnect(true);
      return;
    }
    if (attempts != null) this.lastAttempts = attempts;
    this.lastCheckedEventSeq = this.lastEventSeq;
  }

  isExpandable() {
    return !!this.expandMQ?.matches;
  }

  syncRowExpandable(row) {
    if (this.isExpandable()) {
      const isOpen = this.openId === row.entry?.id;
      row.classList.toggle("is-open", isOpen);
      row.setAttribute("aria-expanded", String(isOpen));
      row.setAttribute("tabindex", "0");
    } else {
      row.classList.remove("is-open");
      row.removeAttribute("aria-expanded");
      row.removeAttribute("tabindex");
    }
  }

  syncExpandable() {
    if (!this.isExpandable()) this.openId = null;
    for (const row of this.rows.values()) this.syncRowExpandable(row);
  }

  // put adds or updates a's row. A new row and a row that just finished go
  // between the attempts in flight and the finished ones.
  put(a, live) {
    let row = this.rows.get(a.id);
    // Events can repeat around a snapshot, and an end is final.
    if (row && !row.entry.in_flight) return;
    const moves = !row || !a.in_flight;
    this.steady(() => {
      if (!row) {
        this.body.querySelector(".empty")?.remove();
        row = h("div.r", {
          role: "row",
          class: live ? "new" : null,
          onclick: () => this.toggleRow(row),
          onkeydown: e => {
            if (!this.isExpandable()) return;
            if (e.key === "Enter" || e.key === " ") {
              e.preventDefault();
              this.toggleRow(row);
            }
          },
        });
        this.rows.set(a.id, row);
      }
      row.entry = a;
      row.title = detail(a);
      row.classList.toggle("on", a.in_flight);
      this.syncRowExpandable(row);
      fill(row, cells(a));
      if (moves) this.body.insertBefore(row, [...this.body.children].find(r => r !== row && !r.classList.contains("on")) || null);
      this.trim();
    });
  }

  toggleRow(row) {
    if (!this.isExpandable()) return;
    if (window.getSelection?.().toString()) return;
    const id = row.entry?.id;
    if (id == null) return;
    const open = this.openId !== id;
    if (this.openId && this.openId !== id) {
      const prev = this.rows.get(this.openId);
      prev?.classList.remove("is-open");
      prev?.setAttribute("aria-expanded", "false");
    }
    this.openId = open ? id : null;
    row.classList.toggle("is-open", open);
    row.setAttribute("aria-expanded", String(open));
  }

  trim() {
    let done = 0;
    for (const r of this.body.children) if (!r.classList.contains("on")) done++;
    for (; done > MAX; done--) {
      const last = this.body.lastElementChild;
      if (this.openId === last.entry.id) this.openId = null;
      this.rows.delete(last.entry.id);
      last.remove();
    }
  }

  // steady keeps the rows in view in place while rows above them come, go
  // or move. The rows scroll in their parent, below its header.
  steady(change) {
    const box = this.body.parentElement;
    if (!box || box.scrollTop <= 0) return change();
    const anchor = [...this.body.children].find(r => r.offsetTop + r.offsetHeight > box.scrollTop);
    const y = anchor?.offsetTop;
    change();
    if (anchor?.isConnected) box.scrollTop += anchor.offsetTop - y;
  }

  redraw() {
    for (const row of this.rows.values()) {
      row.title = detail(row.entry);
      fill(row, cells(row.entry));
    }
  }

  status() {
    if (!this.rows.size && !this.body.querySelector(".empty")) fill(this.body, h("div.empty", "No attempts yet."));
    fill(this.em, this.state === "ok" ? null : h("span.warn", "feed " + this.state));
  }
}
