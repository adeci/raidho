// A classic script in <head>, so the theme is set before the first paint.
(() => {
  const DEFAULT = "dark";
  const KEY = "raidho-theme";
  const COLORS = { dark: "#0b0d13", light: "#efe8da" };
  const root = document.documentElement;
  let saved = null;
  try { saved = localStorage.getItem(KEY); } catch {}
  root.dataset.theme = saved === "light" || saved === "dark" ? saved : DEFAULT;

  const other = () => (root.dataset.theme === "light" ? "dark" : "light");
  function syncMeta() {
    const m = document.querySelector('meta[name="theme-color"]');
    if (m) m.setAttribute("content", COLORS[root.dataset.theme] || COLORS.dark);
  }
  function label() {
    syncMeta();
    for (const b of document.querySelectorAll("[data-theme-toggle]")) {
      b.title = `Switch to ${other()} theme`;
      b.setAttribute("aria-label", b.title);
    }
  }
  syncMeta();
  document.addEventListener("DOMContentLoaded", label);
  document.addEventListener("click", e => {
    if (!e.target.closest("[data-theme-toggle]")) return;
    root.dataset.theme = other();
    try { localStorage.setItem(KEY, root.dataset.theme); } catch {}
    label();
  });
})();
