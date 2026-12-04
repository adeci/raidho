import { setServerTime } from "./fmt.js";

class APIError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

export const conn = { at: 0, error: "" };
const listeners = new Set();
const assetListeners = new Set();
let seenAssets = "";
export const onConn = fn => listeners.add(fn);
export const onAssetsChange = fn => assetListeners.add(fn);
function mark(error) {
  if (!error) conn.at = Date.now();
  conn.error = error;
  for (const fn of listeners) fn(conn);
}
function trackAssets(res) {
  const tag = res?.headers?.get?.("x-raidho-assets") || "";
  if (!tag) return;
  if (!seenAssets) {
    seenAssets = tag;
    return;
  }
  if (tag !== seenAssets) {
    seenAssets = tag;
    for (const fn of assetListeners) fn(tag);
  }
}

async function call(method, path, body, opts) {
  const init = { method, headers: { accept: "application/json" }, credentials: "same-origin" };
  if (opts?.signal) init.signal = opts.signal;
  if (body !== undefined) {
    init.headers["content-type"] = "application/json";
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(path, init);
  } catch (err) {
    if (err?.name === "AbortError") throw err;
    mark("server unreachable");
    throw new APIError(0, "server unreachable");
  }
  const text = await res.text();
  trackAssets(res);
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = null; }
  if (!res.ok) {
    const msg = data?.error || `HTTP ${res.status}${res.statusText ? " " + res.statusText : ""}`;
    throw new APIError(res.status, msg);
  }
  if (data && typeof data === "object" && (data.now || data.tz || data.tz_abbr)) {
    setServerTime(data);
  }
  mark("");
  return data;
}

export const get = (path, opts) => call("GET", path, undefined, opts);
export const post = (path, body, opts) => call("POST", path, body ?? {}, opts);
export const put = (path, body, opts) => call("PUT", path, body, opts);
export const del = (path, opts) => call("DELETE", path, undefined, opts);

export function query(params) {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v !== "" && v !== null && v !== undefined) q.set(k, v);
  const s = q.toString();
  return s ? "?" + s : "";
}
