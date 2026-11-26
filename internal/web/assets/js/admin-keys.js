import { $, h, fill, copy } from "./dom.js";
import { get, post } from "./api.js";
import { int, plural, stamp, ago } from "./fmt.js";
import { allowText, costCell, keyCell, revokedDrawer, emptyRow } from "./tables.js";

const path = name => `/api/admin/keys/${encodeURIComponent(name)}`;
// No rules, or "all", allow every model.
const rules = v => (v.trim().toLowerCase() === "all" ? [] : v.split(","));
const SCRUB_MODES = ["off", "redact", "block"];

function fmtBytes(n) {
  if (!Number.isFinite(n) || n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = n;
  let u = 0;
  while (v >= 999.5 && u < units.length - 1) {
    v /= 1024;
    u++;
  }
  return u === 0 ? `${Math.round(v)} B` : `${v >= 100 ? Math.round(v) : v.toFixed(1)} ${units[u]}`;
}

function renderCaptureStats(stats) {
  const el = $("#capture-stats");
  if (!el) return;
  if (!stats || typeof stats !== "object" || typeof stats.captures !== "number") {
    el.title = "";
    fill(el);
    return;
  }
  const captures = Math.max(0, Math.round(stats.captures));
  const raw = Number(stats.raw_bytes) || 0;
  const stored = Number(stats.stored_bytes) || 0;
  const db = Number(stats.db_bytes) || 0;
  const dropped = Math.max(0, Math.round(Number(stats.dropped) || 0));

  const parts = ["Captures: ", h("b", int(captures))];
  if (captures > 0) {
    const shownBytes = stored > 0 ? stored : db;
    if (shownBytes > 0) {
      let sizeTxt = ` · ${fmtBytes(shownBytes)} stored`;
      if (raw > 0 && stored > 0) {
        const ratio = raw / stored;
        if (ratio >= 1.05) sizeTxt += ` (${ratio >= 100 ? Math.round(ratio) : ratio.toFixed(1)}× dedup)`;
      }
      parts.push(sizeTxt);
    }
  }
  if (dropped > 0) {
    parts.push(" · ", h("span.warn", `${int(dropped)} dropped`));
  }

  const tip = [];
  if (Number.isFinite(stats.blobs)) tip.push(`${int(stats.blobs)} blobs`);
  if (raw > 0) tip.push(`raw ${fmtBytes(raw)}`);
  if (stored > 0) tip.push(`stored ${fmtBytes(stored)}`);
  if (db > 0) tip.push(`db ${fmtBytes(db)}`);
  if (stats.oldest_at) tip.push(`oldest ${stamp(stats.oldest_at)}`);
  if (stats.newest_at) tip.push(`newest ${stamp(stats.newest_at)}`);
  if (dropped > 0) tip.push(`${int(dropped)} dropped`);
  el.title = tip.join(" · ");
  fill(el, ...parts);
}

function renderScrubStats(stats) {
  const el = $("#scrub-stats");
  if (!el) return;
  if (!stats || typeof stats !== "object" || (typeof stats.rules_total !== "number" && typeof stats.month_hits !== "number" && typeof stats.today_hits !== "number")) {
    fill(el);
    return;
  }
  const todayReqs = Math.max(0, Math.round(Number(stats.today_requests) || 0));
  const monthReqs = Math.max(0, Math.round(Number(stats.month_requests) || 0));
  const todayHits = Math.max(0, Math.round(Number(stats.today_hits) || 0));
  const monthHits = Math.max(0, Math.round(Number(stats.month_hits) || 0));
  const blockedToday = Math.max(0, Math.round(Number(stats.blocked_today) || 0));
  const blockedMonth = Math.max(0, Math.round(Number(stats.blocked_month) || 0));
  const rulesEnabled = Math.max(0, Math.round(Number(stats.rules_enabled) || 0));
  const rulesTotal = Math.max(0, Math.round(Number(stats.rules_total) || 0));
  const byRule = Array.isArray(stats.by_rule) ? stats.by_rule.filter(r => r && typeof r.rule === "string") : [];

  const reqs = monthReqs || todayReqs;
  const hits = monthHits || todayHits;
  const blocked = blockedMonth || blockedToday;
  const parts = reqs > 0 || hits > 0
    ? [
      "Scrubbed: ",
      h("b", int(reqs)), reqs === 1 ? " req" : " reqs",
      " · ",
      h("b", int(hits)), hits === 1 ? " hit" : " hits",
      ...(blocked > 0 ? [" · ", h("span.bad", `${int(blocked)} blocked`)] : []),
      ...(rulesTotal > 0 ? [` (${int(rulesEnabled)}/${int(rulesTotal)} rules)`] : []),
    ]
    : ["Scrub: ", h("b", rulesTotal > 0 ? `${int(rulesEnabled)}/${int(rulesTotal)}` : "0"), " rules"];

  const tip = [
    `today: ${plural(todayReqs, "req")}, ${plural(todayHits, "hit")}${blockedToday > 0 ? ` (${int(blockedToday)} blocked)` : ""}`,
    `month: ${plural(monthReqs, "req")}, ${plural(monthHits, "hit")}${blockedMonth > 0 ? ` (${int(blockedMonth)} blocked)` : ""}`,
    rulesTotal > 0 ? `${int(rulesEnabled)}/${int(rulesTotal)} rules enabled` : null,
  ].filter(Boolean).join(" · ");

  if (!byRule.length) {
    fill(el, h("span", { title: tip }, ...parts));
    return;
  }

  const sorted = [...byRule].sort((a, b) => (Number(b.hits) || 0) - (Number(a.hits) || 0) || (Number(b.blocked) || 0) - (Number(a.blocked) || 0) || a.rule.localeCompare(b.rule));
  const tbl = h("table",
    h("thead", h("tr", h("th", "rule"), h("th.n", "hits"), h("th.n", "blocked"))),
    h("tbody", sorted.map(r => {
      const hCnt = Math.max(0, Math.round(Number(r.hits) || 0));
      const bCnt = Math.max(0, Math.round(Number(r.blocked) || 0));
      return h("tr",
        h("td.m", r.rule),
        h("td.n", int(hCnt)),
        h("td.n", { class: bCnt > 0 ? "bad" : "dim" }, int(bCnt)));
    })));

  fill(el, h("details.scrub-drawer", {
    open: scrubRulesOpen,
    ontoggle: e => { scrubRulesOpen = e.currentTarget.open; },
    onkeydown: e => {
      if (e.key === "Escape") {
        e.currentTarget.open = false;
        scrubRulesOpen = false;
      }
    },
  }, h("summary", { title: tip }, ...parts), h("div.scrub-pop", tbl)));
}

function scrubSelect(k, statusEl, act) {
  let cur = SCRUB_MODES.includes(k.scrub) ? k.scrub : "off";
  const sel = h("select.scrub-select", {
    "aria-label": `Secret scrubbing for ${k.name}`,
    "data-mode": cur,
    onchange: async () => {
      const next = sel.value;
      const prev = cur;
      sel.disabled = true;
      sel.dataset.mode = next;
      try {
        const res = await act(statusEl, () => post(path(k.name) + "/scrub", { scrub: next }),
          `Scrubbing set to ${next} for ${k.name}.`);
        if (res) cur = SCRUB_MODES.includes(res.key?.scrub) ? res.key.scrub : next;
        else sel.value = prev;
      } finally {
        if (sel.isConnected) {
          sel.disabled = false;
          sel.value = cur;
          sel.dataset.mode = cur;
        }
      }
    },
  }, SCRUB_MODES.map(m => h("option", { value: m, selected: m === cur }, m)));
  sel.value = cur;
  return sel;
}

function captureToggle(k, statusEl, act) {
  let on = !!k.capture;
  const titleFor = v => (v ? "Payload capture enabled — click to turn off" : "Payload capture off — click to turn on");
  return h("button.btn.small.cap-toggle", {
    type: "button",
    "aria-pressed": String(on),
    "aria-label": `Capture payloads for ${k.name}`,
    title: titleFor(on),
    onclick: async e => {
      const btn = e.currentTarget;
      const next = !on;
      btn.disabled = true;
      btn.textContent = "…";
      try {
        const res = await act(statusEl, () => post(path(k.name) + "/capture", { capture: next }),
          `Capture ${next ? "enabled" : "disabled"} for ${k.name}.`);
        if (res) on = next;
      } finally {
        if (btn.isConnected) {
          btn.disabled = false;
          btn.setAttribute("aria-pressed", String(on));
          btn.title = titleFor(on);
          btn.textContent = on ? "on" : "off";
        }
      }
    },
  }, on ? "on" : "off");
}

// While its form is open the view skips redraws, so typing is never lost.
export function editable(value, attrs, onSave) {
  const cell = h("span");
  const show = refocus => {
    const btn = h("button.btn.small", { type: "button", onclick: edit }, "edit");
    fill(cell, h("span.val", { title: value }, value), " ", btn);
    if (refocus) btn.focus();
  };
  function edit() {
    const input = h("input", { ...attrs, value, onkeydown: e => {
      if (e.key !== "Escape") return;
      e.preventDefault();
      show(true);
    } });
    fill(cell, h("form", { class: "form inline", onsubmit: async e => {
      e.preventDefault();
      const old = value;
      value = input.value.trim();
      show();
      if ((await onSave(value)) === null) {
        value = old;
        show();
      }
    } }, input, h("button.btn.small.primary", { type: "submit" }, "save"), h("button.btn.small", { type: "button", onclick: () => show(true) }, "cancel")));
    input.focus();
  }
  show();
  return cell;
}

function created(res) {
  const button = h("button.btn.small", { type: "button", onclick: () => copy(res.secret, button) }, "copy");
  return h("div.panel",
    h("h3", res.key.name, " ", h("small", allowText(res.key.allow))),
    h("div.secret", h("code", res.secret), button, h("button.btn.small", { type: "button", onclick: e => e.target.closest(".panel").remove() }, "done")),
    h("p.note.warn", "Copy it now; it won't be shown again."));
}

let wired = false;
let revokedOpen = false;
let scrubRulesOpen = false;

export const keysView = {
  async load({ act }, signal) {
    const el = $("#key-status");
    if (!wired) {
      wired = true;
      $("#key-form").addEventListener("submit", async e => {
        e.preventDefault();
        const f = e.target;
        const body = {
          name: f.name.value.trim(),
          allow: rules(f.allow.value),
          inflight_cap: Number(f.cap.value) || 0,
          scrub: f.scrub?.value || "off",
        };
        if (f.capture?.checked) body.capture = true;
        const res = await act(el, () => post("/api/admin/keys", body));
        if (res) {
          fill($("#key-created"), created(res));
          f.name.value = "";
          f.allow.value = "";
          if (f.capture) f.capture.checked = false;
          if (f.scrub) f.scrub.value = "off";
        }
      });
    }
    if ($("#key-table form")) return null;
    const [res, stats, scrubStats] = await Promise.all([
      get("/api/admin/keys", { signal }),
      get("/api/admin/captures/stats", { signal }).catch(() => null),
      get("/api/admin/scrub/stats", { signal }).catch(() => null),
    ]);
    if (signal?.aborted) return null;
    renderCaptureStats(stats);
    renderScrubStats(scrubStats);
    const list = Array.isArray(res?.keys) ? res.keys : [];
    const active = list.filter(k => !k.revoked_at);
    const revoked = list.filter(k => k.revoked_at);
    const main = h("table",
      h("thead", h("tr", h("th", "key"), h("th", "models"), h("th", "in-flight cap"), h("th", "capture"), h("th", "scrub"), h("th.n", "live"), h("th", "created"),
        h("th", "last used"), h("th.n", "req today"), h("th.n", "today"), h("th.n", "month"), h("th"))),
      h("tbody", active.length ? active.map(k => {
        const allow = allowText(k.allow);
        const today = k.today || {};
        const month = k.month || {};
        return h("tr",
          keyCell(k),
          h("td.m.allow-edit", editable(allow, { placeholder: "all", "aria-label": `models of ${k.name}` },
            v => act(el, () => post(path(k.name) + "/allow", { allow: rules(v) }), `Models of ${k.name} set.`))),
          h("td.m", editable(String(k.inflight_cap), { type: "number", min: 1, max: 1024, "aria-label": `in-flight cap of ${k.name}` },
            v => act(el, () => post(path(k.name) + "/cap", { inflight_cap: Number(v) }), `Cap set to ${v}.`))),
          h("td", captureToggle(k, el, act)),
          h("td", scrubSelect(k, el, act)),
          h("td.n", int(k.in_flight)), h("td.m.dim", stamp(k.created_at)), h("td.m.dim", ago(k.last_used_at)),
          h("td.n", k.today ? int(today.requests) : "—"), costCell(today), costCell(month),
          h("td", h("div.actions", h("button.btn.small.danger", { type: "button", onclick: () => {
            if (confirm(`Revoke ${k.name}?`)) act(el, () => post(path(k.name) + "/revoke"), `Revoked ${k.name}.`);
          } }, "revoke"))));
      }) : emptyRow(12, revoked.length ? "No active keys." : "No keys.")));
    const drawer = revoked.length ? revokedDrawer(revoked.length, h("table",
      h("thead", h("tr", h("th", "key"), h("th", "models"), h("th.n", "in-flight cap"), h("th", "capture"), h("th", "scrub"), h("th.n", "live"), h("th", "created"),
        h("th", "last used"), h("th.n", "req today"), h("th.n", "today"), h("th.n", "month"))),
      h("tbody", revoked.map(k => {
        const allow = allowText(k.allow);
        const today = k.today || {};
        const month = k.month || {};
        return h("tr.gone",
          keyCell(k), h("td.m.dim.allow-col", { title: allow }, allow),
          h("td.n", int(k.inflight_cap)), h("td.dim", "—"), h("td.dim", "—"), h("td.n", int(k.in_flight)),
          h("td.m.dim", stamp(k.created_at)), h("td.m.dim", ago(k.last_used_at)),
          h("td.n", k.today ? int(today.requests) : "—"), costCell(today), costCell(month));
      }))), { open: revokedOpen, onToggle: open => { revokedOpen = open; } }) : null;
    fill($("#key-table"), main, drawer);
    return res;
  },
};
