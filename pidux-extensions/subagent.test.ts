// Unit checks for the pure half of subagent.ts — the event folding, the card
// tree the pidux app renders, and the report text the main agent is woken
// with. Run from pidux-extensions/:
//   node --experimental-strip-types --test
// (node_modules/typebox and node_modules/@earendil-works/pi-coding-agent are
// symlinks into the pi install so this file resolves outside pi.)

import test from "node:test";
import assert from "node:assert";
import { spawn } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import subagentDefault, {
  AGENTS,
  BUILTIN_CONFIG,
  resolveModelSpec,
  applyEvent,
  cardTree,
  childArgs,
  feedLine,
  looksLikeSubagentChild,
  reportText,
  rpcLine,
  runSettled,
  steerVerdict,
  subagentEnv,
} from "./subagent.ts";
import piduxDefault from "./pidux.ts";

function run(over: Record<string, unknown> = {}) {
  return {
    id: "sa_1",
    agent: "scout",
    task: "find every place the session store writes to disk",
    cwd: "/tmp",
    status: "running",
    started: 1_700_000_000_000,
    turns: 0,
    input: 0,
    output: 0,
    cost: 0,
    ...over,
  } as any;
}

const childCmdline = (argv: string[]) => [process.execPath, ...argv].join("\0") + "\0";

const assistant = (text: string, extra: Record<string, unknown> = {}) => ({
  type: "message_end",
  message: {
    role: "assistant",
    content: [{ type: "text", text }],
    provider: "anthropic",
    model: "claude-sonnet-4-5",
    usage: { input: 1200, output: 300, cost: { total: 0.0125 } },
    stopReason: "stop",
    ...extra,
  },
});

test("applyEvent folds usage, turns, model and the final answer", () => {
  const r = run();
  applyEvent(r, assistant("auth lives in src/auth.ts"));
  assert.equal(r.turns, 1);
  assert.equal(r.input, 1200);
  assert.equal(r.output, 300);
  assert.equal(r.cost, 0.0125);
  assert.equal(r.provider, "anthropic");
  assert.equal(r.model, "claude-sonnet-4-5");
  assert.equal(r.answer, "auth lives in src/auth.ts");
});

test("applyEvent keeps the last non-empty assistant text and ignores empty ones", () => {
  const r = run();
  applyEvent(r, assistant("first draft"));
  applyEvent(r, assistant("   "));
  assert.equal(r.answer, "first draft");
});

test("applyEvent tracks live activity from tool calls", () => {
  const r = run();
  applyEvent(r, { type: "message_update", assistantMessageEvent: { type: "toolcall_start", toolName: "grep" } });
  assert.equal(r.last, "grep");
  applyEvent(r, {
    type: "message_end",
    message: { role: "assistant", content: [{ type: "toolCall", name: "read", arguments: {} }] },
  });
  assert.equal(r.last, "read");
  applyEvent(r, { type: "message_end", message: { role: "toolResult", content: [] } });
  assert.equal(r.last, "result");
});

test("applyEvent surfaces a model error and ignores junk", () => {
  const r = run();
  applyEvent(r, assistant("", { stopReason: "error", errorMessage: "429 rate limited" }));
  assert.match(r.error, /rate limited/);
  const turns = r.turns; // the errored turn still counts
  applyEvent(r, null);
  applyEvent(r, "not an object");
  applyEvent(r, { type: "session", id: "x" });
  assert.equal(r.turns, turns);
});

test("feedLine parses whole lines only and swallows partial or bad JSON", () => {
  const r = run();
  assert.equal(feedLine(r, ""), false);
  assert.equal(feedLine(r, "{not json"), false);
  assert.equal(feedLine(r, JSON.stringify(assistant("done"))), true);
  assert.equal(r.answer, "done");
});

test("cardTree gives every row a plain-text fallback the app can degrade to", () => {
  const tree = cardTree([run(), run({ id: "sa_2", agent: "reviewer", status: "done", ended: 1_700_000_061_000, turns: 3 })]);
  assert.equal(tree.type, "thread");
  assert.equal(tree.children.length, 2);
  assert.ok(tree.text.length > 0, "thread needs a text fallback");
  for (const row of tree.children) {
    assert.equal(row.type, "row");
    assert.ok(row.text.includes("scout") || row.text.includes("reviewer"));
    const chip = row.children.find((c: any) => c.type === "status-chip");
    assert.ok(["ok", "error", "warn", "info"].includes(chip.tone), "chip tone must be a known tone");
  }
  // elapsed renders human-readable, not raw ms
  assert.match(tree.children[1].text, /1m01s/);
});

test("a huge subagent answer is handed back whole", () => {
  // No cap: truncating the report throws away the context a subagent exists
  // to fetch. A dump that big belongs in a file the task names, but if the
  // child writes it in the reply, the parent gets all of it.
  const r = run();
  applyEvent(r, assistant("x".repeat(50_000)));
  assert.equal((r.answer || "").length, 50_000);
  assert.ok(reportText(r).includes("x".repeat(49_000)));
});

test("the report gives the parent only the response — never the task it sent", () => {
  const r = run({ status: "done", ended: 1_700_000_042_000, turns: 4 });
  applyEvent(r, assistant("Found 3 write paths: a, b, c."));
  const msg = reportText(r);
  // attributable to the run the parent itself created
  assert.ok(msg.startsWith("[pidux subagent sa_1 \u00b7 scout \u00b7 done]"), msg.slice(0, 60));
  assert.match(msg, /Found 3 write paths/);
  // context control: the parent wrote the task, it does not get it back
  assert.ok(!msg.includes("find every place the session store"), "task must not be echoed");
  // usage belongs in session totals (appendUsage), not in the model's context
  assert.ok(!msg.includes("$0.00") && !msg.includes("turns"), "no usage stats in context");
  assert.ok(msg.length < 200, "no instruction padding around the answer");
});

test("the reaper only kills processes that really are our subagent children", () => {
  // the guard has to match what we actually spawn — and reject the lookalikes
  assert.ok(looksLikeSubagentChild(childCmdline(childArgs({ about: "x", prompt: "P" }))), "our own child");
  assert.ok(looksLikeSubagentChild(childCmdline(childArgs({ about: "x", prompt: "P", replace: true }))), "replace-prompt child");
  assert.ok(!looksLikeSubagentChild("/usr/bin/node\0server.js\0"), "unrelated process");
  assert.ok(!looksLikeSubagentChild("pi\0--mode\0rpc\0--session\0/home/u/.jsonl\0"), "the daemon's hosted sessions");
  assert.ok(!looksLikeSubagentChild("pi\0--mode\0rpc\0--no-session\0"), "a hand-run rpc pi (no system prompt of ours)");
  assert.ok(!looksLikeSubagentChild(""), "empty cmdline");
});

test("a fresh extension instance reaps children the previous instance owned", async () => {
  // Stand in for a child pi process: argv must look like one to the reaper.
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "pidux-reap-"));
  const fakePi = path.join(dir, "pi.js");
  fs.writeFileSync(fakePi, "setInterval(() => {}, 60000);\n");
  const kid = spawn(process.execPath, [fakePi, ...childArgs({ about: "x", prompt: "P" })], { stdio: "ignore" });
  await new Promise((r) => setTimeout(r, 150));
  assert.equal(kid.exitCode, null, "the fake child should still be running");

  const pidFile = path.join(os.tmpdir(), `pidux-subagent-${process.pid}.json`);
  fs.writeFileSync(pidFile, JSON.stringify([kid.pid]));

  // Loading the extension is what /reload and a restart do; it must clean up
  // after the instance it replaces instead of leaving a child burning tokens.
  const mod = await import("./subagent.ts");
  (mod as any).default({ on: () => {}, registerTool: () => {}, registerCommand: () => {} } as any);

  await new Promise((r) => setTimeout(r, 600));
  assert.notEqual(kid.exitCode ?? kid.signalCode, null, "orphaned subagent was not reaped");
  assert.ok(!fs.existsSync(pidFile), "ownership file should be cleared after the reap");
});

test("the subagent child gets no trace of the parent session identity", () => {
  const env = subagentEnv({
    PATH: "/usr/bin",
    HOME: "/root",
    ANTHROPIC_API_KEY: "secret-stays",
    PI_SESSION_ID: "parent-session",
    PI_SESSION_FILE: "/root/.pi/agent/sessions/--repo--/parent.jsonl",
    PI_PROVIDER: "anthropic",
    PI_MODEL: "claude-sonnet-4-5",
    PI_REASONING_LEVEL: "high",
    PIDUX_HOSTED: "1",
    PIDUX_URL: "http://127.0.0.1:8790",
    PIDUX_TOKEN: "da-daemon-token",
  });
  for (const k of [
    "PI_SESSION_ID", "PI_SESSION_FILE", "PI_PROVIDER", "PI_MODEL",
    "PI_REASONING_LEVEL", "PIDUX_HOSTED", "PIDUX_URL", "PIDUX_TOKEN",
  ])
    assert.ok(!(k in env), `${k} leaked into the subagent's environment`);
  // it still has to be able to run: find pi, read its config, authenticate
  assert.equal(env.PATH, "/usr/bin");
  assert.equal(env.HOME, "/root");
  assert.equal(env.ANTHROPIC_API_KEY, "secret-stays");
});

test("reportText reports failure instead of an empty answer", () => {
  const r = run({ status: "failed", ended: 1_700_000_010_000, error: "subagent exited with code 1" });
  const msg = reportText(r);
  assert.match(msg, /failed/);
  assert.match(msg, /subagent exited with code 1/);
  // the reason must come before the placeholder, not replace it
  assert.ok(msg.indexOf("subagent exited with code 1") < msg.indexOf("(no output)"));
});

// ── what a subagent is allowed to be ─────────────────────────────────────
// The complaint that produced these: a scout with no bash and no write is
// useless, and a child that cannot write a handoff file cannot pass back
// anything bigger than its reply. The only thing that may be taken away is
// the session file (that is what would make it show up as a chat).

test("a subagent gets pi's full toolset; the only restriction is --no-session", () => {
  const argv = childArgs({ about: "x", prompt: "SYSTEM PROMPT", thinking: "off", replace: true }, "anthropic/claude-opus-5");
  for (const banned of [
    "--tools", "--no-tools", "--no-builtin-tools", "--exclude",
    "--no-extensions", "--no-skills", "--no-context-files",
    "-p", // print mode cannot be steered: stdin closes and the run is one-shot
  ])
    assert.ok(!argv.includes(banned), `child must not be limited by ${banned}`);
  assert.deepStrictEqual(argv.slice(0, 3), ["--mode", "rpc", "--no-session"]);
  assert.ok(argv.includes("--system-prompt") && argv.includes("SYSTEM PROMPT"));

  const i = argv.indexOf("--provider");
  assert.deepStrictEqual(argv.slice(i, i + 4), ["--provider", "anthropic", "--model", "claude-opus-5"]);
  // and no agent definition sneaks a limit back in
  for (const [name, def] of Object.entries(AGENTS))
    assert.ok(!("tools" in def) && !("toolList" in def), `${name} carries a tool list`);
});

test("a child is marked, and a marked child registers nothing with anything", () => {
  const env = subagentEnv({ PATH: "/usr/bin", PIDUX_TOKEN: "t", PI_SESSION_FILE: "/x.jsonl" });
  assert.equal(env.PIDUX_SUBAGENT_CHILD, "1", "children must be marked for their own extensions");
  const touched: string[] = [];
  const stub: any = new Proxy({}, { get: () => (...a: any[]) => { touched.push("call"); } });
  process.env.PIDUX_SUBAGENT_CHILD = "1";
  try {
    piduxDefault(stub); // must not connect to the daemon: that is how a chat is born
    subagentDefault(stub); // must not offer pidux_subagent: no grandchildren
  } finally {
    delete process.env.PIDUX_SUBAGENT_CHILD;
  }
  assert.deepStrictEqual(touched, [], "a subagent's extensions touched the pi API: " + touched.length);
});

test("model resolution: explicit profile, raw spec, agent default, fallbacks", () => {
  const cfg = {
    profiles: { quick: "glimmer/muse-glimmer-1.5-30b", default: "spark/qwen3.8-sglang", deep: "proxy/fireworks/x" },
    agents: { scout: "quick", reviewer: "default", researcher: "deep" },
  };
  const inherit = "anthropic/claude-opus-5";
  // explicit beats everything
  assert.equal(resolveModelSpec("scout", AGENTS.scout, "deep", cfg, inherit), "proxy/fireworks/x");
  assert.equal(resolveModelSpec("scout", AGENTS.scout, "custom/model", cfg, inherit), "custom/model");
  // a typo'd profile name is an error, not a silent fallback to the parent model
  const bad = resolveModelSpec("scout", AGENTS.scout, "quik", cfg, inherit);
  assert.ok(typeof bad !== "string" && /unknown model profile/.test(bad.error));
  // daemon per-agent profile wins over the built-in one
  assert.equal(resolveModelSpec("researcher", AGENTS.researcher, "", cfg, inherit), "proxy/fireworks/x");
  // built-in agent profile, then "default", then the parent's model
  assert.equal(resolveModelSpec("scout", { ...AGENTS.scout }, "", { profiles: cfg.profiles, agents: {} }, inherit), "glimmer/muse-glimmer-1.5-30b");
  assert.equal(resolveModelSpec("reviewer", { ...AGENTS.reviewer }, "", { profiles: cfg.profiles, agents: {} }, inherit), "spark/qwen3.8-sglang");
  assert.equal(resolveModelSpec("reviewer", { ...AGENTS.reviewer }, "", { profiles: {}, agents: {} }, inherit), inherit);
  // a missing agent profile (config mid-edit) degrades to "default", not to nothing
  assert.equal(resolveModelSpec("scout", { ...AGENTS.scout }, "", { profiles: { default: "spark/qwen3.8-sglang" }, agents: { scout: "gone" } }, inherit), "spark/qwen3.8-sglang");
});

test("built-in config seeds quick and default, and no deep", () => {
  assert.equal(BUILTIN_CONFIG.profiles.quick, "glimmer/muse-glimmer-1.5-30b");
  assert.equal(BUILTIN_CONFIG.profiles.default, "spark/qwen3.8-sglang");
  assert.ok(!("deep" in BUILTIN_CONFIG.profiles), "deep is user-configured, not seeded with a guess");
  assert.equal(BUILTIN_CONFIG.agents.scout, "quick");
});

test("the card is closable only when nothing is running", () => {
  // The app puts a ✕ on a thread unless the tree says "live": closing
  // in-progress work would hide the only view of it.
  assert.equal(cardTree([run()]).live, true);
  assert.equal(cardTree([run(), run({ id: "sa_2", status: "done", ended: 1_700_000_061_000 })]).live, true);
  const idle = cardTree([run({ status: "done", ended: 1_700_000_061_000 })]);
  assert.equal(idle.live, false);
  assert.match(idle.title, /recent/, "a finished card should read as history, not as a live panel");
});

// ── steering an in-progress subagent ─────────────────────────────────────

test("lifecycle events tell us whether the child is mid-run", () => {
  const r = run();
  assert.equal(runSettled(r), false, "nothing has started yet");
  applyEvent(r, { type: "agent_start" });
  assert.equal(r.active, true);
  assert.equal(runSettled(r), false, "a running agent has not settled");
  applyEvent(r, { type: "agent_settled" });
  assert.equal(runSettled(r), true, "settled with an empty queue ends the run");
});

test("a settled run with a queued message is not finished", () => {
  // pi only drains the steering queue while a run is active, so finishing on
  // the first settle would drop work the main agent just asked for.
  const r = run();
  applyEvent(r, { type: "agent_start" });
  applyEvent(r, { type: "queue_update", steering: ["steer me"], followUp: [] });
  assert.equal(r.queued, 1);
  applyEvent(r, { type: "agent_settled" });
  assert.equal(runSettled(r), false, "still owes us the queued steering turn");
  applyEvent(r, { type: "queue_update", steering: [], followUp: [] });
  assert.equal(runSettled(r), true);
});

test("a steer that cannot land says why instead of vanishing", () => {
  const busy = run({ status: "running", active: true, began: true });
  assert.equal(steerVerdict(busy, "steer", "look at src/ instead"), null);

  const idle = run({ status: "running", active: false, began: true });
  assert.match(steerVerdict(idle, "steer", "too late") ?? "", /not mid-run/);

  const blank = run({ status: "running", active: true });
  assert.match(steerVerdict(blank, "steer", "   ") ?? "", /needs a message/);

  const over = run({ status: "done", ended: 1_700_000_061_000 });
  assert.match(steerVerdict(over, "steer", "hello") ?? "", /already done/);
  // abort is allowed while it runs, and refused once it is not
  assert.equal(steerVerdict(busy, "abort"), null);
  assert.match(steerVerdict(over, "abort") ?? "", /already done/);
});

test("rpc commands are single newline-terminated JSON lines", () => {
  assert.equal(rpcLine({ type: "steer", message: "a\nb" }), '{"type":"steer","message":"a\\nb"}\n');
});

test("the card shows that a run was steered", () => {
  const tree = cardTree([run({ steers: 2 })]);
  assert.match(tree.children[0].text, /steered \u00d72/);
  assert.ok(!/steered/.test(cardTree([run()]).children[0].text), "an unsteered run says nothing about it");
});
