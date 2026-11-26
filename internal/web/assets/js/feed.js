import { h, s, fill, glyph, elapsed } from "./dom.js";
import { tok, usd, hms, dur, stamp, setServerNow } from "./fmt.js";
import { elOf, cacheShare, prompt } from "./tables.js";

// Finished attempts kept below the ones in flight.
const MAX = 80;
const OUTCOME_CLASS = { completed: "ok", client_closed: "dim", incomplete: "warn", truncated: "warn" };

// state is waiting or streaming while in flight, then the outcome, led by
// the status when it is an error and replaced by the error code if any.
function state(a) {
  if (a.in_flight) {
    const out = a.ttft_ms != null;
    return h("span.run", { class: out ? "out" : null }, out ? "streaming" : "waiting");
  }
  const failed = a.status >= 400;
  const text = [failed ? a.status : null, a.error_code || (a.outcome || "ended").replaceAll("_", " ")].filter(Boolean).join(" ");
  return h("span", { class: failed ? "bad" : OUTCOME_CLASS[a.outcome] || "bad" }, text);
}

function cells(a) {
  const done = !a.in_flight;
  const counted = done && (a.input != null || a.output != null);
  const cost = a.cost_micros != null ? usd(a.cost_micros) : counted ? "—" : "";
  return [
    h("span.dim", hms(a.ts)),
    h("span", { title: a.key }, a.key || "—"),
    // A refusal never reached an upstream: no glyph, but the same indent.
    h("span", { title: a.model }, a.model ? [a.upstream ? glyph(elOf(a.upstream)) : s("svg", { class: "el", "aria-hidden": "true" }), a.model] : "—"),
    h("span", { class: a.upstream ? "x" : "x dim", title: a.account || a.upstream || null }, a.account || a.upstream || "router"),
    state(a),
    h("span.num.dim.x", a.ttft_ms != null ? dur(a.ttft_ms) : ""),
    h("span.num", done ? dur(a.duration_ms) : elapsed(a.ts)),
    h("span.num.x", counted ? tok(prompt(a)) : ""),
    h("span.num.dim.x", counted && prompt(a) ? cacheShare(a) : ""),
    h("span.num", counted ? tok(a.output) : ""),
    h("span.num", { class: cost === "—" ? "dim" : "cost", title: cost === "—" ? "no price" : null }, done ? cost : ""),
  ];
}

// detail is a row's tooltip: what the columns leave out.
const detail = a => [
  `${stamp(a.ts)}, request ${a.request_id}`,
  `${a.route}${a.stream ? ", streamed" : ""}${a.client ? " from " + a.client : ""}`,
  a.upstream ? `${a.upstream}${a.account && a.account !== a.upstream ? " account " + a.account : ""}${a.sticky ? ", " + a.sticky : ""}` : "refused by the router",
  a.in_flight ? null : `status ${a.status || "none"}, ${a.outcome}${a.error_code ? ", " + a.error_code : ""}`,
].filter(Boolean).join("\n");

// Feed shows the attempts in flight, oldest first, above the finished ones,
// latest first. onInFlight receives the live count of in-flight attempts on
// each snapshot, start and end event.
export class Feed {
  constructor(body, em, onInFlight) {
    this.body = body;
    this.em = em;
    this.onInFlight = onInFlight;
    this.rows = new Map();
    this.retry = 1000;
    this.state = "connecting";
    this.connect();
  }

  inFlight() {
    let n = 0;
    for (const row of this.rows.values()) if (row.entry.in_flight) n++;
    return n;
  }

  // activeAccounts snapshots in-flight attempts grouped by account alias.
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
    const es = new EventSource("/api/live");
    es.addEventListener("snapshot", e => {
      this.retry = 1000;
      this.state = "ok";
      const snap = JSON.parse(e.data);
      setServerNow(snap.now);
      this.rows.clear();
      this.body.replaceChildren();
      // Both lists come oldest first.
      for (const a of [...snap.in_flight, ...snap.recent]) this.put(a, false);
      this.status();
      this.onInFlight?.(this.inFlight(), this.activeAccounts());
    });
    for (const type of ["start", "output", "end"]) {
      es.addEventListener(type, e => {
        const a = JSON.parse(e.data);
        this.put(a, true);
        this.onInFlight?.(this.inFlight(), this.activeAccounts());
      });
    }
    es.addEventListener("error", () => {
      this.state = "reconnecting";
      this.status();
      this.onInFlight?.(0, new Map());
      // EventSource retries by itself unless it has given up.
      if (es.readyState === EventSource.CLOSED) {
        setTimeout(() => this.connect(), this.retry);
        this.retry = Math.min(this.retry * 2, 30e3);
      }
    });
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
        row = h("div.r", { role: "row", class: live ? "new" : null });
        this.rows.set(a.id, row);
      }
      row.entry = a;
      row.title = detail(a);
      row.classList.toggle("on", a.in_flight);
      fill(row, cells(a));
      if (moves) this.body.insertBefore(row, [...this.body.children].find(r => r !== row && !r.classList.contains("on")) || null);
      this.trim();
    });
  }

  trim() {
    let done = 0;
    for (const r of this.body.children) if (!r.classList.contains("on")) done++;
    for (; done > MAX; done--) {
      const last = this.body.lastElementChild;
      this.rows.delete(last.entry.id);
      last.remove();
    }
  }

  // steady keeps the rows in view in place while rows above them come, go
  // or move. The rows scroll in their parent, below its header.
  steady(change) {
    const box = this.body.parentElement;
    if (box.scrollTop <= 0) return change();
    const anchor = [...this.body.children].find(r => r.offsetTop + r.offsetHeight > box.scrollTop);
    const y = anchor?.offsetTop;
    change();
    if (anchor?.isConnected) box.scrollTop += anchor.offsetTop - y;
  }

  redraw() {
    for (const row of this.rows.values()) fill(row, cells(row.entry));
  }

  status() {
    if (!this.rows.size && !this.body.querySelector(".empty")) fill(this.body, h("div.empty", "No attempts yet."));
    fill(this.em, this.state === "ok" ? null : h("span.warn", "feed " + this.state));
  }
}
