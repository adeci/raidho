import { h, fill } from "./dom.js";

export const KEY_SWATCHES = [
  ["#c9a25e", "Brass"],
  ["#55a394", "Verdigris"],
  ["#9384d6", "Iris"],
  ["#d8734f", "Terracotta"],
  ["#84a973", "Sage"],
  ["#6aa6d6", "Cobalt"],
  ["#d47490", "Rose"],
  ["#b57fb0", "Plum"],
  ["#d69e4a", "Amber"],
  ["#4faec2", "Cyan"],
  ["#c86d63", "Coral"],
  ["#8b9bb4", "Slate"],
];

let activeColorPortal = null;

export function hasOpenColorPicker() {
  return activeColorPortal !== null;
}

export function closeColorPicker() {
  activeColorPortal?.close(false);
}

function normalizeHex(raw) {
  const s = String(raw || "").trim().toLowerCase();
  if (!s || s === "auto") return "";
  if (/^#[0-9a-f]{6}$/.test(s)) return s;
  if (/^#[0-9a-f]{3}$/.test(s)) return `#${s[1]}${s[1]}${s[2]}${s[2]}${s[3]}${s[3]}`;
  return null;
}

function placeColorPanel(panel, anchor) {
  const margin = 10;
  const rect = anchor.getBoundingClientRect();
  const pw = panel.offsetWidth || 226;
  const ph = panel.offsetHeight || 160;
  let left = rect.left;
  if (left + pw > window.innerWidth - margin) left = Math.max(margin, window.innerWidth - margin - pw);
  let top = rect.bottom + 6;
  if (top + ph > window.innerHeight - margin) top = Math.max(margin, rect.top - ph - 6);
  panel.style.left = `${Math.round(left)}px`;
  panel.style.top = `${Math.round(top)}px`;
}

export function openColorPicker({ anchor, keyName, value, onSelect }) {
  closeColorPicker();

  const current = normalizeHex(value) || "";
  const backdrop = h("div.picker-backdrop.clear");
  const panel = h("div.color-pop", { role: "dialog", "aria-label": `Color for ${keyName || "key"}` });
  const errEl = h("div.color-pop-err");
  let busy = false;

  const close = (refocus = false) => {
    if (activeColorPortal !== api) return;
    activeColorPortal = null;
    document.removeEventListener("keydown", onKey);
    window.removeEventListener("resize", onResize);
    backdrop.remove();
    panel.remove();
    if (refocus && anchor?.isConnected) anchor.focus();
  };

  const commit = async raw => {
    if (busy) return;
    const norm = normalizeHex(raw);
    if (norm === null) {
      errEl.textContent = "Use #RRGGBB";
      return;
    }
    errEl.textContent = "";
    busy = true;
    try {
      const ok = await onSelect(norm);
      if (ok !== false) close(true);
    } finally {
      busy = false;
    }
  };

  const swatchGrid = h("div.color-grid",
    KEY_SWATCHES.map(([hex, label]) => h("button.color-swatch", {
      type: "button",
      class: current === hex ? "on" : null,
      style: { background: hex },
      title: `${label} (${hex})`,
      "aria-label": `${label} (${hex})`,
      onclick: () => commit(hex),
    })));

  const nativeInput = h("input.color-native", {
    type: "color",
    value: current || "#c9a25e",
    "aria-label": "Custom color",
    oninput: e => {
      hexInput.value = e.target.value;
      errEl.textContent = "";
    },
  });
  const hexInput = h("input.color-hex", {
    type: "text",
    value: current,
    placeholder: "#c9a25e",
    maxlength: 7,
    spellcheck: "false",
    autocomplete: "off",
    "aria-label": "Hex color",
    oninput: () => {
      const norm = normalizeHex(hexInput.value);
      if (norm) nativeInput.value = norm;
      errEl.textContent = "";
    },
    onkeydown: e => {
      if (e.key === "Enter") {
        e.preventDefault();
        commit(hexInput.value || nativeInput.value);
      }
    },
  });

  const applyBtn = h("button.btn.small.primary", {
    type: "button",
    onclick: () => commit(hexInput.value || nativeInput.value),
  }, "Set");

  const autoBtn = h("button.btn.small", {
    type: "button",
    disabled: !current,
    onclick: () => commit(""),
  }, "Auto");

  const onKey = e => {
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      close(true);
    }
  };
  const onResize = () => placeColorPanel(panel, anchor);
  backdrop.addEventListener("pointerdown", e => {
    if (e.target === backdrop) close(false);
  });

  fill(panel,
    h("div.color-pop-head",
      h("span.color-pop-title", keyName ? `Color · ${keyName}` : "Key color"),
      autoBtn),
    swatchGrid,
    h("div.color-custom", nativeInput, hexInput, applyBtn),
    errEl);

  const api = { close };
  activeColorPortal = api;

  document.body.append(backdrop, panel);
  placeColorPanel(panel, anchor);
  document.addEventListener("keydown", onKey);
  window.addEventListener("resize", onResize);
  return api;
}
