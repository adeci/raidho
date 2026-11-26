import { h } from "./dom.js";

// Search hides the table rows of a view that miss a word of the query; a row
// is its cells' text and its data-q. While it filters, each table's heading
// counts the rows that match.
export class Search {
  constructor(view) {
    this.view = view;
    this.input = h("input", { type: "search", autocomplete: "off", spellcheck: "false", oninput: () => this.apply(), onkeydown: e => {
      if (e.key !== "Escape") return;
      e.preventDefault();
      if (!this.input.value) return this.input.blur();
      this.input.value = "";
      this.apply();
    } });
    view.querySelector(".filters").append(h("label.f.search", "search", this.input));
  }

  apply() {
    const words = this.input.value.toLowerCase().split(/\s+/).filter(Boolean);
    const sections = Map.groupBy(this.view.querySelectorAll("table"), t => t.closest("section"));
    for (const [section, tables] of sections) {
      let totalShown = 0;
      let totalRows = 0;
      for (const table of tables) {
        const body = table.tBodies[0];
        body.querySelector(".nomatch")?.remove();
        const rows = [...body.rows].filter(r => !r.querySelector(".empty") && !r.classList.contains("group"));
        let shown = 0;
        for (const r of rows) {
          const text = [...r.cells].map(c => c.textContent).concat(r.dataset.q || "").join(" ").toLowerCase();
          r.hidden = !words.every(w => text.includes(w));
          if (!r.hidden) shown++;
        }
        // A group header row stays while a row under it matches.
        let group = null;
        for (const r of body.rows) {
          if (r.classList.contains("group")) (group = r).hidden = true;
          else if (group && !r.hidden) group.hidden = false;
        }
        if (table.tFoot) table.tFoot.hidden = words.length > 0;
        totalShown += shown;
        totalRows += rows.length;
        const drawer = table.closest("details.revoked-drawer");
        if (drawer) {
          if (words.length) {
            if (!("savedOpen" in drawer.dataset)) drawer.dataset.savedOpen = drawer.open ? "1" : "";
            if (shown) drawer.open = true;
          } else if ("savedOpen" in drawer.dataset) {
            drawer.open = drawer.dataset.savedOpen === "1";
            delete drawer.dataset.savedOpen;
          }
        }
        if (words.length && rows.length && !shown) body.append(h("tr.nomatch", h("td.empty", { colspan: table.tHead.rows[0].cells.length }, "No matches.")));
      }
      const head = section.querySelector("h2");
      let count = head.querySelector(".count");
      if (!words.length || !totalRows) {
        count?.remove();
        continue;
      }
      if (!count) head.append(count = h("em.count"));
      count.textContent = `${totalShown} of ${totalRows}`;
    }
  }
}
