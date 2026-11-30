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
  MAX_AGENT_TURNS_PER_HOUR?: string; // loop guard; defaults to 30
}

export default {
  async fetch(req: Request, env: Env): Promise<Response> {
    const url = new URL(req.url);
    if (url.pathname.startsWith("/api/")) {
      return env.HUB.get(env.HUB.idFromName("hub")).fetch(req);
    }
    return env.ASSETS.fetch(req);
  },
} satisfies ExportedHandler<Env>;
