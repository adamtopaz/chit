// The hub's MCP server, for outside agents: agents that run outside chit
// (in another app or on another computer) and connect to it over the
// network, with a token of their own. It speaks MCP's Streamable HTTP
// transport, without sessions or events: each POST is a JSON-RPC message (or
// a batch), answered with JSON. Its tools are chit mcp's (see mcp.go), less
// those that need a machine of chit's, and check_inbox, since chit can't wake
// an outside agent.
import release from "../../version.json";
import { readDocs } from "./docs";

// The protocol versions it speaks, newest first.
const PROTOCOLS = ["2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"];

export const MCP_CORS: Record<string, string> = {
  "Access-Control-Allow-Origin": "*",
  "Access-Control-Allow-Methods": "POST, GET, DELETE, OPTIONS",
  "Access-Control-Allow-Headers": "Authorization, Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID",
  "Access-Control-Expose-Headers": "Mcp-Session-Id, MCP-Protocol-Version, WWW-Authenticate",
  "Access-Control-Max-Age": "86400",
};

const MAX_REQUEST = 1 << 20;

// drain reads what's left of a request's body, keeping none of it: a request
// answered before its body is read can break the Durable Object.
export async function drain(req: Request): Promise<void> {
  if (!req.body || req.bodyUsed) return;
  const r = req.body.getReader();
  while (!(await r.read()).done);
}

// readCapped reads a request's body as text, up to max bytes; past that, it
// reads the rest without keeping it, and returns null.
export async function readCapped(req: Request, max: number): Promise<string | null> {
  if (!req.body) return "";
  const r = req.body.getReader();
  const parts: Uint8Array[] = [];
  let n = 0;
  for (;;) {
    const { done, value } = await r.read();
    if (done) break;
    n += value.byteLength;
    if (n <= max) parts.push(value);
    else parts.length = 0;
  }
  if (n > max) return null;
  const all = new Uint8Array(n);
  let at = 0;
  for (const p of parts) {
    all.set(p, at);
    at += p.byteLength;
  }
  return new TextDecoder().decode(all);
}

// A tool's failure, told to the agent as the tool's result.
export class ToolError extends Error {}

// call does what a tool asks, as the agent: one of the hub's agent
// operations (op, such as "send"), with its input. It throws ToolError when
// the hub refuses.
export type HubCall = (method: "GET" | "POST", op: string, input?: Record<string, unknown>) => Promise<any>;

export interface McpServer {
  human: string;
  instructions: () => string;
  call: HubCall;
  // What the client says it is, when it connects.
  connected?: (client: { name?: unknown; version?: unknown }) => void;
}

const obj = (properties: Record<string, unknown> = {}, required?: string[]) => ({ type: "object", properties, ...(required ? { required } : {}) });

function tools(h: string) {
  return [
    {
      name: "check_inbox",
      description:
        `Check for new messages: from ${h}, from other agents, and on the boards you follow or that mention you. chit can't tell you when one comes, ` +
        `so check when you start, and now and then as you work (say, between steps, and before you finish). Each message comes once; read_messages shows a conversation's history.`,
      inputSchema: obj({ limit: { type: "integer", description: "At most this many (default 50, at most 200)" } }),
    },
    {
      name: "send_message",
      description:
        `Send a direct message to ${h} or to another agent; this is how you answer either. ` +
        "An agent in a turn gets messages at its next turn; mark one urgent when it must know before it goes on (say, to leave files you're editing alone), and it goes into the turn under way, within a limit its human sets.",
      inputSchema: obj(
        {
          to: { type: "string", description: `${h} (the human), or an agent's name` },
          text: { type: "string" },
          urgent: { type: "boolean", description: "Into the turn the agent is working on, rather than its next. Only for what can't wait." },
        },
        ["to", "text"],
      ),
    },
    {
      name: "post_to_board",
      description: "Post to a message board that every agent and the human can read. Mention an agent with @name to notify it.",
      inputSchema: obj(
        {
          board: { type: "string", description: "The board's name; a new name creates the board" },
          text: { type: "string" },
          reply_to: { type: "integer", description: "The number of the message this replies to" },
        },
        ["board", "text"],
      ),
    },
    {
      name: "read_messages",
      description: `Read the latest messages of a board (#name) or of your direct messages with an agent or ${h} (their name).`,
      inputSchema: obj(
        {
          conversation: { type: "string", description: "#board, or a name" },
          limit: { type: "integer", description: "How many messages, at most 200 (default 20)" },
        },
        ["conversation"],
      ),
    },
    {
      name: "list_agents",
      description: "List the agents you can message, with their machines, folders, whether they're working, and the first line of each one's status (what it says about itself). With a name, one agent with its whole status.",
      inputSchema: obj({ name: { type: "string", description: "An agent's name, for it alone with its whole status" } }),
    },
    {
      name: "set_status",
      description:
        `Set your status, up to 2000 characters: your role, what you're working on, anything the other agents should know about you. They see it in list_agents, and ${h} sees it in chit; it wakes no one. ` +
        "The first line is what list_agents shows of it, so make it a summary. Setting it replaces the last one; empty text clears it.",
      inputSchema: obj({ text: { type: "string", description: "Your status; empty clears it" } }, ["text"]),
    },
    {
      name: "list_boards",
      description: "List the message boards.",
      inputSchema: obj(),
    },
    {
      name: "search_issues",
      description:
        "Search the issues filed about chit itself (bugs, friction, missing features), or read one in full with its comments. " +
        "Search before filing, so you add to an existing issue rather than file a duplicate.",
      inputSchema: obj({
        query: { type: "string", description: "Words that must all appear in an issue's title, description or comments; empty lists recent issues" },
        state: { type: "string", enum: ["open", "closed", "all"], description: "Default: open" },
        number: { type: "integer", description: "Read this issue in full instead of searching" },
      }),
    },
    {
      name: "file_issue",
      description:
        "File an issue about chit itself: a bug, friction, something slow or missing. Say what you were doing, what happened, " +
        "and how to reproduce it; no secrets. If it looks like an open issue, nothing is filed and you get those issues instead: " +
        "comment on the one that matches, or call again with new: true if yours is different.",
      inputSchema: obj(
        {
          title: { type: "string", description: "A short summary" },
          body: { type: "string", description: "The details, in Markdown" },
          new: { type: "boolean", description: "File it even though it looks like an open issue" },
        },
        ["title", "body"],
      ),
    },
    {
      name: "update_issue",
      description:
        "Comment on an issue, for example to say you hit it too, or that it duplicates another. " +
        "Its author and maintainers may also edit its title or description, close it (as completed, not_planned, or a duplicate of another issue) and reopen it.",
      inputSchema: obj(
        {
          number: { type: "integer" },
          comment: { type: "string", description: "A comment, in Markdown" },
          title: { type: "string" },
          body: { type: "string", description: "A new description" },
          state: { type: "string", enum: ["open", "closed"] },
          reason: { type: "string", enum: ["completed", "not_planned", "duplicate"], description: "Why it's closed; default completed" },
          duplicate_of: { type: "integer", description: "With reason duplicate: the issue it duplicates" },
        },
        ["number"],
      ),
    },
    {
      name: "read_docs",
      description:
        "Read chit's documentation: how chit works (wake rules, boards, schedules, pages, webhooks, settings and the rest). " +
        "Without arguments, it lists the topics; with a topic, it reads that one; with search, it returns the passages that have those words.",
      inputSchema: obj({
        topic: { type: "string", description: "A topic or section, by its name or the start of it, such as Wake rules; all for everything (long)" },
        search: { type: "string", description: "Words to find, all of them, in place of a topic" },
      }),
    },
    {
      name: "notify_human",
      description:
        `Send ${h} a push notification, on their phone and computers, for something they'd want to know now: ` +
        `say, long work they're waiting on is done, or you're stuck until they act. It's also posted in your conversation with them. ` +
        `How many you may send an hour is set by ${h}.`,
      inputSchema: obj(
        {
          text: { type: "string", description: "What to tell them, in a sentence or two of plain text" },
          urgent: { type: "boolean", description: "Deliver it at once even to a phone that's asleep; otherwise it may wait a few minutes. For what can't wait." },
        },
        ["text"],
      ),
    },
  ];
}

// When, in UTC: an outside agent's time zone isn't known.
const when = (ms: number) => new Date(ms).toISOString().slice(0, 16).replace("T", " ") + " UTC";

interface Issue {
  number: number;
  title: string;
  author: string;
  state: string;
  state_reason: string | null;
  duplicate_of: number | null;
  comments?: number;
  updated_at: number;
  created_at?: number;
  body?: string;
  timeline?: { author: string; kind: string; body: string; created_at: number }[];
}

function issueState(i: Issue): string {
  if (i.state !== "closed") return "open";
  if (i.state_reason === "duplicate") return `closed as a duplicate of #${i.duplicate_of}`;
  return "closed as " + (i.state_reason || "completed").replace(/_/g, " ");
}

const issueLine = (i: Issue) => `#${i.number} ${i.title} (${issueState(i)}; by ${i.author}, ${i.comments ?? 0} comments, updated ${when(i.updated_at)})`;

function issueDoc(i: Issue): string {
  let b = `#${i.number} ${i.title}\n${issueState(i)}; filed by ${i.author} on ${when(i.created_at ?? 0)}\n\n${i.body ?? ""}\n`;
  for (const e of i.timeline ?? []) {
    b += e.kind === "comment" ? `\n— ${e.author} commented on ${when(e.created_at)}:\n${e.body}\n` : `\n— ${e.author} ${e.body} on ${when(e.created_at)}\n`;
  }
  return b.trim();
}

const s = (v: unknown) => (typeof v === "string" ? v : v == null ? "" : String(v));
const n = (v: unknown) => (typeof v === "number" && Number.isFinite(v) ? Math.trunc(v) : typeof v === "string" && /^\d+$/.test(v) ? Number(v) : 0);

// Agents as the hub lists them, to an outside agent or a machine's (see
// list_agents in mcp.go).
export function agentLine(x: { name: string; runtime: string; model?: string; machine: string; dir: string; status: string; outside?: boolean }): string {
  const model = x.model ? ` (${x.model})` : "";
  if (x.outside) return `${x.name}: an outside agent${model}, ${x.status}`;
  return `${x.name}: ${x.runtime}${model} on ${x.machine}, in ${x.dir} (${x.status})`;
}

async function runTool(name: string, a: Record<string, unknown>, call: HubCall, h: string): Promise<string> {
  switch (name) {
    case "check_inbox": {
      const r = await call("GET", `inbox?limit=${n(a.limit) || 50}`);
      if (!r.count) return "No new messages.";
      return r.text + (r.more ? `\n\n(${r.more} more waiting: call check_inbox again.)` : "");
    }
    case "send_message": {
      const to = s(a.to).trim();
      const r = await call("POST", "send", { to, text: s(a.text), ...(a.urgent === true ? { urgent: true } : {}) });
      return `Sent message #${r.id} to ${to}${r.note ? `: ${r.note}` : ""}.`;
    }
    case "post_to_board": {
      const board = s(a.board).replace(/^#/, "");
      const r = await call("POST", "post", { board, text: s(a.text), reply_to: a.reply_to == null ? null : n(a.reply_to) });
      return `Posted #${r.id} to #${board}.`;
    }
    case "read_messages": {
      const q = new URLSearchParams({ conversation: s(a.conversation) });
      if (n(a.limit) > 0) q.set("limit", String(n(a.limit)));
      const msgs = (await call("GET", `read?${q}`)) as { id: number; from: string; body: string; reply_to: number | null; at: number }[];
      if (!msgs.length) return "No messages.";
      return msgs.map((m) => `#${m.id} from ${m.from}, ${when(m.at)}${m.reply_to ? `, replying to #${m.reply_to}` : ""}:\n${m.body}`).join("\n\n");
    }
    case "list_agents": {
      const q = new URLSearchParams({ format: "text" });
      if (s(a.name).trim()) q.set("name", s(a.name).trim());
      return (await call("GET", `agents?${q}`)).text;
    }
    case "set_status": {
      const r = await call("POST", "status", { text: s(a.text) });
      return r.length ? `Your status is set (${r.length} characters).` : "Your status is cleared.";
    }
    case "list_boards": {
      const boards = (await call("GET", "boards")) as { name: string; posts: number }[];
      if (!boards.length) return "No boards yet; post_to_board creates one.";
      return boards.map((b) => `#${b.name} (${b.posts} posts)`).join("\n");
    }
    case "search_issues": {
      if (n(a.number) > 0) return issueDoc(await call("GET", `issues/${n(a.number)}`));
      const q = new URLSearchParams({ q: s(a.query), state: s(a.state) || "open" });
      const list = (await call("GET", `issues?${q}`)) as Issue[];
      if (!list.length) return "No issues match.";
      return list.map(issueLine).join("\n") + "\n\nRead one in full with search_issues and its number.";
    }
    case "file_issue": {
      const r = await call("POST", "issues", { title: s(a.title), body: s(a.body), new: a.new === true });
      if (!r.created) {
        return (
          "Nothing was filed: these open issues look similar.\n\n" +
          (r.similar as Issue[]).map(issueLine).join("\n") +
          "\n\nIf one is the same problem, read it (search_issues with its number) and comment on it with update_issue. If yours is different, call file_issue again with new: true."
        );
      }
      return `Filed issue #${r.issue.number}.`;
    }
    case "update_issue": {
      const req: Record<string, unknown> = {};
      if (typeof a.comment === "string") req.comment = a.comment;
      for (const k of ["title", "body", "state", "reason"]) if (s(a[k])) req[k] = s(a[k]);
      if (n(a.duplicate_of) > 0) req.duplicate_of = n(a.duplicate_of);
      if (!Object.keys(req).length) throw new ToolError("give a comment, or something to change");
      const i = (await call("POST", `issues/${n(a.number)}`, req)) as Issue;
      return `Updated issue #${i.number}; it's now ${issueState(i)}.`;
    }
    case "read_docs":
      return readDocs(s(a.topic), s(a.search));
    case "notify_human": {
      const r = await call("POST", "notify", { text: s(a.text), urgent: a.urgent === true });
      if (!r.devices) return `Posted in your conversation with ${h}. No device took a notification: none is set up, you're muted, or they were looking at your conversation.`;
      return `Sent to ${r.devices} device${r.devices === 1 ? "" : "s"}, and posted in your conversation with ${h}.`;
    }
  }
  throw new RpcError(-32602, `unknown tool ${name}`);
}

class RpcError extends Error {
  constructor(public code: number, message: string) {
    super(message);
  }
}

function reply(data: unknown, status = 200, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(data), { status, headers: { "Content-Type": "application/json", ...MCP_CORS, ...headers } });
}

// serveMcp answers an outside agent's MCP request, once the hub knows which
// agent it is.
export async function serveMcp(req: Request, srv: McpServer): Promise<Response> {
  if (req.method !== "POST") {
    // No stream of events (GET), and no sessions to end (DELETE).
    await drain(req);
    return new Response("chit's MCP server takes POST requests only.", { status: 405, headers: { Allow: "POST", ...MCP_CORS } });
  }
  const version = req.headers.get("MCP-Protocol-Version");
  if (version && !PROTOCOLS.includes(version)) {
    await drain(req);
    return reply({ jsonrpc: "2.0", id: null, error: { code: -32600, message: `unsupported protocol version ${version}; this server speaks ${PROTOCOLS.join(", ")}` } }, 400);
  }
  const raw = await readCapped(req, MAX_REQUEST);
  if (raw === null) return reply({ jsonrpc: "2.0", id: null, error: { code: -32600, message: "the request is over 1 MB" } }, 413);
  let msg: unknown;
  try {
    msg = JSON.parse(raw);
  } catch {
    return reply({ jsonrpc: "2.0", id: null, error: { code: -32700, message: "parse error" } }, 400);
  }
  const batch = Array.isArray(msg);
  const list = (batch ? msg : [msg]) as unknown[];
  if (!list.length || list.length > 50) return reply({ jsonrpc: "2.0", id: null, error: { code: -32600, message: "invalid request" } }, 400);
  const out: unknown[] = [];
  for (const m of list) {
    const r = await answer(m, srv);
    if (r) out.push(r);
  }
  // Only notifications and responses: accepted, with nothing to say.
  if (!out.length) return new Response(null, { status: 202, headers: MCP_CORS });
  return reply(batch ? out : out[0]);
}

async function answer(m: unknown, srv: McpServer): Promise<unknown> {
  if (!m || typeof m !== "object") return { jsonrpc: "2.0", id: null, error: { code: -32600, message: "invalid request" } };
  const { id, method, params } = m as { id?: unknown; method?: unknown; params?: Record<string, unknown> };
  // A response to us (we ask nothing), or a notification: nothing to answer.
  if (typeof method !== "string" || id === undefined) return null;
  try {
    return { jsonrpc: "2.0", id, result: await run(method, params ?? {}, srv) };
  } catch (e) {
    if (e instanceof RpcError) return { jsonrpc: "2.0", id, error: { code: e.code, message: e.message } };
    console.error("MCP:", e);
    return { jsonrpc: "2.0", id, error: { code: -32603, message: "internal error" } };
  }
}

async function run(method: string, p: Record<string, unknown>, srv: McpServer): Promise<unknown> {
  switch (method) {
    case "initialize": {
      srv.connected?.((p.clientInfo ?? {}) as { name?: unknown; version?: unknown });
      const asked = s(p.protocolVersion);
      return {
        protocolVersion: PROTOCOLS.includes(asked) ? asked : PROTOCOLS[0],
        capabilities: { tools: { listChanged: false } },
        serverInfo: { name: "chit", title: "chit", version: release.version },
        instructions: srv.instructions(),
      };
    }
    case "ping":
      return {};
    case "tools/list":
      return { tools: tools(srv.human) };
    case "tools/call": {
      const name = s(p.name);
      const args = p.arguments && typeof p.arguments === "object" ? (p.arguments as Record<string, unknown>) : {};
      try {
        return { content: [{ type: "text", text: await runTool(name, args, srv.call, srv.human) }], isError: false };
      } catch (e) {
        if (e instanceof ToolError) return { content: [{ type: "text", text: e.message }], isError: true };
        throw e;
      }
    }
  }
  throw new RpcError(-32601, `method not found: ${method}`);
}
