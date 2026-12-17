/**
 * pidux-approval — review gate for protocol-v2 §4 "involved" mode.
 *
 * When a daemon-hosted child (`PIDUX_HOSTED=1`) belongs to an involved
 * session, the agent's write/edit calls are proposed to the daemon as
 * `proposed_changes` instead of hitting disk:
 *
 *   virtual  — the call is BLOCKED (the file must not change while the change
 *              is pending) and a read of that path is served from an in-memory
 *              overlay, so the agent still sees its own pending work.
 *   worktree — the child already runs in an ephemeral git worktree, so the
 *              write is allowed through and only the proposal is recorded.
 *
 * It stays out of the way completely when it is not a hosted child, or when the
 * daemon has confirmed the session is in "auto" mode. An unconfirmed mode gates:
 * the gate fails CLOSED. Guessing "auto" when the daemon did not answer is what
 * made involved mode silently stop reviewing anything (wrong port or a 401 and
 * the agent edited the repo while the pane still said "involved"), and a hosted
 * child with no reachable daemon has no prompts to answer, so refusing a write
 * wedges nothing — pi sees the reason and can retry.
 *
 * Hook names are pi 1.8's own: `tool_call` can return {block:true, reason}
 * (docs/extensions.md, "Tool Events"); `tool_result` can replace the result
 * content, which is how the read overlay is served without redefining the
 * read tool.
 *
 * Daemon discovery matches pidux-extensions/pidux.ts: PIDUX_URL / PIDUX_TOKEN (falling
 * back to ~/.config/pidux/config.json).
 */
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";

export type Op = "create" | "edit" | "delete";

export type ProposePayload = {
	path: string;
	op: Op;
	tool_call_id?: string;
	content?: string;
};

/**
 * The POST body for /changes/propose. base_sha256 is deliberately absent: the
 * daemon is the only thing allowed to compute hunks (protocol-v2 §4), so it
 * also owns the base hash — a client-supplied one would only ever be a stale
 * guess about a file the agent may have touched since.
 */
export function proposePayload(args: {
	path: string;
	content: string;
	exists: boolean;
	toolCallId?: string;
}): ProposePayload {
	const p: ProposePayload = { path: args.path, op: args.exists ? "edit" : "create", content: args.content };
	if (args.toolCallId) p.tool_call_id = args.toolCallId;
	return p;
}

/**
 * Rebuild the buffer the `edit` tool would have written: pi's edit tool takes
 * `edits: [{oldText, newText}]`, and the daemon needs the whole proposed
 * buffer to diff. Throws when an oldText is not found — that is the same
 * failure the real tool would report, so it must not be swallowed.
 */
export function applyEdits(
	current: string,
	edits: Array<{ oldText: string; newText: string }>,
): string {
	let out = current;
	for (const e of edits ?? []) {
		if (typeof e?.oldText !== "string" || typeof e?.newText !== "string") {
			throw new Error("edit needs oldText and newText");
		}
		if (!out.includes(e.oldText)) throw new Error("oldText not found in the file");
		out = out.replace(e.oldText, e.newText);
	}
	return out;
}

export type OverlayEntry = { content: string; at: number };

/**
 * Pending writes, visible to the agent's own reads. Before each read the gate
 * asks the daemon whether that path still has a pending proposal, so a human
 * pressing Reject is noticed within PENDING_TTL_MS. This TTL is the backstop for
 * the case where that question cannot be answered at all (daemon unreachable):
 * an entry must not outlive a daemon that is down for an hour and then tell the
 * agent about a change nobody is holding any more.
 * shortcut: staleness bounded by the pending-list cache (1s), exact delivery
 * would need a hub `proposed_change` subscription on /ext/ws.
 */
export const OVERLAY_TTL_MS = 60_000;

export class Overlay {
	private m = new Map<string, OverlayEntry>();

	put(absPath: string, content: string, at = Date.now()): void {
		this.m.set(absPath, { content, at });
	}

	get(absPath: string, now = Date.now()): string | undefined {
		const e = this.m.get(absPath);
		if (!e) return undefined;
		if (now - e.at > OVERLAY_TTL_MS) {
			this.m.delete(absPath);
			return undefined;
		}
		return e.content;
	}

	delete(absPath: string): void {
		this.m.delete(absPath);
	}

	clear(): void {
		this.m.clear();
	}

	get size(): number {
		return this.m.size;
	}
}

export type GateInput = {
	hosted: boolean;
	executionMode: string;
	strategy: string;
	toolName: string;
	/** the daemon did not answer recently — proposals cannot be filed, so refuse */
	daemonDown: boolean;
};

export type GateDecision = {
	/** post a proposal to the daemon */
	propose: boolean;
	/** stop the real tool from running */
	block: boolean;
	/** serve reads of this path from the overlay */
	overlay: boolean;
};

/**
 * The whole policy, as a pure function: interception is per tool and per
 * strategy. Only a mode the daemon actually confirmed as "auto" lets a write
 * through — see the note on the initial mode value in createGate.
 */
export function decide(i: GateInput): GateDecision {
	const none: GateDecision = { propose: false, block: false, overlay: false };
	if (!i.hosted) return none;
	// A confirmed "auto" is the only pass. An empty mode means the ask never
	// succeeded, and guessing "auto" there is how involved mode shipped silently
	// disabled: a 401 or an unreachable daemon left the child believing it was
	// ungated, so it edited the repo while the UI still read "involved". Guessing
	// the safe side costs nothing here — a hosted child is driven by the daemon,
	// so when the daemon is down there are no prompts to answer anyway.
	if (i.executionMode === "auto") return none;
	const virtual = i.strategy !== "worktree";
	if (i.toolName === "write" || i.toolName === "edit") {
		// Nothing can be proposed to a daemon that is not there, so the write is
		// refused rather than dropped: pi sees the block reason and can retry.
		return { propose: !i.daemonDown, block: virtual, overlay: virtual && !i.daemonDown };
	}
	if (i.toolName === "read") return { propose: false, block: false, overlay: virtual };
	// bash and friends can also write; in worktree strategy they are already
	// isolated, and in virtual mode blocking them would break ordinary agent
	// work — protocol-v2 §4 scopes interception to write/edit.
	return none;
}

// ── daemon transport ──────────────────────────────────────────────────────

export type FetchLike = (
	url: string,
	init?: Record<string, unknown>,
) => Promise<{ ok: boolean; status: number; json(): Promise<any> }>;

export type SessionMode = { execution_mode: string; involved_strategy: string };

export function readToken(env: NodeJS.ProcessEnv = process.env): string | undefined {
	if (env.PIDUX_TOKEN) return env.PIDUX_TOKEN;
	try {
		const dir = env.XDG_CONFIG_HOME || path.join(os.homedir(), ".config");
		const cfg = JSON.parse(fs.readFileSync(path.join(dir, "pidux", "config.json"), "utf8"));
		return cfg.token;
	} catch {
		return undefined;
	}
}

export function baseUrl(env: NodeJS.ProcessEnv = process.env): string {
	return (env.PIDUX_URL || "http://127.0.0.1:8790").replace(/\/+$/, "");
}

/**
 * The daemon-relative paths that still have a PENDING proposal. Throws on any
 * failure like fetchSessionMode does, so the caller decides what unknown means.
 */
export async function pendingChangePaths(
	fetchImpl: FetchLike,
	base: string,
	token: string | undefined,
	sessionId: string,
): Promise<Set<string>> {
	const r = await fetchImpl(`${base}/api/sessions/${encodeURIComponent(sessionId)}/changes`, {
		headers: { authorization: "Bearer " + (token ?? "") },
	});
	if (!r.ok) throw new Error(`changes lookup http ${r.status}`);
	const j = await r.json();
	const rows = Array.isArray(j?.changes) ? j.changes : Array.isArray(j) ? j : [];
	const out = new Set<string>();
	for (const c of rows) {
		if (c?.status === "pending" && typeof c?.path === "string") out.add(c.path);
	}
	return out;
}

/**
 * GET /api/sessions/{id}. Throws on any failure — the caller decides what a
 * failure means (it means "gate open, do not block").
 */
export async function fetchSessionMode(
	fetchImpl: FetchLike,
	base: string,
	token: string | undefined,
	sessionId: string,
): Promise<SessionMode> {
	const r = await fetchImpl(`${base}/api/sessions/${encodeURIComponent(sessionId)}`, {
		headers: { authorization: "Bearer " + (token ?? "") },
	});
	if (!r.ok) throw new Error(`session lookup http ${r.status}`);
	const j = await r.json();
	return {
		execution_mode: String(j?.execution_mode ?? "auto"),
		involved_strategy: String(j?.involved_strategy ?? "virtual"),
	};
}

/** POST /api/sessions/{id}/changes/propose. Returns false if it did not land. */
export async function proposeChange(
	fetchImpl: FetchLike,
	base: string,
	token: string | undefined,
	sessionId: string,
	payload: ProposePayload,
): Promise<boolean> {
	try {
		const r = await fetchImpl(
			`${base}/api/sessions/${encodeURIComponent(sessionId)}/changes/propose`,
			{
				method: "POST",
				headers: { "content-type": "application/json", authorization: "Bearer " + (token ?? "") },
				body: JSON.stringify(payload),
			},
		);
		return r.ok;
	} catch {
		return false;
	}
}

// ── the testable core ─────────────────────────────────────────────────────

export type CoreDeps = {
	env: NodeJS.ProcessEnv;
	fetchImpl: FetchLike;
	cwd: string;
	sessionId: string;
	/** exists/readFile are injected so the gate is testable without a disk */
	exists: (abs: string) => boolean;
	readFile: (abs: string) => string;
	now?: () => number;
};

const MODE_TTL_MS = 1500;
const DOWN_MS = 10_000;

/**
 * One gate per session. handleToolCall / handleToolResult are the whole
 * runtime surface; the pi wiring below just feeds them.
 */
export function createCore(deps: CoreDeps) {
	const overlay = new Overlay();
	const now = deps.now ?? (() => Date.now());
	// Deliberately NOT "auto": see decide(). A value here would mean a child that
	// never reached the daemon believed it was exempt from review.
	let mode: SessionMode = { execution_mode: "", involved_strategy: "" };
	let modeAt = -Infinity;
	let downUntil = 0;
	const base = baseUrl(deps.env);
	const token = readToken(deps.env);

	async function currentMode(): Promise<SessionMode> {
		if (now() - modeAt > MODE_TTL_MS) {
			try {
				mode = await fetchSessionMode(deps.fetchImpl, base, token, deps.sessionId);
				modeAt = now();
				downUntil = 0;
			} catch {
				// Keep whatever mode was last confirmed (empty until the first
				// success) and stop hammering a daemon that is not answering.
				modeAt = now();
				downUntil = now() + DOWN_MS;
			}
		}
		return mode;
	}

	// Which paths the daemon still holds a pending proposal for. Cached because a
	// burst of reads is normal and a round trip per read is not.
	const PENDING_TTL_MS = 1_000;
	let pendingAt = -Infinity;
	let pendingSet: Set<string> | undefined;

	async function stillPending(rel: string): Promise<boolean> {
		if (!pendingSet || now() - pendingAt > PENDING_TTL_MS) {
			try {
				pendingSet = await pendingChangePaths(deps.fetchImpl, base, token, deps.sessionId);
				pendingAt = now();
			} catch {
				return true; // unknown is not "resolved"; the overlay stands
			}
		}
		return pendingSet.has(rel);
	}

	function absOf(rel: unknown): string | undefined {
		if (typeof rel !== "string" || rel === "") return undefined;
		return path.isAbsolute(rel) ? path.normalize(rel) : path.resolve(deps.cwd, rel);
	}

	/** root-relative path as the daemon wants it (resolveEditPath's rules) */
	function relOf(abs: string): string {
		return path.relative(deps.cwd, abs).split(path.sep).join("/");
	}

	async function handleToolCall(
		toolName: string,
		input: any,
		toolCallId?: string,
	): Promise<{ block: true; reason: string } | undefined> {
		if (!isToolIntercepted(toolName)) return undefined;
		const m = await currentMode();
		const d = decide({
			hosted: deps.env.PIDUX_HOSTED === "1",
			executionMode: m.execution_mode,
			strategy: m.involved_strategy,
			toolName,
			daemonDown: now() < downUntil,
		});
		if (!d.propose && !d.overlay) return undefined;

		const abs = absOf(input?.path);
		if (!abs) return undefined;
		const exists = deps.exists(abs);
		let content: string | undefined;
		try {
			if (toolName === "write") content = String(input?.content ?? "");
			else content = applyEdits(exists ? deps.readFile(abs) : "", input?.edits ?? []);
		} catch (err: any) {
			// Let the real tool produce the normal error (e.g. oldText not found)
			// rather than inventing our own failure mode.
			return undefined;
		}

		const ok = await proposeChange(deps.fetchImpl, base, token, deps.sessionId, proposePayload({
			path: relOf(abs),
			content: content ?? "",
			exists,
			toolCallId,
		}));
		if (!ok) {
			downUntil = now() + DOWN_MS;
			return undefined; // fail open
		}
		if (d.overlay && content !== undefined) overlay.put(abs, content, now());
		if (!d.block) return undefined;
		if (!d.propose) {
			// Nothing could be filed. Say so plainly — a refused write that looks
			// like a review hold sends someone hunting through the wrong code.
			return {
				block: true,
				reason:
					`pidux: the write to ${relOf(abs)} was refused because this session's review mode could not ` +
					`be confirmed (the daemon at ${base} did not answer) and guessing "auto" would edit the repo ` +
					`unreviewed. Check that PIDUX_URL/PIDUX_TOKEN point at the daemon that launched this session, ` +
					`then retry the edit.`,
			};
		}
		return {
			block: true,
			reason:
				`pidux: the change to ${relOf(abs)} was proposed for review and the write was blocked; ` +
				`the file on disk is unchanged until the user accepts it (reading it shows the proposed content).`,
		};
	}

	async function handleToolResult(
		toolName: string,
		input: any,
	): Promise<{ content: Array<{ type: "text"; text: string }> } | undefined> {
		if (toolName !== "read") return undefined;
		const abs = absOf(input?.path);
		if (!abs) return undefined;
		const pending = overlay.get(abs, now());
		if (pending === undefined) return undefined;
		// The overlay is a cache of work the daemon is holding, and the daemon is
		// the only one who knows whether it still is. Without this question the
		// OVERLAY_TTL_MS window keeps telling the agent that a rejected proposal is
		// "the file" for up to a minute, which is long enough for it to build on
		// work the user just threw away. If the daemon cannot be reached the cache
		// stands: the write is still blocked, so the agent seeing its own pending
		// work is at least the consistent view.
		if (!(await stillPending(relOf(abs)))) {
			overlay.delete(abs);
			return undefined; // resolved since it was proposed — let the real read answer
		}
		return {
			content: [
				{
					type: "text",
					text:
						`[pidux] ${relOf(abs)} has a pending proposed change; the text below is the PROPOSED ` +
						`content, not what is on disk (the user has not accepted it yet).\n\n${pending}`,
				},
			],
		};
	}

	return { handleToolCall, handleToolResult, overlay, decideFor: decide };
}

function isToolIntercepted(toolName: string): boolean {
	return toolName === "write" || toolName === "edit";
}

// ── pi wiring ─────────────────────────────────────────────────────────────

export default function (pi: ExtensionAPI) {
	if (process.env.PIDUX_HOSTED !== "1") return; // attached sessions are driven by a human at a keyboard

	let core: ReturnType<typeof createCore> | null = null;
	const cores = new Map<string, ReturnType<typeof createCore>>();

	function coreFor(ctx: ExtensionContext) {
		const sid = ctx.sessionManager.getSessionId();
		let c = cores.get(sid);
		if (!c) {
			const f = (globalThis as any).fetch;
			if (!f) return null;
			c = createCore({
				env: process.env,
				fetchImpl: f as FetchLike,
				cwd: ctx.cwd,
				sessionId: sid,
				exists: (abs) => fs.existsSync(abs),
				readFile: (abs) => fs.readFileSync(abs, "utf8"),
			});
			cores.set(sid, c);
		}
		core = c;
		return c;
	}

	pi.on("tool_call", async (event, ctx) => {
		if (!isToolIntercepted(event.toolName)) return undefined;
		try {
			const c = coreFor(ctx);
			if (!c) return undefined;
			return await c.handleToolCall(event.toolName, (event as any).input, event.toolCallId);
		} catch {
			return undefined; // never wedge the agent on an extension bug
		}
	});

	pi.on("tool_result", async (event, ctx) => {
		if (event.toolName !== "read") return undefined;
		try {
			const c = coreFor(ctx);
			if (!c) return undefined;
			return await c.handleToolResult(event.toolName, (event as any).input);
		} catch {
			return undefined;
		}
	});

	pi.on("session_start", async () => {
		// a fresh session must not inherit another session's pending buffers
		core?.overlay.clear();
	});
}
