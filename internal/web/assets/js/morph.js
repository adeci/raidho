const NUM_RE = /^([^\d]*)(\d+(?:,\d{3})*|\d+)(?:\.(\d+))?(.*)$/;
const states = new WeakMap();
const reducedMQ = typeof window !== "undefined" && typeof window.matchMedia === "function"
  ? window.matchMedia("(prefers-reduced-motion: reduce)")
  : null;

function parseNum(str) {
  const m = /([+-−]?\d[\d,]*(?:\.\d+)?)\s*([kKmMbBtT])?/.exec(str);
  if (!m) return NaN;
  let v = Number(m[1].replaceAll(",", "").replace("−", "-"));
  const u = m[2]?.toLowerCase();
  if (u === "k") v *= 1e3;
  else if (u === "m") v *= 1e6;
  else if (u === "b") v *= 1e9;
  else if (u === "t") v *= 1e12;
  return v;
}

function tokenize(str) {
  const m = NUM_RE.exec(str);
  if (!m) return null;
  const [, pre, intPart, fracPart, suf] = m;
  const tokens = [];
  if (pre) tokens.push({ key: "pre", val: pre, kind: "sym", rank: -10000 });
  const intRev = [];
  let digitsRight = 0;
  for (let i = intPart.length - 1; i >= 0; i--) {
    const ch = intPart[i];
    if (ch === ",") {
      intRev.push({ key: `c${digitsRight}`, val: ",", kind: "sep", rank: -100 - digitsRight * 2 + 1 });
    } else {
      intRev.push({ key: `i${digitsRight}`, val: ch, kind: "d", rank: -100 - digitsRight * 2 });
      digitsRight++;
    }
  }
  for (let i = intRev.length - 1; i >= 0; i--) tokens.push(intRev[i]);
  if (fracPart !== undefined) {
    tokens.push({ key: "dot", val: ".", kind: "sep", rank: 0 });
    for (let j = 0; j < fracPart.length; j++) {
      tokens.push({ key: `f${j}`, val: fracPart[j], kind: "d", rank: 1 + j });
    }
  }
  if (suf) tokens.push({ key: "suf", val: suf, kind: "sym", rank: 10000 });
  return tokens;
}

function makeSlot(tok) {
  const slot = document.createElement("span");
  slot.className = `morph-slot morph-${tok.kind}`;
  slot.dataset.k = tok.key;
  slot.dataset.r = String(tok.rank);
  const cur = document.createElement("span");
  cur.className = "morph-cur";
  cur.textContent = tok.val;
  slot.append(cur);
  return { key: tok.key, val: tok.val, kind: tok.kind, rank: tok.rank, slot, cur };
}

function settle(st) {
  if (st.timer) {
    clearTimeout(st.timer);
    st.timer = 0;
  }
  if (!st.vis) return;
  st.vis.classList.remove("is-anim");
  for (const exit of st.vis.querySelectorAll(".morph-exit")) exit.remove();
  for (const out of st.vis.querySelectorAll(".morph-out")) out.remove();
  if (st.slots) {
    for (const rec of st.slots.values()) {
      rec.slot.classList.remove("morph-anim", "morph-exit");
      rec.slot.style.width = "";
      rec.cur.style.transform = "";
      rec.cur.style.opacity = "";
    }
  }
}

function mountStatic(el, st, str, tokens, nextNum, dur) {
  settle(st);
  const vis = document.createElement("span");
  vis.className = "morph morph-vis";
  vis.setAttribute("aria-hidden", "true");
  if (dur != null) vis.style.setProperty("--morph-ms", `${dur}ms`);
  const slots = new Map();
  for (const tok of tokens) {
    const rec = makeSlot(tok);
    slots.set(tok.key, rec);
    vis.append(rec.slot);
  }
  el.replaceChildren(vis);
  el.setAttribute("aria-label", str);
  st.ownedAria = true;
  st.vis = vis;
  st.slots = slots;
  st.tokens = tokens;
  st.text = str;
  st.num = nextNum;
  st.dur = dur;
  st.reduced = false;
}

function mountPlain(el, st, str, nextNum, reduced) {
  settle(st);
  if (st.ownedAria) {
    el.removeAttribute("aria-label");
    st.ownedAria = false;
  }
  if (st.vis || el.textContent !== str) el.textContent = str;
  st.vis = null;
  st.slots = null;
  st.tokens = null;
  st.text = str;
  st.num = nextNum;
  st.reduced = reduced;
}

function insertByRank(vis, rec) {
  for (let child = vis.firstElementChild; child; child = child.nextElementSibling) {
    if (Number(child.dataset.r) > rec.rank) {
      vis.insertBefore(rec.slot, child);
      return;
    }
  }
  vis.append(rec.slot);
}

export function morphReset(el) {
  if (!el) return;
  const st = states.get(el);
  if (!st) return;
  settle(st);
  if (st.ownedAria) el.removeAttribute("aria-label");
  states.delete(el);
}

export function morphNumber(el, text, num, opts) {
  if (!el) return;
  const str = text == null ? "" : String(text);
  const nextNum = typeof num === "number" && Number.isFinite(num) ? num : parseNum(str);
  const dur = opts && typeof opts.duration === "number" && opts.duration > 0 ? opts.duration : null;
  const reduced = !!reducedMQ?.matches;

  let st = states.get(el);
  const attached = !!(st && (st.vis ? st.vis.parentNode === el : el.textContent === st.text));
  if (st && attached && st.text === str && st.reduced === reduced) return;

  if (!st) {
    st = { text: null, num: NaN, vis: null, slots: null, tokens: null, timer: 0, dur: null, reduced: false, ownedAria: false };
    states.set(el, st);
  } else if (!attached) {
    settle(st);
    st.vis = null;
    st.slots = null;
    st.tokens = null;
  }

  if (reduced) {
    mountPlain(el, st, str, nextNum, true);
    return;
  }

  const tokens = tokenize(str);
  if (!tokens) {
    mountPlain(el, st, str, nextNum, false);
    return;
  }

  if (!st.vis || !st.tokens || document.hidden || !el.isConnected || el.getClientRects().length === 0) {
    mountStatic(el, st, str, tokens, nextNum, dur);
    return;
  }

  settle(st);
  if (dur !== st.dur) {
    if (dur != null) st.vis.style.setProperty("--morph-ms", `${dur}ms`);
    else st.vis.style.removeProperty("--morph-ms");
    st.dur = dur;
  }

  const dir = Number.isFinite(nextNum) && Number.isFinite(st.num) && nextNum !== st.num
    ? (nextNum > st.num ? 1 : -1)
    : 1;
  const fromY = `translate3d(0, ${dir * 105}%, 0)`;
  const toY = `translate3d(0, ${-dir * 105}%, 0)`;

  const nextMap = new Map(tokens.map(t => [t.key, t]));
  const exiting = [];
  const changing = [];
  const entering = [];

  for (const [key, rec] of st.slots) {
    const nextTok = nextMap.get(key);
    if (!nextTok) {
      exiting.push({ rec, oldW: rec.slot.getBoundingClientRect().width });
    } else if (nextTok.val !== rec.val) {
      const oldW = rec.kind !== "d" ? rec.slot.getBoundingClientRect().width : null;
      changing.push({ rec, nextTok, oldW, out: null, newW: null });
    }
  }

  for (const tok of tokens) {
    if (!st.slots.has(tok.key)) {
      const rec = makeSlot(tok);
      insertByRank(st.vis, rec);
      entering.push({ rec, newW: 0 });
    }
  }

  for (const ch of changing) {
    const { rec, nextTok } = ch;
    const out = rec.cur;
    out.className = "morph-out";
    out.setAttribute("aria-hidden", "true");
    const cur = document.createElement("span");
    cur.className = "morph-cur";
    cur.textContent = nextTok.val;
    rec.slot.append(cur);
    rec.cur = cur;
    rec.val = nextTok.val;
    ch.out = out;
  }

  for (const en of entering) en.newW = en.rec.slot.getBoundingClientRect().width;
  for (const ch of changing) {
    if (ch.oldW != null) ch.newW = ch.rec.cur.getBoundingClientRect().width;
  }

  st.vis.classList.add("is-anim");

  for (const ex of exiting) {
    ex.rec.slot.classList.add("morph-exit");
    ex.rec.slot.style.width = `${ex.oldW}px`;
    ex.rec.cur.style.transform = "translate3d(0, 0, 0)";
    ex.rec.cur.style.opacity = "1";
    st.slots.delete(ex.rec.key);
  }

  for (const en of entering) {
    en.rec.slot.style.width = "0px";
    en.rec.cur.style.transform = fromY;
    en.rec.cur.style.opacity = "0";
    st.slots.set(en.rec.key, en.rec);
  }

  for (const ch of changing) {
    ch.out.style.transform = "translate3d(0, 0, 0)";
    ch.out.style.opacity = "1";
    ch.rec.cur.style.transform = fromY;
    ch.rec.cur.style.opacity = "0";
    if (ch.oldW != null && ch.newW != null && Math.abs(ch.newW - ch.oldW) > 0.5) {
      ch.rec.slot.style.width = `${ch.oldW}px`;
    }
  }

  void st.vis.offsetWidth;

  for (const ex of exiting) {
    ex.rec.slot.classList.add("morph-anim");
    ex.rec.slot.style.width = "0px";
    ex.rec.cur.style.transform = toY;
    ex.rec.cur.style.opacity = "0";
  }

  for (const en of entering) {
    en.rec.slot.classList.add("morph-anim");
    en.rec.slot.style.width = `${en.newW}px`;
    en.rec.cur.style.transform = "translate3d(0, 0, 0)";
    en.rec.cur.style.opacity = "1";
  }

  for (const ch of changing) {
    ch.rec.slot.classList.add("morph-anim");
    ch.out.style.transform = toY;
    ch.out.style.opacity = "0";
    ch.rec.cur.style.transform = "translate3d(0, 0, 0)";
    ch.rec.cur.style.opacity = "1";
    if (ch.oldW != null && ch.newW != null && Math.abs(ch.newW - ch.oldW) > 0.5) {
      ch.rec.slot.style.width = `${ch.newW}px`;
    }
  }

  el.setAttribute("aria-label", str);
  st.ownedAria = true;
  st.tokens = tokens;
  st.text = str;
  st.num = nextNum;

  st.timer = setTimeout(() => settle(st), (dur || 320) + 60);
}
