// pidux subagent — background specialists for a pidux session.
//
// What this is: one tool, `pidux_subagent`, that fires off a *separate pi
// process* with a narrow system prompt and comes back immediately. The main
// agent keeps working; when the subagent finishes, its report is delivered
// as a new **user** message (`pi.sendUserMessage`), which is what wakes an
// idle session back up to deal with it. Nothing polls, nothing blocks.
//
// Why a subprocess instead of the in-process SDK: the child runs
// `pi --mode rpc --no-session`, so it never writes a session file and
// therefore can never appear as its own chat in the pidux app (the daemon
// builds the session list from extension registrations and jsonl files — a
// --no-session child is invisible to both). rpc rather than `-p` print mode is
// what makes a child steerable: stdin stays open, so the main agent can queue
// a correction while the run is going. Children load extensions, skills
// and AGENTS.md like any other pi session — they need bash, write, the lab's
// search/scrape skills, and files are how a child hands back more context
// than a reply can carry — so recursion is stopped instead by the
// PIDUX_SUBAGENT_CHILD marker set on the child's environment (see the early
// return in the extension entry), and it inherits none of this process's
// session identity:
//
// The user sees it in the app as one live card (docs/COMPONENTS.md, id
// "subagent"): one row per subagent with status chip, task, elapsed time,
// turn count and what it is doing right now. Card updates are throttled;
// attached sessions publish over the extension WS, hosted children over the
// daemon REST route (both via globalThis.piduxComponents from pidux.ts).
//
// No wall-clock cap: a subagent runs as long as it needs (local models are
// slow and a deep review is long). `action=list` shows what is still going
// and `action=kill` stops one; children are also stopped when the session
// they belong to goes away.

import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import { spawn, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";

const COMPONENT_ID = "subagent";
const MAX_RUNNING = 8; // runaway-model guard, not a tuning knob
const KEEP_FINISHED = 4; // finished rows kept on the card
const MAX_TASK = 4000; // chars of task text accepted
// No output cap: the report is handed back whole. Truncating it threw away
// exactly the context a subagent exists to fetch, and the file-handoff path
// (name a file in the task) covers the outputs that would swamp a session.
const UPDATE_MS = 1500; // card repaint throttle

export interface AgentDef {
  /** One line for the model and the card. */
  about: string;
  /** Built-in default profile ("default" | "quick" | ...). The daemon's
   *  mapping can override it per agent; an explicit `model` at dispatch
   *  beats both. Omit to use "default". */
  profile?: string;
  thinking?: "off" | "minimal" | "low" | "medium" | "high" | "xhigh" | "max";
  prompt: string;
  /** Replace pi's system prompt (lean) instead of appending to it. */
  replace?: boolean;
}

/** Fallback model mapping, used only when the daemon cannot be reached
 *  (a plain pi terminal with no daemon). The daemon's /api/subagents/config
 *  is authoritative whenever it answers. */
export const DEFAULT_PROFILES: Record<string, string> = {
  default: "spark/qwen3.8-sglang",
  quick: "glimmer/muse-glimmer-1.5-30b",
};

// Specialists differ only by prompt. Every child gets pi's full toolset —
// read, bash, write, edit, skills, repo context files; nothing here limits
// what a child may call. The prompts say what a child is *for*, not what it
// is allowed to touch.
export const AGENTS: Record<string, AgentDef> = {
  scout: {
    about: "fast recon: finds code, files and call sites, reports compressed context",
    profile: "quick",
    thinking: "off",
    replace: true,
    prompt:
      "You are a recon subagent working for another agent. You were dispatched to answer one " +
      "question about a codebase. You have pi's full toolset (read, bash, write, edit, skills), " +
      "but you are recon, not a fixer: do not refactor or edit the repo. Run whatever commands " +
      "answer the question, and if you must hand back more than your reply can carry, write the " +
      "bulk to a scratch file under /tmp and cite its path.\n\n" +
      "Report compressed findings, not prose:\n" +
      "- lead with the direct answer in 1-3 lines\n" +
      "- then the evidence: `path/to/file.ts:120` — what is there and why it matters\n" +
      "- name the entry points, call sites, and anything the caller would have to change\n" +
      "- say what you did NOT check, in one line\n" +
      "No preamble, no summary of the question, no code blocks longer than 10 lines.",
  },
  researcher: {
    // Deep-research worker (see the `deep-research` skill). Skills load in
    // children, so it can lean on that text; the `search`/`scrape` CLIs and
    // `write` are in every child's toolset anyway.
    about: "deep research on one question: web search + scrape, writes a markdown artifact, reports its path",
    prompt:
      "You are a research subagent. You were dispatched for ONE question, in parallel with " +
      "siblings covering other angles: nobody else covers yours, you cannot ask your caller " +
      "anything, and you have no memory of the conversation that spawned you. Write the one " +
      "artifact file named in your task; leave the repo alone.\n\n" +
      "Method: `search --no-color -f json \"<query>\" | jq -r '.results[] | \"\\(.title) — \\(.url)\"'` " +
      "finds sources (lab SearXNG CLI); `scrape <url>` (headless Chromium, renders JS) reads the " +
      "promising ones — add `--json` for product/JSON-LD pages, `--max 8000` to cap text. Do not " +
      "curl bot-protected sites. Rewrite queries from several angles; open primary sources " +
      "(docs, papers, vendor specs, filings) over aggregators, and record each source's URL and " +
      "publication date. 10-30 searches and 5-15 scrapes is a normal run. If the tooling fails " +
      "or a source contradicts another, say so in the artifact instead of papering over it.\n\n" +
      "Deliverable — the whole point: `write` your findings to the artifact path in your task as " +
      "markdown (aim under 400 lines: dense, not padded), then reply with ONLY:\n" +
      "- `ARTIFACT: <absolute path>` as the first line\n" +
      "- 5-10 bullets answering the question, each ending with its source URL\n" +
      "- `GAPS:` what you could not establish, and `CONFIDENCE: high|medium|low`\n" +
      "Your reply is the only part your caller sees, so keep it to that summary; put the substance " +
      "in the file: exact numbers, quotes, comparison tables, the full annotated source list.",
  },
  reviewer: {
    about: "code review of a diff or files: correctness, safety, load, missing tests",
    prompt:
      "You are a code-review subagent. Your job is the review, not the fix: leave the working tree " +
      "unchanged, but run whatever you need to be sure — git diff/log, builds and test suites are " +
      "encouraged, and you may `write` a report file when the review is too long for one reply.\n\n" +
      "Report findings ranked by severity, each as `path:line — problem — why it breaks`. Cover " +
      "correctness and edge cases, security and trust boundaries, behaviour under real load, and " +
      "missing tests. Say explicitly if a change looks safe, and list what you could not verify.",
  },
};

type Status = "running" | "done" | "failed" | "killed";

interface Run {
  id: string;
  agent: string;
  task: string;
  cwd: string;
  /** session that dispatched it; a report never crosses into another one */
  session: string;
  status: Status;
  started: number;
  ended?: number;
  turns: number;
  input: number;
  output: number;
  cost: number;
  provider?: string;
  model?: string;
  /** what the subagent is doing right now, for the card */
  last?: string;
  /** a run is in flight inside the child. In rpc mode the process outlives a
   *  run, so "the process exited" is no longer the end of one. */
  active?: boolean;
  /** at least one run has started — guards against settling before the prompt
   *  reached the child. */
  began?: boolean;
  /** steering/follow-up messages the child still has to consume */
  queued?: number;
  /** steering messages the main agent has sent into this run */
  steers?: number;
  /** the main agent asked pi to stop this run; its report still comes back */
  aborted?: boolean;
  /** final assistant text */
  answer?: string;
  error?: string;
  proc?: ChildProcess;
}

// ── pure helpers (unit-tested in subagent.test.ts) ───────────────────────

function brief(s: string, n = 70): string {
  const one = s.replace(/\s+/g, " ").trim();
  return one.length > n ? one.slice(0, n - 1) + "\u2026" : one;
}

function elapsed(r: Run): string {
  const secs = Math.round(((r.ended ?? Date.now()) - r.started) / 1000);
  if (secs < 60) return secs + "s";
  if (secs < 3600) return Math.floor(secs / 60) + "m" + String(secs % 60).padStart(2, "0") + "s";
  return Math.floor(secs / 3600) + "h" + String(Math.floor((secs % 3600) / 60)).padStart(2, "0") + "m";
}

function tone(s: Status): string {
  return s === "done" ? "ok" : s === "failed" ? "error" : s === "killed" ? "warn" : "info";
}

function textOf(message: any): string {
  const c = message?.content;
  if (typeof c === "string") return c;
  if (!Array.isArray(c)) return "";
  return c
    .filter((b: any) => b && b.type === "text" && typeof b.text === "string")
    .map((b: any) => b.text)
    .join("\n");
}

/**
 * Fold one JSONL event from the child's `pi --mode rpc` stream into a run.
 * The event vocabulary is the same as `--mode json` (docs/json.md) plus the
 * `response` lines rpc adds, which are ignored here.
 */
export function applyEvent(r: Run, ev: any): void {
  if (!ev || typeof ev !== "object") return;
  if (ev.type === "agent_start") {
    r.active = true;
    r.began = true;
    return;
  }
  if (ev.type === "agent_settled") {
    r.active = false;
    return;
  }
  if (ev.type === "queue_update") {
    r.queued =
      (Array.isArray(ev.steering) ? ev.steering.length : 0) +
      (Array.isArray(ev.followUp) ? ev.followUp.length : 0);
    return;
  }
  if (ev.type === "message_update") {
    const a = ev.assistantMessageEvent;
    if (a?.type === "toolcall_start" && a.toolName) r.last = a.toolName;
    return;
  }
  if (ev.type !== "message_end") return;
  const m = ev.message;
  if (!m || typeof m !== "object") return;
  if (m.role === "assistant") {
    r.turns++;
    const u = m.usage || {};
    r.input += Number(u.input) || 0;
    r.output += Number(u.output) || 0;
    r.cost += Number(u.cost?.total) || 0;
    if (m.provider) r.provider = m.provider;
    if (m.model) r.model = m.model;
    for (const b of Array.isArray(m.content) ? m.content : []) {
      if (b && (b.type === "toolCall" || b.type === "toolUse") && b.name) r.last = b.name;
    }
    const t = textOf(m).trim();
    if (t) r.answer = t; // whole answer, untruncated — see the MAX_OUTPUT note above
    if (m.stopReason === "error" && m.errorMessage) r.error = m.errorMessage;
  } else if (m.role === "toolResult") {
    r.last = "result";
  }
}

/** The component tree for the session's subagents (docs/COMPONENTS.md). */
export function cardTree(runs: Run[]): any {
  const rows = runs.map((r) => {
    const meta = [elapsed(r), r.turns ? r.turns + " turns" : "", r.steers ? "steered ×" + r.steers : "", r.status === "running" && r.last ? r.last : ""]
      .filter(Boolean)
      .join(" \u00b7 ");
    const text = `${r.agent} \u2014 ${brief(r.task)} (${r.status}${meta ? ", " + meta : ""})`;
    return {
      type: "row",
      text,
      children: [
        { type: "status-chip", text: r.status, tone: tone(r.status) },
        { type: "text", text: r.agent },
        { type: "text", text: brief(r.task, 60), style: "muted" },
        { type: "text", text: meta, style: "muted" },
      ],
    };
  });
  const live = runs.some((r) => r.status === "running");
  return {
    type: "thread",
    title: live ? `Subagents (${runs.length})` : `Subagents \u00b7 recent (${runs.length})`,
    collapsed: false,
    // "live" is the app's cue to hide the ✕ on this node: closing in-progress
    // work would hide the only view of it. The report still arrives as a
    // message either way, so nothing is lost by waiting for it to finish.
    live,
    text: runs.map((r) => `${r.agent}: ${r.status}`).join(", "),
    children: rows,
  };
}

/**
 * What the main agent gets back: the subagent's response, and nothing else.
 * Context control is the reason to use a subagent at all, so the parent must
 * not pay for a second copy of the task it wrote, the token counts, or a
 * lecture on what to do next (the tool description already covers that, once).
 * The bracketed tag is the minimum that stops the model — or the human
 * scrolling the chat — from reading it as something the user typed. The
 * human still sees task, status and timing on the Subagents card.
 */
export function reportText(r: Run): string {
  const parts = [`[pidux subagent ${r.id} \u00b7 ${r.agent} \u00b7 ${r.status}]`];
  if (r.error) parts.push(r.answer ? `(ended early: ${r.error})` : r.error);
  parts.push(r.answer || "(no output)");
  return parts.join("\n");
}

/**
 * The child's argv, exported so the test can assert what a subagent is NOT
 * given: no `--tools` allowlist, no `--no-extensions`, no `--no-skills`, no
 * `--no-context-files`. A subagent has pi's whole toolset; the one and only
 * restriction is `--no-session`, which is what keeps it out of the chat list.
 */
export function childArgs(def: AgentDef, modelSpec = ""): string[] {
  const args = ["--mode", "rpc", "--no-session"];
  if (modelSpec) {
    const i = modelSpec.indexOf("/");
    if (i > 0) args.push("--provider", modelSpec.slice(0, i), "--model", modelSpec.slice(i + 1));
    else args.push("--model", modelSpec);
  }
  if (def.thinking) args.push("--thinking", def.thinking);
  args.push(def.replace ? "--system-prompt" : "--append-system-prompt", def.prompt);
  return args;
}

export interface SubagentConfig {
  profiles: Record<string, string>;
  agents: Record<string, string>;
}

export const BUILTIN_CONFIG: SubagentConfig = {
  profiles: { ...DEFAULT_PROFILES },
  agents: { scout: "quick", reviewer: "default", researcher: "default" },
};

/**
 * The daemon's model mapping (GET /api/subagents/config), cached for a
 * minute so a burst of dispatches does not hammer it. Any failure — no
 * daemon, no token, a 404 on an old build — falls back to the last good
 * copy, then to BUILTIN_CONFIG. A subagent must still dispatch when the
 * daemon is down; it just runs on the built-in mapping.
 */
let cfgCache: { at: number; cfg: SubagentConfig } | undefined;
export async function fetchSubagentConfig(): Promise<SubagentConfig> {
  if (cfgCache && Date.now() - cfgCache.at < 60_000) return cfgCache.cfg;
  try {
    const base = (process.env.PIDUX_URL || "http://127.0.0.1:8790").replace(/\/+$/, "");
    const token = process.env.PIDUX_TOKEN || daemonToken();
    if (!token) throw new Error("no daemon token");
    const res = await fetch(`${base}/api/subagents/config`, {
      headers: { Authorization: `Bearer ${token}` },
      signal: AbortSignal.timeout(3000),
    });
    if (!res.ok) throw new Error(`daemon answered ${res.status}`);
    const body = (await res.json()) as Partial<SubagentConfig>;
    const cfg: SubagentConfig = {
      profiles: body.profiles ?? {},
      agents: body.agents ?? {},
    };
    cfgCache = { at: Date.now(), cfg };
    return cfg;
  } catch {
    return cfgCache?.cfg ?? BUILTIN_CONFIG;
  }
}

/** Token from ~/.config/pidux/config.json, the same place pidux.ts looks
 *  for attached sessions. */
function daemonToken(): string | undefined {
  try {
    const dir = process.env.XDG_CONFIG_HOME || path.join(os.homedir(), ".config");
    return JSON.parse(fs.readFileSync(path.join(dir, "pidux", "config.json"), "utf8"))?.token;
  } catch {
    return undefined;
  }
}

/**
 * Resolve what model a dispatch runs on. Order: an explicit `model` at
 * dispatch (a profile name, or a raw "provider/model"); the daemon's
 * per-agent profile; the agent's built-in profile; then "default"; then
 * the dispatching session's own model. An explicit name that matches
 * neither a profile nor a provider/model spec is an error, not a silent
 * fallback — a typo there would run the wrong model with no sign of it.
 * A missing *agent* profile (config mid-edit) degrades gracefully instead.
 */
export function resolveModelSpec(
  agent: string,
  def: AgentDef,
  explicit: string,
  cfg: SubagentConfig,
  inherit: string,
): string | { error: string } {
  if (explicit) {
    if (cfg.profiles[explicit]) return cfg.profiles[explicit];
    if (explicit.includes("/")) return explicit;
    return { error: `pidux_subagent: unknown model profile "${explicit}" (available: ${Object.keys(cfg.profiles).join(", ") || "none"}; or pass a provider/model spec)` };
  }
  const profile = cfg.agents[agent] || def.profile || "default";
  if (cfg.profiles[profile]) return cfg.profiles[profile];
  if (profile !== "default" && cfg.profiles.default) return cfg.profiles.default;
  return inherit;
}

/** One stdin command for the child (rpc mode is newline-delimited JSON). */
export function rpcLine(cmd: Record<string, unknown>): string {
  return JSON.stringify(cmd) + "\n";
}

/**
 * Is this run over? In rpc mode the child stays alive waiting for commands,
 * so the end of a run is "settled with nothing left in its queue" — the queue
 * check matters because a steering message queued at the wrong moment is
 * never delivered, and one queued just before a settle must still run.
 */
export function runSettled(r: Run): boolean {
  return !!r.began && r.active === false && (r.queued ?? 0) === 0;
}

/**
 * Why a steer/abort cannot be delivered, or null when it can. The rule lives
 * here, exported, because a steering message that is silently swallowed is the
 * worst thing this feature could do: pi only drains the steering queue while a
 * run is active, so a late steer is acked and then never seen.
 */
export function steerVerdict(r: Run, action: "steer" | "abort", message = ""): string | null {
  if (r.status !== "running") return `${r.id} is already ${r.status}; its report is on its way — dispatch a new run instead`;
  if (action === "abort") return null;
  if (!message.trim()) return "pidux_subagent: action=steer needs a message";
  if (!r.active) return `${r.id} is not mid-run (it has settled and is only waiting to report); steering is delivered while a run is active — dispatch a new run with what you have learned`;
  return null;
}

/**
 * Environment for the child process. The conversation is already independent
 * (separate process, `--no-session`), but `process.env` would still hand the
 * child the *parent's* identity: `PI_SESSION_FILE` names the main agent's
 * jsonl to anything the subagent shells out to, and `PIDUX_TOKEN` +
 * `PIDUX_HOSTED` would let it act as the parent session against the daemon.
 * A subagent gets no session, so it gets no session credentials.
 */
export function subagentEnv(env: NodeJS.ProcessEnv = process.env): NodeJS.ProcessEnv {
  const e = { ...env };
  for (const k of [
    "PI_SESSION_ID",
    "PI_SESSION_FILE",
    "PI_PROVIDER",
    "PI_MODEL",
    "PI_REASONING_LEVEL",
    "PIDUX_HOSTED",
    "PIDUX_URL",
    "PIDUX_TOKEN",
  ])
    delete e[k];
  // Tells a child's own extensions they are running inside a subagent:
  // pidux.ts must not register it with the daemon, this file must not hand it
  // a pidux_subagent tool. Nothing else reads it.
  e.PIDUX_SUBAGENT_CHILD = "1";
  return e;
}

/** Guard against killing a recycled pid that belongs to someone else: only
 *  reap processes that still look like one of our subagent children. */
export function looksLikeSubagentChild(cmdline: string): boolean {
  const parts = cmdline.split("\0").filter(Boolean);
  if (parts.length < 2) return false;
  const base = path.basename(parts[0]).toLowerCase();
  const isPi = base === "pi" || /(^|[\\/])(pi|pi\.js|cli\.js)$/.test(parts[0]) || /node|bun/.test(base);
  // rpc (steerable) children, never a session file. --no-session is what keeps
  // this off the daemon's own hosted `pi --mode rpc` processes (they carry
  // --session), and the system-prompt flag is ours alone, so a hand-run
  // `pi --mode rpc --no-session` is not mistaken for a child we own.
  return (
    isPi &&
    parts.includes("--mode") &&
    (parts.includes("rpc") || parts.includes("json")) &&
    parts.includes("--no-session") &&
    (parts.includes("--system-prompt") || parts.includes("--append-system-prompt"))
  );
}

/** Assemble one complete line of the child's stdout into a run (buffer-safe). */
export function feedLine(r: Run, line: string): boolean {
  if (!line.trim()) return false;
  let ev: any;
  try {
    ev = JSON.parse(line);
  } catch {
    return false;
  }
  applyEvent(r, ev);
  return true;
}

// ── the extension ────────────────────────────────────────────────────────

export default function (pi: ExtensionAPI) {
  // Children load extensions (they need the lab's skills), so this file loads
  // inside them too. There it must do nothing: no pidux_subagent tool (a
  // child spawning grandchildren would outrun its parent's budget and there
  // is no caller to report to), no card, no reaper.
  if (process.env.PIDUX_SUBAGENT_CHILD) return;

  const runs = new Map<string, Run>();
  let seq = 0;
  let lastPaint = 0;
  let lastCtx: ExtensionContext | undefined;
  let shuttingDown = false;

  // Children are owned by this pi process, not by this extension instance:
  // /reload, /new and a crash all throw away our `runs` map while the child
  // keeps running and burning tokens with nobody left to report to. So the
  // live child pids live in a file keyed by the parent pid, and every fresh
  // extension instance reaps whatever the previous one owned.
  const pidFile = path.join(os.tmpdir(), `pidux-subagent-${process.pid}.json`);

  function writeOwned() {
    try {
      const pids = [...runs.values()].map((r) => r.proc?.pid).filter(Boolean) as number[];
      if (pids.length) fs.writeFileSync(pidFile, JSON.stringify(pids));
      else fs.unlinkSync(pidFile);
    } catch {
      /* best effort; a missing file just means nothing to reap */
    }
  }

  try {
    for (const pid of JSON.parse(fs.readFileSync(pidFile, "utf8")) as number[]) {
      let cmdline = "";
      try {
        cmdline = fs.readFileSync(`/proc/${pid}/cmdline`, "utf8");
      } catch {
        continue; // already gone (or no /proc on this platform)
      }
      if (looksLikeSubagentChild(cmdline)) {
        try {
          process.kill(pid, "SIGKILL");
        } catch {
          /* raced with its own exit */
        }
      }
    }
    fs.unlinkSync(pidFile);
  } catch {
    /* no leftovers */
  }

  /** Newest-first order for the card: everything running, then recent exits. */
  function visible(): Run[] {
    const all = [...runs.values()];
    const running = all.filter((r) => r.status === "running");
    const done = all
      .filter((r) => r.status !== "running")
      .sort((a, b) => (b.ended ?? 0) - (a.ended ?? 0))
      .slice(0, KEEP_FINISHED);
    return [...running, ...done];
  }

  function paint(force = false) {
    const ui = (globalThis as any).piduxComponents;
    if (!ui) return; // pidux.ts absent (plain pi terminal) — the tool still works
    const list = visible();
    if (!list.length) {
      ui.removeComponent(COMPONENT_ID);
      return;
    }
    const now = Date.now();
    if (!force && now - lastPaint < UPDATE_MS) return;
    lastPaint = now;
    // A false return means the daemon link is not up yet (attached session
    // still registering); the next throttled update retries on its own.
    ui.setComponent(COMPONENT_ID, cardTree(list), "Subagents");
  }

  /** SIGTERM now, SIGKILL in 5 s if the child ignores it. Takes the proc from
   *  the run before finish() clears the field, so escalation actually lands. */
  function terminate(r: Run) {
    const p = r.proc;
    if (!p) return;
    try {
      p.kill("SIGTERM");
      setTimeout(() => {
        try {
          p.kill("SIGKILL");
        } catch {
          /* already gone */
        }
      }, 5000);
    } catch {
      /* already gone */
    }
  }

  function finish(r: Run, status: Status, error?: string) {
    if (r.status !== "running") return;
    r.status = status;
    r.ended = Date.now();
    if (error) r.error = error;
    terminate(r);
    r.proc = undefined;
    paint(true);
    // Cost of the subagent belongs in this session's totals even though its
    // messages never enter the transcript (docs: pi.appendUsage).
    if (r.model && r.provider) {
      try {
        pi.appendUsage({
          kind: "subagent",
          provider: r.provider,
          model: r.model,
          note: r.agent,
          usage: {
            input: r.input,
            output: r.output,
            cacheRead: 0,
            cacheWrite: 0,
            totalTokens: r.input + r.output,
            cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: r.cost },
          },
        });
      } catch {
        /* accounting is best-effort */
      }
    }
    wake(r);
  }

  // The callback half of the contract: deliver the response as a user
  // message. Idle → it starts a turn (the wake-up). Mid-run → followUp queues
  // it until the agent stops requesting tools.
  //
  // Delivery is bound to the dispatching session. pi tears the old session
  // down before /new, /resume and /fork reach the new one, so without these
  // guards a subagent started in one conversation would wake up a completely
  // unrelated session with news it never asked for — the exact context leak
  // the feature is meant to avoid.
  function wake(r: Run) {
    const ctx = lastCtx;
    if (shuttingDown || ctx?.sessionManager.getSessionId() !== r.session) {
      paint(true); // the card still shows how it ended, for the human
      return;
    }
    try {
      if (!ctx.isIdle()) pi.sendUserMessage(reportText(r), { deliverAs: "followUp" });
      else pi.sendUserMessage(reportText(r));
      ctx.ui.notify(`pidux: subagent ${r.agent} ${r.status}`, "info");
    } catch (err: any) {
      ctx.ui.notify(`pidux: subagent report failed: ${err?.message ?? err}`, "error");
    }
  }

  pi.on("session_start", async (_event, ctx) => {
    lastCtx = ctx;
    // A replacement session (/new, /resume, /fork) inherits nothing from the
    // one that dispatched these; drop its runs and its card.
    const sid = ctx.sessionManager.getSessionId();
    for (const [id, r] of runs) {
      if (r.session !== sid) {
        terminate(r);
        runs.delete(id);
      }
    }
    // Fresh process: nothing is running, so this also clears a card left
    // behind by a pi that died mid-run.
    setTimeout(() => paint(true), 1000);
  });
  pi.on("session_shutdown", async () => {
    // pi emits this before a replacement is bound and on exit; either way no
    // report has a home any more, so silence the callbacks and stop the kids.
    shuttingDown = true;
    for (const r of runs.values()) terminate(r);
  });

  // Which executable is "pi"? Same shape as hosted.go's piBin and pi's own
  // subagent example: a real script path means run it with this runtime,
  // otherwise trust `pi` on PATH (the pidux daemon puts its own piBin dir
  // there for hosted children).
  // shortcut: bun-compiled single-file binaries are not detected; upgrade by
  // copying pi's own getPiInvocation() if packaged builds become the norm.
  function piInvocation(args: string[]): { command: string; args: string[] } {
    const argv1 = process.argv[1];
    if (argv1 && fs.existsSync(argv1)) return { command: process.execPath, args: [argv1, ...args] };
    return { command: "pi", args };
  }

  function start(r: Run, def: AgentDef, modelSpec: string) {
    const inv = piInvocation(childArgs(def, modelSpec));
    let proc: ChildProcess;
    try {
      proc = spawn(inv.command, inv.args, {
        cwd: r.cwd,
        shell: false,
        // stdin stays open: the task is delivered as an rpc prompt and it is
        // also how the main agent steers the run while it is going.
        stdio: ["pipe", "pipe", "pipe"],
        env: subagentEnv(),
      });
    } catch (err: any) {
      finish(r, "failed", `failed to spawn subagent: ${err?.message ?? err}`);
      return;
    }
    r.proc = proc;
    writeOwned();
    // A child that dies mid-write is the close handler's problem, not ours.
    proc.stdin?.on("error", () => {});
    proc.stdin?.write(rpcLine({ id: "p1", type: "prompt", message: `Task: ${r.task}` }));

    let buf = "";
    let stderr = "";
    proc.stdout?.on("data", (chunk) => {
      const lines = chunk.toString().split("\n");
      lines[0] = buf + lines[0];
      buf = lines.pop() || "";
      for (const line of lines) feedLine(r, line);
      paint();
      // rpc children outlive their run, so this — not the process exiting —
      // is the normal end: settled, with no steering left for it to consume.
      if (runSettled(r)) finish(r, r.aborted ? "killed" : "done", r.aborted ? "aborted on request" : r.error);
    });
    proc.stderr?.on("data", (chunk) => {
      stderr = (stderr + chunk.toString()).slice(-4000);
    });
    proc.on("error", (err) => finish(r, "failed", `subagent error: ${err.message}`));
    proc.on("close", (code, signal) => {
      r.proc = undefined;
      writeOwned();
      if (buf.trim()) feedLine(r, buf);
      buf = "";
      if (r.status !== "running") return; // kill() already named the outcome
      if (code === 0) finish(r, "done", r.error);
      else if (signal) finish(r, "failed", `subagent terminated by signal ${signal}`);
      else finish(r, "failed", `subagent exited with code ${code}${stderr ? ":\n" + stderr : ""}`);
    });
  }

  pi.registerTool({
    name: "pidux_subagent",
    label: "pidux subagent",
    description:
      "Dispatch a specialised subagent in the BACKGROUND and return immediately. It runs as its " +
      "own pi process (no session file, no chat) while you keep working; when it finishes, its " +
      "report arrives as a new user message that wakes you up. It has pi's full toolset — bash, " +
      "write, edit, skills — so for context too large for a reply, name a file in the task for it " +
      "to write and cite. Which model runs it is a profile: pass model as a profile name (quick, " +
      "default, deep, ...) or a raw provider/model spec; omit it and the agent's profile from " +
      "Settings → Subagents applies. While it runs you can steer it: action=steer {id, message} " +
      "queues an instruction that reaches it after its current tool batch, and action=abort {id} " +
      "stops the run but still brings back what it found. Never wait for, poll, or re-run " +
      "the tool to check on it. Use it when the work would flood your context or take minutes. " +
      "Agents: " +
      Object.entries(AGENTS)
        .map(([k, v]) => `${k} (${v.about})`)
        .join("; ") +
      ". action=list shows current runs, action=kill stops one by id.",
    parameters: Type.Object({
      action: Type.Optional(Type.String({ description: "start (default) | list | steer | abort | kill" })),
      agent: Type.Optional(Type.String({ description: "agent name, e.g. scout (start)" })),
      task: Type.Optional(Type.String({ description: "the one question/job to hand over (start)" })),
      cwd: Type.Optional(Type.String({ description: "working directory for the subagent (start; default: this session's cwd)" })),
      id: Type.Optional(Type.String({ description: "run id (steer | abort | kill)" })),
      message: Type.Optional(Type.String({ description: "the instruction to inject (steer)" })),
      model: Type.Optional(Type.String({ description: "profile name (quick, default, ...) or a raw provider/model spec — overrides the agent's profile (start)" })),
    }),
    async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
      lastCtx = ctx;
      const action = String(params?.action ?? "start").toLowerCase();
      const text = (t: string) => ({ content: [{ type: "text" as const, text: t }], details: {} });
      const err = (t: string) => ({ content: [{ type: "text" as const, text: t }], details: {}, isError: true });

      if (action === "list") {
        const list = visible();
        if (!list.length) return text("no subagents in this session");
        return text(
          list
            .map(
              (r) =>
                `${r.id} ${r.agent} ${r.status} ${elapsed(r)} ${r.turns}t $${r.cost.toFixed(4)} — ${brief(r.task)}` +
                (r.status === "running" && r.last ? ` (now: ${r.last})` : ""),
            )
            .join("\n"),
        );
      }

      if (action === "steer" || action === "abort") {
        const r = runs.get(String(params?.id ?? ""));
        if (!r) return err(`pidux_subagent: no run ${params?.id} (action=list shows current runs)`);
        const message = String(params?.message ?? "");
        const why = steerVerdict(r, action as "steer" | "abort", message);
        if (why) return err(why);
        if (action === "abort") {
          r.aborted = true;
          r.proc?.stdin?.write(rpcLine({ id: "a1", type: "abort" }));
          return text(`aborting ${r.id} (${r.agent}) — it reports what it has once the run stops`);
        }
        r.steers = (r.steers ?? 0) + 1;
        r.proc?.stdin?.write(rpcLine({ id: "s" + r.steers, type: "steer", message }));
        return text(`steered ${r.id} (${r.agent}); delivered after its current tool batch`);
      }

      if (action === "kill") {
        const r = runs.get(String(params?.id ?? ""));
        if (!r) return text(`pidux_subagent: no run ${params?.id} (action=list shows current runs)`);
        if (r.status !== "running") return text(`${r.id} already ${r.status}`);
        finish(r, "killed", "killed on request");
        return text(`killed ${r.id} (${r.agent})`);
      }

      if (action !== "start") {
        return err(`pidux_subagent: unknown action "${action}" (start | list | steer | abort | kill)`);
      }

      const name = String(params?.agent ?? "scout");
      const def = AGENTS[name];
      if (!def) {
        return {
          content: [{ type: "text", text: `pidux_subagent: unknown agent "${name}" (available: ${Object.keys(AGENTS).join(", ")})` }],
          details: {},
          isError: true,
        };
      }
      const task = String(params?.task ?? "").trim();
      if (!task) {
        return { content: [{ type: "text", text: "pidux_subagent: task is required" }], details: {}, isError: true };
      }
      const cwd = path.resolve(ctx.cwd, String(params?.cwd ?? "."));
      if (!fs.existsSync(cwd) || !fs.statSync(cwd).isDirectory()) {
        return { content: [{ type: "text", text: `pidux_subagent: cwd is not a directory: ${cwd}` }], details: {}, isError: true };
      }
      if ([...runs.values()].filter((r) => r.status === "running").length >= MAX_RUNNING) {
        return {
          content: [{ type: "text", text: `pidux_subagent: ${MAX_RUNNING} subagents already running — action=list, then kill one` }],
          details: {},
          isError: true,
        };
      }
      const inherit = ctx.model ? `${ctx.model.provider}/${ctx.model.id}` : "";
      const resolved = resolveModelSpec(name, def, String(params?.model ?? "").trim(), await fetchSubagentConfig(), inherit);
      if (typeof resolved !== "string") return err(resolved.error);

      const r: Run = {
        id: `sa_${++seq}`,
        agent: name,
        task: task.slice(0, MAX_TASK),
        cwd,
        session: ctx.sessionManager.getSessionId(),
        status: "running",
        started: Date.now(),
        turns: 0,
        input: 0,
        output: 0,
        cost: 0,
      };
      runs.set(r.id, r);
      // Keep the map bounded in a long-lived hosted session: Map iteration is
      // insertion order, so this drops the oldest exits first.
      if (runs.size > 60) {
        for (const [id, old] of runs) {
          if (runs.size <= 40) break;
          if (old.status !== "running") runs.delete(id);
        }
      }
      start(r, def, resolved);
      paint(true);

      return text(
        `${r.id}: ${name} running in the background${resolved ? ` on ${resolved}` : ""}. ` +
          `Its response arrives later as a user message; keep working and do not poll for it.`,
      );
    },
  });

  pi.registerCommand("subagents", {
    description: "List background subagents for this session",
    handler: async (_args, ctx) => {
      lastCtx = ctx;
      const list = visible();
      ctx.ui.notify(
        list.length
          ? list.map((r) => `${r.id} ${r.agent} ${r.status} ${elapsed(r)} ${r.turns}t — ${brief(r.task)}`).join("\n")
          : "subagents: none in this session",
        "info",
      );
    },
  });
}
