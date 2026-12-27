// read_docs for outside agents: chit's documentation, the README, read by
// topic, as chit mcp reads it for agents on machines (see docs.go, which
// this follows): its sections and subsections, and the topics in them (the
// bullets that start with a bold lead, such as "**Pages.**").
import readme from "../../README.md";
import release from "../../version.json";

interface DocTopic {
  title: string;
  level: number; // the heading's level, or 0 for a bullet topic
  parent: number; // the section it's in, or -1
  text: string;
  own: string[]; // its paragraphs outside its topics and subsections, for search
}

const MAX_SECTION = 8000; // the longest section returned whole
const MAX_SEARCH = 6000; // what a search returns, at most

const headingRe = /^(#{1,6})\s+(.+?)\s*#*\s*$/;
const bulletRe = /^- \*\*(.+?)\*\*/;

function parseDocs(src: string): DocTopic[] {
  const lines = src.replace(/\r\n/g, "\n").split("\n");
  type Mark = { kind: "h" | "b" | "p" | "c" | "-"; level: number; title: string };
  const marks: Mark[] = [];
  let fence = false;
  for (const l of lines) {
    const t = l.trim();
    let m: RegExpMatchArray | null;
    if (t.startsWith("```") || t.startsWith("~~~")) {
      fence = !fence;
      marks.push({ kind: "c", level: 0, title: "" });
    } else if (fence) marks.push({ kind: "c", level: 0, title: "" });
    else if (!t) marks.push({ kind: "-", level: 0, title: "" });
    else if ((m = l.match(headingRe))) marks.push({ kind: "h", level: m[1].length, title: m[2] });
    else if ((m = l.match(bulletRe))) marks.push({ kind: "b", level: 0, title: m[1].trim().replace(/[.:,]+$/, "") });
    else marks.push({ kind: "p", level: 0, title: "" });
  }
  const join = (from: number, to: number) => lines.slice(from, to).join("\n").replace(/^\n+|\n+$/g, "");
  const paragraphs = (idx: number[]) => {
    const out: string[] = [];
    let cur: string[] = [];
    const flush = () => {
      const s = cur.join("\n").replace(/^[\n ]+|[\n ]+$/g, "");
      if (s) out.push(s);
      cur = [];
    };
    for (const i of idx) {
      if (marks[i].kind === "-") flush();
      else cur.push(lines[i]);
    }
    flush();
    return out;
  };
  const topics: DocTopic[] = [];
  const stack: number[] = [];
  for (let i = 0; i < lines.length; i++) {
    const mk = marks[i];
    if (mk.kind === "h") {
      const lv = mk.level;
      while (stack.length && topics[stack[stack.length - 1]].level >= lv) stack.pop();
      const parent = stack.length ? stack[stack.length - 1] : -1;
      let end = i + 1;
      while (end < lines.length && !(marks[end].kind === "h" && (marks[end].level <= lv || lv === 1))) end++;
      const own: number[] = [];
      let inTopic = false;
      for (let j = i + 1; j < lines.length && marks[j].kind !== "h"; j++) {
        if (marks[j].kind === "b") inTopic = true;
        else if (marks[j].kind === "p" && !lines[j].startsWith(" ")) inTopic = false;
        if (!inTopic) own.push(j);
      }
      topics.push({ title: lv === 1 ? "Introduction" : mk.title, level: lv, parent, text: join(i, end), own: paragraphs(own) });
      stack.push(topics.length - 1);
    } else if (mk.kind === "b") {
      let end = i + 1;
      while (end < lines.length) {
        const k = marks[end].kind;
        if (k === "h" || k === "b" || (k === "p" && !lines[end].startsWith(" "))) break;
        end++;
      }
      const idx: number[] = [];
      for (let j = i; j < end; j++) idx.push(j);
      topics.push({ title: mk.title, level: 0, parent: stack.length ? stack[stack.length - 1] : -1, text: join(i, end), own: paragraphs(idx) });
    }
  }
  return topics;
}

let parsed: DocTopic[] | null = null;
const docs = () => (parsed ??= parseDocs(readme));

function norm(s: string): string {
  return s.toLowerCase().replace(/[`*]/g, "").split(/\s+/).filter(Boolean).join(" ").replace(/^[.:,;!?'"]+|[.:,;!?'"]+$/g, "");
}

function path(i: number): string {
  const d = docs();
  const parts: string[] = [];
  for (; i >= 0; i = d[i].parent) if (d[i].level !== 1) parts.unshift(d[i].title);
  return parts.length ? parts.join(" › ") : d[0].title;
}

export function readDocs(topic: string, search: string): string {
  topic = topic.trim();
  search = search.trim();
  if (search) return searchDocs(search);
  if (!topic) return contents();
  if (norm(topic) === "all") return readme;
  const q = norm(topic);
  const exact: number[] = [], prefix: number[] = [], within: number[] = [];
  docs().forEach((t, i) => {
    const n = norm(t.title);
    if (n === q || norm(path(i)) === q) exact.push(i);
    else if (n.startsWith(q)) prefix.push(i);
    else if (n.includes(q)) within.push(i);
  });
  for (const found of [exact, prefix, within]) {
    if (!found.length) continue;
    let out = topicText(found[0]);
    if (found.length > 1) out += `\n\n(Other topics match too: ${found.slice(1).map(path).join("; ")}.)`;
    return out;
  }
  return `No topic is called "${topic}". Searching for it instead:\n\n${searchDocs(topic)}`;
}

function topicText(i: number): string {
  const d = docs();
  const t = d[i];
  let head = "";
  if (t.level === 0) head = `(${path(i)})\n\n`;
  else if (t.parent >= 0 && d[t.parent].level !== 1) head = `(In ${path(t.parent)})\n\n`;
  if (t.level === 0 || t.text.length <= MAX_SECTION) return head + t.text;
  const subs = d.filter((x) => x.parent === i).map((x) => x.title);
  const own = t.own.join("\n\n");
  return head + (own ? own + "\n\n" : "") + `This section is long; read its topics one by one with read_docs: ${subs.join("; ")}.`;
}

function contents(): string {
  const d = docs();
  let b =
    `chit's documentation, for chit ${release.version}, by topic. It's written for the human, so "you" means them. ` +
    `Call read_docs with a topic (its name, or the start of it) to read it, or with search to find the passages that have some words; topic all is everything, which is long.\n\n`;
  d.forEach((t, i) => {
    if (t.level === 0) return;
    const indent = "  ".repeat(Math.max(t.level - 2, 0));
    b += indent + t.title + "\n";
    const subs: string[] = [];
    for (let j = i + 1; j < d.length && d[j].level === 0; j++) subs.push(d[j].title);
    if (subs.length) b += `${indent}  topics: ${subs.join(" · ")}\n`;
  });
  return b.trimEnd();
}

const words = (s: string) => s.toLowerCase().split(/[^\p{L}\p{N}_]+/u).filter(Boolean);
const STOP = new Set(
  "a an and are as at be by can do does for from has have how i if in into is it its me my no not of on or so that the then there this to was what when where which who why will with you your".split(" "),
);

function stem(w: string): string {
  for (const suf of ["ing", "ed", "es", "s"]) if (w.endsWith(suf) && w.length - suf.length >= 4) return w.slice(0, -suf.length);
  return w;
}

function matches(s: string, stems: string[]): boolean[] {
  const got = stems.map(() => false);
  for (const w of words(s)) stems.forEach((q, k) => {
    if (!got[k] && w.startsWith(q)) got[k] = true;
  });
  return got;
}

function searchDocs(query: string): string {
  const stems = [...new Set(words(query).filter((w) => !STOP.has(w) && w.length >= 2).map(stem))];
  if (!stems.length) return contents();
  const d = docs();
  const inTopic = d.map((t) => matches(t.title + "\n" + t.own.join("\n"), stems));
  const df = stems.map((_, k) => inTopic.filter((m) => m[k]).length);
  const weight = df.map((n) => (n ? Math.log(1 + d.length / n) : 0));
  const score = (got: boolean[]) => {
    let sc = 0;
    let all = true;
    got.forEach((ok, k) => (ok ? (sc += weight[k]) : (all = false)));
    return { sc, all };
  };
  const hits: { i: number; score: number; ps: string[] }[] = [];
  let anyAll = false;
  d.forEach((t, i) => {
    const { sc, all } = score(inTopic[i]);
    if (!sc) return;
    anyAll ||= all;
    const scores = t.own.map((p) => score(matches(p, stems)).sc);
    const best = Math.max(0, ...scores);
    hits.push({ i, score: sc + score(matches(t.title, stems)).sc / 2, ps: t.own.filter((_, j) => best === 0 || scores[j] >= best * 0.75) });
  });
  if (!hits.length) return `Nothing in chit's documentation matches "${query}". Call read_docs without arguments for its topics.`;
  hits.sort((a, b) => b.score - a.score);
  let b = anyAll ? "" : `(No topic has all of "${query}"; these match best.)\n\n`;
  const more: string[] = [];
  let shown = 0;
  for (const h of hits) {
    if (h.score < hits[0].score * 0.6) break;
    const part = `## ${path(h.i)}\n\n${h.ps.join("\n\n")}\n\n`;
    if (more.length || shown === 5 || (shown > 0 && b.length + part.length > MAX_SEARCH)) {
      more.push(path(h.i));
      continue;
    }
    b += part;
    shown++;
  }
  let out = b.trimEnd();
  if (more.length) out += `\n\n(Other topics that match: ${more.slice(0, 8).join("; ")}. Read them with read_docs and a topic.)`;
  return out;
}
