/**
 * Tests for the involved-mode gate (protocol-v2 §4). Pure logic + the injectable
 * core: no pi, no network, no daemon. Run with
 *
 *   node --experimental-strip-types --test extension/
 *
 * pi's types resolve from extension/node_modules/@earendil-works/pi-coding-agent
 * (a symlink to the installed 1.8.0 release) and are `import type` only, so
 * nothing from pi is loaded at runtime.
 */
import assert from "node:assert/strict";
import { test } from "node:test";

import {
	applyEdits,
	baseUrl,
	createCore,
	decide,
	fetchSessionMode,
	Overlay,
	proposeChange,
	proposePayload,
	type FetchLike,
} from "./pidux-approval.ts";

const HOSTED = { PIDUX_HOSTED: "1", PIDUX_URL: "http://127.0.0.1:9", PIDUX_TOKEN: "t" };

// ── propose payload ───────────────────────────────────────────────────────

test("propose payload carries path/op/content/tool_call_id and no base hash", () => {
	const p = proposePayload({ path: "src/a.ts", content: "x\n", exists: true, toolCallId: "tc-1" });
	assert.deepEqual(p, { path: "src/a.ts", op: "edit", content: "x\n", tool_call_id: "tc-1" });
	assert.equal("base_sha256" in p, false, "the daemon owns the base hash and the hunks");

	const c = proposePayload({ path: "new.txt", content: "y\n", exists: false });
	assert.equal(c.op, "create");
	assert.equal("tool_call_id" in c, false, "no tool call id → no key at all");
});

test("edit proposals are rebuilt into a full buffer", () => {
	assert.equal(applyEdits("a\nb\nc\n", [{ oldText: "b", newText: "B" }]), "a\nB\nc\n");
	// sequential, in order
	assert.equal(
		applyEdits("a\nb\nc\n", [
			{ oldText: "a", newText: "A" },
			{ oldText: "b", newText: "B" },
		]),
		"A\nB\nc\n",
	);
	// a missing oldText must surface (the real tool errors; we must not invent
	// a buffer that silently drops the edit)
	assert.throws(() => applyEdits("a\n", [{ oldText: "nope", newText: "x" }]));
	assert.throws(() => applyEdits("a\n", [{ oldText: "a" } as any]));
});

// ── overlay ───────────────────────────────────────────────────────────────

test("overlay stores and serves proposed content", () => {
	const o = new Overlay();
	assert.equal(o.get("/abs/a.ts"), undefined);
	o.put("/abs/a.ts", "proposed\n");
	assert.equal(o.get("/abs/a.ts"), "proposed\n");
	assert.equal(o.size, 1);
	o.delete("/abs/a.ts");
	assert.equal(o.get("/abs/a.ts"), undefined);
});

test("overlay entries expire", () => {
	const o = new Overlay();
	o.put("/abs/a.ts", "stale?", 1_000);
	assert.equal(o.get("/abs/a.ts", 1_000 + 1000), "stale?");
	assert.equal(o.get("/abs/a.ts", 1_000 + 61_000), undefined, "pending content must not live forever");
});

// ── decisions ─────────────────────────────────────────────────────────────

const base = { hosted: true, executionMode: "involved", daemonDown: false };

test("auto mode and non-hosted sessions are untouched", () => {
	assert.deepEqual(
		decide({ ...base, executionMode: "auto", strategy: "virtual", toolName: "write" }),
		{ propose: false, block: false, overlay: false },
	);
	assert.deepEqual(
		decide({ ...base, hosted: false, strategy: "virtual", toolName: "write" }),
		{ propose: false, block: false, overlay: false },
	);
});

test("virtual strategy proposes, blocks the write and overlays reads", () => {
	assert.deepEqual(decide({ ...base, strategy: "virtual", toolName: "write" }), {
		propose: true,
		block: true,
		overlay: true,
	});
	assert.deepEqual(decide({ ...base, strategy: "virtual", toolName: "edit" }), {
		propose: true,
		block: true,
		overlay: true,
	});
	assert.deepEqual(decide({ ...base, strategy: "virtual", toolName: "read" }), {
		propose: false,
		block: false,
		overlay: true,
	});
});

test("worktree strategy proposes but never blocks (the agent is already isolated)", () => {
	assert.deepEqual(decide({ ...base, strategy: "worktree", toolName: "write" }), {
		propose: true,
		block: false,
		overlay: false,
	});
	assert.deepEqual(decide({ ...base, strategy: "worktree", toolName: "read" }), {
		propose: false,
		block: false,
		overlay: false,
	});
});

test("bash is never intercepted; an unreachable daemon files nothing but still refuses the write", () => {
	assert.deepEqual(decide({ ...base, strategy: "virtual", toolName: "bash" }), {
		propose: false,
		block: false,
		overlay: false,
	});
	// Refused, not allowed: the alternative is editing the repo unreviewed. pi
	// sees the block reason and can retry once the daemon is back.
	assert.deepEqual(decide({ ...base, strategy: "virtual", toolName: "write", daemonDown: true }), {
		propose: false,
		block: true,
		overlay: false,
	});
});

/**
 * The mode the daemon never confirmed is the interesting input. Guessing "auto"
 * there is the bug that made involved mode silently stop reviewing anything — a
 * wrong PIDUX_URL or a 401 looked exactly like an ungated session.
 */
test("an unconfirmed mode gates: only a confirmed 'auto' lets a write through", () => {
	const cases: Array<{
		name: string;
		in: Parameters<typeof decide>[0];
		want: ReturnType<typeof decide>;
	}> = [
		{
			name: "never asked, virtual",
			in: { hosted: true, executionMode: "", strategy: "", toolName: "write", daemonDown: false },
			want: { propose: true, block: true, overlay: true },
		},
		{
			name: "ask failed, virtual",
			in: { hosted: true, executionMode: "", strategy: "", toolName: "edit", daemonDown: true },
			want: { propose: false, block: true, overlay: false },
		},
		{
			name: "an unrecognised mode is not treated as auto",
			in: { hosted: true, executionMode: "invlved", strategy: "virtual", toolName: "write", daemonDown: false },
			want: { propose: true, block: true, overlay: true },
		},
		{
			name: "reads are overlaid, not blocked",
			in: { hosted: true, executionMode: "", strategy: "virtual", toolName: "read", daemonDown: false },
			want: { propose: false, block: false, overlay: true },
		},
		{
			name: "bash still runs free",
			in: { hosted: true, executionMode: "", strategy: "virtual", toolName: "bash", daemonDown: false },
			want: { propose: false, block: false, overlay: false },
		},
		{
			name: "an attached human-driven session is exempt even when confused",
			in: { hosted: false, executionMode: "", strategy: "virtual", toolName: "write", daemonDown: true },
			want: { propose: false, block: false, overlay: false },
		},
	];
	for (const tc of cases) {
		assert.deepEqual(decide(tc.in), tc.want, tc.name);
	}
});

// ── transport ─────────────────────────────────────────────────────────────

test("baseUrl and session mode come from the environment", async () => {
	assert.equal(baseUrl({ PIDUX_URL: "http://h:1//" }), "http://h:1");
	const seen: string[] = [];
	const f: FetchLike = async (url) => {
		seen.push(url);
		return { ok: true, status: 200, json: async () => ({ execution_mode: "involved", involved_strategy: "worktree" }) };
	};
	const m = await fetchSessionMode(f, "http://d", "tok", "s 1");
	assert.deepEqual(m, { execution_mode: "involved", involved_strategy: "worktree" });
	assert.deepEqual(seen, ["http://d/api/sessions/s%201"]);
	await assert.rejects(fetchSessionMode(async () => ({ ok: false, status: 500, json: async () => ({}) }), "http://d", "t", "s"));
});

test("proposeChange reports failure instead of throwing", async () => {
	assert.equal(await proposeChange(async () => { throw new Error("down"); }, "http://d", "t", "s", { path: "a", op: "create", content: "" }), false);
	assert.equal(await proposeChange(async () => ({ ok: false, status: 400, json: async () => ({ error: "nope" }) }), "http://d", "t", "s", { path: "a", op: "create", content: "" }), false);
	assert.equal(await proposeChange(async () => ({ ok: true, status: 200, json: async () => ({ id: "c1" }) }), "http://d", "t", "s", { path: "a", op: "create", content: "" }), true);
});

// ── the core, end to end ──────────────────────────────────────────────────

type Sent = { url: string; body?: any; init?: any };

function coreFor(opts: {
	mode: { execution_mode: string; involved_strategy: string };
	files?: Record<string, string>;
	failing?: boolean;
	/** flip to true to make the daemon report the proposals it holds as resolved */
	resolved?: boolean;
	/** the gate can propose but the pending list is unreachable */
	listFailing?: boolean;
	/** injectable clock: the pending list and the overlay are both time-boxed */
	now?: () => number;
}) {
	const sent: Sent[] = [];
	const cwd = "/project";
	// The list answer is derived from what was actually proposed, so a test that
	// proposes something and then reads it gets a daemon that agrees with itself.
	const proposed = new Set<string>();
	const f: FetchLike = async (url, init) => {
		sent.push({ url, body: init?.body ? JSON.parse(String(init.body)) : undefined, init });
		if (opts.failing || url.includes("/changes/propose")) {
			if (opts.failing) throw new Error("daemon down");
			proposed.add(String(JSON.parse(String(init?.body)).path));
			return { ok: true, status: 200, json: async () => ({ id: "chg" }) };
		}
		if (url.includes("/changes")) {
			if (opts.listFailing) throw new Error("daemon down");
			const rows = [...proposed].map(p => ({ path: p, status: opts.resolved ? "rejected" : "pending" }));
			return { ok: true, status: 200, json: async () => ({ changes: rows }) };
		}
		return { ok: true, status: 200, json: async () => opts.mode };
	};
	const core = createCore({
		env: { ...HOSTED },
		fetchImpl: f,
		cwd,
		sessionId: "s1",
		exists: (abs) => Object.prototype.hasOwnProperty.call(opts.files ?? {}, abs),
		readFile: (abs) => (opts.files ?? {})[abs] ?? "",
		now: opts.now,
	});
	return { core, sent, cwd };
}

test("virtual: write is blocked, proposed, and read from the overlay", async () => {
	const { core, sent } = coreFor({ mode: { execution_mode: "involved", involved_strategy: "virtual" } });
	const res = await core.handleToolCall("write", { path: "src/a.ts", content: "new\n" }, "tc-9");
	assert.equal(res?.block, true, "the real write must not run");
	const propose = sent.find((s) => s.url.includes("/changes/propose"));
	assert.ok(propose, "the proposal was POSTed");
	assert.equal(propose!.body.path, "src/a.ts");
	assert.equal(propose!.body.op, "create", "the file does not exist yet");
	assert.equal(propose!.body.content, "new\n");
	assert.equal(propose!.body.tool_call_id, "tc-9");

	const read = await core.handleToolResult("read", { path: "src/a.ts" });
	assert.ok(read?.content[0].text.includes("PROPOSED"), "reads say where the text came from");
	assert.ok(read!.content[0].text.includes("new\n"));
	// a path with nothing pending is left for the real read tool
	assert.equal(await core.handleToolResult("read", { path: "other.ts" }), undefined);
});

/**
 * The overlay caches what the daemon is holding, and only the daemon knows
 * whether it still is. Before this question was asked, rejecting a proposal left
 * the agent reading the rejected text as "the file" for up to OVERLAY_TTL_MS —
 * long enough to build on work the user had just thrown away.
 */
test("a proposal the user rejected stops being served as the file", async () => {
	const opts: Parameters<typeof coreFor>[0] = {
		mode: { execution_mode: "involved", involved_strategy: "virtual" },
		files: { "/project/notes.txt": "the real file\n" },
	};
	let t = 1_000;
	opts.now = () => t;
	const { core } = coreFor(opts);
	assert.equal((await core.handleToolCall("write", { path: "notes.txt", content: "proposed\n" }, "tc-1"))?.block, true);
	const held = await core.handleToolResult("read", { path: "notes.txt" });
	assert.ok(held?.content[0].text.includes("PROPOSED"), "while pending, the agent sees its own work");
	assert.ok(held!.content[0].text.includes("proposed\n"));

	opts.resolved = true; // the user pressed Reject
	t += 1_100; // the pending list is cached for a second; let that expire
	const after = await core.handleToolResult("read", { path: "notes.txt" });
	assert.equal(after, undefined, "a resolved proposal must not be handed over as the file");
	// and the stale entry is gone, not merely expired-by-time (well inside its minute)
	const asked = await core.handleToolResult("read", { path: "notes.txt" });
	assert.equal(asked, undefined, "the rejected buffer must stay gone");
});

test("a daemon that cannot be asked leaves the overlay standing", async () => {
	const { core } = coreFor({
		mode: { execution_mode: "involved", involved_strategy: "virtual" },
		listFailing: true,
	});
	await core.handleToolCall("write", { path: "a.ts", content: "1\n" }, "tc-1");
	const held = await core.handleToolResult("read", { path: "a.ts" });
	assert.ok(held?.content[0].text.includes("PROPOSED"), "an unreachable daemon is not evidence of a rejection");
});

test("the pending list is asked once per burst of reads, not once per read", async () => {
	const { core, sent } = coreFor({ mode: { execution_mode: "involved", involved_strategy: "virtual" } });
	await core.handleToolCall("write", { path: "a.ts", content: "1\n" }, "tc-1");
	for (let i = 0; i < 4; i++) {
		await core.handleToolResult("read", { path: "a.ts" });
	}
	const asks = sent.filter(s => s.url.includes("/changes") && !s.url.includes("/propose")).length;
	assert.ok(asks <= 2, `the gate asked for pending changes ${asks} times across 4 reads`);
	const served = await core.handleToolResult("read", { path: "a.ts" });
	assert.ok(served?.content[0].text.includes("1\n"), "caching must not cost the agent its own pending work");
});

test("virtual: editing an existing file proposes an edit built from the real buffer", async () => {
	const { core, sent } = coreFor({
		mode: { execution_mode: "involved", involved_strategy: "virtual" },
		files: { "/project/keep.ts": "a\nb\n" },
	});
	const res = await core.handleToolCall("edit", { path: "keep.ts", edits: [{ oldText: "b", newText: "B" }] });
	assert.equal(res?.block, true);
	const body = sent.find((s) => s.url.includes("/changes/propose"))!.body;
	assert.equal(body.op, "edit");
	assert.equal(body.content, "a\nB\n");
});

test("worktree: write is proposed and allowed through", async () => {
	const { core, sent } = coreFor({ mode: { execution_mode: "involved", involved_strategy: "worktree" } });
	const res = await core.handleToolCall("write", { path: "a.ts", content: "x\n" });
	assert.equal(res, undefined, "the agent is already isolated — let the write happen");
	assert.ok(sent.some((s) => s.url.includes("/changes/propose")));
	// no overlay in worktree mode: the disk is the truth
	assert.equal(await core.handleToolResult("read", { path: "a.ts" }), undefined);
});

test("auto: nothing is proposed, nothing is blocked", async () => {
	const { core, sent } = coreFor({ mode: { execution_mode: "auto", involved_strategy: "virtual" } });
	assert.equal(await core.handleToolCall("write", { path: "a.ts", content: "x\n" }), undefined);
	assert.equal(sent.filter((s) => s.url.includes("/changes/propose")).length, 0);
});

test("daemon down: the gate fails open and never blocks the agent", async () => {
	const { core } = coreFor({
		mode: { execution_mode: "involved", involved_strategy: "virtual" },
		failing: true,
	});
	// the session-mode lookup itself fails → unknown mode → no interception
	assert.equal(await core.handleToolCall("write", { path: "a.ts", content: "x\n" }), undefined);
	assert.equal(await core.handleToolResult("read", { path: "a.ts" }), undefined);
});

test("daemon dies mid-session: a failed propose unblocks the next writes", async () => {
	let proposeShouldFail = false;
	const cwd = "/project";
	const f: FetchLike = async (url) => {
		if (url.includes("/changes/propose")) {
			if (proposeShouldFail) throw new Error("daemon went away");
			return { ok: true, status: 200, json: async () => ({ id: "c" }) };
		}
		return { ok: true, status: 200, json: async () => ({ execution_mode: "involved", involved_strategy: "virtual" }) };
	};
	const core = createCore({
		env: { ...HOSTED },
		fetchImpl: f,
		cwd,
		sessionId: "s1",
		exists: () => false,
		readFile: () => "",
	});
	assert.equal((await core.handleToolCall("write", { path: "a.ts", content: "x\n" }))?.block, true);
	proposeShouldFail = true;
	assert.equal(await core.handleToolCall("write", { path: "b.ts", content: "y\n" }), undefined, "must not lose the agent's write");
});

test("a broken edit proposal is left to the real tool", async () => {
	const { core, sent } = coreFor({
		mode: { execution_mode: "involved", involved_strategy: "virtual" },
		files: { "/project/x.ts": "a\n" },
	});
	// oldText not found: pi's edit tool reports that itself — we stay out of it
	assert.equal(await core.handleToolCall("edit", { path: "x.ts", edits: [{ oldText: "zzz", newText: "q" }] }), undefined);
	assert.equal(sent.filter((s) => s.url.includes("/changes/propose")).length, 0);
});

test("paths are resolved against the session cwd and sent daemon-relative", async () => {
	const { core, sent } = coreFor({ mode: { execution_mode: "involved", involved_strategy: "virtual" } });
	await core.handleToolCall("write", { path: "sub/../a.ts", content: "x\n" });
	const body = sent.find((s) => s.url.includes("/changes/propose"))!.body;
	assert.equal(body.path, "a.ts", "must be a clean root-relative path (resolveEditPath's rules)");
	assert.equal(body.op, "create");
});
