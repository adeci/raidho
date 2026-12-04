import { $, h, fill, copy } from "./dom.js";
import { get, post } from "./api.js";
import { int, plural, stamp, ago } from "./fmt.js";
import { allowText, costCell, keyCell, revokedDrawer, emptyRow } from "./tables.js";
import { morphNumber, morphReset } from "./morph.js";
import { openAllowPicker, summarizeAllow, hasOpenAllowPicker } from "./allow-picker.js";
import { openColorPicker, hasOpenColorPicker } from "./color-picker.js";

const path = name => `/api/admin/keys/${encodeURIComponent(name)}`;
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

let capCache = null;
let scrubCache = null;

function renderCaptureStats(stats) {
  const el = $("#capture-stats");
  if (!el) return;
  if (!stats || typeof stats !== "object" || typeof stats.captures !== "number") {
    capCache = null;
    el.title = "";
    fill(el);
    return;
  }
  const captures = Math.max(0, Math.round(stats.captures));
  const raw = Number(stats.raw_bytes) || 0;
  const stored = Number(stats.stored_bytes) || 0;
  const db = Number(stats.db_bytes) || 0;
  const dropped = Math.max(0, Math.round(Number(stats.dropped) || 0));

  if (!capCache || capCache.el !== el || !capCache.countB.isConnected) {
    const countB = h("b");
    const bytesEl = h("span");
    const ratioEl = h("span");
    const dedupWrap = h("span", { hidden: true }, " ", h("span.nowrap", "(", ratioEl, " dedup)"));
    const sizeWrap = h("span", { hidden: true }, " · ", bytesEl, " stored", dedupWrap);
    const dropNum = h("span");
    const dropWrap = h("span", { hidden: true }, " · ", h("span.warn", dropNum, " dropped"));
    fill(el, "Captures: ", countB, sizeWrap, dropWrap);
    capCache = { el, countB, sizeWrap, bytesEl, dedupWrap, ratioEl, dropWrap, dropNum };
  }

  morphNumber(capCache.countB, int(captures), captures);
  const shownBytes = captures > 0 ? (stored > 0 ? stored : db) : 0;
  capCache.sizeWrap.hidden = !(shownBytes > 0);
  if (shownBytes > 0) {
    morphNumber(capCache.bytesEl, fmtBytes(shownBytes), shownBytes);
    const ratio = raw > 0 && stored > 0 ? raw / stored : 0;
    capCache.dedupWrap.hidden = !(ratio >= 1.05);
    if (ratio >= 1.05) {
      morphNumber(capCache.ratioEl, `${ratio >= 100 ? Math.round(ratio) : ratio.toFixed(1)}×`, ratio);
    } else {
      morphReset(capCache.ratioEl);
    }
  } else {
    morphReset(capCache.bytesEl);
    morphReset(capCache.ratioEl);
  }
  capCache.dropWrap.hidden = !(dropped > 0);
  if (dropped > 0) morphNumber(capCache.dropNum, int(dropped), dropped);
  else morphReset(capCache.dropNum);

  const tip = [];
  if (Number.isFinite(stats.blobs)) tip.push(`${int(stats.blobs)} blobs`);
  if (raw > 0) tip.push(`raw ${fmtBytes(raw)}`);
  if (stored > 0) tip.push(`stored ${fmtBytes(stored)}`);
  if (db > 0) tip.push(`db ${fmtBytes(db)}`);
  if (stats.oldest_at) tip.push(`oldest ${stamp(stats.oldest_at)}`);
  if (stats.newest_at) tip.push(`newest ${stamp(stats.newest_at)}`);
  if (dropped > 0) tip.push(`${int(dropped)} dropped`);
  const tipStr = tip.join(" · ");
  if (el.title !== tipStr) el.title = tipStr;
}

function makeScrubSummary() {
  const reqB = h("b");
  const reqUnit = document.createTextNode("");
  const hitB = h("b");
  const hitUnit = document.createTextNode("");
  const blkNum = h("span");
  const blkWrap = h("span", { hidden: true }, " · ", h("span.bad", blkNum, " blocked"));
  const rulesNum = h("span");
  const rulesWrap = h("span", { hidden: true }, " ", h("span.nowrap", "(", rulesNum, " rules)"));
  const activeWrap = h("span", "Scrubbed: ", reqB, reqUnit, " · ", hitB, hitUnit, blkWrap, rulesWrap);
  const idleB = h("b");
  const idleWrap = h("span", { hidden: true }, "Scrub: ", idleB, " rules");
  return { activeWrap, idleWrap, reqB, reqUnit, hitB, hitUnit, blkWrap, blkNum, rulesWrap, rulesNum, idleB };
}

function patchScrubSummary(s, reqs, hits, blocked, rulesEnabled, rulesTotal) {
  const active = reqs > 0 || hits > 0;
  s.activeWrap.hidden = !active;
  s.idleWrap.hidden = active;
  if (active) {
    morphReset(s.idleB);
    morphNumber(s.reqB, int(reqs), reqs);
    const rTxt = reqs === 1 ? " req" : " reqs";
    if (s.reqUnit.nodeValue !== rTxt) s.reqUnit.nodeValue = rTxt;
    morphNumber(s.hitB, int(hits), hits);
    const hTxt = hits === 1 ? " hit" : " hits";
    if (s.hitUnit.nodeValue !== hTxt) s.hitUnit.nodeValue = hTxt;
    s.blkWrap.hidden = !(blocked > 0);
    if (blocked > 0) morphNumber(s.blkNum, int(blocked), blocked);
    else morphReset(s.blkNum);
    s.rulesWrap.hidden = !(rulesTotal > 0);
    if (rulesTotal > 0) morphNumber(s.rulesNum, `${int(rulesEnabled)}/${int(rulesTotal)}`, rulesEnabled);
    else morphReset(s.rulesNum);
  } else {
    morphReset(s.reqB);
    morphReset(s.hitB);
    morphReset(s.blkNum);
    morphReset(s.rulesNum);
    morphNumber(s.idleB, rulesTotal > 0 ? `${int(rulesEnabled)}/${int(rulesTotal)}` : "0", rulesEnabled);
  }
}

function renderScrubStats(stats) {
  const el = $("#scrub-stats");
  if (!el) return;
  if (!stats || typeof stats !== "object" || (typeof stats.rules_total !== "number" && typeof stats.month_hits !== "number" && typeof stats.today_hits !== "number")) {
    scrubCache = null;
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

  const tip = [
    `today: ${plural(todayReqs, "req")}, ${plural(todayHits, "hit")}${blockedToday > 0 ? ` (${int(blockedToday)} blocked)` : ""}`,
    `month: ${plural(monthReqs, "req")}, ${plural(monthHits, "hit")}${blockedMonth > 0 ? ` (${int(blockedMonth)} blocked)` : ""}`,
    rulesTotal > 0 ? `${int(rulesEnabled)}/${int(rulesTotal)} rules enabled` : null,
  ].filter(Boolean).join(" · ");

  const mode = byRule.length ? "drawer" : "plain";
  if (!scrubCache || scrubCache.el !== el || scrubCache.mode !== mode || !scrubCache.root.isConnected) {
    const sum = makeScrubSummary();
    if (mode === "plain") {
      const root = h("span", { title: tip }, sum.activeWrap, sum.idleWrap);
      fill(el, root);
      scrubCache = { el, mode, root, tipEl: root, sum, tbody: null, ruleSig: "", rows: null };
    } else {
      const tipEl = h("summary", { title: tip }, sum.activeWrap, sum.idleWrap);
      const tbody = h("tbody");
      const tbl = h("table", h("thead", h("tr", h("th", "rule"), h("th.n", "hits"), h("th.n", "blocked"))), tbody);
      const root = h("details.scrub-drawer", {
        open: scrubRulesOpen,
        ontoggle: e => { scrubRulesOpen = e.currentTarget.open; },
        onkeydown: e => {
          if (e.key === "Escape") {
            e.currentTarget.open = false;
            scrubRulesOpen = false;
          }
        },
      }, tipEl, h("div.scrub-pop", tbl));
      fill(el, root);
      scrubCache = { el, mode, root, tipEl, sum, tbody, ruleSig: "", rows: [] };
    }
  }

  if (scrubCache.tipEl.title !== tip) scrubCache.tipEl.title = tip;
  patchScrubSummary(scrubCache.sum, reqs, hits, blocked, rulesEnabled, rulesTotal);

  if (mode !== "drawer") return;

  const sorted = [...byRule].sort((a, b) => (Number(b.hits) || 0) - (Number(a.hits) || 0) || (Number(b.blocked) || 0) - (Number(a.blocked) || 0) || a.rule.localeCompare(b.rule));
  const ruleSig = sorted.map(r => r.rule).join("\0");
  if (scrubCache.ruleSig === ruleSig && scrubCache.rows.length === sorted.length) {
    sorted.forEach((r, i) => {
      const hCnt = Math.max(0, Math.round(Number(r.hits) || 0));
      const bCnt = Math.max(0, Math.round(Number(r.blocked) || 0));
      const row = scrubCache.rows[i];
      morphNumber(row.hitTd, int(hCnt), hCnt, { duration: 220 });
      row.blkTd.classList.toggle("bad", bCnt > 0);
      row.blkTd.classList.toggle("dim", bCnt === 0);
      morphNumber(row.blkTd, int(bCnt), bCnt, { duration: 220 });
    });
  } else {
    const rows = sorted.map(r => {
      const hCnt = Math.max(0, Math.round(Number(r.hits) || 0));
      const bCnt = Math.max(0, Math.round(Number(r.blocked) || 0));
      const hitTd = h("td.n");
      const blkTd = h("td.n", { class: bCnt > 0 ? "bad" : "dim" });
      morphNumber(hitTd, int(hCnt), hCnt, { duration: 220 });
      morphNumber(blkTd, int(bCnt), bCnt, { duration: 220 });
      return { tr: h("tr", h("td.m", r.rule), hitTd, blkTd), hitTd, blkTd };
    });
    scrubCache.tbody.replaceChildren(...rows.map(r => r.tr));
    scrubCache.rows = rows;
    scrubCache.ruleSig = ruleSig;
  }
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
let lastKeys = null;
let lastStats = null;
let lastModels = [];
let lastAct = null;
let createAllowRules = ["*"];
let createColor = "";

function updateCreateAllowBtn() {
  const btn = $("#create-allow-btn");
  if (!btn) return;
  const sum = summarizeAllow(createAllowRules, lastModels);
  btn.title = sum.title;
  fill(btn, h("span.picker-val", { class: sum.cls || null }, sum.text), h("span.caret", { "aria-hidden": "true" }, "▾"));
}

function updateCreateColorBtn() {
  const btn = $("#create-color-btn");
  if (!btn) return;
  btn.title = createColor ? `Dashboard color ${createColor} — click to change` : "Dashboard color: auto — click to pick";
  fill(btn,
    h("i.k-dot", { class: createColor ? null : "is-auto", style: createColor ? { background: createColor } : null }),
    h("span", { class: createColor ? "m" : "dim" }, createColor || "auto"));
}

function activeKeyCell(k, statusEl, act) {
  const btn = h("button.key-color-btn", {
    type: "button",
    title: k.color ? `Dashboard color ${k.color} — click to change` : "Dashboard color: auto — click to set",
    "aria-label": `Set dashboard color for ${k.name}`,
    onclick: () => {
      openColorPicker({
        anchor: btn,
        keyName: k.name,
        value: k.color || "",
        onSelect: async next => {
          const res = await act(statusEl, () => post(path(k.name) + "/color", { color: next }),
            next ? `Color of ${k.name} set to ${next}.` : `Color of ${k.name} reset to auto.`);
          return res !== null;
        },
      });
    },
  }, h("i.k-dot", { class: k.color ? null : "is-auto", style: k.color ? { background: k.color } : null }));
  return h("td.m.k-name", h("div.k-name-wrap", btn, h("span.k-label", k.name)));
}

function allowCell(k, statusEl, act) {
  const sum = summarizeAllow(k.allow, lastModels);
  const open = anchor => {
    openAllowPicker({
      anchor,
      title: `Models · ${k.name}`,
      rules: k.allow,
      models: lastModels,
      saveLabel: "Save",
      onSave: async nextRules => {
        const res = await act(statusEl, () => post(path(k.name) + "/allow", { allow: nextRules }),
          `Models of ${k.name} set.`);
        return res !== null;
      },
    });
  };
  const valBtn = h("button.allow-summary", {
    type: "button",
    class: sum.cls || null,
    title: sum.title,
    onclick: e => open(e.currentTarget),
  }, sum.text);
  const editBtn = h("button.btn.small", {
    type: "button",
    "aria-label": `Edit models for ${k.name}`,
    onclick: e => open(e.currentTarget),
  }, "edit");
  return h("td.m.allow-edit.ak-models", h("div.allow-cell", valBtn, editBtn));
}

function hasActiveEditor() {
  return !!$("#key-table form") || hasOpenAllowPicker() || hasOpenColorPicker();
}

function renderKeysTable(res, act) {
  if (!res) return;
  const el = $("#key-status");
  const list = Array.isArray(res?.keys) ? res.keys : [];
  const active = list.filter(k => !k.revoked_at);
  const revoked = list.filter(k => k.revoked_at);
  const main = h("table.admin-keys",
    h("thead", h("tr", h("th", "key"), h("th", "models"), h("th.n", "in-flight cap"), h("th", "capture"), h("th", "scrub"), h("th.n", "live"), h("th", "created"),
      h("th", "last seen"), h("th.n", "req today"), h("th.n", "today"), h("th.n", "month"), h("th"))),
    h("tbody", active.length ? active.map(k => {
      const today = k.today || {};
      const month = k.month || {};
      return h("tr",
        activeKeyCell(k, el, act),
        allowCell(k, el, act),
        h("td.m.cap-edit.ak-cap", editable(String(k.inflight_cap), { type: "number", min: 1, max: 1024, "aria-label": `in-flight cap of ${k.name}` },
          v => act(el, () => post(path(k.name) + "/cap", { inflight_cap: Number(v) }), `Cap set to ${v}.`))),
        h("td.ak-capture", captureToggle(k, el, act)),
        h("td.ak-scrub", scrubSelect(k, el, act)),
        h("td.n.ak-live", int(k.in_flight)), h("td.m.dim.ak-created", stamp(k.created_at)),
        h("td.m.dim.ak-used", { title: k.last_used_at ? stamp(k.last_used_at) : "never used" }, ago(k.last_used_at)),
        h("td.n.ak-treq", k.today ? int(today.requests) : "—"), costCell(today, "ak-tcost"), costCell(month, "ak-mcost"),
        h("td.ak-act", h("div.actions", h("button.btn.small.danger", { type: "button", onclick: () => {
          if (confirm(`Revoke ${k.name}?`)) act(el, () => post(path(k.name) + "/revoke"), `Revoked ${k.name}.`);
        } }, "revoke"))));
    }) : emptyRow(12, revoked.length ? "No active keys." : "No keys.")));
  const drawer = revoked.length ? revokedDrawer(revoked.length, h("table.admin-keys.admin-keys-revoked",
    h("thead", h("tr", h("th", "key"), h("th", "models"), h("th.n", "in-flight cap"), h("th", "capture"), h("th", "scrub"), h("th.n", "live"), h("th", "created"),
      h("th", "last seen"), h("th.n", "req today"), h("th.n", "today"), h("th.n", "month"))),
    h("tbody", revoked.map(k => {
      const sum = summarizeAllow(k.allow, lastModels);
      const today = k.today || {};
      const month = k.month || {};
      return h("tr.gone",
        keyCell(k), h("td.m.dim.allow-col.ak-models", { title: sum.title }, sum.text),
        h("td.n.ak-cap", int(k.inflight_cap)), h("td.dim.ak-capture", "—"), h("td.dim.ak-scrub", "—"), h("td.n.ak-live", int(k.in_flight)),
        h("td.m.dim.ak-created", stamp(k.created_at)),
        h("td.m.dim.ak-used", { title: k.last_used_at ? stamp(k.last_used_at) : "never used" }, ago(k.last_used_at)),
        h("td.n.ak-treq", k.today ? int(today.requests) : "—"), costCell(today, "ak-tcost"), costCell(month, "ak-mcost"));
    }))), { open: revokedOpen, onToggle: open => { revokedOpen = open; } }) : null;
  fill($("#key-table"), main, drawer);
}

export const keysView = {
  redrawTimes(ctx) {
    if (lastStats) renderCaptureStats(lastStats);
    if (!hasActiveEditor()) renderKeysTable(lastKeys, ctx?.act || lastAct);
  },
  async load({ act }, signal, force = false) {
    lastAct = act;
    const el = $("#key-status");
    if (!wired) {
      wired = true;
      $("#create-allow-btn")?.addEventListener("click", e => {
        openAllowPicker({
          anchor: e.currentTarget,
          title: "New key models",
          rules: createAllowRules,
          models: lastModels,
          saveLabel: "Apply",
          onSave: nextRules => {
            createAllowRules = nextRules;
            updateCreateAllowBtn();
            return true;
          },
        });
      });
      $("#create-color-btn")?.addEventListener("click", e => {
        openColorPicker({
          anchor: e.currentTarget,
          keyName: $("#key-form")?.name?.value?.trim() || "new key",
          value: createColor,
          onSelect: next => {
            createColor = next;
            updateCreateColorBtn();
            return true;
          },
        });
      });
      $("#key-form").addEventListener("submit", async e => {
        e.preventDefault();
        const f = e.target;
        const body = {
          name: f.name.value.trim(),
          allow: createAllowRules,
          inflight_cap: Number(f.cap.value) || 0,
          scrub: f.scrub?.value || "off",
        };
        if (f.capture?.checked) body.capture = true;
        if (createColor) body.color = createColor;
        const res = await act(el, () => post("/api/admin/keys", body));
        if (res) {
          fill($("#key-created"), created(res));
          f.name.value = "";
          createAllowRules = ["*"];
          createColor = "";
          updateCreateAllowBtn();
          updateCreateColorBtn();
          if (f.capture) f.capture.checked = false;
          if (f.scrub) f.scrub.value = "off";
        }
      });
      updateCreateAllowBtn();
      updateCreateColorBtn();
    }
    if (!force && hasActiveEditor()) return null;
    const [res, stats, scrubStats, modelsRes] = await Promise.all([
      get("/api/admin/keys", { signal }),
      get("/api/admin/captures/stats", { signal }).catch(() => null),
      get("/api/admin/scrub/stats", { signal }).catch(() => null),
      get("/api/models", { signal }).catch(() => null),
    ]);
    if (signal?.aborted) return null;
    lastKeys = res;
    lastStats = stats;
    if (Array.isArray(modelsRes?.models)) lastModels = modelsRes.models;
    updateCreateAllowBtn();
    renderCaptureStats(stats);
    renderScrubStats(scrubStats);
    renderKeysTable(res, act);
    return res;
  },
};
