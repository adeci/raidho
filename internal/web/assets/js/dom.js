import { until, span, now, ms, clockFormat, toggleClockFormat, localTimeZone, serverTimeZone, serverTZAbbr, tzAbbr } from "./fmt.js";

const SVG = "http://www.w3.org/2000/svg";

export const $ = (sel, root = document) => root.querySelector(sel);

if (typeof document !== "undefined") {
  document.addEventListener("touchstart", () => {}, { passive: true });
}

function build(el, attrs, kids) {
  if (attrs && (typeof attrs !== "object" || attrs instanceof Node || Array.isArray(attrs))) {
    kids.unshift(attrs);
    attrs = null;
  }
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === null || v === undefined || v === false) continue;
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "style") {
      for (const [sk, sv] of Object.entries(v)) {
        if (sk.startsWith("--")) el.style.setProperty(sk, sv);
        else el.style[sk] = sv;
      }
    }
    else if (k === "class") el.classList.add(...String(v).split(" ").filter(Boolean));
    else if (k === "value" || k === "checked" || k === "disabled") el[k] = v;
    else el.setAttribute(k, v === true ? "" : v);
  }
  append(el, kids);
  return el;
}

function append(el, kids) {
  for (const k of kids) {
    if (k === null || k === undefined || k === false) continue;
    if (Array.isArray(k)) append(el, k);
    else el.append(k instanceof Node ? k : String(k));
  }
}

// h("td.n.cost", attrs, ...kids) builds an HTML element. Text is always
// inserted as text, never parsed as HTML.
export function h(spec, attrs, ...kids) {
  const [tag, ...classes] = spec.split(".");
  const el = document.createElement(tag || "div");
  if (classes.length) el.className = classes.join(" ");
  return build(el, attrs, kids);
}

// s builds an SVG element.
export function s(tag, attrs, ...kids) {
  return build(document.createElementNS(SVG, tag), attrs, kids);
}

export function fill(el, ...kids) {
  el.replaceChildren();
  append(el, kids);
  return el;
}

// Aether, the fifth element, is the pentagon face of Plato's fifth solid.
const GLYPHS = {
  claude: "M50 8 L94 88 H6 Z",
  codex: "M50 92 L94 12 H6 Z",
  grok: "M50 10 L92 40 L76 90 H24 L8 40 Z",
  api: "M50 8 L94 88 H6 Z M22 58 H78",
  local: "M50 92 L94 12 H6 Z M22 42 H78",
};
const ELEMENT_NAMES = { claude: "fire · claude", codex: "water · codex", grok: "aether · grok", api: "air · API key", local: "earth · local" };
export const oauthKinds = ["claude", "codex", "grok"];

export function element(kind, auth) {
  if (oauthKinds.includes(kind)) return kind;
  return auth === "none" ? "local" : "api";
}

export function glyph(el) {
  return s("svg", { class: "el " + el, viewBox: "0 0 100 100", role: "img", "aria-label": ELEMENT_NAMES[el] },
    s("title", null, ELEMENT_NAMES[el]), s("path", { d: GLYPHS[el] }));
}

// countdown and elapsed spans are kept current by tick. A countdown with a
// done text shows it once its time has passed.
export const countdown = (t, prefix = "", done = "") => h("span", { "data-until": t, "data-prefix": prefix, "data-done": done || null }, prefix + until(t));

export const elapsed = t => h("span", { "data-since": t }, span(now() - ms(t)));

// tick reports whether a countdown has just reached its done text, so that
// the view can redraw what depends on it.
export function tick(root = document) {
  let done = false;
  for (const el of root.querySelectorAll("[data-until]")) {
    const text = el.dataset.done && ms(el.dataset.until) <= now() ? el.dataset.done : el.dataset.prefix + until(el.dataset.until);
    if (el.textContent !== text) {
      if (text === el.dataset.done) done = true;
      el.textContent = text;
    }
  }
  for (const el of root.querySelectorAll("[data-since]")) {
    const text = span(now() - ms(el.dataset.since));
    if (el.textContent !== text) el.textContent = text;
  }
  return done;
}

// seg is a row of toggle buttons for one of a few fixed choices.
export function seg(label, options, current, onPick) {
  const group = h("span.seg", { role: "group", "aria-label": label });
  for (const [value, text] of options) {
    group.append(h("button", { type: "button", "aria-pressed": String(value === current), onclick: e => {
      for (const b of group.children) b.setAttribute("aria-pressed", String(b === e.currentTarget));
      onPick(value);
    } }, text));
  }
  return group;
}

export async function copy(text, button) {
  const label = button.textContent;
  try {
    await navigator.clipboard.writeText(text);
    button.textContent = "copied";
  } catch {
    button.textContent = "copy failed";
  }
  setTimeout(() => { button.textContent = label; }, 2000);
}

const tzLabel = (tz, ab) => (tz && ab && tz !== ab ? `${tz} (${ab})` : tz || ab);

export function syncClockToggle(root = document) {
  const fmt = clockFormat();
  const nextLabel = fmt === "12h" ? "24-hour" : "12-hour";
  const localTZ = localTimeZone();
  const ab = tzAbbr();
  const localPart = tzLabel(localTZ, ab);
  const srvTZ = serverTimeZone();
  const srvPart = srvTZ && srvTZ !== localTZ ? tzLabel(srvTZ, serverTZAbbr()) : "";
  const parts = [];
  if (localPart) parts.push(`Local time: ${localPart}`);
  if (srvPart) parts.push(`Server day: ${srvPart}`);
  const title = parts.length
    ? `${parts.join(" · ")} — switch to ${nextLabel} clock`
    : `Switch to ${nextLabel} clock`;
  for (const btn of root.querySelectorAll("[data-clock-toggle]")) {
    const fmtEl = btn.querySelector(".clk-fmt");
    const tzEl = btn.querySelector(".clk-tz");
    if (fmtEl && fmtEl.textContent !== fmt) fmtEl.textContent = fmt;
    if (tzEl) {
      if (tzEl.textContent !== ab) tzEl.textContent = ab;
      tzEl.hidden = !ab;
    }
    if (btn.title !== title) btn.title = title;
    if (btn.getAttribute("aria-label") !== title) btn.setAttribute("aria-label", title);
  }
}

export function initClockToggle() {
  for (const btn of document.querySelectorAll("[data-clock-toggle]")) {
    btn.addEventListener("click", () => toggleClockFormat());
  }
  syncClockToggle();
}

let lastActiveTab = null;
const reducedMQ = typeof window !== "undefined" && typeof window.matchMedia === "function"
  ? window.matchMedia("(prefers-reduced-motion: reduce)")
  : null;

export function showView(name) {
  let activeTab = null;
  for (const a of document.querySelectorAll("nav.tabs a")) {
    if (a.getAttribute("href") === "#" + name) {
      a.setAttribute("aria-current", "page");
      activeTab = a;
    } else {
      a.removeAttribute("aria-current");
    }
  }
  for (const el of document.querySelectorAll("[data-view]")) el.hidden = el.dataset.view !== name;
  if (activeTab && activeTab !== lastActiveTab) {
    const prev = lastActiveTab;
    lastActiveTab = activeTab;
    const nav = activeTab.closest("nav.tabs");
    if (nav && nav.scrollWidth > nav.clientWidth) {
      const tabLeft = activeTab.offsetParent === nav ? activeTab.offsetLeft : activeTab.offsetLeft - nav.offsetLeft;
      const left = Math.max(0, tabLeft - (nav.clientWidth - activeTab.offsetWidth) / 2);
      const reduced = !prev || !!reducedMQ?.matches;
      nav.scrollTo?.({ left, behavior: reduced ? "auto" : "smooth" });
    }
  }
}
