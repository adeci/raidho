import { h, fill, glyph } from "./dom.js";

let shown = null;
let uid = 0;
const isCoarse = () => typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches;

document.addEventListener("pointerdown", e => {
  if (shown && !shown.el.contains(e.target)) shown.close();
});

// Popover is a button with a panel below it. A click outside, Escape or
// tabbing away closes it; one is open at a time.
export class Popover {
  constructor(button, panel, onOpen) {
    this.button = button;
    this.panel = panel;
    this.onOpen = onOpen;
    panel.id = "pop" + ++uid;
    panel.classList.add("pop");
    panel.hidden = true;
    button.setAttribute("aria-expanded", "false");
    button.setAttribute("aria-controls", panel.id);
    button.addEventListener("click", () => (panel.hidden ? this.open() : this.close()));
    this.el = h("div.pick", button, panel);
    this.el.addEventListener("keydown", e => {
      if (e.key !== "Escape" || panel.hidden) return;
      e.stopPropagation();
      this.close(true);
    });
    this.el.addEventListener("focusout", e => {
      if (e.relatedTarget && !this.el.contains(e.relatedTarget)) this.close();
    });
  }

  open() {
    shown?.close();
    shown = this;
    const p = this.panel;
    p.hidden = false;
    p.style.left = "";
    this.button.setAttribute("aria-expanded", "true");
    // Shift left as far as it takes to stay on screen.
    const r = p.getBoundingClientRect();
    const over = Math.min(r.right - document.documentElement.clientWidth + 8, r.left - 8);
    if (over > 0) p.style.left = `${-over}px`;
    this.onOpen();
  }

  close(refocus) {
    if (shown === this) shown = null;
    this.panel.hidden = true;
    this.button.setAttribute("aria-expanded", "false");
    if (refocus) this.button.focus();
  }
}

// Listbox lists {value, text, el} options in a popover. keys is the element
// that holds focus, a search box or the list itself: arrows, Home and End
// move the active option and Enter picks it.
export class Listbox {
  constructor(label, keys, onPick) {
    this.el = h("ul.lb", { role: "listbox", id: "lb" + ++uid, "aria-label": label });
    this.keys = keys || this.el;
    this.items = [];
    this.active = -1;
    this.onPick = onPick;
    this.keys.addEventListener("keydown", e => this.key(e));
    // Clicking an option leaves focus in the search box.
    this.el.addEventListener("mousedown", e => e.preventDefault());
    this.el.addEventListener("click", e => {
      const li = e.target.closest("li");
      if (li) this.onPick(this.items[li.dataset.i].value);
    });
  }

  show(items, value, active) {
    this.items = items;
    fill(this.el, items.map((o, i) => h("li", { role: "option", id: `${this.el.id}-${i}`, "data-i": i, class: o.value === value ? "cur" : null },
      o.el ? glyph(o.el) : null, o.text ?? o.value)));
    this.move(active);
  }

  move(i) {
    this.active = Math.max(0, Math.min(this.items.length - 1, i));
    const li = this.el.children[this.active];
    for (const c of this.el.children) c.setAttribute("aria-selected", String(c === li));
    if (!li) return this.keys.removeAttribute("aria-activedescendant");
    this.keys.setAttribute("aria-activedescendant", li.id);
    const top = li.offsetTop, bottom = top + li.offsetHeight;
    if (top < this.el.scrollTop) this.el.scrollTop = top;
    else if (bottom > this.el.scrollTop + this.el.clientHeight) this.el.scrollTop = bottom - this.el.clientHeight;
  }

  key(e) {
    const to = { ArrowDown: this.active + 1, ArrowUp: this.active - 1, Home: 0, End: this.items.length - 1 }[e.key];
    if (to !== undefined) {
      e.preventDefault();
      this.move(to);
    } else if (e.key === "Enter" && this.items[this.active]) {
      e.preventDefault();
      this.onPick(this.items[this.active].value);
    }
  }
}

// Combo picks one of many values, or "all": a button showing the choice that
// opens a search box over the list.
export class Combo {
  constructor(label, options, value, onPick) {
    this.options = options;
    this.value = value;
    this.input = h("input", {
      type: "text", role: "combobox", "aria-label": label, "aria-expanded": "true", "aria-autocomplete": "list",
      autocomplete: "off", spellcheck: "false", placeholder: "search", oninput: () => this.filter(),
    });
    this.list = new Listbox(label, this.input, v => {
      this.pop.close(true);
      if (v !== value) onPick(v);
    });
    this.input.setAttribute("aria-controls", this.list.el.id);
    const chosen = options.find(o => o.value === value);
    const button = h("button.btn.m", { type: "button", "aria-haspopup": "listbox", "aria-label": `${label}: ${value || "all"}` },
      chosen?.el ? glyph(chosen.el) : null, h("span", { class: value ? null : "dim" }, value || "all"));
    this.pop = new Popover(button, h("div.combo", this.input, this.list.el), () => {
      this.input.value = "";
      this.filter();
      if (!isCoarse()) this.input.focus();
    });
    this.el = this.pop.el;
  }

  filter() {
    const q = this.input.value.trim().toLowerCase();
    const hits = this.options.filter(o => (o.text ?? o.value).toLowerCase().includes(q));
    const items = [{ value: "", text: "all" }, ...hits];
    this.list.show(items, this.value, q ? Math.min(1, hits.length) : items.findIndex(o => o.value === this.value));
  }
}
