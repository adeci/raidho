import { $, h, fill, copy } from "./dom.js";
import { get, post } from "./api.js";
import { int, stamp, ago } from "./fmt.js";
import { allowText, costCell, keyCell, revokedDrawer, emptyRow } from "./tables.js";

const path = name => `/api/admin/keys/${encodeURIComponent(name)}`;
// No rules, or "all", allow every model.
const rules = v => (v.trim().toLowerCase() === "all" ? [] : v.split(","));

// While its form is open the view skips redraws, so typing is never lost.
export function editable(value, attrs, onSave) {
  const cell = h("span");
  const show = refocus => {
    const btn = h("button.btn.small", { type: "button", onclick: edit }, "edit");
    fill(cell, h("span.val", { title: value }, value), " ", btn);
    if (refocus) btn.focus();
  };
  function edit() {
    const input = h("input", { ...attrs, value, onkeydown: e => {
      if (e.key !== "Escape") return;
      e.preventDefault();
      show(true);
    } });
    fill(cell, h("form", { class: "form inline", onsubmit: async e => {
      e.preventDefault();
      const old = value;
      value = input.value.trim();
      show();
      if ((await onSave(value)) === null) {
        value = old;
        show();
      }
    } }, input, h("button.btn.small.primary", { type: "submit" }, "save"), h("button.btn.small", { type: "button", onclick: () => show(true) }, "cancel")));
    input.focus();
  }
  show();
  return cell;
}

function created(res) {
  const button = h("button.btn.small", { type: "button", onclick: () => copy(res.secret, button) }, "copy");
  return h("div.panel",
    h("h3", res.key.name, " ", h("small", allowText(res.key.allow))),
    h("div.secret", h("code", res.secret), button, h("button.btn.small", { type: "button", onclick: e => e.target.closest(".panel").remove() }, "done")),
    h("p.note.warn", "Copy it now; it won't be shown again."));
}

let wired = false;
let revokedOpen = false;

export const keysView = {
  async load({ act }, signal) {
    const el = $("#key-status");
    if (!wired) {
      wired = true;
      $("#key-form").addEventListener("submit", async e => {
        e.preventDefault();
        const f = e.target;
        const res = await act(el, () => post("/api/admin/keys", { name: f.name.value.trim(), allow: rules(f.allow.value), inflight_cap: Number(f.cap.value) || 0 }));
        if (res) {
          fill($("#key-created"), created(res));
          f.name.value = "";
          f.allow.value = "";
        }
      });
    }
    if ($("#key-table form")) return null;
    const res = await get("/api/keys", { signal });
    if (signal?.aborted) return null;
    const active = res.keys.filter(k => !k.revoked_at);
    const revoked = res.keys.filter(k => k.revoked_at);
    const main = h("table",
      h("thead", h("tr", h("th", "key"), h("th", "models"), h("th", "in-flight cap"), h("th.n", "live"), h("th", "created"),
        h("th", "last used"), h("th.n", "req today"), h("th.n", "today"), h("th.n", "month"), h("th"))),
      h("tbody", active.length ? active.map(k => {
        const allow = allowText(k.allow);
        return h("tr",
          keyCell(k),
          h("td.m.allow-edit", editable(allow, { placeholder: "all", "aria-label": `models of ${k.name}` },
            v => act(el, () => post(path(k.name) + "/allow", { allow: rules(v) }), `Models of ${k.name} set.`))),
          h("td.m", editable(String(k.inflight_cap), { type: "number", min: 1, max: 1024, "aria-label": `in-flight cap of ${k.name}` },
            v => act(el, () => post(path(k.name) + "/cap", { inflight_cap: Number(v) }), `Cap set to ${v}.`))),
          h("td.n", int(k.in_flight)), h("td.m.dim", stamp(k.created_at)), h("td.m.dim", ago(k.last_used_at)),
          h("td.n", int(k.today.requests)), costCell(k.today), costCell(k.month),
          h("td", h("div.actions", h("button.btn.small.danger", { type: "button", onclick: () => {
            if (confirm(`Revoke ${k.name}?`)) act(el, () => post(path(k.name) + "/revoke"), `Revoked ${k.name}.`);
          } }, "revoke"))));
      }) : emptyRow(10, revoked.length ? "No active keys." : "No keys.")));
    const drawer = revoked.length ? revokedDrawer(revoked.length, h("table",
      h("thead", h("tr", h("th", "key"), h("th", "models"), h("th.n", "in-flight cap"), h("th.n", "live"), h("th", "created"),
        h("th", "last used"), h("th.n", "req today"), h("th.n", "today"), h("th.n", "month"))),
      h("tbody", revoked.map(k => {
        const allow = allowText(k.allow);
        return h("tr.gone",
          keyCell(k), h("td.m.dim.allow-col", { title: allow }, allow),
          h("td.n", int(k.inflight_cap)), h("td.n", int(k.in_flight)),
          h("td.m.dim", stamp(k.created_at)), h("td.m.dim", ago(k.last_used_at)),
          h("td.n", int(k.today.requests)), costCell(k.today), costCell(k.month));
      }))), { open: revokedOpen, onToggle: open => { revokedOpen = open; } }) : null;
    fill($("#key-table"), main, drawer);
    return res;
  },
};
