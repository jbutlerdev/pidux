/**
 * pidux — pi extension that attaches an interactive (TUI) pi session to the
 * pidux daemon so remote clients (web, Android, …) can watch it live and
 * inject prompts that appear immediately in this terminal.
 *
 * Daemon discovery:
 *   PIDUX_URL   base url, default http://127.0.0.1:8790
 *   PIDUX_TOKEN token; default read from ~/.config/pidux/config.json
 *
 * Hosted sessions (children spawned by the daemon in RPC mode) opt out via
 * PIDUX_HOSTED=1; they are driven through the RPC pipe instead.
 */
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";

const RECONNECT_MS = 2000;

/** Plain-data projection of a pi Model for the wire (picker only needs these). */
function stripModel(m: any): Record<string, unknown> {
  return {
    id: m.id,
    name: m.name,
    provider: m.provider,
    api: m.api,
    reasoning: m.reasoning,
    input: m.input,
    contextWindow: m.contextWindow,
    maxTokens: m.maxTokens,
    cost: m.cost,
  };
}

function readToken(): string | undefined {
  if (process.env.PIDUX_TOKEN) return process.env.PIDUX_TOKEN;
  try {
    const dir = process.env.XDG_CONFIG_HOME || path.join(os.homedir(), ".config");
    const cfg = JSON.parse(fs.readFileSync(path.join(dir, "pidux", "config.json"), "utf8"));
    return cfg.token;
  } catch {
    return undefined;
  }
}

export default function (pi: ExtensionAPI) {
  // A pidux_subagent child runs bare, exactly like subagent.ts already does for
  // itself. Left to run, this extension publishes the child's turns to the
  // daemon (over the hub socket, or by POST when it inherited PIDUX_HOSTED=1)
  // and the daemon dutifully creates a session for what is really a few minutes
  // of someone else's tool call — that is how phantom chats appear in Mission
  // Control. It must also register no commands and no tools: a subagent's whole
  // job is to do the work it was handed and exit.
  if (process.env.PIDUX_SUBAGENT_CHILD) return;
  // Shared turn-state for both modes: pi cannot reload while the agent is
  // running (docs, ctx.reload), so /reload fails fast with a clear hint
  // instead of silently no-opping. agent_settled (not agent_end) is the
  // true idle signal — agent_end can still be followed by retries.
  let agentRunning = false;
  pi.on("agent_start", async () => { agentRunning = true; });
  pi.on("agent_settled", async () => { agentRunning = false; });

  // /reload: re-discovers extensions, skills, prompts, and themes so new
  // skills dropped into the user (~/.agents/skills) or project
  // (.agents/skills) folders reach RUNNING sessions without a daemon
  // restart or a fresh session. Registered as an extension command, so it
  // appears in pidux's slash palette for hosted AND attached sessions via
  // get_commands (pi stays the source of truth) and executes over the
  // normal prompt path in both modes. ctx.reload() is pi's own /reload
  // flow; per docs it is terminal for this handler — the running frame
  // continues pre-reload, so nothing may touch state after awaiting it.
  pi.registerCommand("reload", {
    description: "Re-discover skills, extensions, prompts, and themes",
    handler: async (_args, ctx) => {
      if (agentRunning) {
        ctx.ui.notify("pidux: agent is running — wait for it to settle, then /reload", "warning");
        return;
      }
      await ctx.reload();
      return;
    },
  });

  // goalCall routes /goal traffic: attached sessions ride the extension WS
  // (wsRequest); hosted children — which never open the WS — call the
  // daemon REST API with the same-user token. Both talk to the same store.
  async function goalCall(ctx: ExtensionContext, extra: Record<string, unknown>): Promise<any> {
    if (process.env.PIDUX_HOSTED === "1") return goalRest(ctx, extra);
    return wsRequest(ctx, "goal", extra);
  }

  async function goalRest(ctx: ExtensionContext, extra: Record<string, unknown>): Promise<any> {
    const base = (process.env.PIDUX_URL || "http://127.0.0.1:8790").replace(/\/+$/, "");
    const sid = ctx.sessionManager.getSessionId();
    const tok = readToken();
    const action = String(extra.action ?? "");
    let method = "GET";
    let path = "/goals";
    let body: Record<string, unknown> | undefined;
    switch (action) {
      case "add": method = "POST"; body = { text: String(extra.text ?? "") }; break;
      case "toggle":
        method = "POST"; path = "/goals/toggle";
        body = { id: Number(extra.value) };
        if (extra.note) body.note = String(extra.note);
        break;
      case "rm": method = "POST"; path = "/goals/remove"; body = { id: Number(extra.value) }; break;
      case "clear": method = "POST"; path = "/goals/clear"; body = {}; break;
    }
    const f = (globalThis as any).fetch;
    if (!f) return { error: "fetch unavailable in this pi runtime" };
    try {
      const r = await f(base + "/api/sessions/" + encodeURIComponent(sid) + path, {
        method,
        headers: { "content-type": "application/json", authorization: "Bearer " + (tok ?? "") },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      const j: any = await r.json().catch(() => ({}));
      if (!r.ok) return { error: j?.error || `http ${r.status}` };
      // normalize the add response to the WS shape ({goal}) so the command
      // handler reads one shape regardless of transport
      return action === "add" ? { goal: j } : j;
    } catch (e: any) {
      return { error: e?.message ?? String(e) };
    }
  }

  // /goal — the session's live checklist, rendered as a component card in
  // the pidux app (consumer #2 of docs/COMPONENTS.md). State lives in the
  // daemon (sqlite), so it survives restarts and both the app (checkbox
  // buttons) and this command drive the same list. Works in attached AND
  // hosted sessions: attached rides the extension WS, hosted children call
  // the daemon REST directly (same-user token discovery).
  //   /goal add <text> | list | done <n> | rm <n> | clear
  pi.registerCommand("goal", {
    description: "Session checklist — add <text> · list · done <n> · rm <n> · clear",
    handler: async (args, ctx) => {
      const say = (m: string, kind: "info" | "error" = "info") => ctx.ui.notify(m, kind);
      const rest = String(args ?? "").trim();
      const [action, ...tail] = rest.length ? rest.split(/\s+/) : ["list"];
      const argStr = tail.join(" ").trim();
      const goalHelp =
        "goal — durable checklist for this session (shown as a card in the pidux app)\n" +
        "  /goal add <text>      track something you're working toward\n" +
        "  /goal list            numbered list (done items sink)\n" +
        "  /goal done <n>        mark #n done/undone (optional note: /goal done <n> <note>)\n" +
        "  /goal rm <n>          drop entry #n\n" +
        "  /goal clear           wipe the list";
      try {
        if (action === "add") {
          if (!argStr) return say("usage: /goal add <text>", "error");
          const r = await goalCall(ctx, { action: "add", text: argStr });
          say(r.error ? `goal: ${r.error}` : `goal: added "${r.goal.text}"`, r.error ? "error" : "info");
        } else if (action === "list") {
          const r = await goalCall(ctx, { action: "list" });
          if (r.error) return say(`goal: ${r.error}`, "error");
          const gs: any[] = r.goals || [];
          if (!gs.length) return say("goal: nothing tracked yet.\n" + goalHelp, "error");
          say(`goals:\n${gs.map((g, i) => `${i + 1}. ${g.done ? "\u2611" : "\u2610"} ${g.text}${g.note ? ` (${g.note})` : ""}`).join("\n")}\n\n(subcommands: add · done <n> · rm <n> · clear)`);
        } else if (action === "done" || action === "toggle" || action === "rm") {
          const n = parseInt(argStr, 10);
          if (!n) return say(`usage: /goal ${action} <n>  (see /goal list)`, "error");
          const ls = await goalCall(ctx, { action: "list" });
          const g = (ls.goals || [])[n - 1];
          if (!g) return say(`goal: no entry #${n}`, "error");
          const note = argStr.replace(/^\d+\s*/, "").trim();
          const r = await goalCall(ctx, {
            action: action === "done" ? "toggle" : action,
            value: String(g.id),
            ...(action === "done" && note ? { note } : {}),
          });
          say(r.error ? `goal: ${r.error}`
            : `goal: ${action === "rm" ? "removed" : g.done ? "reopened" : "done"} "${g.text}"`,
            r.error ? "error" : "info");
        } else if (action === "clear") {
          const r = await goalCall(ctx, { action: "clear" });
          say(r.error ? `goal: ${r.error}` : `goal: cleared (${r.removed} entries)`, r.error ? "error" : "info");
        } else {
          say("usage: /goal add <text>  ·  list  ·  done <n>  ·  rm <n>  ·  clear", "error");
        }
      } catch (err: any) {
        say(`goal: ${err?.message ?? err}`, "error");
      }
    },
  });

  // ── goals, for the model ─────────────────────────────────────────────
  // Without these two hooks the checklist is human-only decoration: the
  // agent could neither see the goals nor keep them current. The tool
  // gives the model write access (it updates the card the user watches);
  // before_agent_start injects a status message whenever the list has
  // CHANGED since the last injection — quiet otherwise, so it never
  // bloats a stable conversation.

  const goalInjectSig = new Map<string, string>();

  pi.registerTool({
    name: "pidux_goal",
    label: "pidux goal",
    description:
      "Read or update this session's pidux goal checklist (the user sees it live in the pidux app). " +
      "Use it when the user states something worth tracking (add), when you complete a tracked goal (done), " +
      "or when one becomes irrelevant (rm). n is the 1-based number from action=list ordering.",
    parameters: Type.Object({
      action: Type.String({ description: "list | add | done | rm | clear" }),
      n: Type.Optional(Type.Number({ description: "1-based entry number (done/rm)" })),
      text: Type.Optional(Type.String({ description: "goal text (add)" })),
      note: Type.Optional(Type.String({ description: "completion note (done)" })),
    }),
    async execute(_toolCallId: string, params: any, _signal: any, _onUpdate: any, ctx: any) {
      const action = String(params?.action ?? "");
      try {
        let extra: Record<string, unknown> = { action };
        if (action === "add") {
          if (!params?.text) return { content: [{ type: "text", text: "pidux_goal: add needs text" }], details: {} };
          extra = { action, text: String(params.text) };
        } else if (action === "done" || action === "rm") {
          const ls = await goalCall(ctx, { action: "list" });
          const g = (ls.goals || [])[Number(params?.n) - 1];
          if (!g) return { content: [{ type: "text", text: `pidux_goal: no entry #${params?.n}` }], details: {} };
          extra = { action: action === "done" ? "toggle" : "rm", value: String(g.id) };
          if (action === "done" && params?.note) extra.note = String(params.note);
        }
        const r = await goalCall(ctx, extra);
        const text = r.error ? `pidux_goal: ${r.error}`
          : action === "add" ? `goal added: "${r.goal?.text ?? params?.text}"`
          : action === "clear" ? "goals cleared"
          : action === "list" ? ((r.goals || []).length
              ? (r.goals || []).map((g: any, i: number) => `${i + 1}. ${g.done ? "[done]" : "[open]"} ${g.text}${g.note ? ` (${g.note})` : ""}`).join("\n")
              : "no goals tracked yet")
          : `goal ${action === "rm" ? "removed" : "toggled"}: "${r.goal?.text ?? ""}"`;
        // A model-side change must re-arm the status injection.
        goalInjectSig.delete(ctx.sessionManager.getSessionId());
        return { content: [{ type: "text", text }], details: {} };
      } catch (e: any) {
        return { content: [{ type: "text", text: `pidux_goal: ${e?.message ?? e}` }], details: {} };
      }
    },
  });

  pi.on("before_agent_start", async (event: any, ctx: any) => {
    // Only user-started runs; goal writes themselves must not re-inject.
    if (event?.messageType !== "user") return;
    try {
      const sid = ctx.sessionManager.getSessionId();
      const r = await goalCall(ctx, { action: "list" });
      const gs: any[] = r?.goals || [];
      if (!gs.length) {
        goalInjectSig.delete(sid);
        return;
      }
      const sig = gs.map((g: any) => `${g.id}:${g.done ? 1 : 0}:${g.text}`).join("|");
      if (goalInjectSig.get(sid) === sig) return; // unchanged — stay quiet
      goalInjectSig.set(sid, sig);
      const open = gs.filter((g: any) => !g.done).length;
      const lines = gs
        .map((g: any, i: number) => `${i + 1}. ${g.done ? "[done]" : "[open]"} ${g.text}${g.note ? ` (${g.note})` : ""}`)
        .join("\n");
      return {
        message: {
          customType: "pidux-goals",
          content:
            `[pidux goals] The user is tracking these goals for this session (${open} open):\n` +
            lines +
            "\nKeep working toward the open ones. When you finish one, mark it with the pidux_goal tool (action done, n = the number above); add entries when the user states something worth tracking. Do not recite the list back unless asked.",
          display: true,
        },
      };
    } catch {
      // goals are best-effort; never block a run over them
    }
  });

  // cronCall routes /cron traffic like goalCall: attached sessions ride the
  // extension WS; hosted children call the daemon REST (name→id resolution
  // happens client-side there, mirroring the daemon's GetByName).
  async function cronCall(ctx: ExtensionContext, extra: Record<string, unknown>): Promise<any> {
    if (process.env.PIDUX_HOSTED === "1") return cronRest(ctx, extra);
    return wsRequest(ctx, "cron", extra);
  }

  async function cronRest(ctx: ExtensionContext, extra: Record<string, unknown>): Promise<any> {
    const base = (process.env.PIDUX_URL || "http://127.0.0.1:8790").replace(/\/+$/, "");
    const sid = encodeURIComponent(ctx.sessionManager.getSessionId());
    const tok = readToken();
    const f = (globalThis as any).fetch;
    if (!f) return { error: "fetch unavailable in this pi runtime" };
    const call = async (method: string, path: string, body?: unknown): Promise<any> => {
      try {
        const r = await f(base + path, {
          method,
          headers: { "content-type": "application/json", authorization: "Bearer " + (tok ?? "") },
          body: body === undefined ? undefined : JSON.stringify(body),
        });
        const j: any = await r.json().catch(() => ({}));
        if (!r.ok) return { error: j?.error || `http ${r.status}` };
        return j;
      } catch (e: any) {
        return { error: e?.message ?? String(e) };
      }
    };
    const action = String(extra.action ?? "");
    if (action === "add") {
      const j = await call("POST", `/api/sessions/${sid}/cron`,
        { name: extra.name, prompt: extra.text, spec: extra.spec });
      return j.error ? j : { job: j }; // REST create returns the job bare; match the WS shape
    }
    if (action === "list") return call("GET", `/api/sessions/${sid}/cron`);
    const list: any = await call("GET", `/api/sessions/${sid}/cron`);
    if (list.error) return list;
    const want = String(extra.name).toLowerCase();
    const job = ((list.jobs || []) as any[]).find((j) => String(j.name).toLowerCase() === want);
    if (!job) return { error: "no such job: " + String(extra.name) };
    if (action === "rm") return call("DELETE", `/api/cron/jobs/${job.id}`);
    if (action === "enable") return call("POST", `/api/cron/jobs/${job.id}/enable`, { enabled: !!extra.enabled });
    if (action === "run") return call("POST", `/api/cron/jobs/${job.id}/run`);
    return { error: "unknown cron action: " + action };
  }

  // /cron — schedule prompts to fire later in THIS session (daemon timer,
  // so it survives pi restarts and fires when idle). Works in attached AND
  // hosted sessions (WS / REST transports, same as /goal). Grammar:
  //   /cron add <name> | <prompt> | <spec>
  //   /cron list | rm <name> | run <name> | on <name> | off <name>
  // spec: 5-field cron ("0 7 * * *"), "@every 20m", "@at <RFC3339>",
  // or @hourly/@daily/@weekly.
  pi.registerCommand("cron", {
    description: "Scheduled prompts — add <name>|<prompt>|<spec> · list · run/on/off/rm <name>",
    handler: async (args, ctx) => {
      const say = (m: string, kind: "info" | "error" = "info") => ctx.ui.notify(m, kind);
      const rest = String(args ?? "").trim();
      const [action, ...tail] = rest.length ? rest.split(/\s+/) : ["help"];
      const argStr = tail.join(" ").trim();
      const cronHelp =
        "cron — prompts the daemon fires later in this session (survives restarts; shown as a card in the pidux app)\n" +
        "  /cron add <name> | <prompt> | <spec>   schedule a job\n" +
        "  /cron list                             jobs + next/last run\n" +
        "  /cron run <name>                       fire now\n" +
        "  /cron on|off <name>                    resume / pause\n" +
        "  /cron rm <name>                        delete\n" +
        "spec: 5-field cron (\"0 7 * * *\") · @every 20m · @at 2026-01-01T09:00:00Z · @hourly · @daily · @weekly\n" +
        'example: /cron add standup | Summarize open PRs and failing CI | @daily';
      try {
        if (action === "help") return say(cronHelp);
        if (action === "add") {
          const parts = argStr.split("|").map((p) => p.trim());
          if (parts.length < 3 || !parts[0] || !parts[1] || !parts[2]) {
            say('usage: /cron add <name> | <prompt> | <spec>   (spec: "0 7 * * *", @every 20m, @at 2026-01-01T09:00:00Z, @daily)', "error");
            return;
          }
          const r = await cronCall(ctx, { action: "add", name: parts[0], text: parts[1], spec: parts.slice(2).join(" ") });
          if (r.error) say(`cron: ${r.error}`, "error");
          else say(`cron: scheduled "${r.job.name}" — ${r.job.one_shot ? "one-shot" : r.job.spec}${r.job.next_run_at ? `, next ${r.job.next_run_at}` : ""}`);
        } else if (action === "list") {
          const r = await cronCall(ctx, { action: "list" });
          if (r.error) {
            say(`cron: ${r.error}`, "error");
            return;
          }
          const jobs: any[] = r.jobs || [];
          if (!jobs.length) {
            say("cron: no jobs in this session.\n" + cronHelp, "error");
            return;
          }
          const lines = jobs.map((j) =>
            `${j.enabled ? "✓" : "✗"} ${j.name} — ${j.one_shot ? "(once)" : j.spec}` +
            `${j.next_run_at ? `, next ${j.next_run_at}` : ""}${j.last_status ? `, last ${j.last_status}` : ""}`);
          say(`cron (${jobs.length}):\n${lines.join("\n")}\n\n(subcommands: add · run · on/off · rm · help)`);
        } else if (action === "rm" || action === "delete") {
          if (!argStr) return say("usage: /cron rm <name>", "error");
          const r = await cronCall(ctx, { action: "rm", name: argStr });
          say(r.error ? `cron: ${r.error}` : `cron: removed "${argStr}"`, r.error ? "error" : "info");
        } else if (action === "on" || action === "off") {
          if (!argStr) return say(`usage: /cron ${action} <name>`, "error");
          const r = await cronCall(ctx, { action: "enable", name: argStr, enabled: action === "on" });
          say(r.error ? `cron: ${r.error}` : `cron: ${action === "on" ? "enabled" : "disabled"} "${argStr}"`, r.error ? "error" : "info");
        } else if (action === "run") {
          if (!argStr) return say("usage: /cron run <name>", "error");
          const r = await cronCall(ctx, { action: "run", name: argStr });
          say(r.error ? `cron: ${r.error}` : `cron: ran "${argStr}" (${r.disposition})`, r.error ? "error" : "info");
        } else {
          say("usage: /cron add <name> | <prompt> | <spec>  ·  list  ·  rm <name>  ·  run <name>  ·  on/off <name>", "error");
        }
      } catch (err: any) {
        say(`cron: ${err?.message ?? err}`, "error");
      }
    },
  });

  // ── component surface, for sibling extensions ───────────────────────
  // Public surface for OTHER pi extensions (loaded in the same process) to
  // publish declarative UI into the pidux chat. Every node should carry a
  // `text` fallback so older clients degrade gracefully. See docs/COMPONENTS.md.
  //
  // Both transports are covered: attached sessions send over the extension
  // WS, hosted children (PIDUX_HOSTED=1, no WS) POST the same shape to the
  // daemon — same split as goalCall / cronCall. Installed before the hosted
  // early-return below so hosted sessions get it too.
  let curCtx: ExtensionContext | undefined;
  // component interactions: extensions register a handler per component id;
  // the daemon relays button presses back as component_action.
  const compHandlers = new Map<string, (p: { action: string; value: string }) => void>();
  // Last tree published per id (attached mode), so a daemon restart or a WS
  // reconnect re-publishes the cards instead of leaving the chat without them
  // until the publisher's next state change.
  const compLast = new Map<string, { tree: unknown; title?: string }>();
  pi.on("session_start", async (_event, ctx) => { curCtx = ctx; });

  async function componentRest(path: string, body: Record<string, unknown>): Promise<boolean> {
    const ctx = curCtx;
    if (!ctx) return false;
    const f = (globalThis as any).fetch;
    if (!f) return false;
    const base = (process.env.PIDUX_URL || "http://127.0.0.1:8790").replace(/\/+$/, "");
    const sid = encodeURIComponent(ctx.sessionManager.getSessionId());
    try {
      const r = await f(base + "/api/sessions/" + sid + path, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: "Bearer " + (readToken() ?? "") },
        body: JSON.stringify(body),
      });
      return r.ok;
    } catch {
      return false;
    }
  }

  // Hosted children have no extension WS, so a component write is a POST.
  // They go through a one-slot mailbox per component id: only the newest
  // state is ever in flight (so an older tree can never land after a newer
  // one), a failed POST is retried with a backoff, and a daemon that stays
  // down stops being hammered after five attempts.
  const compMailbox = new Map<string, { path: string; body: Record<string, unknown>; fails: number }>();
  const compBusy = new Set<string>();

  function queueHostedPublish(id: string, path: string, body: Record<string, unknown>) {
    compMailbox.set(id, { path, body, fails: 0 });
    if (compBusy.has(id)) return;
    compBusy.add(id);
    void (async () => {
      try {
        for (;;) {
          const p = compMailbox.get(id);
          if (!p) return;
          if (await componentRest(p.path, p.body)) {
            if (compMailbox.get(id) === p) compMailbox.delete(id);
            continue; // newest already landed; wait for the next publish
          }
          if (compMailbox.get(id) !== p) continue; // superseded by a newer tree
          if (++p.fails >= 5) {
            compMailbox.delete(id);
            return;
          }
          await new Promise((res) => setTimeout(res, Math.min(30_000, 1000 * p.fails)));
        }
      } finally {
        compBusy.delete(id);
      }
    })();
  }

  (globalThis as any).piduxComponents = {
    setComponent(id: string, tree: unknown, title?: string): boolean {
      const ctx = curCtx;
      if (!ctx) return false;
      if (process.env.PIDUX_HOSTED === "1") {
        queueHostedPublish(id, "/component", { id, title, tree });
        return true;
      }
      if (!ws || ws.readyState !== WebSocket.OPEN) return false;
      compLast.set(id, { tree, title });
      send({ type: "component", session_id: ctx.sessionManager.getSessionId(), id, title, tree });
      return true;
    },
    removeComponent(id: string): boolean {
      const ctx = curCtx;
      if (!ctx) return false;
      if (process.env.PIDUX_HOSTED === "1") {
        queueHostedPublish(id, "/component_remove", { id });
        return true;
      }
      if (!ws || ws.readyState !== WebSocket.OPEN) return false;
      compLast.delete(id);
      send({ type: "component_remove", session_id: ctx.sessionManager.getSessionId(), id });
      return true;
    },
    onAction(id: string, fn: (p: { action: string; value: string }) => void): void {
      compHandlers.set(id, fn);
    },
    offAction(id: string): void {
      compHandlers.delete(id);
    },
  };

  if (process.env.PIDUX_HOSTED === "1") return; // daemon-owned child process

  let ws: WebSocket | undefined;
  let reconnectTimer: ReturnType<typeof setTimeout> | undefined;
  let wantConnection = false;
  let lastStatus: string | undefined;
  // ext→daemon request/response (cron management): resolve on matching req_id.
  const pending = new Map<string, (v: any) => void>();

  const baseUrl = process.env.PIDUX_URL || "http://127.0.0.1:8790";
  const token = readToken();

  function wsUrl(): string {
    const base = baseUrl.replace(/^http/, "ws").replace(/\/+$/, "");
    return `${base}/ext/ws?token=${encodeURIComponent(token ?? "")}`;
  }

  function send(msg: Record<string, unknown>) {
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(msg));
    }
  }

  // ext→daemon request/response over the extension WS: send {type, req_id,
  // ...} and resolve when the matching `${type}_result` arrives.
  function wsRequest(ctx: ExtensionContext, type: string, extra: Record<string, unknown>): Promise<any> {
    return new Promise<any>((resolve, reject) => {
      if (!ws || ws.readyState !== WebSocket.OPEN) {
        reject(new Error("pidux daemon not connected"));
        return;
      }
      const req_id = type + "_" + Math.random().toString(36).slice(2);
      const timer = setTimeout(() => {
        pending.delete(req_id);
        reject(new Error(type + " request timed out"));
      }, 8000);
      pending.set(req_id, (v: any) => {
        clearTimeout(timer);
        resolve(v);
      });
      send({ type, req_id, session_id: ctx.sessionManager.getSessionId(), ...extra });
    });
  }


  function register(ctx: ExtensionContext) {
    curCtx = ctx;
    const sm = ctx.sessionManager;
    send({
      type: "register",
      session_id: sm.getSessionId(),
      session_file: sm.getSessionFile() ?? undefined,
      cwd: sm.getCwd(),
      name: sm.getSessionName() ?? undefined,
      model: ctx.model ? `${ctx.model.provider}/${ctx.model.id}` : undefined,
      provider: ctx.model?.provider,
      pid: process.pid,
    });
  }

  function connect(ctx: ExtensionContext) {
    if (!wantConnection || ws) return;
    try {
      ws = new WebSocket(wsUrl());
    } catch {
      scheduleReconnect(ctx);
      return;
    }
    ws.onopen = () => {
      lastStatus = undefined;
      register(ctx);
      // re-publish cached component trees: the daemon lost them when it
      // (or this socket) went away, and clients hydrate them on chat open
      for (const [id, c] of compLast) {
        send({
          type: "component",
          session_id: ctx.sessionManager.getSessionId(),
          id,
          title: c.title,
          tree: c.tree,
        });
      }
    };
    ws.onmessage = (ev) => {
      let msg: any;
      try {
        msg = JSON.parse(String(ev.data));
      } catch {
        return;
      }
      if ((msg.type === "cron_result" || msg.type === "goal_result") && msg.req_id && pending.has(msg.req_id)) {
        pending.get(msg.req_id)!(msg);
        pending.delete(msg.req_id);
        return;
      }
      if (msg.type === "component_action" && msg.component_id && compHandlers.has(String(msg.component_id))) {
        try {
          compHandlers.get(String(msg.component_id))!({
            action: String(msg.action ?? ""),
            value: String(msg.value ?? ""),
          });
        } catch {
          /* handler errors are the extension's problem */
        }
        return;
      }
      if (msg.type === "exit") {
        // piduxd is converting this session to hosted: quit the TUI so the
        // daemon's hosted child is the only writer of the session file.
        try { ws?.send(JSON.stringify({ type: "exit_ack" })); } catch {}
        setTimeout(() => {
          try { ctx?.shutdown?.(); } catch {}
          setTimeout(() => process.exit(0), 250);
        }, 50);
        return;
      }
      if (msg.type === "prompt") {
        const opts: any = {};
        if (msg.deliverAs === "steer" || msg.deliverAs === "followUp") {
          opts.deliverAs = msg.deliverAs;
        }
        try {
          // expandPromptTemplates is what makes pi check extension commands
          // (/name) and expand skill commands (/skill:name) + prompt
          // templates for remotely injected text — without it a slash
          // command would land as a literal "/name" user message.
          opts.expandPromptTemplates = true;
          // Optional vision attachments: pi's sendUserMessage accepts a
          // content array of {type:text|image} blocks. Only well-shaped
          // image blocks survive (the daemon already validated them).
          const imgs = Array.isArray(msg.images)
            ? msg.images.filter((i: any) =>
                i && i.type === "image" && typeof i.data === "string" && typeof i.mimeType === "string")
            : [];
          const content: any = imgs.length > 0
            ? [{ type: "text", text: String(msg.text ?? "") }, ...imgs]
            : String(msg.text ?? "");
          if (ctx.isIdle()) {
            pi.sendUserMessage(content, opts);
          } else {
            pi.sendUserMessage(content, { ...opts, deliverAs: opts.deliverAs ?? "steer" });
          }
          ctx.ui.notify("pidux: remote prompt received", "info");
        } catch (err: any) {
          ctx.ui.notify(`pidux: prompt failed: ${err?.message ?? err}`, "error");
        }
      } else if (msg.type === "get_commands") {
        // Remote clients render a slash palette from this; the list matches
        // the TUI autocomplete (extensions, then templates, then skills).
        try {
          send({
            type: "commands",
            req_id: msg.req_id,
            session_id: ctx.sessionManager.getSessionId(),
            commands: pi.getCommands(),
          });
        } catch {
          send({ type: "commands", req_id: msg.req_id, session_id: ctx.sessionManager.getSessionId(), commands: [] });
        }
      } else if (msg.type === "get_stats") {
        // Context-window usage for the client's usage gauge. Same shape pi
        // uses for its footer/compaction decisions (tokens, contextWindow,
        // percent); null right after compaction until the next response.
        try {
          send({
            type: "stats",
            req_id: msg.req_id,
            session_id: ctx.sessionManager.getSessionId(),
            context: ctx.getContextUsage() ?? null,
          });
        } catch {
          send({ type: "stats", req_id: msg.req_id, session_id: ctx.sessionManager.getSessionId(), context: null });
        }
      } else if (msg.type === "get_models") {
        // Model picker data: the full catalogue plus the session's scoped
        // (enabled) set and the active model — mirrors the TUI /model list.
        try {
          const models = ctx.modelRegistry.getAvailable().map(stripModel);
          const scoped = (ctx.scopedModels ?? []).map((sm: any) => stripModel(sm.model));
          send({
            type: "result",
            req_id: msg.req_id,
            session_id: ctx.sessionManager.getSessionId(),
            payload: { models, scoped, current: ctx.model ? stripModel(ctx.model) : null },
          });
        } catch (err: any) {
          send({
            type: "result",
            req_id: msg.req_id,
            session_id: ctx.sessionManager.getSessionId(),
            payload: { error: String(err?.message ?? err) },
          });
        }
      } else if (msg.type === "set_model") {
        const provider = String(msg.provider ?? "");
        const modelId = String(msg.modelId ?? "");
        const model = ctx.modelRegistry.find(provider, modelId);
        if (!model) {
          send({
            type: "result",
            req_id: msg.req_id,
            session_id: ctx.sessionManager.getSessionId(),
            payload: { error: `Model not found: ${provider}/${modelId}` },
          });
        } else {
          void (async () => {
            try {
              const ok = await pi.setModel(model);
              send({
                type: "result",
                req_id: msg.req_id,
                session_id: ctx.sessionManager.getSessionId(),
                payload: ok ? { model: stripModel(model) } : { error: "provider not authenticated (missing API key?)" },
              });
            } catch (err: any) {
              send({
                type: "result",
                req_id: msg.req_id,
                session_id: ctx.sessionManager.getSessionId(),
                payload: { error: String(err?.message ?? err) },
              });
            }
          })();
        }
      } else if (msg.type === "run_builtin") {
        // pi's built-in TUI commands don't execute through sendUserMessage,
        // so remote clients ask the extension to drive them explicitly.
        const name = String(msg.name ?? "");
        const args = String(msg.args ?? "").trim();
        const respond = (payload: any) =>
          send({ type: "result", req_id: msg.req_id, session_id: ctx.sessionManager.getSessionId(), payload });
        void (async () => {
          try {
            if (name === "compact") {
              // Do NOT gate the reply on onComplete: the summarisation is an
              // LLM call that can outlive the daemon's request timeout, and
              // the daemon (rightly) does not block the client's HTTP call
              // on it. Ack the dispatch; the daemon tracks running/idle.
              let acked = false;
              const ack = (payload: any) => {
                if (!acked) {
                  acked = true;
                  respond(payload);
                }
              };
              try {
                ctx.compact({
                  customInstructions: args || undefined,
                  onComplete: () => ack({ command: "compact", done: true }),
                  onError: (e: any) => ack({ error: String(e?.message ?? e) }),
                });
                // ctx.compact returning without throwing means it started.
                setTimeout(() => ack({ command: "compact", disposition: "started" }), 0);
              } catch (e) {
                ack({ error: String(e instanceof Error ? e.message : e) });
              }
            } else if (name === "thinking") {
              const levels = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];
              if (!levels.includes(args)) {
                respond({ error: `invalid thinking level "${args}" (${levels.join("|")})` });
              } else {
                pi.setThinkingLevel(args as any);
                respond({ level: args });
              }
            } else if (name === "model") {
              if (!args) {
                respond({ error: "usage: /model provider/model" });
              } else {
                // provider is everything before the first slash; model ids
                // may themselves contain slashes (proxy/… models)
                const idx = args.indexOf("/");
                const provider = idx >= 0 ? args.slice(0, idx) : "";
                const modelId = idx >= 0 ? args.slice(idx + 1) : args;
                const model = ctx.modelRegistry.find(provider, modelId);
                if (!model) {
                  respond({ error: `Model not found: ${args}` });
                } else {
                  const ok = await pi.setModel(model);
                  respond(ok ? stripModel(model) : { error: "provider not authenticated (missing API key?)" });
                }
              }
            } else if (name === "session") {
              respond({
                sessionId: ctx.sessionManager.getSessionId(),
                sessionFile: ctx.sessionManager.getSessionFile() ?? undefined,
                contextUsage: ctx.getContextUsage() ?? null,
              });
            } else if (name === "clone" || name === "fork") {
              respond({ error: `/${name} is not supported in attached sessions — run it in the pi terminal` });
            } else {
              respond({ error: `builtin /${name} not supported in attached sessions` });
            }
          } catch (err: any) {
            respond({ error: String(err?.message ?? err) });
          }
        })();
      } else if (msg.type === "set_name") {
        try {
          pi.setSessionName(String(msg.name ?? ""));
          ctx.ui.notify(`pidux: session renamed to "${msg.name}"`, "info");
        } catch (err: any) {
          ctx.ui.notify(`pidux: rename failed: ${err?.message ?? err}`, "error");
        }
      } else if (msg.type === "abort") {
        try {
          ctx.abort();
        } catch {
          /* ignore */
        }
      }
    };
    ws.onclose = () => {
      ws = undefined;
      scheduleReconnect(ctx);
    };
    ws.onerror = () => {
      try {
        ws?.close();
      } catch {
        /* ignore */
      }
    };
  }

  function scheduleReconnect(ctx: ExtensionContext) {
    if (!wantConnection || reconnectTimer) return;
    reconnectTimer = setTimeout(() => {
      reconnectTimer = undefined;
      connect(ctx);
    }, RECONNECT_MS);
  }

  function reportStatus(ctx: ExtensionContext, status: string) {
    if (status === lastStatus) return;
    lastStatus = status;
    send({ type: "event", event: status, session_id: ctx.sessionManager.getSessionId() });
  }

  pi.on("session_start", async (_event, ctx) => {
    if (ctx.mode !== "tui") return; // only attach interactive sessions
    wantConnection = true;
    lastStatus = undefined;
    connect(ctx);
    // keep the connection registered after /resume, /new, /fork
    // (session_start fires again with the new session id)
  });

  pi.on("agent_start", async (_e, ctx) => reportStatus(ctx, "agent_start"));
  pi.on("agent_settled", async (_e, ctx) => reportStatus(ctx, "agent_settled"));

  // Attached sessions have no RPC event stream, so the app's working
  // bubble gets its thinking-vs-tool split from these forwarded tool
  // lifecycle events (the daemon maps them onto activity states).
  pi.on("tool_execution_start", async (event: any, ctx) => {
    send({
      type: "event",
      event: "tool_execution_start",
      session_id: ctx.sessionManager.getSessionId(),
      tool_name: event?.toolName,
      args: event?.args,
    });
  });
  pi.on("tool_execution_end", async (_e, ctx) => {
    send({ type: "event", event: "tool_execution_end", session_id: ctx.sessionManager.getSessionId() });
  });

  // keep the daemon's session row (and remote clients) in sync when the
  // model changes locally via /model, Ctrl+P cycling, or a remote set_model
  pi.on("model_select", async (event: any, ctx) => {
    const m = event?.model;
    send({
      type: "event",
      event: "model_changed",
      session_id: ctx.sessionManager.getSessionId(),
      model: m ? `${m.provider}/${m.id}` : undefined,
    });
  });

  pi.on("session_info_changed", async (_e, ctx) => {
    send({
      type: "event",
      event: "session_info_changed",
      session_id: ctx.sessionManager.getSessionId(),
      name: ctx.sessionManager.getSessionName() ?? undefined,
    });
  });

  pi.on("session_shutdown", async (_e, ctx) => {
    wantConnection = false;
    if (reconnectTimer) clearTimeout(reconnectTimer);
    reconnectTimer = undefined;
    send({ type: "shutdown", session_id: ctx.sessionManager.getSessionId() });
    try {
      ws?.close();
    } catch {
      /* ignore */
    }
    ws = undefined;
  });

  // /pidux command: shows connection state and can force re-register.
  pi.registerCommand("pidux", {
    description: "Show or refresh the pidux daemon connection",
    handler: async (_args, ctx) => {
      const up = ws && ws.readyState === WebSocket.OPEN;
      if (up) {
        register(ctx);
        ctx.ui.notify("pidux: re-registered with daemon", "info");
      } else {
        wantConnection = true;
        connect(ctx);
        ctx.ui.notify(`pidux: connecting to ${baseUrl}…`, "info");
      }
    },
  });
}
