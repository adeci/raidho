import { $, h, fill, glyph, element, seg } from "./dom.js";
import { get, post, put, del } from "./api.js";
import { ago, int, plural } from "./fmt.js";
import { emptyRow } from "./tables.js";

const FORMATS = [["messages", "messages (Anthropic)"], ["responses", "responses (OpenAI)"], ["chat", "chat completions"]];
const path = name => `/api/admin/upstreams/${encodeURIComponent(name)}`;
const listed = (verb, res) => `${verb} ${res.upstream.name}: ${res.models_error ? "model list failed: " + res.models_error : plural(res.models, "model")}.`;

// u is null for a new upstream.
function upstreamForm(u, act) {
  const f = $("#up-form");
  let auth = u?.auth || "bearer";
  const key = h("input", { name: "api_key", type: "password", autocomplete: "off" });
  const keyField = h("label.f.grow", "API key", key);
  const syncKey = () => {
    key.disabled = auth === "none";
    key.placeholder = auth === "none" ? "not used" : u?.has_key ? "unchanged" : "";
  };
  syncKey();
  fill($("#up-title"), u ? `Edit ${u.name}` : "Add upstream");
  fill(f,
    h("label.f", "name", h("input", { name: "name", required: true, value: u?.name || "", readonly: !!u, maxlength: 64, placeholder: "e.g. deepinfra", autocomplete: "off" })),
    h("label.f.grow", "base URL", h("input", { name: "base_url", type: "url", required: true, value: u?.base_url || "", placeholder: "https://api.example.com" })),
    h("div.f", "auth", seg("auth", ["bearer", "x-api-key", "none"].map(a => [a, a]), auth, v => { auth = v; syncKey(); })),
    keyField,
    h("div.f", "formats", h("span.checks", { role: "group", "aria-label": "formats" }, FORMATS.map(([v, text]) =>
      h("label", h("input", { type: "checkbox", name: "formats", value: v, checked: (u?.formats || ["chat"]).includes(v) }), text)))),
    h("label.f", "price provider", h("input", { name: "price_provider", value: u?.price_provider || "", placeholder: "models.dev id or free", autocomplete: "off",
      title: "A models.dev provider id, or free for a server that costs nothing. Empty takes the prices the upstream lists; models it lists no price for stay unpriced." })),
    h("button.btn.primary", { type: "submit" }, u ? "Save" : "Add"),
    u ? h("button.btn", { type: "button", onclick: () => upstreamForm(null, act) }, "Cancel") : null);
  f.onsubmit = async e => {
    e.preventDefault();
    const body = {
      name: f.name.value.trim(),
      base_url: f.base_url.value.trim(),
      auth,
      api_key: auth === "none" ? "" : key.value,
      formats: [...f.querySelectorAll("input[name=formats]:checked")].map(c => c.value),
      price_provider: f.price_provider.value.trim(),
    };
    const res = await act($("#up-status"), () => (u ? put(path(u.name), body) : post("/api/admin/upstreams", body)), r => listed(u ? "Saved" : "Added", r));
    if (res) upstreamForm(null, act);
  };
}

let wired = false;

export const upstreamsView = {
  async load({ act }, signal) {
    if (!wired) {
      wired = true;
      upstreamForm(null, act);
    }
    const el = $("#up-status");
    const res = await get("/api/upstreams", { signal });
    if (signal?.aborted) return null;
    fill($("#up-table"), h("table.admin-ups",
      h("thead", h("tr", h("th", "upstream"), h("th", "base URL"), h("th", "auth"), h("th", "key"), h("th", "formats"), h("th", "price provider"), h("th"))),
      h("tbody", res.upstreams.length ? res.upstreams.map(u => h("tr",
        h("td.m.au-name", glyph(element("static", u.auth)), u.name), h("td.m.dim.url-col.au-url", { title: u.base_url }, u.base_url), h("td.au-auth", u.auth),
        h("td.dim.au-key", u.auth === "none" ? "—" : u.has_key ? "stored" : h("span.warn", "missing")),
        h("td.dim.au-fmt", u.formats.join(", ")), h("td.dim.au-price", u.price_provider || "own list"),
        h("td.au-act", h("div.actions",
          h("button.btn.small", { type: "button", onclick: () => { upstreamForm(u, act); $("#up-form").scrollIntoView({ block: "nearest" }); } }, "edit"),
          h("button.btn.small.danger", { type: "button", onclick: () => {
            if (confirm(`Remove ${u.name}?`)) act(el, () => del(path(u.name)), `Removed ${u.name}.`);
          } }, "remove"))))) : emptyRow(7, "No upstreams."))));
    return res;
  },
};

let catalogWired = false;

export const catalogView = {
  async load({ act }, signal) {
    const el = $("#catalog-status");
    if (!catalogWired) {
      catalogWired = true;
      $("#refresh-models").addEventListener("click", () => act(el, () => post("/api/admin/models/refresh"),
        r => (r.error ? `Some lists failed: ${r.error}` : `${plural(r.catalog.reduce((n, c) => n + c.models, 0), "model")} from ${plural(r.catalog.length, "upstream")}.`)));
      $("#refresh-prices").addEventListener("click", () => act(el, () => post("/api/admin/prices/refresh"),
        r => (r.error ? `Price fetch failed: ${r.error}` : `${plural(r.status.models, "model")} priced, ${plural(r.repriced, "row")} repriced.`)));
    }
    const [models, prices, ups] = await Promise.all([get("/api/models", { signal }), get("/api/prices", { signal }), get("/api/upstreams", { signal })]);
    if (signal?.aborted) return null;
    const auth = new Map(ups.upstreams.map(u => [u.name, u.auth]));
    const p = prices.status;
    fill($("#catalog-table"), h("table.admin-cat",
      h("thead", h("tr", h("th.cat-src", "source"), h("th.n.cat-cnt", "models"), h("th.cat-ok", "last success"), h("th.cat-err", "last error"))),
      h("tbody",
        models.upstreams.map(c => h("tr",
          h("td.m.cat-src", glyph(element(auth.has(c.upstream) ? "static" : c.upstream, auth.get(c.upstream))), c.upstream), h("td.n.cat-cnt", int(c.models)),
          h("td.dim.cat-ok", ago(c.refreshed_at)), h("td.cat-err", { class: c.error ? "warn" : "dim cat-err-none" }, c.error ? `${ago(c.error_at)}: ${c.error}` : "—"))),
        h("tr", h("td.m.cat-src", "models.dev prices"), h("td.n.cat-cnt", int(p.models)), h("td.dim.cat-ok", ago(p.fetched_at)),
          h("td.cat-err", { class: p.error ? "warn" : "dim cat-err-none" }, p.error ? `${ago(p.error_at)}: ${p.error}` : "—")))));
    return models;
  },
};
