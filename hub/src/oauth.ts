// OAuth for outside agents: what apps such as claude.ai and ChatGPT need to
// sign in to the hub's MCP server as an outside agent (MCP's authorization
// spec: OAuth 2.1 with PKCE, dynamic client registration, and metadata). The
// Hub does the protocol; this has its pages and checks.
import { readCapped } from "./mcp";

export const ACCESS_TTL = 3600_000; // an access token lasts an hour
export const REFRESH_TTL = 90 * 86400_000; // a refresh token, 90 days from its last use
export const CODE_TTL = 600_000; // an authorization code, 10 minutes
export const REQUEST_TTL = 1800_000; // the sign-in page, 30 minutes
export const REFRESH_GRACE = 120_000; // a refresh token just replaced still works this long
export const REGISTRATIONS_PER_HOUR = 30;
export const MAX_CLIENTS = 1000;

export const OAUTH_CORS: Record<string, string> = {
  "Access-Control-Allow-Origin": "*",
  "Access-Control-Allow-Methods": "GET, POST, OPTIONS",
  "Access-Control-Allow-Headers": "Authorization, Content-Type, MCP-Protocol-Version",
  "Access-Control-Max-Age": "86400",
};

// An OAuth error, as JSON, for the token and registration endpoints.
export function oauthError(error: string, description: string, status = 400): Response {
  return new Response(JSON.stringify({ error, error_description: description }), {
    status,
    headers: { "Content-Type": "application/json", "Cache-Control": "no-store", ...OAUTH_CORS },
  });
}

// redirectProblem says what's wrong with a redirect URI an app registers, if
// anything: it's https, http to this computer (loopback, for desktop apps),
// or an app's own scheme (such as cursor:), and has no fragment.
export function redirectProblem(uri: string): string | null {
  let u: URL;
  try {
    u = new URL(uri);
  } catch {
    return `${uri} isn't a URL`;
  }
  if (u.hash) return "a redirect URI can't have a fragment";
  const scheme = u.protocol.slice(0, -1);
  if (scheme === "https") return null;
  if (scheme === "http") return ["localhost", "127.0.0.1", "[::1]"].includes(u.hostname) ? null : "http redirect URIs must be to localhost";
  if (["javascript", "data", "file", "vbscript", "blob", "about", "ws", "wss", "ftp"].includes(scheme)) return `${scheme}: redirect URIs aren't allowed`;
  return null;
}

// Where an app sends you back to, as the sign-in page names it.
export function redirectPlace(uri: string): string {
  try {
    const u = new URL(uri);
    return u.protocol === "https:" || u.protocol === "http:" ? u.host : u.protocol + "//" + u.host;
  } catch {
    return uri;
  }
}

export const esc = (s: string) => s.replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]!);

const STYLE = `
:root { color-scheme: light dark; --bg: #f6f7f9; --panel: #fff; --text: #1d2330; --muted: #677085; --line: #dfe3ea; --accent: #3b6fd8; --danger: #d1453b; }
@media (prefers-color-scheme: dark) { :root { --bg: #12151c; --panel: #1b2029; --text: #e6e9ef; --muted: #9aa3b5; --line: #2c3340; --accent: #6f9bff; --danger: #f26d6d; } }
* { box-sizing: border-box; }
body { margin: 0; font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; background: var(--bg); color: var(--text); display: flex; justify-content: center; padding: 40px 16px; }
main { background: var(--panel); border: 1px solid var(--line); border-radius: 12px; padding: 24px; width: 100%; max-width: 480px; }
h1 { font-size: 19px; margin: 0 0 6px; }
p { margin: 8px 0; }
.sub { color: var(--muted); font-size: 13px; }
code { font-size: 13px; overflow-wrap: anywhere; }
fieldset { border: 1px solid var(--line); border-radius: 8px; margin: 16px 0; padding: 8px 12px; }
legend { font-size: 12px; font-weight: 600; text-transform: uppercase; letter-spacing: .04em; color: var(--muted); padding: 0 4px; }
label { display: flex; align-items: center; gap: 8px; padding: 6px 0; }
input[type=text] { font: inherit; padding: 5px 8px; border: 1px solid var(--line); border-radius: 6px; background: var(--bg); color: var(--text); flex: 1; min-width: 0; }
.buttons { display: flex; justify-content: flex-end; gap: 8px; margin-top: 18px; }
button { font: inherit; padding: 7px 16px; border-radius: 8px; border: 1px solid var(--line); background: var(--panel); color: var(--text); cursor: pointer; }
button.primary { background: var(--accent); border-color: var(--accent); color: #fff; }
.error { color: var(--danger); }
`;

// page is a small HTML page of the hub's own, for signing in: no scripts,
// and not to be framed.
export function page(title: string, body: string, status = 200): Response {
  return new Response(
    `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>${esc(title)} · chit</title><style>${STYLE}</style></head><body><main>${body}</main></body></html>`,
    {
      status,
      headers: {
        "Content-Type": "text/html; charset=utf-8",
        "Cache-Control": "no-store",
        "Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'",
        "X-Frame-Options": "DENY",
        // Not no-referrer: then browsers send the form's POST with Origin
        // null, and the hub refuses it as from another site.
        "Referrer-Policy": "same-origin",
      },
    },
  );
}

export function errorPage(title: string, text: string, status = 400): Response {
  return page(title, `<h1>${esc(title)}</h1><p>${esc(text)}</p>`, status);
}

// consentPage asks the human whether an app may act as an outside agent,
// and which: a new one (the default, so an app gets no agent's messages
// unless the human chooses), or one there is.
export function consentPage(o: {
  app: string;
  redirect: string;
  human: string;
  agents: { id: string; name: string; apps: number }[];
  suggested: string;
  request: string;
  error?: string;
}): Response {
  const agents = o.agents
    .map(
      (a) =>
        `<label><input type="radio" name="agent" value="${esc(a.id)}"> ${esc(a.name)}${a.apps ? ` <span class="sub">(${a.apps} app${a.apps === 1 ? "" : "s"} signed in as it)</span>` : ""}</label>`,
    )
    .join("");
  return page(
    "Sign in",
    `<h1>Connect ${esc(o.app)} to chit?</h1>
<p><b>${esc(o.app)}</b> wants to act in chit as an outside agent: to read and send messages as it, post to boards, and the rest of an agent's tools. It sends you back to <code>${esc(o.redirect)}</code>.</p>
<p class="sub">Allow it only if you just connected it yourself. The app's name is what it says it is; where it sends you back is what tells it apart.</p>
${o.error ? `<p class="error">${esc(o.error)}</p>` : ""}
<form method="post">
<input type="hidden" name="request" value="${esc(o.request)}">
<fieldset><legend>As which outside agent</legend>
${agents}
<label><input type="radio" name="agent" value="new" checked> A new one, named <input type="text" name="new_name" value="${esc(o.suggested)}" maxlength="32" autocapitalize="none" autocomplete="off" spellcheck="false"></label>
</fieldset>
<p class="sub">You can disconnect it at any time in the agent's settings in chit, and set what reaches it and whom it may reach as for any agent.</p>
<div class="buttons"><button name="decision" value="deny">Deny</button><button class="primary" name="decision" value="allow">Allow</button></div>
</form>`,
    o.error ? 400 : 200,
  );
}

// A name for a new agent, from the app's: lowercase, with what agent names
// allow.
export function suggestName(app: string, taken: (n: string) => boolean): string {
  const base = app.toLowerCase().replace(/[^a-z0-9._-]+/g, "-").replace(/^[^a-z0-9]+|-+$/g, "").slice(0, 24) || "outside";
  if (!taken(base)) return base;
  for (let i = 2; i < 100; i++) if (!taken(`${base}-${i}`)) return `${base}-${i}`;
  return `${base}-${Date.now() % 10000}`;
}

// base64url of SHA-256, as PKCE's S256 has it.
export async function s256(verifier: string): Promise<string> {
  const d = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier)));
  return btoa(String.fromCharCode(...d)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

// The fields of a request to the token or registration endpoint, or of the
// sign-in form: form-encoded or JSON, at most 64 KB.
export async function formOf(req: Request): Promise<Record<string, unknown>> {
  const type = req.headers.get("Content-Type") ?? "";
  const text = await readCapped(req, 64 * 1024);
  if (text === null) throw new Error("the request is too large");
  if (type.includes("application/json")) {
    const v = JSON.parse(text || "{}");
    return v && typeof v === "object" && !Array.isArray(v) ? v : {};
  }
  return Object.fromEntries(new URLSearchParams(text));
}
