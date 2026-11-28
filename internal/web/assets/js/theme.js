// A classic script in <head>, so the theme is set before the first paint.
(() => {
  const DEFAULT = "dark";
  const KEY = "raidho-theme";
  const CLK_KEY = "raidho-clock";
  const COLORS = { dark: "#0b0d13", light: "#efe8da" };
  const root = document.documentElement;
  let saved = null;
  try { saved = localStorage.getItem(KEY); } catch {}
  root.dataset.theme = saved === "light" || saved === "dark" ? saved : DEFAULT;
  let savedClk = null;
  try { savedClk = localStorage.getItem(CLK_KEY); } catch {}
  root.dataset.clock = savedClk === "12h" || savedClk === "24h" ? savedClk : "24h";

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
    for (const el of document.querySelectorAll("[data-clock-toggle] .clk-fmt")) {
      el.textContent = root.dataset.clock;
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
