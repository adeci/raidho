import { h, fill, glyph } from "./dom.js";
import { perM } from "./fmt.js";
import { elOf, listed, shortModelId, releaseDate } from "./tables.js";

const PROVIDER_ORDER = { claude: 0, codex: 1, grok: 2 };

let activePortal = null;

export function hasOpenAllowPicker() {
  return activePortal !== null;
}

export function closeAllowPicker() {
  activePortal?.close(false);
}

export function wildcard(pattern, s) {
  const parts = pattern.split("*");
  if (parts.length === 1) return pattern === s;
  if (!s.startsWith(parts[0])) return false;
  let rest = s.slice(parts[0].length);
  for (let i = 1; i < parts.length - 1; i++) {
    const idx = rest.indexOf(parts[i]);
    if (idx < 0) return false;
    rest = rest.slice(idx + parts[i].length);
  }
  return rest.endsWith(parts[parts.length - 1]);
}

export function normalizeRules(raw) {
  const list = Array.isArray(raw) ? raw : String(raw || "").split(",");
  const parsed = [];
  let hasDeny = false;
  for (let r of list) {
    r = String(r || "").trim().toLowerCase();
    if (!r) continue;
    if (r === "all") r = "*";
    else if (r === "none") r = "!*";
    const deny = r.startsWith("!");
    const body = deny ? r.slice(1) : r;
    if (deny) hasDeny = true;
    const slash = body.indexOf("/");
    const up = slash >= 0 ? body.slice(0, slash) : body;
    const model = slash >= 0 ? body.slice(slash + 1) : "*";
    if (!up || !model) continue;
    let norm = `${up}/${model}`;
    if (norm === "*/*") norm = "*";
    if (deny) norm = "!" + norm;
    parsed.push(norm);
  }
  if (!parsed.length) return ["*"];
  if (!hasDeny) {
    const out = [];
    for (const r of parsed) {
      if (r === "*") return ["*"];
      if (!out.includes(r)) out.push(r);
    }
    return out;
  }
  let out = [];
  for (const r of parsed) {
    if (r === "*" || r === "!*") {
      out = [r];
      continue;
    }
    const deny = r.startsWith("!");
    let dup = false;
    for (let i = out.length - 1; i >= 0; i--) {
      if (out[i].startsWith("!") !== deny) break;
      if (out[i] === r) { dup = true; break; }
    }
    if (!dup) out.push(r);
  }
  if (out.length > 1 && out[0] === "!*") out.shift();
  if (out.length && out[0].startsWith("!") && out[0] !== "!*") out.unshift("*");
  return out;
}

export function allowsModel(rules, upstream, model) {
  const u = String(upstream || "").toLowerCase();
  const m = String(model || "").toLowerCase();
  let allowed = false;
  for (const r of rules || []) {
    const deny = r.startsWith("!");
    const body = deny ? r.slice(1) : r;
    if (body === "*") {
      allowed = !deny;
      continue;
    }
    const slash = body.indexOf("/");
    const ru = slash >= 0 ? body.slice(0, slash) : body;
    const rm = slash >= 0 ? body.slice(slash + 1) : "*";
    if (wildcard(ru, u) && wildcard(rm, m)) allowed = !deny;
  }
  return allowed;
}

function groupCatalog(models, rules) {
  const byUp = new Map();
  for (const m of models || []) {
    if (!m?.upstream) continue;
    let arr = byUp.get(m.upstream);
    if (!arr) byUp.set(m.upstream, arr = []);
    arr.push(m);
  }
  // Ensure any concrete upstream referenced by existing rules appears even if empty.
  for (const r of rules || []) {
    const body = r.startsWith("!") ? r.slice(1) : r;
    if (body === "*") continue;
    const slash = body.indexOf("/");
    const up = slash >= 0 ? body.slice(0, slash) : body;
    if (up && !up.includes("*") && !byUp.has(up)) byUp.set(up, []);
  }
  const names = [...byUp.keys()].sort((a, b) => {
    const oa = PROVIDER_ORDER[a] ?? 99;
    const ob = PROVIDER_ORDER[b] ?? 99;
    return oa !== ob ? oa - ob : a.localeCompare(b);
  });
  return names.map(name => ({
    name,
    models: listed(byUp.get(name) || []).map(m => ({
      id: shortModelId(m),
      fullId: m.id,
      displayName: m.display_name || "",
      released: releaseDate(m),
      hidden: !!m.hidden,
      price: m.price || null,
    })),
  }));
}

function parseRulesToState(rawRules, providerNames) {
  const rules = normalizeRules(rawRules);
  const known = new Set(providerNames);
  const providers = new Map();
  const extraRules = [];

  if (rules.length === 1 && rules[0] === "*") {
    for (const u of providerNames) providers.set(u, { mode: "all", items: [] });
    return { defaultAll: true, providers, extraRules, rawOverride: null };
  }
  if (rules.length === 1 && rules[0] === "!*") {
    for (const u of providerNames) providers.set(u, { mode: "blocked", items: [] });
    return { defaultAll: false, providers, extraRules, rawOverride: null };
  }

  const defaultAll = rules[0] === "*";
  const startIdx = defaultAll ? 1 : 0;
  const perUp = new Map(providerNames.map(u => [u, []]));

  for (let i = startIdx; i < rules.length; i++) {
    const r = rules[i];
    const deny = r.startsWith("!");
    const body = deny ? r.slice(1) : r;
    const slash = body.indexOf("/");
    const up = slash >= 0 ? body.slice(0, slash) : body;
    const model = slash >= 0 ? body.slice(slash + 1) : "*";
    if (!up.includes("*") && known.has(up)) {
      perUp.get(up).push({ deny, model, raw: r });
    } else {
      extraRules.push(r);
    }
  }

  let complex = false;
  for (const u of providerNames) {
    const list = perUp.get(u);
    if (!list.length) {
      providers.set(u, { mode: defaultAll ? "all" : "blocked", items: [] });
      continue;
    }
    if (list.length === 1 && list[0].model === "*") {
      providers.set(u, { mode: list[0].deny ? "blocked" : "all", items: [] });
      continue;
    }
    // Whitelist: [!u/*], u/m1, u/m2...
    const startsBlockAll = list[0].deny && list[0].model === "*";
    const startsAllowAll = !list[0].deny && list[0].model === "*";
    const rest = (startsBlockAll || startsAllowAll) ? list.slice(1) : list;
    const allPos = rest.length > 0 && rest.every(x => !x.deny && x.model !== "*");
    const allNeg = rest.length > 0 && rest.every(x => x.deny && x.model !== "*");

    if (allPos && (startsBlockAll || (!defaultAll && !startsAllowAll))) {
      providers.set(u, { mode: "whitelist", items: rest.map(x => x.model) });
    } else if (allNeg && (startsAllowAll || (defaultAll && !startsBlockAll))) {
      providers.set(u, { mode: "blacklist", items: rest.map(x => x.model) });
    } else {
      complex = true;
      providers.set(u, { mode: defaultAll ? "all" : "blocked", items: [], raw: list.map(x => x.raw) });
    }
  }

  return { defaultAll, providers, extraRules, rawOverride: complex ? rules : null };
}

function compileStateToRules(state, providerNames) {
  if (state.rawOverride) return normalizeRules(state.rawOverride);
  const out = [];
  if (state.defaultAll) out.push("*");
  for (const u of providerNames) {
    const p = state.providers.get(u);
    if (!p) continue;
    if (p.raw?.length) {
      out.push(...p.raw);
      continue;
    }
    if (state.defaultAll) {
      if (p.mode === "blocked") {
        out.push(`!${u}/*`);
      } else if (p.mode === "blacklist") {
        for (const m of p.items) out.push(`!${u}/${m}`);
      } else if (p.mode === "whitelist") {
        out.push(`!${u}/*`);
        for (const m of p.items) out.push(`${u}/${m}`);
      }
    } else {
      if (p.mode === "all") {
        out.push(`${u}/*`);
      } else if (p.mode === "whitelist") {
        for (const m of p.items) out.push(`${u}/${m}`);
      } else if (p.mode === "blacklist") {
        out.push(`${u}/*`);
        for (const m of p.items) out.push(`!${u}/${m}`);
      }
    }
  }
  for (const r of state.extraRules) out.push(r);
  if (!out.length) return ["!*"];
  return normalizeRules(out);
}

function countProviderAllowed(rules, group) {
  const visible = group.models.filter(m => !m.hidden);
  const list = visible.length ? visible : group.models;
  let n = 0;
  for (const m of list) {
    if (allowsModel(rules, group.name, m.id)) n++;
  }
  return { allowed: n, total: list.length };
}

// summarizeAllow returns a compact human-readable label and full tooltip for a key's rules.
export function summarizeAllow(rawRules, catalogModels = []) {
  const rules = normalizeRules(rawRules);
  const ruleStr = rules.length === 1 && rules[0] === "*" ? "all" : rules.length === 1 && rules[0] === "!*" ? "none" : rules.join(", ");
  if (rules.length === 1 && rules[0] === "*") {
    return { text: "all", cls: "dim", title: "All providers and models (*)" };
  }
  if (rules.length === 1 && rules[0] === "!*") {
    return { text: "none", cls: "bad", title: "All models blocked (!*)" };
  }
  const groups = groupCatalog(catalogModels, rules);
  const names = groups.map(g => g.name);
  const st = parseRulesToState(rules, names);
  const counts = new Map(groups.map(g => [g.name, countProviderAllowed(rules, g)]));

  if (st.rawOverride || st.extraRules.length) {
    const totAllowed = [...counts.values()].reduce((a, c) => a + c.allowed, 0);
    const totAll = [...counts.values()].reduce((a, c) => a + c.total, 0);
    const tip = totAll ? `${totAllowed}/${totAll} models · ${ruleStr}` : ruleStr;
    return { text: ruleStr, cls: "", title: tip };
  }

  if (st.defaultAll) {
    const blocked = [];
    const filtered = [];
    for (const g of groups) {
      const p = st.providers.get(g.name);
      const c = counts.get(g.name);
      if (p.mode === "blocked") blocked.push(g.name);
      else if (p.mode === "blacklist" || p.mode === "whitelist") {
        filtered.push(c.total ? `${g.name} (${c.allowed}/${c.total})` : `${g.name} (${p.mode === "blacklist" ? "−" : ""}${p.items.length})`);
      }
    }
    if (!blocked.length && !filtered.length) return { text: "all", cls: "dim", title: "All providers and models (*)" };
    const parts = [];
    if (blocked.length) parts.push(`no ${blocked.join(", ")}`);
    if (filtered.length) parts.push(...filtered);
    return { text: `all · ${parts.join(", ")}`, cls: "", title: ruleStr };
  }

  const parts = [];
  for (const g of groups) {
    const p = st.providers.get(g.name);
    const c = counts.get(g.name);
    if (p.mode === "blocked") continue;
    if (p.mode === "all") parts.push(g.name);
    else if (c.total) parts.push(`${g.name} (${c.allowed}/${c.total})`);
    else parts.push(`${g.name} (${p.items.length})`);
  }
  if (!parts.length) return { text: "none", cls: "bad", title: ruleStr };
  return { text: parts.join(", "), cls: "", title: ruleStr };
}

function modelPriceHint(m) {
  if (!m.price) return "";
  if (!m.price.input && !m.price.output) return "free";
  return `${perM(m.price.input)}/${perM(m.price.output)}`;
}

function placePanel(panel, anchor) {
  if (window.innerWidth <= 640) {
    panel.style.left = "";
    panel.style.top = "";
    panel.style.maxHeight = "";
    return;
  }
  const margin = 12;
  const rect = anchor.getBoundingClientRect();
  const pw = Math.min(540, window.innerWidth - margin * 2);
  panel.style.width = `${pw}px`;
  let left = rect.left;
  if (left + pw > window.innerWidth - margin) left = Math.max(margin, window.innerWidth - margin - pw);
  panel.style.left = `${Math.round(left)}px`;

  const spaceBelow = window.innerHeight - rect.bottom - margin - 6;
  const spaceAbove = rect.top - margin - 6;
  const wantH = Math.min(560, window.innerHeight - margin * 2);
  if (spaceBelow >= 420 || spaceBelow >= spaceAbove) {
    const top = Math.min(rect.bottom + 6, window.innerHeight - margin - 260);
    panel.style.top = `${Math.round(top)}px`;
    panel.style.maxHeight = `${Math.max(260, Math.min(wantH, window.innerHeight - top - margin))}px`;
  } else {
    const maxH = Math.max(260, Math.min(wantH, spaceAbove));
    panel.style.maxHeight = `${Math.round(maxH)}px`;
    // Measure after setting maxHeight so top lands flush above the anchor.
    const actualH = Math.min(maxH, panel.offsetHeight || maxH);
    panel.style.top = `${Math.round(Math.max(margin, rect.top - 6 - actualH))}px`;
  }
}

const MODES = [
  ["all", "All"],
  ["whitelist", "Whitelist"],
  ["blacklist", "Blacklist"],
  ["blocked", "Blocked"],
];

// openAllowPicker opens an anchored portal popover to configure provider & model rules.
export function openAllowPicker({ anchor, title, rules, models, saveLabel = "Save", onSave, onClose }) {
  closeAllowPicker();

  const groups = groupCatalog(models, rules);
  const providerNames = groups.map(g => g.name);
  let state = parseRulesToState(rules, providerNames);
  const expanded = new Set();
  const queries = new Map();
  let rawOpen = !!(state.rawOverride || state.extraRules.length);
  let saving = false;

  for (const g of groups) {
    const p = state.providers.get(g.name);
    if (p && (p.mode === "whitelist" || p.mode === "blacklist")) expanded.add(g.name);
  }

  const backdrop = h("div.picker-backdrop");
  const panel = h("div.allow-pop", { role: "dialog", "aria-modal": "true", "aria-label": title });
  const headCount = h("span.allow-pop-count");
  const bodyEl = h("div.allow-pop-body");
  const rawInput = h("input.allow-raw-input", {
    type: "text",
    spellcheck: "false",
    autocomplete: "off",
    placeholder: "e.g. *, !grok, claude/*, !claude/claude-fable-*",
  });
  const rawErr = h("div.allow-raw-err");
  const saveBtn = h("button.btn.small.primary", { type: "button" }, saveLabel);
  const cancelBtn = h("button.btn.small", { type: "button" }, "Cancel");

  let defaultToggle = null;
  let presetAllBtn = null;
  let presetRestrictBtn = null;
  let presetNoneBtn = null;

  const currentRules = () => compileStateToRules(state, providerNames);

  function syncRawInput() {
    const r = currentRules();
    rawInput.value = r.length === 1 && r[0] === "*" ? "*" : r.join(", ");
    rawErr.textContent = "";
  }

  function updateHeader() {
    const r = currentRules();
    let allowed = 0;
    let total = 0;
    for (const g of groups) {
      const c = countProviderAllowed(r, g);
      allowed += c.allowed;
      total += c.total;
    }
    headCount.textContent = total ? `${allowed} of ${total} models` : `${r.length} ${r.length === 1 ? "rule" : "rules"}`;
    const isAll = r.length === 1 && r[0] === "*";
    const isNone = r.length === 1 && r[0] === "!*";
    presetAllBtn.classList.toggle("on", isAll);
    presetNoneBtn.classList.toggle("on", isNone);
    presetRestrictBtn.classList.toggle("on", !isAll && !isNone);
    if (defaultToggle) {
      defaultToggle.checked = state.defaultAll;
      defaultToggle.disabled = !!state.rawOverride;
    }
  }

  function switchProviderMode(group, nextMode) {
    state.rawOverride = null;
    const p = state.providers.get(group.name);
    if (!p || p.mode === nextMode) return;
    const prevRules = currentRules();
    const prevMode = p.mode;
    delete p.raw;

    if (nextMode === "all" || nextMode === "blocked") {
      p.mode = nextMode;
      p.items = [];
      expanded.delete(group.name);
    } else if (nextMode === "blacklist") {
      if (prevMode === "whitelist") {
        // Smart conversion: keep the exact same effective set by blacklisting the excluded models.
        const excluded = group.models.filter(m => !m.hidden && !allowsModel(prevRules, group.name, m.id)).map(m => m.id);
        p.items = excluded;
      } else {
        p.items = [];
      }
      p.mode = "blacklist";
      expanded.add(group.name);
    } else if (nextMode === "whitelist") {
      if (prevMode === "blacklist") {
        const included = group.models.filter(m => !m.hidden && allowsModel(prevRules, group.name, m.id)).map(m => m.id);
        p.items = included;
      } else {
        p.items = [];
      }
      p.mode = "whitelist";
      expanded.add(group.name);
    }
    renderBody();
  }

  function toggleModelItem(group, modelId, checked) {
    state.rawOverride = null;
    const p = state.providers.get(group.name);
    if (!p) return;
    if (p.mode === "all") {
      // Unchecking a model while in "All" switches seamlessly into Blacklist mode!
      if (!checked) {
        p.mode = "blacklist";
        p.items = [modelId];
        expanded.add(group.name);
      }
      renderBody();
      return;
    }
    if (p.mode === "blocked") {
      // Checking a model while Blocked switches seamlessly into Whitelist mode!
      if (checked) {
        p.mode = "whitelist";
        p.items = [modelId];
        expanded.add(group.name);
      }
      renderBody();
      return;
    }
    const id = modelId.toLowerCase();
    if (p.mode === "whitelist") {
      if (checked) {
        if (!p.items.includes(id)) p.items.push(id);
      } else {
        p.items = p.items.filter(x => x !== id);
      }
    } else if (p.mode === "blacklist") {
      // Checkbox represents "allowed" (checked = allowed, unchecked = barred).
      if (checked) {
        p.items = p.items.filter(x => x !== id);
      } else {
        if (!p.items.includes(id)) p.items.push(id);
      }
    }
    renderBody();
  }

  function addGlobPattern(group, rawPat) {
    const pat = String(rawPat || "").trim().toLowerCase().replace(/^!+/, "");
    if (!pat || /[\s,]/.test(pat)) return false;
    state.rawOverride = null;
    const p = state.providers.get(group.name);
    if (!p) return false;
    if (p.mode !== "whitelist" && p.mode !== "blacklist") return false;
    // Strip accidental leading "<upstream>/"
    const clean = pat.startsWith(group.name + "/") ? pat.slice(group.name.length + 1) : pat;
    if (!clean) return false;
    if (!p.items.includes(clean)) p.items.push(clean);
    renderBody();
    return true;
  }

  function removeGlobPattern(group, pat) {
    state.rawOverride = null;
    const p = state.providers.get(group.name);
    if (!p) return;
    p.items = p.items.filter(x => x !== pat);
    renderBody();
  }

  function renderProviderCard(group) {
    const rulesNow = currentRules();
    const p = state.providers.get(group.name);
    const c = countProviderAllowed(rulesNow, group);
    const isOpen = expanded.has(group.name);
    const q = queries.get(group.name) || "";
    const globs = (p.items || []).filter(x => x.includes("*"));

    const badgeCls = c.total === 0 ? "dim" : c.allowed === 0 ? "bad" : c.allowed === c.total ? "ok" : "warn";
    const badgeTxt = c.total ? `${c.allowed}/${c.total}` : p.mode;

    const caretBtn = h("button.ap-prov-toggle", {
      type: "button",
      "aria-expanded": String(isOpen),
      onclick: () => {
        if (isOpen) expanded.delete(group.name);
        else expanded.add(group.name);
        renderBody();
      },
    },
      h("span.ap-caret", { class: isOpen ? "open" : null }),
      glyph(elOf(group.name)),
      h("span.ap-prov-name", group.name),
      h("span.ap-prov-badge", { class: badgeCls }, badgeTxt));

    const modeSeg = h("div.ap-modes", { role: "group", "aria-label": `${group.name} access mode` },
      MODES.map(([val, lbl]) => h("button", {
        type: "button",
        class: p.mode === val && !state.rawOverride ? `on mode-${val}` : null,
        onclick: () => switchProviderMode(group, val),
      }, lbl)));

    const head = h("div.ap-prov-head", caretBtn, modeSeg);

    let drawer = null;
    if (isOpen) {
      const visibleModels = group.models.filter(m => !m.hidden);
      const hiddenModels = group.models.filter(m => m.hidden);
      const allModels = [...visibleModels, ...hiddenModels];
      const ql = q.trim().toLowerCase();
      const filtered = ql
        ? allModels.filter(m => m.id.toLowerCase().includes(ql) || m.displayName.toLowerCase().includes(ql))
        : allModels;

      const searchInput = h("input.ap-search", {
        type: "search",
        value: q,
        placeholder: `Filter ${group.models.length} models…`,
        autocomplete: "off",
        spellcheck: "false",
        oninput: e => {
          queries.set(group.name, e.target.value);
          // Re-render only the model list to preserve cursor focus!
          fill(listEl, renderModelRows(group, p, rulesNow, globs, e.target.value));
        },
      });

      const quickTools = [];
      if (p.mode === "whitelist" || p.mode === "blacklist") {
        const patInput = h("input.ap-glob-input", {
          type: "text",
          placeholder: p.mode === "blacklist" ? "exclude glob, e.g. claude-fable-*" : "allow glob, e.g. claude-opus-*",
          autocomplete: "off",
          spellcheck: "false",
          onkeydown: e => {
            if (e.key === "Enter") {
              e.preventDefault();
              if (addGlobPattern(group, patInput.value)) patInput.value = "";
            }
          },
        });
        quickTools.push(
          h("div.ap-glob-row",
            patInput,
            h("button.btn.small", {
              type: "button",
              onclick: () => { if (addGlobPattern(group, patInput.value)) patInput.value = ""; },
            }, "+ glob")),
        );
      }

      const chipRow = globs.length
        ? h("div.ap-chips",
          h("span.ap-chips-lbl", p.mode === "blacklist" ? "barred globs:" : "allowed globs:"),
          globs.map(pat => h("span.ap-chip", { class: p.mode === "blacklist" ? "deny" : "allow" },
            h("code", (p.mode === "blacklist" ? "!" : "") + pat),
            h("button", {
              type: "button",
              title: `Remove ${pat}`,
              "aria-label": `Remove ${pat}`,
              onclick: () => removeGlobPattern(group, pat),
            }, "×"))))
        : null;

      const listEl = h("div.ap-models", renderModelRows(group, p, rulesNow, globs, q));

      const hint = p.mode === "blacklist"
        ? "Uncheck models to block them from this key (new models allowed automatically)."
        : p.mode === "whitelist"
          ? "Check models (or add glob patterns) to allow for this key."
          : p.mode === "all"
            ? "Every model allowed. Uncheck any model to switch to blacklist."
            : "Provider blocked. Check any model to switch to whitelist.";

      drawer = h("div.ap-prov-body",
        h("div.ap-hint", hint),
        ...quickTools,
        chipRow,
        group.models.length > 6 ? h("div.ap-search-row", searchInput) : null,
        listEl);
    }

    return h("div.ap-prov", { class: `is-${p.mode}` }, head, drawer);
  }

  function renderModelRows(group, p, rulesNow, globs, query) {
    const visibleModels = group.models.filter(m => !m.hidden);
    const hiddenModels = group.models.filter(m => m.hidden);
    const allModels = [...visibleModels, ...hiddenModels];
    const ql = String(query || "").trim().toLowerCase();
    const filtered = ql
      ? allModels.filter(m => m.id.toLowerCase().includes(ql) || m.displayName.toLowerCase().includes(ql))
      : allModels;

    if (!allModels.length) {
      return h("div.ap-empty", "No catalog models discovered yet for this provider.");
    }
    if (!filtered.length) {
      return h("div.ap-empty", "No matching models.");
    }
    return filtered.map(m => {
      const idLow = m.id.toLowerCase();
      const allowed = allowsModel(rulesNow, group.name, m.id);
      const exactListed = (p.items || []).includes(idLow);
      const matchedGlob = globs.find(g => wildcard(g, idLow));
      const viaGlob = !!matchedGlob && !exactListed;
      const priceStr = modelPriceHint(m);

      const cb = h("input", {
        type: "checkbox",
        checked: allowed,
        disabled: viaGlob,
        onchange: e => toggleModelItem(group, m.id, e.target.checked),
      });
      return h("label.ap-model", {
        class: [allowed ? "is-on" : "is-off", m.hidden ? "hid" : null, viaGlob ? "via-glob" : null].filter(Boolean).join(" "),
        title: viaGlob ? `Matched by glob ${matchedGlob} — remove the glob above to toggle individually` : m.fullId,
      },
        cb,
        h("span.ap-model-id", m.id),
        m.hidden ? h("span.tag", "hidden") : null,
        viaGlob ? h("span.ap-glob-tag", matchedGlob) : null,
        priceStr ? h("span.ap-model-price", priceStr) : null);
    });
  }

  function renderBody() {
    updateHeader();
    syncRawInput();
    fill(bodyEl,
      state.rawOverride
        ? h("div.ap-notice", "Custom rule ordering active — edit in Raw rules below or click any provider mode to replace.")
        : null,
      groups.length
        ? groups.map(renderProviderCard)
        : h("div.ap-empty", "No upstreams discovered yet. Use Raw rules below."));
    if (panel.isConnected) placePanel(panel, anchor);
  }

  presetAllBtn = h("button", {
    type: "button",
    onclick: () => {
      state = parseRulesToState(["*"], providerNames);
      expanded.clear();
      renderBody();
    },
  }, "All");
  presetRestrictBtn = h("button", {
    type: "button",
    onclick: () => {
      if (state.defaultAll && currentRules().length === 1 && currentRules()[0] === "*") {
        state.defaultAll = false;
        for (const u of providerNames) state.providers.set(u, { mode: "blocked", items: [] });
        if (providerNames.length) expanded.add(providerNames[0]);
        renderBody();
      }
    },
  }, "Custom");
  presetNoneBtn = h("button", {
    type: "button",
    onclick: () => {
      state = parseRulesToState(["!*"], providerNames);
      expanded.clear();
      renderBody();
    },
  }, "None");

  defaultToggle = h("input", {
    type: "checkbox",
    checked: state.defaultAll,
    onchange: e => {
      state.rawOverride = null;
      state.defaultAll = e.target.checked;
      renderBody();
    },
  });

  const applyRaw = () => {
    const val = rawInput.value.trim();
    const parts = val ? val.split(",").map(s => s.trim()).filter(Boolean) : ["*"];
    // Validate basic syntax before applying.
    for (const r of parts) {
      const low = r.toLowerCase();
      if (low === "all" || low === "none" || low === "*" || low === "!*") continue;
      const body = low.startsWith("!") ? low.slice(1) : low;
      const slash = body.indexOf("/");
      const up = slash >= 0 ? body.slice(0, slash) : body;
      const mod = slash >= 0 ? body.slice(slash + 1) : "*";
      if (!/^[a-z0-9*][a-z0-9*._-]*$/.test(up) || !mod || /\s/.test(mod)) {
        rawErr.textContent = `Invalid rule "${r}": use [!]UPSTREAM or [!]UPSTREAM/MODEL`;
        return false;
      }
    }
    state = parseRulesToState(parts, providerNames);
    renderBody();
    return true;
  };

  rawInput.addEventListener("keydown", e => {
    if (e.key === "Enter") {
      e.preventDefault();
      applyRaw();
    }
  });

  const rawDetails = h("details.ap-raw", {
    open: rawOpen,
    ontoggle: e => { rawOpen = e.currentTarget.open; },
  },
    h("summary", "Raw / glob rules"),
    h("div.ap-raw-box",
      rawInput,
      h("button.btn.small", { type: "button", onclick: applyRaw }, "Apply")),
    rawErr);

  const close = (refocus = false) => {
    if (activePortal !== api) return;
    activePortal = null;
    document.removeEventListener("keydown", onKey);
    window.removeEventListener("resize", onResize);
    backdrop.remove();
    panel.remove();
    if (refocus && anchor?.isConnected) anchor.focus();
    onClose?.();
  };

  const onKey = e => {
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      close(true);
    }
  };
  const onResize = () => placePanel(panel, anchor);

  cancelBtn.addEventListener("click", () => close(true));
  backdrop.addEventListener("pointerdown", e => {
    if (e.target === backdrop) close(false);
  });

  saveBtn.addEventListener("click", async () => {
    if (saving) return;
    if (rawOpen && rawInput.value.trim() !== (currentRules().length === 1 && currentRules()[0] === "*" ? "*" : currentRules().join(", "))) {
      if (!applyRaw()) return;
    }
    const nextRules = currentRules();
    saving = true;
    saveBtn.disabled = true;
    saveBtn.textContent = "Saving…";
    try {
      const ok = await onSave(nextRules);
      if (ok !== false) close(true);
    } finally {
      saving = false;
      if (saveBtn.isConnected) {
        saveBtn.disabled = false;
        saveBtn.textContent = saveLabel;
      }
    }
  });

  fill(panel,
    h("div.allow-pop-head",
      h("div.allow-pop-title",
        h("strong", title),
        headCount),
      h("div.seg.compact", presetAllBtn, presetRestrictBtn, presetNoneBtn)),
    h("label.ap-default-row", { title: "Controls whether new or unlisted providers are allowed automatically (*)" },
      defaultToggle,
      h("span", "Allow unlisted / future providers by default")),
    bodyEl,
    h("div.allow-pop-foot",
      rawDetails,
      h("div.allow-pop-actions", cancelBtn, saveBtn)));

  const api = { close };
  activePortal = api;

  document.body.append(backdrop, panel);
  renderBody();
  placePanel(panel, anchor);
  document.addEventListener("keydown", onKey);
  window.addEventListener("resize", onResize);
  return api;
}
