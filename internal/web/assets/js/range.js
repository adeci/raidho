import { h } from "./dom.js";
import { Popover, Listbox } from "./pop.js";
import { now, stamp, parseTimestamp, tzAbbr, clockFormat } from "./fmt.js";

const QUICK = [
  ["15m", "Last 15 minutes"], ["1h", "Last 1 hour"], ["6h", "Last 6 hours"], ["24h", "Last 24 hours"],
  ["7d", "Last 7 days"], ["30d", "Last 30 days"], ["365d", "Last 1 year"], ["today", "Today"], ["month", "This month"],
];
const UNIT = { m: 60e3, h: 3600e3, d: 86400e3 };

// A range is {since} as the API takes it, or {from, to} in RFC 3339 with an
// empty to for now.
const label = r => (r.from ? `${stamp(r.from)} to ${r.to ? stamp(r.to) : "now"}` : QUICK.find(q => q[0] === r.since)?.[1] || `since ${r.since}`);

function start(since) {
  const t = now();
  if (since === "today") {
    const d = new Date(t);
    return new Date(d.getFullYear(), d.getMonth(), d.getDate());
  }
  if (since === "month") {
    const d = new Date(t);
    return new Date(d.getFullYear(), d.getMonth(), 1);
  }
  const m = /^(\d+)([mhd])$/.exec(since);
  const d = m ? new Date(t - m[1] * UNIT[m[2]]) : new Date(since);
  return isNaN(d) ? new Date(t) : d;
}

const rfc = d => d.toISOString().replace(/\.\d+Z$/, "Z");

// rangePicker is a button that opens the quick ranges beside a from/to form.
export function rangePicker(range, onPick) {
  const list = new Listbox("Quick ranges", null, since => {
    pop.close(true);
    onPick({ since });
  });
  list.el.tabIndex = 0;
  const from = h("input", { type: "text", autocomplete: "off", spellcheck: "false" });
  const to = h("input", { type: "text", autocomplete: "off", spellcheck: "false" });
  const msg = h("p.error", { role: "alert" });
  const tzNote = h("p.range-tz");
  const btnLabel = h("span", label(range));
  let dirty = false;

  const syncTz = () => {
    const ab = tzAbbr();
    tzNote.textContent = ab ? `Times in ${ab}` : "";
    tzNote.hidden = !ab;
  };
  syncTz();

  const form = h("form", { oninput: () => { dirty = true; msg.textContent = ""; }, onsubmit: e => {
    e.preventDefault();
    const untilNow = /^(now)?$/i.test(to.value.trim());
    const f = parseTimestamp(from.value), t = untilNow ? null : parseTimestamp(to.value);
    const hint = clockFormat() === "12h" ? "want YYYY-MM-DD h:MM AM/PM" : "want YYYY-MM-DD HH:MM";
    msg.textContent = !f || (!untilNow && !t) ? hint : f >= (t || now()) ? "from must be before to" : "";
    if (msg.textContent) return;
    pop.close(true);
    onPick({ from: rfc(f), to: t ? rfc(t) : "" });
  } }, h("label.f", "from", from), h("label.f", "to", to), tzNote, h("button.btn.primary", { type: "submit" }, "Apply"), msg);

  const pop = new Popover(h("button.btn", { type: "button", "aria-haspopup": "dialog" }, btnLabel),
    h("div.range", { role: "dialog", "aria-label": "Time range" }, list.el, form), () => {
      list.show(QUICK.map(([value, text]) => ({ value, text })), range.since, QUICK.findIndex(q => q[0] === range.since));
      from.value = stamp(range.from || start(range.since));
      to.value = range.to ? stamp(range.to) : "now";
      dirty = false;
      msg.textContent = "";
      syncTz();
      if (!(typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches)) list.el.focus();
    });

  pop.el.refreshTimes = () => {
    btnLabel.textContent = label(range);
    syncTz();
    if (!pop.panel.hidden && !dirty) {
      from.value = stamp(range.from || start(range.since));
      to.value = range.to ? stamp(range.to) : "now";
    }
  };
  return pop.el;
}
