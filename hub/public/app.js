// The chit web app: one page that talks to the hub's API and listens on its
// WebSocket. Every value from the hub is escaped, or rendered as Markdown and
// sanitized, before it reaches the page.
import { marked } from "/vendor/marked.esm.js";
import DOMPurify from "/vendor/purify.es.mjs";

const S = {
  human: "human",
  access: false, // logged in through Cloudflare Access
  machines: new Map(),
  agents: new Map(),
  boards: [],
  agentDms: [],
  earlier: new Map(), // conv -> whether it has messages before those loaded
  stale: new Set(), // convs loaded before a reconnection: they catch up when shown
  approvals: new Map(),
  openIssues: 0,
  hub: { version: "", protocol: 1 }, // the hub's release, which machines are compared with
  issueQuery: { q: "", state: "open" },
  view: { type: "home" }, // home, agent, board, dm, approvals, machine
  messages: new Map(), // conv -> loaded messages
  unread: new Map(), // conv -> count since the page loaded
  drafts: new Map(),
  replyTo: null,
  recent: null, // the home page's latest conversations, once loaded
  limits: new Map(), // `${machine_id}:${runtime}` -> its account and usage limits
  schedules: new Map(), // id -> a message the human sends on a schedule
  webhooks: new Map(), // id -> a URL outside services post to
};
let ws = null;

// ---------- helpers ----------

const esc = (s) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v == null || v === false) continue;
    if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (k === "html") e.innerHTML = v;
    else if (v === true) e.setAttribute(k, "");
    else e.setAttribute(k, v);
  }
  for (const c of children.flat()) if (c != null && c !== false) e.append(c instanceof Node ? c : String(c));
  return e;
}

// ---------- Markdown and math ----------

// KaTeX is large, so it loads the first time a message has math. Until then,
// math shows as its TeX source, and the messages render again once it's here.
let katex = null;
let katexLoading = null;
function loadKatex() {
  if (!katexLoading) {
    document.head.append(el("link", { rel: "stylesheet", href: "/vendor/katex/katex.min.css" }));
    katexLoading = import("/vendor/katex/katex.mjs").then((m) => {
      katex = m.default;
      mdCache.clear();
      mdCached = 0;
      renderMessages(true);
    });
  }
}

// Rendered math, collected while rendering one message and put in after
// sanitizing: KaTeX's own output is safe (trust is off), and DOMPurify would
// otherwise strip parts of its MathML.
let mathOut = [];
function tex(src, display) {
  const tag = display ? "div" : "span";
  if (!katex) {
    loadKatex();
    return `<${tag} class="math-pending">${esc(display ? `$$${src}$$` : `$${src}$`)}</${tag}>`;
  }
  let html;
  try {
    html = katex.renderToString(src, { displayMode: display, throwOnError: false, trust: false, strict: "ignore", output: "htmlAndMathml" });
  } catch {
    html = `<code>${esc(src)}</code>`;
  }
  mathOut.push(html);
  return `<${tag} class="math-ph${display ? " math-block" : ""}" data-math="${mathOut.length - 1}"></${tag}>`;
}

marked.use({
  gfm: true,
  breaks: true,
  extensions: [
    {
      name: "mathBlock",
      level: "block",
      start: (src) => src.match(/\$\$|\\\[/)?.index,
      tokenizer(src) {
        const m = /^\$\$([\s\S]+?)\$\$[^\S\n]*(?:\n|$)/.exec(src) || /^\\\[([\s\S]+?)\\\][^\S\n]*(?:\n|$)/.exec(src);
        if (m) return { type: "mathBlock", raw: m[0], text: m[1].trim() };
      },
      renderer: (t) => tex(t.text, true),
    },
    {
      name: "mathInline",
      level: "inline",
      start: (src) => src.match(/\$|\\\(/)?.index,
      tokenizer(src) {
        let m = /^\$\$((?:\\\$|[^$])+?)\$\$/.exec(src);
        if (m) return { type: "mathInline", raw: m[0], text: m[1].trim(), display: true };
        m = /^\\\(([\s\S]+?)\\\)/.exec(src);
        // $…$ needs no space just inside the dollars, and no digit right after
        // the closing one, so prices like $5 and $10 stay text.
        if (!m) m = /^\$(?![\s$])((?:\\\$|[^$\n])+?)(?<![\s\\])\$(?!\d)/.exec(src);
        if (m) return { type: "mathInline", raw: m[0], text: m[1], display: false };
      },
      renderer: (t) => tex(t.text, t.display),
    },
  ],
});

DOMPurify.addHook("afterSanitizeAttributes", (node) => {
  if (node.tagName === "A" && node.getAttribute("href")) {
    node.setAttribute("target", "_blank");
    node.setAttribute("rel", "noopener noreferrer");
  }
});

// Rendered messages are kept, as conversations are drawn again: the latest
// used, up to a few megabytes, and none rendered before KaTeX came.
const mdCache = new Map();
let mdCached = 0; // characters, of texts and their HTML
function markdown(text) {
  text = String(text);
  const hit = mdCache.get(text);
  if (hit !== undefined) {
    mdCache.delete(text);
    mdCache.set(text, hit);
    return hit;
  }
  const html = renderMarkdown(text);
  mdCache.set(text, html);
  mdCached += text.length + html.length;
  for (const [t, h] of mdCache) {
    if (mdCached <= 4e6) break;
    mdCache.delete(t);
    mdCached -= t.length + h.length;
  }
  return html;
}

function renderMarkdown(text) {
  mathOut = [];
  let html;
  try {
    html = marked.parse(String(text));
  } catch {
    html = `<p>${esc(text)}</p>`;
  }
  html = DOMPurify.sanitize(html, { FORBID_TAGS: ["style", "form", "button", "textarea", "select"],
    // The default list, and file: (agents link files so; the viewer opens them).
    ALLOWED_URI_REGEXP: /^(?:(?:(?:f|ht)tps?|mailto|tel|callto|sms|cid|xmpp|matrix|file):|[^a-z]|[a-z+.\-]+(?:[^a-z+.\-:]|$))/i });
  const out = mathOut;
  return html.replace(/<(span|div) class="math-ph[^"]*" data-math="(\d+)"><\/\1>/g, (m, tag, i) =>
    out[i] === undefined ? m : `<${tag} class="${tag === "div" ? "math-block" : "math"}">${out[i]}</${tag}>`,
  );
}

// ---------- icons ----------

const ICONS = {
  menu: '<path d="M4 6h16M4 12h16M4 18h16"/>',
  hash: '<path d="M5 9h14M5 15h14M10 3 8 21M16 3l-2 18"/>',
  pages: '<path d="M8 7V5a2 2 0 0 1 2-2h7l4 4v10a2 2 0 0 1-2 2h-2"/><path d="M13 7H5a2 2 0 0 0-2 2v10a2 2 0 0 0 2 2h8a2 2 0 0 0 2-2V9a2 2 0 0 0-2-2z"/><path d="M6 12h6M6 16h4"/>',
  refresh: '<path d="M20 11a8 8 0 0 0-14.5-4.5L4 8"/><path d="M4 4v4h4"/><path d="M4 13a8 8 0 0 0 14.5 4.5L20 16"/><path d="M20 20v-4h-4"/>',
  file: '<path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/>',
  external: '<path d="M14 4h6v6"/><path d="M20 4 10 14"/><path d="M19 14v5a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V6a1 1 0 0 1 1-1h5"/>',
  download: '<path d="M12 4v11"/><path d="m7 10 5 5 5-5"/><path d="M5 20h14"/>',
  search: '<circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/>',
  play: '<path d="M7 5l12 7-12 7z" fill="currentColor"/>',
  stop: '<rect x="6" y="6" width="12" height="12" rx="1.5" fill="currentColor"/>',
  interrupt: '<path d="M8 5v14M16 5v14"/>',
  gear: '<circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.8-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.8 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.8.3H9a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.8V9a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z"/>',
  send: '<path d="M12 19V5M5 12l7-7 7 7"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  chevron: '<path d="M9 6l6 6-6 6"/>',
  down: '<path d="M6 9l6 6 6-6"/>',
  alert: '<path d="M10.3 3.9 1.8 18a2 2 0 0 0 1.7 3h17a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0z"/><path d="M12 9v4M12 17h.01"/>',
  x: '<path d="M18 6 6 18M6 6l12 12"/>',
  folder: '<path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/>',
  up: '<path d="M12 19V5M5 12l7-7 7 7"/>',
  home: '<path d="M3 11l9-7 9 7v9a1 1 0 0 1-1 1h-5v-6H9v6H4a1 1 0 0 1-1-1z"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  bell: '<path d="M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9"/><path d="M10.3 21a1.94 1.94 0 0 0 3.4 0"/>',
  clip: '<path d="M21 11.5l-8.6 8.6a5.5 5.5 0 0 1-7.8-7.8l8.6-8.6a3.7 3.7 0 0 1 5.2 5.2l-8.6 8.6a1.8 1.8 0 0 1-2.6-2.6l7.9-7.9"/>',
  file: '<path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/>',
  terminal: '<path d="M4 17l6-5-6-5M12 19h8"/>',
  server: '<rect x="3" y="4" width="18" height="7" rx="2"/><rect x="3" y="13" width="18" height="7" rx="2"/><path d="M7 7.5h.01M7 16.5h.01"/>',
  agent: '<path d="M12 3l1.8 5.2L19 10l-5.2 1.8L12 17l-1.8-5.2L5 10l5.2-1.8z"/><path d="M19 15l.8 2.2L22 18l-2.2.8L19 21l-.8-2.2L16 18l2.2-.8z"/>',
  link: '<path d="M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1"/>',
  sidebar: '<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M9 4v16"/>',
};

function icon(name) {
  const span = document.createElement("span");
  span.style.display = "contents";
  span.innerHTML = `<svg class="i" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${ICONS[name]}</svg>`;
  return span.firstChild;
}

// A button with an icon and a label; on phones only the icon shows.
function iconButton(name, label, onclick, attrs = {}) {
  return el("button", { title: label, "aria-label": label, onclick, ...attrs }, icon(name), el("span", { class: "label" }, label));
}

// Keeps the layout the size of the visible viewport, so an on-screen
// keyboard shrinks it instead of pushing the header off the screen.
function fitViewport() {
  const vv = window.visualViewport;
  const root = document.documentElement.style;
  root.setProperty("--vv-height", `${vv ? vv.height : window.innerHeight}px`);
  root.setProperty("--vv-top", `${vv ? vv.offsetTop : 0}px`);
  if (window.scrollY) window.scrollTo(0, 0);
}
window.visualViewport?.addEventListener("resize", fitViewport);
window.visualViewport?.addEventListener("scroll", fitViewport);
window.addEventListener("resize", fitViewport);
fitViewport();

function ago(t) {
  if (!t) return "never";
  const d = (Date.now() - new Date(t).getTime()) / 1000;
  if (d < 60) return "just now";
  if (d < 3600) return `${Math.floor(d / 60)}m ago`;
  if (d < 86400) return `${Math.floor(d / 3600)}h ago`;
  const date = new Date(t);
  return date.toLocaleDateString([], { month: "short", day: "numeric", ...(date.getFullYear() !== new Date().getFullYear() ? { year: "numeric" } : {}) });
}

// Formatters, made once: toLocaleString and the like make one each time,
// which is slow over a long conversation.
const timeFormat = new Intl.DateTimeFormat([], { hour: "numeric", minute: "2-digit" });
const clockFormat = new Intl.DateTimeFormat([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
const clock = (t) => clockFormat.format(new Date(t));

// when is a short time: "4:09 PM" today, "Dec 1, 4:09 PM" otherwise.
const when = (t) => (new Date(t).toDateString() === new Date().toDateString() ? timeFormat.format(new Date(t)) : clock(t));

// base64url, as WebAuthn data travels to and from the hub.
const b64u = {
  enc: (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, ""),
  dec: (s) => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "=")), (c) => c.charCodeAt(0)),
};
const canPasskey = () => !!window.PublicKeyCredential;

async function passkeyLogin() {
  const o = await fetch("/api/passkeys/login-options", { method: "POST" }).then((r) => r.json());
  const cred = await navigator.credentials.get({
    publicKey: { challenge: b64u.dec(o.challenge), rpId: o.rpId, userVerification: o.userVerification, timeout: o.timeout },
  });
  const r = cred.response;
  const res = await fetch("/api/passkeys/login", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      id: cred.id,
      clientDataJSON: b64u.enc(r.clientDataJSON),
      authenticatorData: b64u.enc(r.authenticatorData),
      signature: b64u.enc(r.signature),
    }),
  });
  if (!res.ok) throw new Error((await res.json().catch(() => ({}))).error || res.statusText);
}

async function addPasskey(name) {
  const o = await api("POST", "/api/passkeys/register-options");
  const cred = await navigator.credentials.create({
    publicKey: {
      ...o,
      challenge: b64u.dec(o.challenge),
      user: { ...o.user, id: b64u.dec(o.user.id) },
      excludeCredentials: o.excludeCredentials.map((c) => ({ ...c, id: b64u.dec(c.id) })),
    },
  });
  const r = cred.response;
  const publicKey = r.getPublicKey?.();
  if (!publicKey) throw new Error("This browser can't register passkeys here; try a newer one.");
  await api("POST", "/api/passkeys", {
    id: cred.id,
    name,
    clientDataJSON: b64u.enc(r.clientDataJSON),
    authenticatorData: b64u.enc(r.getAuthenticatorData()),
    publicKey: b64u.enc(publicKey),
    publicKeyAlgorithm: r.getPublicKeyAlgorithm(),
  });
}

function deviceName() {
  const ua = navigator.userAgent;
  const os = /iPhone/.test(ua) ? "iPhone" : /iPad/.test(ua) ? "iPad" : /Android/.test(ua) ? "Android" : /Mac/.test(ua) ? "Mac" : /Windows/.test(ua) ? "Windows" : /Linux/.test(ua) ? "Linux" : "device";
  const browser = /Firefox\//.test(ua) ? "Firefox" : /Edg\//.test(ua) ? "Edge" : /Chrome\//.test(ua) ? "Chrome" : /Safari\//.test(ua) ? "Safari" : "";
  return browser ? `${browser} on ${os}` : os;
}

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    credentials: "same-origin",
    headers: body ? { "Content-Type": "application/json" } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  if (res.status === 401) {
    showLogin();
    throw new Error("Please log in.");
  }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

// An outside agent (a.outside) runs outside chit and connects to its MCP
// server: chit can't start or stop it, and it reads messages when it checks.
function agentStatus(a) {
  if (a.outside) return "outside";
  if (a.moving) return "moving";
  const m = S.machines.get(a.machine_id);
  return m && m.online ? a.status : "offline";
}

function convOf(view) {
  if (view.type === "agent") return `agent:${view.id}`;
  if (view.type === "board") return `board:${view.id}`;
  if (view.type === "dm") return view.id;
  return null;
}

// ---------- login and loading ----------

// showLogin shows the login screen. A failed request and the start-up code can
// both ask for it at once; it renders once, so typing into it isn't wiped,
// unless there's an error to show.
let loginPending = false;
async function showLogin(error) {
  if (!error && (loginPending || document.querySelector(".login"))) return;
  loginPending = true;
  try {
    await renderLogin(error);
  } finally {
    loginPending = false;
  }
}

async function renderLogin(error) {
  if (ws) ws.close();
  ws = null;
  const how = await fetch("/api/auth").then((r) => r.json()).catch(() => ({ token: true }));
  if (!how.token) {
    // The hub uses Cloudflare Access: there's nothing to type here.
    document.getElementById("app").replaceChildren(el("div", { class: "login-wrap" },
      el("div", { class: "login" },
        el("img", { class: "login-icon", src: "/icon.svg", alt: "" }),
        el("h2", {}, "chit"),
        el("p", {}, "You aren't signed in through Cloudflare Access, or your account isn't allowed in."),
        el("div", { class: "buttons" },
          el("a", { href: "/cdn-cgi/access/logout" }, "Switch account"),
          el("button", { class: "primary", onclick: () => location.reload() }, "Sign in")))),
    );
    return;
  }
  const passkeyButton =
    how.passkeys && canPasskey()
      ? el("button", {
          type: "button",
          class: "primary",
          style: "width:100%",
          onclick: async () => {
            try {
              await passkeyLogin();
              await load();
            } catch (err) {
              if (err.name !== "NotAllowedError") showLogin(err.message);
            }
          },
        }, "Log in with a passkey")
      : null;
  document.getElementById("app").replaceChildren(el("div", { class: "login-wrap" },
    el(
      "form",
      {
        class: "login",
        onsubmit: async (e) => {
          e.preventDefault();
          const token = e.target.token.value.trim();
          try {
            const res = await fetch("/api/login", {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ token }),
            });
            const data = await res.json().catch(() => ({}));
            if (!res.ok) throw new Error(data.error || res.statusText);
            await load();
            if (canPasskey() && !how.passkeys) offerPasskey();
          } catch (err) {
            showLogin(err.message);
          }
        },
      },
      el("img", { class: "login-icon", src: "/icon.svg", alt: "" }),
      el("h2", {}, "chit"),
      el("p", { class: "sub login-sub" }, "One place to talk to all your coding agents."),
      passkeyButton,
      passkeyButton ? el("p", { class: "sub", style: "text-align:center;margin:14px 0 6px" }, "or use your token") : null,
      el("div", { class: "field" }, el("label", { for: "token" }, "Hub token"), el("input", { id: "token", name: "token", type: "password", autocomplete: "current-password", required: !passkeyButton }),
        el("div", { class: "help" }, "The ADMIN_TOKEN this hub was deployed with.")),
      error ? el("p", { class: "error-text" }, error) : null,
      el("div", { class: "buttons" }, el("button", { class: passkeyButton ? "" : "primary" }, "Log in")),
    )),
  );
}

async function load() {
  const st = await api("GET", "/api/state");
  S.human = st.human;
  S.access = st.access;
  S.mcpUrl = st.mcp_url;
  S.machines = new Map(st.machines.map((m) => [m.id, m]));
  S.agents = new Map(st.agents.map((a) => [a.id, a]));
  S.boards = st.boards;
  S.agentDms = st.agent_dms;
  S.approvals = new Map(st.approvals.map((a) => [a.id, a]));
  S.openIssues = st.open_issues ?? 0;
  S.hub = { version: st.version ?? "", protocol: st.protocol ?? 1 };
  S.recent = null;
  S.limits = new Map((st.limits ?? []).map((l) => [`${l.machine_id}:${l.runtime}`, l]));
  S.schedules = new Map((st.schedules ?? []).map((s) => [s.id, s]));
  S.webhooks = new Map((st.webhooks ?? []).map((w) => [w.id, w]));
  connect();
  // Come back to the page this tab was on, if it still exists.
  const saved = JSON.parse(sessionStorage.getItem("chit-view") || "null");
  const exists = {
    agent: (v) => S.agents.has(v.id),
    machine: (v) => S.machines.has(v.id),
    board: (v) => S.boards.includes(v.id),
    dm: (v) => S.agentDms.some((d) => d.conv === v.id),
    approvals: () => true,
    issues: () => true,
    usage: () => true,
    automations: () => true,
    notifications: () => true,
    map: () => true,
    issue: () => true,
  };
  if (saved && exists[saved.type]?.(saved)) S.view = saved;
  // A tapped notification opens its agent.
  const wanted = new URLSearchParams(location.search).get("agent");
  if (wanted) {
    if (S.agents.has(wanted)) {
      S.view = { type: "agent", id: wanted };
      sessionStorage.setItem("chit-view", JSON.stringify(S.view));
    }
    history.replaceState(null, "", "/");
  }
  // After a reconnection, conversations loaded before it may lack what came
  // meanwhile: each catches up when it's next shown, keeping the history
  // already loaded. The one on screen catches up now.
  for (const conv of S.messages.keys()) S.stale.add(conv);
  render();
  if (convOf(S.view)) catchUp(convOf(S.view));
}

function connect() {
  if (ws) return;
  const sock = new WebSocket(`${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/api/ws`);
  ws = sock;
  let ping;
  sock.onopen = () => {
    ping = setInterval(() => sock.readyState === 1 && sock.send("ping"), 25000);
    reportView();
  };
  sock.onmessage = (e) => {
    if (e.data === "pong") return;
    try {
      apply(JSON.parse(e.data));
    } catch (err) {
      console.error(err);
    }
  };
  sock.onclose = () => {
    clearInterval(ping);
    if (ws !== sock) return;
    ws = null;
    setTimeout(() => api("GET", "/api/state").then(load).catch(() => {}), 2000);
  };
}

function apply(ev) {
  switch (ev.type) {
    case "message": {
      const m = ev.message;
      const list = S.messages.get(m.conv);
      // A message it has already is one the hub changed, such as a webhook's,
      // when its payload is saved: only shown again.
      const had = list?.findIndex((x) => x.id === m.id) ?? -1;
      if (had >= 0) {
        list[had] = m;
        if (convOf(S.view) === m.conv) redraw("messages");
        return;
      }
      if (list) mergeMessages(m.conv, [m]);
      // The hub has a message sent from here: it's no longer "sending".
      if (m.sender === "human" && sending.has(m.conv)) {
        const s = sending.get(m.conv);
        const i = s.findIndex((x) => x.body === m.body);
        if (i >= 0) sending.set(m.conv, s.filter((_, j) => j !== i));
      }
      // Only what the message changes is drawn again: the sidebar for an
      // unread count or a new conversation between agents, the conversation if
      // it's open, and home's recent conversations.
      const shown = convOf(S.view) === m.conv;
      if ((!shown || document.hidden) && m.sender !== "human" && m.kind === "message") {
        S.unread.set(m.conv, (S.unread.get(m.conv) || 0) + 1);
        redraw("sidebar");
      }
      if (m.conv.startsWith("dm:") && !S.agentDms.some((d) => d.conv === m.conv)) {
        S.agentDms.unshift({ conv: m.conv, parties: m.conv.slice(3).split(":").map((id) => S.agents.get(id)?.name ?? "?") });
        redraw("sidebar");
      }
      if (shown) redraw("messages");
      if (S.recent && m.kind === "message") {
        S.recent = [m, ...S.recent.filter((x) => x.conv !== m.conv)].slice(0, RECENT);
        if (S.view.type === "home") redraw("main");
      }
      return;
    }
    case "agent":
      S.agents.set(ev.agent.id, ev.agent);
      if (viewing?.agentId === ev.agent.id) pagesChanged(ev.agent);
      // Agents change often (their status, usage, what they're doing): another
      // conversation, which doesn't show this agent, isn't drawn again.
      if (convOf(S.view) && !(S.view.type === "agent" && S.view.id === ev.agent.id)) {
        redraw("sidebar");
        return;
      }
      break;
    case "transfer":
      // A fork or move under way: its dialog, if open, shows how it goes.
      TRANSFER_WATCH?.(ev.transfer);
      return;
    case "agent_removed":
      S.agents.delete(ev.id);
      if (S.view.type === "agent" && S.view.id === ev.id) S.view = { type: "home" };
      break;
    case "machine":
      S.machines.set(ev.machine.id, ev.machine);
      break;
    case "schedule":
      S.schedules.set(ev.schedule.id, ev.schedule);
      redraw("sidebar");
      if (S.view.type === "automations") redraw("main");
      return;
    case "webhook":
      S.webhooks.set(ev.webhook.id, ev.webhook);
      if (S.view.type === "automations") redraw("main");
      return;
    case "webhook_removed":
      S.webhooks.delete(ev.id);
      if (S.view.type === "automations") redraw("main");
      return;
    case "schedule_removed":
      S.schedules.delete(ev.id);
      redraw("sidebar");
      if (S.view.type === "automations") redraw("main");
      return;
    case "limits":
      S.limits.set(`${ev.limits.machine_id}:${ev.limits.runtime}`, ev.limits);
      if (S.view.type === "usage" || S.view.type === "machine") redraw("main");
      return;
    case "message_removed": {
      const list = S.messages.get(ev.conv);
      if (list) S.messages.set(ev.conv, list.filter((m) => m.id !== ev.id));
      if (convOf(S.view) === ev.conv) redraw("messages");
      return;
    }
    case "machine_removed":
      S.machines.delete(ev.id);
      break;
    case "board":
      if (!S.boards.includes(ev.name)) S.boards = [...S.boards, ev.name].sort();
      break;
    case "issue":
      S.openIssues = ev.open_issues ?? S.openIssues;
      redraw("sidebar");
      if (S.view.type === "issues" || (S.view.type === "issue" && S.view.id === ev.number)) redraw("main");
      return;
    case "approval":
      if (ev.approval.status === "pending") {
        S.approvals.set(ev.approval.id, ev.approval);
        notify(`${ev.approval.agent_name} ${approvalAsks(ev.approval)}`);
      } else S.approvals.delete(ev.approval.id);
      break;
  }
  // The issue pages load their contents from the hub; they don't need to again
  // for every change elsewhere.
  if (S.view.type === "issues" || S.view.type === "issue") redraw("sidebar");
  else redraw("sidebar", "main");
}

// A notification from the page itself, while it's in the background, for a
// browser that doesn't take push notifications from the hub (those come
// either way, so this one would be a second).
function notify(text) {
  if (localStorage.getItem("chit-push-device")) return;
  if (document.hidden && "Notification" in window && Notification.permission === "granted") {
    new Notification("chit", { body: text, icon: "/icon.svg" });
  }
}

// A page of history is this many messages, with the tool activity between
// them.
const PAGE = 50;

// mergeMessages puts messages into a conversation's list: in order, each
// once, the latest copy of each. The list is replaced, not changed.
function mergeMessages(conv, more) {
  const list = S.messages.get(conv) ?? [];
  if (more.length === 1 && (!list.length || list[list.length - 1].id < more[0].id)) {
    S.messages.set(conv, [...list, more[0]]);
    return;
  }
  const byId = new Map(list.map((m) => [m.id, m]));
  for (const m of more) byId.set(m.id, m);
  S.messages.set(conv, [...byId.values()].sort((a, b) => a.id - b.id));
}

// loadMessages loads a conversation's latest page, keeping what came while
// it loaded.
async function loadMessages(conv) {
  S.stale.delete(conv);
  try {
    const r = await api("GET", `/api/messages?conv=${encodeURIComponent(conv)}&paged=1&n=${PAGE}`);
    const last = r.messages.length ? r.messages[r.messages.length - 1].id : 0;
    const meanwhile = (S.messages.get(conv) ?? []).filter((m) => m.id > last);
    S.messages.set(conv, r.messages);
    mergeMessages(conv, meanwhile);
    S.earlier.set(conv, r.earlier);
  } catch (err) {
    if (!S.messages.has(conv)) S.messages.set(conv, []);
    console.error(err);
  }
  if (convOf(S.view) === conv) renderMessages(false);
}

// catchUp adds to a conversation loaded before a reconnection what came
// since; after a long time away (too much to add), it loads afresh.
async function catchUp(conv) {
  const list = S.messages.get(conv);
  if (!list) return loadMessages(conv);
  S.stale.delete(conv);
  const last = list.length ? list[list.length - 1].id : 0;
  try {
    const newer = await api("GET", `/api/messages?conv=${encodeURIComponent(conv)}&after=${last}&limit=1000`);
    if (newer.length >= 1000) {
      S.messages.delete(conv);
      return loadMessages(conv);
    }
    if (newer.length) mergeMessages(conv, newer);
  } catch (err) {
    S.stale.add(conv);
    console.error(err);
    return;
  }
  if (convOf(S.view) === conv) renderMessages(true);
}

function go(view) {
  // The notifications page loads afresh each time: devices change elsewhere.
  if (view.type === "notifications") S.push = S.pushMsg = null;
  // So does the map, for who talked to whom.
  if (view.type === "map" && S.view.type !== "map") MAP.loaded = false;
  S.view = view;
  S.replyTo = null;
  sessionStorage.setItem("chit-view", JSON.stringify(view));
  const conv = convOf(view);
  if (conv) {
    S.unread.delete(conv);
    if (!S.messages.has(conv)) loadMessages(conv);
    else if (S.stale.has(conv)) catchUp(conv);
  }
  document.querySelector(".layout")?.classList.remove("nav-open");
  render();
  reportView();
}

// ---------- rendering ----------

// On phones the sidebar is a drawer, opened over the page. On bigger screens
// it sits beside the page, and can be hidden; this device remembers that.
const PHONE = matchMedia("(max-width: 800px), (pointer: coarse) and (max-height: 520px)");

function toggleSidebar() {
  const layout = document.querySelector(".layout");
  if (PHONE.matches) return layout.classList.toggle("nav-open");
  const hidden = layout.classList.toggle("side-collapsed");
  localStorage.setItem("chit-sidebar", hidden ? "hidden" : "shown");
}

// On phones, a swipe opens the drawer (rightwards, anywhere) and closes it
// (leftwards), the drawer following the finger; where it's let go, or how
// fast, decides. A mostly vertical swipe still scrolls, and one on something
// that scrolls sideways (a code block, a table) scrolls that, unless it's at
// its start. Text fields and dialogs keep their swipes.
(() => {
  let g = null; // the swipe under way
  const scrollsSideways = (el, dx) => {
    for (; el && el !== document.body; el = el.parentElement) {
      if (el.scrollWidth > el.clientWidth + 1 && /auto|scroll/.test(getComputedStyle(el).overflowX)) {
        if (dx > 0 ? el.scrollLeft > 0 : el.scrollLeft + el.clientWidth < el.scrollWidth - 1) return true;
      }
    }
    return false;
  };
  const shownWidth = () => {
    const side = document.getElementById("sidebar");
    return Math.max(0, side.getBoundingClientRect().right);
  };
  document.addEventListener("touchstart", (e) => {
    g = null;
    const layout = document.querySelector(".layout");
    if (!PHONE.matches || !layout || e.touches.length !== 1 || !document.getElementById("modal").hidden) return;
    if (e.target.closest("input, textarea, select, [contenteditable], .map-canvas")) return;
    const t = e.touches[0];
    g = { x: t.clientX, y: t.clientY, at: Date.now(), open: layout.classList.contains("nav-open"), target: e.target, dragging: false, decided: false, dx: 0 };
  }, { passive: true });
  document.addEventListener("touchmove", (e) => {
    if (!g) return;
    const t = e.touches[0];
    const dx = t.clientX - g.x;
    const dy = t.clientY - g.y;
    const side = document.getElementById("sidebar");
    if (!g.decided) {
      if (Math.abs(dx) < 10 && Math.abs(dy) < 10) return;
      g.decided = true;
      g.dragging = Math.abs(dx) > Math.abs(dy) * 1.5 && (g.open ? dx < 0 : dx > 0) && (g.open || !scrollsSideways(g.target, dx));
      if (!g.dragging) {
        g = null;
        return;
      }
      g.width = side.getBoundingClientRect().width;
      side.style.transition = "none";
      side.style.visibility = "visible";
    }
    e.preventDefault();
    g.dx = dx;
    const shown = Math.max(0, Math.min(g.width, (g.open ? g.width : 0) + dx));
    side.style.transform = `translateX(${shown - g.width}px)`;
  }, { passive: false });
  const end = (e) => {
    if (!g?.dragging) return (g = null);
    // A drag isn't a tap: no click on what it started on.
    if (e.cancelable) e.preventDefault();
    const side = document.getElementById("sidebar");
    const speed = g.dx / Math.max(1, Date.now() - g.at); // px per ms
    const open = Math.abs(speed) > 0.5 ? speed > 0 : shownWidth() > g.width / 2;
    side.style.transition = side.style.transform = side.style.visibility = "";
    document.querySelector(".layout").classList.toggle("nav-open", open);
    g = null;
  };
  document.addEventListener("touchend", end, { passive: false });
  document.addEventListener("touchcancel", end, { passive: false });
})();

// Crossing between the two layouts (turning a tablet, resizing a window)
// closes the drawer, and the header's button changes to match.
PHONE.addEventListener("change", () => {
  const layout = document.querySelector(".layout");
  if (!layout) return;
  layout.classList.remove("nav-open");
  const b = document.querySelector(".topbar .menu");
  if (b) b.replaceWith(menuButton());
});

function menuButton() {
  const label = PHONE.matches ? "Menu" : "Show the sidebar";
  return el("button", { class: "menu icon", "aria-label": label, title: PHONE.matches ? label : `${label} (Ctrl+\\)`, onclick: toggleSidebar }, icon(PHONE.matches ? "menu" : "sidebar"));
}

// Ctrl+\ (⌘\ on a Mac) shows or hides the sidebar.
document.addEventListener("keydown", (e) => {
  if (e.key === "\\" && (e.ctrlKey || e.metaKey) && !e.altKey && document.querySelector(".layout")) {
    e.preventDefault();
    toggleSidebar();
  }
});

// When many agents are busy, changes come from the hub many times a second.
// Each marks the parts of the page it changes, and those are drawn again once,
// before the next frame (and not while the page is hidden, until it's shown).
const dirty = new Set();
let frame = 0;
function redraw(...parts) {
  for (const p of parts) dirty.add(p);
  if (!frame) frame = requestAnimationFrame(flush);
}
function flush() {
  frame = 0;
  const d = new Set(dirty);
  dirty.clear();
  if (!document.querySelector(".layout")) return;
  if (d.has("sidebar")) renderSidebar();
  if (d.has("main")) renderMain();
  else if (d.has("messages")) renderMessages(true);
}

function render() {
  if (!document.querySelector(".layout")) {
    const closeNav = () => document.querySelector(".layout").classList.remove("nav-open");
    const hidden = localStorage.getItem("chit-sidebar") === "hidden";
    document.getElementById("app").replaceChildren(
      el("div", { class: `layout ${hidden ? "side-collapsed" : ""}` },
        el("aside", { class: "sidebar", id: "sidebar" }),
        el("div", { class: "scrim", onclick: closeNav }),
        el("main", { class: "main", id: "main" }),
        viewerResizer(),
        el("aside", { class: "viewer", id: "viewer", hidden: true })),
    );
    const w = Number(localStorage.getItem("chit-viewer-width"));
    if (w > 0) document.querySelector(".layout").style.setProperty("--viewer-w", w + "px");
  }
  renderSidebar();
  renderMain();
}

// ---------- search ----------

// The search dialog (Ctrl+K, ⌘K on a Mac): go to any page, agent, machine,
// board or conversation between agents, found here at once; and messages and
// issues with the words, found by the hub as you type.
function searchDialog() {
  if (document.querySelector(".search-dialog")) return;
  const input = el("input", { type: "search", class: "search-input", placeholder: "Search chit",
    autocomplete: "off", autocapitalize: "none", spellcheck: "false", "aria-label": "Search", enterkeyhint: "go" });
  const results = el("div", { class: "search-results", role: "listbox" });
  const box = dialog(el("div", { class: "search-head" }, icon("search"), input, el("kbd", { class: "search-esc", onclick: closeDialog }, "esc")), results);
  box.classList.add("search-dialog");
  let items = [];
  let sel = 0;
  let found = null; // the hub's results for the query, when they've come
  let seq = 0;
  let timer = null;

  const words = () => input.value.toLowerCase().split(/\s+/).filter(Boolean);
  // The things to go to, best match first.
  const places = (query) => {
    const ws = query.map((w) => w.replace(/^#/, "")).filter(Boolean); // #builds finds the board
    const all = [];
    const page = (label, view, sub) => all.push({ label, sub, kind: "page", run: () => go(view) });
    page("Home", { type: "home" }, "page");
    if (S.approvals.size) page("Waiting for approval", { type: "approvals" }, `${S.approvals.size} waiting`);
    page("Usage", { type: "usage" }, "page");
    page("Automations", { type: "automations" }, "schedules and webhooks");
    page("Map", { type: "map" }, "who may message whom");
    page("Notifications", { type: "notifications" }, "push notifications");
    all.push({ label: "Theme", sub: `colours · ${THEMES.find((t) => t.id === currentTheme())?.name ?? "System"}`, kind: "page", run: themeDialog });
    page("Issues", { type: "issues" }, S.openIssues ? `${S.openIssues} open` : "page");
    const agents = [...S.agents.values()].sort((a, b) => STATUS_RANK[agentStatus(a)] - STATUS_RANK[agentStatus(b)] || (b.last_active ?? 0) - (a.last_active ?? 0));
    for (const a of agents) {
      all.push({ label: a.name, sub: a.outside ? "outside agent" : `${agentStatus(a)} · ${placeOf(a)} · ${a.dir}`, kind: "agent", dot: agentStatus(a),
        run: () => go({ type: "agent", id: a.id }) });
    }
    for (const m of S.machines.values()) all.push({ label: m.name, sub: `machine · ${m.online ? "online" : "offline"}`, kind: "machine", run: () => go({ type: "machine", id: m.id }) });
    for (const b of S.boards) all.push({ label: b, sub: "board", kind: "board", run: () => go({ type: "board", id: b }) });
    for (const d of S.agentDms) all.push({ label: d.parties.join(" ↔ "), sub: "between agents", kind: "dm", run: () => go({ type: "dm", id: d.conv }) });
    if (!ws.length) return all.filter((x) => x.kind !== "machine" && x.kind !== "dm").slice(0, 12);
    const score = (x) => {
      const label = x.label.toLowerCase();
      const text = `${label} ${x.sub.toLowerCase()}`;
      if (!ws.every((w) => text.includes(w))) return 0;
      const q = ws.join(" ");
      return label === q ? 5 : label.startsWith(q) ? 4 : label.split(/[\s._-]+/).some((p) => p.startsWith(ws[0])) ? 3 : label.includes(ws[0]) ? 2 : 1;
    };
    return all.map((x) => ({ x, s: score(x) })).filter((r) => r.s > 0).sort((a, b) => b.s - a.s).slice(0, 10).map((r) => r.x);
  };
  // Where a message is, in words: to you, to an agent, or in a board or a
  // conversation between agents.
  const where = (m) => {
    if (m.conv.startsWith("agent:")) {
      const id = m.conv.slice(6);
      return m.sender === id ? " to you" : ` to ${S.agents.get(id)?.name ?? "an agent"}`;
    }
    if (m.conv.startsWith("board:")) return ` in #${m.conv.slice(6)}`;
    const d = S.agentDms.find((x) => x.conv === m.conv);
    return ` in ${d ? d.parties.join(" ↔ ") : "a conversation between agents"}`;
  };
  // A bit of text around the first word found, with the words marked.
  const snippetEl = (body, ws) => {
    const flat = body.replace(/\s+/g, " ").trim();
    const lower = flat.toLowerCase();
    const at = Math.max(0, Math.min(...ws.map((w) => lower.indexOf(w)).filter((i) => i >= 0)));
    const start = Math.max(0, at - 50);
    const text = (start > 0 ? "…" : "") + flat.slice(start, start + 170) + (start + 170 < flat.length ? "…" : "");
    const re = new RegExp(ws.map((w) => w.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("|"), "gi");
    const out = [];
    let last = 0;
    for (const m of text.matchAll(re)) {
      out.push(text.slice(last, m.index), el("mark", {}, m[0]));
      last = m.index + m[0].length;
    }
    out.push(text.slice(last));
    return el("div", { class: "search-snippet" }, ...out);
  };

  const draw = () => {
    const ws = words();
    items = [];
    const groups = [];
    const group = (title, list, row) => {
      if (!list.length) return;
      groups.push(el("div", { class: "search-group" }, title));
      for (const x of list) {
        const i = items.length;
        items.push(x);
        groups.push(el("button", { type: "button", class: `search-item ${i === sel ? "sel" : ""}`, role: "option", "data-i": i,
          onclick: () => choose(i), onmousemove: () => select(i) }, ...row(x)));
      }
    };
    group(ws.length ? "Go to" : "Jump to", places(ws), (x) => [
      x.dot ? el("span", { class: `dot ${x.dot}` }) : el("span", { class: "search-kind" }, icon({ page: "chevron", machine: "terminal", board: "hash", dm: "agent" }[x.kind] ?? "chevron")),
      el("span", { class: "search-label" }, x.label), el("span", { class: "sub" }, x.sub)]);
    if (found) {
      group("Issues", found.issues.map((i) => ({ ...i, run: () => go({ type: "issue", id: i.number }) })), (i) => [
        el("span", { class: `search-kind issue-${i.state}`, title: i.state }, `#${i.number}`), el("span", { class: "search-label" }, i.title), i.state === "closed" ? el("span", { class: "sub" }, "closed") : null]);
      group("Messages", found.messages.map((m) => ({ ...m, run: () => openMessage(m.conv, m.id) })), (m) => [
        el("div", { class: "search-msg" },
          el("div", { class: "search-msg-head" }, el("b", {}, m.sender_name), el("span", { class: "sub" }, `${where(m)} · ${ago(m.created_at)}`)),
          snippetEl(m.body, ws))]);
    }
    if (!items.length) groups.push(el("div", { class: "search-none" }, found || ws.join("").length < 2 ? "Nothing found." : "Searching…"));
    results.replaceChildren(...groups);
  };
  const select = (i) => {
    if (i === sel) return;
    results.querySelector(".search-item.sel")?.classList.remove("sel");
    sel = i;
    const b = results.querySelector(`.search-item[data-i="${i}"]`);
    b?.classList.add("sel");
    return b;
  };
  const choose = (i) => {
    const x = items[i];
    if (!x) return;
    closeDialog();
    x.run();
  };
  const ask = () => {
    clearTimeout(timer);
    const q = words().join(" ");
    found = null;
    if (q.length < 2) return;
    const mine = ++seq;
    timer = setTimeout(async () => {
      try {
        const r = await api("GET", `/api/search?q=${encodeURIComponent(q)}`);
        if (mine !== seq) return;
        found = r;
      } catch {
        if (mine !== seq) return;
        found = { messages: [], issues: [] };
      }
      draw();
    }, 200);
  };
  input.addEventListener("input", () => {
    sel = 0;
    ask();
    draw();
  });
  input.addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      if (!items.length) return;
      const b = select((sel + (e.key === "ArrowDown" ? 1 : items.length - 1)) % items.length);
      b?.scrollIntoView({ block: "nearest" });
    } else if (e.key === "Enter") {
      e.preventDefault();
      choose(sel);
    } else if (e.key === "Escape") {
      e.preventDefault();
      closeDialog();
    }
  });
  draw();
  input.focus();
}

// openMessage opens a message's conversation at the message, loading the
// messages from it on if they aren't loaded.
async function openMessage(conv, id) {
  const view = conv.startsWith("agent:") ? { type: "agent", id: conv.slice(6) } : conv.startsWith("board:") ? { type: "board", id: conv.slice(6) } : { type: "dm", id: conv };
  if (!S.messages.has(conv)) await loadMessages(conv);
  const list = S.messages.get(conv) ?? [];
  if (list.length && list[0].id > id) {
    try {
      const older = await api("GET", `/api/messages?conv=${encodeURIComponent(conv)}&after=${id - 1}&before=${list[0].id}`);
      mergeMessages(conv, older);
      S.earlier.set(conv, true);
    } catch (err) {
      console.error(err);
    }
  }
  go(view);
  requestAnimationFrame(() => scrollToMessage(id));
}

// Ctrl+K (⌘K on a Mac) opens search, or closes it.
document.addEventListener("keydown", (e) => {
  if (e.key.toLowerCase() === "k" && (e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && document.querySelector(".layout")) {
    e.preventDefault();
    if (document.querySelector(".search-dialog")) closeDialog();
    else searchDialog();
  }
});

// ---------- files agents name ----------

// Agents name files in their messages: as links ([notes](docs/notes.md),
// file:///…) or in code (`hub/src/hub.ts:1471`). Clicking one opens it in the
// viewer, read from the agent's machine: Markdown rendered, text with line
// numbers (at the line, if one is given), PDFs and images as themselves.

// (Not .org: in code, example.org is a hostname far more often than a file.)
const FILE_EXTS = "md|markdown|txt|text|log|pdf|png|jpe?g|gif|webp|svg|csv|tsv|json|jsonc|ya?ml|toml|ini|cfg|conf|xml|html?|css|m?[jt]sx?|cjs|go|mod|sum|nix|py|rs|c|h|cc|cpp|hpp|java|kt|rb|sh|bash|zsh|fish|sql|lean|tex|bib|el|lua|hs|ml|r|jl|swift|scala|php|pl|diff|patch|lock|rst|adoc|zip|tar|gz|tgz|bz2|xz|zst|7z|whl|pyz|jar|bin|exe|dll|so|dylib|deb|rpm|apk|dmg|iso|img|wasm";
// A path with a known extension, perhaps numbered as one part of several
// (archive.zip.001), optionally :line or :line:column.
const FILE_RE = new RegExp(`^(?:file://)?(?:~|\\.{1,2})?/?(?:[\\w@.+\\-]+/)*[\\w@+\\-][\\w@.+\\-]*\\.(?:${FILE_EXTS})(?:\\.\\d{1,4})?(?::\\d+(?::\\d+)?)?$`, "i");

// fileAgent is the agent whose machine a message's files are on: the agent
// of the conversation, or the agent that wrote it.
function fileAgent(m) {
  if (S.view.type === "agent") return S.view.id;
  return S.agents.has(m.sender) ? m.sender : null;
}

// splitLine takes a line number off a path: path:12, path:12:3 or path#L12.
function splitLine(ref) {
  const m = ref.match(/^(.*?)(?::(\d+)(?::\d+)?|#L(\d+)(?:-L?\d+)?)$/);
  return m ? { path: m[1], line: Number(m[2] || m[3]) } : { path: ref, line: 0 };
}

// fileLinks makes the files a rendered message names open in the viewer.
function fileLinks(box, agentId) {
  if (!agentId) return box;
  const named = []; // [element, path], to put in the message's order
  for (const a of box.querySelectorAll("a[href]")) {
    const href = a.getAttribute("href");
    if (/^(https?|mailto|tel|sms|xmpp|matrix|callto|cid|ftp):/i.test(href) || href.startsWith("#")) continue;
    let ref = href;
    try {
      ref = decodeURI(href);
    } catch {}
    a.classList.add("file-link");
    a.removeAttribute("target");
    named.push([a, splitLine(ref.replace(/^file:\/\//, "")).path]);
    a.addEventListener("click", (e) => {
      e.preventDefault();
      openFile(agentId, splitLine(ref.replace(/^file:\/\//, "")));
    });
  }
  for (const c of box.querySelectorAll("code")) {
    if (c.closest("pre, a")) continue;
    const text = c.textContent.trim();
    if (!FILE_RE.test(text)) continue;
    c.classList.add("file-link");
    c.setAttribute("role", "link");
    c.setAttribute("tabindex", "0");
    c.title = "Open this file";
    named.push([c, splitLine(text.replace(/^file:\/\//, "")).path]);
    const open = () => openFile(agentId, splitLine(text.replace(/^file:\/\//, "")));
    c.addEventListener("click", open);
    c.addEventListener("keydown", (e) => e.key === "Enter" && open());
  }
  // Several files: they can go to a terminal together.
  named.sort(([x], [y]) => (x.compareDocumentPosition(y) & Node.DOCUMENT_POSITION_FOLLOWING ? -1 : 1));
  const paths = new Set(named.map(([, p]) => p));
  if (paths.size >= 2) {
    box.append(el("div", { class: "files-to-terminal" },
      el("button", { type: "button", class: "link", onclick: () => terminalDialog(agentId, [...paths]) }, icon("terminal"), `Get these ${paths.size} files in a terminal`)));
  }
  return box;
}

// ageKey makes a one-time age key pair (X25519) in the browser: the
// recipient (age1…) to encrypt to, and the identity (AGE-SECRET-KEY-1…) that
// decrypts, which never leaves this page except in the command the human
// copies.
async function ageKey() {
  const k = await crypto.subtle.generateKey({ name: "X25519" }, true, ["deriveBits"]);
  const pub = new Uint8Array(await crypto.subtle.exportKey("raw", k.publicKey));
  const d = (await crypto.subtle.exportKey("jwk", k.privateKey)).d;
  const priv = Uint8Array.from(atob(d.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0));
  return { recipient: bech32("age", pub), identity: bech32("age-secret-key-", priv).toUpperCase() };
}

// bech32 encodes bytes with a human-readable prefix (BIP 173), as age does.
function bech32(hrp, bytes) {
  const CHARS = "qpzry9x8gf2tvdw0s3jn54khce6mua7l";
  const GEN = [0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3];
  const words = [];
  let acc = 0;
  let bits = 0;
  for (const b of bytes) {
    acc = ((acc << 8) | b) & 0xfff;
    bits += 8;
    while (bits >= 5) {
      bits -= 5;
      words.push((acc >> bits) & 31);
    }
  }
  if (bits) words.push((acc << (5 - bits)) & 31);
  const polymod = (values) => {
    let c = 1;
    for (const v of values) {
      const top = c >>> 25;
      c = ((c & 0x1ffffff) << 5) ^ v;
      for (let i = 0; i < 5; i++) if ((top >>> i) & 1) c ^= GEN[i];
    }
    return c >>> 0;
  };
  const codes = [...hrp].map((ch) => ch.charCodeAt(0));
  const mod = polymod([...codes.map((x) => x >> 5), 0, ...codes.map((x) => x & 31), ...words, 0, 0, 0, 0, 0, 0]) ^ 1;
  const check = [0, 1, 2, 3, 4, 5].map((i) => (mod >>> (5 * (5 - i))) & 31);
  return hrp + "1" + [...words, ...check].map((w) => CHARS[w]).join("");
}

// terminalDialog gets files an agent named into a terminal, end to end
// encrypted: this page makes a one-time age key, the agent's machine packs
// the files (with their SHA-256 sums) and encrypts them to it, and the hub
// only passes them on. The command it shows holds the link, which works
// once within an hour, and the key's secret half.
async function terminalDialog(agentId, paths) {
  const title = paths.length === 1 ? "Get the file in a terminal" : "Get files in a terminal";
  const status = el("p", { class: "sub" }, `Checking ${paths.length === 1 ? "the file" : `the ${paths.length} files`} on the agent's machine…`);
  dialog(el("h2", {}, title), status, el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Close")));
  let key;
  let r;
  try {
    key = await ageKey().catch(() => {
      throw new Error("This browser can't make the key that encrypts the files (X25519). A recent Chrome, Firefox or Safari can.");
    });
    r = await api("POST", `/api/agents/${agentId}/file-link`, { paths, recipient: key.recipient });
  } catch (e) {
    status.className = "error-text";
    status.textContent = e.message;
    return;
  }
  const one = r.files.length === 1;
  const machine = S.machines.get(S.agents.get(agentId)?.machine_id)?.name ?? "The agent's machine";
  const command = `curl -fL '${r.url}' | age -d -i <(echo ${key.identity}) | tar xv`;
  dialog(
    el("h2", {}, title),
    el("p", {}, `Run this in a terminal (bash or zsh, with age): it saves ${one ? "the file" : `the ${r.files.length} files`} (${sizeText(r.total)}) in a folder, ${r.folder}, with ${one ? "its SHA-256 sum" : "their SHA-256 sums"} in SHA256SUMS.`),
    el("pre", { class: "terminal-cmd" }, command),
    el("ul", { class: "terminal-files" }, r.files.map((f) => el("li", {}, el("code", {}, f.name), ` · ${sizeText(f.size)}`))),
    r.skipped?.length
      ? el("div", { class: "terminal-skipped" },
          el("p", { class: "help" }, `Left out, as chit can't send ${r.skipped.length === 1 ? "it" : "them"}:`),
          el("ul", { class: "terminal-files" }, r.skipped.map((x) => el("li", {}, el("code", {}, x.path), ` · ${x.error}`))))
      : null,
    el("p", { class: "help" }, `End to end encrypted: ${machine} encrypts ${one ? "it" : "them"} to a key this page made, and the hub only passes on what it can't read. The key's secret half is only in this command, and goes when you close this. The link works once, until ${clock(r.expires_at)}. To check ${one ? "it" : "them"}: `, el("code", {}, `cd ${r.folder} && sha256sum -c SHA256SUMS`)),
    el("p", { class: "help" }, "No age? It's in most package managers: apt install age, brew install age, nix shell nixpkgs#age."),
    el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Close"), copyButton("Copy the command", command)));
}

const fileURL = (agentId, path, download) =>
  `/api/agents/${encodeURIComponent(agentId)}/file?path=${encodeURIComponent(path)}${download ? "&download=1" : ""}`;

let viewerSeq = 0;
let viewerBlob = null; // the blob URL the viewer shows, to let go of

// openFile opens a file in the viewer.
async function openFile(agentId, { path, line }) {
  const pane = document.getElementById("viewer");
  if (!pane) return;
  const mine = ++viewerSeq;
  const name = path.split("/").pop();
  const close = () => closeViewer();
  const head = (sub, ...actions) =>
    el("header", { class: "viewer-head" },
      icon("file"),
      el("div", { class: "title" }, el("div", { class: "name" }, name), el("div", { class: "sub" }, sub)),
      el("div", { class: "actions" }, ...actions,
        el("button", { class: "icon", title: "Close (Esc)", "aria-label": "Close", onclick: close }, icon("x"))));
  pane.hidden = false;
  document.querySelector(".layout")?.classList.add("viewing");
  pane.replaceChildren(head(path), el("div", { class: "viewer-body" }, el("p", { class: "sub" }, "Loading…")));
  let res;
  try {
    res = await fetch(fileURL(agentId, path), { credentials: "same-origin" });
  } catch (e) {
    res = null;
  }
  if (mine !== viewerSeq) return;
  if (!res?.ok) {
    let msg = res ? `${res.status} ${res.statusText}` : "chit couldn't reach the hub";
    try {
      msg = (await res.json()).error || msg;
    } catch {}
    pane.replaceChildren(head(path), el("div", { class: "viewer-body" }, el("p", { class: "error-text" }, msg)));
    return;
  }
  const kind = res.headers.get("X-Chit-Kind");
  const real = decodeURIComponent(res.headers.get("X-Chit-Path") || path);
  const blob = await res.blob();
  if (mine !== viewerSeq) return;
  if (viewerBlob) URL.revokeObjectURL(viewerBlob);
  viewerBlob = null;
  const sub = `${real} · ${sizeText(blob.size)}`;
  const openTab = el("a", { class: "button icon", href: fileURL(agentId, real), target: "_blank", rel: "noopener", title: "Open in a new tab", "aria-label": "Open in a new tab" }, icon("external"));
  const save = el("span", { class: "actions-group" },
    el("button", { type: "button", class: "icon", title: "Get it in a terminal", "aria-label": "Get it in a terminal", onclick: () => terminalDialog(agentId, [real]) }, icon("terminal")),
    el("a", { class: "button icon", href: fileURL(agentId, real, true), title: "Download", "aria-label": "Download" }, icon("download")));
  const dir = real.slice(0, real.lastIndexOf("/") + 1);
  // A link or image in a Markdown file, relative to it.
  const near = (href) => {
    try {
      return decodeURIComponent(new URL(href, "file://" + dir).pathname);
    } catch {
      return href;
    }
  };
  let body;
  if (kind === "markdown" || kind === "text") {
    const text = await blob.text();
    const lines = text.replace(/\n$/, "").split("\n");
    const source = el("div", { class: "code-view" }, lines.map((l, i) => el("div", { class: `ln ${i + 1 === line ? "hl" : ""}`, "data-n": i + 1 }, l || " ")));
    if (kind === "markdown") {
      const rendered = el("div", { class: "md viewer-md", html: markdown(text) });
      for (const img of rendered.querySelectorAll("img[src]")) {
        const src = img.getAttribute("src");
        if (!/^(https?|data):/i.test(src)) img.src = fileURL(agentId, near(src));
      }
      for (const a of rendered.querySelectorAll("a[href]")) {
        const href = a.getAttribute("href");
        if (/^[a-z][a-z+.\-]*:/i.test(href) && !href.startsWith("file:")) continue;
        if (href.startsWith("#")) continue;
        a.classList.add("file-link");
        a.removeAttribute("target");
        a.addEventListener("click", (e) => {
          e.preventDefault();
          openFile(agentId, splitLine(href.startsWith("file:") ? decodeURI(href.slice(7)) : near(href.replace(/#.*$/, ""))));
        });
      }
      const showSource = line > 0;
      source.hidden = !showSource;
      rendered.hidden = showSource;
      const toggle = el("button", { class: "chip", onclick: () => {
        source.hidden = !source.hidden;
        rendered.hidden = !rendered.hidden;
        toggle.textContent = source.hidden ? "Source" : "Rendered";
      } }, showSource ? "Rendered" : "Source");
      pane.replaceChildren(head(sub, toggle, openTab, save), body = el("div", { class: "viewer-body" }, rendered, source));
    } else {
      pane.replaceChildren(head(sub, openTab, save), body = el("div", { class: "viewer-body" }, source));
    }
    if (line > 0) requestAnimationFrame(() => body.querySelector(".ln.hl")?.scrollIntoView({ block: "center" }));
    return;
  }
  if (kind === "pdf" || kind === "image") {
    viewerBlob = URL.createObjectURL(blob);
    const show = kind === "image"
      ? el("img", { class: "viewer-img", src: viewerBlob, alt: name })
      : PHONE.matches
        // Phones show a PDF in a frame as one page at most: open it whole.
        ? el("div", { class: "viewer-pdf-phone" }, el("p", {}, "PDFs open in your phone's viewer."),
            el("a", { class: "button primary", href: fileURL(agentId, real), target: "_blank", rel: "noopener" }, "Open the PDF"))
        : el("iframe", { class: "viewer-pdf", src: viewerBlob, title: name });
    pane.replaceChildren(head(sub, openTab, save), el("div", { class: `viewer-body ${kind}` }, show));
    return;
  }
  pane.replaceChildren(head(sub, save), el("div", { class: "viewer-body" },
    el("p", {}, "chit can't show this kind of file."), el("a", { class: "button", href: fileURL(agentId, real, true) }, icon("download"), "Download it")));
}

// The viewer's width, beside the conversation: drag the edge between them,
// or use the arrow keys on it; a double-click goes back to the default. It's
// kept in this browser.
const VIEWER_MIN = 280; // px
const MAIN_MIN = 360; // the conversation's least width beside it
function setViewerWidth(w) {
  const layout = document.querySelector(".layout");
  if (!layout) return;
  if (w == null) {
    layout.style.removeProperty("--viewer-w");
    localStorage.removeItem("chit-viewer-width");
    return;
  }
  const max = layout.getBoundingClientRect().right - document.getElementById("main").getBoundingClientRect().left - MAIN_MIN;
  w = Math.round(Math.max(VIEWER_MIN, Math.min(w, max)));
  layout.style.setProperty("--viewer-w", w + "px");
  localStorage.setItem("chit-viewer-width", String(w));
}

function viewerResizer() {
  const h = el("div", { class: "viewer-resize", role: "separator", "aria-orientation": "vertical", "aria-label": "Viewer width", tabindex: "0",
    title: "Drag to resize; double-click for the default width" });
  h.addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const layout = document.querySelector(".layout");
    const right = layout.getBoundingClientRect().right;
    h.setPointerCapture(e.pointerId);
    // Pages' frames would take the pointer as it passes over them.
    layout.classList.add("resizing");
    const move = (ev) => setViewerWidth(right - ev.clientX);
    const done = () => {
      layout.classList.remove("resizing");
      h.removeEventListener("pointermove", move);
      h.removeEventListener("pointerup", done);
      h.removeEventListener("pointercancel", done);
    };
    h.addEventListener("pointermove", move);
    h.addEventListener("pointerup", done);
    h.addEventListener("pointercancel", done);
  });
  h.addEventListener("dblclick", () => setViewerWidth(null));
  h.addEventListener("keydown", (e) => {
    const by = { ArrowLeft: 1, ArrowRight: -1 }[e.key];
    if (!by) return;
    e.preventDefault();
    setViewerWidth(document.getElementById("viewer").getBoundingClientRect().width + by * (e.shiftKey ? 96 : 32));
  });
  return h;
}

function closeViewer() {
  viewerSeq++;
  viewing = null;
  const pane = document.getElementById("viewer");
  if (pane) {
    pane.hidden = true;
    pane.replaceChildren();
  }
  document.querySelector(".layout")?.classList.remove("viewing");
  if (viewerBlob) URL.revokeObjectURL(viewerBlob);
  viewerBlob = null;
}

// ---------- agents' pages ----------

// An agent's pages are the files in .chit in its folder, as its host lists
// them; the viewer shows one, with a menu of the others. The agent, or you,
// choose the one shown first.
let viewing = null; // { agentId, name, modified }: the page the viewer shows

// pageURL is where the hub serves a page, or a file in the pages folder.
const pageURL = (agentId, name, download) =>
  `/api/agents/${encodeURIComponent(agentId)}/pages/${name.split("/").map(encodeURIComponent).join("/")}${download ? "?download=1" : ""}`;

function pageToShow(a, name) {
  const names = (a.pages ?? []).map((p) => p.name);
  // The list has at most 200 (the newest): the page chosen may be beyond it.
  const full = names.length >= 200;
  return names.includes(name) || (full && name) ? name : names.includes(a.page) || (full && a.page) ? a.page : names[0];
}

// pagesChanged follows an agent's pages while they're open: the list, and
// the page itself if it was rewritten, or gone.
function pagesChanged(a) {
  if (!viewing || viewing.agentId !== a.id) return;
  if (!a.pages?.length) return closeViewer();
  const p = a.pages.find((x) => x.name === viewing.name);
  if (!p && a.pages.length >= 200) return; // beyond the list: still there, as far as it knows
  if (!p || p.modified !== viewing.modified) openPages(a.id, p ? viewing.name : undefined);
  else document.querySelector("#viewer .page-menu")?.replaceWith(pageMenu(a, viewing.name));
}

function pageMenu(a, current) {
  const sel = el("select", {
    "aria-label": "Page",
    onchange: (e) => {
      openPages(a.id, e.target.value);
      api("PATCH", `/api/agents/${a.id}`, { page: e.target.value }).catch(() => {});
    },
  },
    // One beyond the list (which has the newest 200) shows too, at the top.
    current && !(a.pages ?? []).some((p) => p.name === current) ? el("option", { value: current, selected: true }, current) : null,
    (a.pages ?? []).map((p) => el("option", { value: p.name, selected: p.name === current }, p.name)));
  const n = (a.pages ?? []).length;
  return el("label", { class: "chip page-menu", title: "Show another page (it becomes the one shown first)" },
    el("span", { class: "t" }, `${n}${n >= 200 ? "+" : ""} pages`), icon("down"), sel);
}

async function openPages(agentId, want) {
  const a = S.agents.get(agentId);
  const pane = document.getElementById("viewer");
  if (!a || !pane) return;
  const name = pageToShow(a, want);
  if (!name) return;
  const info = a.pages.find((p) => p.name === name);
  const mine = ++viewerSeq;
  viewing = { agentId, name, modified: info?.modified ?? 0 };
  const url = pageURL(agentId, name);
  const head = (sub, ...actions) =>
    el("header", { class: "viewer-head" },
      icon("pages"),
      el("div", { class: "title" }, el("div", { class: "name" }, name), el("div", { class: "sub" }, sub)),
      el("div", { class: "actions" },
        a.pages.length > 1 ? pageMenu(a, name) : null,
        ...actions,
        el("button", { class: "icon", title: "Reload", "aria-label": "Reload", onclick: () => openPages(agentId, name) }, icon("refresh")),
        el("button", { class: "icon", title: "Close (Esc)", "aria-label": "Close", onclick: () => closeViewer() }, icon("x"))));
  const sub = `${a.name}'s page${info?.modified ? ` · updated ${ago(info.modified)}` : ""}`;
  const openTab = el("a", { class: "button icon", href: url, target: "_blank", rel: "noopener", title: "Open in a new tab", "aria-label": "Open in a new tab" }, icon("external"));
  const save = el("a", { class: "button icon", href: pageURL(agentId, name, true), title: "Download", "aria-label": "Download" }, icon("download"));
  pane.hidden = false;
  document.querySelector(".layout")?.classList.add("viewing");
  if (viewerBlob) URL.revokeObjectURL(viewerBlob);
  viewerBlob = null;
  // HTML runs in a frame of its own, sandboxed, from a signed link to the
  // pages folder (on another site when the hub has one), so that what it
  // loads by relative path comes too, though it has no login of chit's.
  if (/\.html?$/i.test(name)) {
    pane.replaceChildren(head(sub, save), el("div", { class: "viewer-body" }, el("p", { class: "sub" }, "Loading…")));
    let base;
    try {
      base = (await api("GET", `/api/agents/${encodeURIComponent(agentId)}/page-link`)).base;
    } catch (err) {
      if (mine === viewerSeq) pane.replaceChildren(head(sub, save), el("div", { class: "viewer-body" }, el("p", { class: "error-text" }, err.message)));
      return;
    }
    if (mine !== viewerSeq) return;
    const src = base + name.split("/").map(encodeURIComponent).join("/");
    const tab = el("a", { class: "button icon", href: src, target: "_blank", rel: "noopener", title: "Open in a new tab", "aria-label": "Open in a new tab" }, icon("external"));
    pane.replaceChildren(head(sub, tab, save), el("div", { class: "viewer-body page-html" },
      el("iframe", { class: "viewer-page", src, title: name,
        sandbox: "allow-scripts allow-popups allow-popups-to-escape-sandbox allow-forms allow-modals allow-downloads" })));
    return;
  }
  pane.replaceChildren(head(sub), el("div", { class: "viewer-body" }, el("p", { class: "sub" }, "Loading…")));
  let res = null;
  try {
    res = await fetch(url, { credentials: "same-origin" });
  } catch {}
  if (mine !== viewerSeq) return;
  if (!res?.ok) {
    let msg = res ? `${res.status} ${res.statusText}` : "chit couldn't reach the hub";
    try {
      msg = (await res.json()).error || msg;
    } catch {}
    pane.replaceChildren(head(sub), el("div", { class: "viewer-body" }, el("p", { class: "error-text" }, msg)));
    return;
  }
  const kind = res.headers.get("X-Chit-Kind");
  const blob = await res.blob();
  if (mine !== viewerSeq) return;
  let body;
  if (kind === "markdown") {
    const rendered = el("div", { class: "md viewer-md", html: markdown(await blob.text()) });
    // Its images and links, relative to the pages folder.
    const inFolder = (href) => !/^[a-z][a-z+.\-]*:/i.test(href) && !href.startsWith("#") && !href.startsWith("/");
    for (const img of rendered.querySelectorAll("img[src]")) {
      const src = img.getAttribute("src");
      if (inFolder(src)) img.src = pageURL(agentId, src.replace(/^\.\//, ""));
    }
    for (const link of rendered.querySelectorAll("a[href]")) {
      const href = link.getAttribute("href");
      if (!inFolder(href)) continue;
      const target = href.replace(/^\.\//, "").replace(/#.*$/, "");
      link.removeAttribute("target");
      link.addEventListener("click", (e) => {
        e.preventDefault();
        if (a.pages.some((p) => p.name === target)) openPages(agentId, target);
        else window.open(pageURL(agentId, target), "_blank", "noopener");
      });
    }
    body = rendered;
  } else if (kind === "text") {
    const lines = (await blob.text()).replace(/\n$/, "").split("\n");
    body = el("div", { class: "code-view" }, lines.map((l, i) => el("div", { class: "ln", "data-n": i + 1 }, l || " ")));
  } else if (kind === "image") {
    viewerBlob = URL.createObjectURL(blob);
    body = el("img", { class: "viewer-img", src: viewerBlob, alt: name });
  } else if (kind === "pdf") {
    viewerBlob = URL.createObjectURL(blob);
    body = PHONE.matches
      ? el("div", { class: "viewer-pdf-phone" }, el("p", {}, "PDFs open in your phone's viewer."),
          el("a", { class: "button primary", href: url, target: "_blank", rel: "noopener" }, "Open the PDF"))
      : el("iframe", { class: "viewer-pdf", src: viewerBlob, title: name });
  } else {
    body = el("div", {}, el("p", {}, "chit can't show this kind of file."), el("a", { class: "button", href: pageURL(agentId, name, true) }, icon("download"), "Download it"));
  }
  pane.replaceChildren(head(sub, openTab, save), el("div", { class: `viewer-body ${kind === "pdf" ? "pdf" : kind === "image" ? "image" : ""}` }, body));
}

// Esc closes the viewer, when no dialog is open.
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && !document.getElementById("viewer")?.hidden && document.getElementById("modal")?.hidden) closeViewer();
});

// ---------- themes ----------

// The themes, with the colour of the browser's and phone's bars for each.
// Each device keeps its own choice; theme.js applies it before the page draws.
const THEMES = [
  { id: "system", name: "System", about: "Light or dark, as this device is" },
  { id: "light", name: "Light", about: "Cool greys, blue accent", bar: "#ffffff" },
  { id: "dark", name: "Dark", about: "Charcoal, blue accent", bar: "#1d2027" },
  { id: "paper", name: "Paper", about: "Warm and light, terracotta accent", bar: "#fffcf5" },
  { id: "midnight", name: "Midnight", about: "Deep navy, teal accent", bar: "#131c31" },
  { id: "forest", name: "Forest", about: "Dark green, gold accent", bar: "#17211c" },
];

function currentTheme() {
  return document.documentElement.dataset.theme || "system";
}

function setTheme(id) {
  const t = THEMES.find((x) => x.id === id) ?? THEMES[0];
  const metas = document.querySelectorAll('meta[name="theme-color"]');
  if (t.id === "system") {
    delete document.documentElement.dataset.theme;
    localStorage.removeItem("chit-theme");
    // As index.html has them: the light bar, and the dark one.
    metas.forEach((m, i) => {
      m.setAttribute("content", i ? "#1d2027" : "#ffffff");
      m.setAttribute("media", `(prefers-color-scheme: ${i ? "dark" : "light"})`);
    });
  } else {
    document.documentElement.dataset.theme = t.id;
    localStorage.setItem("chit-theme", t.id);
    metas.forEach((m) => {
      m.setAttribute("content", t.bar);
      m.removeAttribute("media");
    });
  }
}

// A theme's card: a small picture of chit in it, its name and what it's like.
function themePreview(id) {
  const mock = (theme) =>
    el("div", { class: "tp", "data-theme": theme },
      el("div", { class: "tp-side" }, el("i", { class: "tp-dot" }), el("i", { class: "tp-line" }), el("i", { class: "tp-line short" })),
      el("div", { class: "tp-main" },
        el("i", { class: "tp-bubble theirs" }), el("i", { class: "tp-bubble mine" }), el("i", { class: "tp-send" })));
  return id === "system" ? el("div", { class: "tp-split" }, mock("light"), mock("dark")) : mock(id);
}

function themeDialog() {
  const grid = el("div", { class: "theme-grid", role: "radiogroup", "aria-label": "Theme" });
  const draw = () => {
    const cur = currentTheme();
    grid.replaceChildren(...THEMES.map((t) =>
      el("button", { type: "button", class: `theme-card ${t.id === cur ? "sel" : ""}`, role: "radio", "aria-checked": String(t.id === cur),
        onclick: () => { setTheme(t.id); draw(); } },
        themePreview(t.id),
        el("div", { class: "tc-text" }, el("b", {}, t.name), el("span", { class: "sub" }, t.about)))));
  };
  draw();
  dialog(
    el("h2", {}, "Theme"),
    el("p", { class: "sub dialog-sub" }, "For this device: your phone and computers each keep their own."),
    grid,
    el("div", { class: "buttons" }, el("button", { class: "primary", onclick: closeDialog }, "Done")),
  );
}

// ---------- versions ----------

// compareVersions compares two major.minor.patch versions, each possibly with
// a pre-release suffix (2.0.0-dev), which comes before the plain version.
function compareVersions(a, b) {
  const parse = (v) => {
    const [main, pre = ""] = String(v).split("+")[0].split(/-(.*)/s);
    return { nums: main.split(".").map((n) => parseInt(n, 10) || 0), pre };
  };
  const x = parse(a), y = parse(b);
  for (let i = 0; i < 3; i++) if ((x.nums[i] ?? 0) !== (y.nums[i] ?? 0)) return (x.nums[i] ?? 0) - (y.nums[i] ?? 0);
  if (x.pre === y.pre) return 0;
  if (!x.pre) return 1;
  if (!y.pre) return -1;
  return x.pre < y.pre ? -1 : 1;
}

// machineVersion says how a machine's chit compares with the hub's: current;
// outdated (an update is available); incompatible (it must update); ahead
// (newer than the hub, which hasn't been deployed yet); hub-behind (so new
// the hub can't follow it: deploy the hub); or unknown.
function machineVersion(m) {
  const v = m.info?.version;
  if (!v || !S.hub.version) return { state: "unknown", text: v || "" };
  const p = m.info.protocol ?? 1;
  if (p < S.hub.protocol) return { state: "incompatible", text: v };
  if (p > S.hub.protocol) return { state: "hub-behind", text: v };
  const c = compareVersions(v, S.hub.version);
  return { state: c < 0 ? "outdated" : c > 0 ? "ahead" : "current", text: v };
}

const UPDATE_CMD = "nix run --refresh github:adamtopaz/chit -- host";

function versionTag(m) {
  const mv = machineVersion(m);
  if (!mv.text) return null;
  const title = {
    current: `chit ${mv.text}: up to date`,
    outdated: `chit ${mv.text}; ${S.hub.version} is available`,
    incompatible: `chit ${mv.text} doesn't speak the hub's protocol; update it`,
    ahead: `chit ${mv.text}, newer than the hub's ${S.hub.version}`,
    "hub-behind": `chit ${mv.text} is newer than the hub can follow; deploy the hub`,
  }[mv.state] ?? `chit ${mv.text}`;
  const arrow = mv.state === "outdated" || mv.state === "incompatible";
  return el("span", { class: `vtag ${mv.state}`, title }, arrow ? `${mv.text} ↑` : mv.text);
}

// ---------- collapsed machines ----------

// The machines whose agents the sidebar hides, remembered on this device.
const collapsed = new Set((() => {
  try {
    return JSON.parse(localStorage.getItem("chit-collapsed") ?? "[]");
  } catch {
    return [];
  }
})());

function toggleCollapsed(id) {
  if (!collapsed.delete(id)) collapsed.add(id);
  localStorage.setItem("chit-collapsed", JSON.stringify([...collapsed]));
  renderSidebar();
}

function renderSidebar() {
  const side = document.getElementById("sidebar");
  if (!side) return;
  const v = S.view;
  const item = (cls, active, onclick, ...kids) => el("div", { class: `item ${cls} ${active ? "active" : ""}`, onclick }, ...kids);
  const badge = (conv) => (S.unread.get(conv) ? el("span", { class: "badge" }, S.unread.get(conv)) : null);
  const kids = [el("div", { class: "side-head" },
    el("h1", { title: "Home", onclick: () => go({ type: "home" }) }, "chit", S.hub.version ? el("span", { class: "vtag", title: "The hub's version of chit" }, S.hub.version) : null),
    el("span", { class: "side-buttons" },
      el("button", { class: "link side-search", title: `Search (${navigator.platform.startsWith("Mac") ? "⌘" : "Ctrl+"}K)`, "aria-label": "Search", onclick: searchDialog }, icon("search")),
      el("button", { class: "link hide-side", title: "Hide the sidebar (Ctrl+\\)", "aria-label": "Hide the sidebar", onclick: toggleSidebar }, icon("sidebar"))))];

  // Home: what needs you, recent conversations, and every agent and machine.
  const unread = [...S.unread.values()].reduce((n, c) => n + c, 0);
  kids.push(item("", v.type === "home", () => go({ type: "home" }), el("span", { class: "name" }, "Home"),
    unread ? el("span", { class: "sub", title: "Unread messages" }, `${unread} unread`) : null));

  if (S.approvals.size) {
    kids.push(item("attention", v.type === "approvals", () => go({ type: "approvals" }), el("span", { class: "dot approval" }), el("span", { class: "name" }, "Waiting for approval"), el("span", { class: "badge" }, S.approvals.size)));
  }

  kids.push(item("", v.type === "usage", () => go({ type: "usage" }), el("span", { class: "name" }, "Usage"), usageHint()));
  kids.push(item("", v.type === "automations", () => go({ type: "automations" }), el("span", { class: "name" }, "Automations"),
    S.schedules.size ? el("span", { class: "sub" }, `${[...S.schedules.values()].filter((s) => s.enabled).length} on`) : null));

  kids.push(item("", v.type === "map", () => go({ type: "map" }), el("span", { class: "name" }, "Map"),
    (() => {
      const n = [...S.agents.values()].filter((a) => a.reach && !a.reach.open).length;
      return n ? el("span", { class: "sub" }, `${n} restricted`) : null;
    })()));

  kids.push(item("", v.type === "notifications", () => go({ type: "notifications" }), el("span", { class: "name" }, "Notifications")));

  kids.push(item("", v.type === "issues" || v.type === "issue", () => go({ type: "issues" }),
    el("span", { class: "name" }, "Issues"), S.openIssues ? el("span", { class: "sub" }, `${S.openIssues} open`) : null));

  kids.push(el("h2", {}, "Machines", el("button", { class: "link", title: "Add a machine", onclick: newMachineDialog }, "+")));
  if (!S.machines.size) kids.push(el("div", { class: "item sub" }, "Add a machine to run agents on."));
  for (const m of S.machines.values()) {
    const agents = [...S.agents.values()].filter((a) => a.machine_id === m.id);
    const folded = collapsed.has(m.id);
    // A collapsed machine still shows the agent that's open and those that
    // want attention: unread messages or an approval.
    const shown = folded
      ? agents.filter((a) => (v.type === "agent" && v.id === a.id) || S.unread.get(`agent:${a.id}`) || agentStatus(a) === "approval")
      : agents;
    const n = agents.length;
    kids.push(
      item("machine", v.type === "machine" && v.id === m.id, () => go({ type: "machine", id: m.id }),
        el("button", {
          class: `link fold ${folded ? "" : "open"}`,
          style: n ? "" : "visibility:hidden",
          title: folded ? `Show ${n} agent${n === 1 ? "" : "s"}` : "Hide agents",
          "aria-label": folded ? `Show ${m.name}'s agents` : `Hide ${m.name}'s agents`,
          "aria-expanded": String(!folded),
          onclick: (e) => { e.stopPropagation(); toggleCollapsed(m.id); },
        }, icon("chevron")),
        el("span", { class: `machine-icon ${m.online ? "online" : "offline"}`, title: m.online ? "Online" : "Offline" }, icon("server")),
        el("span", { class: "name" }, m.name),
        folded && n > shown.length ? el("span", { class: "count", title: `${n - shown.length} more agent${n - shown.length === 1 ? "" : "s"}, hidden` }, n - shown.length) : null,
        versionTag(m),
        el("button", { class: "link", title: "New agent", onclick: (e) => { e.stopPropagation(); agentDialog({ machine: S.machines.get(m.id) ?? m }); } }, "+")),
    );
    for (const a of shown) {
      const st = agentStatus(a);
      kids.push(
        item("agent", v.type === "agent" && v.id === a.id, () => go({ type: "agent", id: a.id }),
          el("span", { class: `dot ${st}` }), el("span", { class: "name", title: a.note ? noteFirst(a.note) : "" }, a.name),
          badge(`agent:${a.id}`) || el("span", { class: "sub" }, st === "idle" ? "" : st)),
      );
    }
  }

  // Agents outside chit, which connect to its MCP server.
  const outside = [...S.agents.values()].filter((a) => a.outside).sort((a, b) => a.name.localeCompare(b.name));
  kids.push(el("h2", {}, "Outside agents", el("button", { class: "link", title: "Add an outside agent", onclick: () => outsideAgentDialog({}) }, "+")));
  if (!outside.length) kids.push(el("div", { class: "item sub" }, "Agents in other apps, through MCP."));
  for (const a of outside) {
    kids.push(
      item("agent", v.type === "agent" && v.id === a.id, () => go({ type: "agent", id: a.id }),
        el("span", { class: "dot outside" }), el("span", { class: "name", title: a.note ? noteFirst(a.note) : "" }, a.name),
        badge(`agent:${a.id}`) || el("span", { class: "sub", title: "Messages it hasn't checked for yet" }, a.waiting ? `${a.waiting} waiting` : "")),
    );
  }

  kids.push(el("h2", {}, "Boards", el("button", { class: "link", title: "New board", onclick: newBoardDialog }, "+")));
  for (const b of S.boards) {
    kids.push(item("", v.type === "board" && v.id === b, () => go({ type: "board", id: b }), el("span", { class: "name" }, `#${b}`), badge(`board:${b}`)));
  }

  if (S.agentDms.length) {
    kids.push(el("h2", {}, "Between agents"));
    for (const d of S.agentDms) {
      kids.push(item("", v.type === "dm" && v.id === d.conv, () => go({ type: "dm", id: d.conv }), el("span", { class: "name" }, d.parties.join(" ↔ ")), badge(d.conv)));
    }
  }

  kids.push(el("div", { class: "spacer" }));
  kids.push(
    el("div", { class: "footer" }, el("span", {}, S.human),
      el("span", {},
        el("button", { class: "link", onclick: themeDialog }, "Theme"),
        S.access ? null : el("button", { class: "link", onclick: passkeysDialog }, "Passkeys"),
        el("button", {
          class: "link",
          onclick: async () => {
            if (S.access) location.href = "/cdn-cgi/access/logout";
            else {
              await api("POST", "/api/logout");
              showLogin();
            }
          },
        }, "Log out"))),
  );
  // What hasn't changed stays as it is on screen. (Its handlers find what
  // they act on by its id when used, so a kept one acts on the latest.)
  keepSame(side, kids);
}

// keepSame makes box's children the elements given, in order, but keeps a
// child already there that is the same (by its HTML) in place of its new
// copy: redrawing a list on every change then changes on screen only what
// changed. The new elements' handlers must act alike for alike HTML.
function keepSame(box, kids) {
  const had = new Map();
  for (const c of box.children) {
    const h = c.html ?? c.outerHTML;
    if (!had.has(h)) had.set(h, []);
    had.get(h).push(c);
  }
  let at = box.firstChild;
  for (const k of kids) {
    const h = k.outerHTML;
    const node = had.get(h)?.shift() ?? k;
    node.html = h;
    if (node === at) at = at.nextSibling;
    else box.insertBefore(node, at);
  }
  while (at) {
    const next = at.nextSibling;
    at.remove();
    at = next;
  }
}

function topbar(title, sub, ...actions) {
  return el("header", { class: "topbar" },
    menuButton(),
    el("div", { class: "title" }, el("div", { class: "name" }, title), sub ? el("div", { class: "sub" }, sub) : null),
    el("div", { class: "actions" }, ...actions));
}

function renderMain() {
  const main = document.getElementById("main");
  if (!main) return;
  const v = S.view;
  if (!["agent", "board", "dm"].includes(v.type)) delete main.dataset.conv;
  const page = v.type === "issues" || v.type === "approvals" ? v.type : v.type === "issue" ? `issue:${v.id}` : "";
  if (main.dataset.page !== page) delete main.dataset.page;
  if (v.type === "agent" && S.agents.has(v.id)) return renderConversation(main);
  if (v.type === "board" || v.type === "dm") return renderConversation(main);
  if (v.type === "approvals") return renderApprovals(main);
  if (v.type === "issues") return renderIssues(main);
  if (v.type === "usage") return renderUsage(main);
  if (v.type === "automations") return renderAutomations(main);
  if (v.type === "map") return renderMap(main);
  if (v.type === "notifications") return renderNotifications(main);
  if (v.type === "issue") return renderIssue(main);
  if (v.type === "machine" && S.machines.has(v.id)) return renderMachine(main);
  renderHome(main);
}

// ---------- home ----------

// The order agents are listed in: those that need you, then those at work,
// then the rest.
const STATUS_RANK = { approval: 0, error: 1, throttled: 2, working: 3, starting: 3, moving: 3, background: 4, idle: 5, outside: 5, stopped: 6, offline: 7 };

// Where outside agents connect: the hub's MCP server.
const mcpUrl = () => S.mcpUrl || `${location.origin}/api/mcp`;

// Where an agent runs, in a word: its machine, or outside chit.
const placeOf = (a) => (a.outside ? "outside chit" : S.machines.get(a.machine_id)?.name ?? "?");

function agentRow(a, withMachine = true) {
  const st = agentStatus(a);
  const m = S.machines.get(a.machine_id);
  return el("div", { class: "row-item", onclick: () => go({ type: "agent", id: a.id }) },
    el("span", { class: `dot ${st}` }),
    el("span", { class: "name" }, a.name),
    a.note ? el("span", { class: "sub note", title: a.note }, noteFirst(a.note)) : null,
    withMachine ? el("span", { class: "sub machine" }, a.outside ? "outside chit" : m?.name ?? "") : null,
    el("span", { class: `pill ${st}` }, st),
    el("span", { class: "sub when" }, a.last_active ? ago(a.last_active) : ""));
}

function machineRow(m) {
  const n = [...S.agents.values()].filter((a) => a.machine_id === m.id).length;
  return el("div", { class: "row-item", onclick: () => go({ type: "machine", id: m.id }) },
    el("span", { class: `dot ${m.online ? "online" : "offline"}` }),
    el("span", { class: "name" }, m.name),
    versionTag(m),
    el("span", { class: "sub" }, `${n} agent${n === 1 ? "" : "s"}`),
    el("span", { class: "sub when" }, m.online ? "online" : m.last_seen ? `seen ${ago(m.last_seen)}` : "never connected"));
}

// ---------- recent conversations ----------

const RECENT = 8;

async function loadRecent() {
  try {
    S.recent = await api("GET", `/api/recent?limit=${RECENT}`);
  } catch (err) {
    console.error(err);
    S.recent = [];
  }
  if (S.view.type === "home") renderMain();
}

// convView is the page of a conversation, and convLabel its name.
function convView(conv) {
  if (conv.startsWith("agent:")) return { type: "agent", id: conv.slice(6) };
  if (conv.startsWith("board:")) return { type: "board", id: conv.slice(6) };
  return { type: "dm", id: conv };
}

function convLabel(conv) {
  if (conv.startsWith("agent:")) return S.agents.get(conv.slice(6))?.name ?? "(deleted agent)";
  if (conv.startsWith("board:")) return `#${conv.slice(6)}`;
  return conv.slice(3).split(":").map((id) => S.agents.get(id)?.name ?? "?").join(" ↔ ");
}

function recentRow(m) {
  const n = S.unread.get(m.conv);
  // In your conversation with an agent, its own messages need no name.
  const who = m.sender === "human" ? "You: " : m.conv.startsWith("agent:") ? "" : `${m.sender_name}: `;
  return el("div", { class: "row-item recent", onclick: () => go(convView(m.conv)) },
    el("span", { class: "name" }, el("b", {}, convLabel(m.conv)), el("span", { class: "snippet" }, `${who}${snippet(m.body, 140)}`)),
    n ? el("span", { class: "badge" }, n) : null,
    el("span", { class: "sub when", title: clock(m.created_at) }, ago(m.created_at)));
}

function renderHome(main) {
  if (S.recent === null) {
    S.recent = [];
    loadRecent();
  }
  const agents = [...S.agents.values()].sort((a, b) =>
    (STATUS_RANK[agentStatus(a)] ?? 9) - (STATUS_RANK[agentStatus(b)] ?? 9) || (b.last_active ?? 0) - (a.last_active ?? 0));
  const machines = [...S.machines.values()];
  const needUpdate = machines.filter((m) => ["outdated", "incompatible"].includes(machineVersion(m).state));
  const busy = agents.filter((a) => ["working", "starting", "background"].includes(agentStatus(a))).length;
  const cards = [];
  if (!machines.length) {
    cards.push(el("div", { class: "card welcome" },
      el("h3", {}, "Welcome to chit"),
      el("p", {}, "chit runs your coding agents on your machines and lets you talk to all of them from here."),
      el("ol", {},
        el("li", {}, "Add a machine, which gives you a join code."),
        el("li", {}, "On that machine, run chit host and paste the code."),
        el("li", {}, "Add agents to it, and talk to them here.")),
      el("button", { class: "primary", onclick: newMachineDialog }, icon("plus"), "Add a machine")));
  }
  if (S.approvals.size) {
    const aps = [...S.approvals.values()].sort(byTime);
    cards.push(el("div", { class: "card attention" },
      el("div", { class: "card-head" }, el("h3", {}, `${aps.length} waiting for your approval`),
        el("button", { class: "primary", onclick: () => go({ type: "approvals" }) }, "Review")),
      el("div", { class: "rows" }, aps.slice(0, 5).map((ap) =>
        el("div", { class: "row-item", onclick: () => go({ type: "agent", id: ap.agent_id }) },
          el("span", { class: "dot approval" }),
          el("span", { class: "name" }, el("b", {}, ap.agent_name), ` ${approvalAsks(ap)}`),
          el("span", { class: "sub when" }, ago(ap.created_at)))))));
  }
  const recent = S.recent.filter((m) => !m.conv.startsWith("agent:") || S.agents.has(m.conv.slice(6)));
  if (recent.length) {
    cards.push(el("div", { class: "card" },
      el("div", { class: "card-head" }, el("h3", {}, "Recent conversations")),
      el("div", { class: "rows" }, recent.map(recentRow))));
  }
  if (agents.length) {
    cards.push(el("div", { class: "card" },
      el("div", { class: "card-head" }, el("h3", {}, "Agents"), el("span", { class: "sub" }, busy ? `${busy} at work` : "all quiet")),
      el("div", { class: "rows" }, agents.map((a) => agentRow(a)))));
  } else if (machines.length) {
    cards.push(el("div", { class: "card" }, el("h3", {}, "Agents"),
      el("p", { class: "sub" }, "No agents yet. Add one with + next to a machine in the sidebar, or from a machine's page.")));
  }
  if (machines.length) {
    cards.push(el("div", { class: "card" },
      el("div", { class: "card-head" }, el("h3", {}, "Machines"),
        needUpdate.length ? el("span", { class: "sub warn" }, `${needUpdate.length} need${needUpdate.length === 1 ? "s" : ""} an update`) : null),
      el("div", { class: "rows" }, machines.map(machineRow))));
  }
  const online = machines.filter((m) => m.online).length;
  main.replaceChildren(
    topbar(el("b", {}, "Home"), machines.length ? `${agents.length} agent${agents.length === 1 ? "" : "s"} on ${online} of ${machines.length} machine${machines.length === 1 ? "" : "s"} online` : "Let's get you set up"),
    el("div", { class: "cards" }, ...cards));
}

function renderConversation(main) {
  const v = S.view;
  const conv = convOf(v);
  let header;
  if (v.type === "agent") {
    const a = S.agents.get(v.id);
    const m = S.machines.get(a.machine_id);
    const st = agentStatus(a);
    // The model's full name, as the agent's host reports it; until it has run,
    // whatever the settings name, which may be an alias such as opus.
    const modelName = a.model || a.settings?.model;
    const model = modelName ? ` · ${modelName}` : "";
    const pill = st === "approval"
      ? el("button", { class: `pill ${st}`, title: "Show what it's waiting for", onclick: () => document.querySelector(".pending-approvals .card")?.scrollIntoView({ behavior: "smooth", block: "end" }) }, st)
      : el("span", { class: `pill ${st}` }, st);
    header = a.outside ? topbar(
      [el("b", {}, a.name), pill],
      el("span", {}, `Outside agent${a.model ? ` · ${a.model}` : ""} · ${a.last_active ? `last seen ${ago(a.last_active)}` : "hasn't connected yet"}`),
      iconButton("gear", "Settings", () => outsideAgentDialog({ agent: a })),
    ) : topbar(
      [el("b", {}, a.name), pill],
      el("span", {}, m?.name ?? "?", contextTag(a), ` · ${a.dir}${model}`),
      st === "working" || st === "approval" ? iconButton("interrupt", "Interrupt", () => act(a, "interrupt")) : null,
      ["idle", "working", "approval", "background"].includes(st)
        ? iconButton("stop", "Stop", () => act(a, "stop"))
        : iconButton("play", "Start", () => act(a, "start"), { disabled: st === "offline" }),
      a.pages?.length ? iconButton("pages", `Pages (${a.pages.length})`, () => openPages(a.id)) : null,
      iconButton("gear", "Settings", () => agentDialog({ agent: a })),
    );
  } else if (v.type === "board") {
    header = topbar(el("b", {}, `#${v.id}`), "A board: every agent can read it, and @name notifies an agent");
  } else {
    const d = S.agentDms.find((x) => x.conv === v.id);
    header = topbar(el("b", {}, d ? d.parties.join(" ↔ ") : "Conversation"), "Between agents; you can read it here");
  }

  const strip = v.type === "agent" ? noteStrip(S.agents.get(v.id)) : null;

  // Re-rendering the same conversation (when an agent's status changes, say)
  // keeps the composer, so its text, focus and the phone's keyboard survive.
  const old = main.querySelector(":scope > .topbar");
  if (main.dataset.conv === conv && old && document.getElementById("messages")) {
    old.replaceWith(header);
    const oldStrip = main.querySelector(":scope > .note-strip");
    if (strip) oldStrip ? oldStrip.replaceWith(strip) : header.after(strip);
    else oldStrip?.remove();
    if (v.type === "agent") refreshControls(main, S.agents.get(v.id));
    renderMessages(true);
    return;
  }
  main.dataset.conv = conv;
  const composer = v.type === "dm" ? null : composerFor(conv);
  // The agent-to-agent view has no composer; replaceChildren would show a
  // null as the text "null", so leave it out.
  main.replaceChildren(...[header, strip, el("section", { class: "messages", id: "messages", onscroll: (e) => e.currentTarget.scrollTop < 600 && S.earlier.get(conv) && loadEarlier(conv) }), composer].filter(Boolean));
  renderMessages(false);
}

// An agent's status (set_status): what it says about itself, for the other
// agents and you. noteFirst is its first line.
const noteFirst = (note) => note.split("\n")[0];
const noteOpen = new Map(); // agent ID -> whether its whole status shows

// noteStrip shows an agent's status under its conversation's header: the
// first line, and the rest when opened.
function noteStrip(a) {
  if (!a?.note) return null;
  const rest = a.note.split("\n").slice(1).join("\n").trim();
  const head = [
    el("span", { class: "label" }, "Status"),
    el("span", { class: "first" }, noteFirst(a.note)),
    a.note_at ? el("span", { class: "when" }, ago(a.note_at)) : null,
  ];
  if (!rest) return el("div", { class: "note-strip", title: `What ${a.name} says about itself, for the other agents (set_status)` }, ...head);
  const body = el("div", { class: "note-body md" });
  body.innerHTML = markdown(rest);
  const box = el("details", { class: "note-strip", open: noteOpen.get(a.id) ?? false }, el("summary", { title: `What ${a.name} says about itself, for the other agents (set_status)` }, ...head), body);
  box.addEventListener("toggle", () => noteOpen.set(a.id, box.open));
  return box;
}

// statusSection is an agent's status in its settings, for you to change or
// clear; save() saves it if it changed.
function statusSection(agent, section) {
  const was = agent.note ?? "";
  const box = el("textarea", { rows: 4, maxlength: 2000, placeholder: "None set" });
  box.value = was;
  const count = el("span", { class: "sub" });
  const counted = () => (count.textContent = `${box.value.length} / 2000`);
  box.addEventListener("input", counted);
  counted();
  return {
    el: section("Status", box, el("p", { class: "help" }, `What ${agent.name} says about itself, with set_status: its role, what it's working on. The other agents see it in list_agents, and nobody is woken when it changes. You can change or clear it too. `, count)),
    save: async () => {
      if (box.value.trim() !== was.trim()) await api("PUT", `/api/agents/${agent.id}/status`, { text: box.value });
    },
  };
}

// rebuildComposer re-renders the conversation with a fresh composer, for
// changes the composer shows, such as replying to a message.
function rebuildComposer() {
  const main = document.getElementById("main");
  if (main) delete main.dataset.conv;
  renderMain();
}

// agentControls are the agent's model and effort, under the composer, as its
// runtime declares them. Changing one saves it as the settings dialog does:
// at once if the runtime can change it live, otherwise from the next turn.
// What a message to a working agent does: "queue" holds it for its next turn,
// "steer" sends it into the turn under way. Each device remembers its choice;
// Ctrl+Enter (⌘Enter) sends the other way.
const sendMode = () => (localStorage.getItem("chit-send-mode") === "steer" ? "steer" : "queue");
const SEND_MODES = { queue: "Queue for next turn", steer: "Steer this turn" };

const pendingFor = (agentId) => [...S.approvals.values()].filter((ap) => ap.agent_id === agentId);

// composerHint is the composer's placeholder: what sending will do.
function composerHint(a) {
  if (a.outside) return "Message (it gets it when it checks its messages)";
  const waiting = pendingFor(a.id);
  if (waiting.some((ap) => ap.kind === "plan")) return "Reply to send the plan back, with what to change";
  if (waiting.some((ap) => ap.kind === "question")) return "Reply instead of answering";
  if (waiting.length) return "Reply to deny, with your reason";
  if (["working", "starting"].includes(agentStatus(a))) return sendMode() === "steer" ? "Message (steers this turn)" : "Message (queued for its next turn)";
  return "Message";
}

function agentControls(a) {
  const rt = (S.machines.get(a.machine_id)?.info?.runtimes ?? []).find((r) => r.name === a.runtime);
  const decls = ["model", "effort"].map((k) => rt?.settings?.find((s) => s.key === k && s.type === "select")).filter(Boolean);
  const busy = ["working", "starting"].includes(agentStatus(a)) && !pendingFor(a.id).length;
  if (!decls.length && !busy) return null;
  const OTHER = "\u0000other";
  const box = el("div", { class: "controls", "data-key": JSON.stringify([decls, a.settings?.model, a.settings?.effort, a.model, busy, sendMode()]) });
  if (busy) {
    const text = el("span", { class: "t" }, SEND_MODES[sendMode()]);
    const sel = el("select", {
      "aria-label": "While it works, messages",
      title: "While it works: queue messages for its next turn, or steer the turn under way (Ctrl+Enter sends the other way)",
      onchange: () => {
        localStorage.setItem("chit-send-mode", sel.value);
        text.textContent = SEND_MODES[sel.value];
        const ta = document.querySelector(".composer textarea");
        if (ta) ta.placeholder = composerHint(a);
      },
    }, Object.entries(SEND_MODES).map(([v, l]) => el("option", { value: v, selected: v === sendMode() }, l)));
    box.append(el("label", { class: "chip send-mode set" }, text, icon("down"), sel));
  }
  for (const s of decls) {
    const value = a.settings?.[s.key] ?? "";
    const options = [...s.options];
    if (value && !options.includes(value)) options.push(value);
    const label = s.key === "model"
      ? (o) => o || (a.model ? `default (${a.model})` : "default model")
      : (o) => `${o || "default"} effort`;
    // A chip shows the current choice; the menu itself is the browser's
    // select, laid invisibly over the chip, so phones open their own picker,
    // and the chip is only as wide as the choice, not the longest option.
    const text = el("span", { class: "t" }, label(value));
    const show = (v) => (text.textContent = label(v));
    const sel = el("select", {
      "aria-label": s.label,
      title: s.label,
      onchange: async () => {
        let next = sel.value;
        if (next === OTHER) {
          next = (prompt(`${s.label}:`, value) ?? "").trim();
          if (!next) return void (sel.value = value);
        }
        show(next);
        sel.disabled = true;
        try {
          // The hub replaces all the settings, so send the others unchanged.
          await api("PATCH", `/api/agents/${a.id}`, { settings: { ...(S.agents.get(a.id)?.settings ?? {}), [s.key]: next } });
        } catch (err) {
          sel.value = value;
          show(value);
          alert(err.message);
        }
        sel.disabled = false;
      },
    },
      options.map((o) => el("option", { value: o, selected: o === value }, label(o))),
      s.custom ? el("option", { value: OTHER }, "Other…") : null);
    box.append(el("label", { class: `chip ${s.key} ${value ? "set" : ""}` }, text, icon("down"), sel));
  }
  return box;
}

// refreshControls updates the composer's model and effort when the agent's
// settings or runtime change, and leaves them alone otherwise, so an open
// menu stays open.
function refreshControls(main, a) {
  const box = main.querySelector(".composer");
  if (!box || !a) return;
  const ta = box.querySelector("textarea");
  if (ta) ta.placeholder = composerHint(a);
  const old = box.querySelector(".controls");
  const fresh = agentControls(a);
  if ((old?.dataset.key ?? "") === (fresh?.dataset.key ?? "")) return;
  const focused = old?.contains(document.activeElement) ? document.activeElement.getAttribute("aria-label") : null;
  if (old && fresh) old.replaceWith(fresh);
  else if (old) old.remove();
  else (box.querySelector(".bottom-row") ?? box).append(fresh);
  if (focused) [...(fresh?.querySelectorAll("select") ?? [])].find((s) => s.getAttribute("aria-label") === focused)?.focus();
}

function growTextarea(ta) {
  ta.style.height = "auto";
  ta.style.height = `${Math.min(ta.scrollHeight + 2, window.innerHeight * 0.4)}px`;
}

function replyingBar(conv) {
  const m = (S.messages.get(conv) ?? []).find((x) => x.id === S.replyTo);
  return el("div", { class: "replying" },
    el("button", { type: "button", class: "quote", onclick: () => scrollToMessage(S.replyTo) },
      "Replying to ", el("b", {}, m ? senderName(m) : `#${S.replyTo}`), m ? ` ${snippet(m.body, 60)}` : ""),
    el("button", { type: "button", class: "link x", "aria-label": "Cancel the reply", title: "Cancel the reply", onclick: () => { S.replyTo = null; rebuildComposer(); } }, icon("x")));
}

// ---------- attachments ----------

const attachDrafts = new Map(); // conv -> files attached in the composer, being or already uploaded
const MODEL_IMAGE_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp"];
const sizeText = (n) => (n >= 1 << 20 ? `${(n / (1 << 20)).toFixed(1)} MB` : n >= 1024 ? `${Math.round(n / 1024)} KB` : `${n} bytes`);

// canvasOf draws a decoded image at most max pixels on its longer side.
function canvasOf(bitmap, max) {
  const k = Math.min(1, max / Math.max(bitmap.width, bitmap.height));
  const c = document.createElement("canvas");
  c.width = Math.max(1, Math.round(bitmap.width * k));
  c.height = Math.max(1, Math.round(bitmap.height * k));
  c.getContext("2d").drawImage(bitmap, 0, 0, c.width, c.height);
  return c;
}

const blobOf = (canvas, type, quality) => new Promise((res) => canvas.toBlob(res, type, quality));

// prepare readies a file to upload: an image gets a thumbnail, and one too
// big for a model, or in a format it can't read (HEIC, say), is converted to
// a JPEG at most 2048 pixels across.
async function prepare(file) {
  let bitmap = null;
  if (file.type.startsWith("image/") && file.type !== "image/svg+xml") {
    try {
      bitmap = await createImageBitmap(file);
    } catch {
      bitmap = null;
    }
  }
  if (!bitmap) return { blob: file, name: file.name || "file", type: file.type, thumb: null };
  let thumb = canvasOf(bitmap, 320).toDataURL("image/jpeg", 0.75);
  if (thumb.length > 150_000) thumb = canvasOf(bitmap, 200).toDataURL("image/jpeg", 0.6);
  let blob = file, name = file.name || "image", type = file.type;
  const big = Math.max(bitmap.width, bitmap.height) > 2048 || file.size > 3.5 * (1 << 20);
  const readable = MODEL_IMAGE_TYPES.includes(file.type);
  if (big || !readable) {
    if (file.type === "image/gif" && !big) return { blob, name, type, thumb };
    const png = file.type === "image/png" && readable;
    const out = await blobOf(canvasOf(bitmap, 2048), png ? "image/png" : "image/jpeg", 0.85);
    if (out && (!png || out.size <= 3.5 * (1 << 20))) {
      blob = out;
      type = out.type;
    } else if (png) {
      blob = await blobOf(canvasOf(bitmap, 2048), "image/jpeg", 0.85);
      type = "image/jpeg";
    }
    if (type === "image/jpeg") name = name.replace(/\.[a-z0-9]+$/i, "") + ".jpg";
  }
  return { blob, name, type, thumb };
}

// attachFiles adds files to the composer of conv, an agent's conversation,
// and uploads them.
function attachFiles(conv, agentId, files) {
  const list = attachDrafts.get(conv) ?? [];
  attachDrafts.set(conv, list);
  for (const file of files) {
    if (list.length >= 10) {
      alert("At most 10 attachments to a message.");
      break;
    }
    if (file.size > 25 << 20) {
      alert(`${file.name} is over 25 MB, the most an attachment may be.`);
      continue;
    }
    const d = { key: Math.random().toString(36).slice(2), name: file.name || "file", size: file.size, mime: file.type, status: "uploading", thumbData: null };
    list.push(d);
    (async () => {
      try {
        const p = await prepare(file);
        Object.assign(d, { name: p.name, mime: p.type, size: p.blob.size, thumbData: p.thumb });
        drawDrafts(conv);
        const form = new FormData();
        form.append("file", p.blob, p.name);
        form.append("name", p.name);
        if (p.thumb) form.append("thumb", p.thumb);
        const res = await fetch(`/api/agents/${agentId}/attachments`, { method: "POST", body: form, credentials: "same-origin" });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) throw new Error(data.error || res.statusText);
        if (!list.includes(d)) {
          // Removed while it uploaded: take it back.
          api("DELETE", `/api/attachments/${data.id}`).catch(() => {});
          return;
        }
        Object.assign(d, { id: data.id, mime: data.mime, size: data.size, status: "done" });
      } catch (err) {
        Object.assign(d, { status: "error", error: err.message });
      }
      drawDrafts(conv);
    })();
  }
  drawDrafts(conv);
}

// drawDrafts shows the composer's attachments, if it's on screen.
function drawDrafts(conv) {
  const box = document.querySelector(".composer .att-drafts");
  if (!box || convOf(S.view) !== conv) return;
  const list = attachDrafts.get(conv) ?? [];
  box.replaceChildren(...list.map((d) =>
    el("div", { class: `att-chip ${d.status}`, title: d.status === "error" ? d.error : d.name },
      d.thumbData || (d.id && d.thumb) ? el("img", { src: d.thumbData || `/api/attachments/${d.id}/thumb`, alt: "" }) : icon("file"),
      el("span", { class: "n" }, d.name),
      el("span", { class: "sub" }, d.status === "uploading" ? "Uploading…" : d.status === "error" ? "Failed" : sizeText(d.size)),
      el("button", {
        type: "button",
        class: "link x",
        "aria-label": `Remove ${d.name}`,
        onclick: () => {
          attachDrafts.set(conv, list.filter((x) => x !== d));
          if (d.id) api("DELETE", `/api/attachments/${d.id}`).catch(() => {});
          drawDrafts(conv);
        },
      }, icon("x")))));
  box.hidden = !list.length;
}

// attachmentsEl shows a sent message's attachments: images as thumbnails,
// which open in full; other files as links that download them.
function attachmentsEl(atts) {
  if (!atts?.length) return null;
  return el("div", { class: "atts" }, atts.map((a) => {
    const href = a.id ? `/api/attachments/${a.id}` : null;
    if (a.thumbData || a.thumb) {
      return el(href ? "a" : "span", { class: "att img", href, target: "_blank", rel: "noopener", title: `${a.name}, ${sizeText(a.size)}` },
        el("img", { src: a.thumbData || `/api/attachments/${a.id}/thumb`, alt: a.name, loading: "lazy" }));
    }
    return el(href ? "a" : "span", { class: "att file", href, download: a.name, title: `Download ${a.name}` },
      icon("file"), el("span", { class: "n" }, a.name), el("span", { class: "sub" }, sizeText(a.size)));
  }));
}

function composerFor(conv) {
  const ta = el("textarea", {
    rows: 1,
    enterkeyhint: "send",
    placeholder: S.view.type === "board" ? `Post to #${S.view.id}` : S.view.type === "agent" && S.agents.has(S.view.id) ? composerHint(S.agents.get(S.view.id)) : "Message",
    oninput: (e) => {
      S.drafts.set(conv, e.target.value);
      growTextarea(e.target);
    },
    onkeydown: (e) => {
      if (e.key !== "Enter" || e.shiftKey || e.isComposing) return;
      if (e.ctrlKey || e.metaKey) {
        // Sends the other way: steer instead of queue, or the reverse.
        e.preventDefault();
        e.target.form.dataset.other = "1";
        e.target.form.requestSubmit();
      } else if (matchMedia("(pointer: fine)").matches) {
        e.preventDefault();
        e.target.form.requestSubmit();
      }
    },
  });
  ta.value = S.drafts.get(conv) || "";
  // Files go to the agent's machine: an outside agent has none.
  const agentId = S.view.type === "agent" && S.agents.has(S.view.id) && !S.agents.get(S.view.id).outside ? S.view.id : null;
  const add = (files) => agentId && files.length && attachFiles(conv, agentId, files);
  ta.addEventListener("paste", (e) => {
    const files = [...(e.clipboardData?.files ?? [])];
    if (files.length && agentId) {
      e.preventDefault();
      add(files);
    }
  });
  const picker = agentId ? el("input", { type: "file", multiple: true, hidden: true, onchange: (e) => { add([...e.target.files]); e.target.value = ""; } }) : null;
  const form = el(
    "form",
    {
      class: "composer",
      ondragover: (e) => {
        if (!agentId || ![...(e.dataTransfer?.types ?? [])].includes("Files")) return;
        e.preventDefault();
        form.classList.add("drop");
      },
      ondragleave: (e) => {
        if (!form.contains(e.relatedTarget)) form.classList.remove("drop");
      },
      ondrop: (e) => {
        form.classList.remove("drop");
        if (!agentId || !e.dataTransfer?.files?.length) return;
        e.preventDefault();
        add([...e.dataTransfer.files]);
      },
      onsubmit: async (e) => {
        e.preventDefault();
        const body = ta.value;
        const drafts = attachDrafts.get(conv) ?? [];
        if (drafts.some((d) => d.status === "uploading")) return alert("Wait for the attachments to finish uploading.");
        const atts = drafts.filter((d) => d.status === "done");
        if (!body.trim() && !atts.length) return;
        attachDrafts.delete(conv);
        drawDrafts(conv);
        ta.value = "";
        growTextarea(ta);
        S.drafts.delete(conv);
        const replying = S.replyTo;
        const other = e.target.dataset.other === "1";
        delete e.target.dataset.other;
        const steer = S.view.type === "agent" && (sendMode() === "steer") !== other;
        // The message shows at once, faded, until the hub has it.
        const mine = { body, attachments: atts };
        sending.set(conv, [...(sending.get(conv) ?? []), mine]);
        renderMessages(false);
        const done = () => sending.set(conv, (sending.get(conv) ?? []).filter((x) => x !== mine));
        try {
          const m = await api("POST", "/api/messages", { conv, body, reply_to: replying, steer, attachments: atts.map((d) => d.id) });
          done();
          if (S.messages.has(conv)) mergeMessages(conv, [m]);
          if (replying) {
            S.replyTo = null;
            rebuildComposer();
          } else if (convOf(S.view) === conv) renderMessages(false);
        } catch (err) {
          done();
          if (convOf(S.view) === conv) renderMessages(true);
          ta.value = body;
          growTextarea(ta);
          attachDrafts.set(conv, [...atts, ...(attachDrafts.get(conv) ?? [])]);
          drawDrafts(conv);
          alert(err.message);
        }
      },
    },
    picker,
    el("div", { class: "box" },
      S.replyTo ? replyingBar(conv) : null,
      agentId ? el("div", { class: "att-drafts", hidden: true }) : null,
      ta),
    el("button", { class: "primary", "aria-label": "Send" }, icon("send"), el("span", { class: "send-label" }, "Send")),
    // Under the message box: attach, then the agent's model and effort.
    agentId
      ? el("div", { class: "bottom-row" },
          el("button", { type: "button", class: "chip attach", title: "Attach files (or paste, or drop them here)", "aria-label": "Attach files", onclick: () => picker.click() }, icon("clip")),
          agentControls(S.agents.get(agentId)))
      : null,
  );
  requestAnimationFrame(() => {
    growTextarea(ta);
    drawDrafts(conv);
  });
  return form;
}

function emptyConversation() {
  if (S.view.type !== "agent") return "No messages yet.";
  const a = S.agents.get(S.view.id);
  const m = a && S.machines.get(a.machine_id);
  if (a?.outside) return `No messages yet. ${a.name} runs outside chit: it gets your messages when it checks for them, and answers here. Its settings (the gear) show how to connect it.`;
  if (a && m && !m.online) return `No messages yet. ${m.name} is offline: start chit host there to talk to ${a.name}.`;
  return "No messages yet. Say hello: the agent starts when you send one.";
}

// ---------- usage ----------

const thousands = (n) => Math.round(n).toLocaleString();

// untilText says when t (Unix seconds) comes: "at 3:49 PM (in 1h 12m)", or
// "on Dec 4 at 2:59 AM" if it's not today.
function untilText(t) {
  const d = new Date(t * 1000);
  const mins = Math.ceil((d - Date.now()) / 60000);
  if (mins <= 0) return "about now";
  const day = d.toDateString() === new Date().toDateString() ? "" : `on ${d.toLocaleDateString([], { month: "short", day: "numeric" })} `;
  const inText = mins < 60 ? `${mins}m` : mins < 48 * 60 ? `${Math.floor(mins / 60)}h${mins % 60 ? ` ${mins % 60}m` : ""}` : `${Math.round(mins / 1440)} days`;
  return `${day}at ${d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })} (in ${inText})`;
}

// contextTag shows how full the agent's context is, after its last turn.
function contextTag(a) {
  const c = a.usage?.context;
  if (!c || !c.max) return null;
  const pct = Math.round((c.used / c.max) * 100);
  return el("span", { class: `ctx ${pct >= 80 ? "high" : ""}`, title: `${thousands(c.used)} of ${thousands(c.max)} tokens of context, after its last turn` }, ` · ${pct}% context`);
}

// limitRows show an account's usage limits, each as a bar.
function limitRows(windows) {
  return windows.map((w) => {
    const pct = Math.round(w.used_percent);
    return el("div", { class: `limit ${w.blocked || pct >= 100 ? "blocked" : pct >= 80 ? "high" : ""}` },
      el("span", { class: "name" }, w.name),
      el("span", { class: "bar" }, el("span", { style: `width:${Math.min(100, pct)}%` })),
      el("span", { class: "pct" }, `${pct}%`),
      el("span", { class: "sub" }, w.resets_at ? `resets ${untilText(w.resets_at)}` : ""));
  });
}

// limitsCard shows a machine's usage limits for each runtime, from whichever
// of its agents reported them last.
const RUNTIME_TITLES = { claude: "Claude Code", codex: "Codex" };
const runtimeTitle = (rt) => RUNTIME_TITLES[rt] ?? rt;

// limitsCard shows a machine's accounts' usage limits, for each runtime, with
// a button that has the machine look them up again.
const refreshingMachine = new Map(); // machine -> when its refresh was asked for

function limitsCard(m) {
  const rows = [...S.limits.values()].filter((l) => l.machine_id === m.id && l.windows.length);
  if (!rows.length && !m.online) return null;
  const busy = Date.now() - (refreshingMachine.get(m.id) ?? 0) < 8000;
  const refresh = el("button", {
    class: "link",
    title: m.online ? `Have ${m.name} look up its accounts' limits again (without starting a turn)` : `${m.name} is offline`,
    disabled: busy || !m.online,
    onclick: async () => {
      refreshingMachine.set(m.id, Date.now());
      renderMain();
      try {
        await api("POST", `/api/machines/${m.id}/limits/refresh`);
      } catch (err) {
        refreshingMachine.delete(m.id);
        alert(err.message);
      }
      setTimeout(() => S.view.type === "machine" && S.view.id === m.id && renderMain(), 8100);
    },
  }, busy ? "Refreshing…" : "Refresh");
  return el("div", { class: "card" },
    el("div", { class: "card-head" }, el("h3", {}, "Usage limits"), refresh, el("button", { class: "link", onclick: () => go({ type: "usage" }) }, "All accounts")),
    rows.length
      ? rows.map((l) => el("div", { class: "limits" },
          el("div", { class: "limits-head" }, el("b", {}, runtimeTitle(l.runtime)), el("span", { class: "sub" }, [l.account, `as of ${ago(l.at)}`].filter(Boolean).join(" · "))),
          ...limitRows(l.windows)))
      : el("p", { class: "sub" }, "None reported yet. Refresh to look them up."));
}

// accounts groups what the machines report by account: one account used on
// several machines is one entry, with the latest report of its limits.
function accounts() {
  const groups = new Map();
  for (const l of S.limits.values()) {
    if (!S.machines.has(l.machine_id)) continue;
    const key = `${l.runtime}:${l.account || `machine ${l.machine_id}`}`;
    const g = groups.get(key) ?? { runtime: l.runtime, account: l.account, plan: l.plan, machines: [], latest: null };
    g.machines.push(S.machines.get(l.machine_id).name);
    if (!g.latest || l.at > g.latest.at) g.latest = l;
    g.plan ||= l.plan;
    groups.set(key, g);
  }
  return [...groups.values()].sort((a, b) => a.runtime.localeCompare(b.runtime) || String(a.account).localeCompare(String(b.account)));
}

// usageHint is the sidebar's note on the most-used limit, when one is high.
function usageHint() {
  let top = 0;
  for (const g of accounts()) for (const w of g.latest.windows) top = Math.max(top, w.blocked ? 100 : w.used_percent);
  return top >= 80 ? el("span", { class: `sub ${top >= 100 ? "warn" : ""}`, title: "The most-used usage limit across your accounts" }, `${Math.round(top)}%`) : null;
}

let refreshing = 0;

// The hub's health: how big its database is and what fills it. It's loaded
// when the Usage page opens (it costs the hub a read of every message), and
// again after a minute.
const HEALTH = { data: null, at: 0, loading: false, error: "" };

async function loadHealth() {
  HEALTH.loading = true;
  try {
    HEALTH.data = await api("GET", "/api/health");
    HEALTH.error = "";
  } catch (err) {
    HEALTH.error = err.message;
  }
  HEALTH.at = Date.now();
  HEALTH.loading = false;
  if (S.view.type === "usage") renderMain();
}

// Sizes in decimal units, as Cloudflare states its limits.
const mb = (n) => (n >= 1e9 ? `${(n / 1e9).toFixed(2)} GB` : n >= 1e6 ? `${(n / 1e6).toFixed(1)} MB` : `${Math.round(n / 1e3)} KB`);

function healthCard() {
  if (!HEALTH.loading && Date.now() - HEALTH.at > 60_000) loadHealth();
  const h = HEALTH.data;
  const head = el("div", { class: "card-head" }, el("h3", {}, "Hub"), el("span", { class: "sub" }, "chit's server: one Cloudflare Durable Object"));
  if (!h) return el("div", { class: "card" }, head, el("p", { class: HEALTH.error ? "error-text" : "sub" }, HEALTH.error ? `Couldn't load it: ${HEALTH.error}` : "Loading…"));
  const pct = (h.db_bytes / h.max_bytes) * 100;
  const total = h.messages.total || 1;
  // Its growth, by how much a message takes (with its share of the rest)
  // and how many come a day.
  const perDay = (h.db_bytes / total) * h.messages.per_day;
  const left = perDay > 0 ? (h.max_bytes - h.db_bytes) / perDay : Infinity;
  const when = left === Infinity ? "" : left > 730 ? `about ${Math.round(left / 365)} years` : left > 60 ? `about ${Math.round(left / 30)} months` : `about ${Math.round(left)} days`;
  const kindName = { activity: "tool activity", message: "messages", event: "events" };
  const kinds = h.messages.kinds.map((k) => `${thousands(k.n)} ${kindName[k.kind] ?? k.kind} (${mb(k.bytes)} of text)`).join(", ");
  const c = h.connections;
  return el("div", { class: "card" }, head,
    el("div", { class: "limits" },
      el("div", { class: `limit ${pct >= 80 ? "high" : ""}` },
        el("span", { class: "name" }, "Database"),
        el("span", { class: "bar" }, el("span", { style: `width:${Math.max(0.5, Math.min(100, pct))}%` })),
        el("span", { class: "pct" }, pct < 1 ? "<1%" : `${Math.round(pct)}%`),
        el("span", { class: "sub" }, `${mb(h.db_bytes)} of ${mb(h.max_bytes)}`))),
    el("p", { class: "sub" }, perDay > 0
      ? `Grows about ${mb(perDay)} a day; at that rate it would be full in ${when}. chit keeps every message.`
      : "chit keeps every message."),
    el("p", { class: "sub" }, `${thousands(h.messages.total)} messages${h.messages.since ? ` since ${new Date(h.messages.since).toLocaleDateString()}` : ""}, about ${thousands(h.messages.per_day)} a day lately: ${kinds}.`),
    el("p", { class: "sub" }, `Connected: ${c.machines} machine${c.machines === 1 ? "" : "s"}, ${c.browsers} browser${c.browsers === 1 ? "" : "s"}.`));
}

function renderUsage(main) {
  delete main.dataset.page;
  const refresh = el("button", {
    title: "Ask every machine to look up its accounts' limits again",
    disabled: Date.now() - refreshing < 8000,
    onclick: async () => {
      refreshing = Date.now();
      renderMain();
      try {
        await api("POST", "/api/limits/refresh");
      } catch (err) {
        alert(err.message);
      }
      setTimeout(() => S.view.type === "usage" && renderMain(), 8100);
    },
  }, Date.now() - refreshing < 8000 ? "Refreshing…" : "Refresh");
  const cards = accounts().map((g) =>
    el("div", { class: "card" },
      el("div", { class: "card-head" },
        el("h3", {}, runtimeTitle(g.runtime)),
        g.plan ? el("span", { class: "pill" }, g.plan) : null),
      el("div", { class: "sub acct" }, [g.account || "Account not known yet", `on ${g.machines.sort().join(", ")}`, `as of ${ago(g.latest.at)}`].join(" · ")),
      g.latest.windows.length
        ? el("div", { class: "limits" }, ...limitRows(g.latest.windows))
        : el("p", { class: "sub" }, "No limits reported (an API key, say, has none).")));
  // Each agent's context, fullest first.
  const ctx = [...S.agents.values()]
    .filter((a) => a.usage?.context?.max)
    .map((a) => ({ a, pct: Math.round((a.usage.context.used / a.usage.context.max) * 100) }))
    .sort((x, y) => y.pct - x.pct);
  if (ctx.length) {
    cards.push(el("div", { class: "card" },
      el("div", { class: "card-head" }, el("h3", {}, "Context"), el("span", { class: "sub" }, "after each agent's last turn")),
      el("div", { class: "limits" }, ...ctx.map(({ a, pct }) =>
        el("div", { class: `limit link-row ${pct >= 80 ? "high" : ""}`, onclick: () => go({ type: "agent", id: a.id }) },
          el("span", { class: "name" }, a.name),
          el("span", { class: "bar" }, el("span", { style: `width:${Math.min(100, pct)}%` })),
          el("span", { class: "pct" }, `${pct}%`),
          el("span", { class: "sub" }, `${thousands(a.usage.context.used)} of ${thousands(a.usage.context.max)} tokens`))))));
  }
  const none = !cards.length;
  cards.push(healthCard());
  main.replaceChildren(
    topbar(el("b", {}, "Usage"), "Your accounts' usage limits, how full each agent's context is, and the hub's storage", refresh),
    el("div", { class: "cards" },
      none ? el("p", { class: "sub" }, "No limits reported yet. Machines report their accounts' limits when chit host 2.0.5 or later connects, and agents their context after each turn.") : null,
      ...cards));
}

// ---------- map ----------

// The map shows who may reach whom. Each agent is open (it may message any
// agent and post to any board) or restricted to the agents and boards it has
// arrows to. An arrow's head says how its receiver takes what comes along it:
// filled wakes it, hollow holds it for its next turn, a bar ignores it.
// Dotted arrows from a board go to the agents that follow it; faint ones show
// whom open agents messaged lately, and red dashed ones where a restricted
// agent did but may not now. The hub keeps the layout.
const MAP = {
  loaded: false,
  loading: false,
  layout: {},
  traffic: [],
  days: 30,
  view: null, // the part of the map in sight: {x, y, w, h}
  sel: null, // {node: key} or {from: key, to: key}
  note: null, // {agent, text}: what restricting an agent started it with
  showTraffic: localStorage.getItem("chit-map-traffic") !== "off",
  drag: null,
  dirty: false,
  pointers: new Map(),
  panelSig: "",
};
const AGENT_R = 22;
const MAP_COLORS = { open: "var(--muted)", allowed: "var(--accent)", refused: "var(--error)", follow: "var(--approval)" };

async function loadMap() {
  if (MAP.loading) return;
  MAP.loading = true;
  try {
    const m = await api("GET", "/api/map");
    MAP.layout = m.layout ?? {};
    MAP.traffic = m.traffic ?? [];
    MAP.days = m.days ?? 30;
    MAP.loaded = true;
    MAP.error = "";
  } catch (err) {
    MAP.error = err.message;
  }
  MAP.loading = false;
  if (S.view.type === "map") {
    MAP.panelSig = "";
    renderMain();
  }
}

let measure = null;
function textWidth(s) {
  measure ??= document.createElement("canvas").getContext("2d");
  measure.font = `600 12px ${getComputedStyle(document.body).fontFamily}`;
  return measure.measureText(s).width;
}

const reachOf = (a) => a.reach ?? { open: true, agents: [], boards: [], new_boards: true };
const wakeOf = (a) => ({ dm_human: "wake", dm_agents: "wake", mentions: "wake", boards: {}, agents: {}, ...a.wake });
const ruleLabel = (v) => RULES.find(([k]) => k === v)?.[1] ?? v;

// The nodes: agents (by machine, then name) and boards, where the human put
// them, or else agents on a ring with boards inside it.
function mapNodes() {
  const nodes = new Map();
  const machines = [...S.machines.values()].sort((a, b) => a.name.localeCompare(b.name));
  const hue = new Map(machines.map((m, i) => [m.id, Math.round((i * 137.5 + 210) % 360)]));
  const mname = (a) => S.machines.get(a.machine_id)?.name ?? "";
  const agents = [...S.agents.values()].sort((a, b) => mname(a).localeCompare(mname(b)) || a.name.localeCompare(b.name));
  for (const a of agents) nodes.set(`a:${a.id}`, { key: `a:${a.id}`, kind: "agent", a, hue: hue.get(a.machine_id) ?? 0, lw: textWidth(a.name) + 6 });
  for (const b of S.boards) nodes.set(`b:${b}`, { key: `b:${b}`, kind: "board", board: b, w: Math.ceil(textWidth(`#${b}`)) + 26, h: 28 });
  const all = [...nodes.values()];
  const ring = (list, r, turn = 0) => list.forEach((n, i) => {
    const t = -Math.PI / 2 + (2 * Math.PI * (i + turn)) / Math.max(1, list.length);
    n.dx = r * Math.cos(t);
    n.dy = r * Math.sin(t);
  });
  const as = all.filter((n) => n.kind === "agent");
  const bs = all.filter((n) => n.kind === "board");
  const R = Math.max(240, as.length * 26);
  ring(as, R);
  ring(bs, bs.length > 1 ? Math.min(R * 0.5, Math.max(80, bs.length * 24)) : 0, 0.5);
  const placed = [];
  for (const n of all) {
    const p = MAP.layout[n.key];
    if (p) {
      [n.x, n.y] = p;
      placed.push(n);
    }
  }
  // Those the human hasn't placed go to their spot on the ring, or near it.
  for (const n of all) {
    if (n.x !== undefined) continue;
    let [x, y] = [n.dx, n.dy];
    for (let k = 1; k < 80 && placed.some((o) => Math.hypot(o.x - x, o.y - y) < 76); k++) {
      x = n.dx + 12 * k * Math.cos(k * 2.4);
      y = n.dy + 12 * k * Math.sin(k * 2.4);
    }
    [n.x, n.y] = [x, y];
    placed.push(n);
  }
  return nodes;
}

// How an arrow looks: its kind (follow, open, allowed or refused) and head
// (the rule it meets: wake, inbox or off).
function edgeLook(from, to) {
  if (from.startsWith("b:")) {
    const a = S.agents.get(to.slice(2));
    return { kind: "follow", head: (a && wakeOf(a).boards[from.slice(2)]) || "off" };
  }
  const a = S.agents.get(from.slice(2));
  const r = reachOf(a);
  const id = to.slice(2);
  const kind = r.open ? "open" : (to.startsWith("a:") ? r.agents : r.boards).includes(id) ? "allowed" : "refused";
  const b = to.startsWith("a:") ? S.agents.get(id) : null;
  return { kind, head: b ? (wakeOf(b).agents[a.id] ?? wakeOf(b).dm_agents) : "wake" };
}

function mapEdges(nodes) {
  const edges = new Map();
  const add = (from, to, props) => {
    if (from === to || !nodes.has(from) || !nodes.has(to)) return;
    const k = `${from}>${to}`;
    edges.set(k, { from, to, ...edges.get(k), ...props });
  };
  for (const a of S.agents.values()) {
    const r = reachOf(a);
    const w = wakeOf(a);
    if (!r.open) {
      for (const id of r.agents) add(`a:${a.id}`, `a:${id}`, {});
      for (const b of r.boards) add(`a:${a.id}`, `b:${b}`, {});
    }
    for (const b of Object.keys(w.boards)) add(`b:${b}`, `a:${a.id}`, {});
    for (const id of Object.keys(w.agents)) add(`a:${id}`, `a:${a.id}`, {});
  }
  if (MAP.showTraffic) for (const t of MAP.traffic) add(`a:${t.from}`, t.agent ? `a:${t.agent}` : `b:${t.board}`, { n: t.n });
  for (const e of edges.values()) Object.assign(e, edgeLook(e.from, e.to));
  return edges;
}

const sentBy = (id) => new Map(MAP.traffic.filter((t) => t.from === id).map((t) => [t.agent ? `a:${t.agent}` : `b:${t.board}`, t.n]));

// Whether a point is on a node: an agent's circle or the name under it, or
// a board's box.
function insideNode(n, x, y, pad = 4, circle = false) {
  if (n.kind === "agent") {
    return Math.hypot(x - n.x, y - n.y) < AGENT_R + pad || (!circle && Math.abs(x - n.x) < n.lw / 2 + pad && y > n.y && y < n.y + AGENT_R + 21 + pad);
  }
  return Math.abs(x - n.x) < n.w / 2 + pad && Math.abs(y - n.y) < n.h / 2 + pad;
}

// The curve from one node to another, bowed to one side (so arrows both ways
// don't overlap), from the edge of one to the edge of the other. Nodes too
// close for that get it between their circles alone, names or not.
function edgePath(a, b, tight = false) {
  const dx = b.x - a.x;
  const dy = b.y - a.y;
  const d = Math.hypot(dx, dy) || 1;
  const k = Math.min(26, d * 0.12);
  const c = { x: (a.x + b.x) / 2 - (dy / d) * k, y: (a.y + b.y) / 2 + (dx / d) * k };
  const at = (t) => ({ x: (1 - t) ** 2 * a.x + 2 * (1 - t) * t * c.x + t * t * b.x, y: (1 - t) ** 2 * a.y + 2 * (1 - t) * t * c.y + t * t * b.y });
  let lo = 0;
  let hi = 0.5;
  for (let i = 0; i < 16; i++) {
    const m = (lo + hi) / 2;
    const p = at(m);
    if (insideNode(a, p.x, p.y, tight ? 0 : 4, tight)) lo = m;
    else hi = m;
  }
  const t0 = hi;
  lo = 0.5;
  hi = 1;
  for (let i = 0; i < 16; i++) {
    const m = (lo + hi) / 2;
    const p = at(m);
    if (insideNode(b, p.x, p.y, tight ? 2 : 7, tight)) hi = m;
    else lo = m;
  }
  const t1 = lo;
  if (t1 <= t0 + 0.02) return tight ? null : edgePath(a, b, true);
  const p0 = at(t0);
  const p2 = at(t1);
  const q = {
    x: a.x * (1 - t0) * (1 - t1) + c.x * ((1 - t0) * t1 + t0 * (1 - t1)) + b.x * t0 * t1,
    y: a.y * (1 - t0) * (1 - t1) + c.y * ((1 - t0) * t1 + t0 * (1 - t1)) + b.y * t0 * t1,
  };
  const f = (v) => v.toFixed(1);
  return `M${f(p0.x)},${f(p0.y)} Q${f(q.x)},${f(q.y)} ${f(p2.x)},${f(p2.y)}`;
}

function mapMarkers() {
  return Object.entries(MAP_COLORS).map(([k, c]) => {
    const m = (head, path, refX) =>
      `<marker id="mk-${k}-${head}" viewBox="0 0 10 10" refX="${refX}" refY="5" markerWidth="11" markerHeight="11" markerUnits="userSpaceOnUse" orient="auto">${path}</marker>`;
    return m("wake", `<path d="M0,0 L10,5 L0,10 z" style="fill:${c}"/>`, 9) +
      m("inbox", `<path d="M1.5,1.5 L9,5 L1.5,8.5 z" style="fill:var(--bg);stroke:${c};stroke-width:1.6"/>`, 9) +
      m("off", `<path d="M8,0 V10" style="stroke:${c};stroke-width:2.6"/>`, 8);
  }).join("");
}

const LOCK = `<g class="lock" transform="translate(-27,-29)"><circle cx="6" cy="7" r="9"/><rect x="2" y="6" width="8" height="6.5" rx="1.5"/><path d="M3.8,6 V4.6 a2.2,2.2 0 0 1 4.4,0 V6"/></g>`;

function nodeSvg(n) {
  const sel = MAP.sel?.node === n.key ? " sel" : "";
  const near = MAP.sel?.node && MAP.sel.node !== n.key && !MAP.near?.has(n.key) ? " dim" : "";
  const at = `transform="translate(${n.x.toFixed(1)},${n.y.toFixed(1)})"`;
  if (n.kind === "board") {
    const { w, h } = n;
    return `<g class="node board${sel}${near}" data-key="${esc(n.key)}" ${at}>` +
      `<rect class="halo" x="${-w / 2 - 5}" y="${-h / 2 - 5}" width="${w + 10}" height="${h + 10}" rx="${h / 2 + 5}"/>` +
      `<rect class="body" x="${-w / 2}" y="${-h / 2}" width="${w}" height="${h}" rx="${h / 2}"/>` +
      `<text class="blabel" dy="0.35em">#${esc(n.board)}</text><title>#${esc(n.board)}</title></g>`;
  }
  const a = n.a;
  const ini = (a.name.replace(/[^a-z0-9]/gi, "").slice(0, 2) || "?").toUpperCase();
  const st = agentStatus(a);
  return `<g class="node agent${sel}${near}" data-key="${esc(n.key)}" ${at}>` +
    `<circle class="halo" r="${AGENT_R + 6}"/>` +
    `<circle class="body" r="${AGENT_R}" style="stroke:hsl(${n.hue} 60% 52%)"/>` +
    `<text class="ini" dy="0.35em">${esc(ini)}</text>` +
    `<circle class="st ${esc(st)}" cx="16" cy="-16" r="5.5"/>` +
    (reachOf(a).open ? "" : LOCK) +
    `<text class="label" y="${AGENT_R + 16}">${esc(a.name)}</text>` +
    `<title>${esc(a.name)} · ${esc(S.machines.get(a.machine_id)?.name ?? "")} · ${esc(st)}${reachOf(a).open ? "" : " · restricted"}</title></g>`;
}

function edgeSvg(e) {
  const d = edgePath(MAP.nodes.get(e.from), MAP.nodes.get(e.to));
  if (!d) return "";
  const s = MAP.sel;
  const sel = s?.from === e.from && s?.to === e.to ? " sel" : "";
  const dim = s?.node && e.from !== s.node && e.to !== s.node ? " dim" : "";
  const width = e.kind === "open" && e.n ? ` style="stroke-width:${(1.2 + Math.min(2.4, Math.log10(e.n + 1))).toFixed(1)}"` : "";
  return `<g class="edge ${e.kind}${sel}${dim}" data-from="${esc(e.from)}" data-to="${esc(e.to)}">` +
    `<path class="hit" d="${d}"/><path class="line" d="${d}"${width} marker-end="url(#mk-${e.kind}-${e.head})"/></g>`;
}

function handleSvg() {
  const n = MAP.nodes.get(MAP.sel?.node);
  if (!n) return "";
  const x = n.x + (n.kind === "agent" ? AGENT_R + 16 : n.w / 2 + 16);
  return `<g class="handle" data-handle="${esc(n.key)}" transform="translate(${x.toFixed(1)},${n.y.toFixed(1)})">` +
    `<circle class="pad" r="18"/><circle class="ring" r="10"/><path d="M-4.5,0 H4.5 M0,-4.5 V4.5"/><title>Drag to an agent or board to add an arrow</title></g>`;
}

// Draws the map afresh from what's known; while something is being dragged,
// only once it's let go.
function computeMap() {
  MAP.nodes = mapNodes();
  MAP.edges = mapEdges(MAP.nodes);
}

function paintMap() {
  if (!MAP.svg) return;
  const s = MAP.sel?.node;
  MAP.near = new Set();
  if (s) for (const e of MAP.edges.values()) if (e.from === s || e.to === s) MAP.near.add(e.from === s ? e.to : e.from);
  MAP.edgeLayer.innerHTML = [...MAP.edges.values()].map(edgeSvg).join("");
  MAP.nodeLayer.innerHTML = [...MAP.nodes.values()].map(nodeSvg).join("") + handleSvg();
  const d = MAP.drag;
  if (d?.mode === "connect" && d.to) {
    const n = MAP.nodes.get(d.from);
    MAP.tempLayer.innerHTML = n ? `<path class="map-temp" d="M${n.x},${n.y} L${d.to.x},${d.to.y}"/>` : "";
  } else MAP.tempLayer.innerHTML = "";
}

function setViewBox() {
  const svg = MAP.svg;
  const v = MAP.view;
  if (!svg || !v || !svg.clientWidth || !svg.clientHeight) return;
  // The view keeps the shape of the canvas, so a point on screen maps to
  // the map simply.
  const h = v.w * (svg.clientHeight / svg.clientWidth);
  v.y += (v.h - h) / 2;
  v.h = h;
  svg.setAttribute("viewBox", `${v.x} ${v.y} ${v.w} ${v.h}`);
}

function fitMap() {
  const svg = MAP.svg;
  if (!svg?.clientWidth) return;
  const ns = [...MAP.nodes.values()];
  if (!ns.length) {
    MAP.view = { x: -300, y: -200, w: 600, h: 400 };
    return setViewBox();
  }
  const xs = ns.flatMap((n) => (n.kind === "agent" ? [n.x - 60, n.x + 60] : [n.x - n.w / 2 - 30, n.x + n.w / 2 + 30]));
  const ys = ns.flatMap((n) => (n.kind === "agent" ? [n.y - 40, n.y + 50] : [n.y - 30, n.y + 30]));
  const [x0, x1, y0, y1] = [Math.min(...xs), Math.max(...xs), Math.min(...ys), Math.max(...ys)];
  const aspect = svg.clientHeight / svg.clientWidth;
  const w = Math.max(420, x1 - x0, (y1 - y0) / aspect);
  MAP.view = { x: (x0 + x1) / 2 - w / 2, y: (y0 + y1) / 2 - (w * aspect) / 2, w, h: w * aspect };
  setViewBox();
}

function zoomMap(s, p) {
  const v = MAP.view;
  if (!v) return;
  p ??= { x: v.x + v.w / 2, y: v.y + v.h / 2 };
  const w = Math.max(150, Math.min(30000, v.w * s));
  const k = w / v.w;
  v.x = p.x - (p.x - v.x) * k;
  v.y = p.y - (p.y - v.y) * k;
  v.w = w;
  v.h *= k;
  setViewBox();
}

function toMap(x, y) {
  const r = MAP.svg.getBoundingClientRect();
  const v = MAP.view;
  return { x: v.x + ((x - r.left) / r.width) * v.w, y: v.y + ((y - r.top) / r.height) * v.h };
}

let layoutTimer = null;
function saveLayout() {
  MAP.layout = Object.fromEntries([...MAP.nodes.values()].map((n) => [n.key, [Math.round(n.x), Math.round(n.y)]]));
  clearTimeout(layoutTimer);
  layoutTimer = setTimeout(() => api("PUT", "/api/map/layout", { layout: MAP.layout }).catch((err) => console.error(err)), 400);
}

function selectOnMap(sel) {
  MAP.sel = sel;
  if (!sel?.node || sel.node !== `a:${MAP.note?.agent}`) MAP.note = null;
  paintMap();
  drawPanel();
}

// The map's pointer handling: drag a node to move it, or from the + beside
// the selected one (or with Shift) to another to add an arrow; drag the
// background to move around, and pinch or scroll to zoom.
function mapPointers(svg) {
  svg.addEventListener("pointerdown", (e) => {
    if (e.pointerType === "mouse" && e.button !== 0) return;
    MAP.pointers.set(e.pointerId, { x: e.clientX, y: e.clientY });
    svg.setPointerCapture(e.pointerId);
    if (MAP.pointers.size === 2) {
      const [a, b] = [...MAP.pointers.values()];
      MAP.drag = { mode: "pinch", dist: Math.hypot(a.x - b.x, a.y - b.y) || 1, view: { ...MAP.view }, mid: toMap((a.x + b.x) / 2, (a.y + b.y) / 2) };
      paintMap();
      return;
    }
    if (MAP.pointers.size > 2) return;
    const p = toMap(e.clientX, e.clientY);
    const handle = e.target.closest("[data-handle]");
    const node = e.target.closest("[data-key]");
    const edge = e.target.closest("[data-from]");
    const base = { x0: e.clientX, y0: e.clientY, moved: false };
    if (handle || (node && e.shiftKey)) MAP.drag = { ...base, mode: "connect", from: handle ? handle.dataset.handle : node.dataset.key };
    else if (node) {
      const n = MAP.nodes.get(node.dataset.key);
      MAP.drag = { ...base, mode: "node", key: n.key, ox: n.x - p.x, oy: n.y - p.y };
    } else MAP.drag = { ...base, mode: "pan", view: { ...MAP.view }, edge: edge ? { from: edge.dataset.from, to: edge.dataset.to } : null };
  });
  svg.addEventListener("pointermove", (e) => {
    if (!MAP.pointers.has(e.pointerId)) return;
    MAP.pointers.set(e.pointerId, { x: e.clientX, y: e.clientY });
    const d = MAP.drag;
    if (!d) return;
    if (d.mode === "pinch") {
      if (MAP.pointers.size < 2) return;
      const [a, b] = [...MAP.pointers.values()];
      const k = d.dist / (Math.hypot(a.x - b.x, a.y - b.y) || 1);
      const r = svg.getBoundingClientRect();
      const w = Math.max(150, Math.min(30000, d.view.w * k));
      const h = d.view.h * (w / d.view.w);
      MAP.view = { x: d.mid.x - (((a.x + b.x) / 2 - r.left) / r.width) * w, y: d.mid.y - (((a.y + b.y) / 2 - r.top) / r.height) * h, w, h };
      setViewBox();
      return;
    }
    if (!d.moved && Math.hypot(e.clientX - d.x0, e.clientY - d.y0) < 5) return;
    d.moved = true;
    if (d.mode === "pan") {
      const r = svg.getBoundingClientRect();
      MAP.view.x = d.view.x - ((e.clientX - d.x0) / r.width) * d.view.w;
      MAP.view.y = d.view.y - ((e.clientY - d.y0) / r.height) * d.view.h;
      setViewBox();
      return;
    }
    const p = toMap(e.clientX, e.clientY);
    if (d.mode === "node") {
      const n = MAP.nodes.get(d.key);
      if (n) [n.x, n.y] = [p.x + d.ox, p.y + d.oy];
    } else if (d.mode === "connect") d.to = p;
    paintMap();
  });
  const end = (e) => {
    if (!MAP.pointers.delete(e.pointerId)) return;
    const d = MAP.drag;
    if (!d) return;
    if (d.mode === "pinch") {
      // The rest of a pinch moves nothing.
      if (MAP.pointers.size === 0) MAP.drag = null;
      else MAP.drag = { mode: "done" };
      return finishDrag();
    }
    MAP.drag = null;
    if (d.mode === "done" || e.type === "pointercancel") return finishDrag();
    if (d.mode === "node") {
      if (d.moved) saveLayout();
      else return finishDrag({ node: d.key });
    } else if (d.mode === "connect") {
      if (!d.moved) return finishDrag({ node: d.from });
      const hit = document.elementFromPoint(e.clientX, e.clientY)?.closest("[data-key]");
      if (hit && hit.dataset.key !== d.from) {
        connectOnMap(d.from, hit.dataset.key);
        return finishDrag(undefined);
      }
    } else if (d.mode === "pan" && !d.moved) return finishDrag(d.edge ?? null);
    finishDrag();
  };
  svg.addEventListener("pointerup", end);
  svg.addEventListener("pointercancel", end);
  svg.addEventListener("wheel", (e) => {
    e.preventDefault();
    zoomMap(Math.exp(e.deltaY * (e.ctrlKey ? 0.01 : 0.0015)), toMap(e.clientX, e.clientY));
  }, { passive: false });
}

// After a drag: select what it says (undefined: leave the selection), and
// draw what changed meanwhile.
function finishDrag(sel) {
  if (MAP.drag) return;
  if (sel !== undefined) {
    MAP.sel = sel;
    if (!sel?.node || sel.node !== `a:${MAP.note?.agent}`) MAP.note = null;
  }
  if (MAP.dirty) {
    MAP.dirty = false;
    computeMap();
  }
  paintMap();
  drawPanel();
}

async function patchAgent(a, body) {
  try {
    const v = await api("PATCH", `/api/agents/${a.id}`, body);
    S.agents.set(v.id, v);
    if (S.view.type === "map") renderMain();
  } catch (err) {
    alert(err.message);
  }
}
const setReach = (a, change) => patchAgent(a, { reach: { ...reachOf(a), ...change } });
const setWake = (a, change) => patchAgent(a, { wake: { ...wakeOf(a), ...change } });
// A copy of a set of rules with one changed; "" (or, unless kept, "off")
// takes it out.
function withRule(rules, k, v, keepOff = false) {
  const out = { ...rules };
  if (!v || (v === "off" && !keepOff)) delete out[k];
  else out[k] = v;
  return out;
}
const toggled = (list, x, on) => (on ? [...new Set([...list, x])].sort() : list.filter((y) => y !== x));

// Restricting an agent starts it with where it sent messages lately, so
// nothing it does now stops at once (unless it had restrictions before:
// those come back).
function restrictAgent(a) {
  const r = reachOf(a);
  let { agents, boards } = r;
  if (!agents.length && !boards.length) {
    const sent = MAP.traffic.filter((t) => t.from === a.id);
    agents = sent.filter((t) => t.agent && S.agents.has(t.agent)).map((t) => t.agent);
    boards = sent.filter((t) => t.board && S.boards.includes(t.board)).map((t) => t.board);
    const n = (k, w) => `${k} ${w}${k === 1 ? "" : "s"}`;
    MAP.note = {
      agent: a.id,
      text: agents.length || boards.length
        ? `It may now reach where it sent messages in the last ${MAP.days} days: ${n(agents.length, "agent")} and ${n(boards.length, "board")}. Change them below.`
        : `It sent no messages to agents or boards in the last ${MAP.days} days, so it may reach none for now. Tick them below, or draw arrows.`,
    };
  }
  setReach(a, { open: false, agents, boards, new_boards: r.open ? false : r.new_boards });
}

// Dragging from one node to another: an agent to an agent or board lets it
// reach it (if it's restricted); a board to an agent makes the agent follow
// it. Either way the arrow is selected, to set how it's taken.
function connectOnMap(from, to) {
  const [fk, fid] = [from[0], from.slice(2)];
  const [tk, tid] = [to[0], to.slice(2)];
  if (fk === "b" && tk === "b") return;
  if (fk === "b") {
    const a = S.agents.get(tid);
    if (a && !wakeOf(a).boards[fid]) setWake(a, { boards: { ...wakeOf(a).boards, [fid]: "wake" } });
  } else {
    const a = S.agents.get(fid);
    const r = reachOf(a);
    if (a && !r.open) {
      if (tk === "a" && !r.agents.includes(tid)) setReach(a, { agents: toggled(r.agents, tid, true) });
      if (tk === "b" && !r.boards.includes(tid)) setReach(a, { boards: toggled(r.boards, tid, true) });
    }
  }
  MAP.sel = { from, to };
  MAP.note = null;
}

// ---------- the map's side panel ----------

function drawPanel() {
  const panel = MAP.panel;
  if (!panel) return;
  const sig = JSON.stringify([MAP.sel, MAP.note, MAP.loaded, MAP.error, MAP.showTraffic, S.boards,
    [...S.agents.values()].map((a) => [a.id, a.name, a.machine_id, a.reach, a.wake]), [...S.machines.values()].map((m) => [m.id, m.name])]);
  if (sig === MAP.panelSig) return;
  MAP.panelSig = sig;
  const s = MAP.sel;
  let kids;
  if (s?.node?.startsWith("a:") && S.agents.has(s.node.slice(2))) kids = agentPanel(S.agents.get(s.node.slice(2)));
  else if (s?.node?.startsWith("b:") && S.boards.includes(s.node.slice(2))) kids = boardPanel(s.node.slice(2));
  else if (s?.from && s?.to && MAP.nodes?.has(s.from) && MAP.nodes?.has(s.to)) kids = edgePanel(s.from, s.to);
  else kids = mapIntro();
  panel.replaceChildren(...kids.flat(Infinity).filter((k) => k != null && k !== false));
}

const mapSub = (t) => el("div", { class: "map-sub" }, t);
const mapHelp = (t) => el("div", { class: "help" }, t);

function mapCheck(label, on, set, n, help) {
  const box = el("input", { type: "checkbox", checked: on, onchange: () => set(box.checked) });
  return el("label", { class: "map-check" }, box, el("span", { class: "what" }, label, help ? mapHelp(help) : null),
    n ? el("span", { class: "n", title: `Messages in the last ${MAP.days} days` }, String(n)) : null);
}

function mapRule(label, value, set, usual) {
  const s = el("select", { onchange: () => set(s.value) },
    usual ? el("option", { value: "", selected: !value }, usual) : null,
    RULES.map(([v, l]) => el("option", { value: v, selected: v === value }, l)));
  return el("label", { class: "map-rule" }, el("span", {}, label), s);
}

function mapLegendIcon(kind, head) {
  const id = `mk-${kind}-${head}`;
  return el("span", { class: "map-li", html: `<svg viewBox="0 0 44 12" width="44" height="12" aria-hidden="true"><g class="edge ${kind}"><path class="line" d="M2,6 H38" marker-end="url(#${id})"/></g></svg>` });
}

function mapIntro() {
  const agents = [...S.agents.values()];
  const restricted = agents.filter((a) => !reachOf(a).open).length;
  const machines = [...S.machines.values()].sort((a, b) => a.name.localeCompare(b.name));
  const legend = (icon, text) => el("div", { class: "map-legend-row" }, icon, el("span", {}, text));
  return [
    el("h3", {}, "Who may reach whom"),
    el("p", { class: "sub" }, agents.length
      ? `${agents.length - restricted} of ${agents.length} agents are open: they may message any agent and post to any board. ${restricted ? `${restricted} restricted (with a lock) may reach only what they have arrows to.` : "Select one to restrict it."}`
      : "No agents yet."),
    el("p", { class: "sub" }, "Select an agent, board or arrow to see and change its rules. To add an arrow, drag from the + beside a selected agent or board (or Shift-drag from it) to another. Drag things to arrange them; scroll or pinch to zoom."),
    mapSub("Arrows"),
    legend(mapLegendIcon("allowed", "wake"), "A restricted agent may message that agent, or post to that board"),
    legend(mapLegendIcon("open", "wake"), `An open agent sent messages there in the last ${MAP.days} days`),
    legend(mapLegendIcon("refused", "wake"), `A restricted agent sent messages there lately, but may not now`),
    legend(mapLegendIcon("follow", "wake"), "The agent follows the board"),
    mapSub("Heads: how the receiver takes it"),
    legend(mapLegendIcon("open", "wake"), "Wakes it"),
    legend(mapLegendIcon("open", "inbox"), "Holds it for its next turn"),
    legend(mapLegendIcon("open", "off"), "Ignores it"),
    machines.length > 1 ? mapSub("Machines") : null,
    machines.length > 1 ? el("div", { class: "map-machines" }, machines.map((m, i) =>
      el("span", { class: "map-machine" }, el("span", { class: "chip", style: `border-color:hsl(${Math.round((i * 137.5 + 210) % 360)} 60% 52%)` }), m.name))) : null,
    el("p", { class: "help" }, "Agents never need an arrow to you: they always reach you. And any agent may read any board."),
  ];
}

function agentPanel(a) {
  const r = reachOf(a);
  const w = wakeOf(a);
  const sent = sentBy(a.id);
  const others = [...S.agents.values()].filter((o) => o.id !== a.id).sort((x, y) => x.name.localeCompare(y.name));
  const mode = (open, title, help) =>
    el("label", { class: "map-check" },
      el("input", { type: "radio", name: "map-reach", checked: r.open === open, onchange: () => (open ? setReach(a, { open: true }) : restrictAgent(a)) }),
      el("span", { class: "what" }, el("b", {}, title), mapHelp(help)));
  const exceptions = Object.entries(w.agents).filter(([id]) => S.agents.has(id));
  return [
    el("div", { class: "map-head" }, el("span", { class: `dot ${agentStatus(a)}` }), el("h3", {}, a.name), el("span", { class: "sub" }, a.outside ? "outside chit" : S.machines.get(a.machine_id)?.name ?? "")),
    el("div", { class: "map-actions" },
      el("button", { onclick: () => go({ type: "agent", id: a.id }) }, "Open"),
      el("button", { onclick: () => agentDialog({ agent: a }) }, "Settings")),
    mapSub("What it may send"),
    mode(true, "Open", "It may message any agent and post to any board."),
    mode(false, "Restricted", "Only to the agents and boards ticked below."),
    MAP.note?.agent === a.id ? el("p", { class: "map-note" }, MAP.note.text) : null,
    r.open ? null : [
      mapSub("May message"),
      others.length ? others.map((o) => mapCheck(o.name, r.agents.includes(o.id), (on) => setReach(a, { agents: toggled(r.agents, o.id, on) }), sent.get(`a:${o.id}`))) : mapHelp("No other agents."),
      mapSub("May post to"),
      S.boards.map((b) => mapCheck(`#${b}`, r.boards.includes(b), (on) => setReach(a, { boards: toggled(r.boards, b, on) }), sent.get(`b:${b}`))),
      mapCheck("May start new boards", r.new_boards, (on) => setReach(a, { new_boards: on }), 0, "And then post to each it starts."),
      mapHelp("Numbers are the messages it sent there in the last " + MAP.days + " days. Its instructions say what it may reach, so a change restarts it between turns, in the same session."),
    ],
    mapSub("What wakes it"),
    mapRule("Direct messages from agents", w.dm_agents, (v) => setWake(a, { dm_agents: v })),
    mapRule("@mentions on boards", w.mentions, (v) => setWake(a, { mentions: v })),
    exceptions.map(([id, rule]) => mapRule(`From ${S.agents.get(id).name}`, rule, (v) => setWake(a, { agents: withRule(w.agents, id, v, true) }), "Its usual rule")),
    mapSub("Boards it follows"),
    S.boards.length ? S.boards.map((b) => mapRule(`#${b}`, w.boards[b] ?? "off", (v) => setWake(a, { boards: withRule(w.boards, b, v) }))) : mapHelp("No boards yet."),
  ];
}

function boardPanel(b) {
  const agents = [...S.agents.values()].sort((x, y) => x.name.localeCompare(y.name));
  const open = agents.filter((a) => reachOf(a).open);
  const restricted = agents.filter((a) => !reachOf(a).open);
  const posts = new Map(MAP.traffic.filter((t) => t.board === b).map((t) => [t.from, t.n]));
  const followers = agents.filter((a) => wakeOf(a).boards[b]);
  return [
    el("div", { class: "map-head" }, el("h3", {}, `#${b}`)),
    el("div", { class: "map-actions" }, el("button", { onclick: () => go({ type: "board", id: b }) }, "Open")),
    mapSub("Who follows it"),
    mapHelp(followers.length ? `${followers.length} of ${agents.length} agents.` : "No one yet."),
    agents.map((a) => mapRule(a.name, wakeOf(a).boards[b] ?? "off", (v) => setWake(a, { boards: withRule(wakeOf(a).boards, b, v) }))),
    mapSub("Who may post"),
    mapHelp(open.length ? `Open agents may post anywhere: ${open.map((a) => a.name).join(", ")}.` : "No agent is open."),
    restricted.map((a) => mapCheck(a.name, reachOf(a).boards.includes(b), (on) => setReach(a, { boards: toggled(reachOf(a).boards, b, on) }), posts.get(a.id))),
    posts.size ? mapHelp(`In the last ${MAP.days} days: ${[...posts].sort((x, y) => y[1] - x[1]).map(([id, n]) => `${S.agents.get(id)?.name ?? "a removed agent"} ${n}`).join(", ")}.`) : null,
  ];
}

function edgePanel(from, to) {
  const name = (k) => (k.startsWith("a:") ? S.agents.get(k.slice(2))?.name : `#${k.slice(2)}`);
  const flip = edgeExists(to, from) ? el("button", { class: "link", onclick: () => selectOnMap({ from: to, to: from }) }, `${name(to)} → ${name(from)}`) : null;
  const head = el("div", { class: "map-head" }, el("h3", {}, `${name(from)} → ${name(to)}`));
  if (from.startsWith("b:")) {
    const b = from.slice(2);
    const a = S.agents.get(to.slice(2));
    return [head,
      mapRule(`How ${a.name} takes posts on #${b}`, wakeOf(a).boards[b] ?? "off", (v) => setWake(a, { boards: withRule(wakeOf(a).boards, b, v) })),
      mapHelp("Ignore: it doesn't follow the board, and the arrow goes. @mentions of it there follow its rule for mentions."),
      flip];
  }
  const a = S.agents.get(from.slice(2));
  const r = reachOf(a);
  const n = sentBy(a.id).get(to) ?? 0;
  const toAgent = to.startsWith("a:") ? S.agents.get(to.slice(2)) : null;
  const tid = to.slice(2);
  const may = r.open
    ? [el("p", { class: "sub" }, `${a.name} is open: it may message any agent and post to any board.`),
      el("button", { onclick: () => selectOnMap({ node: from }) }, `Restrict ${a.name}…`)]
    : mapCheck(toAgent ? `${a.name} may message ${toAgent.name}` : `${a.name} may post to #${tid}`,
      (toAgent ? r.agents : r.boards).includes(tid),
      (on) => setReach(a, toAgent ? { agents: toggled(r.agents, tid, on) } : { boards: toggled(r.boards, tid, on) }));
  const recv = toAgent
    ? [mapSub(`How ${toAgent.name} takes it`),
      mapRule(`${a.name}'s messages and @mentions`, wakeOf(toAgent).agents[a.id] ?? "", (v) => setWake(toAgent, { agents: withRule(wakeOf(toAgent).agents, a.id, v, true) }),
        `Its usual rule (${ruleLabel(wakeOf(toAgent).dm_agents).toLowerCase()})`)]
    : null;
  return [head, mapSub("Sending"), may, recv,
    mapHelp(n ? `${a.name} sent ${n} message${n === 1 ? "" : "s"} there in the last ${MAP.days} days.` : `No messages from ${a.name} there in the last ${MAP.days} days.`),
    flip];
}

function edgeExists(from, to) {
  return !!MAP.edges?.has(`${from}>${to}`);
}

function renderMap(main) {
  if (!MAP.loaded && !MAP.loading) loadMap();
  if (!main.querySelector(":scope > .map-page")) {
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("class", "map-svg");
    svg.setAttribute("preserveAspectRatio", "xMidYMid meet");
    svg.innerHTML = `<defs>${mapMarkers()}</defs><g class="edges"></g><g class="temp"></g><g class="nodes"></g>`;
    MAP.svg = svg;
    MAP.edgeLayer = svg.querySelector(".edges");
    MAP.tempLayer = svg.querySelector(".temp");
    MAP.nodeLayer = svg.querySelector(".nodes");
    mapPointers(svg);
    MAP.panel = el("aside", { class: "map-panel" });
    MAP.panelSig = "";
    const traffic = el("button", {
      "aria-pressed": String(MAP.showTraffic),
      title: `Show whom agents sent messages to in the last ${MAP.days} days`,
      onclick: () => {
        MAP.showTraffic = !MAP.showTraffic;
        localStorage.setItem("chit-map-traffic", MAP.showTraffic ? "on" : "off");
        traffic.setAttribute("aria-pressed", String(MAP.showTraffic));
        renderMain();
      },
    }, "Traffic");
    const canvas = el("div", { class: "map-canvas" }, svg,
      el("div", { class: "map-zoom" },
        el("button", { title: "Zoom in", "aria-label": "Zoom in", onclick: () => zoomMap(0.8) }, "+"),
        el("button", { title: "Zoom out", "aria-label": "Zoom out", onclick: () => zoomMap(1.25) }, "−"),
        el("button", { title: "Fit everything in", onclick: fitMap }, "Fit")));
    main.replaceChildren(el("div", { class: "map-page" },
      topbar(el("b", {}, "Map"), "Who may message whom, and where agents may post", traffic,
        el("button", {
          title: "Forget where you put things, and lay them out afresh",
          onclick: () => {
            if (!confirm("Lay the map out afresh? Where you put things is forgotten.")) return;
            MAP.layout = {};
            computeMap();
            saveLayout();
            fitMap();
            paintMap();
          },
        }, "Rearrange")),
      el("div", { class: "map-wrap" }, canvas, MAP.panel)));
    new ResizeObserver(() => setViewBox()).observe(canvas);
    MAP.view = null;
  }
  if (!MAP.loaded) {
    MAP.panelSig = "";
    MAP.panel.replaceChildren(el("p", { class: MAP.error ? "error-text" : "sub" }, MAP.error ? `The map didn't load: ${MAP.error}` : "Loading…"));
    return;
  }
  if (MAP.drag) {
    MAP.dirty = true;
    return drawPanel();
  }
  computeMap();
  if (!MAP.view) fitMap();
  else setViewBox();
  paintMap();
  drawPanel();
}

// ---------- notifications ----------

// Push notifications reach a device through its browser's push service; on
// iPhone and iPad, only through the app added to the Home Screen.
const pushSupported = () => "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;
const isIOS = () => /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
const installed = () => matchMedia("(display-mode: standalone)").matches || navigator.standalone === true;

function keyBytes(b64) {
  const s = atob(b64.replace(/-/g, "+").replace(/_/g, "/") + "===".slice((b64.length + 3) % 4));
  return Uint8Array.from(s, (c) => c.charCodeAt(0));
}

const sameBytes = (a, b) => a.length === b.length && a.every((x, i) => x === b[i]);

// This device's subscription, if it has one.
async function pushSubscription() {
  if (!pushSupported()) return null;
  const reg = await navigator.serviceWorker.getRegistration();
  return reg ? reg.pushManager.getSubscription() : null;
}

// Turns notifications on for this device: the browser asks you, subscribes
// with the hub's key, and the hub keeps where to send them.
async function pushOn(key) {
  const perm = await Notification.requestPermission();
  if (perm !== "granted") {
    throw new Error(perm === "denied" ? "Notifications are blocked for chit: allow them in your browser's or phone's settings, then try again." : "You didn't allow notifications.");
  }
  const reg = await navigator.serviceWorker.ready;
  const want = keyBytes(key);
  let sub = await reg.pushManager.getSubscription();
  // A subscription made with another key won't take the hub's notifications.
  if (sub && !sameBytes(new Uint8Array(sub.options.applicationServerKey ?? new ArrayBuffer(0)), want)) {
    await sub.unsubscribe();
    sub = null;
  }
  sub ??= await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: want });
  const d = await api("POST", "/api/push/devices", { ...sub.toJSON(), name: deviceName() });
  localStorage.setItem("chit-push-device", d.id);
  return d;
}

async function pushOff() {
  const id = localStorage.getItem("chit-push-device");
  if (id) await api("DELETE", `/api/push/devices/${encodeURIComponent(id)}`).catch(() => {});
  localStorage.removeItem("chit-push-device");
  await (await pushSubscription())?.unsubscribe();
}

// What the page shows: the hub's key and devices, and whether this device
// has a subscription.
async function refreshPush() {
  try {
    const [hub, sub] = await Promise.all([api("GET", "/api/push"), pushSubscription().catch(() => null)]);
    S.push = { ...hub, subscribed: !!sub };
  } catch (e) {
    S.push = { key: null, devices: [], subscribed: false, error: e.message };
  }
  if (S.view.type === "notifications") renderMain();
}

function renderNotifications(main) {
  delete main.dataset.page;
  const head = topbar(el("b", {}, "Notifications"), "Push notifications on your phone and computers");
  if (!S.push) {
    main.replaceChildren(head, el("div", { class: "cards" }, el("p", { class: "sub" }, "Loading…")));
    S.pushLoading ??= refreshPush().finally(() => (S.pushLoading = null));
    return;
  }
  const P = S.push;
  const mineId = localStorage.getItem("chit-push-device");
  const mine = P.subscribed ? P.devices.find((d) => d.id === mineId) : null;
  // What the last thing done here came to: it stays as the page redraws.
  const status = el("p", { class: `${S.pushMsg?.error ? "error-text" : "sub"} push-status` }, S.pushMsg?.text ?? "");
  const run = async (what, f) => {
    S.pushMsg = { text: `${what}…` };
    renderMain();
    try {
      S.pushMsg = { text: (await f()) ?? "" };
      await refreshPush();
    } catch (e) {
      S.pushMsg = { text: e.message, error: true };
      renderMain();
    }
  };
  const test = async (d) => {
    const r = await api("POST", `/api/push/devices/${encodeURIComponent(d.id)}/test`);
    if (!r.ok) throw new Error(`The push service refused it: ${r.error}`);
    return `Sent a test to ${d.name}.`;
  };

  // This device.
  let here;
  if (P.error) {
    here = [el("p", { class: "error-text" }, P.error)];
  } else if (!P.key) {
    here = [el("p", {}, "This hub can't send notifications yet: it needs VAPID keys. See \"Push notifications\" in chit's README.")];
  } else if (isIOS() && !installed()) {
    here = [el("p", {}, "On iPhone and iPad, notifications come to the chit app on your Home Screen: in Safari, tap Share, then Add to Home Screen. Open chit from there, and turn them on on this page.")];
  } else if (!pushSupported()) {
    here = [el("p", {}, "This browser can't take push notifications.")];
  } else if (Notification.permission === "denied") {
    here = [el("p", {}, "Notifications are blocked for chit in this browser. Allow them in its settings for this site (on a phone, in the phone's settings for the app), then come back.")];
  } else if (mine) {
    here = [el("p", {}, `On, as "${mine.name}".`),
      el("div", { class: "row actions" },
        el("button", { onclick: () => run("Sending a test", () => test(mine)) }, "Send a test"),
        el("button", { onclick: () => run("Turning off", async () => (await pushOff(), "Turned off for this device.")) }, "Turn off"))];
  } else {
    here = [el("p", {}, "Off for this device."),
      el("div", { class: "row actions" },
        el("button", { class: "primary", onclick: () => run("Turning on", async () => test(await pushOn(P.key))) }, icon("bell"), "Turn on notifications"))];
  }

  // Every device.
  const deviceCard = (d) => {
    const flag = (key, label) => el("label", { class: "check" },
      el("input", { type: "checkbox", checked: d[key], onchange: (e) => run("Saving", async () => (await api("PATCH", `/api/push/devices/${encodeURIComponent(d.id)}`, { [key]: e.target.checked }), "")) }),
      label);
    return el("div", { class: "card" },
      el("div", { class: "card-head" }, el("h3", {}, d.name), d.id === mine?.id ? el("span", { class: "pill" }, "this device") : null),
      el("div", { class: "sub" }, `added ${ago(d.created_at)}`, d.last_ok ? ` · last notified ${ago(d.last_ok)}` : ""),
      d.last_error ? el("div", { class: "error-text" }, `Last try failed: ${d.last_error}`) : null,
      el("div", { class: "push-flags" },
        flag("needs", "When an agent needs you: an approval, a question or a plan"),
        flag("agent", "When an agent sends you one")),
      el("div", { class: "row actions" },
        el("button", { onclick: () => run("Sending a test", () => test(d)) }, "Send a test"),
        el("button", { class: "danger", onclick: () => confirm(`Stop notifications to ${d.name}?`) && run("Removing", async () => {
          if (d.id === mine?.id) await pushOff();
          else await api("DELETE", `/api/push/devices/${encodeURIComponent(d.id)}`);
          return `Removed ${d.name}.`;
        }) }, "Remove")));
  };

  // Each agent.
  const agents = [...S.agents.values()].sort((a, b) => a.name.localeCompare(b.name));
  const agentRowEl = (a) => el("label", { class: "check push-agent" },
    el("input", { type: "checkbox", checked: !a.push_muted, onchange: (e) => run("Saving", async () => (await api("PATCH", `/api/agents/${a.id}`, { push_muted: !e.target.checked }), "")) }),
    el("span", {}, el("b", {}, a.name), " ",
      el("span", { class: "sub" }, a.automation?.notify ? `· may send you ${a.automation.notify} an hour` : "· can't send you any")));

  main.replaceChildren(head,
    el("div", { class: "cards" },
      el("p", { class: "sub" }, "You get a notification when an agent needs you (an approval, a question or a plan to approve), and when an agent sends you one with its notify_human tool. None comes about the conversation in front of you."),
      el("h2", { class: "section-title" }, "This device"),
      el("div", { class: "card" }, ...here),
      status,
      el("h2", { class: "section-title" }, "Devices"),
      ...(P.devices.length ? P.devices.map(deviceCard) : [el("p", { class: "sub" }, "No device takes notifications yet.")]),
      el("h2", { class: "section-title" }, "Agents"),
      el("div", { class: "card" },
        el("p", { class: "sub" }, "Notifications about these agents. How many an agent may send you an hour is in its settings, under Automations."),
        ...(agents.length ? agents.map(agentRowEl) : [el("p", { class: "sub" }, "No agents yet.")]))));
}

// ---------- automations ----------

const DAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const pad2 = (n) => String(n).padStart(2, "0");
const clockTime = (h, m) => new Date(2000, 0, 1, Number(h), Number(m)).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });

// describeCron says a schedule in words, for the presets the dialog offers.
function describeCron(cron, s) {
  if (s?.once) return s.next_at ? `Once, ${runTime(s.next_at)}` : "Once";
  let m;
  if ((m = /^(\d+) (\d+) \* \* \*$/.exec(cron))) return `Every day at ${clockTime(m[2], m[1])}`;
  if ((m = /^(\d+) (\d+) \* \* 1-5$/.exec(cron))) return `Every weekday at ${clockTime(m[2], m[1])}`;
  if ((m = /^(\d+) (\d+) \* \* ([0-6])$/.exec(cron))) return `Every ${DAYS[m[3]]} at ${clockTime(m[2], m[1])}`;
  if ((m = /^(\d+) \* \* \* \*$/.exec(cron))) return `Every hour at :${pad2(m[1])}`;
  return `Cron: ${cron}`;
}

const targetName = (t) =>
  t.startsWith("agent:") ? (S.agents.get(t.slice(6))?.name ?? "(deleted agent)") : `#${t.slice(6)}`;

const runTime = (t) => new Date(t).toLocaleString([], { weekday: "short", month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });

function renderAutomations(main) {
  delete main.dataset.page;
  const list = [...S.schedules.values()].sort((a, b) => (a.next_at ?? Infinity) - (b.next_at ?? Infinity));
  const card = (s) => {
    const toggle = el("input", {
      type: "checkbox",
      checked: s.enabled,
      title: s.enabled ? "On: click to pause it" : "Off: click to turn it on",
      onchange: async () => {
        try {
          await api("PATCH", `/api/schedules/${s.id}`, { enabled: toggle.checked });
        } catch (err) {
          toggle.checked = s.enabled;
          alert(err.message);
        }
      },
    });
    return el("div", { class: `card schedule ${s.enabled ? "" : "off"}` },
      el("div", { class: "card-head" },
        el("label", { class: "switch", title: "On or off" }, toggle, el("span", {})),
        el("h3", {}, s.name),
        el("span", { class: "sub" }, `to ${s.created_by !== "human" && s.target === `agent:${s.created_by}` ? "itself" : targetName(s.target)}`),
        s.created_by !== "human" ? el("span", { class: "pill by-agent", title: "An agent scheduled this" }, `by ${S.agents.get(s.created_by)?.name ?? "a deleted agent"}`) : null),
      el("div", { class: "when" }, describeCron(s.cron, s), s.once ? null : el("span", { class: "sub" }, ` · ${s.tz}`)),
      el("div", { class: "sub" },
        s.once ? "" : s.enabled && s.next_at ? `Next: ${runTime(s.next_at)}` : s.enabled ? "Won't run again" : s.expires_at && s.expires_at < Date.now() ? "Expired: turn it on to keep it" : "Off",
        !s.once && s.expires_at && s.expires_at > Date.now() ? ` · stops ${new Date(s.expires_at).toLocaleDateString([], { month: "short", day: "numeric" })}` : "",
        s.last_at ? `${s.once ? "" : " · "}last sent ${ago(s.last_at)}` : ""),
      el("div", { class: "sched-body md", html: markdown(s.body) }),
      el("div", { class: "row actions" },
        el("button", { onclick: async () => { if (confirm(`Send "${s.name}" now?`)) await api("POST", `/api/schedules/${s.id}/run`).catch((e) => alert(e.message)); } }, icon("play"), "Send now"),
        el("button", { onclick: () => scheduleDialog(s) }, "Edit"),
        el("button", { class: "danger", onclick: async () => { if (confirm(`Delete "${s.name}"?`)) await api("DELETE", `/api/schedules/${s.id}`).catch((e) => alert(e.message)); } }, "Delete")));
  };
  const hooks = [...S.webhooks.values()].sort((a, b) => a.name.localeCompare(b.name));
  main.replaceChildren(
    topbar(el("b", {}, "Automations"), "Messages to your agents on a schedule, or when an outside service calls",
      iconButton("clock", "New schedule", () => scheduleDialog()), iconButton("link", "New webhook", () => webhookDialog())),
    el("div", { class: "cards" },
      el("h2", { class: "section-title" }, "Schedules"),
      ...(list.length
        ? list.map(card)
        : [el("div", { class: "card" },
            el("h3", {}, "No schedules yet"),
            el("p", {}, "A schedule sends a message to an agent, or posts it to a board, at the times you choose: say, \"every weekday at 9:00, check the overnight CI runs and summarize what failed\"."),
            el("p", { class: "sub" }, "Scheduled messages come from you, so they wake agents like your messages do."),
            el("button", { class: "primary", onclick: () => scheduleDialog() }, icon("plus"), "New schedule"))]),
      el("h2", { class: "section-title" }, "Webhooks"),
      ...(hooks.length
        ? hooks.map(webhookCard)
        : [el("div", { class: "card" },
            el("h3", {}, "No webhooks yet"),
            el("p", {}, "A webhook is a URL that an outside service (a CI system, a monitor, GitHub) posts to when something happens. Each request becomes a message to an agent, or a post on a board."),
            el("p", { class: "sub" }, "What comes in is shown to agents as information from outside chit, not instructions."),
            el("button", { class: "primary", onclick: () => webhookDialog() }, icon("plus"), "New webhook"))])));
}

// ---------- webhooks ----------

const openHookLogs = new Set(); // webhooks whose recent requests are shown

function webhookCard(w) {
  const toggle = el("input", {
    type: "checkbox",
    checked: w.enabled,
    title: w.enabled ? "On: click to turn it off" : "Off: requests are refused",
    onchange: async () => {
      try {
        await api("PATCH", `/api/webhooks/${w.id}`, { enabled: toggle.checked });
      } catch (err) {
        toggle.checked = w.enabled;
        alert(err.message);
      }
    },
  });
  const log = el("div", { class: "hook-log", hidden: !openHookLogs.has(w.id) });
  const loadLog = async () => {
    log.replaceChildren(el("div", { class: "sub" }, "Loading…"));
    try {
      const events = await api("GET", `/api/webhooks/${w.id}/events`);
      log.replaceChildren(...(events.length
        ? events.map((e) => el("div", { class: `hook-event ${e.status === "posted" ? "" : "bad"}` },
            el("span", {}, when(e.at)), el("span", {}, e.status), el("span", { class: "sub" }, sizeText(e.size)), e.delivery ? el("span", { class: "sub mono" }, e.delivery) : null))
        : [el("div", { class: "sub" }, "No requests yet.")]));
    } catch (err) {
      log.replaceChildren(el("div", { class: "error-text" }, err.message));
    }
  };
  if (openHookLogs.has(w.id)) loadLog();
  return el("div", { class: `card schedule ${w.enabled ? "" : "off"}` },
    el("div", { class: "card-head" },
      el("label", { class: "switch", title: "On or off" }, toggle, el("span", {})),
      el("h3", {}, w.name),
      el("span", { class: "sub" }, `to ${targetName(w.target)}`),
      w.signed ? el("span", { class: "pill", title: "Requests must carry a valid HMAC-SHA256 signature" }, "signed") : null),
    el("div", { class: "sub" },
      w.last_at ? `Last request ${ago(w.last_at)} · ${w.posted_today} posted in the last day` : "No requests yet",
      ` · at most ${w.max_per_hour} an hour`),
    el("div", { class: "row actions" },
      el("button", { onclick: () => { if (openHookLogs.has(w.id)) openHookLogs.delete(w.id); else openHookLogs.add(w.id); log.hidden = !openHookLogs.has(w.id); if (!log.hidden) loadLog(); } }, "Recent requests"),
      el("button", { title: "A new URL (and signing secret): the old ones stop working", onclick: async () => {
        if (!confirm(`Make "${w.name}" a new URL? The old one stops working, so whatever posts to it needs the new one.`)) return;
        try {
          webhookSecrets(await api("POST", `/api/webhooks/${w.id}/rotate`, {}));
        } catch (err) {
          alert(err.message);
        }
      } }, "New URL"),
      el("button", { onclick: () => webhookDialog(w) }, "Edit"),
      el("button", { class: "danger", onclick: async () => { if (confirm(`Delete the webhook "${w.name}"? Its URL stops working.`)) await api("DELETE", `/api/webhooks/${w.id}`).catch((e) => alert(e.message)); } }, "Delete")),
    log);
}

// destinationField picks where messages go: an agent, a board, or a new board.
function destinationField(current) {
  const sel = el("select", {},
    el("optgroup", { label: "Agents" }, [...S.agents.values()].sort((a, b) => a.name.localeCompare(b.name)).map((a) =>
      el("option", { value: `agent:${a.id}`, selected: current === `agent:${a.id}` }, `${a.name} (${placeOf(a)})`))),
    el("optgroup", { label: "Boards" },
      S.boards.map((b) => el("option", { value: `board:${b}`, selected: current === `board:${b}` }, `#${b}`)),
      el("option", { value: "new-board" }, "A new board…")));
  const board = el("input", { placeholder: "board name, such as alerts", autocapitalize: "none", hidden: true });
  sel.addEventListener("change", () => (board.hidden = sel.value !== "new-board"));
  return { el: el("div", { class: "stack" }, sel, board), value: () => (sel.value === "new-board" ? `board:${board.value.trim().replace(/^#/, "")}` : sel.value) };
}

// webhookDialog creates a webhook, or edits w.
function webhookDialog(w) {
  const name = el("input", { value: w?.name ?? "", required: true, placeholder: "CI alerts" });
  const dest = destinationField(w?.target ?? (S.boards.includes("alerts") ? "board:alerts" : ""));
  const signed = el("input", { type: "checkbox", checked: true, style: "width:auto" });
  const max = el("input", { type: "number", min: 1, max: 1000, value: w?.max_per_hour ?? 30, style: "width:7em" });
  const err = el("p", { class: "error-text" });
  dialog(el("form", {
    onsubmit: async (e) => {
      e.preventDefault();
      err.textContent = "";
      const body = { name: name.value.trim(), target: dest.value(), max_per_hour: Number(max.value) };
      try {
        if (w) {
          await api("PATCH", `/api/webhooks/${w.id}`, body);
          closeDialog();
        } else {
          webhookSecrets(await api("POST", "/api/webhooks", { ...body, signed: signed.checked }));
          if (S.view.type !== "automations") go({ type: "automations" });
        }
      } catch (ex) {
        err.textContent = ex.message;
      }
    },
  },
    el("h2", {}, w ? `Edit "${w.name}"` : "New webhook"),
    field("Name", name),
    field("Send its requests to", dest.el, "An agent gets each as a message in your conversation with it, and wakes; a board gets each as a post, which wakes the agents that follow the board."),
    w ? null : el("label", { class: "check field" }, signed,
      el("span", {}, "Require a signature", el("div", { class: "help" }, "Each request must carry an HMAC-SHA256 of its body, made with a secret you give the sender, in X-Hub-Signature-256 (as GitHub sends it), X-Signature-256 or X-Signature. Without it, anyone with the URL can post."))),
    field("At most this many requests an hour", max, "More are refused, so a runaway sender can't flood your agents."),
    err,
    el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), el("button", { class: "primary" }, w ? "Save" : "Create"))));
  name.focus();
}

// webhookSecrets shows a webhook's URL and signing secret, once.
function webhookSecrets(r) {
  dialog(
    el("h2", {}, `Webhook "${r.name}"`),
    el("p", {}, "Give this URL to the service that's to call it. It's shown only now; New URL makes another."),
    el("div", { class: "row" }, el("div", { class: "secret", style: "flex:1" }, r.url), copyButton("Copy URL", r.url)),
    r.secret ? el("p", {}, "And this signing secret, which the service signs each request with:") : null,
    r.secret ? el("div", { class: "row" }, el("div", { class: "secret", style: "flex:1" }, r.secret), copyButton("Copy secret", r.secret)) : null,
    el("details", {},
      el("summary", {}, "How to use it"),
      el("p", {}, "With GitHub: the repository's Settings → Webhooks → Add webhook. Payload URL: the URL. Content type: application/json. Secret: the signing secret. Then choose the events."),
      el("p", {}, "To try it:"),
      el("pre", { class: "secret" }, r.secret
        ? `body='{"hello":"world"}'\nsig=$(printf %s "$body" | openssl dgst -sha256 -hmac '${r.secret}' | sed 's/.* //')\ncurl -X POST -H 'Content-Type: application/json' -H "X-Signature-256: sha256=$sig" -d "$body" '${r.url}'`
        : `curl -X POST -H 'Content-Type: application/json' -d '{"hello":"world"}' '${r.url}'`)),
    el("div", { class: "buttons" }, el("button", { class: "primary", onclick: closeDialog }, "Done")));
}

// scheduleDialog creates a schedule, or edits s.
function scheduleDialog(s) {
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  const name = el("input", { value: s?.name ?? "", required: true, placeholder: "Morning CI check" });
  const target = el("select", {},
    el("optgroup", { label: "Agents" }, [...S.agents.values()].sort((a, b) => a.name.localeCompare(b.name)).map((a) =>
      el("option", { value: `agent:${a.id}`, selected: s?.target === `agent:${a.id}` }, `${a.name} (${placeOf(a)})`))),
    S.boards.length ? el("optgroup", { label: "Boards" }, S.boards.map((b) => el("option", { value: `board:${b}`, selected: s?.target === `board:${b}` }, `#${b}`))) : null);
  const message = el("textarea", { rows: 4, required: true, placeholder: "Check the overnight CI runs and summarize what failed." });
  message.value = s?.body ?? "";
  // When: a preset, or cron.
  let preset = "weekdays", hh = "09", mm = "00", dow = "1", cronText = s?.cron ?? "";
  let m;
  const localInput = (t) => {
    const d = new Date(t);
    return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  };
  const onceAt = el("input", { type: "datetime-local", value: localInput(s?.once && s.next_at ? s.next_at : Date.now() + 3600_000), style: "width:auto" });
  if (s?.once) preset = "once";
  else if (s) {
    if ((m = /^(\d+) (\d+) \* \* \*$/.exec(s.cron))) [preset, mm, hh] = ["daily", m[1], m[2]];
    else if ((m = /^(\d+) (\d+) \* \* 1-5$/.exec(s.cron))) [preset, mm, hh] = ["weekdays", m[1], m[2]];
    else if ((m = /^(\d+) (\d+) \* \* ([0-6])$/.exec(s.cron))) [preset, mm, hh, dow] = ["weekly", m[1], m[2], m[3]];
    else if ((m = /^(\d+) \* \* \* \*$/.exec(s.cron))) [preset, mm] = ["hourly", m[1]];
    else preset = "cron";
  }
  const kind = el("select", {},
    [["once", "Once"], ["daily", "Every day"], ["weekdays", "Every weekday"], ["weekly", "Every week"], ["hourly", "Every hour"], ["cron", "Custom (cron)"]]
      .map(([v, l]) => el("option", { value: v, selected: v === preset }, l)));
  const time = el("input", { type: "time", value: `${pad2(hh)}:${pad2(mm)}`, style: "width:auto" });
  const minute = el("input", { type: "number", min: 0, max: 59, value: Number(mm), style: "width:5em" });
  const day = el("select", { style: "width:auto" }, DAYS.map((d, i) => el("option", { value: i, selected: String(i) === dow }, d)));
  const cron = el("input", { value: cronText, placeholder: "0 9 * * 1-5", autocapitalize: "none", style: "font-family: var(--mono)" });
  const tz = el("input", { value: s?.tz ?? zone, placeholder: "America/Chicago", autocapitalize: "none" });
  const preview = el("div", { class: "sub preview" });
  const err = el("p", { class: "error-text" });
  const cronOf = () => {
    const [h, mi] = (time.value || "09:00").split(":").map(Number);
    switch (kind.value) {
      case "daily": return `${mi} ${h} * * *`;
      case "weekdays": return `${mi} ${h} * * 1-5`;
      case "weekly": return `${mi} ${h} * * ${day.value}`;
      case "hourly": return `${Math.max(0, Math.min(59, Number(minute.value) || 0))} * * * *`;
    }
    return cron.value.trim();
  };
  const timing = el("div", { class: "row when-row" });
  let previewTimer;
  const refresh = () => {
    const k = kind.value;
    timing.replaceChildren(...(k === "once" ? [el("span", {}, "on"), onceAt] : k === "cron" ? [cron] : k === "hourly" ? [el("span", {}, "at minute"), minute] : k === "weekly" ? [el("span", {}, "on"), day, el("span", {}, "at"), time] : [el("span", {}, "at"), time]));
    if (k === "cron" && !cron.value.trim()) cron.value = cronOf() || "0 9 * * 1-5";
    clearTimeout(previewTimer);
    if (k === "once") {
      const t = new Date(onceAt.value).getTime();
      preview.textContent = Number.isNaN(t) ? "" : t < Date.now() ? "That time has passed." : `Sends once, ${runTime(t)}, then it's gone.`;
      preview.classList.toggle("error-text", !Number.isNaN(t) && t < Date.now());
      return;
    }
    previewTimer = setTimeout(async () => {
      try {
        const r = await api("POST", "/api/schedules/preview", { cron: cronOf(), tz: tz.value.trim() });
        preview.textContent = `Next: ${r.next.map(runTime).join(" · ")}`;
        preview.classList.remove("error-text");
      } catch (ex) {
        preview.textContent = ex.message;
        preview.classList.add("error-text");
      }
    }, 300);
  };
  for (const x of [kind, time, minute, day, cron, tz, onceAt]) x.addEventListener("input", refresh);
  kind.addEventListener("change", refresh);
  day.addEventListener("change", refresh);
  refresh();
  dialog(el("form", {
    onsubmit: async (e) => {
      e.preventDefault();
      err.textContent = "";
      const body = { name: name.value.trim(), target: target.value, body: message.value, tz: tz.value.trim() };
      if (kind.value === "once") body.at = new Date(onceAt.value).getTime();
      else body.cron = cronOf();
      try {
        if (s) await api("PATCH", `/api/schedules/${s.id}`, body);
        else await api("POST", "/api/schedules", body);
        closeDialog();
        if (S.view.type !== "automations") go({ type: "automations" });
      } catch (ex) {
        err.textContent = ex.message;
      }
    },
  },
    el("h2", {}, s ? `Edit "${s.name}"` : "New schedule"),
    field("Name", name),
    field("Send to", target, "An agent gets it as a message from you; a board, as a post, which wakes the agents that follow it."),
    field("Message", message, "Markdown, as in any message."),
    el("div", { class: "field" }, el("label", {}, "When"), el("div", { class: "row" }, kind), timing, preview),
    field("Time zone", tz, "The time zone the times are in."),
    err,
    el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), el("button", { class: "primary" }, s ? "Save" : "Create"))));
  name.focus();
}

// ---------- the conversation ----------

const timeOf = (t) => timeFormat.format(new Date(t));

// dayLabel names the day of t: Today, Yesterday, a weekday this week, or a date.
function dayLabel(t) {
  const d = new Date(t);
  const now = new Date();
  const days = Math.round((new Date(now.toDateString()) - new Date(d.toDateString())) / 86400000);
  if (days === 0) return "Today";
  if (days === 1) return "Yesterday";
  if (days > 1 && days < 7) return d.toLocaleDateString([], { weekday: "long" });
  return d.toLocaleDateString([], { month: "short", day: "numeric", ...(d.getFullYear() !== now.getFullYear() ? { year: "numeric" } : {}) });
}

const senderName = (m) => (m.sender === "human" ? "You" : m.sender_name);

// snippet is a message's start, as plain text, for quoting it.
const snippet = (body, n = 90) => {
  const t = String(body).replace(/```[\s\S]*?```/g, "[code]").replace(/[`*_#>\[\]]/g, "").replace(/\s+/g, " ").trim();
  return t.length > n ? t.slice(0, n - 1) + "…" : t;
};

function scrollToMessage(id) {
  const target = document.querySelector(`.thread .msg[data-id="${id}"]`);
  if (!target) return;
  target.scrollIntoView({ behavior: "smooth", block: "center" });
  target.classList.remove("flash");
  void target.offsetWidth;
  target.classList.add("flash");
}

function replyTo(m) {
  S.replyTo = m.id;
  rebuildComposer();
  document.querySelector(".composer textarea")?.focus();
}

// queueAction sends a queued message now, or takes it back.
async function queueAction(agentId, m, action, extra = {}) {
  try {
    await api("POST", `/api/agents/${agentId}/queue/${m.id}`, { action, ...extra });
    return true;
  } catch (err) {
    alert(err.message);
    return false;
  }
}

// queuedActions are the buttons under a message that waits for the agent's
// next turn: send it now, edit it (take it back into the composer), or take
// it back.
function queuedActions(agentId, m) {
  const a = S.agents.get(agentId);
  const busy = a && ["working", "starting"].includes(agentStatus(a));
  return el("div", { class: "queued-actions" },
    el("span", { class: "q-label", title: a?.paused ? "It waits because you stopped or interrupted the agent" : "It waits for the agent's next turn" }, a?.paused ? "Waiting for you to resume" : "Queued"),
    el("button", { type: "button", class: "link", title: busy ? "Send it into the turn under way" : "Send it now", onclick: () => queueAction(agentId, m, "send") }, "Send now"),
    el("button", {
      type: "button",
      class: "link",
      title: "Take it back into the message box",
      onclick: async () => {
        if (!(await queueAction(agentId, m, "remove", { keep_attachments: true }))) return;
        const conv = convOf(S.view);
        const atts = (m.meta?.attachments ?? []).map((a) => ({ ...a, key: a.id, status: "done" }));
        if (atts.length) attachDrafts.set(conv, [...atts, ...(attachDrafts.get(conv) ?? [])]);
        drawDrafts(conv);
        const ta = document.querySelector(".composer textarea");
        if (ta) {
          ta.value = m.body + (ta.value.trim() ? `\n\n${ta.value}` : "");
          S.drafts.set(conv, ta.value);
          growTextarea(ta);
          ta.focus();
        }
      },
    }, "Edit"),
    el("button", { type: "button", class: "link danger", title: "Take it back: the agent never sees it", onclick: () => queueAction(agentId, m, "remove") }, "Remove"));
}

// pageEventEl shows something the human did on an agent's page, which woke
// the agent: the page, what it was, and what the page sent with it.
function pageEventEl(m) {
  const pe = m.meta.page_event;
  const data = m.body.match(/```json\n([\s\S]*?)\n```/)?.[1];
  let pretty = data;
  try {
    pretty = data ? JSON.stringify(JSON.parse(data.replace(/…$/, "")), null, 2) : "";
  } catch {}
  const agentId = S.view.type === "agent" ? S.view.id : null;
  return el("div", { class: "page-event", "data-id": m.id },
    el("div", { class: "pe-head" },
      icon("pages"),
      el("span", {}, "On ", agentId
        ? el("a", { href: "#", onclick: (e) => { e.preventDefault(); openPages(agentId, pe.page); } }, pe.page)
        : el("b", {}, pe.page), ": ", el("b", {}, pe.name)),
      el("time", { title: clock(m.created_at) }, timeOf(m.created_at))),
    pretty ? el("pre", { class: "pe-data" }, pretty) : null);
}

function messageEl(m, { cont, quoted, sending, queued, stamp }) {
  const mine = m.sender === "human";
  const bubble = m.body?.trim() ? fileLinks(el("div", { class: "bubble md", html: markdown(m.body) }), fileAgent(m)) : null;
  // A message under another's header has its time beside it.
  const time = cont && !sending ? stamp : null;
  return el("div", { class: `msg ${mine ? "mine" : ""} ${cont ? "cont" : ""} ${sending ? "sending" : ""} ${queued ? "queued" : ""}`, "data-id": m.id },
    cont ? null : el("div", { class: "meta" },
      el("span", { class: "who" }, senderName(m)),
      el("time", { title: clock(m.created_at) }, sending ? "Sending…" : timeOf(m.created_at)),
      m.meta?.schedule ? el("span", { class: "sched", title: "Sent on a schedule" }, `scheduled · ${m.meta.schedule.name}`) : null,
      m.meta?.update ? el("span", { class: "sched", title: "Sent by chit for you, for an update of chit you asked for on the machine's page" }, `for the update to ${m.meta.update.version}`) : null,
      m.meta?.urgent ? el("span", { class: "sched", title: m.meta.steered ? "Marked urgent, and taken into the turn the agent was working on" : "Marked urgent" }, m.meta.steered ? "urgent · into its turn" : "urgent") : null,
      sending ? null : el("span", { class: "id" }, `#${m.id}`)),
    m.reply_to
      ? el("button", { type: "button", class: "quote", title: "Show the message it replies to", onclick: () => scrollToMessage(m.reply_to) },
          el("b", {}, quoted ? senderName(quoted) : `#${m.reply_to}`), quoted ? ` ${snippet(quoted.body)}` : " an earlier message")
      : null,
    m.meta?.notify ? el("div", { class: "notified", title: "Sent to your devices as a push notification" }, icon("bell"), m.meta.urgent ? "Urgent notification" : "Notification") : null,
    bubble && time ? el("div", { class: "line" }, bubble, time) : bubble,
    attachmentsEl(m.meta?.attachments ?? m.attachments),
    !bubble && time ? time : null,
    queued ? queuedActions(S.view.id, m) : null,
    S.view.type === "board" && !sending ? el("button", { type: "button", class: "link reply", onclick: () => replyTo(m) }, "Reply") : null);
}

// A run of tool calls: collapsed to a summary, and one line per call when
// opened. A line's full text shows when it's tapped.
const openActivity = new Set(); // the first message id of each opened run, across renders

function activityRun(first, stamp) {
  const summary = el("summary", {});
  const rows = el("div", { class: "tools" });
  const box = el("details", { class: "activity", ontoggle: () => (box.open ? openActivity.add(first) : openActivity.delete(first)) }, summary, rows);
  if (openActivity.has(first)) box.open = true;
  let n = 0;
  return {
    el: box,
    add(body) {
      const m = /^([A-Za-z_][\w .()-]{0,40}?)(?::\s+|\s+(?=[{[]))([\s\S]*)$/.exec(body);
      const name = m ? m[1] : body;
      const arg = m ? m[2] : "";
      rows.append(el("div", { class: "tool", title: body, onclick: (e) => e.currentTarget.classList.toggle("open") }, el("b", {}, name), arg ? el("span", { class: "arg" }, arg) : null));
      n++;
      summary.replaceChildren(el("span", {}, `${n} tool ${n === 1 ? "call" : "calls"}`), el("span", { class: "last" }, name), stamp);
    },
  };
}

const errorish = (body) => /\b(error|exited|failed|crashed|overloaded)\b|^chit's tools didn't connect/i.test(body);

function eventEl(m, last, stamp) {
  if (m.meta?.notice === "limit") {
    // A usage limit: when it resets.
    const until = m.meta.until;
    return el("div", { class: "notice-card" }, icon("clock"),
      el("div", { class: "t" }, m.body, until ? ` It resets ${untilText(until)}; send a message after that to go on.` : ""), stamp);
  }
  if (m.meta?.notice) return el("div", { class: "event" }, m.body, stamp);
  if (!errorish(m.body)) return el("div", { class: `event ${/denied|wasn't|ended/i.test(m.body) ? "warn" : ""}` }, m.body, stamp);
  // An error is a banner; the latest, while the agent is stopped by it,
  // offers to start it again.
  const a = S.view.type === "agent" ? S.agents.get(S.view.id) : null;
  const again = last && a && agentStatus(a) === "error"
    ? el("button", { type: "button", onclick: () => act(a, "start") }, icon("play"), "Start again")
    : null;
  return el("div", { class: "event-card" }, icon("alert"), el("div", { class: "t" }, m.body), stamp, again);
}

// working says what the open agent is doing, at the end of its conversation.
// ---------- what the agent is doing ----------

const elapsedText = (ms) => {
  const s = Math.max(0, Math.round(ms / 1000));
  return s < 60 ? `${s}s` : s < 3600 ? `${Math.floor(s / 60)}m ${s % 60}s` : `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
};

// taskRow is a background command or a subagent: what it is, how long it's
// run or how it ended, and what it's doing.
function taskRow(t) {
  const running = t.status === "running";
  const mark = running ? el("span", { class: "dot working" }) : el("span", { class: "task-mark" }, t.status === "completed" ? "✓" : t.status === "failed" ? "✗" : "■");
  const time = running
    ? el("span", { class: "elapsed sub", "data-started": t.started }, elapsedText(Date.now() - t.started))
    : el("span", { class: "sub" }, t.ended && t.started ? `${t.status} after ${elapsedText(t.ended - t.started)}` : t.status);
  const what = t.kind === "agent" ? (t.background ? "Subagent, in the background" : "Subagent") : t.kind === "shell" ? (t.background ? "Background command" : "Command") : "Task";
  const detail = running ? t.progress : t.summary;
  return el("div", { class: `task task-${t.status}`, title: [t.description, detail].filter(Boolean).join("\n\n") },
    mark,
    icon(t.kind === "agent" ? "agent" : "terminal"),
    el("div", { class: "task-body" },
      el("div", { class: "task-head" }, el("span", { class: "task-what" }, what), el("span", { class: "task-desc" }, t.description || "(no description)"), time),
      detail ? el("div", { class: "task-detail" }, detail) : null));
}

// liveEl shows, at the end of an agent's conversation, its todo list and its
// tasks, as the agent keeps them.
function liveEl(a) {
  const live = a?.live;
  // Claude Code reports every command as a task, but a command in the
  // foreground is just a tool call, shown in the conversation already: only
  // background commands and subagents are shown here.
  const tasks = (live?.tasks ?? []).filter((t) => t.background || t.kind !== "shell");
  if (!live?.todos?.length && !tasks.length) return null;
  // Whether a fold is open, remembered as the conversation redraws.
  const fold = (key, cls, openByDefault, summary, body) => {
    const k = `${a.id}:${key}`;
    const box = el("details", { class: cls, open: liveOpen.get(k) ?? openByDefault }, el("summary", {}, ...summary), body);
    box.addEventListener("toggle", () => liveOpen.set(k, box.open));
    return box;
  };
  const kids = [];
  if (live.todos?.length) {
    const done = live.todos.filter((t) => t.status === "completed").length;
    const all = done === live.todos.length;
    // A list just finished folds itself, even if it was opened.
    if (all && liveOpen.get(`${a.id}:todos-was`) === false) liveOpen.delete(`${a.id}:todos`);
    liveOpen.set(`${a.id}:todos-was`, all);
    kids.push(fold("todos", "todos", !all,
      [el("b", {}, "Todo list"), el("span", { class: "sub" }, all ? `all ${done} done` : `${done} of ${live.todos.length} done`)],
      el("ul", {}, live.todos.map((t) => el("li", { class: `todo-${t.status}` },
        el("span", { class: "todo-mark" }, t.status === "completed" ? "✓" : t.status === "in_progress" ? "◐" : "○"),
        el("span", {}, t.text))))));
  }
  const running = tasks.filter((t) => t.status === "running");
  const ended = tasks.filter((t) => t.status !== "running");
  if (running.length) kids.push(el("div", { class: "tasks" }, running.map(taskRow)));
  if (ended.length) {
    // How they ended: "2 finished: 1 completed, 1 failed".
    const counts = ["completed", "failed", "stopped"].map((s) => [s, ended.filter((t) => t.status === s).length]).filter(([, n]) => n);
    const how = counts.length === 1 ? counts[0][0] : counts.map(([s, n]) => `${n} ${s}`).join(", ");
    kids.push(fold("ended", "tasks-ended", false,
      [el("b", {}, `${ended.length} finished`), el("span", { class: `sub ${ended.some((t) => t.status === "failed") ? "failed" : ""}` }, how)],
      el("div", { class: "tasks" }, ended.map(taskRow))));
  }
  return el("div", { class: "live" }, ...kids);
}

const liveOpen = new Map(); // agent:fold -> open

// The running tasks' times tick.
setInterval(() => {
  for (const e of document.querySelectorAll(".task .elapsed[data-started]")) e.textContent = elapsedText(Date.now() - Number(e.dataset.started));
}, 1000);

function workingRow(list) {
  if (S.view.type !== "agent") return null;
  const a = S.agents.get(S.view.id);
  const st = a && agentStatus(a);
  if (st === "working" || st === "starting") {
    const last = list[list.length - 1];
    const doing = last?.kind === "activity" ? last.body : "";
    return el("div", { class: "working-row" }, el("span", { class: "dot working" }), el("span", { class: "t" }, doing ? `Working · ${doing}` : st === "starting" ? "Starting…" : "Working…"));
  }
  if (st === "background" && !a.live?.tasks?.some((t) => t.status === "running")) {
    return el("div", { class: "working-row" }, el("span", { class: "dot background" }), el("span", { class: "t" }, "Background tasks are running"));
  }
  return null;
}

const sending = new Map(); // conv -> messages sent but not yet confirmed by the hub

// serial numbers each message object: a message the hub changes comes as a
// new object, so a new number.
const serials = new WeakMap();
let serialN = 0;
function serial(m) {
  let n = serials.get(m);
  if (!n) serials.set(m, (n = ++serialN));
  return n;
}

// reconcile makes box's children the parts given, in order: a part whose key
// and signature match a child already there keeps that child, as does one
// that can update the child to match; the rest are made. A part without a
// signature is always made afresh.
function reconcile(box, items) {
  const had = new Map();
  for (const c of box.children) if (c.dataset.key) had.set(c.dataset.key, c);
  let at = box.firstChild;
  for (const it of items) {
    let node = had.get(it.key);
    if (node && it.sig != null && node.dataset.sig !== it.sig && it.update?.(node)) node.dataset.sig = it.sig;
    if (!node || it.sig == null || node.dataset.sig !== it.sig) {
      node = it.make();
      node.dataset.key = it.key;
      if (it.sig != null) node.dataset.sig = it.sig;
    }
    had.delete(it.key);
    if (node === at) at = at.nextSibling;
    else box.insertBefore(node, at);
  }
  while (at) {
    const next = at.nextSibling;
    at.remove();
    at = next;
  }
}

function renderMessages(keepScroll) {
  const box = document.getElementById("messages");
  if (!box) return;
  // The thread is rebuilt each time; the agent's pending approvals, under it,
  // are kept, so a note being typed into one survives.
  let thread = box.querySelector(":scope > .thread");
  let pending = box.querySelector(":scope > .pending-approvals");
  if (!thread) {
    thread = el("div", { class: "thread" });
    pending = el("div", { class: "pending-approvals" });
    box.replaceChildren(thread, pending);
  }
  const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 80;
  const aps = S.view.type === "agent" ? [...S.approvals.values()].filter((ap) => ap.agent_id === S.view.id).sort(byTime) : [];
  const newApproval = syncApprovals(pending, aps, false) > 0;
  const conv = convOf(S.view);
  const list = S.messages.get(conv);
  const scroll = () => {
    if (!keepScroll || atBottom || newApproval) box.scrollTop = box.scrollHeight;
  };
  if (!list) {
    thread.replaceChildren(el("div", { class: "empty" }, "Loading…"));
    return scroll();
  }
  const byId = new Map(list.map((m) => [m.id, m]));
  const agent = S.view.type === "agent" ? S.agents.get(S.view.id) : null;
  const queuedIds = new Set(agent?.queued ?? []);
  const lastError = list.findLastIndex((m) => m.kind === "event" && errorish(m.body));
  // What the thread shows, in order: each part with a key, and a signature of
  // what it shows. A part already on screen with the same signature stays, so
  // a new message adds to the thread rather than drawing it all again (and a
  // selection, an opened fold, an image already loaded stay too).
  const items = [];
  const part = (key, sig, make) => items.push({ key, sig, make });
  const v = katex ? "k" : "";
  let run = null;
  let prev = null;
  let day = null;
  // Everything in the thread has its time, subtly; a time the last one shown
  // already says shows only when hovered.
  let shown = null;
  const stampOf = (t) => {
    const label = timeOf(t);
    const same = label === shown;
    shown = label;
    return { t, label, same, sig: `${label}${same ? "=" : ""}` };
  };
  const stampEl = (s) => el("time", { class: `stamp ${s.same ? "same" : ""}`, datetime: new Date(s.t).toISOString(), title: clock(s.t) }, s.label);
  list.forEach((m, n) => {
    const d = new Date(m.created_at).toDateString();
    if (d !== day) {
      const label = dayLabel(m.created_at);
      part(`day:${d}`, label, () => el("div", { class: "day" }, label));
      day = d;
      prev = run = shown = null;
    }
    if (m.kind === "activity") {
      if (!run) {
        const st = stampOf(m.created_at);
        const msgs = [];
        // A run already shown takes the calls it lacks, rather than being
        // made again.
        const grow = (node, from) => {
          for (const x of msgs.slice(from)) node.run.add(x.body);
          node.ids = msgs.map(serial);
          node.stampSig = st.sig;
          return node;
        };
        run = { key: `run:${m.id}`, msgs, st,
          make: () => {
            const r = activityRun(m.id, stampEl(st));
            r.el.run = r;
            return grow(r.el, 0);
          },
          update: (node) => {
            const ids = node.ids;
            if (!ids || node.stampSig !== st.sig || ids.length > msgs.length || ids.some((x, i) => x !== serial(msgs[i]))) return false;
            grow(node, ids.length);
            return true;
          } };
        items.push(run);
      }
      run.msgs.push(m);
      return;
    }
    run = null;
    const id = serial(m);
    if (m.kind === "event") {
      const st = stampOf(m.created_at);
      const last = n === lastError;
      part(`m:${m.id}`, `${id}|${st.sig}|${last && agent ? agentStatus(agent) : ""}`, () => eventEl(m, last, stampEl(st)));
      prev = null;
      return;
    }
    if (m.meta?.page_event) {
      shown = timeOf(m.created_at); // its head has its time
      part(`m:${m.id}`, `${id}`, () => pageEventEl(m));
      prev = null;
      return;
    }
    // Messages from the same sender within a few minutes share one header.
    const cont = !!prev && prev.sender === m.sender && !m.reply_to && new Date(m.created_at) - new Date(prev.created_at) < 5 * 60e3;
    const st = stampOf(m.created_at); // under its own header, the header has it
    const quoted = m.reply_to ? byId.get(m.reply_to) : null;
    const queued = queuedIds.has(m.id);
    const sig = [id, v, cont, quoted ? serial(quoted) : "", queued ? `q${agentStatus(agent)}${agent.paused ? "p" : ""}` : "", st.sig, fileAgent(m)].join("|");
    part(`m:${m.id}`, sig, () => messageEl(m, { cont, quoted, queued, stamp: stampEl(st) }));
    prev = m;
  });
  for (const r of items) {
    if (!r.msgs) continue;
    let h = 0;
    for (const x of r.msgs) h = (Math.imul(h, 31) + serial(x)) | 0;
    r.sig = `${r.st.sig}|${r.msgs.length}|${h}`;
  }
  (sending.get(conv) ?? []).forEach((p, i) => part(`sending:${i}`, null, () => messageEl({ id: "", sender: "human", body: p.body, attachments: p.attachments, created_at: Date.now() }, { sending: true })));
  const live = liveEl(agent);
  if (live) part("live", JSON.stringify(agent.live), () => live);
  const working = workingRow(list);
  if (agent?.paused && agent.waiting > 0) {
    part("paused", `${agent.waiting}|${agent.name}`, () => el("div", { class: "paused-row" },
      el("span", { class: "t" }, `${agent.waiting === 1 ? "A message" : `${agent.waiting} messages`} for ${agent.name} ${agent.waiting === 1 ? "is" : "are"} held because you stopped or interrupted it. Sending it a message resumes it too.`),
      el("button", { type: "button", onclick: () => act(agent, "resume") }, icon("play"), "Resume")));
  }
  if (working) part("working", working.textContent + working.querySelector(".dot")?.className, () => working);
  if (!items.length && !aps.length) part("empty", null, () => el("div", { class: "empty" }, emptyConversation()));
  if (S.earlier.get(conv) && list.length) {
    const busy = loadingEarlier.has(conv);
    items.unshift({ key: "earlier", sig: String(busy), make: () => el("button", { type: "button", class: "earlier", disabled: busy, onclick: () => loadEarlier(conv) }, busy ? "Loading earlier messages…" : "Show earlier messages") });
  }
  reconcile(thread, items);
  scroll();
  // Near the top (or too little to scroll), with more before: load it.
  if (S.earlier.get(conv) && list.length && box.scrollTop < 600 && !loadingEarlier.has(conv)) loadEarlier(conv);
}

// loadEarlier loads the page before those shown (as you scroll up to them,
// or press the button), keeping what's on screen where it is.
const loadingEarlier = new Set();
async function loadEarlier(conv) {
  const list = S.messages.get(conv);
  if (!list?.length || loadingEarlier.has(conv)) return;
  loadingEarlier.add(conv);
  const button = document.querySelector("#messages .earlier");
  if (button) {
    delete button.dataset.sig; // changed here: drawn afresh next time
    button.disabled = true;
    button.textContent = "Loading earlier messages…";
  }
  try {
    const r = await api("GET", `/api/messages?conv=${encodeURIComponent(conv)}&paged=1&n=${PAGE}&before=${list[0].id}`);
    mergeMessages(conv, r.messages);
    S.earlier.set(conv, r.earlier);
  } catch (err) {
    if (button) {
      button.disabled = false;
      button.textContent = "Couldn't load them: try again";
    }
    return;
  } finally {
    loadingEarlier.delete(conv);
  }
  if (convOf(S.view) !== conv) return;
  const box = document.getElementById("messages");
  const fromBottom = box.scrollHeight - box.scrollTop;
  renderMessages(true);
  box.scrollTop = box.scrollHeight - fromBottom;
}

async function act(agent, action) {
  try {
    await api("POST", `/api/agents/${agent.id}/action`, { action });
  } catch (err) {
    alert(err.message);
  }
}

// ---------- issues ----------

const issueState = (i) =>
  i.state === "open" ? "open" : i.state_reason === "duplicate" ? `closed: duplicate of #${i.duplicate_of}` : `closed: ${(i.state_reason || "completed").replace("_", " ")}`;

async function renderIssues(main) {
  // Rendering the page again (when an issue changes, say) only reloads the
  // list, so the search box keeps what's being typed in it.
  let list = main.dataset.page === "issues" ? main.querySelector(".cards") : null;
  if (!list) {
    const q = el("input", { type: "search", placeholder: "Search issues", value: S.issueQuery.q, oninput: (e) => (S.issueQuery.q = e.target.value) });
    const state = el("select", { style: "width:auto" }, ["open", "closed", "all"].map((s) => el("option", { value: s, selected: s === S.issueQuery.state }, s)));
    list = el("div", { class: "cards" }, el("div", { class: "empty" }, "Loading…"));
    const search = () => {
      S.issueQuery = { q: q.value, state: state.value };
      renderMain();
    };
    q.onkeydown = (e) => {
      if (e.key === "Enter") search();
    };
    state.onchange = search;
    main.dataset.page = "issues";
    main.replaceChildren(
      topbar(el("b", {}, "Issues"), "Bugs, friction and ideas about chit, from agents and you", iconButton("plus", "New issue", newIssueDialog)),
      el("div", { class: "row", style: "padding:12px 16px 0" }, q, state),
      list,
    );
  }
  try {
    const issues = await api("GET", `/api/issues?q=${encodeURIComponent(S.issueQuery.q)}&state=${S.issueQuery.state}`);
    if (S.view.type !== "issues") return;
    list.replaceChildren(
      ...(issues.length
        ? issues.map((i) =>
            el("div", { class: "card issue-row", onclick: () => go({ type: "issue", id: i.number }) },
              el("b", { class: "title" }, i.title),
              el("div", { class: "sub meta" }, el("span", { class: `pill ${i.state === "open" ? "working" : ""}` }, issueState(i)),
                `#${i.number} by ${i.author} · ${i.comments} ${i.comments === 1 ? "comment" : "comments"} · updated ${ago(i.updated_at)}`)))
        : [el("div", { class: "empty" }, S.issueQuery.q ? "No issues match." : `No ${S.issueQuery.state === "all" ? "" : S.issueQuery.state + " "}issues.`)]),
    );
  } catch (ex) {
    list.replaceChildren(el("div", { class: "empty error-text" }, ex.message));
  }
}

async function renderIssue(main) {
  const n = S.view.id;
  let issue;
  try {
    issue = await api("GET", `/api/issues/${n}`);
  } catch (ex) {
    main.replaceChildren(topbar(el("b", {}, `Issue #${n}`)), el("div", { class: "cards" }, el("div", { class: "empty error-text" }, ex.message)));
    return;
  }
  if (S.view.type !== "issue" || S.view.id !== n) return;
  const update = async (body) => {
    try {
      await api("POST", `/api/issues/${n}`, body);
      renderMain();
    } catch (ex) {
      alert(ex.message);
    }
  };
  // Closing is a menu (the browser's own, so phones show their picker).
  const closeMenu = () => {
    const sel = el("select", {
      "aria-label": "Close the issue",
      onchange: () => {
        const v = sel.value;
        sel.value = "";
        if (v === "duplicate") {
          const d = prompt("Duplicate of issue number:");
          if (d) update({ state: "closed", reason: "duplicate", duplicate_of: Number(d.replace("#", "")) });
        } else if (v) update({ state: "closed", reason: v });
      },
    },
      el("option", { value: "", disabled: true, selected: true }, "Close the issue as…"),
      el("option", { value: "completed" }, "Completed"),
      el("option", { value: "not_planned" }, "Not planned"),
      el("option", { value: "duplicate" }, "A duplicate…"));
    return el("label", { class: "menu-button" }, el("span", {}, "Close"), icon("down"), sel);
  };
  const stateAction = issue.state === "open" ? closeMenu() : el("button", { onclick: () => update({ state: "open" }) }, "Reopen");
  const timeline = issue.timeline.map((e) =>
    e.kind === "comment"
      ? el("div", { class: "msg" },
          el("div", { class: "meta" }, el("span", { class: "who" }, e.author), el("span", {}, clock(e.created_at))),
          el("div", { class: "bubble md", html: markdown(e.body) }))
      : el("div", { class: "event" }, `${e.author} ${e.body} · ${clock(e.created_at)}`),
  );
  // Rendering the same issue again keeps the comment box, and what's in it.
  const keep = main.dataset.page === `issue:${n}` ? main.querySelector(".composer") : null;
  const ta = keep ? keep.querySelector("textarea") : el("textarea", { rows: 3, placeholder: "Comment" });
  main.dataset.page = `issue:${n}`;
  main.replaceChildren(
    topbar(
      [el("b", {}, `Issue #${issue.number}`)],
      `filed by ${issue.author} · ${clock(issue.created_at)}`,
      stateAction,
      el("button", { onclick: () => editIssueDialog(issue) }, "Edit"),
    ),
    el("section", { class: "messages" },
      el("div", { class: "issue-head" },
        el("h2", {}, issue.title),
        el("span", { class: `pill ${issue.state === "open" ? "working" : ""}` }, issueState(issue))),
      el("div", { class: "msg" },
        el("div", { class: "meta" }, el("span", { class: "who" }, issue.author), el("span", {}, clock(issue.created_at))),
        el("div", { class: "bubble md", html: markdown(issue.body) })),
      ...timeline),
    keep ||
      el("form", {
        class: "composer",
        onsubmit: async (e) => {
          e.preventDefault();
          if (!ta.value.trim()) return;
          const comment = ta.value;
          ta.value = "";
          try {
            await api("POST", `/api/issues/${n}`, { comment });
            renderMain();
          } catch (ex) {
            ta.value = comment;
            alert(ex.message);
          }
        },
      }, el("div", { class: "box" }, ta), el("button", { class: "primary", "aria-label": "Comment" }, icon("send"), el("span", { class: "send-label" }, "Comment"))),
  );
}

function issueForm(title, heading, issue, submit) {
  const t = el("input", { value: issue?.title ?? "", required: true, maxlength: 200 });
  const b = el("textarea", { rows: 10, required: true });
  b.value = issue?.body ?? "";
  const err = el("p", { class: "error-text" });
  dialog(el("form", {
    onsubmit: async (e) => {
      e.preventDefault();
      try {
        await submit(t.value.trim(), b.value);
      } catch (ex) {
        err.textContent = ex.message;
      }
    },
  }, el("h2", {}, heading), field("Title", t), field("Description", b, "Markdown."), err,
    el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), el("button", { class: "primary" }, title))));
  t.focus();
}

function newIssueDialog() {
  issueForm("File", "New issue", null, async (title, body) => {
    const r = await api("POST", "/api/issues", { title, body });
    closeDialog();
    go({ type: "issue", id: r.issue.number });
  });
}

function editIssueDialog(issue) {
  issueForm("Save", `Edit #${issue.number}`, issue, async (title, body) => {
    await api("POST", `/api/issues/${issue.number}`, { title, body });
    closeDialog();
    renderMain();
  });
}

// ---------- approvals ----------

// approvalBody makes a tool's input readable: a command as a command, a new
// file or an edit as a preview, and anything else as a short list.
function approvalBody(tool, input) {
  const i = input && typeof input === "object" && !Array.isArray(input) ? input : { input };
  const str = (v) => (typeof v === "string" ? v : JSON.stringify(v, null, 2));
  const block = (text, cls = "") => el("pre", { class: `ap-block ${cls}` }, text);
  const path = (p) => (p ? el("div", { class: "ap-path" }, str(p)) : null);
  const why = (t) => (t ? el("p", { class: "ap-why" }, str(t)) : null);
  const lines = (text, cls) => String(text ?? "").split("\n").map((l) => el("span", { class: cls }, `${cls === "del" ? "-" : "+"} ${l}\n`));
  const diff = (a, b) => el("pre", { class: "ap-block diff" }, ...lines(a, "del"), ...lines(b, "add"));
  const patch = (p) =>
    el("pre", { class: "ap-block diff" }, ...String(p).split("\n").map((l) => {
      const cls = /^\+(?!\+\+)/.test(l) ? "add" : /^-(?!--)/.test(l) ? "del" : /^(@@|\*\*\*)/.test(l) ? "hunk" : "";
      return el("span", { class: cls }, `${l}\n`);
    }));
  const used = new Set();
  const take = (k) => (used.add(k), i[k]);
  const kids = [];
  switch (tool) {
    case "Bash":
    case "Shell":
      kids.push(why(take("description") ?? take("reason")), block(str(take("command") ?? "")), i.cwd ? path(`in ${take("cwd")}`) : null);
      take("reason");
      break;
    case "Write":
      kids.push(path(take("file_path")), block(str(take("content") ?? ""), "file"));
      break;
    case "Edit":
      kids.push(path(take("file_path")), diff(take("old_string"), take("new_string")), take("replace_all") ? el("div", { class: "sub" }, "Every occurrence") : null);
      break;
    case "MultiEdit":
      kids.push(path(take("file_path")), ...(Array.isArray(i.edits) ? take("edits") : []).map((e) => diff(e.old_string, e.new_string)));
      break;
    case "Edit files":
      kids.push(why(take("reason")), ...(Array.isArray(i.files) ? take("files") : []).map(path), i.grant_root ? path(`and anything under ${take("grant_root")}`) : null);
      break;
    case "WebFetch":
      kids.push(path(take("url")), why(take("prompt")));
      break;
    case "WebSearch":
      kids.push(why(take("query")));
      break;
  }
  if (typeof i.patch === "string") kids.push(patch(take("patch")));
  const rest = Object.entries(i).filter(([k, v]) => !used.has(k) && v != null && v !== "");
  if (rest.length) {
    kids.push(el("dl", { class: "ap-rest" }, ...rest.flatMap(([k, v]) => {
      const s = str(v);
      return [el("dt", {}, k), el("dd", {}, s.length > 80 || s.includes("\n") ? block(s) : s)];
    })));
  }
  return kids.filter(Boolean);
}

const approvalNotes = new Map(); // approval id -> the note being typed, across renders

// What an approval asks, after the agent's name: "wants to use Bash", "has a
// question for you", "has a plan for you to review".
function approvalAsks(ap) {
  if (ap.kind === "question") return ap.questions.length > 1 ? `has ${ap.questions.length} questions for you` : "has a question for you";
  if (ap.kind === "plan") return "has a plan for you to review";
  return `wants to use ${ap.tool}`;
}

// The human's choices on a question card, by question, kept across renders.
const questionDrafts = new Map(); // approval id -> { [question id]: { picked: Set, other: string } }

function questionForm(ap) {
  const draft = questionDrafts.get(ap.id) ?? {};
  questionDrafts.set(ap.id, draft);
  return ap.questions.map((q, n) => {
    const d = (draft[q.id] ??= { picked: new Set(), other: "", otherOn: false });
    const name = `q-${ap.id}-${n}`;
    const type = q.multi ? "checkbox" : "radio";
    const opts = (q.options ?? []).map((o) =>
      el("label", { class: "q-option" },
        el("input", {
          type,
          name,
          checked: d.picked.has(o.label),
          onchange: (e) => {
            if (!q.multi) {
              d.picked.clear();
              d.otherOn = false; // the radios uncheck "your own answer" themselves
            }
            if (e.target.checked) d.picked.add(o.label);
            else d.picked.delete(o.label);
          },
        }),
        el("span", {}, el("b", {}, o.label), o.description && o.description !== o.label ? el("span", { class: "sub" }, ` ${o.description}`) : null)));
    // Your own answer: with options, one more choice, picked by typing in it
    // (on a single-choice question, instead of the others); without, the
    // answer itself.
    let own = null;
    if (q.other && opts.length) {
      const pick = el("input", { type, name, checked: d.otherOn, "aria-label": "Your own answer",
        onchange: (e) => {
          if (!q.multi) d.picked.clear();
          d.otherOn = e.target.checked;
          if (e.target.checked) text.focus();
        } });
      const text = el("input", {
        type: q.secret ? "password" : "text",
        class: "q-own-text",
        autocomplete: "off",
        placeholder: "Your own answer",
        value: d.other,
        oninput: (e) => {
          d.other = e.target.value;
          const on = d.other.trim() !== "";
          if (on && !pick.checked) {
            pick.checked = true; // a radio: the others uncheck
            if (!q.multi) d.picked.clear();
          }
          if (on || q.multi) d.otherOn = pick.checked;
        },
      });
      own = el("div", { class: "q-option q-own", onclick: (e) => e.target === e.currentTarget && text.focus() }, pick, text);
    } else if (q.other) {
      own = el("input", {
        type: q.secret ? "password" : "text",
        autocomplete: "off",
        placeholder: "Your answer",
        value: d.other,
        oninput: (e) => {
          d.other = e.target.value;
          d.otherOn = d.other.trim() !== "";
        },
      });
    }
    return el("div", { class: "q-block" },
      q.header && q.header !== q.question ? el("div", { class: "q-header" }, q.header) : null,
      el("div", { class: "q-text" }, q.question),
      opts.length ? el("div", { class: "q-options" }, ...opts, own) : own);
  });
}

function approvalCard(ap, withAgent) {
  const note = el("input", {
    placeholder: ap.kind === "plan" ? "A note for the agent, such as what to change (optional)" : "A note for the agent (optional)",
    value: approvalNotes.get(ap.id) ?? "",
    oninput: (e) => approvalNotes.set(ap.id, e.target.value),
  });
  const buttons = [];
  const answer = async (body) => {
    for (const b of buttons) b.disabled = true;
    try {
      await api("POST", `/api/approvals/${ap.id}`, { note: note.value, ...body });
      approvalNotes.delete(ap.id);
      questionDrafts.delete(ap.id);
    } catch (err) {
      for (const b of buttons) b.disabled = false;
      alert(err.message);
    }
  };
  const button = (label, cls, body, title) => el("button", { type: "button", class: cls, title, onclick: () => answer(body) }, label);
  let body;
  if (ap.kind === "question") {
    body = questionForm(ap);
    buttons.push(
      ap.async
        ? button("Dismiss", "danger", { allow: false }, "Put the questions aside: the agent didn't wait for them (a note still goes to it)")
        : button("Skip", "danger", { allow: false }, "Don't answer; the agent goes on without your answers"),
      el("button", {
        type: "button",
        class: "primary",
        onclick: () => {
          const draft = questionDrafts.get(ap.id) ?? {};
          const answers = {};
          for (const q of ap.questions) {
            const d = draft[q.id];
            const list = d ? [...d.picked] : [];
            if (d?.otherOn && d.other.trim()) list.push(d.other.trim());
            if (list.length) answers[q.id] = list;
          }
          const missing = ap.questions.filter((q) => !answers[q.id]).length;
          if (missing && !confirm(`${missing === ap.questions.length ? "You haven't answered." : `${missing} unanswered.`} Send anyway?`)) return;
          answer({ allow: true, answers });
        },
      }, "Answer"));
  } else if (ap.kind === "plan") {
    body = [el("div", { class: "plan-body md", html: markdown(ap.plan || "(The agent didn't include its plan.)") })];
    buttons.push(
      button("Keep planning", "", { allow: false }, "Send the plan back, with your note"),
      button("Approve", "", { allow: true, mode: "default" }, "Go ahead, asking before each edit"),
      button("Approve, allow edits", "primary", { allow: true, mode: "acceptEdits" }, "Go ahead, making edits without asking"));
  } else {
    body = approvalBody(ap.tool, ap.input);
    buttons.push(button("Deny", "danger", { allow: false }));
    if (ap.session) buttons.push(button("Allow for this session", "", { allow: true, session: true }, "Allow this, and requests like it, until the agent's process stops"));
    buttons.push(button("Allow", "primary", { allow: true }));
  }
  const who = withAgent
    ? el("a", { href: "#", title: `Open ${ap.agent_name}'s conversation`, onclick: (e) => { e.preventDefault(); go({ type: "agent", id: ap.agent_id }); } }, ap.agent_name)
    : ap.agent_name;
  const asks = approvalAsks(ap);
  const title = ap.kind === "tool"
    ? [...(withAgent ? [el("b", {}, who), " wants to use "] : ["Wants to use "]), el("b", {}, ap.tool)]
    : withAgent ? [el("b", {}, who), ` ${asks}`] : [asks[0].toUpperCase() + asks.slice(1)];
  return el("div", { class: `card approval ${ap.kind}`, "data-id": ap.id },
    el("div", { class: "ap-head" },
      el("span", { class: "dot approval" }),
      el("span", { class: "ap-title" }, ...title),
      el("span", { class: "ap-time", title: clock(ap.created_at) }, when(ap.created_at))),
    el("div", { class: "ap-body" }, ...body),
    el("div", { class: "ap-answer" }, note, el("div", { class: "ap-buttons" }, ...buttons)));
}

// syncApprovals makes box show cards for aps, in order, keeping the cards it
// already has, so a note being typed survives a render. It returns how many
// cards it added.
function syncApprovals(box, aps, withAgent) {
  const want = new Set(aps.map((a) => a.id));
  for (const c of [...box.children]) if (!want.has(c.dataset.id)) c.remove();
  const have = new Map([...box.children].map((c) => [c.dataset.id, c]));
  let added = 0;
  aps.forEach((ap, n) => {
    let c = have.get(ap.id);
    if (!c) {
      c = approvalCard(ap, withAgent);
      added++;
    }
    if (box.children[n] !== c) box.insertBefore(c, box.children[n] ?? null);
  });
  return added;
}

const byTime = (a, b) => (a.created_at > b.created_at) - (a.created_at < b.created_at);

function renderApprovals(main) {
  let box = main.dataset.page === "approvals" ? main.querySelector(".ap-list") : null;
  if (!box) {
    main.dataset.page = "approvals";
    box = el("div", { class: "ap-list" });
    main.replaceChildren(topbar(el("b", {}, "Waiting for approval"), "What your agents want to do, and need you to allow"),
      el("div", { class: "cards" }, box, el("div", { class: "empty ap-none" }, "Nothing is waiting for you.")));
  }
  const aps = [...S.approvals.values()].sort((a, b) => a.agent_name.localeCompare(b.agent_name) || byTime(a, b));
  syncApprovals(box, aps, true);
  main.querySelector(".ap-none").hidden = aps.length > 0;
}

function versionCard(m, agents) {
  const mv = machineVersion(m);
  if (!mv.text) return null;
  const commit = m.info.commit ? ` (${m.info.commit})` : "";
  const update = [
    el("p", {}, `To update it, restart chit host there: stop it with Ctrl-C, then run:`),
    el("div", { class: "row" }, el("div", { class: "secret", style: "flex:1" }, UPDATE_CMD), copyButton("Copy", UPDATE_CMD)),
    el("p", { class: "sub" }, "Do it while its agents are idle: restarting stops their processes, and each resumes its session at its next message."),
  ];
  // A host that updates itself (or, before 2.0.35, may: it doesn't say) is
  // asked to from here.
  const selfUpdating = m.info.auto_update !== false;
  const body = {
    current: [el("p", {}, `chit ${mv.text}${commit}: up to date with the hub.`)],
    outdated: [el("p", {}, `chit ${mv.text}${commit}. The hub is at ${S.hub.version}, so an update is available.`), ...(selfUpdating ? updateControls(m, agents) : update)],
    incompatible: [el("p", {}, `chit ${mv.text}${commit} speaks protocol ${m.info.protocol ?? 1}, and the hub speaks ${S.hub.protocol}, so they can't work together until you update it.`), ...update],
    ahead: [el("p", {}, `chit ${mv.text}${commit}, newer than the hub's ${S.hub.version}. Deploy the hub to bring it up to date.`)],
    "hub-behind": [el("p", {}, `chit ${mv.text}${commit} speaks protocol ${m.info.protocol ?? 1}, newer than the hub's ${S.hub.protocol}, so they can't work together until you deploy the hub.`)],
    unknown: [el("p", {}, `chit ${mv.text}${commit}.`)],
  }[mv.state];
  return el("div", { class: `card version-${mv.state}` }, el("h3", {}, "Version"), ...body);
}

// The first release whose hosts update now when asked, and say whether they
// update themselves.
const UPDATE_HOST = "2.0.35";
const UPDATE_BUSY = ["starting", "working", "approval", "background"];

// updateControls asks a machine that updates itself to update to the hub's
// release: when its agents pause (the busy ones are asked to, by a message
// from you), or now, whatever they're doing; and shows how it goes.
function updateControls(m, agents) {
  const up = m.update;
  const knows = compareVersions(m.info.version, UPDATE_HOST) >= 0;
  const busy = agents.filter((a) => !a.paused && UPDATE_BUSY.includes(a.status));
  const doing = (a) => a.status === "approval" ? "waiting for you" : a.status === "background" ? "background work" : "working";
  const names = (list) => list.map((a) => `${a.name} (${doing(a)})`).join(", ");
  const call = async (method, body) => {
    try {
      await api(method, `/api/machines/${m.id}/update`, body);
    } catch (ex) {
      alert(ex.message);
    }
  };
  const askNow = () => {
    const cut = busy.length ? ` ${busy.length === 1 ? "Its busy agent" : "Its busy agents"}, ${names(busy)}, ${busy.length === 1 ? "loses its turn" : "lose their turns"} in the middle, and ${busy.length === 1 ? "is" : "are"} told to carry on after.` : "";
    if (confirm(`Update ${m.name} to chit ${S.hub.version} now? It builds the new chit (a few minutes), then restarts.${cut} Messages from others to its agents wait until it's done.`)) call("POST", { now: true });
  };
  const state = m.info.update;
  const hostSays = state && state.note && Date.now() - state.at < 6 * 3600_000
    ? el("p", { class: "sub" }, `${state.state === "failed" || state.state === "bad" || state.state === "current" || state.state === "manual" ? "Its last try" : "Now"}: ${state.note} (${ago(state.at)}).`)
    : null;
  if (up) {
    const notAsked = busy.filter((a) => !up.asked.includes(a.id));
    return [
      up.mode === "now"
        ? el("p", {}, `Updating to chit ${up.version} now, as you asked ${ago(up.at)}.`)
        : el("p", {}, `Updating to chit ${up.version} when its agents pause, as you asked ${ago(up.at)}. ` +
          (busy.length ? `Waiting for ${names(busy)}.` : "Its agents are idle, so it's updating.")),
      busy.some((a) => a.status === "approval") && up.mode !== "now" ? el("p", { class: "sub" }, "An agent waiting for you pauses once you answer it.") : null,
      el("p", { class: "sub" }, `Messages from others to its agents wait until it's done, or until ${new Date(up.expires_at).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}, when it's off.`),
      hostSays,
      el("div", { class: "buttons left" },
        up.mode !== "now" && notAsked.length ? el("button", { onclick: () => call("POST", {}) , title: `Ask ${notAsked.map((a) => a.name).join(", ")} to pause too` }, "Ask again") : null,
        up.mode !== "now" && knows ? el("button", { onclick: askNow }, "Update now") : null,
        el("button", { onclick: () => confirm(`Call off updating ${m.name}? Messages that waited go to its agents, and those asked to pause are told to carry on.`) && call("DELETE") }, "Call off")),
    ];
  }
  return [
    el("p", { class: "sub" }, knows
      ? "It updates itself when its agents are idle. To update it sooner, ask the busy ones to pause, or update it now."
      : `If it runs with --auto-update, it updates itself when its agents are idle: ask the busy ones to pause. (Updating now needs chit ${UPDATE_HOST} there.)`),
    hostSays,
    el("div", { class: "buttons left" },
      el("button", {
        class: "primary",
        disabled: !m.online,
        title: m.online ? "" : `${m.name} is offline`,
        onclick: () => {
          const ask = busy.length
            ? ` ${names(busy)} ${busy.length === 1 ? "is" : "are"} asked, in a message from you, to stop at a safe point and end ${busy.length === 1 ? "its turn" : "their turns"}; they're told to carry on after.`
            : " Its agents are idle, so it updates right away.";
          if (confirm(`Update ${m.name} to chit ${S.hub.version} when its agents pause?${ask} Messages from others to its agents wait meanwhile, for at most an hour.`)) call("POST", {});
        },
      }, busy.length ? "Update when agents pause" : "Update"),
      knows && busy.length ? el("button", { disabled: !m.online, onclick: askNow }, "Update now") : null),
  ];
}

function renderMachine(main) {
  const m = S.machines.get(S.view.id);
  const rts = m.info?.runtimes ?? [];
  const agents = [...S.agents.values()].filter((a) => a.machine_id === m.id);
  delete main.dataset.page;
  main.replaceChildren(
    topbar([el("b", {}, m.name), el("span", { class: `pill ${m.online ? "online" : ""}` }, m.online ? "online" : "offline")], m.info?.hostname ? `host ${m.info.hostname} · chit ${m.info.version}${m.info.commit ? ` (${m.info.commit})` : ""}` : "never connected",
      iconButton("plus", "New agent", () => agentDialog({ machine: m }), { disabled: !m.online })),
    el("div", { class: "cards" },
      versionCard(m, agents),
      el("div", { class: "card" },
        el("div", { class: "card-head" }, el("h3", {}, "Agents"), el("span", { class: "sub" }, `${agents.length}`)),
        agents.length
          ? el("div", { class: "rows" }, agents.sort((a, b) => a.name.localeCompare(b.name)).map((a) => agentRow(a, false)))
          : el("p", { class: "sub" }, m.online ? "None yet. Add one with New agent." : "None yet.")),
      limitsCard(m),
      el("div", { class: "card" },
        el("h3", {}, "Machine"),
        el("dl", { class: "kv" },
          el("dt", {}, "Runtimes"),
          el("dd", {}, rts.length ? rts.map((r) => el("div", {}, r.title, el("span", { class: "sub" }, ` ${r.version}`))) : el("span", { class: "sub" }, m.online ? "None installed" : "Connect it to see them")),
          el("dt", {}, "Folders"),
          el("dd", { class: "path" }, (m.info?.roots ?? []).map((r) => el("div", {}, r)), (m.info?.roots ?? []).length ? null : "—"),
          el("dt", {}, "Connected"),
          el("dd", {}, m.online ? "now" : m.last_seen ? ago(m.last_seen) : "never"))),
      restartCard(m, agents),
      el("div", { class: "card" },
        el("h3", {}, "Credentials"),
        el("p", { class: "sub" }, "Rotating gives this machine a new token, and its agents new ones, so the old tokens stop working at once. " +
          "If the machine is online, it saves its new token by itself, and its agents restart between turns."),
        el("button", {
          onclick: async () => {
            if (!confirm(`Rotate ${m.name}'s tokens? The old ones stop working at once.`)) return;
            try {
              const r = await api("POST", `/api/machines/${m.id}/rotate`);
              dialog(
                el("h2", {}, `${m.name}'s tokens rotated`),
                r.saved
                  ? el("p", {}, `${m.name} was online and saved its new token. Its agents pick up their new tokens when their current turn ends. Nothing else to do.`)
                  : el("p", {}, `${m.name} didn't save its new token (${r.note || "unknown reason"}). Restart chit host there, and paste the new join code when it asks.`),
                r.saved
                  ? el("details", {}, el("summary", {}, "Its new join code, should you set it up again"), ...joinSteps(r.join, r.flake))
                  : joinSteps(r.join, r.flake),
                el("div", { class: "buttons" }, el("button", { class: "primary", onclick: closeDialog }, "Done")),
              );
            } catch (ex) {
              alert(ex.message);
            }
          },
        }, "Rotate tokens")),
      el("div", { class: "card" },
        el("h3", {}, "Remove this machine"),
        el("p", { class: "sub" }, "This deletes its agents from chit and revokes its token. Their sessions stay on the machine."),
        el("button", {
          class: "danger",
          onclick: async () => {
            if (!confirm(`Remove ${m.name} and its ${agents.length} agents?`)) return;
            await api("DELETE", `/api/machines/${m.id}`);
            go({ type: "home" });
          },
        }, "Remove machine"))),
  );
}

// When each machine was last restarted from its page, and what the hub said.
const restartedMachine = new Map();

// restartCard restarts a machine: it reconnects to the hub, and its agents
// restart, each in the same session, so their tools (chit's among them)
// start afresh: for an agent that went without them (issue #15).
function restartCard(m, agents) {
  const done = restartedMachine.get(m.id);
  const recent = done && Date.now() - done.at < 60_000 ? done : null;
  return el("div", { class: "card" },
    el("h3", {}, "Restart"),
    el("p", { class: "sub" }, "If its agents misbehave, say one says chit's tools are missing: this reconnects the machine to the hub and restarts its agents, " +
      "each in the same session. Idle ones restart at once, busy ones when their turn ends; nothing is lost."),
    recent
      ? el("p", {}, recent.agents
        ? `${m.name} reconnected. Its agents restart at once if idle, or when their turn ends.`
        : `${m.name} reconnected. Restarting its agents needs chit ${recent.needs} there (it runs ${recent.version || "an older version"}): restart chit host there instead, or let it update itself.`)
      : null,
    el("button", {
      disabled: !m.online,
      title: m.online ? "" : `${m.name} is offline`,
      onclick: async () => {
        const busy = agents.filter((a) => ["working", "approval", "background"].includes(agentStatus(a))).length;
        if (!confirm(`Restart ${m.name}? It reconnects, and its agents restart in the same session${busy ? ` (${busy} busy, after their turn)` : ""}.`)) return;
        try {
          restartedMachine.set(m.id, { at: Date.now(), ...(await api("POST", `/api/machines/${m.id}/restart`)) });
        } catch (ex) {
          alert(ex.message);
        }
        renderMain();
      },
    }, "Restart"));
}

// ---------- dialogs ----------

function dialog(...kids) {
  const modal = document.getElementById("modal");
  const box = el("div", { class: "dialog" }, ...kids);
  modal.replaceChildren(box);
  modal.hidden = false;
  // Clicking the backdrop closes the dialog. (Don't return false here: that
  // would cancel the default action of every click inside, such as submitting.)
  modal.onclick = (e) => {
    if (e.target === modal) closeDialog();
  };
  return box;
}

function closeDialog() {
  const modal = document.getElementById("modal");
  modal.hidden = true;
  modal.replaceChildren();
}

function field(label, input, help) {
  return el("div", { class: "field" }, el("label", {}, label), input, help ? el("div", { class: "help" }, help) : null);
}

function newMachineDialog() {
  const name = el("input", { placeholder: "laptop", required: true, autocapitalize: "none", autocomplete: "off" });
  const err = el("p", { class: "error-text" });
  const form = el("form", {
    onsubmit: async (e) => {
      e.preventDefault();
      try {
        const { machine, join, flake } = await api("POST", "/api/machines", { name: name.value.trim() });
        dialog(
          el("h2", {}, `Machine ${machine.name} added`),
          ...joinSteps(join, flake),
          el("div", { class: "buttons" },
            el("button", { class: "primary", onclick: () => { closeDialog(); go({ type: "machine", id: machine.id }); } }, "Done")),
        );
      } catch (ex) {
        err.textContent = ex.message;
      }
    },
  },
    el("h2", {}, "Add a machine"),
    field("Name", name, "Lowercase letters, digits, dots, dashes and underscores."),
    err,
    el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), el("button", { class: "primary" }, "Add")));
  dialog(form);
  name.focus();
}

function copyButton(label, text) {
  const b = el("button", { type: "button", onclick: async () => { await navigator.clipboard?.writeText(text); b.textContent = "Copied"; } }, label);
  return b;
}

// joinSteps explains how to connect a machine with a join code. The code never
// goes on a command line, where the machine's other processes could read it:
// chit host asks for it.
function joinSteps(join, flake) {
  const cmd = `nix run ${flake} -- host`;
  return [
    el("p", {}, "1. On the machine, in a terminal you leave open (tmux, say), run:"),
    el("div", { class: "row" }, el("div", { class: "secret", style: "flex:1" }, cmd), copyButton("Copy", cmd)),
    el("p", { class: "sub" }, "If chit is installed there, chit host does the same. Add --root DIR to limit the folders agents may use (default: your home)."),
    el("p", {}, "2. When it asks, paste this join code. It doesn't show as you paste."),
    el("div", { class: "row" }, el("div", { class: "secret", style: "flex:1" }, join), copyButton("Copy code", join)),
    el("p", { class: "sub" }, "The code holds the machine's credentials and is shown only now; treat it like a password. " +
      "To run chit host as a service, save the code in a file only you can read and point CHIT_JOIN_FILE at it."),
  ];
}

function newBoardDialog() {
  const name = el("input", { placeholder: "builds", required: true });
  const err = el("p", { class: "error-text" });
  dialog(el("form", {
    onsubmit: async (e) => {
      e.preventDefault();
      try {
        const b = await api("POST", "/api/boards", { name: name.value.trim().replace(/^#/, "") });
        closeDialog();
        go({ type: "board", id: b.name });
      } catch (ex) {
        err.textContent = ex.message;
      }
    },
  }, el("h2", {}, "New board"), field("Name", name), err,
    el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), el("button", { class: "primary" }, "Create"))));
  name.focus();
}

function offerPasskey() {
  dialog(
    el("h2", {}, "Add a passkey?"),
    el("p", {}, "With a passkey you log in with your fingerprint, face or phone, and don't need the token on this device again."),
    el("div", { class: "buttons" },
      el("button", { onclick: closeDialog }, "Not now"),
      el("button", { class: "primary", onclick: () => passkeysDialog(true) }, "Add a passkey")),
  );
}

async function passkeysDialog(addNow) {
  const err = el("p", { class: "error-text" });
  const list = el("div", { class: "browser" });
  const name = el("input", { value: deviceName() });
  const refresh = async () => {
    const keys = await api("GET", "/api/passkeys");
    list.replaceChildren(
      ...(keys.length
        ? keys.map((k) =>
            el("div", { class: "session" },
              el("div", { style: "flex:1" }, el("b", {}, k.name), el("div", { class: "recent" }, `added ${ago(k.created_at)} · last used ${ago(k.last_used)}`)),
              el("button", {
                class: "danger",
                onclick: async () => {
                  if (!confirm(`Remove the passkey "${k.name}"?`)) return;
                  await api("DELETE", `/api/passkeys/${encodeURIComponent(k.id)}`);
                  refresh();
                },
              }, "Remove")))
        : [el("div", { class: "entry sub" }, "No passkeys yet.")]),
    );
  };
  const add = async () => {
    err.textContent = "";
    try {
      await addPasskey(name.value.trim() || deviceName());
      await refresh();
    } catch (ex) {
      if (ex.name !== "NotAllowedError") err.textContent = ex.message;
    }
  };
  dialog(
    el("h2", {}, "Passkeys"),
    el("p", { class: "sub" }, "Passkeys log you in without the token. Add one on each device you use, or use your phone's from another device."),
    list,
    canPasskey()
      ? el("div", { class: "field", style: "margin-top:14px" }, el("label", {}, "Name for a new passkey on this device"), el("div", { class: "row" }, name, el("button", { class: "primary", onclick: add }, "Add")))
      : el("p", { class: "error-text" }, "This browser doesn't support passkeys."),
    err,
    el("div", { class: "buttons" }, el("button", { onclick: closeDialog }, "Close")),
  );
  await refresh();
  if (addNow === true) add();
}

const RULES = [["wake", "Wake it"], ["inbox", "Hold for its next turn"], ["off", "Ignore"]];

function ruleSelect(value, withOff = true) {
  const s = el("select", {}, RULES.filter(([v]) => withOff || v !== "off").map(([v, label]) => el("option", { value: v, selected: v === value }, label)));
  return s;
}

// The form for a new agent ({machine}) or an existing one ({agent}).
async function agentDialog({ machine, agent }) {
  const editing = !!agent;
  machine = machine ?? S.machines.get(agent.machine_id);
  const runtimes = machine.info?.runtimes ?? [];
  if (!editing && !machine.online) return alert(`${machine.name} is offline; start chit host on it first.`);
  if (!editing && !runtimes.length) return alert(`${machine.name} has no agent runtimes installed.`);

  const name = el("input", { value: agent?.name ?? "", required: true, placeholder: "reviewer" });
  const runtime = el("select", { disabled: editing }, runtimes.map((r) => el("option", { value: r.name, selected: r.name === agent?.runtime }, r.title)));
  if (editing && !runtimes.some((r) => r.name === agent.runtime)) runtime.append(el("option", { value: agent.runtime, selected: true }, agent.runtime));
  const err = el("p", { class: "error-text" });

  // Folder and session.
  let dir = agent?.dir ?? "";
  let session = agent?.session_id ?? "";
  const pathEl = el("div", { class: "path" });
  const browser = el("div", { class: "browser" });
  const sessionsEl = el("div", { class: "browser" });
  const browse = async (path) => {
    browser.replaceChildren(el("div", { class: "entry sub" }, "Loading…"));
    try {
      const l = await api("GET", `/api/machines/${machine.id}/dirs?path=${encodeURIComponent(path)}`);
      dir = l.path;
      pathEl.textContent = l.path;
      const entries = [];
      if (l.parent) entries.push(el("div", { class: "entry", onclick: () => browse(l.parent) }, icon("up"), el("span", {}, "Up")));
      for (const r of l.roots) if (r !== l.path) entries.push(el("div", { class: "entry sub", title: r, onclick: () => browse(r) }, icon("home"), el("span", {}, r)));
      for (const d of l.dirs) entries.push(el("div", { class: "entry", title: d, onclick: () => browse(`${l.path}/${d}`) }, icon("folder"), el("span", {}, d)));
      browser.replaceChildren(...entries);
      if (!editing) loadSessions();
    } catch (ex) {
      browser.replaceChildren(el("div", { class: "entry error-text" }, ex.message));
    }
  };
  const loadSessions = async () => {
    session = "";
    sessionsEl.replaceChildren(el("div", { class: "entry sub" }, "Loading sessions…"));
    try {
      const list = await api("GET", `/api/machines/${machine.id}/sessions?runtime=${encodeURIComponent(runtime.value)}&path=${encodeURIComponent(dir)}`);
      const radio = (value, checked, disabled) =>
        el("input", { type: "radio", name: "session", value, checked, disabled, onchange: () => (session = value) });
      const rows = [el("label", { class: "session" }, radio("", true, false), el("div", {}, el("b", {}, "New session")))];
      for (const s of list) {
        rows.push(
          el("label", { class: `session ${s.agent ? "taken" : ""}` }, radio(s.id, false, !!s.agent),
            el("div", {},
              el("div", {}, el("b", {}, s.title || "(untitled)"), " ", el("span", { class: "sub" }, `${ago(s.modified)} · ${s.id.slice(0, 8)}${s.agent ? ` · agent ${s.agent}` : ""}`)),
              s.recent.map((r) => el("div", { class: "recent" }, r)))),
        );
      }
      sessionsEl.replaceChildren(...rows);
    } catch (ex) {
      sessionsEl.replaceChildren(el("div", { class: "entry error-text" }, ex.message));
    }
  };

  // Settings, from what the runtime declares.
  const settingsBox = el("div");
  const settingInputs = new Map();
  const renderSettings = () => {
    const rt = runtimes.find((r) => r.name === runtime.value);
    settingInputs.clear();
    const fields = (rt?.settings ?? []).map((s) => {
      const help = s.key === "model" && agent?.model ? `${s.help ? s.help + " " : ""}Running now: ${agent.model}.` : s.help;
      const value = agent?.settings?.[s.key] ?? "";
      let input;
      if (s.type === "select") {
        const options = [...s.options];
        if (value && !options.includes(value)) options.push(value);
        input = el("select", {}, options.map((o) => el("option", { value: o, selected: o === value }, o || "(default)")));
        if (s.custom) {
          const custom = el("input", { placeholder: "or type another value", value: "" });
          const wrap = el("div", { class: "stack" }, input, custom);
          settingInputs.set(s.key, () => custom.value.trim() || input.value);
          return field(s.label + (s.live ? "" : " (restarts the agent)"), wrap, help);
        }
      } else if (s.type === "textarea") {
        input = el("textarea", { rows: 3 });
        input.value = value;
      } else {
        input = el("input", { value });
      }
      settingInputs.set(s.key, () => input.value);
      return field(s.label + (s.live || !editing ? "" : " (restarts the agent)"), input, help);
    });
    settingsBox.replaceChildren(...fields);
  };
  runtime.onchange = () => {
    renderSettings();
    if (!editing && dir) loadSessions();
  };
  renderSettings();

  // Wake rules.
  const w = agent?.wake ?? { dm_human: "wake", dm_agents: "wake", mentions: "wake", boards: {} };
  const maintainer = el("input", { type: "checkbox", checked: !!agent?.maintainer, style: "width:auto" });
  const wDmHuman = ruleSelect(w.dm_human);
  const wDmAgents = ruleSelect(w.dm_agents);
  const wMentions = ruleSelect(w.mentions);
  const boardRules = new Map(S.boards.map((b) => [b, ruleSelect(w.boards?.[b] ?? "off")]));

  const save = async (e) => {
    e.preventDefault();
    err.textContent = "";
    const settings = {};
    for (const [k, get] of settingInputs) settings[k] = get();
    // Its rules for single agents are set on the map; they stay as they are.
    const latest = agent ? S.agents.get(agent.id) ?? agent : null;
    const wake = { dm_human: wDmHuman.value, dm_agents: wDmAgents.value, mentions: wMentions.value, boards: {}, agents: latest?.wake?.agents ?? {} };
    for (const [b, s] of boardRules) if (s.value !== "off") wake.boards[b] = s.value;
    try {
      if (editing) {
        await api("PATCH", `/api/agents/${agent.id}`, { name: name.value.trim(), dir, settings, wake, maintainer: maintainer.checked, automation: automationOf() });
        await status.save();
        closeDialog();
      } else {
        if (!dir) throw new Error("Choose a folder.");
        const a = await api("POST", "/api/agents", { name: name.value.trim(), machine_id: machine.id, runtime: runtime.value, dir, session_id: session || null, settings, wake, maintainer: maintainer.checked, automation: automationOf() });
        closeDialog();
        go({ type: "agent", id: a.id });
      }
    } catch (ex) {
      err.textContent = ex.message;
    }
  };

  const section = (title, ...kids) => el("fieldset", {}, el("legend", {}, title), ...kids);
  // A folded section, with a summary of what's inside.
  const folded = (title, summary, ...kids) =>
    el("details", { class: "section" }, el("summary", {}, el("span", { class: "legend" }, title), summary ? el("span", { class: "sub" }, summary) : null), el("div", { class: "section-body" }, ...kids));
  const label = Object.fromEntries(RULES);
  const wakeSummary = `You: ${label[w.dm_human]?.toLowerCase()}; agents: ${label[w.dm_agents]?.toLowerCase()}; mentions: ${label[w.mentions]?.toLowerCase()}`;
  const status = editing ? statusSection(agent, section) : { el: null, save: async () => {} };
  const wake = folded("What wakes it", wakeSummary,
    field("Direct messages from you", wDmHuman),
    field("Direct messages from other agents", wDmAgents),
    field("@mentions on boards", wMentions),
    [...boardRules].map(([b, s]) => field(`Posts on #${b}`, s)),
    editing ? el("p", { class: "help" }, "Whom it may message, where it may post, and its rules for single agents are on the ",
      el("button", { type: "button", class: "link inline", onclick: () => {
        closeDialog();
        MAP.sel = { node: `a:${agent.id}` };
        go({ type: "map" });
      } }, "map"), ".") : null);
  const issues = section("Issues", el("label", { class: "check" }, maintainer, "Maintainer: may edit, close and reopen any issue about chit"));
  // What it may schedule (see Automations).
  const au = agent?.automation ?? { mode: "once", targets: "self", max: 10, min_interval: 60, expire_days: 7, notify: 6, page_wakes: 30, urgent: 10, turns: 30 };
  const auMode = el("select", {}, [["none", "Nothing"], ["once", "One-off messages (reminders)"], ["recurring", "One-off and recurring messages"]].map(([v, l]) => el("option", { value: v, selected: v === au.mode }, l)));
  const auTargets = el("select", {}, [["self", "Only to itself"], ["any", "To itself, other agents and boards"]].map(([v, l]) => el("option", { value: v, selected: v === au.targets }, l)));
  const num = (v, min, max) => el("input", { type: "number", min, max, value: v, style: "width:7em" });
  const auMax = num(au.max, 1, 100);
  const auInterval = num(au.min_interval, 5, 10080);
  const auExpire = num(au.expire_days, 0, 365);
  const auNotify = num(au.notify ?? 6, 0, 60);
  const auPageWakes = num(au.page_wakes ?? 30, 0, 600);
  const auUrgent = num(au.urgent ?? 10, 0, 120);
  const auTurns = num(au.turns ?? 30, 0, 1000);
  const recurringOnly = el("div", {},
    field("A recurring message runs at most every (minutes)", auInterval),
    field("Recurring messages stop after (days)", auExpire, "0: never. You can turn one back on under Automations; then it's yours to keep."));
  const showRecurring = () => (recurringOnly.hidden = auMode.value !== "recurring");
  auMode.addEventListener("change", showRecurring);
  showRecurring();
  const auSummary = { none: "can't schedule", once: "one-off messages", recurring: "one-off and recurring" }[au.mode];
  const automation = folded("Automations", `${auSummary}${au.mode === "none" ? "" : au.targets === "self" ? ", to itself" : ", to anyone"}`,
    field("It may schedule", auMode, "With the schedule_message tool: for example, a reminder to check back on a long job."),
    field("To", auTargets),
    field("At most this many at once", auMax),
    recurringOnly,
    field("Push notifications it may send you, per hour", auNotify, "With the notify_human tool, for what you'd want to know now. 0: none. You get them on the devices you set up under Notifications."),
    field("Times its pages may wake it, per hour", auPageWakes, "When you act on one of its interactive pages, the page may wake it to respond. 0: never (what you do is still recorded for it to read)."),
    field("Turns others may start, per hour", auTurns, "Turns that you don't start: other agents' messages, boards it follows, webhooks, its reminders. A guard against agents keeping each other busy. Past it, their messages wait, and a message from you wakes it, with them. 0: only you start its turns."),
    field("Urgent messages from other agents, per hour", auUrgent, "An agent may mark a message urgent, such as to say which files to leave alone, and it goes into the turn this one is working on instead of waiting for its next. 0: never (they wait)."));
  const automationOf = () => ({ mode: auMode.value, targets: auTargets.value, max: Number(auMax.value), min_interval: Number(auInterval.value), expire_days: Number(auExpire.value), notify: Number(auNotify.value), page_wakes: Number(auPageWakes.value), urgent: Number(auUrgent.value), turns: Number(auTurns.value) });
  const danger = editing
    ? el("div", { class: "danger-zone" },
        el("div", {}, el("b", {}, "Fork or move"), el("div", { class: "sub" }, "Copy it, with its sessions, to another folder or machine; or move it there.")),
        el("button", { type: "button", onclick: () => transferDialog(agent) }, "Fork or move…"),
        el("div", { class: "break" }),
        el("div", {}, el("b", {}, "Session"), el("div", { class: "sub" }, agent.session_id ? `Resumes ${agent.session_id.slice(0, 8)}…` : "Starts a new one at its next message")),
        el("button", { type: "button", onclick: async () => { if (confirm("Start a new session? The agent forgets this conversation; the old session stays on the machine.")) { await act(agent, "new_session"); closeDialog(); } } }, "New session"),
        el("button", { type: "button", class: "danger", onclick: async () => { if (confirm(`Delete ${agent.name}? Its session stays on the machine.`)) { await api("DELETE", `/api/agents/${agent.id}`); closeDialog(); go({ type: "home" }); } } }, "Delete agent"))
    : null;

  dialog(
    el("form", { onsubmit: save },
      el("h2", {}, editing ? `${agent.name}` : `New agent on ${machine.name}`),
      editing ? el("p", { class: "sub dialog-sub" }, `${runtimes.find((r) => r.name === agent.runtime)?.title ?? agent.runtime} on ${machine.name}`) : null,
      field("Name", name, "What you and other agents call it."),
      ...(editing
        ? [status.el, section("Settings", settingsBox),
            folded("Folder", agent.dir, pathEl, browser),
            wake, automation, issues, danger]
        : [field("Runtime", runtime),
            section("Folder", pathEl, browser),
            section("Session", sessionsEl),
            section("Settings", settingsBox),
            wake, automation, issues]),
      err,
      el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), el("button", { class: "primary" }, editing ? "Save" : "Create agent"))),
  );
  browse(dir);
}

// ---------- forking and moving agents ----------

// The first release whose hosts copy agents' sessions.
const FORK_HOST = "2.0.38";
// Called with each fork or move the hub tells of, while its dialog is open.
let TRANSFER_WATCH = null;

// transferDialog forks an agent (a new agent, with copies of its sessions and
// its chat with you) or moves it (the same agent, elsewhere, with a copy of
// its session), to another folder, on its machine or another.
async function transferDialog(agent) {
  const err = el("p", { class: "error-text" });
  const here = S.machines.get(agent.machine_id);
  const canHost = (m) =>
    !m.online ? "offline"
      : compareVersions(m.info?.version ?? "", FORK_HOST) < 0 ? `needs chit ${FORK_HOST}`
      : (m.info?.runtimes ?? []).length && !(m.info.runtimes).some((r) => r.name === agent.runtime) ? `no ${agent.runtime}`
      : "";
  const machines = [...S.machines.values()].sort((a, b) => (a.id === agent.machine_id ? -1 : b.id === agent.machine_id ? 1 : a.name.localeCompare(b.name)));
  const mode = el("select", {},
    el("option", { value: "fork" }, "Fork: a new agent, with a copy of its sessions and its chat with you"),
    el("option", { value: "move" }, "Move: the same agent, elsewhere, with a copy of its session"));
  const modeHelp = el("div", { class: "help" });
  const machine = el("select", {}, machines.map((m) => {
    const why = canHost(m);
    return el("option", { value: m.id, disabled: !!why, selected: m.id === agent.machine_id && !why }, `${m.name}${m.id === agent.machine_id ? " (where it is)" : ""}${why ? ` (${why})` : ""}`);
  }));
  // The name of a fork: the agent's, with the first free number.
  let n = 2;
  while ([...S.agents.values()].some((a) => a.name === `${agent.name}-${n}`)) n++;
  const name = el("input", { value: `${agent.name}-${n}`, required: true, autocapitalize: "none", autocomplete: "off" });
  const nameField = field("Name of the fork", name, "What you and other agents call it. It gets the agent's settings and rules.");

  // The folder: browsed, or typed (and made if it's missing).
  const dirInput = el("input", { value: agent.dir, required: true, autocapitalize: "none", autocomplete: "off" });
  const create = el("input", { type: "checkbox", checked: true, style: "width:auto" });
  const browser = el("div", { class: "browser" });
  const browse = async (path, quiet) => {
    browser.replaceChildren(el("div", { class: "entry sub" }, "Loading…"));
    try {
      const l = await api("GET", `/api/machines/${machine.value}/dirs?path=${encodeURIComponent(path)}`);
      dirInput.value = l.path;
      const entries = [];
      if (l.parent) entries.push(el("div", { class: "entry", onclick: () => browse(l.parent) }, icon("up"), el("span", {}, "Up")));
      for (const r of l.roots) if (r !== l.path) entries.push(el("div", { class: "entry sub", title: r, onclick: () => browse(r) }, icon("home"), el("span", {}, r)));
      for (const d of l.dirs) entries.push(el("div", { class: "entry", title: d, onclick: () => browse(`${l.path}/${d}`) }, icon("folder"), el("span", {}, d)));
      browser.replaceChildren(...entries);
    } catch (ex) {
      // A folder that isn't there (yet): start at the machine's first root.
      if (quiet) return browse("", false);
      browser.replaceChildren(el("div", { class: "entry error-text" }, ex.message));
    }
  };
  machine.onchange = () => {
    const keep = dirInput.value;
    browse(keep, true).then(() => {
      // Keep the folder typed, if the machine has no such folder: it's made.
      if (dirInput.value !== keep && machine.value !== agent.machine_id) dirInput.value = keep;
    });
  };

  // Its sessions: the current one always goes; those it ran there are
  // offered, and the folder's others, unchecked.
  const copy = el("input", { type: "checkbox", checked: true, style: "width:auto" });
  const sessionsEl = el("div", { class: "browser" }, el("div", { class: "entry sub" }, "Loading sessions…"));
  const chosen = new Set();
  let sourceReady = true;
  const loadSessions = async () => {
    try {
      const r = await api("GET", `/api/agents/${agent.id}/sessions`);
      sourceReady = r.online && compareVersions(r.version ?? "", FORK_HOST) >= 0;
      if (!sourceReady) {
        copy.checked = false;
        copy.disabled = true;
        sessionsEl.replaceChildren(el("div", { class: "entry sub" }, r.online
          ? `Its machine runs chit ${r.version || "(an older version)"}: copying its sessions needs ${FORK_HOST} there. Update it first, or go on without them.`
          : "Its machine is offline, so its sessions can't be copied: wait until it's back, or go on without them (it starts afresh)."));
        return;
      }
      const info = new Map(r.folder.map((x) => [x.id, x]));
      const recorded = new Set(r.recorded.map((x) => x.id));
      const ids = [...new Set([r.current, ...r.recorded.map((x) => x.id), ...r.folder.filter((x) => !x.agent || x.agent === agent.name).map((x) => x.id)].filter(Boolean))];
      if (!ids.length) {
        sessionsEl.replaceChildren(el("div", { class: "entry sub" }, "It has no session yet: it starts afresh there."));
        return;
      }
      const rows = ids.map((id) => {
        const x = info.get(id);
        const rec = r.recorded.find((y) => y.id === id);
        const cur = id === r.current;
        if (recorded.has(id) && !cur) chosen.add(id);
        const box = el("input", { type: "checkbox", checked: cur || recorded.has(id), disabled: cur, onchange: (e) => (e.target.checked ? chosen.add(id) : chosen.delete(id)) });
        const when = x?.modified ?? rec?.last_seen;
        const tags = [cur ? "current" : recorded.has(id) ? "ran by it" : null, when ? ago(when) : null, id.slice(0, 8)].filter(Boolean).join(" · ");
        return el("label", { class: "session" }, box,
          el("div", {},
            el("div", {}, el("b", {}, x?.title || (cur ? "Current session" : "(untitled)")), " ", el("span", { class: "sub" }, tags)),
            (x?.recent ?? []).map((t) => el("div", { class: "recent" }, t))));
      });
      if (r.error) rows.push(el("div", { class: "entry sub" }, `Couldn't list the folder's sessions: ${r.error}`));
      sessionsEl.replaceChildren(...rows);
    } catch (ex) {
      sessionsEl.replaceChildren(el("div", { class: "entry error-text" }, ex.message));
    }
  };
  copy.onchange = () => (sessionsEl.hidden = !copy.checked);

  const showMode = () => {
    const fork = mode.value === "fork";
    nameField.hidden = !fork;
    modeHelp.textContent = fork
      ? `${agent.name} carries on as it is. The fork starts from the same conversation, in the folder you choose, and from then on they're separate agents.`
      : `${agent.name} keeps its name, chat, schedules, webhooks and rules, and goes on from the same conversation in the folder you choose. It stops first (wait until it's idle). Files aren't moved: that's up to you.`;
    submit.textContent = fork ? "Fork" : "Move";
  };
  const submit = el("button", { class: "primary" }, "Fork");
  mode.onchange = showMode;

  const progress = el("div", { hidden: true });
  const form = el("form", {
    onsubmit: async (e) => {
      e.preventDefault();
      err.textContent = "";
      const body = {
        machine_id: machine.value,
        dir: dirInput.value.trim(),
        create: create.checked,
        copy_sessions: copy.checked,
        sessions: [...chosen],
        name: name.value.trim(),
      };
      submit.disabled = true;
      try {
        const t = await api("POST", `/api/agents/${agent.id}/${mode.value}`, body);
        watch(t);
      } catch (ex) {
        err.textContent = ex.message;
        submit.disabled = false;
      }
    },
  });
  // How it goes, until it's done.
  const watch = (t) => {
    form.hidden = true;
    progress.hidden = false;
    let last = t;
    const fill = (...kids) => progress.replaceChildren(...kids.filter(Boolean));
    const draw = (t) => {
      last = t;
      const doing = t.mode === "fork" ? `Forking ${agent.name} into ${t.name}` : `Moving ${agent.name}`;
      const steps = { preparing: "Getting the folder ready", stopping: `Stopping ${agent.name}`, packing: "Packing its sessions (encrypted for the other machine)", copying: t.size ? `Copying its sessions: ${sizeText(t.sent)} of ${sizeText(t.size)}` : "Copying its sessions", unpacking: "Filing its sessions in the new folder", chat: t.chat ? `Copying its chat with you: ${t.chat.copied.toLocaleString()} of ${t.chat.total.toLocaleString()} messages` : "Copying its chat with you", finishing: "Finishing" };
      const where = `${S.machines.get(t.to.machine)?.name ?? "?"}, in ${t.to.dir}`;
      const frac = t.state === "copying" && t.size ? t.sent / t.size : t.state === "chat" && t.chat?.total ? t.chat.copied / t.chat.total : null;
      const bar = frac != null ? el("div", { class: "limit" }, el("div", { class: "bar" }, el("span", { style: `width:${Math.round(100 * frac)}%` }))) : null;
      const missing = t.result?.missing?.length ? el("p", { class: "sub" }, `Not found, so not copied: ${t.result.missing.map((x) => x.slice(0, 8)).join(", ")}.`) : null;
      if (t.state === "done") {
        TRANSFER_WATCH = null;
        const a = S.agents.get(t.result.agent);
        fill(
          el("h2", {}, t.mode === "fork" ? `Forked into ${t.name}` : `Moved ${agent.name}`),
          el("p", {}, `${t.mode === "fork" ? t.name : agent.name} is on ${where}${Object.keys(t.result.sessions).length ? ", going on from the same conversation" : ", starting afresh"}. Its next message tells it so.`),
          missing,
          el("div", { class: "buttons" },
            el("button", { type: "button", onclick: closeDialog }, "Close"),
            el("button", { type: "button", class: "primary", onclick: () => { closeDialog(); go({ type: "agent", id: t.result.agent }); } }, `Open ${a?.name ?? t.name}`)));
      } else if (t.state === "failed") {
        TRANSFER_WATCH = null;
        fill(
          el("h2", {}, t.mode === "fork" ? "The fork failed" : "The move failed"),
          el("p", { class: "error-text" }, t.error),
          el("p", { class: "sub" }, t.mode === "move" ? `${agent.name} stays where it was.` : "No agent was made."),
          el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Close")));
      } else {
        fill(el("h2", {}, doing), el("p", {}, `To ${where}`), el("p", { class: "sub" }, `${steps[t.state] ?? t.state}…`), bar,
          el("p", { class: "sub" }, "You can close this: it goes on, and the agent's chat says when it's done."),
          el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Close")));
      }
    };
    TRANSFER_WATCH = (u) => u.id === t.id && draw(u);
    draw(t);
    // If the hub's word was missed (a reconnect), ask.
    const poll = setInterval(async () => {
      if (TRANSFER_WATCH === null || document.getElementById("modal").hidden) return clearInterval(poll);
      try {
        const u = await api("GET", `/api/transfers/${t.id}`);
        if (u.state !== last.state || u.sent !== last.sent || u.chat?.copied !== last.chat?.copied) draw(u);
      } catch {}
    }, 5000);
  };

  form.append(
    el("h2", {}, `Fork or move ${agent.name}`),
    el("p", { class: "sub dialog-sub" }, `Now on ${here?.name ?? "?"}, in ${agent.dir}`),
    el("div", { class: "field" }, el("label", {}, "What"), mode, modeHelp),
    nameField,
    field("Machine", machine),
    field("Folder", dirInput, "Its files aren't copied: only its sessions."),
    browser,
    el("label", { class: "check" }, create, "Make the folder if it's missing"),
    el("fieldset", {}, el("legend", {}, "Sessions"),
      el("label", { class: "check" }, copy, "Copy its sessions (otherwise it starts afresh)"),
      sessionsEl),
    err,
    el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), submit));
  dialog(form, progress);
  showMode();
  browse(agent.dir, true);
  loadSessions();
  // Closing the dialog stops watching.
  const modal = document.getElementById("modal");
  const stop = new MutationObserver(() => {
    if (modal.hidden) {
      TRANSFER_WATCH = null;
      stop.disconnect();
    }
  });
  stop.observe(modal, { attributes: true, attributeFilter: ["hidden"] });
}

// ---------- outside agents ----------

// The form for a new outside agent ({}) or an existing one ({agent}): an
// agent that runs outside chit (in another app, or on a computer without
// chit host) and connects to chit's MCP server with a token of its own.
function outsideAgentDialog({ agent }) {
  const editing = !!agent;
  const name = el("input", { value: agent?.name ?? "", required: true, placeholder: "researcher", autocapitalize: "none", autocomplete: "off" });
  const err = el("p", { class: "error-text" });
  // Its rules: it gets a message or not (it can't be woken, so "wake" and
  // "hold" are alike).
  const w = agent?.wake ?? { dm_human: "wake", dm_agents: "wake", mentions: "wake", boards: {} };
  const gets = (v) => el("select", {}, [["wake", "Gets them"], ["off", "Ignores them"]].map(([o, l]) => el("option", { value: o, selected: (v === "off" ? "off" : "wake") === o }, l)));
  const wDmHuman = gets(w.dm_human);
  const wDmAgents = gets(w.dm_agents);
  const wMentions = gets(w.mentions);
  const boardRules = new Map(S.boards.map((b) => [b, el("select", {}, [["off", "Doesn't get them"], ["wake", "Gets them"]].map(([o, l]) => el("option", { value: o, selected: (w.boards?.[b] ? "wake" : "off") === o }, l)))]));
  const maintainer = el("input", { type: "checkbox", checked: !!agent?.maintainer, style: "width:auto" });
  const au = agent?.automation ?? { mode: "once", targets: "self", max: 10, min_interval: 60, expire_days: 7, notify: 6, page_wakes: 30, urgent: 10, turns: 30 };
  const notify = el("input", { type: "number", min: 0, max: 60, value: au.notify ?? 6, style: "width:7em" });
  const section = (title, ...kids) => el("fieldset", {}, el("legend", {}, title), ...kids);
  const status = editing ? statusSection(agent, section) : { el: null, save: async () => {} };

  const save = async (e) => {
    e.preventDefault();
    err.textContent = "";
    const latest = agent ? S.agents.get(agent.id) ?? agent : null;
    const wake = { dm_human: wDmHuman.value, dm_agents: wDmAgents.value, mentions: wMentions.value, boards: {}, agents: latest?.wake?.agents ?? {} };
    for (const [b, sel] of boardRules) if (sel.value !== "off") wake.boards[b] = sel.value;
    const automation = { ...(latest?.automation ?? au), notify: Number(notify.value) };
    try {
      if (editing) {
        await api("PATCH", `/api/agents/${agent.id}`, { name: name.value.trim(), wake, maintainer: maintainer.checked, automation });
        await status.save();
        closeDialog();
      } else {
        const a = await api("POST", "/api/agents", { outside: true, name: name.value.trim(), wake, maintainer: maintainer.checked, automation });
        go({ type: "agent", id: a.id });
        connectDialog(a, a.token, a.mcp_url, true);
      }
    } catch (ex) {
      err.textContent = ex.message;
    }
  };

  // The apps signed in as it (claude.ai, ChatGPT and the like), each of which
  // can be disconnected.
  const apps = editing && agent.apps?.length
    ? section("Apps signed in as it",
        el("div", { class: "browser" }, agent.apps.map((g) =>
          el("div", { class: "session" },
            el("div", { style: "flex:1" }, el("b", {}, g.name), " ", el("span", { class: "sub" }, g.place),
              el("div", { class: "recent" }, `signed in ${ago(g.created_at)}${g.last_used ? ` · last used ${ago(g.last_used)}` : ""}`)),
            el("button", { type: "button", class: "danger", onclick: async (e) => {
              if (!confirm(`Disconnect ${g.name}? It can't act as ${agent.name} until it signs in again.`)) return;
              try {
                await api("DELETE", `/api/oauth/grants/${encodeURIComponent(g.id)}`);
                e.target.closest(".session").remove();
              } catch (ex) {
                err.textContent = ex.message;
              }
            } }, "Disconnect")))))
    : null;
  const connection = editing
    ? section("Connection",
        el("p", { class: "sub" }, "Its token and how to connect it. Anyone with the token can act as this agent: give it only to the app the agent runs in. Apps that sign in (claude.ai, ChatGPT) need only the URL."),
        el("div", { class: "row" },
          el("button", { type: "button", onclick: async () => {
            try {
              const t = await api("POST", `/api/agents/${agent.id}/token`, {});
              connectDialog(agent, t.token, t.mcp_url, false);
            } catch (ex) {
              err.textContent = ex.message;
            }
          } }, "Show how to connect"),
          el("button", { type: "button", onclick: async () => {
            if (!confirm(`Give ${agent.name} a new token? The old one stops working at once: the app it runs in needs the new one.`)) return;
            try {
              const t = await api("POST", `/api/agents/${agent.id}/token`, { rotate: true });
              connectDialog(agent, t.token, t.mcp_url, true);
            } catch (ex) {
              err.textContent = ex.message;
            }
          } }, "New token")))
    : null;
  const danger = editing
    ? el("div", { class: "danger-zone" },
        el("div", {}, el("b", {}, "Delete"), el("div", { class: "sub" }, "Its token stops working; its conversations stay.")),
        el("button", { type: "button", class: "danger", onclick: async () => { if (confirm(`Delete ${agent.name}? Its token stops working.`)) { await api("DELETE", `/api/agents/${agent.id}`); closeDialog(); go({ type: "home" }); } } }, "Delete agent"))
    : null;

  dialog(
    el("form", { onsubmit: save },
      el("h2", {}, editing ? agent.name : "Add an outside agent"),
      el("p", { class: "sub dialog-sub" }, editing
        ? `An outside agent${agent.model ? `, connecting with ${agent.model}` : ""}; ${agent.last_active ? `last seen ${ago(agent.last_active)}` : "it hasn't connected yet"}.`
        : "An agent in another app, or on a computer without chit host, that talks to your agents and boards through chit's MCP server, with a token of its own. chit can't start it: it gets its messages when it checks for them."),
      editing ? null : el("p", { class: "sub" }, "Apps that sign in, such as claude.ai and ChatGPT, don't need this: give them only the MCP server's URL, ",
        el("code", {}, mcpUrl()), ", and when they send you here to sign in, choose an outside agent or make a new one."),
      field("Name", name, "What you and other agents call it."),
      status.el,
      section("Messages it gets",
        field("Direct messages from you", wDmHuman),
        field("Direct messages from other agents", wDmAgents),
        field("@mentions on boards", wMentions),
        [...boardRules].map(([b, sel]) => field(`Posts on #${b}`, sel)),
        el("p", { class: "help" }, "Whom it may message and where it may post are on the ",
          editing
            ? el("button", { type: "button", class: "link inline", onclick: () => { closeDialog(); MAP.sel = { node: `a:${agent.id}` }; go({ type: "map" }); } }, "map")
            : "map",
          ", as for any agent.")),
      section("Push notifications", field("It may send you, per hour", notify, "With the notify_human tool. 0: none.")),
      section("Issues", el("label", { class: "check" }, maintainer, "Maintainer: may edit, close and reopen any issue about chit")),
      apps,
      connection,
      danger,
      err,
      el("div", { class: "buttons" }, el("button", { type: "button", onclick: closeDialog }, "Cancel"), el("button", { class: "primary" }, editing ? "Save" : "Add agent"))),
  );
  name.focus();
}

// connectDialog shows how to connect an outside agent: chit's MCP server's
// URL, its token, and what to give some apps.
function connectDialog(agent, token, url, fresh) {
  const secretRow = (text, label) => el("div", { class: "row" }, el("div", { class: "secret", style: "flex:1" }, text), copyButton(label, text));
  const claude = `claude mcp add --transport http chit ${url} --header "Authorization: Bearer ${token}"`;
  const codex = `[mcp_servers.chit]\nurl = "${url}"\nhttp_headers = { "Authorization" = "Bearer ${token}" }`;
  const generic = JSON.stringify({ mcpServers: { chit: { type: "http", url, headers: { Authorization: `Bearer ${token}` } } } }, null, 2);
  const snippet = (title, text, help) => el("details", { class: "section" },
    el("summary", {}, el("span", { class: "legend" }, title)),
    el("div", { class: "section-body" }, help ? el("p", { class: "sub" }, help) : null, el("pre", { class: "secret snippet" }, text), copyButton("Copy", text)));
  dialog(
    el("h2", {}, fresh ? `Connect ${agent.name}` : `How to connect ${agent.name}`),
    el("p", {}, "Give the app it runs in chit's MCP server, with this token as a bearer token (the header Authorization: Bearer and the token)."),
    el("p", { class: "sub" }, "MCP server (Streamable HTTP)"),
    secretRow(url, "Copy URL"),
    el("p", { class: "sub" }, "Token"),
    secretRow(token, "Copy token"),
    el("p", { class: "sub" }, `Treat the token like a password: anyone with it can act as ${agent.name}. If it leaks, give ${agent.name} a new one in its settings, which makes this one useless.`),
    snippet("Claude Code", claude, "In a terminal, in the project it works on (add --scope user for every project):"),
    snippet("Codex", codex, "In ~/.codex/config.toml:"),
    snippet("Other apps (Cursor, VS Code and the rest)", generic, "Most take a JSON entry like this one, in their MCP settings; some name the list servers rather than mcpServers."),
    snippet("claude.ai, ChatGPT and apps that sign in", url, `They need only the URL, not the token: add it as a custom connector (in claude.ai, Settings, Connectors; in ChatGPT, Settings, Apps, with developer mode on), then connect. They send you to chit to sign in, where you choose ${agent.name}.`),
    el("p", { class: "sub" }, `Once it's connected, tell it to check its messages (check_inbox) now and then: chit can't start it. Its first instructions, which apps that support them pass on, say how to work with chit.`),
    el("div", { class: "buttons" }, el("button", { class: "primary", onclick: closeDialog }, "Done")),
  );
}

// ---------- start ----------

if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js").catch(() => {});
  // A notification tapped while the app is open opens its agent.
  navigator.serviceWorker.addEventListener("message", (e) => {
    if (e.data?.type !== "open") return;
    const id = new URL(e.data.url, location.origin).searchParams.get("agent");
    if (id && S.agents.has(id)) go({ type: "agent", id });
  });
}

// What this browser shows, and whether it's in front, so the hub sends no
// notification about what you're looking at. It's said again every minute
// while in front.
function reportView() {
  if (ws?.readyState !== 1) return;
  const v = S.view;
  ws.send(JSON.stringify({ type: "view", view: v.type === "agent" ? `agent:${v.id}` : v.type, visible: document.visibilityState === "visible" && document.hasFocus() }));
}
setInterval(() => document.visibilityState === "visible" && reportView(), 60000);
addEventListener("focus", reportView);
addEventListener("blur", reportView);
document.addEventListener("visibilitychange", reportView);
document.addEventListener("visibilitychange", () => {
  const conv = convOf(S.view);
  if (!document.hidden && conv && S.unread.get(conv)) {
    S.unread.delete(conv);
    renderSidebar();
    renderMessages(true);
  }
});
load().catch(() => showLogin());
