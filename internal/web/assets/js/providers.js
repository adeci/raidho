import { h, fill, glyph } from "./dom.js";
import { int } from "./fmt.js";
import { elOf, formatsOf, listed, shortModelId, upstreamModels } from "./tables.js";

const KEY = "raidho-models-open";

function remembered() {
  try {
    const list = JSON.parse(localStorage.getItem(KEY));
    return new Set(Array.isArray(list) ? list : []);
  } catch {
    return new Set();
  }
}

// Providers is the overview's models section: a row per upstream that opens
// to its models. Which upstreams are open outlasts redraws and reloads. While
// the filter has text, it opens the upstreams with a matching model id, shows
// only those models and hides the other upstreams.
export class Providers {
  constructor(list, input) {
    this.list = list;
    this.input = input;
    this.open = remembered();
    this.models = null;
    input.addEventListener("input", () => this.filter());
    input.addEventListener("keydown", e => {
      if (e.key !== "Escape" || !input.value) return;
      e.preventDefault();
      input.value = "";
      this.filter();
    });
  }

  // render redraws only when the list changed.
  render(models) {
    if (models === this.models) return;
    this.models = models;
    const top = this.list.scrollTop;
    const groups = [...Map.groupBy(models, m => m.upstream)];
    fill(this.list,
      h("div.ph", h("span", "provider"), h("span.n", "models"), h("span", "formats"), h("span", "newest")),
      groups.length ? groups.map(([up, list]) => this.provider(up, list)) : h("p.empty", "No models."),
      h("p.empty.none", { hidden: true }, "No model matches."));
    this.filter();
    this.list.scrollTop = top;
  }

  provider(up, all) {
    // The server lists each upstream's models newest first, undated ones
    // last. The ones the upstream keeps out of its own list come after them
    // and count for neither the number nor the newest.
    const models = listed(all);
    const own = models.filter(m => !m.hidden);
    const newest = own[0]?.created_at ? own[0] : null;
    const formats = formatsOf(models);
    const d = h("details", { "data-up": up, open: this.open.has(up) },
      h("summary", { onclick: () => this.toggle(d, up) },
        h("span", glyph(elOf(up)), up),
        h("span.n.count", int(own.length)),
        h("span.dim", { title: formats }, formats),
        h("span.m", { class: newest ? null : "dim", title: newest ? `${newest.id}, released ${newest.created_at.slice(0, 10)}` : "no release dates" },
          newest ? shortModelId(newest) : "—")),
      h("div.prov-list", upstreamModels(models)));
    d.models = models;
    d.own = own.length;
    return d;
  }

  // toggle runs before the click opens or closes d. While the filter has
  // text, opening is its business and nothing is remembered.
  toggle(d, up) {
    if (this.words().length) return;
    if (d.open) this.open.delete(up);
    else this.open.add(up);
    try {
      localStorage.setItem(KEY, JSON.stringify([...this.open]));
    } catch {}
  }

  words() {
    return this.input.value.toLowerCase().split(/\s+/).filter(Boolean);
  }

  filter() {
    const words = this.words();
    let shown = 0;
    for (const d of this.list.querySelectorAll("details")) {
      const rows = d.querySelector("tbody").rows;
      let hits = 0, own = 0;
      d.models.forEach((m, i) => {
        const hit = words.every(w => m.id.toLowerCase().includes(w));
        rows[i].hidden = !hit;
        if (hit) {
          hits++;
          if (!m.hidden) own++;
        }
      });
      d.hidden = !hits;
      d.open = words.length ? hits > 0 : this.open.has(d.dataset.up);
      d.querySelector(".count").textContent = words.length ? `${int(own)} of ${int(d.own)}` : int(d.own);
      if (hits) shown++;
    }
    const none = this.list.querySelector(".none");
    if (none) none.hidden = !words.length || shown > 0;
  }
}
