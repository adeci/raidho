import path from "node:path";
import { pathToFileURL } from "node:url";

const jsDir = process.argv[2];
if (!jsDir) {
  console.error("usage: web-check.mjs <js-dir>");
  process.exit(2);
}

class El {
  constructor(tag) {
    this.tagName = tag;
    this.attrs = {};
    this.style = {};
    this.children = [];
    this.parentElement = null;
    this.parentNode = null;
    this.className = "";
    this.classList = { toggle() {}, add() {}, remove() {}, contains: () => false };
    this.hidden = false;
    this._text = "";
    this.isConnected = false;
    this.dataset = {};
  }
  get textContent() { return this._text; }
  set textContent(v) { this._text = String(v); this.children = []; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  removeAttribute(k) { delete this.attrs[k]; }
  append(...nodes) {
    for (const n of nodes) {
      if (n == null) continue;
      if (typeof n === "string") { this._text += n; continue; }
      n.parentElement = this;
      n.parentNode = this;
      this.children.push(n);
    }
  }
  appendChild(n) { this.append(n); return n; }
  insertBefore(n, ref) {
    n.parentElement = this;
    n.parentNode = this;
    const i = this.children.indexOf(ref);
    if (i < 0) this.children.push(n);
    else this.children.splice(i, 0, n);
    return n;
  }
  replaceChildren(...nodes) { this.children = []; this._text = ""; this.append(...nodes); }
  remove() { this.parentElement = null; this.parentNode = null; }
  addEventListener() {}
  removeEventListener() {}
  querySelector() { return null; }
  getClientRects() { return []; }
  getBoundingClientRect() { return { left: 0, top: 0, width: 600, height: 204 }; }
}

globalThis.Node = El;
globalThis.document = {
  hidden: true,
  createElement: t => new El(t),
  createElementNS: (_ns, t) => new El(t),
  createTextNode: s => String(s),
  addEventListener() {},
  removeEventListener() {},
};
globalThis.window = {
  matchMedia: () => ({ matches: true }),
  addEventListener() {},
  removeEventListener() {},
};
globalThis.localStorage = { getItem: () => null, setItem() {} };

const spline = await import(pathToFileURL(path.join(jsDir, "spline.js")).href);

const wrapBar = new El("div");
const svgBar = new El("svg");
wrapBar.append(svgBar);
const barOpts = {
  idPrefix: "act",
  count: 6,
  W: 600,
  H: 180,
  niceScale: "req",
  series: [
    { key: "claude", label: "claude", color: "#58a6ff", values: [0, 5, 12, 8, 25, 3] },
    { key: "codex", label: "codex", color: "#3fb950", values: [1, 2, 0, 4, 2, 1] },
  ],
  formatValue: v => `${v} req`,
  formatBucket: i => `b${i}`,
};
const b1 = spline.renderBarChart(svgBar, barOpts);
const b2 = spline.renderBarChart(svgBar, barOpts);
spline.renderBarChart(svgBar, { ...barOpts, series: [] });
spline.renderBarChart(svgBar, { ...barOpts, niceScale: null });
if (b1.peak !== 27 || b2.peak !== 27) throw new Error(`unexpected bar peak: ${b1.peak}/${b2.peak}`);

const wrapSp = new El("div");
const svgSp = new El("svg");
wrapSp.append(svgSp);
const spOpts = {
  idPrefix: "usg",
  mode: "overlay",
  count: 6,
  W: 600,
  H: 204,
  niceScale: "tok",
  series: [
    { key: "workstation", label: "workstation", color: "#58a6ff", values: [1e6, 2e6, 3e6, 5e6, 1e7, 2e8] },
    { key: "laptop", label: "laptop", color: "#3fb950", values: [0, 5e4, 1e5, 2e4, 0, 1e4] },
  ],
  formatValue: v => `${v}`,
  formatBucket: i => `b${i}`,
};
const s1 = spline.renderSplineChart(svgSp, { ...spOpts, yScale: "linear" });
const s2 = spline.renderSplineChart(svgSp, { ...spOpts, yScale: "log" });
const s3 = spline.renderSplineChart(svgSp, { ...spOpts, yScale: "log" });
spline.renderSplineChart(svgSp, { ...spOpts, yScale: "linear", series: [spOpts.series[1]] });
spline.renderSplineChart(svgSp, { ...spOpts, yScale: "log", niceScale: "cost", series: [{ key: "a", label: "a", color: "#fff", values: [1000, 500000, 1e8] }] });
if (s1.peak !== 2e8 || s2.peak !== 2e8 || s3.peak !== 2e8) throw new Error("unexpected spline peak");
