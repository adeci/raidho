import { $, h, fill } from "./dom.js";
import { get, query } from "./api.js";
import { int, plural, tok, usd, money, now, serverTimeZone, zonedDate, zonedParts } from "./fmt.js";
import { showTooltip, hideTooltip } from "./spline.js";
import { morphNumber, morphReset } from "./morph.js";

const METRIC_KEY = "raidho-heatmap-metric";
const METRICS = [["cost", "$"], ["tokens", "tok"]];
const WEEKS = 53;
const DAYS = 365;
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const DAY_LABELS = ["Mon", "", "Wed", "", "Fri", "", ""];

const two = n => String(n).padStart(2, "0");
const isoUTC = d => `${d.getUTCFullYear()}-${two(d.getUTCMonth() + 1)}-${two(d.getUTCDate())}`;
const rfc = d => d.toISOString().replace(/\.\d+Z$/, "Z");

function loadMetric() {
  try {
    const v = localStorage.getItem(METRIC_KEY);
    if (v === "cost" || v === "tokens") return v;
  } catch {}
  return "cost";
}

function saveMetric(v) {
  try { localStorage.setItem(METRIC_KEY, v); } catch {}
}

// Extracts the server's calendar date and timezone metadata (or browser local fallback).
function parseServerTZ(isoStr) {
  const iana = serverTimeZone();
  const m = /^(\d{4})-(\d\d)-(\d\d)T\d\d:\d\d:\d\d(?:\.\d+)?(Z|[+-]\d\d:\d\d)$/.exec(String(isoStr || ""));
  if (m) {
    let offsetMin = 0;
    if (m[4] !== "Z") {
      const sign = m[4][0] === "-" ? -1 : 1;
      offsetMin = sign * (Number(m[4].slice(1, 3)) * 60 + Number(m[4].slice(4, 6)));
    }
    if (iana) {
      const p = zonedParts(isoStr);
      if (p) return { y: p.y, mo: p.mo, d: p.d, offsetMin, iana, fromServer: true };
    }
    return { y: Number(m[1]), mo: Number(m[2]) - 1, d: Number(m[3]), offsetMin, iana, fromServer: true };
  }
  if (iana) {
    const p = zonedParts(now());
    if (p) return { y: p.y, mo: p.mo, d: p.d, offsetMin: 0, iana, fromServer: true };
  }
  const ref = new Date(now());
  return {
    y: ref.getFullYear(),
    mo: ref.getMonth(),
    d: ref.getDate(),
    offsetMin: -ref.getTimezoneOffset(),
    iana: "",
    fromServer: false,
  };
}

const useServerOffset = tz => Boolean(tz?.fromServer && tz.offsetMin !== -new Date().getTimezoneOffset());

// Returns [00:00, next-day 00:00) RFC 3339 bounds for "YYYY-MM-DD", DST-safe in serverTZ when known.
export function dayRange(dayStr, tz = null) {
  const m = /^(\d{4})-(\d\d)-(\d\d)$/.exec(dayStr || "");
  if (!m) return { from: "", to: "" };
  const y = Number(m[1]), mo = Number(m[2]) - 1, d = Number(m[3]);
  if (serverTimeZone()) {
    return {
      from: rfc(zonedDate(y, mo, d, 0, 0, 0)),
      to: rfc(zonedDate(y, mo, d + 1, 0, 0, 0)),
    };
  }
  if (useServerOffset(tz)) {
    const offMS = tz.offsetMin * 60e3;
    return {
      from: rfc(new Date(Date.UTC(y, mo, d, 0, 0, 0, 0) - offMS)),
      to: rfc(new Date(Date.UTC(y, mo, d + 1, 0, 0, 0, 0) - offMS)),
    };
  }
  return {
    from: rfc(new Date(y, mo, d, 0, 0, 0, 0)),
    to: rfc(new Date(y, mo, d + 1, 0, 0, 0, 0)),
  };
}

export function selectedDayFromRange(r, tz = null) {
  if (!r?.from || !r?.to) return "";
  const f = new Date(r.from);
  const t = new Date(r.to);
  if (isNaN(f) || isNaN(t)) return "";
  if (serverTimeZone()) {
    if (f.getUTCMilliseconds() !== 0 || t.getUTCMilliseconds() !== 0) return "";
    const fp = zonedParts(f);
    if (!fp || fp.H !== 0 || fp.M !== 0 || fp.S !== 0) return "";
    const next = zonedDate(fp.y, fp.mo, fp.d + 1, 0, 0, 0);
    if (t.getTime() !== next.getTime()) return "";
    return `${fp.y}-${two(fp.mo + 1)}-${two(fp.d)}`;
  }
  if (useServerOffset(tz)) {
    const offMS = tz.offsetMin * 60e3;
    const fs = new Date(f.getTime() + offMS);
    const ts = new Date(t.getTime() + offMS);
    if (fs.getUTCHours() !== 0 || fs.getUTCMinutes() !== 0 || fs.getUTCSeconds() !== 0 || fs.getUTCMilliseconds() !== 0) return "";
    const next = Date.UTC(fs.getUTCFullYear(), fs.getUTCMonth(), fs.getUTCDate() + 1, 0, 0, 0, 0);
    if (ts.getTime() !== next) return "";
    return isoUTC(fs);
  }
  if (f.getHours() !== 0 || f.getMinutes() !== 0 || f.getSeconds() !== 0 || f.getMilliseconds() !== 0) return "";
  const next = new Date(f.getFullYear(), f.getMonth(), f.getDate() + 1, 0, 0, 0, 0);
  if (t.getTime() !== next.getTime()) return "";
  return `${f.getFullYear()}-${two(f.getMonth() + 1)}-${two(f.getDate())}`;
}

function levelFor(val, maxVal) {
  if (!val || val <= 0 || !maxVal || maxVal <= 0) return 0;
  return Math.min(4, Math.max(1, Math.ceil(Math.sqrt(val / maxVal) * 4)));
}

function buildCalendar(tz) {
  const today = new Date(Date.UTC(tz.y, tz.mo, tz.d));
  const todayDow = (today.getUTCDay() + 6) % 7; // Mon=0 .. Sun=6
  const minDay = new Date(Date.UTC(tz.y, tz.mo, tz.d - (DAYS - 1)));
  const startMonday = new Date(Date.UTC(tz.y, tz.mo, tz.d - todayDow - (WEEKS - 1) * 7));

  const slots = [];
  const monthMarks = [];
  let firstInRangeMonth = -1;

  for (let col = 0; col < WEEKS; col++) {
    for (let row = 0; row < 7; row++) {
      const d = new Date(Date.UTC(startMonday.getUTCFullYear(), startMonday.getUTCMonth(), startMonday.getUTCDate() + col * 7 + row));
      const inRange = d >= minDay && d <= today;
      const dayStr = isoUTC(d);
      slots.push({ col, row, dayStr, inRange });
      if (inRange) {
        if (firstInRangeMonth < 0) firstInRangeMonth = d.getUTCMonth();
        if (d.getUTCDate() === 1 && col < WEEKS - 1) {
          monthMarks.push({ col, month: d.getUTCMonth() });
        }
      }
    }
  }

  if (firstInRangeMonth >= 0 && (!monthMarks.length || monthMarks[0].col >= 3)) {
    monthMarks.unshift({ col: 0, month: firstInRangeMonth });
  }

  return { todayKey: isoUTC(today), slots, monthMarks };
}

export class Heatmap {
  constructor(onSelectDay) {
    this.onSelectDay = onSelectDay;
    this.el = $("#u-heatmap");
    this.metricEl = $("#hm-metric");
    this.summaryEl = $("#hm-summary");
    this.legendEl = $("#hm-legend");

    this.metric = loadMetric();
    this.tz = parseServerTZ();
    this.data = null;
    this.lastRange = null;
    this.lastFilterSig = "";
    this.selectedDay = "";
    this.todayKey = "";
    this.cellsByDay = new Map();
    this.ctrl = null;
    this.gen = 0;
    this.error = false;
    this.summaryRefs = null;
    this.scrolled = false;

    if (this.metricEl) {
      fill(this.metricEl, METRICS.map(([val, text]) => h("button", {
        type: "button",
        "data-val": val,
        "aria-pressed": String(val === this.metric),
        onclick: () => {
          if (this.metric === val) return;
          this.metric = val;
          saveMetric(val);
          for (const b of this.metricEl.children) b.setAttribute("aria-pressed", String(b.dataset.val === val));
          this.paint(true);
        },
      }, text)));
    }

    if (this.legendEl) {
      fill(this.legendEl,
        h("span", "Less"),
        [0, 1, 2, 3, 4].map(lvl => h("i.hm-sw", { "data-level": String(lvl) })),
        h("span", "More"));
    }

    if (this.el) this.mountGrid(this.tz);
  }

  mountGrid(tz) {
    const cal = buildCalendar(tz);
    if (this.todayKey === cal.todayKey && this.cellsByDay.size) return;
    this.todayKey = cal.todayKey;
    this.cellsByDay.clear();
    this.scrolled = false;

    const months = h("div.hm-months", { "aria-hidden": "true" },
      cal.monthMarks.map(({ col, month }) => h("span.hm-month", {
        style: { gridColumn: `${col + 1} / span ${Math.min(4, WEEKS - col)}` },
      }, MONTHS[month])));

    const days = h("div.hm-days", { "aria-hidden": "true" },
      DAY_LABELS.map(lbl => h("span", lbl)));

    const grid = h("div.hm-grid", { role: "group", "aria-label": "Daily usage over the last 365 days" });

    for (const slot of cal.slots) {
      if (!slot.inRange) {
        grid.append(h("span.hm-pad", { "aria-hidden": "true" }));
        continue;
      }
      const entry = { dayStr: slot.dayStr, el: null, rec: null };
      const btn = h("button.hm-cell", {
        type: "button",
        "data-day": slot.dayStr,
        "data-level": "0",
        "aria-pressed": String(slot.dayStr === this.selectedDay),
        "aria-label": `${slot.dayStr}: no usage`,
        onclick: () => {
          hideTooltip(this.el);
          this.onSelectDay?.(slot.dayStr);
        },
        onpointerenter: e => { if (e.pointerType === "mouse") this.showCellTip(entry, e.clientX, e.clientY); },
        onpointermove: e => { if (e.pointerType === "mouse") this.showCellTip(entry, e.clientX, e.clientY); },
        onpointerleave: e => { if (e.pointerType === "mouse") hideTooltip(this.el); },
        onfocus: () => {
          try { if (!btn.matches(":focus-visible")) return; } catch {}
          const r = btn.getBoundingClientRect();
          if (r.width > 0) this.showCellTip(entry, r.left + r.width / 2, r.top);
        },
        onblur: () => hideTooltip(this.el),
      });
      entry.el = btn;
      this.cellsByDay.set(slot.dayStr, entry);
      grid.append(btn);
    }

    const board = h("div.hm-board", h("span.hm-corner", { "aria-hidden": "true" }), months, days, grid);
    fill(this.el, h("div.hm-scroll", board));
  }

  showCellTip(entry, clientX, clientY) {
    const selected = entry.dayStr === this.selectedDay;
    const hint = selected ? "click to clear day filter" : "click to filter this day";
    const c = entry.rec;
    if (!c || !c.requests) {
      showTooltip(clientX, clientY, [
        h("div.tip-head", entry.dayStr),
        h("div.tip-empty", "No usage"),
        h("div.tip-hint", hint),
      ], { owner: this.el, preferAbove: true });
      return;
    }
    const costTxt = money(c.cost_micros, c.unpriced);
    const rows = [
      h("div.tip-row", h("span.tip-name.dim", "cost"), h("span.tip-val", { class: costTxt === "—" ? "dim" : "cost" }, costTxt)),
      h("div.tip-row", h("span.tip-name.dim", "tokens"), h("span.tip-val", tok(c.tokens))),
      h("div.tip-row", h("span.tip-name.dim", "requests"), h("span.tip-val", int(c.requests))),
    ];
    if (c.unpriced) {
      rows.push(h("div.tip-row", h("span.tip-name.dim", "unpriced"), h("span.tip-val.warn", int(c.unpriced))));
    }
    showTooltip(clientX, clientY, [
      h("div.tip-head", entry.dayStr),
      ...rows,
      h("div.tip-hint", hint),
    ], { owner: this.el, preferAbove: true });
  }

  scrollRecent(force = false) {
    const sc = this.el?.querySelector(".hm-scroll");
    if (!sc || sc.clientWidth <= 0) return;
    if (sc.scrollWidth <= sc.clientWidth) {
      this.scrolled = true;
      return;
    }
    if (!force && this.scrolled) return;
    const sel = this.selectedDay && this.cellsByDay.get(this.selectedDay)?.el;
    if (sel) {
      const left = sel.offsetLeft - sc.clientWidth / 2 + sel.offsetWidth / 2;
      sc.scrollLeft = Math.max(0, Math.min(sc.scrollWidth - sc.clientWidth, left));
    } else {
      sc.scrollLeft = sc.scrollWidth;
    }
    this.scrolled = true;
  }

  ensureScrolled() {
    requestAnimationFrame(() => this.scrollRecent(false));
  }

  refreshTZ() {
    this.tz = parseServerTZ(this.data?.now);
    this.setSelectedDay(selectedDayFromRange(this.lastRange, this.tz));
    if (this.data) this.paint();
  }

  setSelectedDay(dayStr) {
    const next = dayStr || "";
    if (this.selectedDay === next) return;
    if (this.selectedDay) {
      const prev = this.cellsByDay.get(this.selectedDay);
      if (prev) {
        prev.el.classList.remove("is-selected");
        prev.el.setAttribute("aria-pressed", "false");
      }
    }
    this.selectedDay = next;
    if (next) {
      const cur = this.cellsByDay.get(next);
      if (cur) {
        cur.el.classList.add("is-selected");
        cur.el.setAttribute("aria-pressed", "true");
        if (this.scrolled) this.scrollRecent(true);
      }
    }
  }

  paint(unitSwitch = false) {
    if (!this.el) return;
    this.mountGrid(this.tz);

    const cells = Array.isArray(this.data?.cells) ? this.data.cells : [];
    const byDay = new Map();
    let activeDays = 0;
    let totalCost = 0;
    let totalTokens = 0;
    let totalUnpriced = 0;
    let maxCost = this.data?.max_cost || 0;
    let maxTokens = this.data?.max_tokens || 0;

    for (const c of cells) {
      if (!c?.day) continue;
      byDay.set(c.day, c);
      if (c.requests > 0) activeDays++;
      totalCost += c.cost_micros || 0;
      totalTokens += c.tokens || 0;
      totalUnpriced += c.unpriced || 0;
      if ((c.cost_micros || 0) > maxCost) maxCost = c.cost_micros;
      if ((c.tokens || 0) > maxTokens) maxTokens = c.tokens;
    }

    const metric = this.metric;
    const maxVal = metric === "tokens" ? maxTokens : maxCost;

    for (const [dayStr, entry] of this.cellsByDay) {
      const c = byDay.get(dayStr) || null;
      entry.rec = c;
      const val = c ? (metric === "tokens" ? c.tokens : c.cost_micros) : 0;
      const lvl = levelFor(val, maxVal);
      const selected = dayStr === this.selectedDay;
      entry.el.dataset.level = String(lvl);
      entry.el.classList.toggle("hm-zero-active", !!(c && c.requests > 0 && lvl === 0));
      entry.el.classList.toggle("is-selected", selected);
      entry.el.setAttribute("aria-pressed", String(selected));
      entry.el.setAttribute("aria-label", c && c.requests
        ? `${dayStr}: ${money(c.cost_micros, c.unpriced)}, ${tok(c.tokens)} tokens, ${plural(c.requests, "request")}`
        : `${dayStr}: no usage`);
    }

    if (this.summaryEl) {
      if (!this.data) {
        this.summaryRefs = null;
        fill(this.summaryEl, this.error ? h("span.warn", "unavailable") : null);
        return;
      }
      if (!this.summaryRefs || !this.summaryRefs.daysEl.isConnected) {
        const daysEl = h("span");
        const daysLbl = document.createTextNode("");
        const valEl = h("span");
        const valUnit = document.createTextNode("");
        const metricWrap = h("span", " · ", valEl, valUnit);
        const staleEl = h("span.warn", { hidden: true }, " · stale");
        fill(this.summaryEl, daysEl, daysLbl, metricWrap, staleEl);
        this.summaryRefs = { daysEl, daysLbl, metricWrap, valEl, valUnit, staleEl };
      }
      const r = this.summaryRefs;
      morphNumber(r.daysEl, int(activeDays), activeDays);
      const dLbl = activeDays === 1 ? " active day" : " active days";
      if (r.daysLbl.nodeValue !== dLbl) r.daysLbl.nodeValue = dLbl;
      r.metricWrap.hidden = activeDays === 0;
      if (activeDays > 0) {
        let valTxt;
        let valNum;
        let unitTxt;
        if (metric === "tokens") {
          valTxt = tok(totalTokens);
          valNum = totalTokens;
          unitTxt = " tok";
        } else if (totalCost > 0) {
          valTxt = usd(totalCost);
          valNum = totalCost;
          unitTxt = " total";
        } else if (totalUnpriced > 0) {
          valTxt = "unpriced";
          valNum = NaN;
          unitTxt = "";
        } else {
          valTxt = "$0";
          valNum = 0;
          unitTxt = " total";
        }
        morphNumber(r.valEl, valTxt, valNum, unitSwitch ? { dir: 1 } : undefined);
        if (r.valUnit.nodeValue !== unitTxt) r.valUnit.nodeValue = unitTxt;
      } else {
        morphReset(r.valEl);
      }
      r.staleEl.hidden = !this.error;
    }
    requestAnimationFrame(() => this.scrollRecent(false));
  }

  async load(filters, curRange, signal) {
    if (!this.el) return;
    this.lastRange = curRange;
    this.setSelectedDay(selectedDayFromRange(curRange, this.tz));
    const filterSig = `${filters?.key || ""}|${filters?.model || ""}|${filters?.account || ""}`;
    this.ctrl?.abort();
    const ac = (this.ctrl = new AbortController());
    const onAbort = () => ac.abort();
    signal?.addEventListener("abort", onAbort, { once: true });
    const id = ++this.gen;
    try {
      const res = await get("/api/usage/heatmap" + query({
        days: DAYS,
        key: filters?.key,
        model: filters?.model,
        account: filters?.account,
      }), { signal: ac.signal });
      if (id !== this.gen || ac.signal.aborted) return;
      this.error = false;
      this.lastFilterSig = filterSig;
      this.tz = parseServerTZ(res?.now);
      this.data = res;
      this.selectedDay = selectedDayFromRange(this.lastRange, this.tz);
      this.paint();
    } catch (e) {
      if (e?.name === "AbortError") return;
      if (id !== this.gen) return;
      this.error = true;
      if (filterSig !== this.lastFilterSig) {
        this.data = null;
        this.lastFilterSig = filterSig;
      }
      this.paint();
    } finally {
      signal?.removeEventListener("abort", onAbort);
    }
  }
}
