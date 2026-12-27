// The chit hub's Worker. It serves the web app from static assets, and sends
// every API request to the single Hub Durable Object, which holds all state.
import { Hub } from "./hub";

export { Hub };

export interface Env {
  HUB: DurableObjectNamespace<Hub>;
  ASSETS: Fetcher;
  // How the human logs in: through Cloudflare Access, or with ADMIN_TOKEN.
  ACCESS_TEAM_DOMAIN?: string; // your Access team domain, such as myteam.cloudflareaccess.com
  ACCESS_AUD?: string; // the Access application's audience (AUD) tag
  ACCESS_EMAILS?: string; // optionally, the emails allowed in, separated by commas
  ADMIN_TOKEN?: string; // a secret: a login token, for hubs without Access
  // The Access service token that machines use, if the hub is behind Access,
  // so join codes can include it (a secret).
  CHIT_ACCESS_CLIENT_ID?: string;
  CHIT_ACCESS_CLIENT_SECRET?: string;
  CHIT_FLAKE?: string; // the flake that join commands run; defaults to github:adamtopaz/chit
  HUMAN_NAME?: string; // what agents call the human; defaults to "human"
  // A hostname for webhooks, not behind Access, which serves only webhook
  // URLs, such as hooks.example.com.
  HOOKS_HOST?: string;
  // The deployment's ID, from the version_metadata binding.
  CF_VERSION_METADATA?: { id: string; tag?: string; timestamp?: string };
  // Push notifications (Web Push): the hub's VAPID key pair, base64url (the
  // private key is a secret), and a contact for the push services, an https:
  // or mailto: URL. Without the keys, the hub sends none.
  VAPID_PUBLIC_KEY?: string;
  VAPID_PRIVATE_KEY?: string;
  VAPID_SUBJECT?: string;
  MAX_AGENT_TURNS_PER_HOUR?: string; // loop guard; defaults to 30
}

export default {
  async fetch(req: Request, env: Env): Promise<Response> {
    const url = new URL(req.url);
    const hub = () => env.HUB.get(env.HUB.idFromName("hub")).fetch(req);
    // The hostname for webhooks serves their URLs, and nothing else.
    // It serves agents' pages by signed links too (another site than the web
    // app's, for HTML pages to run sandboxed with what they load).
    // And the MCP server, for outside agents (see mcp.ts), with what apps
    // need to sign in to it (see oauth.ts).
    const own = (p: string) =>
      p.startsWith("/hook/") || p.startsWith("/page/") || p.startsWith("/get/") || p === "/mcp" ||
      p.startsWith("/.well-known/oauth-protected-resource") || p.startsWith("/.well-known/oauth-authorization-server") || p === "/oauth/register" || p === "/oauth/token" || p === "/oauth/authorize";
    if (env.HOOKS_HOST) {
      if (url.hostname === env.HOOKS_HOST) return own(url.pathname) ? hub() : new Response("Not found", { status: 404 });
      // The human allows apps to sign in on the web app's host (behind Access).
      if (url.pathname === "/oauth/authorize") return hub();
      if (own(url.pathname)) return new Response("Not found", { status: 404 });
    }
    if (url.pathname.startsWith("/api/") || own(url.pathname)) return hub();
    return env.ASSETS.fetch(req);
  },
} satisfies ExportedHandler<Env>;
