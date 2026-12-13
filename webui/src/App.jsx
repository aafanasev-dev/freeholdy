import { Fragment, useState, useEffect, useLayoutEffect, useRef, useCallback, useMemo } from "react";
import { createPortal } from "react-dom";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import { zip as fflateZip } from "fflate";
import "@xterm/xterm/css/xterm.css";

const BASE = import.meta.env.VITE_API_URL || "https://api.your_domain.com";
// The server's base domain, derived from the API URL (strip the scheme + the `api.`
// host prefix): e.g. https://api.acme.com → acme.com. Projects are served under it.
const DOMAIN = BASE.replace(/^https?:\/\/api\./, "").replace(/^https?:\/\//, "");
const POLL_MS = 1000;
const CHUNK_SIZE = 1024 * 1024;   // 1 MiB pieces — stays under nginx's 1 MB default body limit

// ── Deploy history (localStorage) ─────────────────────────────────────────────
// Remember each project's last deploy source so redeploys pre-fill. Git URLs are fully
// reusable (URL + branch); local files/folder can only be remembered as a hint (browsers
// never expose a file path and can't re-read files without a fresh user pick).
// Shape: { projects: { [name]: { srcKind, gitUrl, branch, label, ts } },
//          recentGitUrls: [ { gitUrl, branch, name, ts }, … ] }   // srcKind ∈ git|files|folder
const DEPLOY_HISTORY_KEY = "freeholdy_deploy_history";
const RECENT_GIT_CAP = 8;

const loadDeployHistory = () => {
  try {
    const h = JSON.parse(localStorage.getItem(DEPLOY_HISTORY_KEY) || "{}");
    return { projects: h.projects || {}, recentGitUrls: h.recentGitUrls || [] };
  } catch { return { projects: {}, recentGitUrls: [] }; }
};

const getProjectDeploy = (name) => loadDeployHistory().projects[name] || null;
const getRecentGitUrls = () => loadDeployHistory().recentGitUrls;

const saveProjectDeploy = (name, entry) => {
  try {
    const h = loadDeployHistory();
    const full = { ...entry, ts: Date.now() };
    h.projects[name] = full;
    if (entry.srcKind === "git" && entry.gitUrl) {
      h.recentGitUrls = [
        { gitUrl: entry.gitUrl, branch: entry.branch || "", name, ts: full.ts },
        ...h.recentGitUrls.filter(r => r.gitUrl !== entry.gitUrl),
      ].slice(0, RECENT_GIT_CAP);
    }
    localStorage.setItem(DEPLOY_HISTORY_KEY, JSON.stringify(h));
  } catch { /* localStorage full / disabled — remembering is best-effort */ }
};

// Human-readable label for a files/folder selection, e.g. "folder 'myapp' · 42 files".
const describeSelection = (srcKind, entries, rootName) =>
  srcKind === "folder" && rootName
    ? `folder '${rootName}' · ${entries.length} file${entries.length !== 1 ? "s" : ""}`
    : `${entries.length} file${entries.length !== 1 ? "s" : ""}`;

// ── API factory ───────────────────────────────────────────────────────────────
const mkApi = (token) => {
  const h = { Authorization: `Bearer ${token}`, "Content-Type": "application/json" };
  const hf = { Authorization: `Bearer ${token}` };
  // FastAPI reports a plain string in `detail` for HTTPException, but a list of
  // {loc, msg, …} objects for a 422 request-validation failure — flatten those to text
  // so callers surfacing e.message never render "[object Object]".
  const detailText = (d, status) => {
    if (typeof d === "string" && d) return d;
    if (Array.isArray(d) && d.length) {
      // pydantic prefixes a custom validator's ValueError with "Value error, " — noise here.
      return d.map(x => (x?.msg || JSON.stringify(x)).replace(/^Value error, /, "")).join("\n");
    }
    return `HTTP ${status}`;
  };
  const unwrap = async (r) => {
    if (!r.ok) {
      const e = await r.json().catch(() => ({}));
      // `detail` and `status` ride along for callers that map a 422 onto form fields.
      throw Object.assign(new Error(detailText(e.detail, r.status)), { detail: e.detail, status: r.status });
    }
    return r.json();
  };
  const hr = { Authorization: `Bearer ${token}`, "Content-Type": "application/octet-stream" };
  return {
    get:  (p)    => fetch(`${BASE}${p}`, { headers: h }).then(unwrap),
    post: (p, b) => fetch(`${BASE}${p}`, { method: "POST", headers: h, body: b != null ? JSON.stringify(b) : undefined }).then(unwrap),
    put:  (p, b) => fetch(`${BASE}${p}`, { method: "PUT", headers: h, body: b != null ? JSON.stringify(b) : undefined }).then(unwrap),
    form: (p, fd) => fetch(`${BASE}${p}`, { method: "POST", headers: hf, body: fd }).then(unwrap),
    raw:  (p, body) => fetch(`${BASE}${p}`, { method: "POST", headers: hr, body }).then(unwrap),
    // Raw bytes, for the pieces of a staged volume archive (unwrap would try to parse JSON).
    bytes: (p) => fetch(`${BASE}${p}`, { headers: hf }).then(async r => {
      if (!r.ok) { const e = await r.json().catch(() => ({})); throw new Error(detailText(e.detail, r.status)); }
      return new Uint8Array(await r.arrayBuffer());
    }),
    del:  (p)    => fetch(`${BASE}${p}`, { method: "DELETE", headers: h }).then(unwrap),
  };
};

// ── Theme ─────────────────────────────────────────────────────────────────────
// Cool blue-slate dark palette. Coral (C.brand) is identity only — the wordmark and
// the favicon. Money green (C.money) is the primary action + active state: Deploy /
// install buttons, the active nav item, selected tabs and rows. Blue is links + the
// focus ring; green(mint)/amber/red stay reserved for container status semantics.
// Translucent tint tokens let variant buttons / chips / badges read on the dark surfaces.
const C = {
  // surfaces — cool blue-slate
  bg:     "#0F1421",   // app background
  s1:     "#161C2B",   // primary panel / card surface
  s2:     "#1C2334",   // nav rail / header / secondary surface
  s3:     "#242D40",   // tertiary surface (default buttons, fills, code bg)
  bd:     "#2E3750",   // subtle border
  bdB:    "#3D4964",   // stronger border
  // brand (identity only — wordmark / favicon)
  brand:  "#FF6B4A",
  brandH: "#FF8563",
  // money green — primary action + active state
  money:    "#4EB06B",
  moneyH:   "#61C07E",
  moneyA:   "#3C9557",
  moneyInk: "#0A1E12",   // dark text on money-green fills
  moneyFill:"rgba(78,176,107,.16)", moneyBd:"rgba(78,176,107,.44)",
  // status semantics
  green:  "#34D399",   // success / running
  amber:  "#F5B740",   // warning / exited
  red:    "#F26D62",   // error / danger
  blue:   "#5B9EFF",   // info / links / focus
  // text ramp
  txt:    "#E9EDF5",   // primary text
  muted:  "#98A2BA",   // secondary text
  dim:    "#657089",   // tertiary text / placeholders
  shadow: "0 1px 2px rgba(0,0,0,.35), 0 6px 20px rgba(0,0,0,.35)",
  ff:     "'Inter', -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif",
  mono:   "'JetBrains Mono', 'Roboto Mono', monospace",
  // accents / tints
  purple: "#9E8CFF",   // versions button accent
  brandFill: "rgba(255,107,74,.14)",  brandBd: "rgba(255,107,74,.42)",
  purpleFill:"rgba(158,140,255,.15)", purpleBd:"rgba(158,140,255,.42)",
  blueFill:  "rgba(91,158,255,.14)",  blueBd:  "rgba(91,158,255,.42)",
  greenFill: "rgba(52,211,153,.14)",  greenBd: "rgba(52,211,153,.40)",
  amberFill: "rgba(245,183,64,.14)",  amberBd: "rgba(245,183,64,.42)",
  redFill:   "rgba(242,109,98,.15)",  redBd:   "rgba(242,109,98,.42)",
  // project-card header actions — one color per button (see ProjectCard's `actions`)
  dkgreen: "#2F9E55", dkgreenFill: "rgba(47,158,85,.16)",  dkgreenBd: "rgba(47,158,85,.50)",
  magenta: "#E05FD0", magentaFill: "rgba(224,95,208,.14)", magentaBd: "rgba(224,95,208,.42)",
  yellow:  "#EED24A", yellowFill:  "rgba(238,210,74,.13)", yellowBd:  "rgba(238,210,74,.42)",
  orange:  "#FF9F43", orangeFill:  "rgba(255,159,67,.14)", orangeBd:  "rgba(255,159,67,.42)",
  dkorange:"#E2702A", dkorangeFill:"rgba(226,112,42,.16)", dkorangeBd:"rgba(226,112,42,.48)",
  ltgrey:  "#C3CAD8", ltgreyFill:  "rgba(195,202,216,.10)",ltgreyBd:  "rgba(195,202,216,.40)",
  dkred:   "#D0413A", dkredFill:   "rgba(208,65,58,.22)",  dkredBd:   "rgba(208,65,58,.55)",
};

const SC = {
  running: C.green, done: C.green,
  exited: C.amber, aborted: C.amber,
  error: C.red,
  no_image: C.muted, not_found: C.muted, no_job: C.muted,
  waiting_interactive: C.blue, connecting: C.muted,
};
const SI = {
  running: "▶", done: "✓", exited: "■", aborted: "⚠",
  error: "✗", no_image: "○", not_found: "○", no_job: "—",
  waiting_interactive: "⌨", connecting: "…",
};

// ── Tiny shared components ────────────────────────────────────────────────────
// Outlined tint variants for the ProjectCard header actions (one color per action).
const BTN_TINTS = {
  green:    { bg: C.moneyFill,    color: C.money,    bd: C.moneyBd },
  dkgreen:  { bg: C.dkgreenFill,  color: C.dkgreen,  bd: C.dkgreenBd },
  magenta:  { bg: C.magentaFill,  color: C.magenta,  bd: C.magentaBd },
  yellow:   { bg: C.yellowFill,   color: C.yellow,   bd: C.yellowBd },
  orange:   { bg: C.orangeFill,   color: C.orange,   bd: C.orangeBd },
  dkorange: { bg: C.dkorangeFill, color: C.dkorange, bd: C.dkorangeBd },
  grey:     { bg: C.ltgreyFill,   color: C.ltgrey,   bd: C.ltgreyBd },
  dkred:    { bg: C.dkredFill,    color: C.dkred,    bd: C.dkredBd },
};
const Btn = ({ children, onClick, v = "default", sm, disabled, busy, title, style: st = {} }) => {
  const vs = {
    default: { bg: C.s3,           color: C.txt,      bd: C.bdB },
    primary: { bg: C.money,        color: C.moneyInk, bd: C.money },
    danger:  { bg: C.redFill,      color: C.red,      bd: C.redBd },
    amber:   { bg: C.amberFill,    color: C.amber,    bd: C.amberBd },
    ghost:   { bg: "transparent",  color: C.muted,    bd: "transparent" },
    blue:    { bg: C.blueFill,     color: C.blue,     bd: C.blueBd },
    purple:  { bg: C.purpleFill,   color: C.purple,   bd: C.purpleBd },
    ...BTN_TINTS,
  };
  const vv = vs[v] || vs.default;
  return (
    <button onClick={onClick} disabled={disabled || busy} title={title} style={{
      background: vv.bg, color: (disabled || busy) ? C.dim : vv.color,
      border: `1px solid ${(disabled || busy) ? C.bd : vv.bd}`,
      fontFamily: C.ff, fontSize: sm ? "13px" : "14px", fontWeight: 500,
      padding: sm ? "4px 11px" : "8px 17px", cursor: (disabled || busy) ? "not-allowed" : "pointer",
      borderRadius: "10px", opacity: (disabled || busy) ? 0.55 : 1,
      whiteSpace: "nowrap", letterSpacing: "0.01em",
      ...st,
    }}>
      {busy ? "…" : children}
    </button>
  );
};

// ── Action menu (⋮ kebab → anchored dropdown) ──────────────────────────────────
// The per-container actions on a ContainerRow / ServiceRow, collapsed behind one
// button. `items` is a list of { key, label, icon, color, badge, disabled, busy,
// title, onClick }; a null entry renders a divider.
//
// The panel is portaled to document.body and position:fixed against the trigger's
// viewport rect. Inside the card it would be clipped by the table wrapper's overflow and
// trapped by stacking contexts (the sticky ACTIONS cell, a dragging card's opacity, the
// glow animation), which drew it under the next card. FLOAT_Z keeps it over the top bar
// (50) and the rail (60) but under Modal (9999), so a modal opened from it still covers it.
const MENU_W = 210;
const FLOAT_Z = 1000;
// The tile view's square is exactly as wide as TILE_BTNS icon-only buttons in its bottom
// row: 9 × 30px + 8 × 6px gaps + 2 × 12px padding + 2 × 1px border = 344px. Nine is the
// most a project card shows (a compose plugin project: manage, plugin, deploy, versions,
// backup, env, restart all, down all, remove).
const TILE_BTNS = 9, TILE_BTN = 30, TILE_GAP = 6, TILE_PAD = 12;
const TILE_SIZE = TILE_BTNS * TILE_BTN + (TILE_BTNS - 1) * TILE_GAP + 2 * TILE_PAD + 2;

// `outlined` gives the trigger a visible border at rest — used where it sits among
// outlined buttons (the ProjectCard header's overflow menu).
const ActionMenu = ({ items, label, outlined }) => {
  const [rect, setRect] = useState(null);   // non-null ⇒ open, holds the anchor rect
  const btnRef = useRef(null);
  const panelRef = useRef(null);
  const list = items.filter(it => it !== false && it !== undefined);   // false = gated out; null = divider

  useEffect(() => {
    if (!rect) return;
    const close = (e) => {
      if (e && e.type === "mousedown" &&
          (panelRef.current?.contains(e.target) || btnRef.current?.contains(e.target))) return;
      setRect(null);
    };
    const onKey = (e) => { if (e.key === "Escape") setRect(null); };
    // A resize only invalidates the anchor rect — re-measure rather than close, so the
    // panel survives things like a mobile URL bar collapsing.
    const reposition = () => { if (btnRef.current) setRect(btnRef.current.getBoundingClientRect()); };
    document.addEventListener("mousedown", close);
    document.addEventListener("keydown", onKey);
    window.addEventListener("scroll", close, true);
    window.addEventListener("resize", reposition);
    return () => {
      document.removeEventListener("mousedown", close);
      document.removeEventListener("keydown", onKey);
      window.removeEventListener("scroll", close, true);
      window.removeEventListener("resize", reposition);
    };
  }, [rect]);

  // Rough height estimate is enough to decide whether to drop down or flip up.
  const est = list.reduce((h, it) => h + (it ? 32 : 9), 12);
  const below = rect ? rect.bottom + 6 : 0;
  const top = rect ? (below + est > window.innerHeight - 8 ? Math.max(8, rect.top - est - 6) : below) : 0;
  const left = rect ? Math.max(8, Math.min(rect.right - MENU_W, window.innerWidth - MENU_W - 8)) : 0;

  return (
    <>
      <button
        ref={btnRef}
        onClick={() => setRect(r => (r ? null : btnRef.current.getBoundingClientRect()))}
        title={`Actions for ${label}`}
        aria-haspopup="menu" aria-expanded={!!rect}
        style={{
          background: rect || outlined ? C.s3 : "transparent", color: rect ? C.txt : C.muted,
          border: `1px solid ${rect || outlined ? C.bdB : "transparent"}`, borderRadius: "10px",
          width: "30px", height: outlined ? "28px" : "30px", lineHeight: 1, fontSize: "16px",
          fontFamily: C.ff, cursor: "pointer", padding: 0,
        }}>⋮</button>

      {rect && createPortal(
        <div ref={panelRef} role="menu" style={{
          position: "fixed", top, left, width: MENU_W, zIndex: FLOAT_Z,
          background: C.s1, border: `1px solid ${C.bdB}`, borderRadius: "14px",
          padding: "6px", boxShadow: "0 18px 48px rgba(0,0,0,.55)",
        }}>
          {list.map((it, i) => it === null ? (
            <div key={`d${i}`} style={{ height: "1px", background: C.bd, margin: "4px 6px" }} />
          ) : (
            <button
              key={it.key} role="menuitem" title={it.title}
              className={it.disabled || it.busy ? undefined : "fh-item"}
              disabled={it.disabled || it.busy}
              onClick={() => { setRect(null); it.onClick(); }}
              style={{
                display: "flex", alignItems: "center", gap: "9px", width: "100%",
                textAlign: "left", background: "transparent", border: "none",
                borderRadius: "10px", padding: "7px 9px",
                color: (it.disabled || it.busy) ? C.dim : (it.color || C.txt),
                fontFamily: C.ff, fontSize: "13px", fontWeight: 500,
                cursor: (it.disabled || it.busy) ? "not-allowed" : "pointer",
              }}>
              <span style={{ width: "18px", display: "inline-flex", justifyContent: "center", fontSize: "13px" }}>{it.busy ? "…" : it.icon}</span>
              <span style={{ flex: 1 }}>{it.label}</span>
              {it.badge != null && (
                <span style={{
                  color: C.blue, background: C.blueFill, border: `1px solid ${C.blueBd}`,
                  fontSize: "11px", padding: "1px 7px", borderRadius: "7px",
                }}>{it.badge}</span>
              )}
            </button>
          ))}
        </div>,
        document.body,
      )}
    </>
  );
};

const Tag =({ status }) => (
  <span style={{ display: "inline-flex", alignItems: "center", gap: "5px", fontFamily: C.ff, fontSize: "13px", color: SC[status] || C.muted }}>
    <span style={{ fontSize: "9px" }}>●</span>{SI[status]} {status}
  </span>
);

const Field = ({ label, children, style: st = {} }) => (
  <div style={st}>
    {label && <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", marginBottom: "5px" }}>{label}</div>}
    {children}
  </div>
);

const TextIn = ({ value, onChange, placeholder, type = "text", style: st = {} }) => (
  <input
    type={type} value={value} placeholder={placeholder}
    onChange={e => onChange(e.target.value)}
    style={{
      background: C.s2, border: `1px solid ${C.bdB}`, color: C.txt,
      fontFamily: C.ff, fontSize: "14px", padding: "9px 13px",
      borderRadius: "10px", outline: "none", width: "100%", boxSizing: "border-box", ...st,
    }}
  />
);

const TextArea = ({ value, onChange, placeholder, rows = 14, style: st = {} }) => (
  <textarea
    value={value} placeholder={placeholder} rows={rows} spellCheck={false}
    onChange={e => onChange(e.target.value)}
    style={{
      background: C.s2, border: `1px solid ${C.bdB}`, color: C.txt,
      fontFamily: C.mono, fontSize: "13px", lineHeight: 1.65, padding: "11px 13px",
      borderRadius: "10px", outline: "none", width: "100%", boxSizing: "border-box",
      resize: "vertical", whiteSpace: "pre", overflowWrap: "normal", overflowX: "auto", ...st,
    }}
  />
);

// The deploy-time environment field, shared by DeployForm (new project) and UploadModal
// (redeploy). Collapsible, but its header reads as a Field label rather than a footnote —
// `count` is how many variables the project already has stored (null for a new project),
// and `hint` is the caller's copy, since the two forms differ on what a blank box means.
const EnvDisclosure = ({ value, onChange, open, onToggle, count = null, loading = false, hint }) => (
  <div>
    <button onClick={onToggle} style={{
      display: "flex", alignItems: "center", justifyContent: "space-between", gap: "8px",
      width: "100%", padding: "3px 0", background: "transparent", border: "none",
      cursor: "pointer", textAlign: "left",
    }}>
      <span style={{ color: C.muted, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em" }}>
        <span style={{ color: C.dim, marginRight: "6px" }}>{open ? "▾" : "▸"}</span>
        ENVIRONMENT VARIABLES
        {!open && value.trim() && <span style={{ color: C.green, marginLeft: "6px" }}>✓</span>}
      </span>
      {loading ? (
        <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>loading…</span>
      ) : count > 0 ? (
        <span style={{
          color: C.blue, fontFamily: C.ff, fontSize: "12px", padding: "1px 7px",
          background: C.blueFill, border: `1px solid ${C.blueBd}`, borderRadius: "7px",
        }}>{count} stored</span>
      ) : (
        <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>optional</span>
      )}
    </button>
    {open && (
      <div style={{ marginTop: "8px" }}>
        <TextArea rows={8} value={value} onChange={onChange}
                  placeholder={loading ? "loading…" : "KEY=value\n# comments and blank lines are kept"} />
        <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", lineHeight: "1.6", marginTop: "5px" }}>
          One <code style={{ fontFamily: C.mono }}>KEY=value</code> per line, each on one line. {hint}
        </div>
      </div>
    )}
  </div>
);

// Bytes → short human string. "—" when the size is unknown, "…" while it is being measured
// in the background (the project list's sizes come from a cache — see VolumeInfo.size_status).
const fmtSize = (n, status) => {
  if (status === "pending") return "…";
  if (n == null) return "—";
  let size = n;
  for (const unit of ["B", "KB", "MB", "GB", "TB"]) {
    if (size < 1024 || unit === "TB") return unit === "B" ? `${size} B` : `${size.toFixed(1)} ${unit}`;
    size /= 1024;
  }
};

const Err = ({ msg }) => msg ? (
  <div style={{ color: C.red, fontFamily: C.ff, fontSize: "13px", padding: "6px 10px", background: C.redFill, border: `1px solid ${C.redBd}`, borderRadius: "10px", whiteSpace: "pre-wrap" }}>
    ✗ {msg}
  </div>
) : null;

const Ok = ({ msg }) => msg ? (
  <div style={{ color: C.green, fontFamily: C.ff, fontSize: "13px", padding: "6px 10px", background: C.greenFill, border: `1px solid ${C.greenBd}`, borderRadius: "10px" }}>
    ✓ {msg}
  </div>
) : null;

// ── Minimal Markdown renderer ───────────────────────────────────────────────────
// Just enough for plugin ABOUT.md detail panes: headings, paragraphs, bullet lists,
// fenced code, and inline **bold** / `code` / [links](url). Not a full CommonMark parser.
const mdInline = (text, kp) => {
  const out = [];
  const re = /(\*\*([^*]+)\*\*)|(`([^`]+)`)|(\[([^\]]+)\]\(([^)]+)\))/g;
  let last = 0, m, i = 0;
  while ((m = re.exec(text)) !== null) {
    if (m.index > last) out.push(text.slice(last, m.index));
    if (m[2] !== undefined) out.push(<strong key={`${kp}b${i}`} style={{ color: C.txt, fontWeight: 600 }}>{m[2]}</strong>);
    else if (m[4] !== undefined) out.push(<code key={`${kp}c${i}`} style={{ fontFamily: C.mono, fontSize: "13px", background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "7px", padding: "1px 5px", color: C.txt }}>{m[4]}</code>);
    else if (m[6] !== undefined) out.push(<a key={`${kp}a${i}`} href={m[7]} target="_blank" rel="noreferrer" style={{ color: C.blue, textDecoration: "none" }}>{m[6]}</a>);
    last = re.lastIndex; i++;
  }
  if (last < text.length) out.push(text.slice(last));
  return out;
};

const Markdown = ({ text }) => {
  if (!text) return null;
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const blocks = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.trim().startsWith("```")) {
      const buf = []; i++;
      while (i < lines.length && !lines[i].trim().startsWith("```")) { buf.push(lines[i]); i++; }
      i++; blocks.push({ type: "code", text: buf.join("\n") }); continue;
    }
    const h = line.match(/^(#{1,4})\s+(.*)$/);
    if (h) { blocks.push({ type: "h", level: h[1].length, text: h[2] }); i++; continue; }
    if (/^\s*[-*]\s+/.test(line)) {
      const items = [];
      while (i < lines.length && /^\s*[-*]\s+/.test(lines[i])) { items.push(lines[i].replace(/^\s*[-*]\s+/, "")); i++; }
      blocks.push({ type: "ul", items }); continue;
    }
    if (line.trim() === "") { i++; continue; }
    const buf = [line]; i++;
    while (i < lines.length && lines[i].trim() !== "" && !/^#{1,4}\s+/.test(lines[i]) && !/^\s*[-*]\s+/.test(lines[i]) && !lines[i].trim().startsWith("```")) { buf.push(lines[i]); i++; }
    blocks.push({ type: "p", text: buf.join(" ") });
  }
  const hSize = { 1: "22px", 2: "17px", 3: "14px", 4: "13px" };
  return (
    <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "15px", lineHeight: "1.7" }}>
      {blocks.map((b, k) => {
        if (b.type === "h") return (
          <div key={k} style={{ color: C.txt, fontWeight: b.level === 1 ? 700 : 600, fontSize: hSize[b.level] || "14px", letterSpacing: b.level >= 3 ? "0.06em" : 0, textTransform: b.level >= 3 ? "uppercase" : "none", margin: k === 0 ? "0 0 10px" : "18px 0 8px" }}>{mdInline(b.text, `h${k}`)}</div>
        );
        if (b.type === "ul") return (
          <ul key={k} style={{ margin: "0 0 12px", paddingLeft: "18px" }}>
            {b.items.map((it, j) => <li key={j} style={{ margin: "4px 0" }}>{mdInline(it, `l${k}-${j}-`)}</li>)}
          </ul>
        );
        if (b.type === "code") return (
          <pre key={k} style={{ background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px", fontFamily: C.mono, fontSize: "13px", color: C.txt, overflow: "auto", margin: "0 0 12px", lineHeight: "1.6" }}>{b.text}</pre>
        );
        return <p key={k} style={{ margin: "0 0 12px" }}>{mdInline(b.text, `p${k}`)}</p>;
      })}
    </div>
  );
};

// ── Log pane ──────────────────────────────────────────────────────────────────
// The shell both log panes share. Free-standing (below the list) each is its own rounded
// panel; `attached` it is the continuation of the ProjectCard above it, so only the top
// border is drawn and the card's own radius + `overflow: hidden` do the clipping.
const paneShell = (attached) => ({
  background: C.s1,
  border: attached ? "none" : `1px solid ${C.bd}`,
  borderTop: `1px solid ${C.bd}`,
  borderRadius: attached ? 0 : "14px",
  display: "flex", flexDirection: "column", height: "280px",
  marginTop: attached ? 0 : "10px",
  boxShadow: attached ? "none" : C.shadow,
});

const LogPane = ({ log, attached, onClose, onAbort }) => {
  const ref = useRef();
  useEffect(() => { if (ref.current) ref.current.scrollTop = ref.current.scrollHeight; }, [log?.logs]);
  if (!log) return null;
  return (
    <div style={paneShell(attached)}>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", padding: "5px 12px", borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
        <div style={{ display: "flex", alignItems: "center", gap: "12px" }}>
          <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.12em" }}>OP LOG</span>
          <span style={{ color: C.blue, fontFamily: C.ff, fontSize: "12px" }}>{log.project} → {log.operation}</span>
          <Tag status={log.status} />
        </div>
        <div style={{ display: "flex", gap: "6px" }}>
          {log.status === "running" && <Btn v="amber" sm onClick={onAbort}>abort</Btn>}
          <Btn v="ghost" sm onClick={onClose}>✕</Btn>
        </div>
      </div>
      <div ref={ref} style={{ flex: 1, overflow: "auto", padding: "10px 14px", fontFamily: C.mono, fontSize: "13px", color: C.txt, lineHeight: "1.65", whiteSpace: "pre-wrap", wordBreak: "break-all" }}>
        {log.logs || <span style={{ color: C.dim }}>waiting for output…</span>}
      </div>
    </div>
  );
};

// ── Install pane ──────────────────────────────────────────────────────────────
// Watches a plugin install over a WebSocket (/plugins/{plugin}/install/{project}). The
// build always streams live here (no status polling). For interactive plugins the input
// row drives install.sh's prompts (echo is disabled server-side, so sent lines are echoed
// locally); for non-interactive plugins it is read-only and just shows the build. The
// exit frame reports the build result; reconnecting re-attaches (interactive re-runs
// install.sh if the project isn't built yet, otherwise re-streams the running build).
const InstallPane = ({ token, wsPath, project, interactive, attached, onExit, onClose }) => {
  const [lines, setLines] = useState("");
  const [status, setStatus] = useState("connecting");
  const [input, setInput] = useState("");
  const [attempt, setAttempt] = useState(0);   // bump to reconnect
  const wsRef = useRef(null);
  const scrollRef = useRef();
  const exitedRef = useRef(false);
  const retriedBusyRef = useRef(false);
  const onExitRef = useRef(onExit);
  onExitRef.current = onExit;

  useEffect(() => { if (scrollRef.current) scrollRef.current.scrollTop = scrollRef.current.scrollHeight; }, [lines]);

  useEffect(() => {
    exitedRef.current = false;
    setStatus("connecting");
    const ws = new WebSocket(BASE.replace(/^http/, "ws") + wsPath);
    wsRef.current = ws;
    ws.onopen = () => ws.send(JSON.stringify({ type: "auth", token }));
    ws.onmessage = (ev) => {
      let msg; try { msg = JSON.parse(ev.data); } catch { return; }
      if (msg.type === "ready") setStatus("running");
      else if (msg.type === "stdout") setLines(l => l + msg.data);
      else if (msg.type === "error") setLines(l => l + `\n✗ ${msg.message}\n`);
      else if (msg.type === "exit") {
        exitedRef.current = true;
        setStatus(msg.code === 0 ? "done" : "error");
        if (msg.code !== 0) setLines(l => l + `\n✗ install exited with code ${msg.code} — reconnect to retry\n`);
        onExitRef.current(msg.code);
      }
    };
    ws.onclose = (ev) => {
      if (exitedRef.current) return;
      // 4409 = session slot busy. In dev, React StrictMode mounts twice and the first
      // socket's cleanup frees the slot just after the second is rejected — retry once.
      if (ev.code === 4409 && !retriedBusyRef.current) {
        retriedBusyRef.current = true;
        setTimeout(() => setAttempt(a => a + 1), 600);
        return;
      }
      setStatus("aborted");
      setLines(l => l + "\n⚠ session closed — reconnect to resume\n");
    };
    return () => { ws.close(); };
  }, [wsPath, token, attempt]);

  const send = () => {
    if (status !== "running" || wsRef.current?.readyState !== WebSocket.OPEN) return;
    wsRef.current.send(JSON.stringify({ type: "stdin", data: input + "\n" }));
    setLines(l => l + input + "\n");
    setInput("");
  };

  return (
    <div style={paneShell(attached)}>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", padding: "5px 12px", borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
        <div style={{ display: "flex", alignItems: "center", gap: "12px" }}>
          <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.12em" }}>INSTALL</span>
          <span style={{ color: C.blue, fontFamily: C.ff, fontSize: "12px" }}>{project} → {interactive ? "install.sh" : "build"}</span>
          <Tag status={status} />
        </div>
        <div style={{ display: "flex", gap: "6px" }}>
          {(status === "aborted" || status === "error") && (
            <Btn v="blue" sm onClick={() => { retriedBusyRef.current = false; setAttempt(a => a + 1); }}>↻ reconnect</Btn>
          )}
          <Btn v="ghost" sm onClick={onClose}>✕</Btn>
        </div>
      </div>
      <div ref={scrollRef} style={{ flex: 1, overflow: "auto", padding: "10px 14px", fontFamily: C.mono, fontSize: "13px", color: C.txt, lineHeight: "1.65", whiteSpace: "pre-wrap", wordBreak: "break-all" }}>
        {lines || <span style={{ color: C.dim }}>connecting to install session…</span>}
      </div>
      {interactive && (
        <div style={{ display: "flex", gap: "8px", padding: "8px 12px", borderTop: `1px solid ${C.bd}`, background: C.s2 }}>
          <input
            value={input} placeholder={status === "running" ? "type your answer, Enter to send" : "…"}
            disabled={status !== "running"}
            onChange={e => setInput(e.target.value)}
            onKeyDown={e => { if (e.key === "Enter") send(); }}
            style={{
              flex: 1, background: C.s1, border: `1px solid ${C.bdB}`, color: C.txt,
              fontFamily: C.mono, fontSize: "13px", padding: "6px 10px",
              borderRadius: "10px", outline: "none",
            }}
          />
          <Btn v="primary" sm onClick={send} disabled={status !== "running"}>send</Btn>
        </div>
      )}
    </div>
  );
};

// ── Modal wrapper ─────────────────────────────────────────────────────────────
// The panel resets text-align / white-space: `position: fixed` detaches a modal visually, but
// CSS inheritance still follows the DOM, and ServiceRow mounts its modals inside a centered,
// nowrap actions <td> — which centered every line of the exec terminal (xterm rows inherit it).
// `pad` lets a panel that draws its own header (BackupModal) sit flush; a modal taller than
// the viewport scrolls inside itself instead of running off the screen.
// Portaled to document.body: modals are often rendered from inside a card row (the
// sticky ACTIONS cell is a stacking context), where z-index 9999 would only beat that
// cell's siblings and the cards below would paint over the dialog.
const Modal = ({ onClose, width = 460, pad = "22px", children }) => createPortal(
  <div style={{ position: "fixed", inset: 0, background: "rgba(0,0,0,.6)", backdropFilter: "blur(2px)", display: "flex", alignItems: "center", justifyContent: "center", zIndex: 9999 }} onClick={onClose}>
    <div style={{ background: C.s1, border: `1px solid ${C.bdB}`, borderRadius: "14px", padding: pad, width, maxWidth: "95vw", maxHeight: "94vh", overflowY: "auto", boxShadow: "0 24px 64px rgba(0,0,0,.6)", textAlign: "left", whiteSpace: "normal" }} onClick={e => e.stopPropagation()}>
      {children}
    </div>
  </div>,
  document.body,
);

const ModalHeader = ({ title, color = C.blue, onClose }) => (
  <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", marginBottom: "16px" }}>
    <span style={{ color, fontFamily: C.ff, fontSize: "13px", letterSpacing: "0.1em" }}>{title}</span>
    <Btn v="ghost" sm onClick={onClose}>✕</Btn>
  </div>
);

// ── Git SSH key modal ─────────────────────────────────────────────────────────
// Fetches the server's GitHub public key (GET /git/key, creating it server-side on
// first use) so the user can add it to GitHub and clone private repos over SSH.
const GitKeyModal = ({ token, onClose }) => {
  const [loading, setLoading] = useState(true);
  const [data, setData] = useState(null);
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    mkApi(token).get("/git/key")
      .then(setData)
      .catch(e => setError(e.message))
      .finally(() => setLoading(false));
  }, [token]);

  const copy = () => {
    navigator.clipboard.writeText(data.public_key).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    });
  };

  return (
    <Modal onClose={onClose} width={560}>
      <ModalHeader title="GIT SSH KEY" color={C.blue} onClose={onClose} />
      {loading ? (
        <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", padding: "20px", textAlign: "center" }}>loading…</div>
      ) : error ? (
        <Err msg={error} />
      ) : (
        <>
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", marginBottom: "10px" }}>
            {data.created
              ? "Generated a new GitHub SSH key on the server."
              : "The server already has a GitHub SSH key."}
          </div>
          <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", letterSpacing: "0.08em", marginBottom: "6px" }}>PUBLIC KEY</div>
          <div style={{ background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px", fontFamily: C.mono, fontSize: "13px", color: C.txt, lineHeight: "1.6", whiteSpace: "pre-wrap", wordBreak: "break-all", maxHeight: "120px", overflow: "auto", marginBottom: "10px" }}>
            {data.public_key}
          </div>
          <div style={{ display: "flex", justifyContent: "flex-end", marginBottom: "14px" }}>
            <Btn v="blue" sm onClick={copy}>{copied ? "✓ copied" : "📋 copy"}</Btn>
          </div>
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", lineHeight: "1.7", whiteSpace: "pre-wrap", background: C.s2, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px" }}>
            {data.instructions}
          </div>
        </>
      )}
    </Modal>
  );
};

// ── AI client install (rail: ACCESS → AI Client) ──────────────────────────────
// The same one-liner install.sh's `client_link` step prints: client_install.sh puts fhcli
// and the freeholdy Claude Code plugin into ~/.freeholdy on a workstation (no sudo). The
// command embeds a fresh admin token, minted only when the user clicks generate, so just
// opening the window never piles up tokens. The ref is `main`, like the node invite: the
// web UI does not know the server's full commit sha.
const ClientInstallModal = ({ token, onClose }) => {
  const [minted, setMinted] = useState(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [copied, setCopied] = useState("");

  const generate = async () => {
    setBusy(true); setError("");
    try {
      const d = await mkApi(token).post("/tokens", {
        name: `client-cli ${new Date().toISOString().slice(0, 16).replace("T", " ")}`, role: "admin", projects: [],
      });
      setMinted(d); setCopied("");
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };
  const command = minted
    ? `curl -fsSL https://raw.githubusercontent.com/aafanasev-dev/freeholdy/main/client_install.sh | bash -s -- --domain ${DOMAIN} --token ${minted.token}`
    : "";
  const copy = (what, text) => {
    navigator.clipboard?.writeText(text).then(() => setCopied(what)).catch(() => {});
  };
  const text = { color: C.muted, fontFamily: C.ff, fontSize: "13px", lineHeight: "1.6" };

  return (
    <Modal onClose={onClose} width={640}>
      <ModalHeader title="AI CLIENT" color={C.blue} onClose={onClose} />
      <div style={{ display: "flex", flexDirection: "column", gap: "12px" }}>
        <div style={text}>
          Installs <span style={{ color: C.txt }}>fhcli</span> and the freeholdy Claude Code plugin on your own
          computer, into <code style={{ fontFamily: C.mono, color: C.txt }}>~/.freeholdy</code> — no sudo, only
          curl and python3 are needed. It ends by checking the connection with <code style={{ fontFamily: C.mono, color: C.txt }}>fhcli whoami</code>.
        </div>
        <Err msg={error} />
        {!minted ? (
          <div style={{ display: "flex", alignItems: "center", gap: "10px", flexWrap: "wrap" }}>
            <Btn v="primary" onClick={generate} busy={busy}>generate install command</Btn>
            <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>mints a new full-access token named “client-cli …”</span>
          </div>
        ) : (
          <>
            <div style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", fontWeight: 600 }}>Run this on your computer:</div>
            <code style={{ background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "10px", padding: "10px 12px", fontFamily: C.mono, fontSize: "12px", color: C.txt, wordBreak: "break-all", lineHeight: "1.6" }}>{command}</code>
            <div style={{ display: "flex", gap: "8px", flexWrap: "wrap", alignItems: "center" }}>
              <Btn sm v="primary" onClick={() => copy("cmd", command)}>{copied === "cmd" ? "copied ✓" : "copy command"}</Btn>
              <Btn sm onClick={() => copy("tok", minted.token)}>{copied === "tok" ? "copied ✓" : "copy token only"}</Btn>
            </div>
            <div style={{ color: C.amber, fontFamily: C.ff, fontSize: "12px" }}>
              It embeds a full-access token, shown only once — treat it like a password, and revoke it in Tokens when it is no longer needed.
            </div>
          </>
        )}
      </div>
    </Modal>
  );
};

// ── Exec terminal ─────────────────────────────────────────────────────────────
// A full interactive shell over a WebSocket: an xterm.js terminal bridged to
// `docker exec -it` on the server (/projects/{name}/exec, or .../services/{svc}/exec for
// compose). auth frame first, then raw stdin/stdout frames + resize on fit. Closing the
// modal closes the socket, which kills the exec server-side.
const ExecTerminal = ({ token, project, service, label, onClose }) => {
  const mountRef = useRef(null);
  const [status, setStatus] = useState("connecting");
  const [attempt, setAttempt] = useState(0);
  const retriedBusyRef = useRef(false);

  useEffect(() => {
    const term = new Terminal({
      fontFamily: C.mono, fontSize: 13, cursorBlink: true, convertEol: false,
      theme: { background: "#0B0F1A", foreground: "#E9EDF5", cursor: "#4EB06B" },
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(mountRef.current);
    fit.fit();

    // Terminal-style clipboard keys. Everything else (Tab, arrows, Ctrl+R, Ctrl+C…) goes
    // to the shell as usual — xterm cancels the keydowns it turns into input, so Tab
    // doesn't move focus and Ctrl+R doesn't reload the page.
    term.attachCustomKeyEventHandler((ev) => {
      if (ev.type !== "keydown" || !ev.ctrlKey || !ev.shiftKey || ev.altKey || ev.metaKey) return true;
      if (ev.code === "KeyC") {
        // Ctrl+Shift+C would open the browser's element inspector.
        ev.preventDefault();
        if (term.hasSelection()) {
          const text = term.getSelection();
          // navigator.clipboard needs a secure context; on plain http fall back to a
          // copy command, which xterm's own copy handler fills with the selection.
          if (navigator.clipboard?.writeText) navigator.clipboard.writeText(text).catch(() => document.execCommand("copy"));
          else document.execCommand("copy");
        }
        return false;
      }
      if (ev.code === "KeyV") {
        // Don't let xterm send ^V, and don't preventDefault: the browser's native paste
        // then lands on xterm's textarea, which pastes it (bracketed-paste aware) without
        // a clipboard permission prompt.
        return false;
      }
      return true;
    });

    const wsPath = service
      ? `/projects/${project}/services/${service}/exec`
      : `/projects/${project}/exec`;
    const ws = new WebSocket(BASE.replace(/^http/, "ws") + wsPath);
    const sendResize = () => {
      if (ws.readyState === WebSocket.OPEN)
        ws.send(JSON.stringify({ type: "resize", rows: term.rows, cols: term.cols }));
    };

    ws.onopen = () => ws.send(JSON.stringify({ type: "auth", token }));
    ws.onmessage = (ev) => {
      let msg; try { msg = JSON.parse(ev.data); } catch { return; }
      if (msg.type === "ready") { setStatus("running"); fit.fit(); sendResize(); term.focus(); }
      else if (msg.type === "stdout") term.write(msg.data);
      else if (msg.type === "error") { term.write(`\r\n\x1b[31m${msg.message}\x1b[0m\r\n`); setStatus("error"); }
      else if (msg.type === "exit") { setStatus(msg.code === 0 ? "done" : "error"); term.write(`\r\n\x1b[2m[exited ${msg.code}]\x1b[0m\r\n`); }
    };
    ws.onclose = (ev) => {
      if (ev.code === 4409 && !retriedBusyRef.current) {
        retriedBusyRef.current = true;
        setTimeout(() => setAttempt(a => a + 1), 400);
        return;
      }
      setStatus(s => (s === "running" || s === "connecting") ? "aborted" : s);
    };

    const dataSub = term.onData((d) => {
      if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "stdin", data: d }));
    });
    const onWinResize = () => { fit.fit(); sendResize(); };
    window.addEventListener("resize", onWinResize);

    return () => {
      window.removeEventListener("resize", onWinResize);
      dataSub.dispose();
      ws.close();
      term.dispose();
    };
  }, [token, project, service, attempt]);

  return (
    <Modal onClose={onClose} width={780}>
      <ModalHeader title="EXEC SHELL" color={C.amber} onClose={onClose} />
      <div style={{ display: "flex", alignItems: "center", gap: "10px", marginBottom: "10px" }}>
        <span style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px" }}>{label || project}</span>
        <Tag status={status} />
      </div>
      <div ref={mountRef} style={{ height: "420px", background: "#0B0F1A", borderRadius: "14px", padding: "8px 10px", overflow: "hidden" }} />
      <div style={{ marginTop: "8px", color: C.muted, fontFamily: C.ff, fontSize: "11px" }}
           title="Ctrl+W, Ctrl+T and Ctrl+N belong to the browser and never reach the shell — use Alt+Backspace to delete a word.">
        Ctrl+Shift+C copy · Ctrl+Shift+V paste · Tab complete · ↑↓ history · Ctrl+R search
      </div>
    </Modal>
  );
};

// ── Install plugin modal ──────────────────────────────────────────────────────
// The install wizard (plugins/INSTALL_SH.md): a plugin whose `wizard` is true declares its
// questions; after POST /plugins/{p}/add stages the project, the modal fetches
// `{ws_path}/questions`, renders them with the CmdField inputs CommandsModal uses (plus
// `show_if` and `section`), and POSTs `{ws_path}/answers`. The server checks the answers
// (the declaration, then install.sh validate on the host) and answers a 422 per field, which
// lands under that field. Accepted answers wait server-side for the install socket, so the
// card's InstallPane then just streams install.sh and the build, read-only. Cancelling the
// wizard deletes the staged project: nothing has started yet, and the name is free again.
const wizardVisible = (f, fields, values, depth = 0) => {
  if (!f.show_if || depth > fields.length) return true;
  return Object.entries(f.show_if).every(([dep, vals]) => {
    const d = fields.find(x => x.name === dep);
    if (!d || !wizardVisible(d, fields, values, depth + 1)) return false;
    const v = values[dep];
    return vals.includes(d.type === "bool" ? String(!!v) : String(v ?? ""));
  });
};

const InstallWizard = ({ token, added, questions, onDone, onCancel }) => {
  const fields = questions.fields || [];
  const [values, setValues] = useState(() => cmdDefaults({ params: fields }));
  const [errs, setErrs] = useState({});
  const [general, setGeneral] = useState("");
  const [busy, setBusy] = useState(false);
  const [cancelling, setCancelling] = useState(false);
  const visible = fields.filter(f => wizardVisible(f, fields, values));

  const set = (name, v) => {
    setValues(x => ({ ...x, [name]: v }));
    setErrs(e => { const { [name]: _, ...rest } = e; return rest; });
  };

  const submit = async () => {
    const local = {};
    for (const f of visible) {
      const m = cmdFormError({ params: [f] }, values);
      if (m) local[f.name] = m;
    }
    setErrs(local); setGeneral("");
    if (Object.keys(local).length) return;
    setBusy(true);
    try {
      const answers = Object.fromEntries(visible.map(f => [f.name, values[f.name]]));
      const res = await mkApi(token).post(`${added.ws_path}/answers`, { answers });
      onDone({ ...added, ws_path: res.ws_path, job: { ...added.job, status: "running" } });
    } catch (e) {
      if (e.status === 422 && Array.isArray(e.detail)) {
        const byField = {}; const rest = [];
        for (const d of e.detail) {
          const f = d.loc?.[2];
          if (f && visible.some(x => x.name === f)) byField[f] = d.msg;
          else rest.push(d.msg);
        }
        setErrs(byField); setGeneral(rest.join("\n"));
      } else setGeneral(e.message);
    } finally { setBusy(false); }
  };

  const cancel = async () => {
    setCancelling(true);
    await onCancel();
  };

  let lastSection = null;
  return (
    <>
      <ModalHeader title={`INSTALL ${(questions.title || added.project.name).toUpperCase()}`} color={C.txt} onClose={cancel} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "12px" }}>
        project {added.project.name}{added.project.node ? ` · on ${added.project.node}` : ""}
      </div>
      {questions.intro && <div style={{ marginBottom: "14px" }}><Markdown text={questions.intro} /></div>}
      <div style={{ display: "flex", flexDirection: "column", gap: "12px" }}>
        {visible.map(f => {
          const heading = f.section && f.section !== lastSection ? f.section : null;
          lastSection = f.section || lastSection;
          return (
            <div key={f.name}>
              {heading && (
                <div style={{ color: C.blue, fontFamily: C.ff, fontSize: "11px", fontWeight: 700, letterSpacing: ".08em",
                  textTransform: "uppercase", margin: "6px 0 8px", borderBottom: `1px solid ${C.bd}`, paddingBottom: "4px" }}>{heading}</div>
              )}
              <CmdField param={f} value={values[f.name]} onChange={v => set(f.name, v)} />
              {errs[f.name] && <div style={{ color: C.red, fontFamily: C.ff, fontSize: "12px", marginTop: "4px" }}>✗ {errs[f.name]}</div>}
            </div>
          );
        })}
      </div>
      {general && <div style={{ marginTop: "12px" }}><Err msg={general} /></div>}
      <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "16px" }}>
        <Btn v="ghost" onClick={cancel} busy={cancelling} disabled={busy}>cancel</Btn>
        <Btn v="primary" onClick={submit} busy={busy} disabled={cancelling}>install</Btn>
      </div>
    </>
  );
};

const InstallPluginModal = ({ token, plugin, onClose, onInstalled }) => {
  const [name, setName] = useState(plugin.name);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const allNodes = useNodes(token);
  const nodes = plugin.type === "system" ? [] : allNodes;   // freeholdy's own parts stay here
  const [node, setNode] = useState("");
  const [wizard, setWizard] = useState(null);   // { added, questions } once a wizard plugin is staged

  const submit = async () => {
    if (!name.trim()) return setError("Project name is required");
    setError(""); setBusy(true);
    const api = mkApi(token);
    let data = null;
    try {
      data = await api.post(`/plugins/${plugin.name}/add`, { project_name: name.trim(), ...(node ? { node } : {}) });
      if (data.wizard) {
        const questions = await api.get(`${data.ws_path}/questions`);
        setWizard({ added: data, questions });
        return;
      }
      onInstalled(data);
      onClose();
    } catch (e) {
      // The questions could not be read (a missing prerequisite on the host, say): drop the
      // staged project again so the name stays free, and show why.
      if (data?.wizard) await api.del(`/projects/${data.project.name}?delete_volumes=false`).catch(() => {});
      setError(e.message);
    }
    finally { setBusy(false); }
  };

  const cancelWizard = async () => {
    await mkApi(token).del(`/projects/${wizard.added.project.name}?delete_volumes=false`).catch(() => {});
    onClose();
  };

  if (wizard) {
    // A stray click on the backdrop must not throw the answers away: only cancel / ✕ close it.
    return (
      <Modal onClose={() => {}} width={560}>
        <InstallWizard token={token} added={wizard.added} questions={wizard.questions}
          onCancel={cancelWizard}
          onDone={(data) => { onInstalled(data); onClose(); }} />
      </Modal>
    );
  }

  return (
    <Modal onClose={onClose}>
      <ModalHeader title="INSTALL PLUGIN" color={C.txt} onClose={onClose} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "14px" }}>
        {plugin.name} · {plugin.deploy_mode === "compose" ? "compose" : `port ${plugin.container_port}`}
      </div>
      <Field label="PROJECT NAME" style={{ marginBottom: "12px" }}>
        <TextIn value={name} onChange={setName} placeholder="myapp" />
      </Field>
      <TargetPicker nodes={nodes} value={node} onChange={setNode}
        note="Web traffic reaches it through this server. Ports the plugin publishes itself (mail, UDP media, VPN…) open on the node's own address — forward them on its router if it is behind NAT." />
      {error && <Err msg={error} />}
      <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "12px" }}>
        <Btn v="ghost" onClick={onClose} disabled={busy}>cancel</Btn>
        <Btn v="primary" onClick={submit} busy={busy}>{plugin.wizard ? "next" : "install"}</Btn>
      </div>
    </Modal>
  );
};

// ── Confirm modal ─────────────────────────────────────────────────────────────
// `extra` renders between the message and the buttons — the delete flow uses it for the
// "delete volumes too" checkbox, since volume data is the one thing a delete cannot undo.
// `confirmLabel` names the destructive action when it is not a delete (a backup restore).
const ConfirmModal = ({ message, onConfirm, onCancel, loading, extra, confirmLabel = "confirm delete" }) => (
  <Modal onClose={onCancel}>
    <div style={{ color: C.red, fontFamily: C.ff, fontSize: "13px", marginBottom: "18px", lineHeight: "1.6" }}>⚠ {message}</div>
    {extra}
    <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px" }}>
      <Btn v="ghost" onClick={onCancel} disabled={loading}>cancel</Btn>
      <Btn v="danger" onClick={onConfirm} busy={loading}>{confirmLabel}</Btn>
    </div>
  </Modal>
);

// ── Upload modal (unified: file or folder → autodetect + provision) ─────────────
// Strip the leading folder segment from a webkitRelativePath ("pkg/src/a.js" → "src/a.js")
// so files land at the project root, matching the CLI's relpath-from-LOCAL_DIR semantics.
const stripRoot = (p) => p.split("/").slice(1).join("/") || p;

// Zip `entries` ([{ file, rel }]), stream the archive to the server in 1 MiB chunks
// (reporting progress via `onProgress({ sent, total })`), then ask it to reassemble +
// unzip + provision. Returns the `/upload/complete` response. The project is created
// server-side if it doesn't exist yet (deploy auto-creates). Shared by UploadModal (per-card
// redeploy) and DeployForm (new project). Mirrors `fhcli deploy` with a local path.
// `env` (optional dotenv text) is stored server-side before provisioning, so the first
// container this deploy starts already has those variables — see DeployForm.
const chunkedDeploy = async (api, project, entries, onProgress, env = null, node = "") => {
  const fileMap = {};
  for (const { file, rel } of entries) fileMap[rel] = new Uint8Array(await file.arrayBuffer());
  const zipped = await new Promise((resolve, reject) =>
    fflateZip(fileMap, (err, data) => (err ? reject(err) : resolve(data))));

  const total = zipped.length;
  const uploadId = crypto.randomUUID().replace(/-/g, "");
  onProgress && onProgress({ sent: 0, total });
  for (let offset = 0; offset < total; offset += CHUNK_SIZE) {
    const end = Math.min(offset + CHUNK_SIZE, total);
    await api.raw(`/projects/${project}/upload/chunk?upload_id=${uploadId}&offset=${offset}`,
                  zipped.subarray(offset, end));
    onProgress && onProgress({ sent: end, total });
  }
  const body = { upload_id: uploadId, total_size: total };
  if (env) body.env = env;
  if (node) body.node = node;
  return api.post(`/projects/${project}/upload/complete`, body);
};

// Stream one File to `upload/chunk` in 1 MiB `file.slice()` pieces — never reading the
// whole thing into memory, which matters for a multi-GB image archive (chunkedDeploy zips
// in memory, fine for source trees). Returns { uploadId, total }.
const chunkedSend = async (api, project, file, onProgress) => {
  const total = file.size;
  const uploadId = crypto.randomUUID().replace(/-/g, "");
  onProgress && onProgress({ sent: 0, total });
  for (let offset = 0; offset < total; offset += CHUNK_SIZE) {
    const end = Math.min(offset + CHUNK_SIZE, total);
    await api.raw(`/projects/${project}/upload/chunk?upload_id=${uploadId}&offset=${offset}`,
                  file.slice(offset, end));
    onProgress && onProgress({ sent: end, total });
  }
  return { uploadId, total };
};

const ProgressBar = ({ progress, label = "sending" }) => progress ? (
  <div>
    <div style={{ height: "8px", background: C.s3, borderRadius: "999px", overflow: "hidden" }}>
      <div style={{ height: "100%", width: `${progress.total ? Math.round(progress.sent / progress.total * 100) : 0}%`, background: C.green, transition: "width 0.15s ease" }} />
    </div>
    <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "5px" }}>
      {label} {(progress.sent / 1048576).toFixed(1)} / {(progress.total / 1048576).toFixed(1)} MB
    </div>
  </div>
) : null;

// The "image archive" source of DeployForm / UploadModal: a `docker save` archive (.tar /
// .tar.gz) is deployed as a dockerfile-mode project with nothing built — the server loads
// it as a new blue/green version. Two steps, because an image has no Dockerfile to read the
// port from: (1) upload + `POST …/upload/inspect-image` lists what the image EXPOSEs, then
// (2) the user picks the port nginx proxies to (or none: a background worker) and confirms
// the WebSocket guess, and `upload/complete` with `kind: "image"` provisions + launches.
// A staged archive that is never deployed is discarded (button, or on unmount).
const ImageDeploy = ({ token, project, env, node = "", onDeployed, onCancel, disabled }) => {
  const [file, setFile] = useState(null);
  const [progress, setProgress] = useState(null);
  const [staged, setStaged] = useState(null);     // { project, uploadId, total, info }
  const [choice, setChoice] = useState("");       // a port as a string | "custom" | "headless"
  const [custom, setCustom] = useState("");
  const [ws, setWs] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const stagedRef = useRef(null);

  const discard = (st = stagedRef.current) => {
    stagedRef.current = null;
    if (st) mkApi(token).del(`/projects/${st.project}/upload/${st.uploadId}`).catch(() => {});
  };
  useEffect(() => () => discard(), []);   // leaving the form drops an undeployed archive

  const pick = (f) => { setError(""); discard(); setStaged(null); setProgress(null); setFile(f || null); };

  const upload = async () => {
    if (!project) return setError("Project name is required");
    if (!file) return setError("Select an image archive first");
    setError(""); setBusy(true);
    try {
      const api = mkApi(token);
      const { uploadId, total } = await chunkedSend(api, project, file, setProgress);
      const st = { project, uploadId, total, info: null };
      stagedRef.current = st;
      const info = await api.post(`/projects/${project}/upload/inspect-image`, { upload_id: uploadId, total_size: total, ...(node ? { node } : {}) });
      st.info = info;
      setStaged({ ...st });
      setChoice(info.ports.length ? String(info.ports[0]) : "headless");
      setWs(!!info.websocket);
    } catch (e) { setError(e.message); discard(); }
    finally { setBusy(false); setProgress(null); }
  };

  const deploy = async () => {
    const st = stagedRef.current;
    if (!st) return;
    const headless = choice === "headless";
    const port = headless ? null : parseInt(choice === "custom" ? custom : choice, 10);
    if (!headless && !(port >= 1 && port <= 65535)) return setError("Enter a container port between 1 and 65535");
    setError(""); setBusy(true);
    try {
      const body = { upload_id: st.uploadId, total_size: st.total, kind: "image", container_port: port, headless };
      if (!headless) body.websocket = ws;
      if (env) body.env = env;
      if (node) body.node = node;
      const data = await mkApi(token).post(`/projects/${st.project}/upload/complete`, body);
      stagedRef.current = null;   // consumed by the server
      saveProjectDeploy(st.project, { srcKind: "image", gitUrl: "", branch: "", label: `image ${file.name}` });
      onDeployed(data);
    } catch (e) {
      setError(e.message);
      // A rejected complete has already removed the staged file server-side (the body is
      // validated client-side above, so no 422 reaches here) — start over from the pick.
      stagedRef.current = null; setStaged(null);
    } finally { setBusy(false); }
  };

  const info = staged?.info;
  const radio = (value, label, sub) => (
    <label key={value} style={{ display: "flex", alignItems: "center", gap: "8px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px", color: C.txt }}>
      <input type="radio" name="img-port" checked={choice === value} onChange={() => setChoice(value)} />
      {label}{sub && <span style={{ color: C.dim, fontSize: "12px" }}>{sub}</span>}
    </label>
  );
  const dropStyle = { display: "block", border: `2px dashed ${C.bdB}`, borderRadius: "14px", padding: "14px", textAlign: "center", background: C.s1, cursor: "pointer" };

  return (
    <div style={{ display: "grid", gap: "12px" }}>
      {!info && (
        <>
          <label htmlFor="img-file" style={dropStyle}>
            <input id="img-file" type="file" accept=".tar,.tgz,.gz,.tar.gz,application/x-tar,application/gzip"
                   onChange={e => pick(e.target.files[0])} style={{ display: "none" }} />
            <div style={{ color: file ? C.green : C.muted, fontFamily: C.ff, fontSize: "13px" }}>
              {file ? `✓ ${file.name} · ${(file.size / 1048576).toFixed(1)} MB` : "select an image archive (.tar / .tar.gz)"}
            </div>
          </label>
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: "1.6" }}>
            Make one with <span style={{ color: C.txt }}>docker save myapp:latest -o myapp.tar</span>. Nothing is built: the
            image is loaded as a new version. Build it for this server&apos;s CPU (e.g. <span style={{ color: C.txt }}>--platform linux/amd64</span>).
          </div>
          <ProgressBar progress={progress} />
        </>
      )}

      {info && (
        <div style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "12px", display: "grid", gap: "10px" }}>
          <div style={{ fontFamily: C.ff, fontSize: "12px", color: C.muted }}>
            <span style={{ color: C.txt }}>{info.repo_tags.join(", ") || "untagged image"}</span>
            {" · "}{info.os || "?"}/{info.architecture || "?"}
            {info.udp_ports.length > 0 && <> · udp {info.udp_ports.join(", ")} (not proxied)</>}
          </div>
          <Field label="WHICH PORT SHOULD NGINX PROXY TO?">
            <div style={{ display: "grid", gap: "6px" }}>
              {info.ports.map(p => radio(String(p), `${p}/tcp`, " exposed by the image"))}
              <div style={{ display: "flex", alignItems: "center", gap: "8px" }}>
                {radio("custom", "other port")}
                {choice === "custom" && <TextIn value={custom} onChange={setCustom} placeholder="8000" type="number" style={{ width: "110px" }} />}
              </div>
              {radio("headless", "none", " — a background worker with no URL")}
            </div>
          </Field>
          {choice !== "headless" && (
            <label style={{ display: "flex", alignItems: "center", gap: "8px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px", color: C.txt }}>
              <input type="checkbox" checked={ws} onChange={e => setWs(e.target.checked)} />
              WebSocket support
              <span style={{ color: C.dim, fontSize: "12px" }}>{info.websocket ? "(detected in the image)" : "(not detected)"}</span>
            </label>
          )}
          {choice !== "headless" && (
            <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>
              → served at <span style={{ color: C.blue }}>https://{staged.project}.{DOMAIN}</span> (unless the project has a custom domain)
            </div>
          )}
        </div>
      )}

      <Err msg={error} />
      <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px" }}>
        {info
          ? <Btn v="ghost" onClick={() => { discard(); setStaged(null); }} disabled={busy}>discard</Btn>
          : onCancel && <Btn v="ghost" onClick={onCancel} disabled={busy}>cancel</Btn>}
        {info
          ? <Btn v="primary" onClick={deploy} busy={busy} disabled={disabled}>deploy</Btn>
          : <Btn v="primary" onClick={upload} busy={busy} disabled={disabled || !file}>upload &amp; inspect</Btn>}
      </div>
    </div>
  );
};

const UploadModal = ({ token, project, onClose, onUploaded, onDeploy }) => {
  const prev = useMemo(() => getProjectDeploy(project), [project]);
  const [mode, setMode] = useState(prev?.srcKind === "git" || prev?.srcKind === "image" ? prev.srcKind : "files");   // "files" | "git" | "image"
  const [entries, setEntries] = useState([]);   // [{ file, rel }]
  const [srcKind, setSrcKind] = useState("files");   // "files" | "folder" — which picker fired
  const [rootName, setRootName] = useState("");      // top folder name of a folder pick
  const [gitUrl, setGitUrl] = useState(prev?.srcKind === "git" ? (prev.gitUrl || "") : "");
  const [branch, setBranch] = useState(prev?.srcKind === "git" ? (prev.branch || "") : "");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState(null);
  const [error, setError] = useState("");
  const [progress, setProgress] = useState(null);   // { sent, total } in bytes
  const [env, setEnv] = useState("");               // dotenv text, replaces the stored file
  const [showEnv, setShowEnv] = useState(false);
  const [envKeys, setEnvKeys] = useState([]);
  const [envLoading, setEnvLoading] = useState(true);
  const envTouched = useRef(false);
  const dirRef = useRef();

  // Prefill with what the project already has stored, so this is an *update* surface and
  // not just an "add": the deploy replaces the project-level file with whatever is in the
  // box. Auto-expand when there is something to see. The touched/cancelled guards keep a
  // slow response from clobbering text the user typed meanwhile; a failure just leaves the
  // box blank, which the server reads as "leave the stored env alone".
  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const d = await mkApi(token).get(`/projects/${project}/env`);
        if (cancelled || envTouched.current) return;
        setEnv(d.content || "");
        setEnvKeys(d.keys || []);
        if ((d.keys || []).length) setShowEnv(true);
      } catch { /* no env to prefill — deploying without one still works */ }
      finally { if (!cancelled) setEnvLoading(false); }
    })();
    return () => { cancelled = true; };
  }, [token, project]);

  const editEnv = (v) => { envTouched.current = true; setEnv(v); };

  // React drops the non-standard directory attributes, so set them on mount / mode switch.
  useEffect(() => {
    if (dirRef.current) {
      dirRef.current.setAttribute("webkitdirectory", "");
      dirRef.current.setAttribute("directory", "");
    }
  }, [mode]);

  const pickFiles = (fileList) => {
    setError(""); setResult(null); setSrcKind("files"); setRootName("");
    setEntries([...fileList].map(f => ({ file: f, rel: f.name })));
  };
  const pickFolder = (fileList) => {
    setError(""); setResult(null); setSrcKind("folder");
    setRootName((fileList[0]?.webkitRelativePath || "").split("/")[0] || "");
    setEntries([...fileList].map(f => ({ file: f, rel: stripRoot(f.webkitRelativePath || f.name) })));
  };

  const submit = async () => {
    setError(""); setResult(null); setBusy(true); setProgress(null);
    try {
      if (mode === "git") {
        if (!gitUrl.trim()) { setBusy(false); return setError("Git URL is required"); }
        // Same idempotent get-or-create-then-redeploy path as DeployForm's git tab.
        const data = await mkApi(token).post("/git/add", { name: project, git_url: gitUrl.trim(), branch: branch.trim() || null, env: env.trim() || null });
        saveProjectDeploy(project, { srcKind: "git", gitUrl: gitUrl.trim(), branch: branch.trim(), label: gitUrl.trim() });
        onDeploy && onDeploy(data);   // git always provisions → stream the build in InstallPane
        onClose();
        return;
      }
      // Files: zip the selection, stream it to the server in 1 MiB chunks (progress bar),
      // then reassemble + unzip + provision. Mirrors `fhcli deploy` (local path).
      if (!entries.length) { setBusy(false); return setError("Select a file or folder first"); }
      const data = await chunkedDeploy(mkApi(token), project, entries, setProgress, env.trim() || null);
      saveProjectDeploy(project, { srcKind, gitUrl: "", branch: "", label: describeSelection(srcKind, entries, rootName) });
      // When a manifest is provisioned the server auto-launches build + run and returns a
      // ws_path; hand off to the InstallPane to stream the deploy live (same as git/plugin
      // installs). A plain file sync (no manifest) just shows its result here.
      if (data.provisioned && data.ws_path && onDeploy) {
        onDeploy(data);
        onClose();
        return;
      }
      setResult(data);
      onUploaded && onUploaded();
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };

  const dropStyle = { flex: 1, display: "block", border: `2px dashed ${C.bdB}`, borderRadius: "14px", padding: "16px", textAlign: "center", background: C.s1, cursor: "pointer" };
  const tab = (m, label) => (
    <button onClick={() => { setMode(m); setError(""); setResult(null); }} style={{
      flex: 1, padding: "8px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px", fontWeight: 600,
      background: mode === m ? C.money : C.s3, color: mode === m ? C.moneyInk : C.muted,
      border: `1px solid ${mode === m ? C.money : C.bd}`, borderRadius: "10px",
    }}>{label}</button>
  );

  return (
    <Modal onClose={onClose} width={540}>
      <ModalHeader title="DEPLOY" color={C.txt} onClose={onClose} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "14px", lineHeight: "1.6" }}>
        {project} · a <span style={{ color: C.txt }}>Dockerfile</span> or <span style={{ color: C.txt }}>docker-compose.yml</span> in the
        deployed root sets the deploy mode and provisions automatically (compose wins) — or deploy a prebuilt image archive.
      </div>

      <div style={{ display: "flex", gap: "8px", marginBottom: "12px" }}>
        {tab("files", "files / folder")}
        {tab("git", "git URL")}
        {tab("image", "image archive")}
      </div>

      {mode === "image" ? (
        <div style={{ marginBottom: "12px" }}>
          {prev?.srcKind === "image" && (
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "10px" }}>
              last deploy: <span style={{ color: C.txt }}>{prev.label}</span> — reselect to redeploy
            </div>
          )}
        </div>
      ) : mode === "files" ? (
        <>
          {prev && prev.srcKind !== "git" && prev.srcKind !== "image" && !entries.length && (
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "10px" }}>
              last deploy: <span style={{ color: C.txt }}>{prev.label}</span> — reselect to redeploy
            </div>
          )}
          <div style={{ display: "flex", gap: "8px", marginBottom: "12px" }}>
            <label htmlFor="file-up" style={dropStyle}>
              <input id="file-up" type="file" multiple onChange={e => pickFiles(e.target.files)} style={{ display: "none" }} />
              <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px" }}>select file(s)</div>
            </label>
            <label htmlFor="folder-up" style={dropStyle}>
              <input id="folder-up" ref={dirRef} type="file" multiple onChange={e => pickFolder(e.target.files)} style={{ display: "none" }} />
              <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px" }}>select a folder</div>
            </label>
          </div>

          {entries.length > 0 && !progress && (
            <div style={{ color: C.green, fontFamily: C.ff, fontSize: "13px", marginBottom: "12px" }}>
              ✓ {entries.length} file(s) selected
            </div>
          )}

          {progress && (
            <div style={{ marginBottom: "12px" }}>
              <div style={{ height: "8px", background: C.s3, borderRadius: "999px", overflow: "hidden" }}>
                <div style={{ height: "100%", width: `${progress.total ? Math.round(progress.sent / progress.total * 100) : 0}%`,
                              background: C.green, transition: "width 0.15s ease" }} />
              </div>
              <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "5px" }}>
                sending {(progress.sent / 1048576).toFixed(1)} / {(progress.total / 1048576).toFixed(1)} MB
              </div>
            </div>
          )}
        </>
      ) : (
        <div style={{ marginBottom: "12px" }}>
          <Field label="GIT URL">
            <TextIn value={gitUrl} onChange={setGitUrl} placeholder="https://github.com/owner/repo.git" />
          </Field>
          <div style={{ height: "10px" }} />
          <Field label="BRANCH (optional)">
            <TextIn value={branch} onChange={setBranch} placeholder="default branch" />
          </Field>
        </div>
      )}

      <div style={{ marginBottom: "12px" }}>
        <EnvDisclosure
          value={env} onChange={editEnv} open={showEnv} onToggle={() => setShowEnv(v => !v)}
          count={envKeys.length} loading={envLoading}
          hint={<>
            Edits <span style={{ color: C.txt }}>replace</span> the stored file and take
            effect with this deploy — no restart needed. Emptying the box does
            <span style={{ color: C.txt }}> not</span> delete them; use the card&apos;s{" "}
            <span style={{ color: C.txt }}>env</span> button → clear for that.
          </>}
        />
      </div>

      {mode === "image" && (
        <ImageDeploy token={token} project={project} env={env.trim() || null} onCancel={onClose}
                     onDeployed={(data) => { onDeploy && onDeploy(data); onClose(); }} />
      )}

      {result && (
        <>
          <Ok msg={result.message} />
          {result.provisioned && (
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "8px" }}>
              detected deploy mode: <span style={{ color: C.green }}>{result.deploy_mode}</span>
            </div>
          )}
        </>
      )}
      {error && <Err msg={error} />}

      {mode !== "image" && (
        <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "12px" }}>
          <Btn v="ghost" onClick={onClose}>close</Btn>
          <Btn v="primary" onClick={submit} busy={busy} disabled={mode === "files" && !entries.length}>deploy</Btn>
        </div>
      )}
    </Modal>
  );
};

// ── Status modal ──────────────────────────────────────────────────────────────
const StatusModal = ({ data, project, onClose }) => (
  <Modal onClose={onClose} width={540}>
    <ModalHeader title={`STATUS — ${project}`} color={C.muted} onClose={onClose} />
    <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr 1fr", gap: "10px", marginBottom: "14px" }}>
      {[["operation", data.operation || "—"], ["status", data.status], ["exit code", data.exit_code ?? "—"]].map(([k, v]) => (
        <div key={k} style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "8px 12px" }}>
          <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", marginBottom: "4px" }}>{k.toUpperCase()}</div>
          <div style={{ color: k === "status" ? (SC[v] || C.txt) : C.txt, fontFamily: C.ff, fontSize: "14px" }}>{String(v)}</div>
        </div>
      ))}
    </div>
    <Field label="LOGS">
      <div style={{ background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px", fontFamily: C.mono, fontSize: "13px", color: C.txt, lineHeight: "1.65", whiteSpace: "pre-wrap", wordBreak: "break-all", maxHeight: "220px", overflow: "auto" }}>
        {data.logs || <span style={{ color: C.dim }}>(no logs)</span>}
      </div>
    </Field>
    <div style={{ display: "flex", justifyContent: "flex-end", marginTop: "12px" }}>
      <Btn v="ghost" onClick={onClose}>close</Btn>
    </div>
  </Modal>
);

// ── Logs modal ────────────────────────────────────────────────────────────────
// Tails the *container's* own stdout/stderr (GET /projects/{name}/logs), unlike StatusModal
// which shows the last build/run job's log. The user picks how many trailing lines to pull;
// a compose project with no service tails the whole stack. Snapshot, not a live follow —
// hence the refresh button rather than a socket.
const LogsModal = ({ token, project, service = null, onClose }) => {
  const [tail, setTail] = useState("200");
  const [content, setContent] = useState("");
  const [lines, setLines] = useState(0);
  const [loading, setLoading] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [error, setError] = useState("");
  const paneRef = useRef();
  const title = service ? `${project} → ${service}` : project;
  const path = service
    ? `/projects/${project}/services/${service}/logs`
    : `/projects/${project}/logs`;

  const fetchLogs = async () => {
    const n = parseInt(tail, 10);
    if (!n || n < 1) return setError("Enter how many lines to fetch (1 or more)");
    setError(""); setLoading(true);
    try {
      const d = await mkApi(token).get(`${path}?tail=${n}`);
      setContent(d.content || ""); setLines(d.lines || 0);
    } catch (e) { setError(e.message); setContent(""); setLines(0); }
    finally { setLoading(false); setLoaded(true); }
  };
  useEffect(() => { fetchLogs(); }, []);   // eslint-disable-line react-hooks/exhaustive-deps
  // Newest lines are the point — pin the pane to the bottom after every fetch.
  useEffect(() => { if (paneRef.current) paneRef.current.scrollTop = paneRef.current.scrollHeight; }, [content]);

  return (
    <Modal onClose={onClose} width={760}>
      <ModalHeader title={`LOGS — ${title}`} color={C.muted} onClose={onClose} />
      <div style={{ display: "flex", alignItems: "flex-end", gap: "8px", marginBottom: "12px" }}>
        <Field label="LAST N LINES" style={{ width: "140px" }}>
          <TextIn type="number" value={tail} onChange={setTail} placeholder="200" />
        </Field>
        <Btn v="primary" onClick={fetchLogs} busy={loading}>fetch</Btn>
        <div style={{ flex: 1 }} />
        <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", paddingBottom: "9px" }}>
          {service ? "this service's container" : "the container's own output"}
        </span>
      </div>

      <div ref={paneRef} style={{
        background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px",
        fontFamily: C.mono, fontSize: "13px", color: C.txt, lineHeight: "1.65",
        whiteSpace: "pre-wrap", wordBreak: "break-all", maxHeight: "50vh", minHeight: "180px",
        overflow: "auto",
      }}>
        {content || <span style={{ color: C.dim }}>{loaded && !error ? "(nothing logged yet)" : "loading…"}</span>}
      </div>

      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", gap: "8px", marginTop: "12px" }}>
        <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>
          {content ? `${lines} line(s)` : ""}
        </span>
        <Btn v="ghost" onClick={onClose}>close</Btn>
      </div>
      {error && <div style={{ marginTop: "12px" }}><Err msg={error} /></div>}
    </Modal>
  );
};

// ── Volume transfer (tar in / tar out) ────────────────────────────────────────
//
// A project's docker volumes hold the data nothing else in freeholdy can rebuild, so they
// move as tar archives — chunked in both directions like a deploy, so a big volume never
// depends on one huge request and both directions get a progress bar.

const volumePath = (project, volume, ...rest) =>
  [`/projects/${project}/volumes/${volume}`, ...rest].join("/");

// prepare → pull the staged tar in CHUNK_SIZE pieces → tell the server to drop its copy.
const fetchVolumeArchive = async (api, project, volume, onProgress) => {
  const prep = await api.post(volumePath(project, volume, "download"));
  const total = prep.size;
  const parts = [];
  try {
    let offset = 0;
    onProgress && onProgress({ done: 0, total });
    while (offset < total) {
      const piece = await api.bytes(
        `${volumePath(project, volume, "download", prep.download_id)}?offset=${offset}&length=${CHUNK_SIZE}`);
      if (!piece.length) break;
      parts.push(piece);
      offset += piece.length;
      onProgress && onProgress({ done: offset, total });
    }
  } finally {
    // Drop the server-side staging copy even if the transfer failed.
    await api.del(volumePath(project, volume, "download", prep.download_id)).catch(() => {});
  }
  return { blob: new Blob(parts, { type: "application/x-tar" }), filename: prep.filename };
};

const chunkedVolumeUpload = async (api, project, volume, file, onProgress) => {
  const bytes = new Uint8Array(await file.arrayBuffer());
  const total = bytes.length;
  const uploadId = crypto.randomUUID().replace(/-/g, "");
  onProgress && onProgress({ done: 0, total });
  for (let offset = 0; offset < total; offset += CHUNK_SIZE) {
    const end = Math.min(offset + CHUNK_SIZE, total);
    await api.raw(`${volumePath(project, volume, "upload", "chunk")}?upload_id=${uploadId}&offset=${offset}`,
                  bytes.subarray(offset, end));
    onProgress && onProgress({ done: end, total });
  }
  return api.post(volumePath(project, volume, "upload", "complete"),
                  { upload_id: uploadId, total_size: total });
};

const Bar = ({ done, total }) => (
  <div style={{ background: C.s3, borderRadius: "999px", height: "6px", overflow: "hidden", marginTop: "10px" }}>
    <div style={{ background: C.money, height: "100%", width: `${total ? Math.round((done / total) * 100) : 0}%`, transition: "width .15s" }} />
  </div>
);

const VolumeDownloadModal = ({ token, project, volume, onClose }) => {
  const [progress, setProgress] = useState(null);
  const [error, setError] = useState("");
  const [done, setDone] = useState("");
  const [busy, setBusy] = useState(false);

  const run = async () => {
    setBusy(true); setError(""); setDone("");
    try {
      const { blob, filename } = await fetchVolumeArchive(mkApi(token), project, volume.name, setProgress);
      // A normal page, so a script-driven save works: object URL + a synthetic click.
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url; a.download = filename;
      document.body.appendChild(a); a.click(); a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 60000);
      setDone(`${filename} · ${fmtSize(blob.size)}`);
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };

  return (
    <Modal onClose={onClose} width={520}>
      <ModalHeader title={`DOWNLOAD VOLUME — ${volume.label}`} color={C.purple} onClose={onClose} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", lineHeight: "1.7" }}>
        The server archives <code style={{ fontFamily: C.mono, color: C.txt }}>{volume.name}</code> as a
        tar, then it is fetched in pieces. Containers keep running, so an actively-written
        database is best archived after a <span style={{ color: C.txt }}>stop</span>.
      </div>
      {progress && <Bar done={progress.done} total={progress.total} />}
      {progress && (
        <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", marginTop: "6px" }}>
          {fmtSize(progress.done)} / {fmtSize(progress.total)}
        </div>
      )}
      <div style={{ marginTop: "12px", display: "flex", flexDirection: "column", gap: "8px" }}>
        <Err msg={error} />
        <Ok msg={done && `saved ${done}`} />
      </div>
      <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "14px" }}>
        <Btn v="ghost" onClick={onClose} disabled={busy}>close</Btn>
        <Btn v="primary" onClick={run} busy={busy}>download tar</Btn>
      </div>
    </Modal>
  );
};

const VolumeUploadModal = ({ token, project, volume, onClose, onRestore }) => {
  const [file, setFile] = useState(null);
  const [progress, setProgress] = useState(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const inputRef = useRef(null);

  const run = async () => {
    if (!file) return;
    setBusy(true); setError("");
    try {
      const data = await chunkedVolumeUpload(mkApi(token), project, volume.name, file, setProgress);
      onRestore(data);   // the restore is a job — the card streams it like a restart
      onClose();
    } catch (e) { setError(e.message); setBusy(false); }
  };

  return (
    <Modal onClose={onClose} width={520}>
      <ModalHeader title={`UPLOAD VOLUME — ${volume.label}`} color={C.purple} onClose={onClose} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", lineHeight: "1.7" }}>
        Restoring <span style={{ color: C.red }}>replaces</span> everything in{" "}
        <code style={{ fontFamily: C.mono, color: C.txt }}>{volume.name}</code> with the archive:
        the project's containers stop, the volume is wiped and extracted into, then they start again.
      </div>
      <div style={{ marginTop: "12px" }}>
        <input ref={inputRef} type="file" accept=".tar,.gz,.tgz,application/x-tar"
               style={{ display: "none" }}
               onChange={e => { setFile(e.target.files?.[0] || null); setProgress(null); }} />
        <Btn onClick={() => inputRef.current?.click()} disabled={busy} style={{ width: "100%" }}>
          {file ? `${file.name} · ${fmtSize(file.size)}` : "select a .tar archive"}
        </Btn>
      </div>
      {progress && <Bar done={progress.done} total={progress.total} />}
      <div style={{ marginTop: "12px" }}><Err msg={error} /></div>
      <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "14px" }}>
        <Btn v="ghost" onClick={onClose} disabled={busy}>cancel</Btn>
        <Btn v="danger" onClick={run} busy={busy} disabled={!file}>replace volume</Btn>
      </div>
    </Modal>
  );
};

// ── SSL modal ─────────────────────────────────────────────────────────────────
const SslModal = ({ data, project, onClose }) => (
  <Modal onClose={onClose}>
    <ModalHeader title={`SSL — ${project}`} color={C.green} onClose={onClose} />
    <div style={{ display: "flex", alignItems: "center", gap: "10px", marginBottom: "12px" }}>
      <span style={{ color: data.ssl_enabled ? C.green : C.amber, fontFamily: C.ff, fontSize: "15px" }}>
        {data.ssl_enabled ? "✓ enabled" : "⚠ not yet enabled"}
      </span>
    </div>
    {data.message && (
      <Field label="CERTBOT OUTPUT">
        <div style={{ background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px", fontFamily: C.mono, fontSize: "13px", color: C.txt, lineHeight: "1.6", whiteSpace: "pre-wrap", maxHeight: "200px", overflow: "auto" }}>
          {data.message}
        </div>
      </Field>
    )}
    <div style={{ display: "flex", justifyContent: "flex-end", marginTop: "12px" }}>
      <Btn v="ghost" onClick={onClose}>close</Btn>
    </div>
  </Modal>
);

// ── Domain modal (set / clear a component's custom domain) ──────────────────────
const DomainModal = ({ token, project, service = null, info, onClose, onDone }) => {
  const [domain, setDomain] = useState(info.custom_domain || "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState(null);
  const title = service ? `${project} → ${service}` : project;

  const path = service
    ? `/projects/${project}/services/${service}/domain`
    : `/projects/${project}/domain`;

  const submit = async (clear) => {
    const value = clear ? null : domain.trim();
    if (!clear && (!value || !value.includes("."))) return setError("Enter a valid domain (e.g. app.acme.com)");
    setError(""); setBusy(true);
    try {
      const data = await mkApi(token).post(path, { custom_domain: value });
      setResult(data);
      onDone && onDone();
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };

  // Pull the affected component out of the returned project to report its new state.
  const after = result && (service ? (result.services || []).find(s => s.name === service) : result.container);

  return (
    <Modal onClose={onClose}>
      <ModalHeader title={`CUSTOM DOMAIN — ${title}`} color={C.blue} onClose={onClose} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "12px", lineHeight: "1.6" }}>
        currently served at <span style={{ color: C.blue }}>{info.subdomain || "—"}</span>
        {info.custom_domain && <span style={{ color: C.dim }}> (custom)</span>}
      </div>
      <Field label="CUSTOM DOMAIN (FQDN)" style={{ marginBottom: "8px" }}>
        <TextIn value={domain} onChange={setDomain} placeholder="app.acme.com" />
      </Field>
      <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", lineHeight: "1.6", marginBottom: "12px" }}>
        Point the domain's A record at this server first. SSL is issued on save; if DNS hasn't
        propagated yet the component stays HTTP-only and you can save again later to retry.
      </div>

      {after && (
        <div style={{ marginBottom: "12px" }}>
          <Ok msg={`now serving ${after.subdomain}`} />
          <div style={{ color: after.ssl_enabled ? C.green : C.amber, fontFamily: C.ff, fontSize: "13px", marginTop: "8px" }}>
            {after.ssl_enabled ? "✓ SSL enabled" : "⚠ SSL not yet enabled (retry once DNS points here)"}
          </div>
        </div>
      )}
      {error && <Err msg={error} />}

      <div style={{ display: "flex", justifyContent: "space-between", gap: "8px", marginTop: "12px" }}>
        <div>
          {info.custom_domain && <Btn v="amber" onClick={() => submit(true)} busy={busy}>clear</Btn>}
        </div>
        <div style={{ display: "flex", gap: "8px" }}>
          <Btn v="ghost" onClick={onClose} disabled={busy}>close</Btn>
          <Btn v="primary" onClick={() => submit(false)} busy={busy}>set domain</Btn>
        </div>
      </div>
    </Modal>
  );
};

// ── Base domain modal (move the whole server to a new domain) ───────────────────
// POST /system/domain starts a server-side job; we poll its status. The job removes
// api.<old> once it passes preflight, so from then on the status is read from
// api.<new> (the API keeps this page's origin in its CORS list until it restarts). When
// it is done the web UI has been rebuilt at ui.<new>: wait until that answers, then go
// there through the /token/{TOKEN} deep link — localStorage is per-origin, so this is
// what keeps the user logged in on the new domain.
const BaseDomainModal = ({ token, onClose }) => {
  const [domain, setDomain] = useState("");
  const [reconfigure, setReconfigure] = useState(true);
  const [reassign, setReassign] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [job, setJob] = useState(null);
  const [stage, setStage] = useState("");      // "" | job | probe | redirect | timeout
  const [current, setCurrent] = useState(DOMAIN);   // the server's own word wins over the build-time guess
  const alive = useRef(true);
  useEffect(() => { mkApi(token).get("/system/domain").then(d => alive.current && setCurrent(d.base_domain)).catch(() => {}); }, [token]);
  const logRef = useRef(null);
  // Re-arm on mount: StrictMode mounts → unmounts → mounts, and a cleanup-only effect
  // would leave this false and silently stop every poll below.
  useEffect(() => { alive.current = true; return () => { alive.current = false; }; }, []);
  useEffect(() => { if (logRef.current) logRef.current.scrollTop = logRef.current.scrollHeight; }, [job]);

  const target = domain.trim().toLowerCase().replace(/\.$/, "");
  const newApi = `https://api.${target}`;
  const newUi = `https://ui.${target}`;
  const sleep = (ms) => new Promise(r => setTimeout(r, ms));
  const headers = { Authorization: `Bearer ${token}` };

  const readStatus = async (bases) => {
    for (const b of bases) {
      try {
        const r = await fetch(`${b}/system/domain/status`, { headers, cache: "no-store" });
        if (r.ok) return await r.json();
      } catch { /* host not answering (yet / any more) — try the other one */ }
    }
    return null;
  };

  const reachable = async (url, opts = {}) => {
    try { const r = await fetch(url, { cache: "no-store", ...opts }); return opts.mode === "no-cors" || r.ok; }
    catch { return false; }
  };

  const follow = async () => {
    let last = null, misses = 0;
    setStage("job");
    while (alive.current) {
      const switched = last && last.phase !== "preflight";
      const j = await readStatus(switched ? [newApi, BASE] : [BASE, newApi]);
      if (j) { last = j; misses = 0; setJob(j); if (j.status !== "running") break; }
      else if (++misses > 120) { setError("lost contact with the server"); setStage("timeout"); return; }
      await sleep(1500);
    }
    if (!alive.current || !last || last.status !== "done") { setStage(""); return; }

    // The job is done — confirm the API and the rebuilt web UI answer on the new domain.
    setStage("probe");
    for (let i = 0; i < 90 && alive.current; i++) {
      if (await reachable(`${newApi}/health`) && await reachable(`${newUi}/`, { mode: "no-cors" })) {
        setStage("redirect");
        window.location.href = `${newUi}/token/${encodeURIComponent(token)}`;
        return;
      }
      await sleep(2000);
    }
    if (alive.current) setStage("timeout");
  };

  const submit = async () => {
    if (!target || !target.includes(".")) return setError("Enter a valid domain (e.g. example.org)");
    if (target === current) return setError(`${target} is already the base domain`);
    setError(""); setBusy(true);
    try {
      const data = await mkApi(token).post("/system/domain", {
        domain: target, reconfigure_projects: reconfigure, reassign_custom_domains: reassign,
      });
      setJob(data.job);
      follow();
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };

  // Closing is blocked only while the server job runs; the wait for the new UI may be
  // abandoned (the timeout link is the same thing the redirect would open).
  const running = stage === "job" || stage === "redirect";
  const check = (label, checked, onChange, hint, disabled) => (
    <label style={{ display: "flex", alignItems: "flex-start", gap: "8px", cursor: disabled ? "default" : "pointer", fontFamily: C.ff, fontSize: "13px", color: disabled ? C.dim : C.txt, marginBottom: "10px" }}>
      <input type="checkbox" checked={checked} disabled={disabled} onChange={e => onChange(e.target.checked)}
             style={{ accentColor: C.money, marginTop: "2px" }} />
      <span>{label}{hint && <span style={{ color: C.dim, display: "block", fontSize: "12px" }}>{hint}</span>}</span>
    </label>
  );

  return (
    <Modal onClose={running ? () => {} : onClose} width={560}>
      <ModalHeader title="BASE DOMAIN" color={C.blue} onClose={running ? () => {} : onClose} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "12px", lineHeight: "1.6" }}>
        currently <span style={{ color: C.blue }}>{current}</span> — API at api.{current}, this UI at ui.{current}
      </div>

      {!job && (
        <>
          <Field label="NEW BASE DOMAIN" style={{ marginBottom: "12px" }}>
            <TextIn value={domain} onChange={setDomain} placeholder="example.org" />
          </Field>
          {check("reconfigure existing projects", reconfigure, (v) => { setReconfigure(v); if (!v) setReassign(false); },
            "re-base every project's subdomain onto the new domain and re-issue certificates (off: they stay where they are; the web UI moves either way)")}
          {check("move projects with custom domains to the new base", reassign, setReassign,
            "clears their custom domain, so they serve at their auto subdomain under the new domain", !reconfigure)}
          <div style={{ color: C.amber, background: C.amberFill, border: `1px solid ${C.amberBd}`, borderRadius: "10px", padding: "9px 12px", fontFamily: C.ff, fontSize: "12px", lineHeight: "1.6", margin: "4px 0 12px" }}>
            Point DNS for <b>api.{target || "<domain>"}</b> and <b>*.{target || "<domain>"}</b> at this server first.
            The server issues a certificate for the new API host before changing anything and stops if that fails.
            Once it succeeds api.{current} stops answering: update BASE_DOMAIN in every CLI's .env.
            Apps that store their domain internally (nextcloud, mailserver, …) are re-proxied, not reconfigured.
          </div>
        </>
      )}

      {job && (
        <div style={{ marginBottom: "12px" }}>
          <div style={{ fontFamily: C.ff, fontSize: "13px", color: C.txt, marginBottom: "8px" }}>
            {job.old_domain} → <span style={{ color: C.blue }}>{job.new_domain}</span>
            <span style={{ color: job.status === "error" ? C.red : job.status === "done" ? C.green : C.amber, marginLeft: "10px" }}>
              {job.status === "running" ? `● ${job.phase}…` : job.status}
            </span>
          </div>
          <pre ref={logRef} style={{ background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px", fontFamily: C.mono, fontSize: "12px", color: C.txt, overflow: "auto", maxHeight: 260, margin: 0, lineHeight: "1.5", whiteSpace: "pre-wrap" }}>
            {(job.log || []).join("\n") || "starting…"}
          </pre>
          {stage === "probe" && <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "8px" }}>waiting for {newUi} to answer…</div>}
          {stage === "redirect" && <Ok msg={`opening ${newUi}…`} />}
          {stage === "timeout" && (
            <div style={{ color: C.amber, fontFamily: C.ff, fontSize: "12px", marginTop: "8px", lineHeight: "1.6" }}>
              The new web UI is not answering yet (DNS or certificate still propagating?). Open it when it is:{" "}
              <a href={`${newUi}/token/${encodeURIComponent(token)}`} style={{ color: C.blue }}>{newUi}</a>
            </div>
          )}
        </div>
      )}
      {error && <Err msg={error} />}

      <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "12px" }}>
        {job && job.status === "error" && <Btn v="ghost" onClick={() => { setJob(null); setStage(""); }}>back</Btn>}
        <Btn v="ghost" onClick={onClose} disabled={running}>close</Btn>
        {!job && <Btn v="primary" onClick={submit} busy={busy}>change domain</Btn>}
      </div>
    </Modal>
  );
};

// ── Environment variables modal ─────────────────────────────────────────────────
// Edits the .env file freeholdy stores for a project (or for one compose service, which
// wins over the shared project-level file on a key collision). Saving is save-only: the
// values reach the container the next time it starts, so when the server reports
// applied === false the modal offers a restart, which recreates the container(s) from the
// images they already run — no rebuild — and streams through the usual LogPane polling.
const EnvModal = ({ token, project, service = null, compose = false, onClose, onRefresh, onRestart }) => {
  const [content, setContent] = useState("");
  const [loaded, setLoaded] = useState(false);
  const [applied, setApplied] = useState(true);
  const [keys, setKeys] = useState([]);
  const [busy, setBusy] = useState({});
  const [error, setError] = useState("");
  const [ok, setOk] = useState("");
  const title = service ? `${project} → ${service}` : project;
  const path = service
    ? `/projects/${project}/services/${service}/env`
    : `/projects/${project}/env`;

  const absorb = (d) => { setContent(d.content || ""); setKeys(d.keys || []); setApplied(d.applied); };

  const load = async () => {
    try { absorb(await mkApi(token).get(path)); setLoaded(true); }
    catch (e) { setError(e.message); setLoaded(true); }
  };
  useEffect(() => { load(); }, []);   // eslint-disable-line react-hooks/exhaustive-deps

  const run = async (key, fn) => {
    setError(""); setOk("");
    setBusy(b => ({ ...b, [key]: true }));
    try {
      const d = await fn();
      absorb(d);
      setOk(d.message || "saved");
      onRefresh && onRefresh();
    } catch (e) { setError(e.message); }
    finally { setBusy(b => ({ ...b, [key]: false })); }
  };

  const save  = () => run("save",  () => mkApi(token).put(path, { content }));
  const clear = () => run("clear", () => mkApi(token).del(path));

  return (
    <Modal onClose={onClose} width={660}>
      <ModalHeader title={`ENVIRONMENT — ${title}`} color={C.blue} onClose={onClose} />
      <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginBottom: "12px", lineHeight: "1.6" }}>
        {service
          ? <>this service&apos;s own variables — they override the project-level ones</>
          : compose
            ? <>shared by every service in this stack — a service&apos;s own file wins on a clash</>
            : <>passed to this project&apos;s container</>}
        {keys.length > 0 && <span style={{ color: C.dim }}> · {keys.length} variable(s)</span>}
      </div>

      <Field label="DOTENV FILE" style={{ marginBottom: "8px" }}>
        <TextArea
          value={content} onChange={setContent}
          placeholder={loaded ? "KEY=value\n# comments and blank lines are kept" : "loading…"}
        />
      </Field>
      <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", lineHeight: "1.6", marginBottom: "12px" }}>
        One <code style={{ fontFamily: C.mono }}>KEY=value</code> per line. Values are passed to the
        container exactly as written — no quoting needed, and they must stay on one line.
      </div>

      {!applied && (
        <div style={{
          color: C.amber, fontFamily: C.ff, fontSize: "13px", padding: "6px 10px",
          background: C.amberFill, border: `1px solid ${C.amberBd}`, borderRadius: "10px",
          marginBottom: "12px", display: "flex", alignItems: "center", justifyContent: "space-between", gap: "10px",
        }}>
          <span>⚠ saved, but the running container still has the old values</span>
          {onRestart && (
            <Btn sm v="amber" busy={busy.restart} onClick={async () => {
              setBusy(b => ({ ...b, restart: true }));
              try { await onRestart(); onClose(); }
              finally { setBusy(b => ({ ...b, restart: false })); }
            }}>restart now</Btn>
          )}
        </div>
      )}
      {ok && <div style={{ marginBottom: "12px" }}><Ok msg={ok} /></div>}
      {error && <Err msg={error} />}

      <div style={{ display: "flex", justifyContent: "space-between", gap: "8px", marginTop: "12px" }}>
        <div>
          {keys.length > 0 && <Btn v="amber" onClick={clear} busy={busy.clear}>clear</Btn>}
        </div>
        <div style={{ display: "flex", gap: "8px" }}>
          <Btn v="ghost" onClick={onClose} disabled={busy.save}>close</Btn>
          <Btn v="primary" onClick={save} busy={busy.save}>save</Btn>
        </div>
      </div>
    </Modal>
  );
};

// ── Versions modal (blue/green backups) ─────────────────────────────────────────
// Lists a project's deployed versions (dockerfile: active / inactive / archived; compose:
// active / archived — a compose switchover downs the previous stack), lets the user set the
// backup limit (how many archived versions to keep), and roll back to an earlier one. A
// rollback streams over WS /projects/{name}/deploy via the shared InstallPane (handed up
// through onStream), exactly like a deploy.
const VC = { active: C.green, inactive: C.amber, archived: C.muted };
const VI = { active: "▶", inactive: "■", archived: "○" };
const VersionBadge = ({ status }) => (
  <span style={{ display: "inline-flex", alignItems: "center", gap: "5px", fontFamily: C.ff, fontSize: "13px", color: VC[status] || C.muted }}>
    <span style={{ fontSize: "9px" }}>●</span>{VI[status] || "•"} {status}
  </span>
);

const VersionsModal = ({ token, project, role, onClose, onStream, onRefresh }) => {
  const [data, setData] = useState(null);
  const [error, setError] = useState("");
  const [limit, setLimit] = useState("");
  const [busy, setBusy] = useState({});   // { limit, "rollback:N" }
  // Rolling back swaps code + images and leaves volume data alone. Ticking this also puts
  // the version's volumes and env back from a backup archive — only possible for versions
  // that have one (`backup_count`), which is why the row shows a 💾 marker.
  const [restoreData, setRestoreData] = useState(false);
  // A guest may restore data only while an admin has enabled backups for the project — the
  // server 403s restore_data otherwise. The backups list says so (`enabled`); an admin always may.
  const isAdmin = role !== "guest";
  const [backupsEnabled, setBackupsEnabled] = useState(isAdmin);
  const client = mkApi(token);

  const load = async () => {
    try { const d = await client.get(`/projects/${project}/versions`); setData(d); setLimit(String(d.backup_limit)); }
    catch (e) { setError(e.message); }
  };
  useEffect(() => { load(); }, []);   // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (isAdmin) return;
    client.get(`/projects/${project}/backups`).then(d => setBackupsEnabled(!!d.enabled)).catch(() => setBackupsEnabled(false));
  }, []);   // eslint-disable-line react-hooks/exhaustive-deps

  const saveLimit = async () => {
    const n = parseInt(limit, 10);
    if (!Number.isInteger(n) || n < 1) return setError("limit must be a whole number ≥ 1");
    setError(""); setBusy(b => ({ ...b, limit: true }));
    try {
      const d = await client.put(`/projects/${project}/backup-limit`, { limit: n });
      setData(d); setLimit(String(d.backup_limit)); onRefresh && onRefresh();
    } catch (e) { setError(e.message); }
    finally { setBusy(b => ({ ...b, limit: false })); }
  };

  const rollback = async (version, withData) => {
    setError(""); setBusy(b => ({ ...b, [`rollback:${version}`]: true }));
    try {
      const d = await client.post(`/projects/${project}/rollback`,
                                  { version, restore_data: !!withData });
      onStream({ project, wsPath: d.ws_path });   // stream the rollback log in the InstallPane
      onClose();
    } catch (e) { setError(e.message); setBusy(b => ({ ...b, [`rollback:${version}`]: false })); }
  };

  const anyBackups = (data?.versions || []).some(v => v.backup_count > 0);

  const counts = data?.counts || {};

  const TH = ({ children, right, center }) => (
    <th style={{ padding: "6px 12px", textAlign: right ? "right" : center ? "center" : "left", color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", fontWeight: 400, whiteSpace: "nowrap" }}>{children}</th>
  );
  const td = { padding: "9px 12px", fontFamily: C.ff, fontSize: "13px", color: C.txt };

  return (
    <Modal onClose={onClose} width={660}>
      <ModalHeader title={`VERSIONS — ${project}`} color={C.txt} onClose={onClose} />

      {/* Backup limit control + counts. Setting the limit is admin-only (a guest's PUT
          /backup-limit 403s), so show it read-only for them; rollback stays available. */}
      <div style={{ display: "flex", alignItems: "flex-end", justifyContent: "space-between", gap: "12px", marginBottom: "14px", flexWrap: "wrap" }}>
        <div style={{ display: "flex", alignItems: "flex-end", gap: "8px" }}>
          {role === "guest" ? (
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px" }}>
              backup limit <span style={{ color: C.txt }}>{data?.backup_limit ?? "—"}</span>
            </div>
          ) : (
            <>
              <Field label="BACKUP LIMIT (ARCHIVED KEPT)">
                <TextIn value={limit} onChange={setLimit} type="number" style={{ width: "90px" }} />
              </Field>
              <Btn v="primary" onClick={saveLimit} busy={busy.limit}>save</Btn>
            </>
          )}
        </div>
        <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: "1.7" }}>
          <span style={{ color: C.green }}>{counts.active || 0} active</span>
          {" · "}<span style={{ color: C.amber }}>{counts.inactive || 0} inactive</span>
          {" · "}<span style={{ color: C.muted }}>{counts.archived || 0} archived</span>
        </div>
      </div>

      {error && <div style={{ marginBottom: "10px" }}><Err msg={error} /></div>}

      {!data ? (
        <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", padding: "16px 0" }}>loading versions…</div>
      ) : (data.versions || []).length === 0 ? (
        <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", padding: "16px 0" }}>
          no versions yet — deploy this project first.
        </div>
      ) : (
        <div style={{ overflowX: "auto", border: `1px solid ${C.bd}`, borderRadius: "14px" }}>
          <table style={{ width: "100%", borderCollapse: "collapse" }}>
            <thead>
              <tr style={{ borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
                <TH right>VER</TH><TH>STATE</TH><TH right>PORT</TH><TH>RUNTIME</TH><TH>CREATED</TH><TH center>BACKUP</TH><TH right>ACTION</TH>
              </tr>
            </thead>
            <tbody>
              {data.versions.map(v => (
                <tr key={v.version} style={{ borderBottom: `1px solid ${C.bd}` }}>
                  <td style={{ ...td, textAlign: "right", color: C.txt, fontWeight: 600 }}>v{v.version}</td>
                  <td style={td}><VersionBadge status={v.status} /></td>
                  <td style={{ ...td, textAlign: "right" }}>{v.local_port ?? "—"}</td>
                  <td style={td}><Tag status={v.container_status} /></td>
                  <td style={{ ...td, color: C.dim }}>{v.created_at ? utcDate(v.created_at).toLocaleString() : "—"}</td>
                  <td style={{ ...td, textAlign: "center" }}>
                    {v.backup_count > 0
                      ? <span title={`${v.backup_count} backup archive(s) capture this version — its data can be restored with it`}>💾</span>
                      : <span style={{ color: C.dim, fontSize: "12px" }}>—</span>}
                  </td>
                  <td style={{ ...td, textAlign: "right" }}>
                    {v.status === "active"
                      ? <span style={{ color: C.dim, fontSize: "12px" }}>current</span>
                      : <Btn sm v="blue"
                             onClick={() => rollback(v.version, restoreData && v.backup_count > 0)}
                             busy={busy[`rollback:${v.version}`]}
                             title={restoreData && v.backup_count > 0
                               ? `Roll back to v${v.version} and restore its volume data`
                               : `Roll back to v${v.version}`}>rollback</Btn>}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {anyBackups && backupsEnabled && (
        <label style={{ display: "flex", alignItems: "flex-start", gap: "8px", cursor: "pointer", marginTop: "12px", fontFamily: C.ff, fontSize: "13px", color: C.txt }}>
          <input type="checkbox" checked={restoreData} onChange={e => setRestoreData(e.target.checked)}
                 style={{ accentColor: C.money, marginTop: "2px" }} />
          <span>
            also restore volume data and env when rolling back
            <span style={{ color: C.dim, display: "block", fontSize: "12px" }}>
              read from that version's newest backup archive (the 💾 rows). Off by default —
              a rollback normally swaps code and images and leaves data alone.
            </span>
          </span>
        </label>
      )}

      <div style={{ display: "flex", justifyContent: "flex-end", marginTop: "14px" }}>
        <Btn v="ghost" onClick={onClose}>close</Btn>
      </div>
    </Modal>
  );
};

// ── Plugin commands modal (/cmd.sh) ───────────────────────────────────────────────
// Generated entirely from what the project's /cmd.sh declares (GET /projects/{n}/commands,
// contract in plugins/CMD_SH.md): a tab per command group; the group's `auto` commands
// (lists) run on open and after every successful command in the group; every other command
// is a button that opens a form built from its `params`. Table rows carry the command's
// `row_actions`. Keys or columns named in a result's `secret` are masked behind reveal/copy.
// Admin only (the server 403s a guest) — ProjectCard shows the button only to admins, and
// only while some running container carries the freeholdy.cmd label (`commands` flag).
const SecretVal = ({ value }) => {
  const [shown, setShown] = useState(false);
  const [copied, setCopied] = useState(false);
  if (value == null || value === "") return <span style={{ color: C.dim }}>—</span>;
  const copy = () => {
    navigator.clipboard?.writeText(String(value)).then(() => {
      setCopied(true); setTimeout(() => setCopied(false), 1200);
    }).catch(() => {});
  };
  return (
    <span style={{ display: "inline-flex", alignItems: "flex-start", gap: "6px", maxWidth: "100%" }}>
      <span style={{ fontFamily: C.mono, fontSize: "12px", whiteSpace: "pre-wrap", wordBreak: "break-all" }}>
        {shown ? String(value) : "••••••••"}
      </span>
      <Btn sm v="ghost" onClick={() => setShown(s => !s)} style={{ padding: "0 6px" }}>{shown ? "hide" : "reveal"}</Btn>
      <Btn sm v="ghost" onClick={copy} style={{ padding: "0 6px" }}>{copied ? "copied" : "copy"}</Btn>
    </span>
  );
};

const cmdCell = (v) => v == null ? "—" : typeof v === "object" ? JSON.stringify(v) : String(v);

const CmdResult = ({ result, spec, onRowAction }) => {
  if (!result) return null;
  if (result.error) return <Err msg={result.error} />;
  const r = result.res;
  if (!r.ok) return <Err msg={r.message || "failed"} />;
  const secret = new Set(r.secret || []);
  const data = r.data;
  const output = r.output || spec?.output;
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: "8px" }}>
      {r.message && (
        <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", whiteSpace: "pre-wrap" }}>{r.message}</div>
      )}
      {output === "table" && data && Array.isArray(data.rows) && data.rows.length > 0 && (
        <div style={{ overflowX: "auto", border: `1px solid ${C.bd}`, borderRadius: "10px" }}>
          <table style={{ width: "100%", borderCollapse: "collapse", fontFamily: C.ff, fontSize: "13px" }}>
            <thead>
              <tr style={{ borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
                {(data.columns || []).map(c => (
                  <th key={c} style={{ textAlign: "left", padding: "7px 10px", color: C.muted, fontSize: "11px", letterSpacing: "0.1em", fontWeight: 500 }}>{String(c).toUpperCase()}</th>
                ))}
                {(spec?.row_actions || []).length > 0 && <th />}
              </tr>
            </thead>
            <tbody>
              {data.rows.map((row, i) => (
                <tr key={i} style={{ borderBottom: i < data.rows.length - 1 ? `1px solid ${C.bd}` : "none" }}>
                  {row.map((v, j) => (
                    <td key={j} style={{ padding: "7px 10px", color: C.txt, verticalAlign: "top" }}>
                      {secret.has((data.columns || [])[j]) ? <SecretVal value={v} /> : cmdCell(v)}
                    </td>
                  ))}
                  {(spec?.row_actions || []).length > 0 && (
                    <td style={{ padding: "4px 8px", textAlign: "right", whiteSpace: "nowrap" }}>
                      {spec.row_actions.map(a => (
                        <Btn key={a.command} sm v={/remove|delete|drop/.test(a.command) ? "danger" : "ghost"}
                             style={{ marginLeft: "4px" }}
                             onClick={() => onRowAction(a, Object.fromEntries(
                               Object.entries(a.params || {}).map(([p, col]) => [p, row[(data.columns || []).indexOf(col)]])))}>
                          {a.label || a.command}
                        </Btn>
                      ))}
                    </td>
                  )}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {output !== "table" && data && typeof data === "object" && !Array.isArray(data) && (
        <div style={{ border: `1px solid ${C.bd}`, borderRadius: "10px", padding: "8px 12px", display: "grid", gridTemplateColumns: "max-content 1fr", gap: "6px 14px", alignItems: "start" }}>
          {Object.entries(data).map(([k, v]) => (
            <div key={k} style={{ display: "contents" }}>
              <span style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", paddingTop: "2px" }}>{k}</span>
              {secret.has(k) ? <SecretVal value={v} /> : (
                <span style={{ color: C.txt, fontFamily: C.mono, fontSize: "12px", whiteSpace: "pre-wrap", wordBreak: "break-all" }}>{cmdCell(v)}</span>
              )}
            </div>
          ))}
        </div>
      )}
      {data != null && (typeof data !== "object" || Array.isArray(data)) && (
        <pre style={{ margin: 0, fontFamily: C.mono, fontSize: "12px", color: C.txt, whiteSpace: "pre-wrap" }}>{JSON.stringify(data, null, 2)}</pre>
      )}
    </div>
  );
};

// Client-side check mirroring the server's (core.CmdArgv): it only saves a round trip.
const cmdFormError = (spec, values) => {
  for (const p of spec.params || []) {
    const v = values[p.name];
    if (p.type === "bool") continue;
    const s = v == null ? "" : String(v);
    if (!s) { if (p.required) return `${p.label || p.name} is required`; continue; }
    if (p.type === "int" && !/^-?\d+$/.test(s)) return `${p.label || p.name} must be an integer`;
    if (p.pattern) {
      try {
        if (!new RegExp(p.pattern).test(s))
          return p.help ? `${p.label || p.name} is not valid: ${p.help}` : `${p.label || p.name} does not match ${p.pattern}`;
      }
      catch { /* a pattern JS cannot parse is still checked by the server */ }
    }
  }
  return null;
};

const cmdDefaults = (spec, prefill = {}) => Object.fromEntries((spec.params || []).map(p => [
  p.name, prefill[p.name] ?? p.default ?? (p.type === "bool" ? false : p.type === "select" ? (p.options || [])[0] ?? "" : ""),
]));

const CmdField = ({ param, value, onChange }) => {
  const label = (param.label || param.name) + (param.required ? " *" : "");
  let input;
  if (param.type === "bool") {
    input = (
      <label style={{ display: "flex", alignItems: "center", gap: "8px", color: C.txt, fontFamily: C.ff, fontSize: "13px", cursor: "pointer" }}>
        <input type="checkbox" checked={!!value} onChange={e => onChange(e.target.checked)} />
        {param.label || param.name}
      </label>
    );
  } else if (param.type === "select") {
    input = (
      <select value={value} onChange={e => onChange(e.target.value)} style={{
        background: C.s2, border: `1px solid ${C.bdB}`, color: C.txt, fontFamily: C.ff, fontSize: "14px",
        padding: "9px 13px", borderRadius: "10px", width: "100%",
      }}>
        {(param.options || []).map(o => <option key={o} value={o}>{o}</option>)}
      </select>
    );
  } else if (param.type === "text") {
    input = <TextArea rows={5} value={value} onChange={onChange} />;
  } else {
    input = <TextIn value={value} onChange={onChange} type={param.type === "password" ? "password" : param.type === "int" ? "number" : "text"} />;
  }
  return (
    <Field label={param.type === "bool" ? null : label.toUpperCase()}>
      {input}
      {param.help && <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", marginTop: "4px" }}>{param.help}</div>}
    </Field>
  );
};

const CommandsModal = ({ token, project, onClose }) => {
  const [services, setServices] = useState(null);
  const [loadErr, setLoadErr] = useState("");
  const [svcIdx, setSvcIdx] = useState(0);
  const [group, setGroup] = useState(null);
  const [selected, setSelected] = useState(null);   // name of the command whose form is open
  const [values, setValues] = useState({});
  const [formErr, setFormErr] = useState("");
  const [results, setResults] = useState({});       // command name → {res} | {error}
  const [running, setRunning] = useState({});       // command name → true
  const [confirm, setConfirm] = useState(null);     // {spec, values, text}

  useEffect(() => {
    mkApi(token).get(`/projects/${project}/commands`)
      .then(d => setServices(d.services || []))
      .catch(e => setLoadErr(e.message));
  }, [token, project]);

  const svc = services?.[svcIdx];
  const commands = svc?.capabilities?.commands || [];
  const groups = [...new Set(commands.map(c => c.group || c.name.split(".")[0]))];
  const inGroup = commands.filter(c => (c.group || c.name.split(".")[0]) === group);
  const autos = inGroup.filter(c => c.auto);
  const actions = inGroup.filter(c => !c.auto);
  const find = (name) => commands.find(c => c.name === name);
  const selSpec = selected ? find(selected) : null;

  const run = useCallback(async (spec, vals) => {
    setRunning(r => ({ ...r, [spec.name]: true }));
    let ok = false;
    try {
      const body = { params: vals || {} };
      if (svc?.service) body.service = svc.service;
      const res = await mkApi(token).post(`/projects/${project}/commands/${encodeURIComponent(spec.name)}`, body);
      setResults(r => ({ ...r, [spec.name]: { res } }));
      ok = res.ok;
    } catch (e) {
      setResults(r => ({ ...r, [spec.name]: { error: e.message } }));
    } finally {
      setRunning(r => ({ ...r, [spec.name]: false }));
    }
    return ok;
  }, [token, project, svc?.service]);

  const runAutos = useCallback((list) => { list.forEach(c => run(c, {})); }, [run]);

  // Pick the first group once the commands arrive, and whenever the service changes.
  useEffect(() => {
    if (groups.length && !groups.includes(group)) setGroup(groups[0]);
  }, [svcIdx, services]);   // eslint-disable-line react-hooks/exhaustive-deps

  // Opening a group runs its lists.
  useEffect(() => {
    if (group) { setSelected(null); runAutos(autos); }
  }, [group, svcIdx]);   // eslint-disable-line react-hooks/exhaustive-deps

  const open = (spec, prefill = {}) => {
    setSelected(spec.name);
    setValues(cmdDefaults(spec, prefill));
    setFormErr("");
    setResults(r => { const n = { ...r }; delete n[spec.name]; return n; });
  };

  const execute = async (spec, vals) => {
    const ok = await run(spec, vals);
    if (ok && !spec.auto) runAutos(autos);
  };

  const submit = (spec, vals) => {
    const err = cmdFormError(spec, vals);
    setFormErr(err || "");
    if (err) return;
    // Empty optional values are left out, exactly as the server would drop them.
    const clean = Object.fromEntries(Object.entries(vals).filter(([, v]) => v !== "" && v != null));
    if (spec.confirm) {
      const text = spec.confirm.replace(/\{(\w+)\}/g, (m, k) => clean[k] != null ? String(clean[k]) : m);
      setConfirm({ spec, values: clean, text });
    } else {
      execute(spec, clean);
    }
  };

  const rowAction = (action, prefill) => {
    const spec = find(action.command);
    if (!spec) return;
    open(spec, prefill);
    const covered = (spec.params || []).every(p => !p.required || (prefill[p.name] != null && prefill[p.name] !== ""));
    const extra = (spec.params || []).some(p => !(p.name in prefill) && p.type !== "bool");
    if (covered && !extra) submit(spec, cmdDefaults(spec, prefill));
  };

  const seg = (active) => ({
    padding: "5px 12px", borderRadius: "10px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px",
    border: `1px solid ${active ? C.moneyBd : C.bd}`, background: active ? C.moneyFill : "transparent",
    color: active ? C.money : C.muted,
  });

  return (
    <Modal onClose={onClose} width={880}>
      <ModalHeader title={`MANAGE · ${project}${svc?.capabilities?.title ? ` · ${svc.capabilities.title}` : ""}`} color={C.money} onClose={onClose} />
      {loadErr && <Err msg={loadErr} />}
      {!services && !loadErr && <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>loading commands…</div>}
      {services && services.length === 0 && (
        <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>
          This project offers no commands — no running container carries the <code style={{ fontFamily: C.mono }}>freeholdy.cmd</code> label.
        </div>
      )}
      {services && services.length > 1 && (
        <div style={{ display: "flex", gap: "6px", marginBottom: "12px", alignItems: "center" }}>
          <span style={{ color: C.muted, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", marginRight: "4px" }}>SERVICE</span>
          {services.map((s, i) => (
            <button key={s.service} style={seg(i === svcIdx)} onClick={() => { setSvcIdx(i); setGroup(null); setResults({}); }}>{s.service}</button>
          ))}
        </div>
      )}
      {svc && !svc.capabilities && <Err msg={svc.error || `the container is ${svc.status}`} />}
      {svc?.capabilities && (
        <>
          <div style={{ display: "flex", gap: "6px", marginBottom: "14px", flexWrap: "wrap" }}>
            {groups.map(g => <button key={g} style={seg(g === group)} onClick={() => setGroup(g)}>{g}</button>)}
          </div>

          {autos.map(spec => (
            <div key={spec.name} style={{ marginBottom: "14px" }}>
              <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", marginBottom: "6px" }}>
                <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "14px", fontWeight: 500 }} title={spec.description}>{spec.title || spec.name}</span>
                <Btn sm v="ghost" busy={running[spec.name]} onClick={() => run(spec, {})}>↻ refresh</Btn>
              </div>
              {running[spec.name] && !results[spec.name]
                ? <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>loading…</div>
                : <CmdResult result={results[spec.name]} spec={spec} onRowAction={rowAction} />}
            </div>
          ))}

          {actions.length > 0 && (
            <div style={{ display: "flex", gap: "6px", flexWrap: "wrap", marginBottom: "12px" }}>
              {actions.map(spec => (
                <Btn key={spec.name} sm v={selected === spec.name ? "primary" : (spec.confirm ? "danger" : "default")}
                     title={spec.description} onClick={() => open(spec)}>{spec.title || spec.name}</Btn>
              ))}
            </div>
          )}

          {selSpec && !selSpec.auto && (
            <div style={{ border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "14px", background: C.s2, display: "flex", flexDirection: "column", gap: "10px" }}>
              <div>
                <div style={{ color: C.txt, fontFamily: C.ff, fontSize: "15px", fontWeight: 500 }}>{selSpec.title || selSpec.name}</div>
                {selSpec.description && <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "3px" }}>{selSpec.description}</div>}
              </div>
              {(selSpec.params || []).map(p => (
                <CmdField key={p.name} param={p} value={values[p.name] ?? ""}
                          onChange={v => setValues(vs => ({ ...vs, [p.name]: v }))} />
              ))}
              <Err msg={formErr} />
              <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px" }}>
                <Btn sm v="ghost" onClick={() => setSelected(null)}>close</Btn>
                <Btn sm v={selSpec.confirm ? "danger" : "primary"} busy={running[selSpec.name]}
                     onClick={() => submit(selSpec, values)}>run</Btn>
              </div>
              <CmdResult result={results[selSpec.name]} spec={selSpec} onRowAction={rowAction} />
            </div>
          )}
        </>
      )}
      {confirm && (
        <ConfirmModal message={confirm.text} confirmLabel={confirm.spec.title || confirm.spec.name}
                      onCancel={() => setConfirm(null)}
                      onConfirm={() => { const c = confirm; setConfirm(null); execute(c.spec, c.values); }} />
      )}
    </Modal>
  );
};

// ── Fitting action buttons ────────────────────────────────────────────────────
// Card headers and container rows show their actions as a row of outlined buttons, in a
// fixed order; when the row is too narrow, the rightmost ones go into a ⋮ menu. An action
// is { key, label, icon, v, busy, disabled, badge, title, onClick }; `v` is a Btn variant.

// How many buttons (from the left) fit in `avail` px, leaving room for the ⋮ when some
// don't. `widths` are the buttons' measured widths.
const fitButtons = (widths, avail, gap = 6, kebab = 30) => {
  const row = n => (n ? widths.slice(0, n).reduce((s, w) => s + w, 0) + gap * (n - 1) : 0);
  if (row(widths.length) <= avail) return widths.length;
  let k = widths.length - 1;
  while (k > 0 && row(k) + gap + kebab > avail) k--;
  return Math.max(0, k);
};

// The text color of a Btn variant, for the same action's row in the ⋮ menu.
const tintColor = (v) => (BTN_TINTS[v] || { blue: { color: C.blue }, danger: { color: C.red }, amber: { color: C.amber } }[v])?.color;

// Action pictograms: 16×16 stroke paths drawn in currentColor, so a button's tint colors
// its icon. An action's `icon` is a key of this map. Shared by the list view (icon +
// text), the tile view (icon only) and the ⋮ menus.
const ACTION_ICON = {
  manage:   "M8 5.5a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5zM8 1.5v2M8 12.5v2M1.5 8h2M12.5 8h2M3.4 3.4l1.4 1.4M11.2 11.2l1.4 1.4M3.4 12.6l1.4-1.4M11.2 4.8l1.4-1.4",
  redeploy: "M2.5 7a5.5 5.5 0 0 1 9.6-3.2M13.5 9a5.5 5.5 0 0 1-9.6 3.2M12.5 1.5v2.8H9.7M3.5 14.5v-2.8h2.8",
  deploy:   "M8 10V2M5 5l3-3 3 3M2.5 9.5v3A1.5 1.5 0 0 0 4 14h8a1.5 1.5 0 0 0 1.5-1.5v-3",
  versions: "M8 2l6 3-6 3-6-3zM2 8l6 3 6-3M2 11l6 3 6-3",
  backup:   "M1.8 3h12.4v3H1.8zM2.8 6v6.5A1.5 1.5 0 0 0 4.3 14h7.4a1.5 1.5 0 0 0 1.5-1.5V6M6.3 8.8h3.4",
  env:      "M3 2v12M8 2v12M13 2v12M1.5 5h3M6.5 10h3M11.5 6.5h3",
  restart:  "M13.5 8a5.5 5.5 0 1 1-1.6-3.9M13.5 2v3.5H10",
  logs:     "M3 3.5h10M3 6.5h10M3 9.5h7M3 12.5h8",
  stop:     "M4 4h8v8H4z",
  remove:   "M2.5 4h11M6 4V2.5h4V4M4 4l.7 9.5h6.6L12 4M6.8 6.5v5M9.2 6.5v5",
  exec:     "M1.5 3h13v10h-13zM4 6.5l2 1.5-2 1.5M7.5 10.5H11",
  ssl:      "M4 7.5h8V14H4zM5.5 7.5V5a2.5 2.5 0 0 1 5 0v2.5",
  domain:   "M8 1.5a6.5 6.5 0 1 0 0 13 6.5 6.5 0 0 0 0-13zM1.5 8h13M8 1.5c-2 2-2 11 0 13M8 1.5c2 2 2 11 0 13",
  status:   "M8 1.5a6.5 6.5 0 1 0 0 13 6.5 6.5 0 0 0 0-13zM8 7v4.5M8 4.8v.2",
  open:     "M9.5 2.5h4v4M13.5 2.5l-6 6M11.5 9.5V13h-9V4H6",
  list:     "M2 3.5h12M2 8h12M2 12.5h12",
  tiles:    "M2 2h5v5H2zM9 2h5v5H9zM2 9h5v5H2zM9 9h5v5H9z",
  download: "M8 2v8M4.5 6.5 8 10l3.5-3.5M2.5 11v2.5h11V11",
  upload:   "M8 10V2M4.5 5.5 8 2l3.5 3.5M2.5 11v2.5h11V11",
  plugin:   "M6 1.5v3M10 1.5v3M4 4.5h8v3a4 4 0 0 1-8 0zM8 11.5v3",
  volume:   "M2.5 4c0-1 2.5-1.8 5.5-1.8s5.5.8 5.5 1.8v8c0 1-2.5 1.8-5.5 1.8s-5.5-.8-5.5-1.8zM2.5 4c0 1 2.5 1.8 5.5 1.8s5.5-.8 5.5-1.8M2.5 8c0 1 2.5 1.8 5.5 1.8s5.5-.8 5.5-1.8",
};
ACTION_ICON.down = ACTION_ICON.stop;

const ActIcon = ({ k, size = 14 }) => (
  <svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.4"
       strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" style={{ flexShrink: 0, display: "block" }}>
    <path d={ACTION_ICON[k] || ""} />
  </svg>
);

// One action as a Btn: icon + text, or (iconOnly, in tiles) a square icon button whose
// tooltip carries the label.
const renderAction = (a, measuring, iconOnly) => (
  <Btn key={a.key} sm v={a.v} onClick={a.onClick} busy={measuring ? false : a.busy} disabled={a.disabled}
       title={iconOnly ? `${a.label}${a.badge != null ? ` (${a.badge})` : ""} — ${a.title}` : a.title}
       style={iconOnly ? { width: `${TILE_BTN}px`, height: "28px", padding: 0, display: "inline-flex", alignItems: "center", justifyContent: "center" } : {}}>
    {iconOnly ? <ActIcon k={a.icon} size={15} /> : (
      <span style={{ display: "inline-flex", alignItems: "center", gap: "6px" }}>
        <ActIcon k={a.icon} />
        {a.label}
        {a.badge != null && <span style={{ opacity: 0.8 }}>{a.badge}</span>}
      </span>
    )}
  </Btn>
);

const overflowItems = (actions) => actions.map(a => a === null ? null : ({
  key: a.key, label: a.label, icon: <ActIcon k={a.icon} />, color: tintColor(a.v), badge: a.badge,
  busy: a.busy, disabled: a.disabled, title: a.title, onClick: a.onClick,
}));

// Buttons that fill their container and collapse into ⋮ from the right. The box is
// `width: 0; min-width: 100%` so it adds nothing to a table cell's intrinsic width — the
// ACTIONS cell (width: 100%) then gets exactly what the card has left, and that is what is
// measured. A hidden max-content copy gives each button's natural width.
const FitActions = ({ actions, label }) => {
  const boxRef = useRef(null);
  const measureRef = useRef(null);
  const [visible, setVisible] = useState(99);
  const sig = actions.map(a => `${a.key}:${a.label}:${a.badge ?? ""}`).join(",");
  useLayoutEffect(() => {
    const compute = () => {
      const b = boxRef.current, m = measureRef.current;
      if (!b || !m) return;
      const ws = [...m.children].map(n => n.offsetWidth);
      const k = fitButtons(ws, b.clientWidth - 2);
      setVisible(v => (v === k ? v : k));
    };
    compute();
    const ro = new ResizeObserver(compute);
    if (boxRef.current) ro.observe(boxRef.current);
    if (measureRef.current) ro.observe(measureRef.current);
    return () => ro.disconnect();
  }, [sig]);
  const shown = actions.slice(0, visible);
  const rest = actions.slice(visible);
  return (
    <div ref={boxRef} style={{ position: "relative", width: 0, minWidth: "100%", display: "flex", justifyContent: "flex-end", alignItems: "center", gap: "6px", overflow: "hidden" }}>
      <div ref={measureRef} aria-hidden="true" style={{ position: "absolute", left: 0, top: 0, width: "max-content", visibility: "hidden", pointerEvents: "none", display: "flex", gap: "6px" }}>
        {actions.map(a => <span key={a.key} style={{ display: "inline-flex", flexShrink: 0 }}>{renderAction(a, true)}</span>)}
      </div>
      {shown.map(a => <span key={a.key} style={{ display: "inline-flex", flexShrink: 0 }}>{renderAction(a, false)}</span>)}
      {rest.length > 0 && <ActionMenu label={label} outlined items={overflowItems(rest)} />}
    </div>
  );
};

// A container row's ACTIONS cell: it takes whatever width the other columns leave
// (FitActions measures it) and sticks to the right edge, so when the table is wider than
// the card and scrolls sideways the ⋮ stays on screen.
const ACTIONS_TD = { padding: "8px 10px", width: "100%", position: "sticky", right: 0, background: C.s1 };

// A small outlined button inside a table cell (ssl / domain after the domain name).
const CellBtn = ({ v, icon, onClick, busy, disabled, title, children }) => (
  <Btn sm v={v} onClick={onClick} busy={busy} disabled={disabled} title={title}
       style={{ padding: "1px 8px", fontSize: "11px", borderRadius: "7px", marginLeft: "7px", verticalAlign: "middle" }}>
    <span style={{ display: "inline-flex", alignItems: "center", gap: "4px" }}><ActIcon k={icon} size={11} />{children}</span>
  </Btn>
);

// ── Row cells (shared layout) ───────────────────────────────────────────────────
// `subdomainExtra` renders after the domain name (the row's ssl / domain buttons);
// `onStatus` makes the status a button (the last job's status & log).
const Cells = ({ label, info, subdomainExtra, onStatus, statusBusy }) => (
  <>
    <td style={{ padding: "9px 12px", fontFamily: C.ff, fontSize: "13px", color: C.blue, minWidth: "90px", whiteSpace: "nowrap" }}>{label}</td>
    <td style={{ padding: "9px 12px", fontFamily: C.ff, fontSize: "12px", whiteSpace: "nowrap" }}>
      {info.subdomain
        ? (info.proxy === "tcp"
            // A raw TCP endpoint (nginx stream, e.g. postgresql): no website to link to —
            // show host:port for each way in (shared SNI port and/or its own public port).
            ? <span style={{ color: C.muted }} title="TCP endpoint through nginx stream — connect with a database/TCP client, not a browser">
                {[info.sni_port, info.public_port].filter(Boolean).map(p => `${info.subdomain}:${p}`).join("  ·  ") || info.subdomain}
              </span>
            : <a href={`https://${info.subdomain}`} target="_blank" rel="noreferrer" style={{ color: C.muted, textDecoration: "none" }}>{info.subdomain}</a>)
        : <span style={{ color: C.dim }}>—</span>}
      {info.proxy === "tcp" && (
        <span style={{ color: C.blue, background: C.blueFill, border: `1px solid ${C.blueBd}`, fontSize: "10px", letterSpacing: "0.08em", padding: "1px 5px", borderRadius: "7px", marginLeft: "7px" }} title={info.sni_port ? `port ${info.sni_port}: TLS by hostname (SNI) — libpq 17+ with sslnegotiation=direct` : "raw TCP through nginx stream"}>tcp</span>
      )}
      {info.custom_domain && (
        <span style={{ color: C.blue, background: C.blueFill, border: `1px solid ${C.blueBd}`, fontSize: "10px", letterSpacing: "0.08em", padding: "1px 5px", borderRadius: "7px", marginLeft: "7px" }}>custom</span>
      )}
      {info.exposed === false && (
        <span style={{ color: C.dim, background: C.s3, border: `1px solid ${C.bd}`, fontSize: "10px", letterSpacing: "0.08em", padding: "1px 5px", borderRadius: "7px", marginLeft: "7px" }} title="No published TCP port — not behind nginx (background worker, host networking, UDP-only, or internal-only)">unproxied</span>
      )}
      {subdomainExtra}
    </td>
    <td style={{ padding: "9px 12px", fontFamily: C.ff, fontSize: "13px", color: C.txt, textAlign: "right", minWidth: "55px" }}>{info.local_port ?? "—"}</td>
    <td style={{ padding: "9px 12px", textAlign: "center", minWidth: "38px" }}>
      {info.exposed === false
        ? <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>—</span>
        : <span style={{ color: info.ssl_enabled ? C.green : C.dim, fontFamily: C.ff, fontSize: "13px" }}>{info.ssl_enabled ? "✓" : "✗"}</span>}
    </td>
    <td style={{ padding: "9px 12px", minWidth: "130px", whiteSpace: "nowrap" }}>
      {onStatus ? (
        <button onClick={onStatus} disabled={statusBusy} title="Show the last job's status & log"
                style={{ background: "transparent", border: `1px solid transparent`, borderRadius: "7px", padding: "1px 6px", margin: "-2px -7px", cursor: statusBusy ? "wait" : "pointer" }}
                onMouseEnter={e => { e.currentTarget.style.borderColor = C.bdB; }}
                onMouseLeave={e => { e.currentTarget.style.borderColor = "transparent"; }}>
          <Tag status={info.container_status} />
        </button>
      ) : <Tag status={info.container_status} />}
    </td>
  </>
);

// ── Container actions (shared by the list rows and the tile lines) ──────────────
// One container's actions, their state and their modals. `service` set = a compose
// service (exec / env / logs, plus domain); unset = a dockerfile project's container
// (exec / env / restart / logs / stop, plus ssl / domain and the last job's status).
// Returns { actions, cellActions, onStatus, statusBusy, modals }: `actions` are the
// ACTIONS buttons, `cellActions` the ssl / domain pair that sits after the domain name,
// `modals` the JSX to render anywhere (Modal portals itself to document.body).
// A guest token may restart, read logs/status and edit env; the rest 403 on the API, so
// they are not offered.
const useContainerActions = ({ project, info, service, token, role, onOperation, onRefresh, onRestart }) => {
  const [busy, setBusy] = useState({});
  const [modal, setModal] = useState(null); // null | {type, data?}
  const isAdmin = role !== "guest";
  const isRunning = info.container_status === "running";
  const exposed = info.exposed !== false;

  // Dockerfile project-level calls: status / ssl open a modal, the rest report to the card's log.
  const act = async (action) => {
    setBusy(b => ({ ...b, [action]: true }));
    try {
      const data = action === "status"
        ? await mkApi(token).get(`/projects/${project}/status`)
        : await mkApi(token).post(`/projects/${project}/${action}`);
      if (action === "status") setModal({ type: "status", data });
      else if (action === "ssl") setModal({ type: "ssl", data });
      else onOperation({ project, operation: data.operation || action, status: data.status, logs: data.logs || data.message || "" });
    } catch (e) {
      onOperation({ project, operation: action, status: "error", logs: e.message });
    } finally {
      setBusy(b => ({ ...b, [action]: false }));
    }
  };
  const open = (type) => () => setModal({ type });

  const actions = service ? [
    isAdmin && { key: "exec", label: "exec", icon: "exec", v: "amber", disabled: !isRunning, title: "Open a shell in this service's container", onClick: open("exec") },
    { key: "env", label: "env", icon: "env", v: "orange", badge: info.env_count > 0 ? info.env_count : null, title: "Edit this service's own environment variables (they override the shared ones)", onClick: open("env") },
    { key: "logs", label: "logs", icon: "logs", v: "grey", title: "Read this service's container output", onClick: open("logs") },
  ] : [
    isAdmin && { key: "exec", label: "exec", icon: "exec", v: "amber", disabled: !isRunning, title: "Open a shell in the container", onClick: open("exec") },
    { key: "env", label: "env", icon: "env", v: "orange", badge: info.env_count > 0 ? info.env_count : null, title: "Edit environment variables", onClick: open("env") },
    { key: "restart", label: "restart", icon: "restart", v: "dkorange", busy: busy.restart, title: "Recreate the container so env changes take effect (no rebuild)", onClick: () => act("restart") },
    { key: "logs", label: "logs", icon: "logs", v: "grey", title: "Read the container's own output", onClick: open("logs") },
    isAdmin && { key: "stop", label: "stop", icon: "stop", v: "danger", busy: busy.stop, disabled: !isRunning, title: "Stop the container", onClick: () => act("stop") },
  ];
  const cellActions = [
    isAdmin && exposed && !service && { key: "ssl", label: "ssl", icon: "ssl", v: "grey", busy: busy.ssl, title: "Issue/renew the SSL certificate", onClick: () => act("ssl") },
    isAdmin && exposed && { key: "domain", label: "domain", icon: "domain", v: "blue", title: "Set or clear a custom domain", onClick: open("domain") },
  ];
  const svcProps = service ? { service } : {};
  const close = () => setModal(null);
  const modals = (
    <>
      {modal?.type === "exec"   && <ExecTerminal token={token} project={project} {...svcProps} label={service ? `${project} → ${service}` : project} onClose={close} />}
      {modal?.type === "logs"   && <LogsModal token={token} project={project} {...svcProps} onClose={close} />}
      {modal?.type === "status" && <StatusModal data={modal.data} project={project} onClose={close} />}
      {modal?.type === "ssl"    && <SslModal data={modal.data} project={project} onClose={close} />}
      {modal?.type === "domain" && <DomainModal token={token} project={project} {...svcProps} info={info} onClose={close} onDone={onRefresh} />}
      {modal?.type === "env"    && <EnvModal token={token} project={project} {...svcProps} onClose={close} onRefresh={onRefresh}
                                             onRestart={service ? onRestart : () => act("restart")} />}
    </>
  );
  return {
    actions: actions.filter(Boolean), cellActions: cellActions.filter(Boolean),
    onStatus: service ? null : () => act("status"), statusBusy: busy.status, modals,
  };
};

// ── Container rows (list view) ──────────────────────────────────────────────────
// ContainerRow: a dockerfile project's one container. ServiceRow: one compose service
// (the stack's env / restart all / down all are on the card header).
const ContainerActionsRow = ({ label, ...props }) => {
  const { actions, cellActions, onStatus, statusBusy, modals } = useContainerActions(props);
  return (
    <>
      <tr style={{ borderBottom: `1px solid ${C.bd}` }}>
        <Cells label={label} info={props.info} onStatus={onStatus} statusBusy={statusBusy}
          subdomainExtra={cellActions.map(a => (
            <CellBtn key={a.key} v={a.v} icon={a.icon} onClick={a.onClick} busy={a.busy} title={a.title}>{a.label}</CellBtn>
          ))} />
        <td style={ACTIONS_TD}>
          <FitActions label={label} actions={actions} />
        </td>
      </tr>
      {modals}
    </>
  );
};
const ContainerRow = (props) => <ContainerActionsRow label={props.project} {...props} />;
const ServiceRow = (props) => <ContainerActionsRow label={props.info.name} service={props.info.name} {...props} />;

// ── Tile line (tile view): one container — status dot, name, domain, ⋮ ──────────
// The domain is cut with an ellipsis (full name in the tooltip); every container action,
// ssl / domain and the last job's status sit behind the line's ⋮.
const TileContainerLine = ({ label, ...props }) => {
  const { actions, cellActions, onStatus, statusBusy, modals } = useContainerActions(props);
  const info = props.info;
  const extra = [
    ...cellActions,
    onStatus && { key: "status", label: "last job status", icon: "status", v: "grey", busy: statusBusy, title: "Show the last job's status & log", onClick: onStatus },
  ].filter(Boolean);
  const tcp = info.proxy === "tcp" && info.subdomain
    ? [info.sni_port, info.public_port].filter(Boolean).map(p => `${info.subdomain}:${p}`).join(" · ") || info.subdomain
    : null;
  const ell = { overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap", minWidth: 0 };
  return (
    <div style={{ display: "flex", alignItems: "center", gap: "8px", padding: "6px 0", borderBottom: `1px solid ${C.bd}` }}>
      <span title={info.container_status} style={{ width: "8px", height: "8px", borderRadius: "999px", flexShrink: 0, background: SC[info.container_status] || C.muted }} />
      <div style={{ flex: 1, minWidth: 0, display: "flex", flexDirection: "column", gap: "1px" }}>
        {props.service && <span style={{ ...ell, color: C.blue, fontFamily: C.ff, fontSize: "12px" }}>{label}</span>}
        {info.subdomain ? (
          tcp
            ? <span title={tcp} style={{ ...ell, color: C.muted, fontFamily: C.ff, fontSize: "12px" }}>{tcp} <span style={{ color: C.blue }}>tcp</span></span>
            : <a href={`https://${info.subdomain}`} target="_blank" rel="noreferrer" title={info.subdomain}
                 style={{ ...ell, color: C.muted, fontFamily: C.ff, fontSize: "12px", textDecoration: "none" }}>{info.subdomain}</a>
        ) : (
          <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.06em" }}>
            {info.exposed === false ? "unproxied" : "—"}
          </span>
        )}
      </div>
      <ActionMenu label={label} outlined items={overflowItems([...actions, ...(extra.length ? [null, ...extra] : [])])} />
      {modals}
    </div>
  );
};

// ── Project card ──────────────────────────────────────────────────────────────
// `pane` is the project's own log — an InstallPane (a running deploy/install) or a LogPane
// (a stop/restart/restore job) — rendered *inside* the card so it reads as the card growing
// downward. Several cards can show one at the same time.
// How a project was last deployed (ProjectResponse.source) → its card pictogram. The order
// of the keys is also the "install way" sort order; a pending project (null) sorts last.
const SOURCE = {
  folder: { label: "installed from a folder upload", path: "M2 4.5A1.5 1.5 0 0 1 3.5 3h3l1.5 1.5h4.5A1.5 1.5 0 0 1 14 6v5.5a1.5 1.5 0 0 1-1.5 1.5h-9A1.5 1.5 0 0 1 2 11.5z" },
  git:    { label: "installed from git",            path: "M5 2.5v7M5 9.5a1.75 1.75 0 1 0 0 3.5 1.75 1.75 0 0 0 0-3.5zM11 6.5a1.75 1.75 0 1 0 0-3.5 1.75 1.75 0 0 0 0 3.5zM11 6.5c0 2.5-2 3-6 3.5" },
  image:  { label: "installed from a docker image", path: "M8 1.8 13.5 4.8v6.4L8 14.2 2.5 11.2V4.8zM2.5 4.8 8 7.8l5.5-3M8 7.8v6.4" },
  plugin: { label: "installed as a plugin",         path: "M3 5h2.5a1.5 1.5 0 1 1 3 0H11v2.5a1.5 1.5 0 1 1 0 3V13H3z" },
  // BACKUP_ICON's path (that const is defined further down)
  backup: { label: "deployed from a backup",        path: "M1.8 3h12.4v3H1.8zM2.8 6v6.5A1.5 1.5 0 0 0 4.3 14h7.4a1.5 1.5 0 0 0 1.5-1.5V6M6.3 8.8h3.4" },
};
const SOURCE_ORDER = Object.keys(SOURCE);

// The server stores naive UTC datetimes (datetime.utcnow) and sends them without an offset.
const utcDate = (iso) => new Date(/(Z|[+-]\d\d:?\d\d)$/.test(iso) ? iso : iso + "Z");

// A 16×16 stroke pictogram in a small tile — the project card's "how it was installed"
// mark, and the backups card's own mark.
const Pictogram = ({ path, label, color = C.muted }) => (
  <span title={label} style={{ display: "inline-flex", alignItems: "center", justifyContent: "center", width: "24px", height: "24px", borderRadius: "7px", background: C.s3, border: `1px solid ${C.bd}`, color, flexShrink: 0 }}>
    <svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.3" strokeLinecap="round" strokeLinejoin="round" aria-label={label}>
      <path d={path} />
    </svg>
  </span>
);

const SourceIcon = ({ source }) => {
  const s = SOURCE[source];
  return s ? <Pictogram path={s.path} label={s.label} /> : null;
};

// An archive box: lid, body and the label slot — the backups card's pictogram.
const BACKUP_ICON = "M1.8 3h12.4v3H1.8zM2.8 6v6.5A1.5 1.5 0 0 0 4.3 14h7.4a1.5 1.5 0 0 0 1.5-1.5V6M6.3 8.8h3.4";

// `onDragStart` (admin only) turns the header's ⠿ into a drag handle for manual ordering;
// Dashboard owns the reordering itself, the card only reports the grab.
// `view="tile"` draws the same card as a TILE_SIZE square for the tile view: same state,
// handlers and modals, only the layout differs (see the tile branch of the return).
// `hasLog` (tile view) marks a project whose log pane is drawn under the grid.
// An amber "⚠ data" chip when the server reports data at risk (ProjectResponse.warnings:
// no volume — lost on redeploy, not backed up; external volumes / host paths — not backed
// up). The messages are its tooltip.
const DataWarningChip = ({ warnings }) => {
  if (!warnings?.length) return null;
  return (
    <span title={warnings.map(w => "⚠ " + w.message).join("\n\n")}
      style={{ color: C.amber, background: C.amberFill, border: `1px solid ${C.amberBd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.08em", padding: "1px 7px", borderRadius: "7px", cursor: "help", whiteSpace: "nowrap" }}>⚠ data</span>
  );
};

// Confirms and starts a plugin update (POST /projects/{n}/plugin-update), which re-stages the
// plugin's files and runs an ordinary blue/green deploy; the log streams like a redeploy.
const PluginUpdateModal = ({ token, project, onClose, onStarted }) => {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const pl = project.plugin;
  const start = async () => {
    setBusy(true);
    setError("");
    try {
      const data = await mkApi(token).post(`/projects/${project.name}/plugin-update`);
      onStarted(data.ws_path);
    } catch (e) {
      setError(e.message);
      setBusy(false);
    }
  };
  const line = { color: C.txt, fontFamily: C.ff, fontSize: "13px", lineHeight: "1.6" };
  return (
    <Modal onClose={busy ? () => {} : onClose}>
      <ModalHeader title="UPDATE PLUGIN" color={C.amber} onClose={onClose} />
      <div style={{ ...line, marginBottom: "12px" }}>
        <b>{project.name}</b>: plugin <b>{pl.name}</b> {pl.version ? `v${pl.version}` : "(unknown version)"} → <b style={{ color: C.amber }}>v{pl.latest}</b>
      </div>
      <ul style={{ ...line, color: C.muted, fontSize: "12px", margin: "0 0 16px", paddingLeft: "18px" }}>
        <li>the plugin's files are staged again; its .env, secrets and credentials are kept</li>
        <li>a new version is built (images are pulled) while the current one keeps serving{project.deploy_mode === "compose" ? ", then the stack switches over in a few seconds" : ""}</li>
        <li>volumes are kept, so the data carries over; the previous version stays available to roll back</li>
      </ul>
      {error && <div style={{ color: C.red, fontFamily: C.ff, fontSize: "12px", whiteSpace: "pre-wrap", marginBottom: "14px" }}>{error}</div>}
      <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px" }}>
        <Btn v="ghost" onClick={onClose} disabled={busy}>cancel</Btn>
        <Btn v="green" onClick={start} busy={busy}>update to v{pl.latest}</Btn>
      </div>
    </Modal>
  );
};

const ProjectCard = ({ project, token, role, pane, dragging, onDragStart, onDragEnd,
                      onOperation, onRemoved, onRefresh, onDeploy, onStream, view = "list", hasLog }) => {
  const tile = view === "tile";
  const [confirm, setConfirm] = useState(false);
  const [removing, setRemoving] = useState(false);
  const [busy, setBusy] = useState({});
  const [uploadModal, setUploadModal] = useState(false);
  const [versionsModal, setVersionsModal] = useState(false);
  const [envModal, setEnvModal] = useState(false);
  const [backupModal, setBackupModal] = useState(false);
  const [cmdModal, setCmdModal] = useState(false);
  const [pluginModal, setPluginModal] = useState(false);
  const [volModal, setVolModal] = useState(null);      // null | {kind: "download"|"upload", volume}
  const [dropVolumes, setDropVolumes] = useState(true); // delete's checkbox — matches the API default
  const [dropBackups, setDropBackups] = useState(false); // kept by default: they outlive the project as a backup set
  const cardRef = useRef(null);                        // drag image: the whole card, not the ⠿
  const volumes = project.volumes || [];
  const isCompose = project.deploy_mode === "compose";
  const isPending = project.deploy_mode !== "compose" && project.deploy_mode !== "dockerfile";
  const isAdmin = role !== "guest";   // guests may redeploy/env/restart/versions/logs only
  // A git-backed project can be rebuilt from the origin the server recorded — the only
  // deploy a guest token has (uploads and POST /git/add are admin-only).
  const gitUrl = project.git_url;
  // Some running container ships /cmd.sh (label freeholdy.cmd) — admin only, like the API.
  const hasCommands = isAdmin && (project.container?.commands || (project.services || []).some(s => s.commands));

  const remove = async () => {
    setRemoving(true);
    try {
      // The server defaults to deleting volumes, so the flag is always explicit here —
      // what the checkbox shows is what gets sent.
      await mkApi(token).del(`/projects/${project.name}?delete_volumes=${dropVolumes}&delete_backups=${dropBackups}`);
      onRemoved(project.name);
    } catch (e) { alert(`Remove failed: ${e.message}`); }
    finally { setRemoving(false); setConfirm(false); }
  };

  // A volume restore runs as a job under the project's own key, so it reports through the
  // same LogPane polling as restart/down (compose stacks report on the compose endpoint).
  const onVolumeRestore = (data) => {
    onOperation({
      project: project.name, kind: isCompose ? "compose" : undefined,
      operation: data.operation || "volume_restore", status: data.status,
      logs: data.message || "",
    });
  };

  // Project-level docker compose down — streamed via the bottom LogPane. (build + up are
  // launched automatically by the upload/deploy flow.)
  const composeAct = async (action) => {
    setBusy(b => ({ ...b, [action]: true }));
    try {
      const data = await mkApi(token).post(`/projects/${project.name}/compose/${action}`);
      onOperation({ project: project.name, kind: "compose", operation: data.operation || `compose_${action}`, status: data.status, logs: data.logs || data.message || "" });
    } catch (e) {
      onOperation({ project: project.name, kind: "compose", operation: `compose_${action}`, status: "error", logs: e.message });
    } finally {
      setBusy(b => ({ ...b, [action]: false }));
    }
  };

  // Recreate the project's container(s) from the images they already run — how an edited
  // environment goes live. Compose stacks report on the compose status endpoint, so the
  // LogPane needs kind: "compose" for them.
  // Re-clone the stored git origin and cut a new version. Streams over the same deploy
  // WebSocket a rollback uses, so it hands the ws_path straight to the InstallPane.
  const redeploy = async () => {
    setBusy(b => ({ ...b, redeploy: true }));
    try {
      const data = await mkApi(token).post(`/projects/${project.name}/redeploy`);
      if (data.ws_path) onStream({ project: project.name, wsPath: data.ws_path });
    } catch (e) {
      onOperation({ project: project.name, operation: "redeploy", status: "error", logs: e.message });
    } finally {
      setBusy(b => ({ ...b, redeploy: false }));
    }
  };

  const restart = async () => {
    setBusy(b => ({ ...b, restart: true }));
    try {
      const data = await mkApi(token).post(`/projects/${project.name}/restart`);
      onOperation({
        project: project.name, kind: isCompose ? "compose" : undefined,
        operation: data.operation || "restart", status: data.status,
        logs: data.logs || data.message || "",
      });
    } catch (e) {
      onOperation({ project: project.name, kind: isCompose ? "compose" : undefined, operation: "restart", status: "error", logs: e.message });
    } finally {
      setBusy(b => ({ ...b, restart: false }));
    }
  };

  // ── Header actions: project-level only (container actions live on the rows), one
  // ordered list drawn as buttons and, when they don't fit, collapsed from the right into
  // a ⋮ menu (see the fit effect below). A plugin project gets a plugin button: its plugin
  // version, disabled while that is the catalog's latest, an update when it is not.
  const installedWith = project.source === "plugin" && project.freeholdy_version;
  const plugin = project.plugin;
  const pluginVer = plugin ? (plugin.version ? `v${plugin.version}` : "v?") : "";
  const actions = [
    hasCommands && { key: "manage", label: "manage", icon: "manage", v: "blue",
      title: "Manage what lives inside this plugin — users, databases, tokens, credentials (its /cmd.sh)",
      onClick: () => setCmdModal(true) },
    gitUrl && { key: "redeploy", label: "redeploy", icon: "redeploy", v: "green", busy: busy.redeploy,
      title: `Re-clone ${gitUrl}${project.git_branch ? ` (${project.git_branch})` : ""} and deploy a new version`,
      onClick: redeploy },
    isAdmin && plugin && !isPending && (plugin.update_available
      ? { key: "plugin", label: `update plugin → v${plugin.latest}`, icon: "plugin", v: "amber",
          title: `${plugin.name} ${pluginVer} → v${plugin.latest}: re-stage the plugin and deploy a new version (volumes, env and secrets are kept)`,
          onClick: () => setPluginModal(true) }
      : { key: "plugin", label: `plugin · ${pluginVer}`, icon: "plugin", v: "grey", disabled: true,
          title: plugin.latest ? `${plugin.name} ${pluginVer} — the latest version` : `${plugin.name} ${pluginVer} — no longer in the plugin catalog` }),
    isAdmin && { key: "deploy", label: isPending ? "upload" : "deploy", icon: "deploy", v: "dkgreen",
      title: "Upload files, a folder or a docker image archive — auto-detects Dockerfile / docker-compose.yml, provisions, and deploys",
      onClick: () => setUploadModal(true) },
    !isPending && { key: "versions", label: "versions", icon: "versions", v: "magenta",
      title: `View versions, roll back, set backup limit${installedWith ? ` — installed with freeholdy v${installedWith}` : ""}`,
      onClick: () => setVersionsModal(true) },
    !isPending && { key: "backup", label: "backup", icon: "backup", v: "yellow",
      title: isAdmin ? "Back up this project, restore from an archive, schedule automatic backups"
                     : "Back up this project, download or restore an archive",
      onClick: () => setBackupModal(true) },
    isCompose && { key: "env", label: "env", icon: "env", v: "orange",
      title: "Edit the environment variables shared by every service", onClick: () => setEnvModal(true) },
    isCompose && { key: "restart", label: "restart all", icon: "restart", v: "dkorange", busy: busy.restart,
      title: "Recreate the stack's containers so env changes take effect (no rebuild)", onClick: restart },
    isCompose && isAdmin && { key: "down", label: "down all", icon: "down", v: "danger", busy: busy.down,
      title: "docker compose down — stop and remove every container of the stack", onClick: () => composeAct("down") },
    isAdmin && { key: "remove", label: "remove", icon: "remove", v: "dkred", busy: removing,
      title: "Delete this project", onClick: () => setConfirm(true) },
  ].filter(Boolean);

  // The meta text after the name. It is the first thing to go when the header is too
  // narrow; it then shows in a popover on hover over the project name.
  const typeText = isCompose ? `${project.services?.length ?? 0} service${project.services?.length !== 1 ? "s" : ""}` : isPending ? "awaiting upload" : "container";
  const metaStyle = { color: C.dim, fontFamily: C.ff, fontSize: "12px", whiteSpace: "nowrap" };
  const metaEls = (
    <>
      <span style={metaStyle}>{typeText}</span>
      {project.created_at && (
        <span style={metaStyle}>created {utcDate(project.created_at).toLocaleDateString()}</span>
      )}
      {project.last_deployed_at && (
        <span title={utcDate(project.last_deployed_at).toLocaleString()} style={metaStyle}>
          deployed {utcDate(project.last_deployed_at).toLocaleDateString()}
        </span>
      )}
      {gitUrl && (
        <span title={gitUrl} style={{ ...metaStyle, maxWidth: "320px", overflow: "hidden", textOverflow: "ellipsis" }}>
          ⑂ {gitUrl.replace(/^https?:\/\//, "")}{project.git_branch ? ` · ${project.git_branch}` : ""}
        </span>
      )}
    </>
  );

  // Fit: a hidden copy of the meta text and of every button is measured; the header then
  // shows everything, or drops the meta, or also keeps only the first k buttons + ⋮.
  const headerRef = useRef(null);
  const essRef = useRef(null);
  const measureRef = useRef(null);
  const [fit, setFit] = useState({ metaHidden: false, visible: 99 });
  const [nameRect, setNameRect] = useState(null);   // hover popover anchor
  const actionSig = actions.map(a => `${a.key}:${a.label}:${a.badge ?? ""}`).join(",");
  useLayoutEffect(() => {
    const compute = () => {
      const h = headerRef.current, m = measureRef.current, e = essRef.current;
      if (!h || !m || !e) return;
      const cs = getComputedStyle(h);
      const avail = h.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight) - 4;
      const ess = e.offsetWidth;
      const meta = m.querySelector("[data-meta]")?.offsetWidth || 0;
      const ws = [...m.querySelectorAll("[data-btn]")].map(n => n.offsetWidth);
      const all = ws.length ? ws.reduce((s, w) => s + w, 0) + 6 * (ws.length - 1) : 0;
      const LR = 10;
      const next = ess + (meta ? 10 + meta : 0) + LR + all <= avail
        ? { metaHidden: false, visible: ws.length }
        : { metaHidden: true, visible: fitButtons(ws, avail - ess - LR) };
      setFit(f => (f.metaHidden === next.metaHidden && f.visible === next.visible ? f : next));
    };
    compute();
    const ro = new ResizeObserver(compute);
    if (headerRef.current) ro.observe(headerRef.current);
    if (measureRef.current) ro.observe(measureRef.current);   // web fonts landing change widths
    return () => ro.disconnect();
  }, [actionSig, typeText, project.created_at, project.last_deployed_at, gitUrl, project.git_branch,
      project.node, project.warnings?.length, isPending, isCompose, !!onDragStart]);
  const shown = actions.slice(0, fit.visible);
  const overflow = actions.slice(fit.visible);
  // The popover only exists while the meta is hidden; drop a stale anchor when it returns.
  // A tile never shows the meta text inline, so its name always offers the popover.
  const metaPopover = tile || fit.metaHidden;
  useEffect(() => { if (!metaPopover) setNameRect(null); }, [metaPopover]);
  const nameHover = {
    onMouseEnter: e => { if (metaPopover) setNameRect(e.currentTarget.getBoundingClientRect()); },
    onMouseLeave: () => setNameRect(null),
  };
  useEffect(() => {   // a fixed popover would float away from the name on scroll
    if (!nameRect) return;
    const close = () => setNameRect(null);
    window.addEventListener("scroll", close, true);
    return () => window.removeEventListener("scroll", close, true);
  }, [nameRect]);

  const TH = ({ children, right, center, sticky }) => (
    <th style={{ padding: "6px 12px", textAlign: right ? "right" : center ? "center" : "left", color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", fontWeight: 400, whiteSpace: "nowrap",
                 ...(sticky ? { position: "sticky", right: 0, background: C.s1 } : {}) }}>
      {children}
    </th>
  );

  // One volume's ⋮, shared by the list's volume table and the tile's volume lines.
  const volumeItems = (v) => [
    { key: "download", icon: <ActIcon k="download" />, label: "download", color: C.blue, disabled: !v.exists,
      title: "Archive this volume as a tar and download it",
      onClick: () => setVolModal({ kind: "download", volume: v }) },
    isAdmin && { key: "upload", icon: <ActIcon k="upload" />, label: "upload", color: C.red, disabled: !v.exists,
      title: "Replace this volume's contents with a tar archive",
      onClick: () => setVolModal({ kind: "upload", volume: v }) },
  ];
  const chipStyle = (color, fill, bd) => ({ color, background: fill, border: `1px solid ${bd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.06em", padding: "1px 6px", borderRadius: "7px", whiteSpace: "nowrap", flexShrink: 0 });

  // ── Tile view: a TILE_SIZE square — pictogram + name, one line per container (domain + ⋮),
  // and every project action as a colored icon at the bottom. Nothing collapses here.
  const tileCard = tile && (
    <div ref={cardRef} style={{ width: "100%", height: TILE_SIZE, boxSizing: "border-box", background: C.s1, border: `1px solid ${dragging ? C.money : C.bd}`, borderRadius: "14px", overflow: "hidden", boxShadow: C.shadow, opacity: dragging ? 0.6 : 1, display: "flex", flexDirection: "column" }}>
      <div style={{ display: "flex", alignItems: "center", gap: "8px", padding: "10px 12px", background: C.s2, borderBottom: `1px solid ${C.bd}`, minWidth: 0 }}>
        {onDragStart && (
          <span draggable title="drag to reorder"
                onDragStart={e => onDragStart(e, cardRef.current)} onDragEnd={onDragEnd}
                style={{ color: C.dim, fontSize: "15px", lineHeight: 1, cursor: "grab", userSelect: "none", padding: "0 2px", flexShrink: 0 }}>⠿</span>
        )}
        <SourceIcon source={project.source} />
        <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "16px", fontWeight: 600, cursor: "help", overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap", minWidth: 0 }}
              {...nameHover}>{project.name}</span>
        <span style={{ flex: 1 }} />
        {hasLog && (
          <button onClick={() => document.getElementById(`fh-pane-${project.name}`)?.scrollIntoView({ behavior: "smooth", block: "start" })}
                  title="This project has a live log under the tiles — click to scroll to it"
                  className="fh-pulse" style={{ ...chipStyle(C.money, C.moneyFill, C.moneyBd), cursor: "pointer" }}>● log</button>
        )}
        {project.node && <span title={`Runs on node ${project.node} (proxied over WireGuard)`} style={chipStyle(C.purple, C.purpleFill, C.purpleBd)}>🖧 {project.node}</span>}
        <DataWarningChip warnings={project.warnings} />
        {isCompose && <span style={chipStyle(C.blue, C.blueFill, C.blueBd)}>compose</span>}
        {isPending && <span style={chipStyle(C.amber, C.amberFill, C.amberBd)}>pending</span>}
      </div>
      <div style={{ flex: 1, overflowY: "auto", padding: "4px 12px", minHeight: 0 }}>
        {isPending ? (
          <div style={{ padding: "14px 0", color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>awaiting upload — use <span style={{ color: C.txt }}>upload</span> below</div>
        ) : isCompose ? (
          (project.services || []).length === 0
            ? <div style={{ padding: "14px 0", color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>no services recorded — deploy again</div>
            : project.services.map(s => (
                <TileContainerLine key={s.name} label={s.name} service={s.name} project={project.name} info={s}
                                   token={token} role={role} onOperation={onOperation} onRefresh={onRefresh} onRestart={restart} />
              ))
        ) : project.container ? (
          <TileContainerLine label={project.name} project={project.name} info={project.container}
                             token={token} role={role} onOperation={onOperation} onRefresh={onRefresh} />
        ) : null}
        {volumes.length > 0 && (
          <div style={{ marginTop: "6px", paddingTop: "6px", borderTop: `1px solid ${C.bd}` }}>
            <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", padding: "2px 0" }}>VOLUMES</div>
            {volumes.map(v => (
              <div key={v.name} title={`${v.name} · ${fmtSize(v.size_bytes, v.size_status)}${(v.services || []).length ? ` · mounted by ${v.services.join(", ")}` : ""}`}
                   style={{ display: "flex", alignItems: "center", gap: "7px", padding: "5px 0", borderBottom: `1px solid ${C.bd}`, minWidth: 0 }}>
                <span style={{ color: C.purple, display: "inline-flex", flexShrink: 0 }}><ActIcon k="volume" size={13} /></span>
                <span style={{ color: C.purple, fontFamily: C.ff, fontSize: "12px", overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap", minWidth: 0 }}>{v.label}</span>
                {v.external && <span style={{ ...chipStyle(C.amber, C.amberFill, C.amberBd), fontSize: "10px" }}>external</span>}
                {!v.exists && <span style={{ ...chipStyle(C.dim, C.s3, C.bd), fontSize: "10px" }}>not created</span>}
                <span style={{ flex: 1 }} />
                <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", whiteSpace: "nowrap", flexShrink: 0 }}>{fmtSize(v.size_bytes, v.size_status)}</span>
                <ActionMenu label={v.label} outlined items={volumeItems(v)} />
              </div>
            ))}
          </div>
        )}
      </div>
      <div style={{ display: "flex", flexWrap: "wrap", gap: `${TILE_GAP}px`, padding: `10px ${TILE_PAD}px`, borderTop: `1px solid ${C.bd}`, background: C.s2 }}>
        {actions.map(a => renderAction(a, false, true))}
      </div>
    </div>
  );

  return (
    <>
      {tile ? tileCard : (
      <div ref={cardRef} style={{ background: C.s1, border: `1px solid ${dragging ? C.money : C.bd}`, borderRadius: "14px", marginBottom: "10px", overflow: "hidden", boxShadow: C.shadow, opacity: dragging ? 0.6 : 1 }}>
        <div ref={headerRef} style={{ position: "relative", display: "flex", alignItems: "center", justifyContent: "space-between", gap: "10px", padding: "10px 14px", background: C.s2, borderBottom: `1px solid ${C.bd}` }}>
          {/* Hidden measuring copy of the meta text and every button (see the fit effect). */}
          <div ref={measureRef} aria-hidden="true" style={{ position: "absolute", left: 0, top: 0, width: "max-content", visibility: "hidden", pointerEvents: "none", display: "flex", alignItems: "center", gap: "6px" }}>
            <div data-meta style={{ display: "flex", alignItems: "center", gap: "10px" }}>{metaEls}</div>
            {actions.map(a => <span key={a.key} data-btn style={{ display: "inline-flex", flexShrink: 0 }}>{renderAction(a, true)}</span>)}
          </div>
          <div style={{ display: "flex", alignItems: "center", gap: "10px", minWidth: 0 }}>
          <div ref={essRef} style={{ display: "flex", alignItems: "center", gap: "10px", flexShrink: 0 }}>
            {onDragStart && (
              <span draggable title="drag to reorder"
                    onDragStart={e => onDragStart(e, cardRef.current)} onDragEnd={onDragEnd}
                    style={{ color: C.dim, fontSize: "15px", lineHeight: 1, cursor: "grab", userSelect: "none", padding: "0 2px" }}>⠿</span>
            )}
            <SourceIcon source={project.source} />
            <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "16px", fontWeight: 600, cursor: metaPopover ? "help" : undefined }}
                  {...nameHover}>{project.name}</span>
            {project.node && (
              <span title={`Runs on node ${project.node} (proxied over WireGuard)`}
                style={{ color: C.purple, background: C.purpleFill, border: `1px solid ${C.purpleBd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.08em", padding: "1px 7px", borderRadius: "7px" }}>🖧 {project.node}</span>
            )}
            <DataWarningChip warnings={project.warnings} />
            {isCompose && (
              <span style={{ color: C.blue, background: C.blueFill, border: `1px solid ${C.blueBd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.08em", padding: "1px 7px", borderRadius: "7px" }}>compose</span>
            )}
            {isPending && (
              <span style={{ color: C.amber, background: C.amberFill, border: `1px solid ${C.amberBd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.08em", padding: "1px 7px", borderRadius: "7px" }}>pending</span>
            )}
          </div>
            {!fit.metaHidden && metaEls}
          </div>
          <div style={{ display: "flex", alignItems: "center", gap: "6px", flexShrink: 0 }}>
            {shown.map(a => renderAction(a, false))}
            {overflow.length > 0 && (
              <ActionMenu label={project.name} outlined items={overflowItems(overflow)} />
            )}
          </div>
        </div>

        {isPending ? (
          <div style={{ padding: "18px", textAlign: "center", color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>
            awaiting upload — use <span style={{ color: C.txt }}>upload</span> to add a Dockerfile or docker-compose.yml
          </div>
        ) : isCompose && (project.services || []).length === 0 ? (
          <div style={{ padding: "18px", textAlign: "center", color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>
            no services recorded — <span style={{ color: C.txt }}>deploy</span> again to register this project's containers
          </div>
        ) : (
        <div style={{ overflowX: "auto" }}>
          <table style={{ width: "100%", borderCollapse: "collapse" }}>
            <thead>
              <tr style={{ borderBottom: `1px solid ${C.bd}` }}>
                <TH>{isCompose ? "SERVICE" : "CONTAINER"}</TH><TH>SUBDOMAIN</TH><TH right>PORT</TH><TH center>SSL</TH><TH>STATUS</TH><TH right sticky>ACTIONS</TH>
              </tr>
            </thead>
            <tbody>
              {isCompose
                ? (project.services || []).map(s => <ServiceRow key={s.name} project={project.name} info={s} token={token} role={role} onOperation={onOperation} onRefresh={onRefresh} onRestart={restart} />)
                : (project.container
                    ? <ContainerRow project={project.name} info={project.container} token={token} role={role} onOperation={onOperation} onRefresh={onRefresh} />
                    : null)}
            </tbody>
          </table>
        </div>
        )}

        {/* Volumes get their own block under the containers: they are the project's data,
            not one of its endpoints, and they outlive every container above. */}
        {volumes.length > 0 && (
          <div style={{ borderTop: `1px solid ${C.bd}`, overflowX: "auto" }}>
            <table style={{ width: "100%", borderCollapse: "collapse" }}>
              <thead>
                <tr style={{ borderBottom: `1px solid ${C.bd}` }}>
                  <TH>VOLUME</TH><TH>DOCKER NAME</TH><TH right>SIZE</TH><TH>MOUNTED BY</TH><TH>BACKED UP TO</TH><TH center>ACTIONS</TH>
                </tr>
              </thead>
              <tbody>
                {volumes.map(v => (
                  <tr key={v.name} style={{ borderBottom: `1px solid ${C.bd}` }}>
                    <td style={{ padding: "9px 12px", fontFamily: C.ff, fontSize: "13px", color: C.purple, minWidth: "90px" }}>
                      ▤ {v.label}
                      {v.external && (
                        <span title="Declared external — freeholdy never deletes it"
                              style={{ color: C.amber, background: C.amberFill, border: `1px solid ${C.amberBd}`, fontSize: "10px", letterSpacing: "0.08em", padding: "1px 5px", borderRadius: "7px", marginLeft: "7px" }}>external</span>
                      )}
                      {!v.exists && (
                        <span title="Declared in the compose file but not created yet — deploy the project"
                              style={{ color: C.dim, background: C.s3, border: `1px solid ${C.bd}`, fontSize: "10px", letterSpacing: "0.08em", padding: "1px 5px", borderRadius: "7px", marginLeft: "7px" }}>not created</span>
                      )}
                    </td>
                    <td style={{ padding: "9px 12px", fontFamily: C.mono, fontSize: "12px", color: C.muted }}>{v.name}</td>
                    <td style={{ padding: "9px 12px", fontFamily: C.ff, fontSize: "13px", color: C.txt, textAlign: "right", minWidth: "70px" }}
                        title={v.size_status === "pending" ? "measuring in the background — refresh to see it" : ""}>
                      {fmtSize(v.size_bytes, v.size_status)}
                    </td>
                    <td style={{ padding: "9px 12px", fontFamily: C.ff, fontSize: "12px", color: C.dim }}>
                      {(v.services || []).join(", ") || "—"}
                    </td>
                    <td style={{ padding: "9px 12px", fontFamily: C.ff, fontSize: "12px", whiteSpace: "nowrap" }}>
                      <VolumeBackupCell backup={project.backup} />
                    </td>
                    <td style={{ padding: "8px 10px", width: "1px", textAlign: "center", whiteSpace: "nowrap" }}>
                      <ActionMenu label={v.label} items={volumeItems(v)} />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}

        {/* This project's live log, if it has one — the card simply gets taller. */}
        {pane}
      </div>
      )}

      {/* The meta text (type, created, deployed, git origin), on hover over the project
          name — whenever it isn't shown inline. Portaled and fixed like ActionMenu's panel,
          so neither the card's overflow nor a stacking context hides it. */}
      {nameRect && metaPopover && createPortal(
        <div style={{
          position: "fixed", top: nameRect.bottom + 6, left: Math.max(8, nameRect.left), zIndex: FLOAT_Z,
          background: C.s2, border: `1px solid ${C.bdB}`, borderRadius: "10px", padding: "8px 11px",
          boxShadow: "0 18px 48px rgba(0,0,0,.55)", display: "flex", flexDirection: "column", gap: "4px",
          maxWidth: "360px", pointerEvents: "none",
        }}>
          {metaEls}
        </div>,
        document.body,
      )}

      {uploadModal &&<UploadModal token={token} project={project.name} onClose={() => setUploadModal(false)} onUploaded={() => onRefresh && onRefresh()} onDeploy={onDeploy} />}
      {versionsModal && <VersionsModal token={token} project={project.name} role={role} onClose={() => setVersionsModal(false)} onStream={onStream} onRefresh={onRefresh} />}
      {envModal && <EnvModal token={token} project={project.name} compose onClose={() => setEnvModal(false)} onRefresh={onRefresh} onRestart={restart} />}
      {cmdModal && <CommandsModal token={token} project={project.name} onClose={() => setCmdModal(false)} />}
      {backupModal && (
        <BackupModal token={token} scope={project.name} role={role} onStream={onStream}
                     onClose={() => { setBackupModal(false); onRefresh && onRefresh(); }} />
      )}
      {volModal?.kind === "download" && (
        <VolumeDownloadModal token={token} project={project.name} volume={volModal.volume}
                             onClose={() => setVolModal(null)} />
      )}
      {volModal?.kind === "upload" && (
        <VolumeUploadModal token={token} project={project.name} volume={volModal.volume}
                           onClose={() => setVolModal(null)} onRestore={onVolumeRestore} />
      )}
      {pluginModal && (
        <PluginUpdateModal token={token} project={project} onClose={() => setPluginModal(false)}
                           onStarted={(wsPath) => { setPluginModal(false); onStream({ project: project.name, wsPath }); onRefresh?.(); }} />
      )}
      {confirm && (
        <ConfirmModal
          message={`Delete "${project.name}"? This stops containers, removes images and nginx config.`}
          onConfirm={remove} onCancel={() => setConfirm(false)} loading={removing}
          extra={(volumes.length > 0 || (project.backup?.count || 0) > 0) && (
            <div style={{ marginBottom: "18px", display: "grid", gap: "12px" }}>
              {(project.backup?.count || 0) > 0 && (
              <label style={{ display: "flex", alignItems: "flex-start", gap: "9px", cursor: "pointer" }}>
                <input type="checkbox" checked={dropBackups} disabled={removing}
                       onChange={e => setDropBackups(e.target.checked)}
                       style={{ marginTop: "3px", accentColor: C.red }} />
                <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", lineHeight: "1.6" }}>
                  delete its {project.backup.count} backup{project.backup.count !== 1 ? "s" : ""} too
                  <div style={{ color: dropBackups ? C.red : C.muted, fontSize: "12px", marginTop: "4px" }}>
                    {dropBackups
                      ? "every archive goes, here and at its destination"
                      : "kept as a backup set of the deleted project; a new project can be deployed from it"}
                  </div>
                </span>
              </label>
              )}
              {volumes.length > 0 && (
              <label style={{ display: "flex", alignItems: "flex-start", gap: "9px", cursor: "pointer" }}>
                <input type="checkbox" checked={dropVolumes} disabled={removing}
                       onChange={e => setDropVolumes(e.target.checked)}
                       style={{ marginTop: "3px", accentColor: C.red }} />
                <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", lineHeight: "1.6" }}>
                  delete this project's {volumes.length} volume{volumes.length !== 1 ? "s" : ""} too
                  <div style={{ color: C.dim, fontSize: "12px", marginTop: "4px" }}>
                    {volumes.map(v => `${v.name} (${fmtSize(v.size_bytes, v.size_status)})`).join(", ")}
                  </div>
                  <div style={{ color: dropVolumes ? C.red : C.muted, fontSize: "12px", marginTop: "4px" }}>
                    {dropVolumes
                      ? "the data in them is gone for good — download a tar first if you may want it"
                      : "kept on disk; a project deployed under this name again picks them back up"}
                  </div>
                </span>
              </label>
              )}
            </div>
          )}
        />
      )}
    </>
  );
};

// ── Backups on the projects page ──────────────────────────────────────────────
// `project.backup` (ProjectResponse.backup) carries the newest archives for every token and
// the automatic-backup policy (`config`) for an admin only — a guest's is null, the same rule
// as GET /backup-config. Volumes are backed up all together or not at all, so one summary
// answers for every row of the volume table.
const autoBackupOn = (cfg) => !!cfg && cfg.enabled && (!!cfg.schedule_cron || cfg.on_deploy);
const cronLabel = (cfg) => {
  const parts = [];
  if (cfg.schedule_cron) {
    const preset = CRON_PRESETS.find(([, expr]) => expr === cfg.schedule_cron);
    parts.push(preset ? preset[0] : cfg.schedule_cron);
  }
  if (cfg.on_deploy) parts.push("on deploy");
  return parts.join(" + ");
};
const targetLabel = (t) => !t ? "this server" : t.startsWith("node:") ? `🖧 ${t.slice(5)}` : t;
// The node a backup destination names ("node:box1" → "box1"); anything else — local, or an
// rsync/ftp target from the server's .env — counts as the main machine (null).
const nodeOfTarget = (t) => (t && t.startsWith("node:") ? t.slice(5) : null);
// Every place a scope's archives go: home first (where they are built), then the extra
// copy locations. An older server sends only target_name.
const cfgLocations = (cfg) => !cfg ? [] : [cfg.home || "main", ...(cfg.targets || (cfg.target_name ? [cfg.target_name] : []))]
  .filter((t, i, a) => t && a.indexOf(t) === i);
// "this server + 🖧 box1", for chips and cells.
const locationsLabel = (locs) => locs.map(targetLabel).join(" + ") || "this server";
// Which machine holds a project's backups: the first node among where the newest archive's
// copies are, or — before the first one — among where the config sends them.
const backupMachine = (b) => {
  const locs = b?.last_at ? (b.last_locations || [b.last_target]) : cfgLocations(b?.config);
  return locs.map(nodeOfTarget).find(Boolean) || null;
};
// A manual-order entry's key: `project:{name}` or `backup:{name}`.
const seqKey = (e) => `${e.kind}:${e.p.name}`;
// Move key `from` before or after key `to` in a manual sequence; the same array back when
// nothing changes. `units`: a project and the backups entry right after it move together
// (the list view, where the backups card is drawn inside its project's).
const moveInSeq = (seq, from, to, after, units) => {
  const keys = seq.map(seqKey);
  const pairs = (list, i) => units && list[i]?.kind === "project" && list[i + 1]?.kind === "backup" && list[i + 1].p.name === list[i].p.name;
  const fi = keys.indexOf(from);
  if (fi < 0) return seq;
  const n = pairs(seq, fi) ? 2 : 1;
  const moving = seq.slice(fi, fi + n);
  const rest = seq.slice(0, fi).concat(seq.slice(fi + n));
  let ti = rest.map(seqKey).indexOf(to);
  if (ti < 0) return seq;
  if (after) ti += pairs(rest, ti) ? 2 : 1;
  const next = rest.slice(0, ti).concat(moving, rest.slice(ti));
  return next.map(seqKey).join("\u0000") === keys.join("\u0000") ? seq : next;
};
const hasBackupCard = (p) => !!(p.backup?.last_at || autoBackupOn(p.backup?.config));
const fmtWhen = (iso) => iso ? utcDate(iso).toLocaleString([], { dateStyle: "medium", timeStyle: "short" }) : "";

const VolumeBackupCell = ({ backup }) => {
  const b = backup || {};
  const cfg = b.config;
  if (autoBackupOn(cfg) && cfg.include_volumes) return (
    <div style={{ lineHeight: 1.5 }}>
      <span style={{ color: cfgLocations(cfg).some(nodeOfTarget) ? C.purple : C.txt }}>{locationsLabel(cfgLocations(cfg))}</span>
      <span style={{ color: C.dim }}> · {cronLabel(cfg)}</span>
      <div style={{ color: b.last_volumes_at ? C.muted : C.dim }}>
        {b.last_volumes_at ? `last ${fmtWhen(b.last_volumes_at)}` : "not run yet"}
      </div>
    </div>
  );
  if (b.last_volumes_at) return (
    <span style={{ color: C.dim }} title="no automatic backup of the volumes is configured">
      {cfg === null || cfg === undefined ? "" : "manual · "}last {fmtWhen(b.last_volumes_at)}
    </span>
  );
  return <span style={{ color: C.dim }}>—</span>;
};

// A project's backups, drawn as a card of their own right under the project's card.
// `view="tile"` draws it as a TILE_SIZE square for the tile view (same state and modal).
// In tiles, `onDragStart` (manual sort, admin) adds a ⠿ handle: a backups tile has its own
// place in the manual order (`backup_display_order`).
const BackupCard = ({ project, token, role, onStream, onRefresh, view = "list", dragging, onDragStart, onDragEnd }) => {
  const tileRef = useRef(null);
  const b = project.backup || {};
  const cfg = b.config;
  const [rows, setRows] = useState(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [modal, setModal] = useState(false);
  const alive = useRef(true);
  // Set on (re)mount too: StrictMode runs the cleanup once before the real mount.
  useEffect(() => { alive.current = true; return () => { alive.current = false; }; }, []);

  const load = useCallback(async () => {
    try {
      const d = await mkApi(token).get(backupPath(project.name));
      if (alive.current) { setRows(d.backups || []); setErr(""); }
      return d.backups || [];
    } catch (e) { if (alive.current) setErr(e.message); return null; }
  }, [token, project.name]);
  // The summary changes whenever an archive is added or removed — that is the cue to refetch.
  useEffect(() => { load(); }, [load, b.last_at, b.count]);

  const backupNow = async () => {
    setBusy(true); setErr("");
    try {
      const d = await mkApi(token).post(backupPath(project.name),
                                        { include_volumes: cfg ? cfg.include_volumes : true });
      if (d.ws_path) onStream({ project: project.name, wsPath: d.ws_path });
      for (let i = 0; i < 900 && alive.current; i++) {
        await new Promise(r => setTimeout(r, 1000));
        const list = await load();
        if (list && !list.some(x => x.status === "creating")) break;
      }
      onRefresh && onRefresh();
    } catch (e) { setErr(e.message); }
    finally { if (alive.current) setBusy(false); }
  };

  // Save one archive on the client machine (save dialog where the browser has one).
  // One at a time: the other save buttons are disabled while a transfer runs.
  const [transfer, setTransfer] = useState(null);   // null | {id, name, done, total}
  const save = async (r) => {
    setErr("");
    setTransfer({ id: r.id, name: r.filename, done: 0, total: r.size_bytes || 0 });
    try {
      await saveArchive(mkApi(token), backupPath(project.name, String(r.id), "download"), r,
                        p => { if (alive.current) setTransfer(t => t && ({ ...t, ...p })); });
    } catch (e) { if (alive.current) setErr(e.message); }
    finally { if (alive.current) setTransfer(null); }
  };
  const saveTitle = (r) => r.status !== "ok" ? `This archive is ${r.status} — nothing to save`
    : r.local_present === false ? "Save this archive on this computer — read from the node that holds it"
    : "Save this archive on this computer";
  const pct = transfer && transfer.total ? `${Math.floor(transfer.done * 100 / transfer.total)}%` : "…";
  const transferLine = transfer && (
    <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>
      saving {transfer.name} · {fmtSize(transfer.done)}{transfer.total ? ` / ${fmtSize(transfer.total)}` : ""}
    </span>
  );

  const shown = (rows || []).slice(0, 5);
  const more = (rows || []).length - shown.length;
  const td = { padding: "7px 12px", fontFamily: C.ff, fontSize: "12px", color: C.txt, whiteSpace: "nowrap" };
  const TH = ({ children }) => (
    <th style={{ padding: "6px 12px", textAlign: "left", color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", fontWeight: 400, whiteSpace: "nowrap" }}>{children}</th>
  );
  const chip = (text, col, fill, bd, title) => (
    <span title={title} style={{ color: col, background: fill, border: `1px solid ${bd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.06em", padding: "1px 7px", borderRadius: "7px" }}>{text}</span>
  );
  const backupModal = modal && (
    <BackupModal token={token} scope={project.name} role={role} onStream={onStream}
                 onClose={() => { setModal(false); load(); onRefresh && onRefresh(); }} />
  );

  const cardActions = [
    { key: "now", label: "back up now", icon: "backup", v: "green", busy, title: "Take a backup of this project now", onClick: backupNow },
    { key: "open", label: "open", icon: "open", v: "grey",
      title: role !== "guest" ? "All archives, restore, schedule and destination" : "All archives, download and restore",
      onClick: () => setModal(true) },
  ];

  // ── Tile view: the same summary in a TILE_SIZE square, the newest archives as compact
  // lines, and the two actions as icons.
  if (view === "tile") {
    const ell = { overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" };
    const meta = { color: C.dim, fontFamily: C.ff, fontSize: "12px" };
    return (
      <>
        <div ref={tileRef} style={{ width: "100%", height: TILE_SIZE, boxSizing: "border-box", background: C.s1, border: `1px solid ${dragging ? C.money : C.bd}`, borderRadius: "14px", overflow: "hidden", boxShadow: C.shadow, opacity: dragging ? 0.6 : 1, display: "flex", flexDirection: "column" }}>
          <div style={{ display: "flex", alignItems: "center", gap: "8px", padding: "10px 12px", background: C.s2, borderBottom: `1px solid ${C.bd}`, minWidth: 0 }}>
            {onDragStart && (
              <span draggable title="drag to reorder"
                    onDragStart={e => onDragStart(e, tileRef.current)} onDragEnd={onDragEnd}
                    style={{ color: C.dim, fontSize: "15px", lineHeight: 1, cursor: "grab", userSelect: "none", padding: "0 2px", flexShrink: 0 }}>⠿</span>
            )}
            <Pictogram path={BACKUP_ICON} label="backups" color={C.money} />
            <span style={{ ...ell, color: C.txt, fontFamily: C.ff, fontSize: "16px", fontWeight: 600, minWidth: 0 }}>{project.name}</span>
            <span style={{ flex: 1 }} />
            {chip("backups", C.money, C.moneyFill, C.moneyBd)}
          </div>
          <div style={{ flex: 1, minHeight: 0, overflowY: "auto", padding: "8px 12px", display: "grid", alignContent: "start", gridAutoRows: "max-content", gap: "5px" }}>
            <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: "6px" }}>
              <span style={meta}>{b.count || 0} archive{b.count === 1 ? "" : "s"}</span>
              {autoBackupOn(cfg) && (cfgLocations(cfg).some(nodeOfTarget)
                ? chip(locationsLabel(cfgLocations(cfg)), C.purple, C.purpleFill, C.purpleBd, "where automatic backups are built and copied")
                : chip(locationsLabel(cfgLocations(cfg)), C.blue, C.blueFill, C.blueBd, "where automatic backups go"))}
            </div>
            {autoBackupOn(cfg) && <span style={{ ...meta, ...ell, color: C.muted }}>⟳ {cronLabel(cfg)}</span>}
            {cfg && !autoBackupOn(cfg) && <span style={meta}>manual only</span>}
            {b.last_at && <span style={{ ...meta, ...ell }}>last {fmtWhen(b.last_at)}{b.last_status && b.last_status !== "ok" ? ` · ${b.last_status}` : ""}</span>}
            {err && <Err msg={err} />}
            {transferLine}
            <div style={{ borderTop: `1px solid ${C.bd}`, marginTop: "4px", paddingTop: "4px" }}>
              {rows === null ? <span style={meta}>loading backups…</span>
                : rows.length === 0 ? <span style={meta}>no archives yet</span>
                : shown.map(r => (
                    <div key={r.id} style={{ display: "flex", alignItems: "center", gap: "6px", padding: "1px 0", borderBottom: `1px solid ${C.bd}`, fontFamily: C.ff, fontSize: "12px", color: C.muted, minWidth: 0 }}>
                      <span title={`${fmtWhen(r.created_at)} · ${r.kind} · ${fmtSize(r.size_bytes)}`} style={{ ...ell, flex: 1, minWidth: 0 }}>
                        <span style={{ color: C.txt }}>{r.version ? `v${r.version}` : "—"}</span>
                        {" · "}{fmtWhen(r.created_at) || "—"}{" · "}{fmtSize(r.size_bytes)}
                        {r.status !== "ok" && <span style={{ color: BK_STATUS[r.status] || C.dim }}> · {r.status}</span>}
                        {transfer?.id === r.id && <span style={{ color: C.blue }}> · saving {pct}</span>}
                      </span>
                      <ActionMenu label={`archive ${r.filename}`} items={[
                        { key: "save", icon: <ActIcon k="download" />, label: "save archive…", color: C.blue,
                          disabled: r.status !== "ok" || !!transfer, busy: transfer?.id === r.id,
                          title: saveTitle(r), onClick: () => save(r) },
                      ]} />
                    </div>
                  ))}
              {more > 0 && <div style={{ ...meta, paddingTop: "4px" }}>+ {more} older</div>}
            </div>
          </div>
          <div style={{ display: "flex", flexWrap: "wrap", gap: `${TILE_GAP}px`, padding: `10px ${TILE_PAD}px`, borderTop: `1px solid ${C.bd}`, background: C.s2 }}>
            {cardActions.map(a => renderAction(a, false, true))}
          </div>
        </div>
        {backupModal}
      </>
    );
  }

  return (
    <>
      <div style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", marginBottom: "10px", overflow: "hidden", boxShadow: C.shadow }}>
        <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: "10px", padding: "10px 14px", background: C.s2, borderBottom: `1px solid ${C.bd}`, flexWrap: "wrap" }}>
          <div style={{ display: "flex", alignItems: "center", gap: "10px", flexWrap: "wrap" }}>
            <Pictogram path={BACKUP_ICON} label="backups" color={C.money} />
            <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "16px", fontWeight: 600 }}>{project.name}</span>
            {chip("backups", C.money, C.moneyFill, C.moneyBd)}
            <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>
              {b.count || 0} archive{b.count === 1 ? "" : "s"}
            </span>
            {autoBackupOn(cfg) && (cfgLocations(cfg).some(nodeOfTarget)
              ? chip(locationsLabel(cfgLocations(cfg)), C.purple, C.purpleFill, C.purpleBd, "where automatic backups are built and copied")
              : chip(locationsLabel(cfgLocations(cfg)), C.blue, C.blueFill, C.blueBd, "where automatic backups go"))}
            {autoBackupOn(cfg) && <span style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px" }}>⟳ {cronLabel(cfg)}</span>}
            {cfg && !autoBackupOn(cfg) && <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>manual only</span>}
            {b.last_at && (
              <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>
                last {fmtWhen(b.last_at)}{b.last_status && b.last_status !== "ok" ? ` · ${b.last_status}` : ""}
              </span>
            )}
          </div>
          <div style={{ display: "flex", gap: "6px" }}>
            {cardActions.map(a => renderAction(a, false))}
          </div>
        </div>
        {err && <div style={{ padding: "8px 14px" }}><Err msg={err} /></div>}
        {rows === null ? (
          <div style={{ padding: "12px 14px", color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>loading backups…</div>
        ) : rows.length === 0 ? (
          <div style={{ padding: "12px 14px", color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>
            no archives yet — the first automatic run will create one
          </div>
        ) : (
          <div style={{ overflowX: "auto" }}>
            <table style={{ width: "100%", borderCollapse: "collapse" }}>
              <thead>
                <tr style={{ borderBottom: `1px solid ${C.bd}` }}>
                  <TH>WHEN</TH><TH>VERSION</TH><TH>KIND</TH><TH>SIZE</TH><TH>CONTENTS</TH><TH>STORED</TH><TH></TH>
                </tr>
              </thead>
              <tbody>
                {shown.map(r => (
                  <tr key={r.id} style={{ borderBottom: `1px solid ${C.bd}` }}>
                    <td style={{ ...td, color: C.muted }}>
                      {fmtWhen(r.created_at) || "—"}
                      {r.status !== "ok" && <span style={{ color: BK_STATUS[r.status] || C.dim, marginLeft: "6px" }}>{r.status}</span>}
                    </td>
                    <td style={td}>{r.version ? `v${r.version}` : <span style={{ color: C.dim }}>—</span>}</td>
                    <td style={{ ...td, color: C.muted }}>{r.kind}</td>
                    <td style={td}>{fmtSize(r.size_bytes)}</td>
                    <td style={td}><BackupContents row={r} /></td>
                    <td style={td}>
                      <CopiesCell row={r} />
                    </td>
                    <td style={{ ...td, width: "100%", textAlign: "right" }}>
                      <CellBtn v="grey" icon="download" onClick={() => save(r)} title={saveTitle(r)}
                               disabled={r.status !== "ok" || !!transfer}>
                        {transfer?.id === r.id ? pct : "save"}
                      </CellBtn>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
            {transfer && <div style={{ padding: "8px 14px" }}>{transferLine}</div>}
            {more > 0 && (
              <div style={{ padding: "8px 14px", color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>
                + {more} older — <span onClick={() => setModal(true)} style={{ color: C.blue, cursor: "pointer" }}>open</span> to see all
              </div>
            )}
          </div>
        )}
      </div>
      {backupModal}
    </>
  );
};

// ── Deploy project form (files/folder or git URL) ─────────────────────────────
// One entry point to create + deploy a project. "Files" mode chunk-uploads the selection
// (chunkedDeploy); "Git" mode POSTs /git/add. Either way the server auto-creates the
// project (no separate create step), auto-detects a Dockerfile/docker-compose.yml (compose
// wins), wires nginx + SSL, and builds + runs it — the provisioned response streams over
// the InstallPane (onDeployed → handleInstalled). Mirrors `fhcli deploy NAME PATH-OR-URL`.
// `mode` ("files" | "git" | "image") is chosen by the rail item that opened the form; the
// Dashboard keys the form on it, so switching type starts from a clean form.
const DEPLOY_TITLES = { files: "DEPLOY FROM FILES / FOLDER", git: "DEPLOY FROM GIT", image: "DEPLOY AN IMAGE ARCHIVE" };
const DeployForm = ({ token, mode = "files", onDeployed, onSynced, onCancel }) => {
  const [name, setName] = useState("");
  const [entries, setEntries] = useState([]);   // [{ file, rel }]
  const [srcKind, setSrcKind] = useState("files");   // "files" | "folder" — which picker fired
  const [rootName, setRootName] = useState("");      // top folder name of a folder pick
  const [gitUrl, setGitUrl] = useState("");
  const [branch, setBranch] = useState("");
  const [env, setEnv] = useState("");           // dotenv text, stored before the first start
  const [showEnv, setShowEnv] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [progress, setProgress] = useState(null);
  const [result, setResult] = useState(null);
  const recentGit = useMemo(() => getRecentGitUrls(), []);
  const dirRef = useRef();
  const nodes = useNodes(token);
  const [node, setNode] = useState("");          // "" = this server

  // React drops the non-standard directory attributes, so set them on mount / mode switch.
  useEffect(() => {
    if (dirRef.current) {
      dirRef.current.setAttribute("webkitdirectory", "");
      dirRef.current.setAttribute("directory", "");
    }
  }, [mode]);

  const pickFiles = (fileList) => { setError(""); setResult(null); setSrcKind("files"); setRootName(""); setEntries([...fileList].map(f => ({ file: f, rel: f.name }))); };
  const pickFolder = (fileList) => { setError(""); setResult(null); setSrcKind("folder"); setRootName((fileList[0]?.webkitRelativePath || "").split("/")[0] || ""); setEntries([...fileList].map(f => ({ file: f, rel: stripRoot(f.webkitRelativePath || f.name) }))); };

  // Fill the git fields (and the name, if still empty) from a remembered recent deploy.
  const useRecent = (r) => { setGitUrl(r.gitUrl); setBranch(r.branch || ""); if (!name.trim() && r.name) setName(r.name); setError(""); };

  const submit = async () => {
    if (!name.trim()) return setError("Project name is required");
    setError(""); setResult(null); setProgress(null); setBusy(true);
    try {
      const api = mkApi(token);
      if (mode === "git") {
        if (!gitUrl.trim()) { setBusy(false); return setError("Git URL is required"); }
        const data = await api.post("/git/add", { name: name.trim(), git_url: gitUrl.trim(), branch: branch.trim() || null, env: env.trim() || null, ...(node ? { node } : {}) });
        saveProjectDeploy(name.trim(), { srcKind: "git", gitUrl: gitUrl.trim(), branch: branch.trim(), label: gitUrl.trim() });
        onDeployed(data);   // git always provisions (or 400s) → stream the build
      } else {
        if (!entries.length) { setBusy(false); return setError("Select a file or folder first"); }
        const data = await chunkedDeploy(api, name.trim(), entries, setProgress, env.trim() || null, node);
        saveProjectDeploy(name.trim(), { srcKind, gitUrl: "", branch: "", label: describeSelection(srcKind, entries, rootName) });
        if (data.provisioned && data.ws_path) { onDeployed(data); return; }
        setResult(data); onSynced && onSynced();   // no manifest — plain file sync, nothing built
      }
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };

  const slug = name.trim().toLowerCase();
  const dropStyle = { flex: 1, display: "block", border: `2px dashed ${C.bdB}`, borderRadius: "14px", padding: "14px", textAlign: "center", background: C.s1, cursor: "pointer" };
  return (
    <div style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "18px", marginBottom: "12px", boxShadow: C.shadow }}>
      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", marginBottom: "14px" }}>
        <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", letterSpacing: "0.1em", fontWeight: 600 }}>{DEPLOY_TITLES[mode] || "DEPLOY PROJECT"}</span>
        <Btn v="ghost" sm onClick={onCancel}>✕</Btn>
      </div>

      <div style={{ display: "grid", gap: "12px" }}>
        <Field label="PROJECT NAME (used as the subdomain)">
          <TextIn value={name} onChange={setName} placeholder="myapp" />
          <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", marginTop: "5px" }}>
            → served at <span style={{ color: C.blue }}>https://{slug || "myapp"}.{DOMAIN}</span>
            <span style={{ color: C.dim }}> · created automatically if new</span>
          </div>
        </Field>

        <TargetPicker nodes={nodes} value={node} onChange={setNode}
          note="Builds and runs on that machine; this server keeps the files, nginx and the certificate, and proxies over WireGuard." />

        {mode === "image" ? null : mode === "files" ? (
          <>
            <div style={{ display: "flex", gap: "8px" }}>
              <label htmlFor="dep-file" style={dropStyle}>
                <input id="dep-file" type="file" multiple onChange={e => pickFiles(e.target.files)} style={{ display: "none" }} />
                <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px" }}>select file(s)</div>
              </label>
              <label htmlFor="dep-folder" style={dropStyle}>
                <input id="dep-folder" ref={dirRef} type="file" multiple onChange={e => pickFolder(e.target.files)} style={{ display: "none" }} />
                <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px" }}>select a folder</div>
              </label>
            </div>
            {entries.length > 0 && !progress && (
              <div style={{ color: C.green, fontFamily: C.ff, fontSize: "13px" }}>✓ {entries.length} file(s) selected</div>
            )}
          </>
        ) : (
          <>
            <Field label="GIT URL">
              <TextIn value={gitUrl} onChange={setGitUrl} placeholder="https://github.com/owner/repo.git" />
            </Field>
            {recentGit.length > 0 && (
              <div style={{ display: "flex", flexWrap: "wrap", gap: "6px", alignItems: "center" }}>
                <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>recent:</span>
                {recentGit.map(r => (
                  <button key={r.gitUrl} onClick={() => useRecent(r)} title={r.branch ? `${r.gitUrl} (${r.branch})` : r.gitUrl} style={{
                    cursor: "pointer", fontFamily: C.ff, fontSize: "12px", color: C.blue,
                    background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "7px", padding: "3px 8px",
                    maxWidth: "220px", overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap",
                  }}>{r.gitUrl.replace(/^https?:\/\//, "").replace(/\.git$/, "")}</button>
                ))}
              </div>
            )}
            <Field label="BRANCH (optional)">
              <TextIn value={branch} onChange={setBranch} placeholder="default branch" />
            </Field>
          </>
        )}

        <EnvDisclosure
          value={env} onChange={setEnv} open={showEnv} onToggle={() => setShowEnv(v => !v)}
          hint={<>
            Stored <span style={{ color: C.txt }}>before the first container start</span>, so the app
            has them on boot — no restart needed. For a compose stack these are shared by every
            service; per-service files come later from the <span style={{ color: C.txt }}>env</span> button.
          </>}
        />

        {mode === "image" ? (
          <ImageDeploy token={token} project={/^[a-z0-9][a-z0-9-]*[a-z0-9]$/.test(slug) ? slug : ""} env={env.trim() || null} node={node}
                       onDeployed={onDeployed} onCancel={onCancel} />
        ) : <>
        <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: "1.6", background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "10px 12px" }}>
          The server scans the {mode === "git" ? "cloned repo" : "uploaded"} root for a
          <span style={{ color: C.txt }}> Dockerfile</span> or <span style={{ color: C.txt }}>docker-compose.yml</span> (compose
          wins), wires up nginx + SSL, then builds and runs it — streaming the build log below. A
          Dockerfile must <span style={{ color: C.txt }}>EXPOSE</span> its port.
          {mode === "files" && " Files with no manifest are just synced (nothing is built)."}
        </div>

        {progress && (
          <div>
            <div style={{ height: "8px", background: C.s3, borderRadius: "999px", overflow: "hidden" }}>
              <div style={{ height: "100%", width: `${progress.total ? Math.round(progress.sent / progress.total * 100) : 0}%`, background: C.green, transition: "width 0.15s ease" }} />
            </div>
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "5px" }}>
              sending {(progress.sent / 1048576).toFixed(1)} / {(progress.total / 1048576).toFixed(1)} MB
            </div>
          </div>
        )}

        {result && <Ok msg={result.message} />}
        <Err msg={error} />

        <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px" }}>
          <Btn v="ghost" onClick={onCancel} disabled={busy}>cancel</Btn>
          <Btn v="primary" onClick={submit} busy={busy} disabled={mode === "files" && !entries.length}>deploy</Btn>
        </div>
        </>}
      </div>
    </div>
  );
};

// Catalog groups in display order (internal/services/plugin.Categories); a plugin
// without a known category is listed under the last one.
const PLUGIN_GROUPS = ["Communication", "Storage", "Databases", "Message Brokers", "Others"];
const pluginGroup = p => PLUGIN_GROUPS.includes(p.category) ? p.category : "Others";
const groupPlugins = list => PLUGIN_GROUPS
  .map(g => ({ group: g, plugins: list.filter(p => pluginGroup(p) === g).sort((a, b) => a.name.localeCompare(b.name)) }))
  .filter(g => g.plugins.length);

// ── Plugin panel (master-detail: name list ←25% │ 75%→ selected plugin detail) ──
const PluginPanel = ({ token, onInstalled, onCancel }) => {
  const [plugins, setPlugins] = useState([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [selected, setSelected] = useState(null);   // plugin name
  const [installing, setInstalling] = useState(null);

  useEffect(() => {
    mkApi(token).get("/plugins")
      // `system` plugins create hidden projects and are not offered in the UI
      .then(ps => {
        const list = ps.filter(p => p.type !== "system");
        setPlugins(list);
        const groups = groupPlugins(list);
        if (groups.length) setSelected(groups[0].plugins[0].name);
      })
      .catch(e => setError(e.message))
      .finally(() => setLoading(false));
  }, [token]);

  const chip = (text, accent) => (
    <span style={{ background: accent ? C.blueFill : C.s3, color: accent ? C.blue : C.muted, border: `1px solid ${accent ? C.blueBd : C.bd}`, borderRadius: "7px", padding: "2px 9px", fontFamily: C.ff, fontSize: "12px" }}>{text}</span>
  );

  const active = plugins.find(p => p.name === selected) || null;

  return (
    <div style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", marginBottom: "12px", boxShadow: C.shadow, overflow: "hidden" }}>
      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", padding: "12px 16px", borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
        <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", letterSpacing: "0.1em", fontWeight: 600 }}>AVAILABLE PLUGINS</span>
        <Btn v="ghost" sm onClick={onCancel}>✕</Btn>
      </div>

      {loading ? (
        <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", padding: "20px" }}>loading plugins…</div>
      ) : error ? (
        <div style={{ padding: "16px" }}><Err msg={error} /></div>
      ) : plugins.length === 0 ? (
        <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", padding: "20px" }}>no plugins available</div>
      ) : (
        <div style={{ display: "flex", minHeight: "360px" }}>
          {/* Left: plugin name list (~25%) */}
          <div style={{ width: "25%", minWidth: "170px", maxWidth: "260px", flexShrink: 0, borderRight: `1px solid ${C.bd}`, background: C.s2, padding: "8px" }}>
            {groupPlugins(plugins).map(({ group, plugins: inGroup }, gi) => (
              <div key={group} style={{ marginTop: gi ? "8px" : 0, border: `1px solid ${C.bd}`, borderRadius: "12px", background: C.s1, padding: "4px" }}>
                <div style={{ display: "flex", justifyContent: "space-between", alignItems: "baseline", gap: "8px", color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", fontWeight: 600, textTransform: "uppercase", padding: "5px 9px 6px", borderBottom: `1px solid ${C.bd}`, marginBottom: "4px" }}>
                  <span>{group}</span>
                  <span style={{ fontWeight: 400, opacity: 0.8 }}>{inGroup.length}</span>
                </div>
                {inGroup.map(p => {
                  const sel = p.name === selected;
                  return (
                    <button key={p.name} onClick={() => setSelected(p.name)} style={{
                      display: "block", width: "100%", textAlign: "left",
                      background: sel ? C.moneyFill : "transparent",
                      color: sel ? C.money : C.txt,
                      border: `1px solid ${sel ? C.moneyBd : "transparent"}`,
                      borderRadius: "10px", padding: "9px 11px", marginBottom: "2px", cursor: "pointer",
                      fontFamily: C.ff, fontSize: "15px", fontWeight: sel ? 600 : 500,
                    }}>
                      {p.name}
                      <div style={{ color: sel ? C.money : C.dim, fontSize: "12px", fontWeight: 400, marginTop: "2px", opacity: sel ? 0.8 : 1 }}>
                        {p.deploy_mode === "compose" ? "compose" : "dockerfile"}
                      </div>
                    </button>
                  );
                })}
              </div>
            ))}
          </div>

          {/* Right: selected plugin detail (~75%) */}
          <div style={{ flex: 1, minWidth: 0, padding: "20px 22px", position: "relative" }}>
            {active && (
              <>
                <div style={{ display: "flex", alignItems: "flex-start", justifyContent: "space-between", gap: "16px", marginBottom: "16px" }}>
                  <div style={{ minWidth: 0 }}>
                    <div style={{ color: C.txt, fontFamily: C.ff, fontSize: "22px", fontWeight: 700, marginBottom: "8px" }}>{active.name}</div>
                    <div style={{ display: "flex", alignItems: "center", gap: "7px", flexWrap: "wrap" }}>
                      {chip(pluginGroup(active))}
                      {chip(active.deploy_mode === "compose" ? "compose" : `port ${active.container_port}`)}
                      {active.has_install && chip("install.sh", true)}
                      {active.wizard ? chip("install wizard", true) : active.interactive && chip("interactive", true)}
                    </div>
                  </div>
                  <Btn v="primary" onClick={() => setInstalling(active)} style={{ flexShrink: 0 }}>install</Btn>
                </div>
                <div style={{ maxHeight: "65vh", overflowY: "auto" }}>
                  <Markdown text={active.about || active.description} />
                </div>
              </>
            )}
          </div>
        </div>
      )}

      {installing && (
        <InstallPluginModal
          token={token}
          plugin={installing}
          onClose={() => setInstalling(null)}
          onInstalled={onInstalled}
        />
      )}
    </div>
  );
};

// Checkbox list of project names — a guest token's scope, on the create form and in the
// re-scope modal. An empty selection is a real state for an existing token (it can
// authenticate but not act), so nothing is forced selected.
const ProjectPicker = ({ projects, selected, onToggle }) => (
  <div style={{ display: "flex", flexWrap: "wrap", gap: "6px" }}>
    {projects.map(p => {
      const on = selected.includes(p.name);
      return (
        <button key={p.name} onClick={() => onToggle(p.name)} style={{
          background: on ? C.blueFill : C.s3,
          border: `1px solid ${on ? C.blueBd : C.bd}`,
          color: on ? C.blue : C.muted,
          borderRadius: "8px", padding: "5px 10px", cursor: "pointer",
          fontFamily: C.ff, fontSize: "13px",
        }}>
          <span style={{ marginRight: "6px" }}>{on ? "☑" : "☐"}</span>{p.name}
        </button>
      );
    })}
  </div>
);

// ── Tokens panel (admin only: mint / revoke API tokens) ───────────────────────
// The point of this panel is guest tokens: pick one or more projects, mint a token scoped
// to them, and hand it to a third party (a CI/CD runner). It can redeploy those projects
// from their own git origins, restart them, read their logs, edit their env and roll them
// back — everything else 403s server-side (app/auth.py). The scope can be changed later
// without re-minting (PUT /tokens/{id}/projects). The plaintext exists only in the create
// response, so it is shown once, here.
// ── Nodes (FreeholdyNode agents) ──────────────────────────────────────────────
// Remote machines joined over WireGuard. A node runs the projects deployed to it; nginx
// on this server still terminates TLS and proxies over the tunnel.
const NODE_STATUS = {
  connected:   { color: C.green, label: "connected" },
  tunnel_down: { color: C.amber, label: "tunnel down" },
  registering: { color: C.blue,  label: "registering" },
  offline:     { color: C.red,   label: "offline" },
};

const ago = (iso) => {
  if (!iso) return "never";
  const s = Math.max(0, Math.round((Date.now() - utcDate(iso).getTime()) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.round(s / 60)}m ago`;
  if (s < 86400) return `${Math.round(s / 3600)}h ago`;
  return `${Math.round(s / 86400)}d ago`;
};

// A capacity gauge: used share of total, coloured by how full it is.
const Gauge = ({ label, total, avail }) => {
  const used = total && avail != null ? total - avail : null;
  const pct = total ? Math.round((used / total) * 100) : 0;
  const col = pct >= 90 ? C.red : pct >= 75 ? C.amber : C.money;
  return (
    <div style={{ minWidth: 0 }}>
      <div style={{ display: "flex", justifyContent: "space-between", fontSize: "12px", color: C.muted, fontFamily: C.ff }}>
        <span>{label}</span>
        <span style={{ color: C.txt }}>{total ? `${fmtSize(avail)} free of ${fmtSize(total)}` : "—"}</span>
      </div>
      <div style={{ background: C.s3, borderRadius: "999px", height: "6px", overflow: "hidden", marginTop: "6px" }}>
        <div style={{ background: col, height: "100%", width: `${pct}%` }} />
      </div>
    </div>
  );
};

// Where a node's agent stands against this server's version (auto-update).
const AGENT_UPDATE = {
  up_to_date:     { color: C.green, label: "✓ up to date" },
  updating:       { color: C.blue,  label: "↻ updating" },
  pending_binary: { color: C.blue,  label: "↻ preparing update" },
  failed:         { color: C.red,   label: "⚠ update failed" },
  manual:         { color: C.amber, label: "update once by hand" },
  disabled:       { color: C.muted, label: "auto-update off" },
};

const AgentChip = ({ node }) => {
  const st = AGENT_UPDATE[node.agent_update_status];
  if (!st) return null;
  const tip = [
    node.agent_update_detail,
    node.desired_version && node.agent_version !== node.desired_version ? `main server: ${node.desired_version}` : "",
  ].filter(Boolean).join("\n");
  return (
    <span title={tip} style={{ color: st.color, border: `1px solid ${C.bd}`, borderRadius: "7px", padding: "0 6px", marginLeft: "6px", fontSize: "11px", cursor: tip ? "help" : "default" }}>
      {st.label}
    </span>
  );
};

// The projects a machine runs, as chips; a click jumps to that project's card.
// `backups` are the projects whose backups this machine stores (backupMachine); their chips
// carry the backups pictogram and jump to the backups card instead of the project's.
const MachineProjects = ({ projects, backups = [], onOpenProject }) => {
  const chip = { display: "inline-flex", alignItems: "center", gap: "5px", background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "7px", color: C.txt, fontFamily: C.ff, fontSize: "12px", padding: "2px 8px", cursor: "pointer" };
  return (
    <div style={{ display: "flex", gap: "8px", alignItems: "flex-start", fontSize: "12px", fontFamily: C.ff }}>
      <span style={{ color: C.dim, minWidth: 92, paddingTop: "3px" }}>projects</span>
      {projects.length === 0 && backups.length === 0 ? (
        <span style={{ color: C.dim, paddingTop: "3px" }}>none</span>
      ) : (
        <div style={{ display: "flex", gap: "6px", flexWrap: "wrap" }}>
          {projects.map(p => (
            <button key={p.name} onClick={() => onOpenProject(p.name)} title={`Show ${p.name} on the Projects page`} style={chip}>
              {p.name}
            </button>
          ))}
          {backups.map(p => (
            <button key={`backup:${p.name}`} onClick={() => onOpenProject(p.name, "backup")}
              title={`Backups of ${p.name}, stored on this machine`} style={{ ...chip, color: C.money }}>
              <svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
                <path d={BACKUP_ICON} />
              </svg>
              {p.name}
            </button>
          ))}
        </div>
      )}
    </div>
  );
};

// The main freeholdy machine, drawn like a node but permanent: no ping (it is this server),
// no remove, and it holds the freeholdy database's backups.
const MainMachineCard = ({ host, projects, backups, onOpenProject, onBackupDb }) => {
  const hw = host.hardware || {};
  const row = (k, v) => (
    <div style={{ display: "flex", gap: "8px", fontSize: "12px", fontFamily: C.ff }}>
      <span style={{ color: C.dim, minWidth: 92 }}>{k}</span>
      <span style={{ color: C.txt, overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}>{v || "—"}</span>
    </div>
  );
  return (
    <div style={{ background: C.s1, border: `1px solid ${C.moneyBd}`, borderRadius: "14px", padding: "16px", boxShadow: C.shadow, display: "flex", flexDirection: "column", gap: "12px" }}>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: "10px" }}>
        <div style={{ display: "flex", alignItems: "center", gap: "10px", minWidth: 0 }}>
          <span style={{ fontSize: "18px" }}>▣</span>
          <span style={{ color: C.txt, fontSize: "16px", fontWeight: 600 }}>main</span>
          <span style={{ color: C.money, background: C.moneyFill, border: `1px solid ${C.moneyBd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.08em", padding: "1px 7px", borderRadius: "7px" }}>freeholdy server</span>
        </div>
        <Btn sm v="ghost" onClick={onBackupDb} title="Back up the freeholdy database, restore points and its automatic schedule">backup database</Btn>
      </div>
      <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: "12px" }}>
        <Gauge label="RAM" total={hw.ram_total} avail={hw.ram_avail} />
        <Gauge label="Disk" total={hw.disk_total} avail={hw.disk_avail} />
      </div>
      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(240px, 1fr))", gap: "4px 16px" }}>
        {row("CPU", hw.cpus ? `${hw.cpus} × ${hw.cpu_model || hw.arch}` : null)}
        {row("load", hw.load1)}
        {row("system", [hw.os, hw.arch].filter(Boolean).join(" · "))}
        {row("kernel", hw.kernel)}
        {row("docker", hw.docker_version)}
        {row("version", host.version)}
        {row("hostname", host.hostname)}
        {row("domain", host.domain)}
        {row("WireGuard hub", host.wg_ip || "disabled")}
      </div>
      <MachineProjects projects={projects} backups={backups} onOpenProject={onOpenProject} />
    </div>
  );
};

const NodeCard = ({ node, projects = [], backups = [], onOpenProject, onPing, onRemove, busy }) => {
  const st = NODE_STATUS[node.status] || { color: C.muted, label: node.status };
  const hw = node.hardware || {};
  const row = (k, v) => (
    <div style={{ display: "flex", gap: "8px", fontSize: "12px", fontFamily: C.ff }}>
      <span style={{ color: C.dim, minWidth: 92 }}>{k}</span>
      <span style={{ color: C.txt, overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}>{v || "—"}</span>
    </div>
  );
  return (
    <div style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "16px", boxShadow: C.shadow, display: "flex", flexDirection: "column", gap: "12px" }}>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: "10px" }}>
        <div style={{ display: "flex", alignItems: "center", gap: "10px", minWidth: 0 }}>
          <span style={{ fontSize: "18px" }}>🖧</span>
          <span style={{ color: C.txt, fontSize: "16px", fontWeight: 600 }}>{node.name}</span>
          <span style={{ color: st.color, fontSize: "12px", display: "flex", alignItems: "center", gap: "5px", fontFamily: C.ff }}>
            <span style={{ fontSize: "9px" }}>●</span>{st.label}
          </span>
        </div>
        <div style={{ display: "flex", gap: "6px" }}>
          <Btn sm onClick={onPing} busy={busy === "ping"} title="Ask the agent directly over WireGuard">ping</Btn>
          <Btn sm v="danger" onClick={onRemove} disabled={node.projects > 0}
               title={node.projects > 0 ? "Remove its projects first" : "Remove this node and its WireGuard peer"}>remove</Btn>
        </div>
      </div>
      <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: "12px" }}>
        <Gauge label="RAM" total={hw.ram_total} avail={hw.ram_avail} />
        <Gauge label="Disk" total={hw.disk_total} avail={hw.disk_avail} />
      </div>
      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(240px, 1fr))", gap: "4px 16px" }}>
        {row("CPU", hw.cpus ? `${hw.cpus} × ${hw.cpu_model || hw.arch}` : null)}
        {row("load", hw.load1)}
        {row("system", [hw.os, hw.arch].filter(Boolean).join(" · "))}
        {row("docker", hw.docker_version)}
        {row("WireGuard", node.wg_ip)}
        {row("endpoint", node.endpoint || node.public_ip)}
        {row("last seen", ago(node.last_seen_at))}
        {row("handshake", node.last_handshake ? ago(node.last_handshake) : "none yet")}
        {row("projects", String(node.projects))}
        <div style={{ display: "flex", gap: "8px", fontSize: "12px", fontFamily: C.ff, alignItems: "center" }}>
          <span style={{ color: C.dim, minWidth: 92 }}>agent</span>
          <span style={{ color: C.txt }}>{node.agent_version || hw.agent_version || "—"}</span>
          <AgentChip node={node} />
        </div>
      </div>
      {(node.agent_update_status === "failed" || node.agent_update_status === "manual") && node.agent_update_detail && (
        <div style={{ color: node.agent_update_status === "failed" ? C.red : C.amber, fontSize: "12px", fontFamily: C.ff, wordBreak: "break-word" }}>
          {node.agent_update_detail}
        </div>
      )}
      {node.ping_ms != null && (
        <div style={{ color: C.green, fontSize: "12px", fontFamily: C.ff }}>agent answered in {node.ping_ms} ms</div>
      )}
      {onOpenProject && <MachineProjects projects={projects} backups={backups} onOpenProject={onOpenProject} />}
    </div>
  );
};

// `projects` is the Dashboard's list (system projects already hidden); each card lists the
// ones it runs, and `onOpenProject` jumps to a project's card on the Projects page.
const NodesPanel = ({ token, role, projects = [], onOpenProject }) => {
  const [nodes, setNodes] = useState(null);
  const [host, setHost] = useState(null);       // GET /system/host — the main machine
  const [dbBackup, setDbBackup] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(null);       // { name, what }
  const [confirm, setConfirm] = useState(null); // node awaiting removal
  const [invite, setInvite] = useState(null);   // { token } of a freshly minted node token
  const [copied, setCopied] = useState("");
  const client = mkApi(token);

  const load = async () => {
    // The main machine is fetched on its own: an older server without /system/host still
    // shows its nodes.
    client.get("/system/host").then(setHost).catch(() => {});
    try { setNodes(await client.get("/nodes")); setError(""); }
    catch (e) { setError(e.message); }
  };
  useEffect(() => {
    load();
    const t = setInterval(load, 15000);
    return () => clearInterval(t);
  }, []);   // eslint-disable-line react-hooks/exhaustive-deps

  const ping = async (n) => {
    setBusy({ name: n.name, what: "ping" }); setError("");
    try {
      const d = await client.post(`/nodes/${n.name}/ping`);
      setNodes(list => list.map(x => x.name === n.name ? d : x));
    } catch (e) { setError(`${n.name}: ${e.message}`); }
    finally { setBusy(null); }
  };

  const remove = async () => {
    const n = confirm;
    setBusy({ name: n.name, what: "remove" });
    try { await client.del(`/nodes/${n.name}`); setConfirm(null); load(); }
    catch (e) { setError(e.message); setConfirm(null); }
    finally { setBusy(null); }
  };

  const addNode = async () => {
    setError("");
    try {
      const d = await client.post("/tokens", { name: `node ${new Date().toISOString().slice(0, 16).replace("T", " ")}`, role: "node", projects: [] });
      setInvite(d); setCopied("");
    } catch (e) { setError(e.message); }
  };

  const command = invite
    ? `curl -fsSL https://raw.githubusercontent.com/aafanasev-dev/freeholdy/main/node/install.sh | sudo bash -s -- --domain ${DOMAIN} --token ${invite.token}`
    : "";
  const copy = (what, text) => {
    navigator.clipboard?.writeText(text).then(() => setCopied(what)).catch(() => {});
  };

  return (
    <div style={{ display: "flex", flexDirection: "column", gap: "14px" }}>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: "12px", flexWrap: "wrap" }}>
        <div style={{ color: C.muted, fontSize: "13px", fontFamily: C.ff, maxWidth: 720 }}>
          Nodes are other machines — VMs or boxes behind NAT — that run projects for this server.
          They connect over WireGuard; nginx here keeps serving their subdomains. Pick a node as the
          target when you deploy.
        </div>
        <Btn v="primary" onClick={addNode}>＋ Add node</Btn>
      </div>
      <Err msg={error} />
      {invite && (
        <div style={{ background: C.s1, border: `1px solid ${C.moneyBd}`, borderRadius: "14px", padding: "16px", display: "flex", flexDirection: "column", gap: "10px" }}>
          <div style={{ color: C.txt, fontWeight: 600 }}>Run this on the new machine (Ubuntu, as root):</div>
          <code style={{ background: C.s3, borderRadius: "10px", padding: "10px 12px", fontFamily: C.mono, fontSize: "12px", color: C.txt, wordBreak: "break-all" }}>{command}</code>
          <div style={{ display: "flex", gap: "8px", flexWrap: "wrap", alignItems: "center" }}>
            <Btn sm v="primary" onClick={() => copy("cmd", command)}>{copied === "cmd" ? "copied ✓" : "copy command"}</Btn>
            <Btn sm onClick={() => copy("tok", invite.token)}>{copied === "tok" ? "copied ✓" : "copy token only"}</Btn>
            <Btn sm onClick={() => setInvite(null)}>done</Btn>
            <span style={{ color: C.dim, fontSize: "12px", fontFamily: C.ff }}>
              The token is shown once. It can only register nodes — revoke it in Tokens when you are done.
              This server needs UDP 51820 open.
            </span>
          </div>
        </div>
      )}
      {(host || (nodes && nodes.length > 0)) && (
        <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(420px, 1fr))", gap: "14px" }}>
          {host && (
            <MainMachineCard host={host} projects={projects.filter(p => !p.node)}
              backups={projects.filter(p => hasBackupCard(p) && !backupMachine(p.backup))}
              onOpenProject={onOpenProject} onBackupDb={() => setDbBackup(true)} />
          )}
          {(nodes || []).map(n => (
            <NodeCard key={n.name} node={n}
              projects={projects.filter(p => p.node === n.name)} onOpenProject={onOpenProject}
              backups={projects.filter(p => hasBackupCard(p) && backupMachine(p.backup) === n.name)}
              busy={busy?.name === n.name ? busy.what : null}
              onPing={() => ping(n)} onRemove={() => setConfirm(n)} />
          ))}
        </div>
      )}
      {nodes === null ? (
        <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px" }}>loading nodes…</div>
      ) : nodes.length === 0 && (
        <div style={{ border: `1px dashed ${C.bd}`, borderRadius: "14px", padding: "40px", textAlign: "center", color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>
          no nodes yet — use <span style={{ color: C.txt }}>＋ Add node</span> to connect a machine
        </div>
      )}
      {dbBackup && <BackupModal token={token} scope={null} role={role} onClose={() => setDbBackup(false)} />}
      {confirm && (
        <ConfirmModal message={`Remove node '${confirm.name}'? Its WireGuard peer is dropped; the machine itself is left as it is (uninstall the agent there separately).`}
          loading={busy?.what === "remove"} onConfirm={remove} onCancel={() => setConfirm(null)} />
      )}
    </div>
  );
};

// A deploy target picker: the main machine or a connected node. Renders nothing until
// at least one node exists, so a single-server setup sees no change.
const useNodes = (token) => {
  const [nodes, setNodes] = useState([]);
  useEffect(() => {
    mkApi(token).get("/nodes").then(setNodes).catch(() => setNodes([]));
  }, [token]);
  return nodes;
};

const TargetPicker = ({ nodes, value, onChange, note }) => !nodes.length ? null : (
  <Field label="Run on">
    <select value={value} onChange={e => onChange(e.target.value)}
      style={{ background: C.s3, color: C.txt, border: `1px solid ${C.bd}`, borderRadius: "10px", padding: "8px 10px", fontFamily: C.ff, fontSize: "13px", width: "100%" }}>
      <option value="">this server (main machine)</option>
      {nodes.map(n => (
        <option key={n.name} value={n.name} disabled={n.status !== "connected"}>
          node {n.name}{n.status !== "connected" ? ` — ${(NODE_STATUS[n.status] || {}).label || n.status}` : ` — ${fmtSize(n.hardware?.ram_avail)} RAM, ${fmtSize(n.hardware?.disk_avail)} disk free`}
        </option>
      ))}
    </select>
    {note && value && <div style={{ color: C.dim, fontSize: "12px", marginTop: "6px", fontFamily: C.ff }}>{note}</div>}
  </Field>
);

const TokensPanel = ({ token, projects, me, onCancel }) => {
  const [tokens, setTokens] = useState(null);
  const [error, setError] = useState("");
  const [name, setName] = useState("");
  const [role, setRole] = useState("guest");
  const [picked, setPicked] = useState([]);        // project names for the new guest token
  const [busy, setBusy] = useState(false);
  const [minted, setMinted] = useState(null);      // the one-time plaintext reveal
  const [copied, setCopied] = useState(false);
  const [confirm, setConfirm] = useState(null);    // the token row awaiting revoke
  const [editing, setEditing] = useState(null);    // { id, name, projects } being re-scoped
  const [showRevoked, setShowRevoked] = useState(false);   // revoked rows are hidden by default
  const client = mkApi(token);
  const revokedCount = (tokens || []).filter(t => !t.active).length;
  const visibleTokens = (tokens || []).filter(t => showRevoked || t.active);

  const load = async () => {
    try { setTokens(await client.get("/tokens")); setError(""); }
    catch (e) { setError(e.message); }
  };
  useEffect(() => { load(); }, []);   // eslint-disable-line react-hooks/exhaustive-deps

  const toggle = (name) =>
    setPicked(p => p.includes(name) ? p.filter(x => x !== name) : [...p, name]);

  const create = async () => {
    if (!name.trim()) return setError("give the token a name");
    if (role === "guest" && !picked.length) return setError("a guest token needs at least one project");
    setBusy(true); setError("");
    try {
      const d = await client.post("/tokens", {
        name: name.trim(), role, projects: role === "guest" ? picked : [],
      });
      setMinted(d); setCopied(false); setName(""); setPicked([]);
      load();
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };

  // Re-scope an existing token: the secret the third party holds is untouched, only what
  // it reaches changes.
  const saveScope = async () => {
    setError("");
    try {
      await client.put(`/tokens/${editing.id}/projects`, { projects: editing.projects });
      setEditing(null); load();
    } catch (e) { setError(e.message); }
  };

  const revoke = async (t) => {
    setError("");
    try { await client.del(`/tokens/${t.id}`); setConfirm(null); load(); }
    catch (e) { setError(e.message); setConfirm(null); }
  };

  const copy = () => {
    navigator.clipboard?.writeText(minted.token).then(() => setCopied(true)).catch(() => {});
  };

  const TH = ({ children, right }) => (
    <th style={{ padding: "6px 12px", textAlign: right ? "right" : "left", color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", fontWeight: 400, whiteSpace: "nowrap" }}>{children}</th>
  );
  const td = { padding: "9px 12px", fontFamily: C.ff, fontSize: "13px", color: C.txt };
  const sel = {
    background: C.s2, border: `1px solid ${C.bdB}`, color: C.txt, fontFamily: C.ff,
    fontSize: "14px", padding: "9px 13px", borderRadius: "10px", outline: "none",
    width: "100%", boxSizing: "border-box",
  };

  return (
    <div style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", marginBottom: "12px", boxShadow: C.shadow, overflow: "hidden" }}>
      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", padding: "12px 16px", borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
        <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", letterSpacing: "0.1em", fontWeight: 600 }}>API TOKENS</span>
        <Btn v="ghost" sm onClick={onCancel}>✕</Btn>
      </div>

      <div style={{ padding: "16px" }}>
        {/* Mint */}
        <div style={{ display: "flex", gap: "10px", alignItems: "flex-end", flexWrap: "wrap", marginBottom: "6px" }}>
          <Field label="NAME" style={{ flex: "1 1 190px" }}>
            <TextIn value={name} onChange={setName} placeholder="gitlab-ci" />
          </Field>
          <Field label="ROLE" style={{ flex: "0 1 150px" }}>
            <select value={role} onChange={e => setRole(e.target.value)} style={sel}>
              <option value="guest">guest — scoped projects</option>
              <option value="admin">admin — full access</option>
            </select>
          </Field>
          <Btn v="primary" onClick={create} busy={busy} style={{ padding: "8px 14px" }}>create</Btn>
        </div>

        {role === "guest" && (
          <Field label="PROJECTS THIS TOKEN MAY ACT ON" style={{ marginBottom: "10px" }}>
            {projects.length === 0 ? (
              <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>deploy a project first</div>
            ) : (
              <ProjectPicker projects={projects} selected={picked} onToggle={toggle} />
            )}
          </Field>
        )}

        <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: 1.7, marginBottom: "14px" }}>
          {role === "guest"
            ? <>a <span style={{ color: C.amber }}>guest</span> token can redeploy <span style={{ color: C.txt }}>{picked.join(", ") || "its projects"}</span> from their own git origins, restart them, read their logs, edit their env, list versions and roll back — nothing else, and no other project. It cannot upload files or repoint a project at another repo. It can read those projects' env values, so treat it as a secret.</>
            : <>an <span style={{ color: C.green }}>admin</span> token can do everything, including minting and revoking tokens.</>}
        </div>

        {error && <div style={{ marginBottom: "10px" }}><Err msg={error} /></div>}

        {/* List */}
        {revokedCount > 0 && (
          <div style={{ display: "flex", justifyContent: "flex-end", marginBottom: "8px" }}>
            <Btn sm v="ghost" onClick={() => setShowRevoked(v => !v)}
                 title="Revoked tokens no longer authenticate; they are kept for the record">
              {showRevoked ? "hide" : "show"} revoked ({revokedCount})
            </Btn>
          </div>
        )}
        {!tokens ? (
          <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", padding: "10px 0" }}>loading tokens…</div>
        ) : visibleTokens.length === 0 ? (
          <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", padding: "10px 0" }}>
            {tokens.length === 0 ? "no tokens yet" : "no active tokens"}
          </div>
        ) : (
          <div style={{ overflowX: "auto", border: `1px solid ${C.bd}`, borderRadius: "14px" }}>
            <table style={{ width: "100%", borderCollapse: "collapse" }}>
              <thead>
                <tr style={{ borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
                  <TH>NAME</TH><TH>ROLE</TH><TH>PROJECTS</TH><TH>CREATED</TH><TH right>ACTION</TH>
                </tr>
              </thead>
              <tbody>
                {visibleTokens.map(t => (
                  <tr key={t.id} style={{ borderBottom: `1px solid ${C.bd}`, opacity: t.active ? 1 : 0.45 }}>
                    <td style={{ ...td, color: C.blue }}>{t.name}</td>
                    <td style={td}>
                      <span style={{
                        color: t.role === "guest" ? C.amber : C.green,
                        background: t.role === "guest" ? C.amberFill : C.moneyFill,
                        border: `1px solid ${t.role === "guest" ? C.amberBd : C.bd}`,
                        fontSize: "11px", letterSpacing: "0.08em", padding: "1px 7px", borderRadius: "7px",
                      }}>{t.role}</span>
                    </td>
                    <td style={{ ...td, color: (t.projects || []).length ? C.txt : C.dim }}>
                      {(t.projects || []).join(", ") || (t.role === "guest" ? "none" : "—")}
                      {t.role === "guest" && t.active && (
                        <button onClick={() => setEditing({ id: t.id, name: t.name, projects: [...(t.projects || [])] })}
                          title="Change which projects this token may act on"
                          style={{ background: "transparent", border: "none", color: C.blue, cursor: "pointer", fontFamily: C.ff, fontSize: "12px", marginLeft: "8px" }}>edit</button>
                      )}
                    </td>
                    <td style={{ ...td, color: C.dim }}>{t.created_at ? utcDate(t.created_at).toLocaleString() : "—"}</td>
                    <td style={{ ...td, textAlign: "right" }}>
                      {!t.active
                        ? <span style={{ color: C.dim, fontSize: "12px" }}>revoked</span>
                        : t.id === me?.id
                          ? <span style={{ color: C.dim, fontSize: "12px" }}>this session</span>
                          : <Btn sm v="danger" onClick={() => setConfirm(t)}>revoke</Btn>}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {/* One-time reveal: the server keeps only a SHA-256 hash, so this is the only sight of it. */}
      {minted && (
        <Modal onClose={() => setMinted(null)} width={560}>
          <ModalHeader title={`TOKEN — ${minted.name}`} color={C.amber} onClose={() => setMinted(null)} />
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", marginBottom: "10px" }}>
            Copy it now — it is stored hashed and cannot be shown again.
          </div>
          <div style={{ background: C.s3, border: `1px solid ${C.bdB}`, borderRadius: "10px", padding: "10px 12px", color: C.txt, fontFamily: C.mono, fontSize: "13px", wordBreak: "break-all" }}>
            {minted.token}
          </div>
          {minted.role === "guest" && (
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: 1.8, marginTop: "12px" }}>
              give the third party these, e.g. as CI secrets:
              <div style={{ color: C.txt, fontFamily: C.mono, fontSize: "12px", marginTop: "5px" }}>
                TOKEN={minted.token}<br />BASE_DOMAIN={DOMAIN}
              </div>
              <div style={{ marginTop: "8px" }}>
                or send them this link to open the panel for <span style={{ color: C.txt }}>{minted.project}</span> only:
                <div style={{ color: C.txt, fontFamily: C.mono, fontSize: "12px", marginTop: "5px", wordBreak: "break-all" }}>
                  {window.location.origin}/token/{minted.token}
                </div>
              </div>
            </div>
          )}
          <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "16px" }}>
            <Btn v="primary" onClick={copy}>{copied ? "copied ✓" : "copy token"}</Btn>
            <Btn v="ghost" onClick={() => setMinted(null)}>done</Btn>
          </div>
        </Modal>
      )}

      {editing && (
        <Modal onClose={() => setEditing(null)} width={480}>
          <ModalHeader title={`SCOPE — ${editing.name}`} color={C.txt} onClose={() => setEditing(null)} />
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", marginBottom: "12px" }}>
            Which projects this token may act on. The token itself does not change, so
            whoever holds it keeps working with the secret they already have.
          </div>
          <ProjectPicker
            projects={projects}
            selected={editing.projects}
            onToggle={(n) => setEditing(e => ({
              ...e,
              projects: e.projects.includes(n) ? e.projects.filter(x => x !== n) : [...e.projects, n],
            }))} />
          <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "16px" }}>
            <Btn v="primary" onClick={saveScope}>save</Btn>
            <Btn v="ghost" onClick={() => setEditing(null)}>cancel</Btn>
          </div>
        </Modal>
      )}

      {confirm && (
        <ConfirmModal
          message={`Revoke "${confirm.name}"? Anything using it stops working immediately.`}
          onConfirm={() => revoke(confirm)} onCancel={() => setConfirm(null)} />
      )}
    </div>
  );
};

// ── Backups panel (archives + automatic-backup schedules) ─────────────────────
// A backup is one self-contained tar: the version's image(s), the project's volumes, its
// env and its project files. Uploading one back does NOT restore anything directly — it
// imports the archive as a new *archived version*, so activating a backup is the ordinary
// rollback the versions panel already does. That keeps one answer to "which build is live".
//
// The freeholdy database is a scope here too (project === null), served by /backups/database
// with the same shapes, which is why one panel covers both.

const backupPath = (project, ...rest) =>
  [project === null ? "/backups/database" : `/projects/${project}/backups`, ...rest].join("/");
const configPath = (project) =>
  project === null ? "/backups/database/config" : `/projects/${project}/backup-config`;

// fetchArchive pulls any archive download route (project, database or backup set) in
// CHUNK_SIZE pieces. Unlike a volume download there is no staging copy to discard
// afterwards — the archive is already a file on the server.
// With `onPiece` every piece is handed over (and awaited) instead of kept, so a caller
// that writes to disk never holds the whole archive in memory; it then returns null.
const fetchArchive = async (api, downloadPath, row, onProgress, onPiece) => {
  const parts = [];
  let offset = 0;
  const total = row.size_bytes || 0;
  for (;;) {
    const piece = await api.bytes(`${downloadPath}?offset=${offset}&length=${CHUNK_SIZE}`);
    if (!piece.length) break;
    if (onPiece) await onPiece(piece); else parts.push(piece);
    offset += piece.length;
    onProgress && onProgress({ done: offset, total });
    if (total && offset >= total) break;
  }
  return onPiece ? null : new Blob(parts, { type: "application/x-tar" });
};

// saveArchive saves an archive on the client machine. Where the browser has the File
// System Access API (Chromium) it opens the native save dialog first — before any await,
// while the click's user activation still holds — and streams the pieces straight into
// the chosen file. Elsewhere it falls back to a Blob + <a download>, where the browser's
// own setting decides whether it asks for a location. Returns false when the user
// cancels the dialog (not an error), true once saved.
const saveArchive = async (api, downloadPath, row, onProgress) => {
  if (typeof window.showSaveFilePicker === "function") {
    let handle;
    try {
      handle = await window.showSaveFilePicker({
        suggestedName: row.filename,
        types: [{ description: "freeholdy backup archive", accept: { "application/x-tar": [".tar"] } }],
      });
    } catch (e) {
      if (e && e.name === "AbortError") return false;
      throw e;
    }
    const out = await handle.createWritable();
    try {
      await fetchArchive(api, downloadPath, row, onProgress, piece => out.write(piece));
      await out.close();
    } catch (e) {
      await out.abort().catch(() => {});
      throw e;
    }
    return true;
  }
  const blob = await fetchArchive(api, downloadPath, row, onProgress);
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url; a.download = row.filename;
  document.body.appendChild(a); a.click(); a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
  return true;
};

const chunkedBackupUpload = async (api, project, file, onProgress) => {
  const bytes = new Uint8Array(await file.arrayBuffer());
  const total = bytes.length;
  const uploadId = crypto.randomUUID().replace(/-/g, "");
  for (let offset = 0; offset < total; offset += CHUNK_SIZE) {
    const end = Math.min(offset + CHUNK_SIZE, total);
    await api.raw(`${backupPath(project, "upload", "chunk")}?upload_id=${uploadId}&offset=${offset}`,
                  bytes.subarray(offset, end));
    onProgress && onProgress({ done: end, total });
  }
  return api.post(backupPath(project, "upload", "complete"),
                  { upload_id: uploadId, total_size: total });
};

const BK_STATUS = { ok: C.green, creating: C.blue, error: C.red };

// ── Backup sets of deleted projects ───────────────────────────────────────────
// Deleting a project keeps its archives as an orphaned backup set (GET /backup-sets,
// admin only). Each one gets a card after the project list: its archives, where their
// copies are, download, and delete — one archive or the whole set (everywhere).
const OrphanSetCard = ({ set, token, view = "list", onChanged, onDeployed }) => {
  const [deployRow, setDeployRow] = useState(null);   // the archive "deploy" opened
  const [rows, setRows] = useState(null);
  const [err, setErr] = useState("");
  const [confirm, setConfirm] = useState(null); // { row } for one archive, {} for the set
  const [busy, setBusy] = useState(false);
  const [transfer, setTransfer] = useState(null);
  const alive = useRef(true);
  useEffect(() => { alive.current = true; return () => { alive.current = false; }; }, []);
  const api = useMemo(() => mkApi(token), [token]);

  const load = useCallback(async () => {
    try {
      const d = await api.get(`/backup-sets/${set.id}`);
      if (alive.current) { setRows(d.backups || []); setErr(""); }
    } catch (e) { if (alive.current) setErr(e.message); }
  }, [api, set.id]);
  useEffect(() => { load(); }, [load, set.count, set.last_at]);

  const download = async (row) => {
    setErr("");
    setTransfer({ name: row.filename, done: 0, total: row.size_bytes || 0 });
    try {
      await saveArchive(api, `/backup-sets/${set.id}/backups/${row.id}/download`, row,
                        p => setTransfer(t => ({ ...t, ...p })));
    } catch (e) { setErr(e.message); }
    finally { setTransfer(null); }
  };

  const doDelete = async () => {
    setBusy(true); setErr("");
    try {
      if (confirm.row) await api.del(`/backup-sets/${set.id}/backups/${confirm.row.id}?remote=true`);
      else await api.del(`/backup-sets/${set.id}`);
      onChanged && onChanged();
      if (confirm.row) load();
    } catch (e) { setErr(e.message); }
    finally { if (alive.current) { setBusy(false); setConfirm(null); } }
  };

  const chip = (text, col, fill, bd, title) => (
    <span title={title} style={{ color: col, background: fill, border: `1px solid ${bd}`, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.06em", padding: "1px 7px", borderRadius: "7px", whiteSpace: "nowrap" }}>{text}</span>
  );
  const meta = { color: C.dim, fontFamily: C.ff, fontSize: "12px" };
  const ell = { overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" };
  const where = (r) => (r.copies || []).filter(c => c.status === "ok").map(c => targetLabel(c.location === "main" ? "" : c.location)).join(", ") || "—";
  const actions = [
    { key: "remove", label: "delete set", icon: "remove", v: "dkred", busy,
      title: "Delete every archive of this set, here and at its destinations", onClick: () => setConfirm({}) },
  ];
  const summary = (
    <>
      <span style={meta}>{set.count} archive{set.count === 1 ? "" : "s"} · {fmtSize(set.total_bytes)} here</span>
      {set.deploy_mode && chip(set.deploy_mode, C.blue, C.blueFill, C.blueBd)}
      {set.node && chip(`ran on 🖧 ${set.node}`, C.purple, C.purpleFill, C.purpleBd)}
      {set.last_at && <span style={meta}>last {fmtWhen(set.last_at)}</span>}
    </>
  );
  const archiveLines = rows === null ? <span style={meta}>loading archives…</span>
    : rows.length === 0 ? <span style={meta}>no archives left</span>
    : rows.map(r => (
        <div key={r.id} style={{ display: "flex", alignItems: "center", gap: "8px", padding: "4px 0", borderBottom: `1px solid ${C.bd}`, fontFamily: C.ff, fontSize: "12px", color: C.muted, minWidth: 0 }}>
          <span style={{ ...ell, flex: 1, minWidth: 0 }} title={`${r.filename} · ${r.kind} · at ${where(r)}`}>
            <span style={{ color: C.txt }}>{r.version ? `v${r.version}` : "—"}</span>
            {" · "}{fmtWhen(r.created_at) || "—"}{" · "}{fmtSize(r.size_bytes)}{" · "}{where(r)}
            {r.status !== "ok" && <span style={{ color: BK_STATUS[r.status] || C.dim }}> · {r.status}</span>}
          </span>
          {r.has_images && onDeployed && (
            <CellBtn v="dkgreen" icon="deploy" onClick={() => setDeployRow(r)} title="Deploy this archive as a new project">
              {view === "tile" ? null : "deploy"}
            </CellBtn>
          )}
          <CellBtn v="grey" icon="download" onClick={() => download(r)}
                   title={r.local_present ? "Download this archive" : "Download this archive — read from the node that holds it"}>
            {view === "tile" ? null : "download"}
          </CellBtn>
          <CellBtn v="dkred" icon="remove" onClick={() => setConfirm({ row: r })} title="Delete this archive everywhere">
            {view === "tile" ? null : "delete"}
          </CellBtn>
        </div>
      ));
  const status = (
    <>
      {err && <Err msg={err} />}
      {transfer && <span style={meta}>downloading {transfer.name} · {fmtSize(transfer.done)}{transfer.total ? ` / ${fmtSize(transfer.total)}` : ""}</span>}
    </>
  );
  const confirmModal = confirm && (
    <ConfirmModal loading={busy} onConfirm={doDelete} onCancel={() => setConfirm(null)}
      message={confirm.row
        ? `Delete archive ${confirm.row.filename} of the deleted project "${set.name}"? Its copies at other locations go too.`
        : `Delete all ${set.count} backup(s) of the deleted project "${set.name}"? Every archive goes, here and at its destinations — nothing can deploy it again.`} />
  ) || (deployRow && (
    <Modal onClose={() => setDeployRow(null)} width={640}>
      <ModalHeader title={`DEPLOY ${set.name.toUpperCase()} ${deployRow.version ? "V" + deployRow.version : ""} FROM BACKUP`} color={C.money} onClose={() => setDeployRow(null)} />
      <BackupDeploy token={token} backupId={deployRow.id} defaultName={set.name}
        onDeployed={d => { setDeployRow(null); onDeployed(d); }} onCancel={() => setDeployRow(null)} />
    </Modal>
  ));
  const header = (
    <>
      <Pictogram path={BACKUP_ICON} label="backups" color={C.amber} />
      <span style={{ ...ell, color: C.txt, fontFamily: C.ff, fontSize: "16px", fontWeight: 600, minWidth: 0 }}>{set.name}</span>
      {chip("deleted project", C.amber, C.amberFill, C.amberBd, `the project was deleted${set.orphaned_at ? " " + fmtWhen(set.orphaned_at) : ""}; its backups were kept`)}
    </>
  );

  if (view === "tile") {
    return (
      <>
        <div style={{ width: "100%", height: TILE_SIZE, boxSizing: "border-box", background: C.s1, border: `1px dashed ${C.amberBd}`, borderRadius: "14px", overflow: "hidden", boxShadow: C.shadow, display: "flex", flexDirection: "column" }}>
          <div style={{ display: "flex", alignItems: "center", gap: "8px", padding: "10px 12px", background: C.s2, borderBottom: `1px solid ${C.bd}`, minWidth: 0 }}>{header}</div>
          <div style={{ flex: 1, minHeight: 0, overflowY: "auto", padding: "8px 12px", display: "grid", alignContent: "start", gridAutoRows: "max-content", gap: "5px" }}>
            <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: "6px" }}>{summary}</div>
            {status}
            <div style={{ borderTop: `1px solid ${C.bd}`, marginTop: "4px", paddingTop: "4px" }}>{archiveLines}</div>
          </div>
          <div style={{ display: "flex", flexWrap: "wrap", gap: `${TILE_GAP}px`, padding: `10px ${TILE_PAD}px`, borderTop: `1px solid ${C.bd}`, background: C.s2 }}>
            {actions.map(a => renderAction(a, false, true))}
          </div>
        </div>
        {confirmModal}
      </>
    );
  }
  return (
    <>
      <div style={{ background: C.s1, border: `1px dashed ${C.amberBd}`, borderRadius: "14px", marginBottom: "10px", overflow: "hidden", boxShadow: C.shadow }}>
        <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: "10px", padding: "10px 14px", background: C.s2, borderBottom: `1px solid ${C.bd}`, flexWrap: "wrap" }}>
          <div style={{ display: "flex", alignItems: "center", gap: "10px", flexWrap: "wrap", minWidth: 0 }}>{header}{summary}</div>
          <div style={{ display: "flex", gap: "6px" }}>{actions.map(a => renderAction(a, false))}</div>
        </div>
        <div style={{ padding: "8px 14px", display: "grid", gap: "4px" }}>{status}{archiveLines}</div>
      </div>
      {confirmModal}
    </>
  );
};
// ── Deploy from backup ────────────────────────────────────────────────────────
// A project archive becomes a new project under a name not in use (admin only). Step 1
// picks the archive — one of any backup set, or a .fhbak.tar uploaded in pieces — and
// POSTs …/deploy-from-backup/prepare, which answers the plan: volumes renamed for the new
// name, what the archive did not hold, and every env file with the old name and domain
// already replaced (each changed line listed). Step 2 reviews and edits those, then POSTs
// …/deploy-from-backup; the restore streams like a deploy (onDeployed → InstallPane).
// `backupId` presets the archive (OrphanSetCard's "deploy" on one archive).
const sendBackupArchive = async (api, project, file, onProgress) => {
  const total = file.size;
  const uploadId = crypto.randomUUID().replace(/-/g, "");
  onProgress && onProgress({ sent: 0, total });
  for (let offset = 0; offset < total; offset += CHUNK_SIZE) {
    const end = Math.min(offset + CHUNK_SIZE, total);
    await api.raw(`/projects/${project}/backups/upload/chunk?upload_id=${uploadId}&offset=${offset}`,
                  file.slice(offset, end));
    onProgress && onProgress({ sent: end, total });
  }
  return uploadId;
};

const BackupDeploy = ({ token, backupId: presetId = null, defaultName = "", onDeployed, onCancel }) => {
  const api = useMemo(() => mkApi(token), [token]);
  const [name, setName] = useState(defaultName);
  const [srcKind, setSrcKind] = useState("archive");   // archive | upload
  const [sets, setSets] = useState([]);
  const [setId, setSetId] = useState("");
  const [archives, setArchives] = useState([]);
  const [backupId, setBackupId] = useState(presetId ? String(presetId) : "");
  const [file, setFile] = useState(null);
  const nodes = useNodes(token);
  const [node, setNode] = useState("");
  const [plan, setPlan] = useState(null);
  const [envs, setEnvs] = useState({});           // scope → edited text
  const [deleteDead, setDeleteDead] = useState(false);
  const [busy, setBusy] = useState(false);
  const [progress, setProgress] = useState(null);
  const [error, setError] = useState("");

  useEffect(() => {
    if (presetId) return;
    api.get("/backup-sets").then(d => setSets((d.sets || []).filter(s => s.kind === "project" && s.count > 0)))
      .catch(e => setError(e.message));
  }, [api, presetId]);
  useEffect(() => {
    if (!setId) { setArchives([]); return; }
    api.get(`/backup-sets/${setId}`).then(d => {
      const ok = (d.backups || []).filter(b => b.status === "ok" && b.has_images !== false);
      setArchives(ok); setBackupId(ok[0] ? String(ok[0].id) : "");
      if (!name.trim()) setName(`${d.name}-restored`);
    }).catch(e => setError(e.message));
  }, [api, setId]);   // eslint-disable-line react-hooks/exhaustive-deps

  const prepare = async () => {
    const n = name.trim();
    if (!n) return setError("Project name is required");
    setError(""); setBusy(true); setProgress(null);
    try {
      const body = node ? { node } : {};
      if (srcKind === "upload") {
        if (!file) throw new Error("Select an archive file first");
        body.upload_id = await sendBackupArchive(api, n, file, setProgress);
      } else {
        if (!backupId) throw new Error("Select an archive first");
        body.backup_id = Number(backupId);
      }
      const p = await api.post(`/projects/${n}/deploy-from-backup/prepare`, body);
      const e = {};
      for (const r of [...(p.env || []), ...(p.plugin_env ? [p.plugin_env] : [])]) e[r.scope] = r.content;
      setEnvs(e); setPlan(p); setDeleteDead(false);
    } catch (e) { setError(e.message); }
    finally { setBusy(false); setProgress(null); }
  };

  const deploy = async () => {
    setError(""); setBusy(true);
    try {
      const { ".env": pluginEnv, ...env } = envs;
      const data = await api.post(`/projects/${plan.project}/deploy-from-backup`, {
        restore_id: plan.restore_id, env, ...(pluginEnv !== undefined ? { plugin_env: pluginEnv } : {}),
        delete_dead_project: deleteDead,
      });
      const projects = await api.get("/projects/");
      const project = projects.find(x => x.name === data.project) || { name: data.project };
      onDeployed({ project, job: data.job, ws_path: data.ws_path });
    } catch (e) { setError(e.message); }
    finally { setBusy(false); }
  };

  const meta = { color: C.dim, fontFamily: C.ff, fontSize: "12px" };
  const sel = { width: "100%", background: C.s2, color: C.txt, border: `1px solid ${C.bd}`, borderRadius: "10px", padding: "8px 10px", fontFamily: C.ff, fontSize: "14px" };
  const scopeLabel = (s) => s === ".env" ? ".env (compose interpolation, plugin settings)" : s ? `service ${s}` : "project env";

  if (plan) {
    const reviews = [...(plan.env || []), ...(plan.plugin_env ? [plan.plugin_env] : [])];
    return (
      <div style={{ display: "grid", gap: "12px" }}>
        <div style={{ color: C.txt, fontFamily: C.ff, fontSize: "14px" }}>
          <b>{plan.source_project}</b>{plan.source_version ? ` v${plan.source_version}` : ""} → new project <b style={{ color: C.blue }}>{plan.project}</b>
          <span style={meta}> · {plan.deploy_mode} · {fmtSize(plan.archive_bytes)} · backed up {fmtWhen(plan.source_created_at)}{plan.node ? ` · on 🖧 ${plan.node}` : ""}</span>
        </div>
        {plan.volumes.length > 0 && (
          <Field label="VOLUMES">
            {plan.volumes.map(v => (
              <div key={v.from} style={{ fontFamily: C.mono, fontSize: "12px", color: C.muted }}>
                {v.from} → <span style={{ color: C.green }}>{v.to || `matched by mount path ${v.label}`}</span> <span style={meta}>{fmtSize(v.bytes)}</span>
              </div>
            ))}
          </Field>
        )}
        {(plan.skipped || []).map((s, i) => <div key={i} style={{ ...meta, color: C.amber }}>⚠ not in the archive: {s.message || JSON.stringify(s)}</div>)}
        {(plan.notes || []).map((n, i) => <div key={i} style={meta}>· {n}</div>)}
        {reviews.map(r => (
          <Field key={r.scope} label={`${scopeLabel(r.scope).toUpperCase()} · ${r.changes.length ? `${r.changes.length} LINE(S) REWRITTEN` : "UNCHANGED"}`}>
            {r.changes.map(c => (
              <div key={c.line} style={{ fontFamily: C.mono, fontSize: "12px", marginBottom: "2px" }}>
                <div style={{ color: C.red }}>- {c.before}</div><div style={{ color: C.green }}>+ {c.after}</div>
              </div>
            ))}
            <TextArea value={envs[r.scope] ?? ""} onChange={t => setEnvs(e => ({ ...e, [r.scope]: t }))} rows={Math.min(14, Math.max(4, (envs[r.scope] || "").split("\n").length + 1))} />
          </Field>
        ))}
        {plan.dead_node_project && (
          <label style={{ display: "flex", alignItems: "flex-start", gap: "8px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px", color: C.txt }}>
            <input type="checkbox" checked={deleteDead} onChange={e => setDeleteDead(e.target.checked)} style={{ accentColor: C.money, marginTop: "2px" }} />
            <span>Delete project "{plan.dead_node_project.name}" on node {plan.dead_node_project.node} ({plan.dead_node_project.status})
              <span style={{ ...meta, display: "block" }}>Its node is not connected. Its backups are kept; what is left on the node is not cleaned up.</span></span>
          </label>
        )}
        <Err msg={error} />
        <div style={{ display: "flex", gap: "8px", justifyContent: "flex-end" }}>
          <Btn v="ghost" onClick={() => { setPlan(null); setError(""); }} disabled={busy}>back</Btn>
          <Btn v="primary" onClick={deploy} busy={busy}>deploy {plan.project}</Btn>
        </div>
      </div>
    );
  }

  const tab = (k, label) => (
    <button onClick={() => { setSrcKind(k); setError(""); }} style={{ flex: 1, padding: "8px", borderRadius: "10px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px",
      background: srcKind === k ? C.moneyFill : C.s2, color: srcKind === k ? C.money : C.muted, border: `1px solid ${srcKind === k ? C.moneyBd : C.bd}` }}>{label}</button>
  );
  return (
    <div style={{ display: "grid", gap: "12px" }}>
      <Field label="NEW PROJECT NAME (must not exist yet)">
        <TextIn value={name} onChange={setName} placeholder="myapp-restored" />
        <div style={{ ...meta, marginTop: "5px" }}>
          volumes, env and subdomains are renamed for it · served at <span style={{ color: C.blue }}>https://{name.trim().toLowerCase() || "myapp"}.{DOMAIN}</span>
        </div>
      </Field>
      {!presetId && <div style={{ display: "flex", gap: "8px" }}>{tab("archive", "a stored archive")}{tab("upload", "upload a .fhbak.tar")}</div>}
      {!presetId && srcKind === "archive" && (
        <>
          <Field label="BACKUP SET">
            <select value={setId} onChange={e => setSetId(e.target.value)} style={sel}>
              <option value="">— pick a project's backups —</option>
              {sets.map(s => <option key={s.id} value={s.id}>{s.name}{s.orphaned ? " (deleted project)" : ""} · {s.count} archive(s)</option>)}
            </select>
          </Field>
          {setId && (
            <Field label="ARCHIVE">
              <select value={backupId} onChange={e => setBackupId(e.target.value)} style={sel}>
                {archives.length === 0 && <option value="">no archive with images</option>}
                {archives.map(b => <option key={b.id} value={b.id}>{b.version ? `v${b.version}` : "—"} · {fmtWhen(b.created_at)} · {fmtSize(b.size_bytes)}{b.local_present ? "" : " · on another location"}</option>)}
              </select>
            </Field>
          )}
        </>
      )}
      {srcKind === "upload" && (
        <label style={{ display: "block", border: `2px dashed ${C.bdB}`, borderRadius: "14px", padding: "14px", textAlign: "center", background: C.s1, cursor: "pointer", fontFamily: C.ff, fontSize: "13px", color: file ? C.txt : C.muted }}>
          <input type="file" accept=".tar,.fhbak.tar" onChange={e => setFile(e.target.files[0] || null)} style={{ display: "none" }} />
          {file ? `${file.name} · ${fmtSize(file.size)}` : "pick a backup archive (.fhbak.tar)"}
        </label>
      )}
      <TargetPicker nodes={nodes} value={node} onChange={setNode}
        note="The new project runs on that machine; the archive is loaded there." />
      <ProgressBar progress={progress} />
      <Err msg={error} />
      <div style={{ display: "flex", gap: "8px", justifyContent: "flex-end" }}>
        {onCancel && <Btn v="ghost" onClick={onCancel} disabled={busy}>cancel</Btn>}
        <Btn v="primary" onClick={prepare} busy={busy}>review</Btn>
      </div>
    </div>
  );
};

const BK_REMOTE = { ok: C.green, pending: C.blue, error: C.red, none: C.dim, pruned: C.dim };

// Where an archive's bytes are: one entry per copy (backup_copies), "this server" for
// main, colored by the copy's status; a failed copy carries its message as a tooltip.
const CopiesCell = ({ row }) => {
  const copies = row.copies || [];
  if (!copies.length) return <span style={{ color: C.dim }}>—</span>;
  return (
    <span style={{ display: "inline-flex", flexWrap: "wrap", gap: "4px 8px" }}>
      {copies.map(c => (
        <span key={c.location} title={c.message || `${c.location}: ${c.status}`}
              style={{ color: BK_REMOTE[c.status] || C.dim, whiteSpace: "nowrap" }}>
          {c.location === "main" ? "this server" : targetLabel(c.location)}{c.status !== "ok" ? ` · ${c.status}` : ""}
        </span>
      ))}
    </span>
  );
};

// Every FreeholdyNode is a backup destination named `node:<name>`; group them apart from
// the .env ones in the pickers and mark the ones that are not answering.
const TargetOptions = ({ targets }) => {
  const declared = targets.filter(t => t.type !== "node");
  const nodes = targets.filter(t => t.type === "node");
  return (
    <>
      {declared.map(t => (
        <option key={t.name} value={t.name}>{t.name} — {t.type} · {t.host}</option>
      ))}
      {nodes.length > 0 && (
        <optgroup label="nodes">
          {nodes.map(t => (
            <option key={t.name} value={t.name}>
              node · {t.host}{t.online === false ? " (offline)" : ""}
            </option>
          ))}
        </optgroup>
      )}
    </>
  );
};

// What the archive holds, as chips — the same information the CLI prints as I/V/E/P.
const BackupContents = ({ row }) => {
  const bits = row.project === null
    ? [["database", true]]
    : [["image", row.has_images], ["volumes", row.has_volumes],
       ["env", row.has_env], ["files", row.has_project]];
  return (
    <span style={{ display: "inline-flex", gap: "4px", flexWrap: "wrap" }}>
      {bits.filter(([, on]) => on).map(([label]) => (
        <span key={label} style={{
          color: C.muted, background: C.s3, border: `1px solid ${C.bd}`,
          fontSize: "10px", letterSpacing: "0.06em", padding: "1px 6px", borderRadius: "6px",
        }}>{label}</span>
      ))}
    </span>
  );
};

const CRON_PRESETS = [
  ["hourly", "0 * * * *"],
  ["daily 03:00", "0 3 * * *"],
  ["weekly Sun 03:00", "0 3 * * 0"],
  ["monthly 1st 03:00", "0 3 1 * *"],
];

// `fixedScope` (a project name, or null for the freeholdy database) pins the panel to one
// scope and hides the picker — how BackupModal opens it from a project or the main machine.
const BackupsPanel = ({ token, projects = [], role, onCancel, onStream, fixedScope }) => {
  // A guest may list and download its projects' archives, and back them up / restore them
  // only while an admin has enabled backups for the project (the list's `enabled` — the
  // server 403s otherwise). Deleting an archive, the automatic-backup config (GET *and* PUT),
  // the destinations and the whole freeholdy-database scope are admin-only on the API, so
  // they are not rendered and, crucially, not fetched.
  const isAdmin = role !== "guest";
  // `scope` is a project name, or null for the freeholdy database.
  const pinned = fixedScope !== undefined;
  const [scope, setScope] = useState(pinned ? fixedScope : (projects[0]?.name ?? null));
  const [data, setData] = useState(null);
  const [config, setConfig] = useState(null);
  const [targets, setTargets] = useState([]);
  const [error, setError] = useState("");
  const [ok, setOk] = useState("");
  const [busy, setBusy] = useState({});
  const [confirm, setConfirm] = useState(null);      // the archive awaiting delete
  const [transfer, setTransfer] = useState(null);    // { kind, name, done, total }
  const [versions, setVersions] = useState([]);      // for the "which version" picker
  const [pickVersion, setPickVersion] = useState("");
  const [withVolumes, setWithVolumes] = useState(true);
  // "" = the configured destination, "__local__" = keep it here, else a target name.
  const [sendTo, setSendTo] = useState("");
  const [restoring, setRestoring] = useState(null);  // the archive awaiting restore
  const [restoreEnv, setRestoreEnv] = useState(true);
  const fileRef = useRef(null);
  const client = mkApi(token);

  const isDb = isAdmin && scope === null;
  const scopeLabel = isDb ? "freeholdy database" : scope;
  const canBackup = isAdmin || !!data?.enabled;   // back up now + restore data

  const load = useCallback(async () => {
    setError("");
    try {
      const [list, cfg] = await Promise.all([
        client.get(backupPath(scope)),
        isAdmin ? client.get(configPath(scope)) : Promise.resolve(null),
      ]);
      setData(list);
      setConfig(cfg);
      if (cfg) setWithVolumes(cfg.include_volumes);
      if (!isDb) {
        try { setVersions((await client.get(`/projects/${scope}/versions`)).versions || []); }
        catch { setVersions([]); }
      } else {
        setVersions([]);
      }
    } catch (e) { setError(e.message); }
  }, [scope]);   // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => { setData(null); setConfig(null); load(); }, [scope]);   // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (!isAdmin) return;   // /backups/targets is admin-only — don't ask
    client.get("/backups/targets").then(d => setTargets(d.targets || [])).catch(() => setTargets([]));
  }, []);   // eslint-disable-line react-hooks/exhaustive-deps

  // A backup runs as a job; poll until the newest row leaves "creating".
  const pollUntilDone = async () => {
    for (let i = 0; i < 900; i++) {
      await new Promise(r => setTimeout(r, 1000));
      try {
        const list = await client.get(backupPath(scope));
        setData(list);
        if (!(list.backups || []).some(b => b.status === "creating")) return list;
      } catch { /* keep polling — a transient failure is not the end of the backup */ }
    }
    return null;
  };

  const backupNow = async () => {
    setError(""); setOk(""); setBusy(b => ({ ...b, backup: true }));
    try {
      const body = { include_volumes: withVolumes };
      if (pickVersion) body.version = parseInt(pickVersion, 10);
      if (isAdmin && sendTo) body.target = sendTo === "__local__" ? "" : sendTo;
      const d = await client.post(backupPath(scope), body);
      // A project backup has its own WebSocket; the database's has no project to scope one to.
      if (d.ws_path && onStream) onStream({ project: scope, wsPath: d.ws_path });
      const list = await pollUntilDone();
      const latest = list?.backups?.[0];
      if (latest?.status === "error") setError(latest.message || "backup failed");
      else setOk(`backed up ${scopeLabel}${latest ? ` — ${fmtSize(latest.size_bytes)}` : ""}`);
      await load();
    } catch (e) { setError(e.message); }
    finally { setBusy(b => ({ ...b, backup: false })); }
  };

  const download = async (row) => {
    setError(""); setOk("");
    setTransfer({ kind: "download", name: row.filename, done: 0, total: row.size_bytes || 0 });
    try {
      const saved = await saveArchive(client, backupPath(scope, String(row.id), "download"), row,
                                      p => setTransfer(t => ({ ...t, ...p })));
      if (saved) setOk(`downloaded ${row.filename}`);
    } catch (e) { setError(e.message); }
    finally { setTransfer(null); }
  };

  const upload = async (file) => {
    if (!file) return;
    setError(""); setOk("");
    setTransfer({ kind: "upload", name: file.name, done: 0, total: file.size });
    try {
      const d = await chunkedBackupUpload(client, scope, file, p => setTransfer(t => ({ ...t, ...p })));
      if (d.ws_path) onStream({ project: scope, wsPath: d.ws_path });
      setOk(`importing as v${d.version} — it appears in the versions panel as archived; ` +
            `roll back to it to activate`);
      await load();
    } catch (e) { setError(e.message); }
    finally { setTransfer(null); if (fileRef.current) fileRef.current.value = ""; }
  };

  // Replace the project's volume contents (and env, if asked) with an archive's. It runs
  // under the project's deploy job, so its log streams like a rollback's.
  const restore = async (row) => {
    setRestoring(null); setError(""); setOk("");
    try {
      const d = await client.post(backupPath(scope, String(row.id), "restore"),
                                  { restore_env: restoreEnv && row.has_env });
      if (d.ws_path) onStream({ project: scope, wsPath: d.ws_path });
      setOk(d.message || `restoring ${scope} from ${row.filename}`);
      await load();
    } catch (e) { setError(e.message); }
  };

  const remove = async (row) => {
    setConfirm(null); setError(""); setOk("");
    try {
      await client.del(`${backupPath(scope, String(row.id))}?remote=true`);
      setOk(`deleted ${row.filename}`);
      await load();
    } catch (e) { setError(e.message); }
  };

  const saveConfig = async (patch) => {
    setError(""); setOk(""); setBusy(b => ({ ...b, config: true }));
    try {
      setConfig(await client.put(configPath(scope), patch));
      setOk("backup settings saved");
    } catch (e) { setError(e.message); }
    finally { setBusy(b => ({ ...b, config: false })); }
  };

  // Tests every configured copy location (main needs no test).
  const testTarget = async () => {
    const names = (config?.targets || []).filter(t => t !== "main");
    if (!names.length) return;
    setError(""); setOk(""); setBusy(b => ({ ...b, test: true }));
    const oks = [], errs = [];
    for (const n of names) {
      try {
        const d = await client.post(`/backups/targets/${encodeURIComponent(n)}/test`);
        (d.status === "ok" ? oks : errs).push(`${n}: ${d.message}`);
      } catch (e) { errs.push(`${n}: ${e.message}`); }
    }
    if (oks.length) setOk(oks.join("\n"));
    if (errs.length) setError(errs.join("\n"));
    setBusy(b => ({ ...b, test: false }));
  };
  // The extra copy locations: the declared targets and nodes, plus this server when the
  // archives are built on a node; never the home itself.
  const copyChoices = config ? [
    ...(config.home && config.home !== "main" ? [{ name: "main", label: "this server" }] : []),
    ...targets.filter(t => t.name !== config.home).map(t => ({
      name: t.name, label: t.type === "node" ? `node · ${t.host}${t.online === false ? " (offline)" : ""}` : `${t.name} — ${t.type} · ${t.host}`,
    })),
  ] : [];
  const toggleCopy = (name, on) => {
    const cur = config.targets || [];
    saveConfig({ targets: on ? [...cur, name] : cur.filter(t => t !== name) });
  };

  const TH = ({ children, right }) => (
    <th style={{ padding: "6px 12px", textAlign: right ? "right" : "left", color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.1em", fontWeight: 400, whiteSpace: "nowrap" }}>{children}</th>
  );
  const td = { padding: "9px 12px", fontFamily: C.ff, fontSize: "13px", color: C.txt };
  const sel = {
    background: C.s2, border: `1px solid ${C.bdB}`, color: C.txt, fontFamily: C.ff,
    fontSize: "14px", padding: "9px 13px", borderRadius: "10px", outline: "none",
    width: "100%", boxSizing: "border-box",
  };
  const check = (label, checked, onChange, hint) => (
    <label style={{ display: "flex", alignItems: "flex-start", gap: "8px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px", color: C.txt }}>
      <input type="checkbox" checked={checked} onChange={e => onChange(e.target.checked)}
             style={{ accentColor: C.money, marginTop: "2px" }} />
      <span>{label}{hint && <span style={{ color: C.dim, display: "block", fontSize: "12px" }}>{hint}</span>}</span>
    </label>
  );

  const rows = data?.backups || [];

  return (
    <div style={pinned
      ? { overflow: "hidden" }   // inside BackupModal, whose frame already draws the card
      : { background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", marginBottom: "12px", boxShadow: C.shadow, overflow: "hidden" }}>
      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", padding: "12px 16px", borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
        <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", letterSpacing: "0.1em", fontWeight: 600 }}>
          BACKUPS{pinned && scopeLabel ? ` — ${scopeLabel.toUpperCase()}` : ""}
        </span>
        <Btn v="ghost" sm onClick={onCancel}>✕</Btn>
      </div>

      <div style={{ padding: "16px" }}>
        {/* Scope */}
        <div style={{ display: "flex", gap: "10px", alignItems: "flex-end", flexWrap: "wrap", marginBottom: "14px" }}>
          {!pinned && (
            <Field label="WHAT TO BACK UP" style={{ flex: "1 1 240px" }}>
              <select value={scope === null ? "__db__" : scope}
                      onChange={e => setScope(e.target.value === "__db__" ? null : e.target.value)}
                      style={sel}>
                {projects.map(p => <option key={p.name} value={p.name}>{p.name}</option>)}
                {isAdmin && <option value="__db__">freeholdy database</option>}
              </select>
            </Field>
          )}
          {!isDb && versions.length > 0 && (
            <Field label="VERSION" style={{ flex: "0 1 170px" }}>
              <select value={pickVersion} onChange={e => setPickVersion(e.target.value)} style={sel}>
                <option value="">active version</option>
                {versions.map(v => <option key={v.version} value={v.version}>v{v.version} · {v.status}</option>)}
              </select>
            </Field>
          )}
          {isAdmin && targets.length > 0 && (
            <Field label="SEND TO" style={{ flex: "0 1 220px" }}>
              <select value={sendTo} onChange={e => setSendTo(e.target.value)} style={sel}>
                <option value="">default ({locationsLabel(cfgLocations(config))})</option>
                <option value="__local__">{config?.home && config.home !== "main" ? "its node only" : "this server only"}</option>
                {config?.home && config.home !== "main" && <option value="main">its node + this server</option>}
                <TargetOptions targets={targets} />
              </select>
            </Field>
          )}
          {canBackup && (
            <Btn v="primary" onClick={backupNow} busy={busy.backup} style={{ padding: "8px 14px" }}>
              back up now
            </Btn>
          )}
          {isAdmin && !isDb && (
            <>
              <Btn v="blue" onClick={() => fileRef.current?.click()} disabled={!!transfer}>
                upload backup
              </Btn>
              <input ref={fileRef} type="file" accept=".tar" style={{ display: "none" }}
                     onChange={e => upload(e.target.files?.[0])} />
            </>
          )}
        </div>

        {!isDb && canBackup && (
          <div style={{ marginBottom: "12px" }}>
            {check("include this project's volumes", withVolumes, setWithVolumes,
                   "volumes are captured as they are right now — docker keeps no per-version volume state, " +
                   "so backing up an older version pairs that version's image with today's data. " +
                   "The project's containers are stopped while the volumes are archived, then started again")}
          </div>
        )}

        {transfer && (
          <div style={{ marginBottom: "12px" }}>
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px" }}>
              {transfer.kind === "download" ? "downloading" : "uploading"} {transfer.name} —{" "}
              {fmtSize(transfer.done)} / {fmtSize(transfer.total)}
            </div>
            <Bar done={transfer.done} total={transfer.total} />
          </div>
        )}
        {error && <div style={{ marginBottom: "10px" }}><Err msg={error} /></div>}
        {ok && <div style={{ marginBottom: "10px" }}><Ok msg={ok} /></div>}

        {/* Archives */}
        {!data ? (
          <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", padding: "10px 0" }}>loading backups…</div>
        ) : rows.length === 0 ? (
          <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", padding: "10px 0" }}>
            no backups of {scopeLabel} yet
          </div>
        ) : (
          <div style={{ overflowX: "auto", border: `1px solid ${C.bd}`, borderRadius: "14px" }}>
            <table style={{ width: "100%", borderCollapse: "collapse" }}>
              <thead>
                <tr style={{ borderBottom: `1px solid ${C.bd}`, background: C.s2 }}>
                  <TH>WHEN</TH><TH>VERSION</TH><TH>KIND</TH><TH>SIZE</TH>
                  <TH>CONTENTS</TH><TH>DESTINATION</TH><TH right>ACTIONS</TH>
                </tr>
              </thead>
              <tbody>
                {rows.map(b => (
                  <tr key={b.id} style={{ borderBottom: `1px solid ${C.bd}` }}>
                    <td style={{ ...td, color: C.muted, whiteSpace: "nowrap" }}>
                      {b.created_at ? utcDate(b.created_at).toLocaleString() : "—"}
                    </td>
                    <td style={td}>
                      {b.version ? `v${b.version}` : <span style={{ color: C.dim }}>—</span>}
                      {b.imported && <span title="imported from an uploaded archive"
                                           style={{ color: C.blue, marginLeft: "5px" }}>↥</span>}
                    </td>
                    <td style={{ ...td, color: C.muted }}>{b.kind}</td>
                    <td style={td}>{fmtSize(b.size_bytes)}</td>
                    <td style={td}><BackupContents row={b} /></td>
                    <td style={td}>
                      <CopiesCell row={b} />
                    </td>
                    <td style={{ ...td, textAlign: "right" }}>
                      <span style={{ color: BK_STATUS[b.status] || C.dim, fontSize: "12px", marginRight: "8px" }}>
                        {b.status !== "ok" ? b.status : ""}
                      </span>
                      <ActionMenu label={b.filename} items={[
                        canBackup && !isDb && (b.has_volumes || b.has_env) && {
                          key: "restore", icon: "⟲", label: "restore data", color: C.amber,
                          disabled: b.status !== "ok",
                          title: b.local_present === false
                            ? `Put this archive's volumes back — fetched from ${b.target_name} first`
                            : "Put this archive's volumes (and env) back into the running project",
                          onClick: () => { setRestoreEnv(!!b.has_env); setRestoring(b); } },
                        { key: "download", icon: "↓", label: "download", color: C.blue,
                          disabled: b.status !== "ok" || !!transfer,
                          title: b.local_present === false
                            ? "Fetch this archive to your machine — read from the node that holds it"
                            : "Fetch this archive to your machine",
                          onClick: () => download(b) },
                        isAdmin && { key: "delete", icon: "🗑", label: "delete", color: C.red,
                          title: "Delete this archive here and at its destination",
                          onClick: () => setConfirm(b) },
                      ]} />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}

        {rows.some(b => b.status === "error" || b.remote_status === "error") && (
          <div style={{ marginTop: "10px", color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: 1.7 }}>
            {rows.filter(b => b.status === "error" || b.remote_status === "error").map(b => (
              <div key={b.id}><span style={{ color: C.red }}>!</span> {b.filename}: {b.message}</div>
            ))}
          </div>
        )}

        {/* Automatic backups — admin only, and `config` is only fetched for an admin, so a
            guest gets the note instead of an empty section that looks like a bug. */}
        {!isAdmin && (
          <div style={{ marginTop: "18px", borderTop: `1px solid ${C.bd}`, paddingTop: "16px",
                        color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: 1.7 }}>
            {data && !data.enabled
              ? "backups are not enabled for this project — the server administrator turns them on. " +
                "Until then this token can only list and download existing archives."
              : "automatic backups (schedules, destinations and retention) are configured by the server " +
                "administrator — this token can back up, restore and download archives."}
          </div>
        )}
        {config && (
          <div style={{ marginTop: "18px", borderTop: `1px solid ${C.bd}`, paddingTop: "16px" }}>
            <div style={{ color: C.txt, fontFamily: C.ff, fontSize: "12px", letterSpacing: "0.1em", fontWeight: 600, marginBottom: "10px" }}>
              AUTOMATIC BACKUPS — {scopeLabel.toUpperCase()}
            </div>

            <div style={{ marginBottom: "12px" }}>
              {check("backups enabled", config.enabled,
                     v => saveConfig({ enabled: v }),
                     scope === null
                       ? "both triggers below are ignored while this is off"
                       : "both triggers below are ignored while this is off — and guest tokens of this " +
                         "project may back it up and restore it only while it is on")}
            </div>

            <div style={{ display: "flex", gap: "10px", alignItems: "flex-end", flexWrap: "wrap", marginBottom: "10px" }}>
              <Field label="SCHEDULE (CRON)" style={{ flex: "1 1 200px" }}>
                <TextIn value={config.schedule_cron || ""}
                        onChange={v => setConfig(c => ({ ...c, schedule_cron: v }))}
                        placeholder="0 3 * * *" />
              </Field>
              <Btn v="primary" busy={busy.config}
                   onClick={() => saveConfig({ schedule_cron: config.schedule_cron || "" })}>
                save schedule
              </Btn>
            </div>
            <div style={{ display: "flex", gap: "6px", flexWrap: "wrap", marginBottom: "12px" }}>
              {CRON_PRESETS.map(([label, expr]) => (
                <Btn key={expr} sm v={config.schedule_cron === expr ? "primary" : "ghost"}
                     onClick={() => { setConfig(c => ({ ...c, schedule_cron: expr })); saveConfig({ schedule_cron: expr }); }}>
                  {label}
                </Btn>
              ))}
              {config.schedule_cron && (
                <Btn sm v="ghost" onClick={() => { setConfig(c => ({ ...c, schedule_cron: "" })); saveConfig({ schedule_cron: "" }); }}>
                  no timer
                </Btn>
              )}
            </div>

            {!isDb && (
              <div style={{ marginBottom: "12px" }}>
                {check("also back up after every successful deploy", config.on_deploy,
                       v => saveConfig({ on_deploy: v }),
                       "the same trigger that creates a version, so each deploy leaves a restorable archive")}
              </div>
            )}
            {!isDb && (
              <div style={{ marginBottom: "12px" }}>
                {check("include volumes in automatic backups", config.include_volumes,
                       v => saveConfig({ include_volumes: v }))}
              </div>
            )}

            <div style={{ display: "flex", gap: "10px", alignItems: "flex-end", flexWrap: "wrap" }}>
              {config.node && (
                <Field label="BUILT AND KEPT ON" style={{ flex: "1 1 180px" }}>
                  <select value={config.home_setting === "main" ? "main" : ""}
                          onChange={e => saveConfig({ home: e.target.value })} style={sel}>
                    <option value="">its node · {config.node} (images and volumes stay there)</option>
                    <option value="main">this server</option>
                  </select>
                </Field>
              )}
              <Field label="COPIES TO" style={{ flex: "1 1 240px" }}>
                <div style={{ display: "flex", flexWrap: "wrap", gap: "6px 14px", padding: "6px 0" }}>
                  {copyChoices.length === 0 && <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>no other location</span>}
                  {copyChoices.map(c => (
                    <label key={c.name} style={{ display: "flex", alignItems: "center", gap: "6px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px", color: C.txt }}>
                      <input type="checkbox" checked={(config.targets || []).includes(c.name)} disabled={busy.config}
                             onChange={e => toggleCopy(c.name, e.target.checked)} style={{ accentColor: C.money }} />
                      {c.label}
                    </label>
                  ))}
                </div>
              </Field>
              <Field label={config.home && config.home !== "main" ? "KEEP ON NODE" : "KEEP HERE"} style={{ flex: "0 1 110px" }}>
                <TextIn value={String(config.keep_local ?? "")}
                        onChange={v => setConfig(c => ({ ...c, keep_local: v }))}
                        placeholder="5" />
              </Field>
              <Field label="KEEP AT EACH COPY" style={{ flex: "0 1 130px" }}>
                <TextIn value={String(config.keep_remote ?? "")}
                        onChange={v => setConfig(c => ({ ...c, keep_remote: v }))}
                        placeholder="0 = all" />
              </Field>
              <Btn v="primary" busy={busy.config} onClick={() => {
                const kl = parseInt(config.keep_local, 10);
                const kr = parseInt(config.keep_remote, 10);
                if (!Number.isInteger(kl) || kl < 1) return setError("keep here must be a whole number ≥ 1");
                if (!Number.isInteger(kr) || kr < 0) return setError("keep there must be a whole number ≥ 0");
                saveConfig({ keep_local: kl, keep_remote: kr });
              }}>save retention</Btn>
              {(config.targets || []).some(t => t !== "main") && (
                <Btn v="ghost" busy={busy.test} onClick={testTarget}>test destinations</Btn>
              )}
            </div>

            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: 1.7, marginTop: "12px" }}>
              {targets.length === 0
                ? <>no destinations configured — add a <span style={{ color: C.txt }}>BACKUP_TARGET_*</span> block to the server's <span style={{ color: C.txt }}>.env</span> (see <span style={{ color: C.txt }}>.env.example</span>) and restart freeholdy, or add a node: every node is a destination. Credentials stay on the server; they are never sent here.</>
                : <>destination credentials live in the server's <span style={{ color: C.txt }}>.env</span> and are never sent to this page. Every node is a destination too, with nothing to configure; archives it holds stay listed (and restorable) after this server prunes its own copy.</>}
              {config.last_run_at && (
                <div style={{ marginTop: "6px" }}>
                  last automatic run: <span style={{ color: C.txt }}>{utcDate(config.last_run_at).toLocaleString()}</span>
                  {config.last_message && <span style={{ color: C.dim }}> — {config.last_message}</span>}
                </div>
              )}
            </div>
          </div>
        )}
      </div>

      {confirm && (
        <ConfirmModal
          message={`Delete "${confirm.filename}"? It is removed from this server${confirm.remote_status === "ok" ? " and from its destination" : ""}, and cannot be recovered.`}
          onConfirm={() => remove(confirm)} onCancel={() => setConfirm(null)} />
      )}
      {restoring && (
        <ConfirmModal
          confirmLabel="restore"
          message={`Restore ${scope} from "${restoring.filename}"? Its containers are stopped and every volume in the archive replaces the current contents of that volume. Code and images stay as they are.`}
          extra={
            <div style={{ marginBottom: "16px" }}>
              {restoring.has_env
                ? check("also restore the env files", restoreEnv, setRestoreEnv,
                        "replaces the stored environment with the archive's")
                : <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px" }}>this archive holds no env files</div>}
              {restoring.local_present === false && (
                <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "8px" }}>
                  only {restoring.target_name} holds this archive — it is fetched back first and checked against its checksum
                </div>
              )}
            </div>
          }
          onConfirm={() => restore(restoring)} onCancel={() => setRestoring(null)} />
      )}
    </div>
  );
};

// One scope's backup panel in a modal: a project's (its card's "backup" / backups card's
// "open") or the freeholdy database's (the main machine card on the Nodes page).
const BackupModal = ({ token, scope, role, onStream, onClose }) => (
  <Modal onClose={onClose} width={980} pad="0">
    <BackupsPanel token={token} role={role} fixedScope={scope} onStream={onStream} onCancel={onClose} />
  </Modal>
);

// ── Self-update (GET|POST /system/update) ─────────────────────────────────────
// The server launches update.sh in a transient systemd unit and reports it from files, so
// the state survives the restart the update itself causes. `update` is the Dashboard's
// last GET /system/update (plus `unreachable` while the API is down mid-update); `fresh`
// is true when the last update finished after this page was loaded — only then is its
// result news (and a reload useful).
const PAGE_LOADED_AT = Date.now();

const UpdateModal = ({ update, fresh, health, onStart, onReload, onClose }) => {
  const candidates = update?.candidates || [];
  const [ref, setRef] = useState(candidates[0]?.ref || "");
  const [expanded, setExpanded] = useState(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const logRef = useRef(null);
  const status = update?.status;
  const progress = status === "running" || (fresh && (status === "done" || status === "failed"));
  useEffect(() => { if (logRef.current) logRef.current.scrollTop = logRef.current.scrollHeight; }, [update?.log_tail]);

  const start = async () => {
    setBusy(true); setErr("");
    try { await onStart(ref); } catch (e) { setErr(e.message); } finally { setBusy(false); }
  };
  const cur = update?.current || {};
  const done = status === "done" && health === "ok";

  return (
    <Modal onClose={onClose} width={720}>
      <ModalHeader title={status === "running" ? "UPDATING FREEHOLDY" : "UPDATE FREEHOLDY"} onClose={onClose} />
      {!progress ? (
        <>
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", marginBottom: "12px" }}>
            this server runs <span style={{ color: C.txt }}>v{cur.version || "?"}</span>
            {cur.sha && <span style={{ color: C.dim }}> · {cur.sha}</span>}
          </div>
          {candidates.length === 0 ? (
            <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "13px", marginBottom: "12px" }}>nothing newer in git right now</div>
          ) : (
            <div style={{ display: "grid", gap: "8px", marginBottom: "14px" }}>
              {candidates.map(c => (
                <div key={c.ref} style={{ border: `1px solid ${ref === c.ref ? C.blueBd : C.bd}`, background: ref === c.ref ? C.blueFill : C.s2, borderRadius: "10px", padding: "10px 12px" }}>
                  <label style={{ display: "flex", alignItems: "center", gap: "10px", cursor: "pointer", fontFamily: C.ff, fontSize: "13px", color: C.txt }}>
                    <input type="radio" name="update-ref" checked={ref === c.ref} onChange={() => setRef(c.ref)} style={{ accentColor: C.blue }} />
                    <span style={{ fontWeight: 600 }}>{c.kind === "main" ? "main" : c.ref}</span>
                    <span style={{ color: C.muted }}>v{c.version || "?"} · {c.kind === "main" ? "latest development" : "release"}</span>
                    <span style={{ color: C.dim }}>· {c.ahead} commit{c.ahead === 1 ? "" : "s"} ahead</span>
                    {c.commits?.length > 0 && (
                      <span onClick={(e) => { e.preventDefault(); setExpanded(x => (x === c.ref ? null : c.ref)); }}
                            style={{ marginLeft: "auto", color: C.blue, fontSize: "12px", cursor: "pointer" }}>
                        {expanded === c.ref ? "hide changes" : "show changes"}
                      </span>
                    )}
                  </label>
                  {expanded === c.ref && (
                    <div style={{ marginTop: "8px", fontFamily: C.mono, fontSize: "12px", color: C.muted, lineHeight: 1.6, maxHeight: "200px", overflow: "auto" }}>
                      {c.commits.map(l => <div key={l}>{l}</div>)}
                      {c.ahead > c.commits.length && <div style={{ color: C.dim }}>… and {c.ahead - c.commits.length} more</div>}
                    </div>
                  )}
                </div>
              ))}
            </div>
          )}
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: 1.7, background: C.s2, border: `1px solid ${C.bd}`, borderRadius: "10px", padding: "10px 12px", marginBottom: "14px" }}>
            Runs <span style={{ color: C.txt }}>update.sh</span> on the server: it gets the new binary first (nothing
            changes if that fails), backs up and migrates the database, restarts the service and rebuilds the
            <span style={{ color: C.txt }}> webui</span> and <span style={{ color: C.txt }}>freeholdy-help</span> plugins.
            The API and this page are unavailable until it finishes — usually a few minutes. Your projects keep running.
          </div>
          {status === "failed" && update?.exit_code != null && (
            <div style={{ color: C.amber, fontFamily: C.ff, fontSize: "12px", marginBottom: "10px" }}>
              the last update failed (exit {update.exit_code}) — see the server's {`{DATA_DIR}`}/update/update.log
            </div>
          )}
          {update?.fetch_error && (
            <div style={{ color: C.amber, fontFamily: C.ff, fontSize: "12px", marginBottom: "10px" }}>
              could not fetch from git: {update.fetch_error}
            </div>
          )}
          <Err msg={err} />
          <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "6px" }}>
            <Btn v="ghost" onClick={onClose}>cancel</Btn>
            <Btn v="blue" onClick={start} busy={busy} disabled={!ref}>update to {ref || "…"}</Btn>
          </div>
        </>
      ) : (
        <>
          <div style={{ fontFamily: C.ff, fontSize: "13px", marginBottom: "10px", display: "flex", alignItems: "center", gap: "8px" }}>
            {status === "running" && (update.unreachable
              ? <span style={{ color: C.amber }}>● server restarting — waiting for it to come back…</span>
              : <span style={{ color: C.blue }}>● updating to {update.ref}…</span>)}
            {status === "done" && (done
              ? <span style={{ color: C.green }}>✓ update finished — the server runs v{cur.version}</span>
              : <span style={{ color: C.blue }}>● finishing — waiting for the health check…</span>)}
            {status === "failed" && (
              <span style={{ color: C.red }}>✗ update failed{update.exit_code != null ? ` (exit ${update.exit_code})` : ""}</span>
            )}
          </div>
          <div ref={logRef} style={{ background: C.bg, border: `1px solid ${C.bd}`, borderRadius: "10px", padding: "10px 12px", fontFamily: C.mono, fontSize: "12px", color: C.txt, lineHeight: 1.6, whiteSpace: "pre-wrap", wordBreak: "break-all", height: "340px", overflow: "auto" }}>
            {update?.log_tail || "starting…"}
          </div>
          {status === "failed" && (
            <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", marginTop: "10px", lineHeight: 1.6 }}>
              the log above ends with update.sh's own recovery steps. To retry by hand:
              <span style={{ color: C.txt, fontFamily: C.mono }}> sudo bash update.sh</span> in the install directory.
            </div>
          )}
          <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "12px" }}>
            <Btn v="ghost" onClick={onClose}>{status === "running" ? "hide" : "close"}</Btn>
            {done && <Btn v="primary" onClick={onReload}>reload page</Btn>}
          </div>
        </>
      )}
    </Modal>
  );
};

// ── Login screen ──────────────────────────────────────────────────────────────
const LoginScreen = ({ onAuth }) => {
  const [token, setToken] = useState(() => localStorage.getItem("freeholdy_token") || "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const submit = async () => {
    if (!token.trim()) return setError("Enter a token");
    setBusy(true); setError("");
    try {
      // /tokens/me, not /health: /health needs no auth, so it would accept any string.
      await mkApi(token.trim()).get("/tokens/me");
      onAuth(token.trim());
    } catch (e) { setError(`Authentication failed: ${e.message}`); }
    finally { setBusy(false); }
  };

  return (
    <div style={{ minHeight: "100vh", background: C.bg, display: "flex", alignItems: "center", justifyContent: "center" }}>
      <div style={{ width: 380, background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "36px", boxShadow: "0 12px 48px rgba(0,0,0,.5)" }}>
        <div style={{ marginBottom: "30px" }}>
          <div style={{ color: C.brand, fontFamily: C.ff, fontSize: "24px", fontWeight: 700, marginBottom: "6px" }}>freeholdy</div>
          <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "12px", letterSpacing: "0.12em" }}>{DOMAIN.toUpperCase()} CONTROL PANEL</div>
        </div>

        <Field label="API TOKEN" style={{ marginBottom: "10px" }}>
          <TextIn type="password" value={token} onChange={setToken} placeholder="paste your token…" />
        </Field>

        <Err msg={error} />

        <Btn v="primary" onClick={submit} busy={busy} style={{ width: "100%", marginTop: error ? "10px" : "14px", padding: "7px 12px" }}>
          connect →
        </Btn>

        <div style={{ marginTop: "22px", color: C.muted, fontFamily: C.ff, fontSize: "12px", lineHeight: "1.7", borderTop: `1px solid ${C.bd}`, paddingTop: "14px" }}>
          generate token:
          <div style={{ marginTop: "6px", color: C.txt, fontFamily: C.mono, fontSize: "12px", background: C.s3, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "7px 9px", wordBreak: "break-all" }}>
            bin/freeholdy token generate --name web_ui
          </div>
          <div style={{ marginTop: "8px" }}>
            a <span style={{ color: C.txt }}>guest</span> token works here too — it opens a
            single project, limited to deploy, env, logs, versions and rollback.
          </div>
        </div>
      </div>
    </div>
  );
};

// ── Nav rail item (left rail; active state = money green) ──────────────────────
// A SOURCE pictogram as a rail icon, in currentColor so the active state tints it.
const NavIcon = ({ path }) => (
  <svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" style={{ display: "block", margin: "0 auto" }}>
    <path d={path} />
  </svg>
);

// A captioned group of rail items; the first group goes without a caption.
const NavGroup = ({ label, children }) => (
  <div style={{ marginTop: label ? "14px" : 0 }}>
    {label && (
      <div style={{ color: C.dim, fontFamily: C.ff, fontSize: "11px", letterSpacing: "0.12em", fontWeight: 600, padding: "0 14px 6px" }}>{label}</div>
    )}
    {children}
  </div>
);

const NavItem = ({ icon, label, active, onClick, title }) => (
  <button onClick={onClick} title={title} className={`fh-nav${active ? " fh-active" : ""}`} style={{
    display: "flex", alignItems: "center", gap: "10px", width: "100%", textAlign: "left",
    background: active ? C.moneyFill : "transparent",
    color: active ? C.money : C.muted,
    border: "1px solid transparent",
    borderLeft: `3px solid ${active ? C.money : "transparent"}`,
    borderRadius: "10px", padding: "10px 14px", marginBottom: "2px", cursor: "pointer",
    fontFamily: C.ff, fontSize: "15px", fontWeight: active ? 600 : 500,
  }}>
    <span style={{ fontSize: "16px", width: "18px", textAlign: "center" }}>{icon}</span>
    <span>{label}</span>
  </button>
);

// ── Dashboard ─────────────────────────────────────────────────────────────────
const Dashboard = ({ token, onLogout }) => {
  const [projects, setProjects] = useState([]);
  const [health, setHealth] = useState(null);
  const [version, setVersion] = useState(null);
  const [loading, setLoading] = useState(true);
  const [showDeploy, setShowDeploy] = useState(false);
  const [deployMode, setDeployMode] = useState("files");   // which DEPLOY rail item is open
  const [showPlugins, setShowPlugins] = useState(false);
  const [showGitKey, setShowGitKey] = useState(false);
  const [showClient, setShowClient] = useState(false);   // the AI Client install modal
  const [showBaseDomain, setShowBaseDomain] = useState(false);
  const [showTokens, setShowTokens] = useState(false);
  const [showNodes, setShowNodes] = useState(false);
  // A project picked on the Nodes page: its card is scrolled to and glows, fading over 5s.
  // `key` restarts the animation when the same project is picked twice.
  const [glow, setGlow] = useState(null);           // { name, key }
  const [update, setUpdate] = useState(null);       // GET /system/update (admin only)
  const [showUpdate, setShowUpdate] = useState(false);
  const [me, setMe] = useState(null);          // { id, name, role, projects[] } — GET /tokens/me
  const [railOpen, setRailOpen] = useState(false);   // mobile: off-canvas nav rail
  const [activeLog, setActiveLog] = useState(null);
  // One live deploy/install stream per project, keyed by project name:
  // { [project]: { wsPath, interactive } }. Each renders as an InstallPane attached under
  // that project's own card, so two simultaneous redeploys show two logs.
  const [streams, setStreams] = useState({});
  const [dragName, setDragName] = useState(null);   // key being dragged (see startDrag), if any
  const [dragSeq, setDragSeq] = useState(null);     // the live manual sequence during a drag
  const dragSeqRef = useRef(null);
  // "manual" = the server's saved order (drag to change, saved on drop). The other modes are
  // a temporary client-side view: never saved, and dragging is off while one is active.
  const [sortMode, setSortMode] = useState("manual");
  // Projects page view: "list" (wide cards with tables) or "tiles" (TILE_SIZE squares).
  // Remembered per browser.
  const [viewMode, setViewMode] = useState(() => localStorage.getItem("freeholdy_view") === "tiles" ? "tiles" : "list");
  const chooseView = (v) => { setViewMode(v); localStorage.setItem("freeholdy_view", v); };
  const tiles = viewMode === "tiles";
  const [orderErr, setOrderErr] = useState("");
  const pollRef = useRef(null);
  const activeLogRef = useRef(null);
  const dragNameRef = useRef(null);                 // the drag's source of truth (see startDrag)
  const dragFromRef = useRef(null);                 // order when the drag started (no-op check)
  useEffect(() => { activeLogRef.current = activeLog; }, [activeLog]);

  const client = useMemo(() => mkApi(token), [token]);

  const fetchProjects = useCallback(async () => {
    // `system` projects (e.g. infrastructure) are intentionally hidden from the UI
    try { setProjects((await client.get("/projects")).filter(p => p.type !== "system")); }
    catch (e) { console.error("fetch projects:", e); }
    finally { setLoading(false); }
  }, [client]);

  const checkHealth = useCallback(async () => {
    try { const d = await client.get("/health"); setHealth(d.status); }
    catch { setHealth("unreachable"); }
  }, [client]);

  const fetchVersion = useCallback(async () => {
    try { setVersion(await client.get("/version")); } catch {}
  }, [client]);

  // Who is holding this token. A `guest` is scoped to a set of projects and may only
  // redeploy (from each project's stored git origin), restart, read logs/status, edit env
  // and roll back those — every other action 403s on the API, so the UI hides those
  // controls rather than offering a button that fails.
  const fetchMe = useCallback(async () => {
    try { setMe(await client.get("/tokens/me")); }
    catch { setMe({ role: "admin" }); }   // pre-roles server: behave exactly as before
  }, [client]);

  useEffect(() => { checkHealth(); fetchProjects(); fetchVersion(); fetchMe(); }, []);

  const role = me?.role || "admin";
  const isAdmin = role !== "guest";
  // Backup sets of deleted projects (admin only): refetched whenever the project list is,
  // which is what a delete that kept its backups triggers.
  const [orphanSets, setOrphanSets] = useState([]);
  const fetchOrphanSets = useCallback(async () => {
    if (!isAdmin) { setOrphanSets([]); return; }
    try { setOrphanSets(((await client.get("/backup-sets")).sets || []).filter(x => x.orphaned)); }
    catch { setOrphanSets([]); } // an older server has no /backup-sets
  }, [client, isAdmin]);
  useEffect(() => { fetchOrphanSets(); }, [fetchOrphanSets, projects]);

  // ── Self-update ───────────────────────────────────────────────────────────
  // Polled every 15 min, every 2 s while an update runs. The service is stopped mid-update,
  // so a failed poll then means "restarting", not "gone" — the last state is kept and
  // marked unreachable. An older server without the route just never shows the button.
  // Returns the response (null on failure) so "check updates" can tell what it found.
  const fetchUpdate = useCallback(async (refresh = false) => {
    try {
      const d = await client.get(`/system/update${refresh ? "?refresh=1" : ""}`);
      setUpdate(d);
      return d;
    } catch {
      setUpdate(u => (u?.status === "running" ? { ...u, unreachable: true } : u));
      return null;
    }
  }, [client]);
  // "check updates": ?refresh=1 makes the server fetch origin now (waiting up to 20 s, also
  // for a fetch a poll already started). Candidates turn the slot into "update" by
  // themselves; otherwise the outcome is shown in its place for a few seconds.
  const [checking, setChecking] = useState(false);
  const [checkMsg, setCheckMsg] = useState(null);   // { text, error }
  const checkMsgTimer = useRef(null);
  useEffect(() => () => clearTimeout(checkMsgTimer.current), []);
  const checkUpdates = async () => {
    setChecking(true);
    const d = await fetchUpdate(true);
    setChecking(false);
    if (d?.candidates?.length > 0) return;
    const msg = !d ? { text: "check failed — the server did not answer", error: true }
      : d.fetch_error ? { text: `check failed: ${d.fetch_error}`, error: true }
      : { text: `up to date · v${d.current?.version || "?"}`, error: false };
    setCheckMsg(msg);
    clearTimeout(checkMsgTimer.current);
    checkMsgTimer.current = setTimeout(() => setCheckMsg(null), 6000);
  };
  const updateRunning = update?.status === "running";
  // The top bar's api dot follows the update: down while the service restarts, re-checked
  // as soon as the update is over (which is what turns the button into "reload page").
  useEffect(() => {
    if (update?.unreachable) setHealth("unreachable");
    else if (update && !updateRunning) checkHealth();
  }, [update?.status, update?.unreachable]);   // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (!me || !isAdmin) return;
    if (!update) fetchUpdate();
    const t = setInterval(fetchUpdate, updateRunning ? 2000 : 15 * 60 * 1000);
    return () => clearInterval(t);
  }, [me, isAdmin, updateRunning, fetchUpdate]);   // eslint-disable-line react-hooks/exhaustive-deps
  const startUpdate = async (ref) => {
    const d = await client.post("/system/update", { ref });   // throws → the modal shows it
    setUpdate(u => ({ ...d, candidates: u?.candidates || [] }));
  };
  const updateFresh = !!update?.finished_at && utcDate(update.finished_at).getTime() > PAGE_LOADED_AT;
  const updateButton = !isAdmin || !update ? null
    : updateRunning || (update.status === "done" && updateFresh && health !== "ok")
      ? <Btn sm v="blue" onClick={() => setShowUpdate(true)} title="An update is running — show its progress">updating…</Btn>
    : update.status === "done" && updateFresh
      ? <Btn sm v="primary" onClick={() => window.location.reload()} title={`Updated to v${update.current?.version} — load the new web UI`}>reload page</Btn>
    : update.status === "failed" && updateFresh
      ? <Btn sm v="danger" onClick={() => setShowUpdate(true)} title="The update failed — show its log">update failed</Btn>
    : update.candidates?.length > 0
      ? <Btn sm v="blue" onClick={() => setShowUpdate(true)}
             title={update.candidates.map(c => `${c.ref}: v${update.current?.version} → v${c.version || "?"} · ${c.ahead} commit${c.ahead === 1 ? "" : "s"}`).join("\n")}>update</Btn>
    : checkMsg
      ? <span title={checkMsg.text}
              style={{ color: checkMsg.error ? C.red : C.green, fontFamily: C.ff, fontSize: "12px",
                       maxWidth: "320px", overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}>
          {checkMsg.text}
        </span>
    : <Btn sm v="ghost" busy={checking} onClick={checkUpdates}
           title="Ask the server to fetch origin now and look for a newer version">check updates</Btn>;

  // Stop/ssl poll the project-level status endpoint; compose down has its own path.
  // (Deploys, exec, and installs stream over WebSockets, not polled.)
  const statusPath = (log) => log.kind === "compose"
    ? `/projects/${log.project}/compose/status`
    : `/projects/${log.project}/status`;

  const startPolling = useCallback((log) => {
    if (pollRef.current) clearInterval(pollRef.current);
    pollRef.current = setInterval(async () => {
      try {
        const d = await client.get(statusPath(log));
        setActiveLog(l => l ? { ...l, status: d.status, logs: d.logs, operation: d.operation || l.operation } : null);
        if (d.status !== "running") {
          clearInterval(pollRef.current); pollRef.current = null;
          fetchProjects();
        }
      } catch {}
    }, POLL_MS);
  }, [client, fetchProjects]);

  const handleOperation = useCallback((log) => {
    setActiveLog(log);
    if (log.status === "running") startPolling(log);
  }, [startPolling]);

  // A project's own op log (stop/restart/restore) is superseded by a deploy stream on the
  // same project — but another project's log is not, so only that one is dropped.
  const dropLogFor = useCallback((name) => {
    if (activeLogRef.current?.project !== name) return;
    if (pollRef.current) { clearInterval(pollRef.current); pollRef.current = null; }
    setActiveLog(null);
  }, []);

  const closeStream = useCallback((name) => {
    setStreams(s => { const { [name]: _gone, ...rest } = s; return rest; });
  }, []);

  const handleInstalled = useCallback((data) => {
    const name = data.project.name;
    // A project the list already knows is updated in place — its position is the server's
    // stored display_order now, so a redeploy must not jump it to the top. A brand new one
    // does go on top, which is exactly where the server's next_display_order puts it too.
    // The deploy responses leave the admin-only backup policy out of `backup`, so an existing
    // card keeps the summary it had until the next list fetch brings the full one.
    setProjects(p => p.some(x => x.name === name)
      ? p.map(x => (x.name === name ? { ...data.project, backup: x.backup ?? data.project.backup } : x))
      : [data.project, ...p]);
    // Every install streams over its WebSocket now (interactive drives install.sh first,
    // non-interactive just watches the build). Hand off to that project's InstallPane.
    dropLogFor(name);
    setStreams(s => ({
      ...s,
      [name]: { wsPath: data.ws_path, interactive: data.job?.status === "waiting_interactive" },
    }));
    // Leave the Deploy / Plugins tab for Projects, where the new card and its log are.
    setShowDeploy(false); setShowPlugins(false);
  }, [dropLogFor]);

  // Stream an already-launched deploy/rollback job (WS /projects/{name}/deploy) in the
  // project's InstallPane — used by a rollback from the VersionsModal (no new project object).
  const handleDeployStream = useCallback(({ project, wsPath }) => {
    dropLogFor(project);
    setStreams(s => ({ ...s, [project]: { wsPath, interactive: false } }));
  }, [dropLogFor]);

  // The build streamed to completion over the install WebSocket — refresh the project
  // list so its status (running / failed) updates. The pane stays open showing the log.
  const handleInstallExit = useCallback((code) => {
    fetchProjects();
  }, [fetchProjects]);

  const handleAbort = async () => {
    if (!activeLog) return;
    const abortPath = activeLog.kind === "compose"
      ? `/projects/${activeLog.project}/compose/abort`
      : `/projects/${activeLog.project}/abort`;
    try {
      const d = await client.post(abortPath);
      setActiveLog(l => l ? { ...l, status: "aborted", logs: d.logs || d.message || l.logs } : null);
      if (pollRef.current) { clearInterval(pollRef.current); pollRef.current = null; }
    } catch (e) {
      setActiveLog(l => l ? { ...l, logs: (l.logs || "") + `\n✗ abort failed: ${e.message}` } : null);
    }
  };

  useEffect(() => () => { if (pollRef.current) clearInterval(pollRef.current); }, []);

  const healthColor = health === "ok" ? C.green : health === "unreachable" ? C.red : C.amber;

  // The left-rail panels are mutually exclusive and replace the projects view. Keeping the
  // reset in one place means adding a panel is one setter here rather than an edit inside
  // every other nav item's onClick. `showOnly()` with no setter is the Projects view.
  const PANELS = [setShowTokens, setShowDeploy, setShowPlugins, setShowNodes];
  const showOnly = (setter) => { PANELS.forEach(set => set(set === setter)); };

  const projectsView = !showTokens && !showDeploy && !showPlugins && !showNodes;
  const sectionTitle = showTokens ? "Tokens"
    : showNodes ? "Nodes"
    : showDeploy ? `Deploy from ${{ files: "folder", git: "git", image: "image", backup: "backup" }[deployMode]}`
    : showPlugins ? "Plugins"
    : `Projects (${projects.length})`;

  // ── Manual ordering (HTML5 drag & drop, persisted by PUT /projects/order) ──
  // The cards reorder live as you drag over them; the arrangement is saved once, on drop.
  const persistOrder = async (names, items) => {
    try { await client.put("/projects/order", { names, items }); setOrderErr(""); }
    catch (e) { setOrderErr(`could not save the order: ${e.message}`); fetchProjects(); }
  };

  // The manual order is a sequence of keys — `project:{name}` and, for a project with a
  // backups card, `backup:{name}` (the tile view drags those on their own). During a drag
  // `dragSeq` holds the live sequence; `dragNameRef` is the source of truth for which key is
  // dragged (dragover can fire before React has re-rendered, and drop + dragend both land
  // here), `dragSeqRef` mirrors `dragSeq` for endDrag; `dragName` only drives the styling.
  const startDrag = (key) => (e, node) => {
    dragNameRef.current = key;
    setDragName(key);
    dragSeqRef.current = manualSeq;
    setDragSeq(manualSeq);
    dragFromRef.current = manualSeq.map(seqKey).join("\u0000");
    try {
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("text/plain", key);    // Firefox ignores a drag with no payload
      if (node) e.dataTransfer.setDragImage(node, 24, 24);
    } catch { /* older browsers — the drag still works, it just looks plainer */ }
  };

  const dragOverCard = (key) => (e) => {
    const dragged = dragNameRef.current;
    if (!dragged) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = "move";
    if (dragged === key) return;
    // Insert before or after the hovered card depending on which half the pointer is in —
    // a plain swap oscillates when the two cards have different heights. Tiles flow left
    // to right, so there it is the horizontal half. The list draws a backups card inside its
    // project's, so there a project and the backups entry right after it move as one.
    const rect = e.currentTarget.getBoundingClientRect();
    const after = tiles ? e.clientX > rect.left + rect.width / 2 : e.clientY > rect.top + rect.height / 2;
    const next = moveInSeq(dragSeqRef.current || manualSeq, dragged, key, after, !tiles);
    if (next !== dragSeqRef.current) { dragSeqRef.current = next; setDragSeq(next); }
  };

  const endDrag = () => {
    if (!dragNameRef.current) return;
    dragNameRef.current = null;
    setDragName(null);
    const seq = dragSeqRef.current;
    dragSeqRef.current = null;
    setDragSeq(null);
    if (!seq || seq.map(seqKey).join("\u0000") === dragFromRef.current) return;
    // Write the dropped positions into `projects`, so manualSeq is the dropped order at once.
    const pos = {};
    seq.forEach((e, i) => { pos[seqKey(e)] = i; });
    setProjects(ps => ps
      .map(p => ({ ...p, display_order: pos[`project:${p.name}`] ?? p.display_order,
                   backup_display_order: pos[`backup:${p.name}`] ?? null }))
      .sort((a, b) => a.display_order - b.display_order || a.name.localeCompare(b.name)));
    persistOrder(seq.filter(e => e.kind === "project").map(e => e.p.name),
                 seq.map(e => ({ kind: e.kind, name: e.p.name })));
  };

  // ── Sorting ───────────────────────────────────────────────────────────────
  // `projects` always stays in the server's manual order; only `displayed` is re-sorted, so
  // switching back to "manual" shows the saved arrangement again.
  const displayed = useMemo(() => {
    if (sortMode === "manual") return projects;
    const byName = (a, b) => a.name.localeCompare(b.name);
    const ps = projects.slice();
    if (sortMode === "name") return ps.sort(byName);
    if (sortMode === "deployed") return ps.sort((a, b) => {
      const ta = a.last_deployed_at ? utcDate(a.last_deployed_at).getTime() : -Infinity;
      const tb = b.last_deployed_at ? utcDate(b.last_deployed_at).getTime() : -Infinity;
      return tb - ta || byName(a, b);   // newest first, never-deployed last
    });
    const rank = (p) => { const i = SOURCE_ORDER.indexOf(p.source); return i < 0 ? SOURCE_ORDER.length : i; };
    return ps.sort((a, b) => rank(a) - rank(b) || byName(a, b));
  }, [projects, sortMode]);
  // What the list renders. Normally one entry per project, its backups card riding under it.
  // The machine sort instead groups by where things physically are: a project under the machine
  // that runs it, its backups card — a separate entry — under the machine that stores them.
  // The manual sequence (see startDrag): projects in the server's order, and each backups
  // card either right after its project (backup_display_order null) or at its own stored
  // position on display_order's scale.
  const manualSeq = useMemo(() => {
    const seq = [];
    const placed = [];
    for (const p of projects) {
      seq.push({ kind: "project", p, at: p.display_order ?? 0 });
      if (!hasBackupCard(p)) continue;
      if (p.backup_display_order == null) seq.push({ kind: "backup", p, at: p.display_order ?? 0 });
      else placed.push({ kind: "backup", p, at: p.backup_display_order });
    }
    placed.sort((a, b) => a.at - b.at);
    for (const b of placed) {
      const i = seq.findIndex(e => e.at > b.at);
      seq.splice(i < 0 ? seq.length : i, 0, b);
    }
    return seq;
  }, [projects]);
  const entries = useMemo(() => {
    if (sortMode === "manual") {
      const seq = dragSeq || manualSeq;
      // Tiles draw a backups card as an entry of its own; the list keeps it in its project's.
      return tiles ? seq : seq.filter(e => e.kind === "project").map(e => ({ ...e, withBackup: true }));
    }
    if (sortMode !== "machine")
      return displayed.map(p => ({ kind: "project", p, withBackup: true }));
    const list = [];
    for (const p of projects) {
      list.push({ kind: "project", p, machine: p.node || null });
      if (hasBackupCard(p)) list.push({ kind: "backup", p, machine: backupMachine(p.backup) });
    }
    return list.sort((a, b) =>
      (a.machine ? 1 : 0) - (b.machine ? 1 : 0)                // the main machine first
      || (a.machine || "").localeCompare(b.machine || "")     // then node by node
      || a.p.name.localeCompare(b.p.name)
      || (a.kind === "project" ? -1 : 1));                    // a project before its backups
  }, [displayed, projects, sortMode, manualSeq, dragSeq, tiles]);
  const canDrag = isAdmin && sortMode === "manual";
  const chooseSort = (mode) => {
    setSortMode(mode);
    if (mode === "manual") fetchProjects();   // reload the order saved on the server
  };
  const SORTS = [["manual", "manual", "the saved order — drag ⠿ to change it"],
                 ["name", "A–Z", "by name (temporary, not saved)"],
                 ["deployed", "last deploy", "most recently deployed first (temporary, not saved)"],
                 ["source", "install way", "folder · git · image · plugin (temporary, not saved)"],
                 ["machine", "machine", "the main machine first, then each node (temporary, not saved)"]];

  // ── Jump to a project (from the Nodes page) ───────────────────────────────
  // kind "backup" targets the project's backups card rather than the project card.
  const openProject = (name, kind = "project") => { showOnly(); setGlow({ name, kind, key: Date.now() }); };
  useEffect(() => {
    if (!glow) return;
    // Wait a frame so the Projects view has rendered the card before scrolling to it.
    const raf = requestAnimationFrame(() => {
      document.getElementById(`fh-${glow.kind}-${glow.name}`)?.scrollIntoView({ behavior: "smooth", block: "center" });
    });
    const done = setTimeout(() => setGlow(g => (g?.key === glow.key ? null : g)), 5000);
    return () => { cancelAnimationFrame(raf); clearTimeout(done); };
  }, [glow?.key]);   // eslint-disable-line react-hooks/exhaustive-deps

  // ── Where each project's log pane goes ────────────────────────────────────
  // A project's pane hangs off its own card. While a rail panel is up (or the project
  // isn't in this token's list) there is no card to hang it on, so it falls back to a
  // free-standing pane at the bottom — the old single-pane position.
  // A tile has no room for a log, so in the tile view every pane goes under the grid too.
  const visibleProjects = new Set(projectsView && !tiles ? projects.map(p => p.name) : []);
  const hasLog = (name) => !!streams[name] || activeLog?.project === name;
  const orphanStreams = Object.keys(streams).filter(n => !visibleProjects.has(n));

  const projectPane = (name, attached) => {
    const stream = streams[name];
    if (stream) return (
      <InstallPane token={token} wsPath={stream.wsPath} project={name}
                   interactive={stream.interactive} attached={attached}
                   onExit={handleInstallExit} onClose={() => closeStream(name)} />
    );
    if (activeLog?.project === name) return (
      <LogPane log={activeLog} attached={attached} onAbort={handleAbort}
               onClose={() => { setActiveLog(null); if (pollRef.current) { clearInterval(pollRef.current); pollRef.current = null; } }} />
    );
    return null;
  };

  return (
    <div style={{ minHeight: "100vh", background: C.bg, color: C.txt, fontFamily: C.ff }}>
      {/* Left nav rail (Grafana-style) */}
      <nav className={`fh-rail${railOpen ? " open" : ""}`} style={{
        position: "fixed", top: 0, left: 0, bottom: 0, width: "240px", zIndex: 60,
        background: C.s2, borderRight: `1px solid ${C.bd}`,
        display: "flex", flexDirection: "column", padding: "14px 12px", overflowY: "auto",
      }}>
        {/* Brand */}
        <div style={{ display: "flex", alignItems: "center", gap: "9px", padding: "4px 8px 12px" }}>
          <span style={{ color: C.brand, fontSize: "19px", fontWeight: 700, letterSpacing: "-0.3px" }}>freeholdy</span>
        </div>
        {version && (
          <div style={{ margin: "0 8px 14px", alignSelf: "flex-start", color: C.muted, fontSize: "12px", fontWeight: 600, padding: "3px 8px", border: `1px solid ${C.bd}`, borderRadius: "7px" }}>
            v{version.version} · {version.type}
          </div>
        )}
        {/* Nav */}
        <div style={{ flex: 1 }}>
          <NavGroup>
            <NavItem icon="▣" label="Projects" active={projectsView}
              onClick={() => { showOnly(); setRailOpen(false); }} />
            {isAdmin && (
              <NavItem icon="🖧" label="Nodes" active={showNodes}
                title="Other machines that run projects for this server, connected over WireGuard"
                onClick={() => { showOnly(setShowNodes); setRailOpen(false); }} />
            )}
          </NavGroup>
          {/* Creating projects, installing plugins, the server SSH key and token management
              are all admin-only on the API — a guest never sees them. Backups have no tab:
              a project's are opened from its card, the database's from the main machine card
              on the Nodes page. The three deploy items share one DeployForm panel. */}
          {isAdmin && (<>
            <NavGroup label="DEPLOY">
              {[["files", "From folder", "Upload files or a folder — a Dockerfile or docker-compose.yml is detected and deployed"],
                ["git", "From git", "Clone a git repository and deploy it; redeploy later from the same origin"],
                ["image", "From image", "Upload a docker image archive (docker save) and run it"],
                ["backup", "From backup", "Create a new project from a backup archive: images, volumes and env, renamed for the new name"]].map(([m, label, title]) => (
                <NavItem key={m} icon={<NavIcon path={SOURCE[m === "files" ? "folder" : m].path} />} label={label}
                  active={showDeploy && deployMode === m} title={title}
                  onClick={() => { showOnly(setShowDeploy); setDeployMode(m); setRailOpen(false); }} />
              ))}
              <NavItem icon={<NavIcon path={SOURCE.plugin.path} />} label="Plugins" active={showPlugins}
                title="Install a pre-packaged project from the server's plugin catalogue"
                onClick={() => { showOnly(setShowPlugins); setRailOpen(false); }} />
            </NavGroup>
            <NavGroup label="ACCESS">
              <NavItem icon="⚿" label="Tokens" active={showTokens}
                title="Mint and revoke API tokens, including guest tokens scoped to one project"
                onClick={() => { showOnly(setShowTokens); setRailOpen(false); }} />
              <NavItem icon="🔑" label="Git key"
                title="Get the server's GitHub SSH public key to add to GitHub for cloning private repos"
                onClick={() => { setShowGitKey(true); setRailOpen(false); }} />
              <NavItem icon="✦" label="AI Client"
                title="Install fhcli and the freeholdy Claude Code plugin on your own computer — the same one-liner the server install printed"
                onClick={() => { setShowClient(true); setRailOpen(false); }} />
            </NavGroup>
          </>)}
        </div>
        {/* Footer */}
        <div style={{ borderTop: `1px solid ${C.bd}`, paddingTop: "8px" }}>
          <NavItem icon="↻" label="Refresh" onClick={() => { checkHealth(); fetchProjects(); }} />
          <NavItem icon="⎋" label="Logout" onClick={onLogout} />
        </div>
      </nav>

      {railOpen && (
        <div onClick={() => setRailOpen(false)} style={{ position: "fixed", inset: 0, background: "rgba(0,0,0,.5)", zIndex: 55 }} />
      )}

      {/* Main column (shifts right of the rail) */}
      <div className="fh-main" style={{ marginLeft: "240px", minHeight: "100vh" }}>
        {/* Slim top bar */}
        <div style={{ background: C.s1, borderBottom: `1px solid ${C.bd}`, padding: "0 20px", display: "flex", alignItems: "center", justifyContent: "space-between", height: "54px", position: "sticky", top: 0, zIndex: 50 }}>
          <div style={{ display: "flex", alignItems: "center", gap: "12px" }}>
            <button className="fh-burger" onClick={() => setRailOpen(o => !o)} style={{ display: "none", alignItems: "center", justifyContent: "center", background: "transparent", border: `1px solid ${C.bd}`, borderRadius: "10px", color: C.muted, fontSize: "16px", padding: "4px 9px", cursor: "pointer" }}>☰</button>
            <span style={{ color: C.txt, fontSize: "15px", fontWeight: 600 }}>{sectionTitle}</span>
          </div>
          <div style={{ display: "flex", alignItems: "center", gap: "12px" }}>
            {updateButton}
            <span style={{ color: healthColor, fontFamily: C.ff, fontSize: "12px", display: "flex", alignItems: "center", gap: "5px" }}>
              <span style={{ fontSize: "9px" }}>●</span>api {health ?? "checking…"}
            </span>
            {role === "guest" && (
              <>
                <span style={{ width: 1, height: 14, background: C.bd, display: "inline-block" }} />
                <span title={`This token is limited to: ${(me?.projects || []).join(", ") || "nothing"}`}
                  style={{ color: C.amber, background: C.amberFill, border: `1px solid ${C.amberBd}`, fontSize: "11px", letterSpacing: "0.08em", padding: "1px 7px", borderRadius: "7px" }}>
                  guest · {(me?.projects || []).length === 1 ? me.projects[0] : `${(me?.projects || []).length} projects`}
                </span>
              </>
            )}
            <span style={{ width: 1, height: 14, background: C.bd, display: "inline-block" }} />
            {role === "guest"
              ? <span style={{ color: C.dim, fontSize: "12px" }}>{DOMAIN}</span>
              : <button onClick={() => setShowBaseDomain(true)} title="Change the server's base domain"
                  style={{ background: "transparent", border: "none", padding: 0, color: C.dim, fontFamily: C.ff, fontSize: "12px", cursor: "pointer", textDecoration: "underline dotted", textUnderlineOffset: "3px" }}>
                  {DOMAIN}
                </button>}
          </div>
        </div>

        {/* Content */}
        <div style={{ maxWidth: 1260, margin: "0 auto", padding: "18px 22px" }}>
          {showDeploy && deployMode === "backup" && (
            <div style={{ background: C.s1, border: `1px solid ${C.bd}`, borderRadius: "14px", padding: "18px", marginBottom: "12px", boxShadow: C.shadow }}>
              <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", marginBottom: "14px" }}>
                <span style={{ color: C.txt, fontFamily: C.ff, fontSize: "13px", letterSpacing: "0.1em", fontWeight: 600 }}>DEPLOY FROM A BACKUP</span>
                <Btn v="ghost" sm onClick={() => showOnly()}>✕</Btn>
              </div>
              <BackupDeploy token={token} onDeployed={handleInstalled} />
            </div>
          )}
          {showDeploy && deployMode !== "backup" && (
            <DeployForm key={deployMode} token={token} mode={deployMode}
              onDeployed={handleInstalled}
              onSynced={() => { showOnly(); fetchProjects(); }}
              onCancel={() => showOnly()} />
          )}

          {showPlugins && (
            <PluginPanel token={token} onInstalled={handleInstalled} onCancel={() => showOnly()} />
          )}

          {showNodes && <NodesPanel token={token} role={role} projects={projects} onOpenProject={openProject} />}

          {showTokens && (
            <TokensPanel token={token} projects={projects} me={me} onCancel={() => setShowTokens(false)} />
          )}

          {/* The deployed-projects list shows only in the Projects view — every other tab
              replaces it with its own panel (above). */}
          {projectsView && (
            loading ? (
              <div style={{ color: C.muted, fontFamily: C.ff, fontSize: "13px", padding: "24px 0" }}>loading projects…</div>
            ) : projects.length === 0 ? (
              <div style={{ border: `1px dashed ${C.bd}`, borderRadius: "14px", padding: "40px", textAlign: "center", color: C.dim, fontFamily: C.ff, fontSize: "13px" }}>
                {isAdmin
                  ? <>no projects yet — deploy one from the <span style={{ color: C.txt }}>DEPLOY</span> group in the sidebar (folder, git, image or a plugin)</>
                  : <>this token is not scoped to any project — ask the server's operator</>}
              </div>
            ) : (<>
              {/* Pinned under the sticky top bar (54px); the page background hides the cards
                  scrolling beneath it. */}
              <div style={{ display: "flex", alignItems: "center", gap: "6px", marginBottom: "4px", flexWrap: "wrap", position: "sticky", top: "54px", zIndex: 40, background: C.bg, padding: "8px 0 6px" }}>
                <span style={{ color: C.dim, fontFamily: C.ff, fontSize: "12px", marginRight: "2px" }}>sort</span>
                {SORTS.map(([mode, label, title]) => (
                  <Btn key={mode} sm v={sortMode === mode ? "blue" : "ghost"} title={title}
                       onClick={() => chooseSort(mode)}>{label}</Btn>
                ))}
                <span style={{ flex: 1 }} />
                {[["list", "list view — wide cards"], ["tiles", "tile view — square tiles"]].map(([v, title]) => (
                  <Btn key={v} sm v={viewMode === v ? "blue" : "ghost"} title={title} onClick={() => chooseView(v)}
                       style={{ width: "32px", height: "28px", padding: 0, display: "inline-flex", alignItems: "center", justifyContent: "center" }}>
                    <ActIcon k={v} size={15} />
                  </Btn>
                ))}
              </div>
              <Err msg={orderErr} />
              {/* The tile view: the same entries (same sorts) as TILE_SIZE squares in a grid
                  whose column count follows the window width. Every grid cell is one tile;
                  a machine-sort heading spans a whole row. */}
              {tiles && (
                <div style={{ display: "grid", gridTemplateColumns: `repeat(auto-fill, minmax(min(100%, ${TILE_SIZE}px), ${TILE_SIZE}px))`, gap: "12px", alignItems: "start" }}>
                  {entries.map((e, i) => {
                    const p = e.p;
                    const glowFor = (kind) => glow?.name === p.name && glow.kind === kind && (
                      <div key={glow.key} className="fh-glow"
                           style={{ position: "absolute", inset: 0, borderRadius: "14px", pointerEvents: "none", zIndex: 1 }} />
                    );
                    const heading = sortMode === "machine" && (i === 0 || (e.machine || "") !== (entries[i - 1].machine || "")) && (
                      <div key={`h:${e.machine || ""}`} style={{ gridColumn: "1 / -1", display: "flex", alignItems: "center", gap: "8px", margin: i === 0 ? "2px 0 0" : "10px 0 0", color: e.machine ? C.purple : C.money, fontFamily: C.ff, fontSize: "12px", letterSpacing: "0.08em", fontWeight: 600 }}>
                        <span>{e.machine ? `🖧 node ${e.machine}` : "▣ main machine"}</span>
                        <span style={{ flex: 1, height: 1, background: C.bd }} />
                      </div>
                    );
                    const backupTile = (
                      <div key={`backup:${p.name}`} id={`fh-backup-${p.name}`} style={{ position: "relative" }}
                           onDragOver={canDrag ? dragOverCard(`backup:${p.name}`) : undefined}
                           onDrop={canDrag ? (ev) => { ev.preventDefault(); endDrag(); } : undefined}>
                        {glowFor("backup")}
                        <BackupCard view="tile" project={p} token={token} role={role}
                                    dragging={dragName === `backup:${p.name}`}
                                    onDragStart={canDrag ? startDrag(`backup:${p.name}`) : undefined}
                                    onDragEnd={endDrag}
                                    onStream={handleDeployStream} onRefresh={fetchProjects} />
                      </div>
                    );
                    if (e.kind === "backup") return <Fragment key={`backup:${p.name}`}>{heading}{backupTile}</Fragment>;
                    return (
                      <Fragment key={p.name}>
                        {heading}
                        <div id={`fh-project-${p.name}`} style={{ position: "relative" }}
                             onDragOver={canDrag ? dragOverCard(`project:${p.name}`) : undefined}
                             onDrop={canDrag ? (ev) => { ev.preventDefault(); endDrag(); } : undefined}>
                          {glowFor("project")}
                          <ProjectCard view="tile" project={p} token={token} role={role} hasLog={hasLog(p.name)}
                            dragging={dragName === `project:${p.name}`}
                            onDragStart={canDrag ? startDrag(`project:${p.name}`) : undefined}
                            onDragEnd={endDrag}
                            onOperation={handleOperation}
                            onRefresh={fetchProjects}
                            onDeploy={handleInstalled}
                            onStream={handleDeployStream}
                            onRemoved={(name) => { setProjects(ps => ps.filter(x => x.name !== name)); if (activeLog?.project === name) setActiveLog(null); closeStream(name); }} />
                        </div>
                        {e.withBackup && hasBackupCard(p) && backupTile}
                      </Fragment>
                    );
                  })}
                </div>
              )}
              {!tiles && entries.map((e, i) => {
                const p = e.p;
                // The glow is an overlay outside the card, whose overflow: hidden would clip
                // a shadow; bottom: 10px skips the card's margin.
                const glowFor = (kind) => glow?.name === p.name && glow.kind === kind && (
                  <div key={glow.key} className="fh-glow"
                       style={{ position: "absolute", top: 0, left: 0, right: 0, bottom: "10px", borderRadius: "14px", pointerEvents: "none", zIndex: 1 }} />
                );
                const backupCard = (
                  <div id={`fh-backup-${p.name}`} style={{ position: "relative" }}>
                    {glowFor("backup")}
                    <BackupCard project={p} token={token} role={role}
                                onStream={handleDeployStream} onRefresh={fetchProjects} />
                  </div>
                );
                const heading = sortMode === "machine" && (i === 0 || (e.machine || "") !== (entries[i - 1].machine || "")) ? (
                  <div style={{ display: "flex", alignItems: "center", gap: "8px", margin: i === 0 ? "2px 0 8px" : "16px 0 8px", color: e.machine ? C.purple : C.money, fontFamily: C.ff, fontSize: "12px", letterSpacing: "0.08em", fontWeight: 600 }}>
                    <span>{e.machine ? `🖧 node ${e.machine}` : "▣ main machine"}</span>
                    <span style={{ flex: 1, height: 1, background: C.bd }} />
                  </div>
                ) : null;
                if (e.kind === "backup") return (
                  <div key={`backup:${p.name}`}>{heading}{backupCard}</div>
                );
                return (
                // The wrapper carries the drop target; `key` stays the project name so a
                // reorder moves the DOM node instead of remounting it — which is what keeps
                // an attached InstallPane's WebSocket alive while you drag.
                <div key={p.name} onDragOver={canDrag ? dragOverCard(`project:${p.name}`) : undefined}
                     onDrop={canDrag ? (ev) => { ev.preventDefault(); endDrag(); } : undefined}>
                  {heading}
                  <div id={`fh-project-${p.name}`} style={{ position: "relative" }}>
                    {glowFor("project")}
                    <ProjectCard project={p} token={token} role={role}
                      dragging={dragName === `project:${p.name}`}
                      onDragStart={canDrag ? startDrag(`project:${p.name}`) : undefined}
                      onDragEnd={endDrag}
                      pane={projectPane(p.name, true)}
                      onOperation={handleOperation}
                      onRefresh={fetchProjects}
                      onDeploy={handleInstalled}
                      onStream={handleDeployStream}
                      onRemoved={(name) => { setProjects(ps => ps.filter(x => x.name !== name)); if (activeLog?.project === name) setActiveLog(null); closeStream(name); }} />
                  </div>
                  {/* A project's backups: a card of their own, right under the project's
                      (the machine sort places it as an entry of its own instead). */}
                  {e.withBackup && hasBackupCard(p) && backupCard}
                </div>
                );
              })}
            </>)
          )}

          {projectsView && !loading && orphanSets.length > 0 && (
            <>
              <div style={{ display: "flex", alignItems: "center", gap: "8px", margin: "18px 0 8px", color: C.amber, fontFamily: C.ff, fontSize: "12px", letterSpacing: "0.08em", fontWeight: 600 }}>
                <span>BACKUPS OF DELETED PROJECTS</span>
                <span style={{ flex: 1, height: 1, background: C.bd }} />
              </div>
              {tiles ? (
                <div style={{ display: "grid", gridTemplateColumns: `repeat(auto-fill, minmax(min(100%, ${TILE_SIZE}px), ${TILE_SIZE}px))`, gap: "12px", alignItems: "start" }}>
                  {orphanSets.map(x => <OrphanSetCard key={x.id} view="tile" set={x} token={token} onChanged={fetchOrphanSets} onDeployed={handleInstalled} />)}
                </div>
              ) : orphanSets.map(x => <OrphanSetCard key={x.id} set={x} token={token} onChanged={fetchOrphanSets} onDeployed={handleInstalled} />)}
            </>
          )}

          {/* Logs whose card is not on screen — a stream started while another panel is up,
              or a project this view is not rendering — keep their free-standing pane here. */}
          {/* In the tile view this is where every project's log goes. */}
          {orphanStreams.map(name => <div key={name} id={`fh-pane-${name}`}>{projectPane(name, false)}</div>)}
          {activeLog && !visibleProjects.has(activeLog.project) && !streams[activeLog.project]
            && <div id={`fh-pane-${activeLog.project}`}>{projectPane(activeLog.project, false)}</div>}
        </div>
      </div>

      {showGitKey && <GitKeyModal token={token} onClose={() => setShowGitKey(false)} />}
      {showClient && <ClientInstallModal token={token} onClose={() => setShowClient(false)} />}
      {showBaseDomain && <BaseDomainModal token={token} onClose={() => setShowBaseDomain(false)} />}
      {showUpdate && update && (
        <UpdateModal update={update} fresh={updateFresh} health={health} onStart={startUpdate}
                     onReload={() => window.location.reload()} onClose={() => setShowUpdate(false)} />
      )}
    </div>
  );
};

// ── App root ──────────────────────────────────────────────────────────────────
// Capture a token handed in via the /token/{TOKEN} deep link: store it like a normal
// login, then strip it from the address bar / history so it isn't left lying around.
const tokenFromPath = () => {
  const m = window.location.pathname.match(/^\/token\/(.+)$/);
  if (!m) return "";
  const t = decodeURIComponent(m[1]).trim();
  if (t) localStorage.setItem("freeholdy_token", t);
  window.history.replaceState(null, "", "/");  // back to the app root, token-free URL
  return t;
};

export default function App() {
  const [token, setToken] = useState(() => tokenFromPath() || localStorage.getItem("freeholdy_token") || "");

  if (!token) return <LoginScreen onAuth={(t) => { localStorage.setItem("freeholdy_token", t); setToken(t); }} />;

  return (
    <>
      <style>{`
        @import url('https://fonts.googleapis.com/css2?family=Inter:wght@400;500;600;700&family=JetBrains+Mono:wght@400;500&family=Roboto+Mono:wght@400;500&display=swap');
        *, *::before, *::after { box-sizing: border-box; margin: 0; padding: 0; }
        html, body { background: #0F1421; }
        body { -webkit-font-smoothing: antialiased; text-rendering: optimizeLegibility; color: #E9EDF5; }
        ::-webkit-scrollbar { width: 8px; height: 8px; }
        ::-webkit-scrollbar-track { background: #1C2334; }
        ::-webkit-scrollbar-thumb { background: #3D4964; border-radius: 8px; }
        ::-webkit-scrollbar-thumb:hover { background: #4E5C7D; }
        input::placeholder, textarea::placeholder { color: #657089; }
        input:focus, textarea:focus { border-color: #5B9EFF !important; box-shadow: 0 0 0 3px rgba(91,158,255,.35); }
        select option { background: #161C2B; color: #E9EDF5; }
        a { transition: color .15s; }
        a:hover { color: #5B9EFF; }
        button { transition: background .12s, color .12s, opacity .12s, box-shadow .12s; }
        button:hover:not(:disabled) { filter: brightness(1.12); }
        .fh-nav:not(.fh-active):hover { background: #242D40; color: #E9EDF5; }
        .fh-item:hover:not(:disabled) { background: #242D40; }
        .fh-rail { transition: transform .2s ease; }
        .fh-glow { animation: fh-glow 5s ease-out forwards; }
        .fh-pulse { animation: fh-pulse 1.6s ease-in-out infinite; }
        @keyframes fh-pulse { 0%, 100% { opacity: 1; } 50% { opacity: .45; } }
        @keyframes fh-glow {
          0%   { opacity: 1; box-shadow: 0 0 0 2px #4EB06B, 0 0 30px 8px rgba(78,176,107,.55); }
          100% { opacity: 0; box-shadow: 0 0 0 2px #4EB06B, 0 0 30px 8px rgba(78,176,107,.55); }
        }
        @media (max-width: 820px) {
          .fh-rail { transform: translateX(-100%); }
          .fh-rail.open { transform: translateX(0); box-shadow: 0 0 40px rgba(0,0,0,.6); }
          .fh-main { margin-left: 0 !important; }
          .fh-burger { display: inline-flex !important; }
        }
      `}</style>
      <Dashboard token={token} onLogout={() => { localStorage.removeItem("freeholdy_token"); setToken(""); }} />
    </>
  );
}
