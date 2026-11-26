import { h, fill, glyph } from "./dom.js";
import { int, plural } from "./fmt.js";
import { elOf, formatsOf, listed, releaseDate, shortModelId, overviewModels } from "./tables.js";

const KEY = "raidho-models-tab";

function loadTab() {
  try {
    return localStorage.getItem(KEY) || null;
  } catch {
    return null;
  }
}

const matchModel = (m, words) => {
  const hay = `${m.upstream} ${m.id} ${m.display_name || ""} ${(m.formats || []).join(" ")}`.toLowerCase();
  return words.every(w => hay.includes(w));
};

// Providers is the overview's full-width tabbed models section: one tab per
// upstream plus an "all" tab, rendering into a fixed-height scrollable table
// so switching tabs or filtering never shifts the page.
export class Providers {
  constructor(root, input, meta) {
    this.tabsEl = root.querySelector(".ptabs");
    this.panel = root.querySelector(".models-box");
    this.input = input;
    this.meta = meta;
    this.saved = loadTab();
    this.filterTab = null;
    this.models = null;
    this.groups = [];
    input.addEventListener("input", () => {
      if (!this.words().length) this.filterTab = null;
      this.update(false);
    });
    input.addEventListener("keydown", e => {
      if (e.key !== "Escape" || !input.value) return;
      e.preventDefault();
      input.value = "";
      this.filterTab = null;
      this.update(false);
    });
    this.tabsEl.addEventListener("keydown", e => {
      const tabs = [...this.tabsEl.querySelectorAll('[role="tab"]')];
      const i = tabs.indexOf(e.target);
      if (i < 0 || !tabs.length) return;
      let next = -1;
      if (e.key === "ArrowRight") next = (i + 1) % tabs.length;
      else if (e.key === "ArrowLeft") next = (i - 1 + tabs.length) % tabs.length;
      else if (e.key === "Home") next = 0;
      else if (e.key === "End") next = tabs.length - 1;
      if (next < 0) return;
      e.preventDefault();
      this.pick(tabs[next].dataset.tab);
    });
  }

  // render redraws only when the list changed.
  render(models) {
    if (models === this.models) return;
    this.models = models;
    // The server lists each upstream's models newest first, undated ones
    // last. Hidden models come after them and do not count toward the tab
    // total or newest release.
    this.groups = [...Map.groupBy(models, m => m.upstream)].map(([up, raw]) => {
      const list = listed(raw);
      const own = list.filter(m => !m.hidden);
      const newest = releaseDate(own[0]) ? own[0] : null;
      return { up, models: list, own, formats: formatsOf(list), newest };
    });
    this.update(true);
  }

  words() {
    return this.input.value.toLowerCase().split(/\s+/).filter(Boolean);
  }

  pick(id) {
    this.saved = id;
    if (this.words().length) this.filterTab = id;
    try { localStorage.setItem(KEY, id); } catch {}
    this.update(false);
  }

  update(keepScroll) {
    const words = this.words();
    const filtering = words.length > 0;
    const hasAll = this.groups.length > 1;
    const hitLists = new Map();
    let totalOwn = 0;
    let totalHits = 0;
    for (const g of this.groups) {
      totalOwn += g.own.length;
      const hits = filtering ? g.models.filter(m => matchModel(m, words)) : g.models;
      hitLists.set(g.up, hits);
      totalHits += hits.length;
    }

    const valid = id => !!id && (id === "all" ? hasAll : this.groups.some(g => g.up === id));
    const base = valid(this.saved) ? this.saved : (this.groups[0]?.up || "all");
    let tab = base;
    if (filtering) {
      const cand = valid(this.filterTab) ? this.filterTab : base;
      // When filtering misses the active provider, surface cross-provider
      // matches in "all" without overwriting the user's saved tab.
      tab = !this.filterTab && cand !== "all" && hasAll && !hitLists.get(cand)?.length && totalHits > 0 ? "all" : cand;
    }

    const focusTab = this.tabsEl.contains(document.activeElement);
    const tabsLeft = this.tabsEl.scrollLeft;
    const panelTop = keepScroll ? this.panel.scrollTop : 0;

    const tabNodes = this.groups.map(g => {
      const n = filtering ? hitLists.get(g.up).length : g.own.length;
      const active = tab === g.up;
      const title = [
        g.up,
        g.formats || null,
        plural(g.own.length, "model"),
        g.newest ? `newest ${shortModelId(g.newest)} (${releaseDate(g.newest)})` : null,
      ].filter(Boolean).join(" · ");
      return h("button", {
        type: "button",
        role: "tab",
        "data-tab": g.up,
        "aria-selected": String(active),
        tabindex: active ? "0" : "-1",
        class: filtering && !n ? "dim" : null,
        title,
        onclick: () => this.pick(g.up),
      }, glyph(elOf(g.up)), g.up, h("span.cnt", int(n)));
    });
    if (hasAll) {
      const n = filtering ? totalHits : totalOwn;
      const active = tab === "all";
      tabNodes.push(
        h("span.ptab-sep", { "aria-hidden": "true" }),
        h("button.all", {
          type: "button",
          role: "tab",
          "data-tab": "all",
          "aria-selected": String(active),
          tabindex: active ? "0" : "-1",
          class: filtering && !n ? "dim" : null,
          title: `All ${this.groups.length} providers · ${plural(totalOwn, "model")}`,
          onclick: () => this.pick("all"),
        }, "all", h("span.cnt", int(n))));
    }
    fill(this.tabsEl, tabNodes);
    this.tabsEl.scrollLeft = tabsLeft;
    if (focusTab) this.tabsEl.querySelector('[aria-selected="true"]')?.focus();

    if (!this.groups.length) {
      fill(this.meta, null);
      fill(this.panel, overviewModels([], { all: false, emptyText: "No models." }));
      this.panel.scrollTop = 0;
      return;
    }

    const isAll = tab === "all";
    const activeGroup = isAll ? null : this.groups.find(g => g.up === tab);
    const rows = isAll
      ? listed(this.groups.flatMap(g => hitLists.get(g.up)))
      : (hitLists.get(tab) || []);

    if (isAll) {
      fill(this.meta, filtering
        ? `${plural(this.groups.length, "provider")} · ${int(totalHits)} matching`
        : plural(this.groups.length, "provider"));
    } else {
      const parts = [activeGroup?.formats || null, filtering ? `${int(rows.length)} matching` : null].filter(Boolean);
      fill(this.meta, parts.join(" · ") || null);
    }

    fill(this.panel, overviewModels(rows, {
      all: isAll,
      emptyText: filtering ? "No model matches." : "No models.",
    }));
    this.panel.scrollTop = panelTop;
  }
}
