import { h } from "./dom.js";
import { Popover, Listbox } from "./pop.js";
import { now, stamp } from "./fmt.js";

const QUICK = [
  ["15m", "Last 15 minutes"], ["1h", "Last 1 hour"], ["6h", "Last 6 hours"], ["24h", "Last 24 hours"],
  ["7d", "Last 7 days"], ["30d", "Last 30 days"], ["365d", "Last 1 year"], ["today", "Today"], ["month", "This month"],
];
const UNIT = { m: 60e3, h: 3600e3, d: 86400e3 };

// A range is {since} as the API takes it, or {from, to} in RFC 3339 with an
// empty to for now.
const label = r => (r.from ? `${stamp(r.from)} to ${r.to ? stamp(r.to) : "now"}` : QUICK.find(q => q[0] === r.since)?.[1] || `since ${r.since}`);

function start(since) {
  const d = new Date(now());
  if (since === "today") return new Date(d.getFullYear(), d.getMonth(), d.getDate());
  if (since === "month") return new Date(d.getFullYear(), d.getMonth(), 1);
  const m = /^(\d+)([mhd])$/.exec(since);
  const t = m ? new Date(d - m[1] * UNIT[m[2]]) : new Date(since);
  return isNaN(t) ? d : t;
}

// parse reads "2026-11-23 14:05" as local time.
function parse(v) {
  const m = /^(\d{4})-(\d\d)-(\d\d)(?:[ T](\d\d):(\d\d)(?::(\d\d))?)?$/.exec(v.trim());
  return m ? new Date(m[1], m[2] - 1, m[3], m[4] || 0, m[5] || 0, m[6] || 0) : null;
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
  const form = h("form", { oninput: () => { msg.textContent = ""; }, onsubmit: e => {
    e.preventDefault();
    const untilNow = /^(now)?$/i.test(to.value.trim());
    const f = parse(from.value), t = untilNow ? null : parse(to.value);
    msg.textContent = !f || (!untilNow && !t) ? "want YYYY-MM-DD HH:MM" : f >= (t || now()) ? "from must be before to" : "";
    if (msg.textContent) return;
    pop.close(true);
    onPick({ from: rfc(f), to: t ? rfc(t) : "" });
  } }, h("label.f", "from", from), h("label.f", "to", to), h("button.btn.primary", { type: "submit" }, "Apply"), msg);
  const pop = new Popover(h("button.btn", { type: "button", "aria-haspopup": "dialog" }, h("span", label(range))),
    h("div.range", { role: "dialog", "aria-label": "Time range" }, list.el, form), () => {
      list.show(QUICK.map(([value, text]) => ({ value, text })), range.since, QUICK.findIndex(q => q[0] === range.since));
      from.value = stamp(range.from || start(range.since));
      to.value = range.to ? stamp(range.to) : "now";
      msg.textContent = "";
      if (!(typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches)) list.el.focus();
    });
  return pop.el;
}
