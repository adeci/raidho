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
    for (const table of this.view.querySelectorAll("table")) {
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
      const head = table.closest("section").querySelector("h2");
      let count = head.querySelector(".count");
      if (table.tFoot) table.tFoot.hidden = words.length > 0;
      if (!words.length || !rows.length) {
        count?.remove();
        continue;
      }
      if (!count) head.append(count = h("em.count"));
      count.textContent = `${shown} of ${rows.length}`;
      if (!shown) body.append(h("tr.nomatch", h("td.empty", { colspan: table.tHead.rows[0].cells.length }, "No matches.")));
    }
  }
}
