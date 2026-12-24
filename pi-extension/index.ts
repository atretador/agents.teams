/**
 * agents.teams integration for pi.
 *
 * - Talks to the broker over HTTP on a unix socket (POST /rpc, header X-AT-Agent).
 * - Spawned worker (env AT_AGENT_ID): uses that identity, no inbox loop (the broker
 *   adapter drives the worker over pi RPC).
 * - Attached session: register {harness:"pi"} on session_start, unregister on shutdown,
 *   and a background `wait {me:true}` loop that injects inbox events as follow-up/steer messages.
 * - Broker down: no tools are registered, nothing is injected, pi starts normally.
 *   `/teams` retries the connection.
 */
import * as http from "node:http";
import * as path from "node:path";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { StringEnum } from "@earendil-works/pi-ai";
import { Type } from "typebox";

const CUSTOM_TYPE = "agents-teams";
const MAX_TEXT = 40000;

function socketPath(): string {
	if (process.env.AT_SOCKET) return process.env.AT_SOCKET;
	const rt = process.env.XDG_RUNTIME_DIR || `/run/user/${process.getuid?.() ?? 1000}`;
	return path.join(rt, "agents-teams", "broker.sock");
}

class RpcError extends Error {
	constructor(public code: string, message: string) {
		super(message);
	}
}

const DOWN = "agents.teams broker is not running (cannot reach " + "the broker socket). Start it with: systemctl --user start agents-teams";

/** One JSON-RPC-ish call to the broker. Throws RpcError (code "unreachable" if the socket is down). */
function rpc(
	method: string,
	params: Record<string, unknown>,
	agent: string | undefined,
	opts: { timeoutMs?: number; signal?: AbortSignal; unref?: boolean } = {},
): Promise<any> {
	return new Promise((resolve, reject) => {
		const body = JSON.stringify({ method, params });
		const headers: Record<string, string | number> = {
			"Content-Type": "application/json",
			"Content-Length": Buffer.byteLength(body),
		};
		if (agent) headers["X-AT-Agent"] = agent;
		const req = http.request({ socketPath: socketPath(), path: "/rpc", method: "POST", headers }, (res) => {
			const chunks: Buffer[] = [];
			res.on("data", (c) => chunks.push(c));
			res.on("end", () => {
				const text = Buffer.concat(chunks).toString("utf8");
				if (res.statusCode && res.statusCode >= 300 && res.statusCode !== 200) {
					return reject(new RpcError("http_" + res.statusCode, text.slice(0, 200) || "HTTP " + res.statusCode));
				}
				let j: any;
				try {
					j = JSON.parse(text);
				} catch {
					return reject(new RpcError("internal", "bad reply from broker: " + text.slice(0, 200)));
				}
				if (j.error) return reject(new RpcError(j.error.code ?? "internal", j.error.message ?? "error"));
				resolve(j.result);
			});
			res.on("error", (e) => reject(new RpcError("unreachable", String(e))));
		});
		req.on("error", (e: any) => {
			if (opts.signal?.aborted) return reject(new RpcError("aborted", "aborted"));
			reject(new RpcError("unreachable", e?.code ?? String(e)));
		});
		if (opts.timeoutMs) req.setTimeout(opts.timeoutMs, () => req.destroy(new Error("timeout")));
		if (opts.signal) {
			if (opts.signal.aborted) req.destroy();
			else opts.signal.addEventListener("abort", () => req.destroy(), { once: true });
		}
		// Long polls must never keep the pi process alive on their own.
		if (opts.unref) req.on("socket", (sock) => sock.unref());
		req.end(body);
	});
}

function asText(v: unknown): string {
	let s = typeof v === "string" ? v : JSON.stringify(v ?? {}, null, 2);
	if (s.length > MAX_TEXT) s = s.slice(0, MAX_TEXT) + `\n... [truncated ${s.length - MAX_TEXT} chars]`;
	return s;
}

const opt = <T extends import("typebox").TSchema>(t: T) => Type.Optional(t);
const S = (description: string) => Type.String({ description });
const OS = (description: string) => Type.Optional(Type.String({ description }));
const ON = (description: string) => Type.Optional(Type.Number({ description }));
const OB = (description: string) => Type.Optional(Type.Boolean({ description }));

interface ToolSpec {
	name: string;
	label: string;
	description: string;
	method: string;
	parameters: any;
	/** Map tool params to RPC params (default identity). */
	map?: (p: any) => Record<string, unknown>;
	/** Per-call timeout (ms) for the HTTP request. */
	timeoutMs?: (p: any) => number | undefined;
}

const TOOLS: ToolSpec[] = [
	{
		name: "at_guide",
		label: "Teams guide",
		method: "guide",
		description:
			"agents.teams: read the live delegation guidance (editable by the user), the roles you may delegate to, what you are allowed to do, and lease hints. Call this BEFORE delegating and follow it.",
		parameters: Type.Object({}),
	},
	{
		name: "at_project_register",
		label: "Register project",
		method: "project.register",
		description:
			"agents.teams: register the project you work in. You need one to lease, post or delegate; a call that answers no_project tells you so. Without arguments it registers the repository you were started in, under its folder's name. Pass `dir` when you work on a project in another folder than that. If the folder is registered already, nothing changes. New projects have no caps; only the user sets those, and whether the project may use subagents.",
		parameters: Type.Object({
			dir: OS("Absolute folder of the project (default: yours)."),
			name: OS("Name for it (default: the folder's name)."),
		}),
	},
	{
		name: "at_status",
		label: "Teams status",
		method: "status",
		description:
			"agents.teams: snapshot of agents (with your own id), projects with their caps and what they lease, open tasks, leases, resources, pending approvals, recent ops posts, and whether all workers are paused.",
		parameters: Type.Object({}),
	},
	{
		name: "at_delegate",
		label: "Delegate",
		method: "delegate",
		description:
			"agents.teams: hand a task to another agent. Give exactly one of `role` (a role from at_guide) or `to` (a live agent id). Returns {task_id, state, agent_id?, reason?}; state may be running, queued (waits for capacity), pending_approval, backlog, busy (no model for the role has capacity right now and nothing was created: do the work yourself or try later) or denied. The result arrives later in your inbox as a task.result event. Do not delegate back to the agent that delegated to you.",
		parameters: Type.Object({
			task: S("Self-contained task description for the worker (it has none of your context)."),
			role: OS("Role name granted to you (see at_guide). Exclusive with `to`."),
			to: OS("Live agent id to hand the task to. Exclusive with `role`."),
			title: OS("Short card title."),
			project_dir: OS("Absolute project directory the worker should operate in."),
			queue: opt(Type.Boolean({ description: "When nothing has capacity: true waits in the queue, false returns busy. Default: when_full from at_guide." })),
		}),
	},
	{
		name: "at_send",
		label: "Send message",
		method: "send",
		description:
			"agents.teams: send a message to an agent id, or to `user` (the human, shown on the dashboard). mode: prompt (default), steer (interrupt soon) or follow_up (when idle).",
		parameters: Type.Object({
			to: S("Agent id or 'user'."),
			text: S("Message text."),
			mode: opt(StringEnum(["prompt", "steer", "follow_up"] as const)),
			task_id: OS("Related task id."),
		}),
	},
	{
		name: "at_inbox",
		label: "Inbox",
		method: "inbox",
		description:
			"agents.teams: read events addressed to you (messages, answers, questions, task results, approval decisions). Pass the returned `cursor` as `since` next time to get only new ones.",
		parameters: Type.Object({ since: ON("Cursor returned by a previous at_inbox call.") }),
	},
	{
		name: "at_wait",
		label: "Wait for events",
		method: "wait",
		description:
			"agents.teams: block (max 90 s per call) until an event arrives. Use `me:true` for your own inbox, or `ids` to watch specific tasks/agents. Returns {events, cursor, timed_out}; pass cursor back to continue. Prefer finishing other work and relying on injected inbox messages over blocking here.",
		parameters: Type.Object({
			ids: opt(Type.Array(Type.String(), { description: "Task or agent ids to watch." })),
			me: OB("Match events in your own inbox."),
			cursor: ON("Only events after this cursor."),
			timeout_s: ON("Seconds to wait (default 60, capped at 90)."),
		}),
		map: (p) => ({ ...p, timeout_s: Math.min(p.timeout_s ?? 60, 90) }),
		timeoutMs: (p) => (Math.min(p.timeout_s ?? 60, 90) + 15) * 1000,
	},
	{
		name: "at_ask",
		label: "Ask",
		method: "ask",
		description:
			"agents.teams: ask `user` or another agent a question. Returns {question_id}; the answer arrives as an `answer` event in your inbox. Use options for multiple choice.",
		parameters: Type.Object({
			to: S("'user' or an agent id."),
			question: S("The question."),
			options: opt(Type.Array(Type.String(), { description: "Optional answer choices." })),
			task_id: OS("Related task id."),
		}),
	},
	{
		name: "at_answer",
		label: "Answer",
		method: "answer",
		description: "agents.teams: answer a question someone asked you (a `question` event in your inbox).",
		parameters: Type.Object({ question_id: S("Question id from the question event."), text: S("Your answer.") }),
	},
	{
		name: "at_task_create",
		label: "Create task",
		method: "task.create",
		description: "agents.teams: create a card on the board in state backlog (does not start any agent; use at_delegate for that).",
		parameters: Type.Object({
			title: S("Card title."),
			body: OS("Details."),
			project_dir: OS("Project directory."),
			role: OS("Role intended to do it."),
		}),
	},
	{
		name: "at_task_update",
		label: "Update task",
		method: "task.update",
		description:
			"agents.teams: update a task: state (backlog, queued, pending_approval, working, needs_user, done), title, body, outcome. Workers set state done with an outcome when finished.",
		parameters: Type.Object({
			id: S("Task id."),
			state: OS("New state."),
			title: OS("New title."),
			body: OS("New body."),
			outcome: OS("Outcome summary."),
		}),
	},
	{
		name: "at_task_comment",
		label: "Comment on task",
		method: "task.comment",
		description: "agents.teams: add a comment to a task's thread.",
		parameters: Type.Object({ id: S("Task id."), text: S("Comment text.") }),
	},
	{
		name: "at_task_claim",
		label: "Claim task",
		method: "task.claim",
		description: "agents.teams: assign a board task to yourself and set it to working.",
		parameters: Type.Object({ id: S("Task id.") }),
	},
	{
		name: "at_task_get",
		label: "Get task",
		method: "task.get",
		description: "agents.teams: get a task with its comment thread and events.",
		parameters: Type.Object({ id: S("Task id.") }),
	},
	{
		name: "at_post",
		label: "Post",
		method: "post",
		description: "agents.teams: post to a channel: `ops` (operations log), `lobby`, or `task:<id>`.",
		parameters: Type.Object({ channel: S("ops | lobby | task:<id>"), text: S("Text.") }),
	},
	{
		name: "at_lease_acquire",
		label: "Acquire lease",
		method: "lease.acquire",
		description:
			"agents.teams: acquire a lease on a shared resource (e.g. gpu, cpu threads) BEFORE heavy work. Returns {granted, lease?, reason?, holders?, available?}. `available` says what is left: `project` counts all sessions of your project together against the cap the user set, `machine` is everybody. Go by those numbers, not by a limit you were told earlier. Counted resources may be granted partially (>= min). Release it with at_lease_release when done; renew with at_lease_renew for long jobs.",
		parameters: Type.Object({
			resource: S("Resource name from at_guide / at_status."),
			reason: S("Why you need it (shown to the user)."),
			amount: ON("Units wanted for counted resources."),
			min: ON("Lowest acceptable amount."),
			exclusive: OB("Require exclusive use."),
			ttl_s: ON("Lease lifetime in seconds (default 900)."),
			wait_s: ON("Seconds to wait in the queue (default 0 = no wait)."),
		}),
		timeoutMs: (p) => ((p.wait_s ?? 0) + 15) * 1000,
	},
	{
		name: "at_lease_renew",
		label: "Renew lease",
		method: "lease.renew",
		description:
			"agents.teams: extend a lease you hold before it expires, or give part of it back: with `amount` you keep only that much, which is what to do when you need less now or when your project is over its cap (`available.note` says so).",
		parameters: Type.Object({
			id: S("Lease id."),
			ttl_s: ON("New ttl in seconds from now (default 900; with amount: unchanged unless given)."),
			amount: ON("Keep only this much of it."),
		}),
	},
	{
		name: "at_lease_release",
		label: "Release lease",
		method: "lease.release",
		description: "agents.teams: release a lease as soon as the heavy work is done.",
		parameters: Type.Object({ id: S("Lease id.") }),
	},
	{
		name: "at_lease_status",
		label: "Lease status",
		method: "lease.status",
		description: "agents.teams: list resources, current lease holders, and each project's caps and use.",
		parameters: Type.Object({}),
	},
	{
		name: "at_abort",
		label: "Abort worker",
		method: "abort",
		description: "agents.teams: abort a spawned worker's current turn (it stays alive).",
		parameters: Type.Object({ id: S("Agent id.") }),
	},
	{
		name: "at_close",
		label: "Close worker",
		method: "close",
		description: "agents.teams: terminate a spawned worker you no longer need.",
		parameters: Type.Object({ id: S("Agent id.") }),
	},
	{
		name: "at_transcript",
		label: "Transcript",
		method: "transcript",
		description: "agents.teams: recent activity events (text, tool calls, usage) of an agent.",
		parameters: Type.Object({ id: S("Agent id."), last_n: ON("How many events (default 50).") }),
	},
];

/** One-line human summary of an inbox event. */
function describeEvent(ev: any): string {
	const d = ev?.data ?? {};
	const who = (a?: string) => (a ? a : "unknown");
	const str = (v: unknown) => (typeof v === "string" ? v : v == null ? "" : JSON.stringify(v));
	switch (ev?.type) {
		case "task.result": {
			const label = d.agent_label || (d.role && d.harness ? `${d.role} on ${d.harness}` : d.role || d.harness || "");
			const head = `Task ${ev.task ?? d.task_id ?? "?"} ${d.outcome ? "finished (" + d.outcome + ")" : "finished"}`;
			return `${head}${label ? ` (${label}${ev.agent ? " " + ev.agent : ""})` : ev.agent ? ` (${ev.agent})` : ""}: ${str(d.result ?? d.text ?? d.summary)}`;
		}
		case "question": {
			const opts = Array.isArray(d.options) && d.options.length ? ` Options: ${d.options.join(" | ")}.` : "";
			return `Question ${d.question_id ?? d.id ?? ""} from ${who(ev.agent)}${ev.task ? ` (task ${ev.task})` : ""}: ${str(d.question ?? d.text)}${opts} Reply with at_answer.`;
		}
		case "answer":
			return `Answer to your question ${d.question_id ?? ""} from ${who(ev.agent)}: ${str(d.text ?? d.answer)}`;
		case "message":
			return `Message from ${who(ev.agent)}${ev.task ? ` (task ${ev.task})` : ""}: ${str(d.text)}`;
		case "approval.decided":
			return `Approval ${d.approval_id ?? d.id ?? ""} decided: ${str(d.decision ?? d.state)}${d.summary ? " (" + d.summary + ")" : ""}`;
		default:
			return `${ev?.type}: ${str(d)}`;
	}
}

function isUrgent(ev: any): boolean {
	const d = ev?.data ?? {};
	return d.urgent === true || d.mode === "steer";
}

function formatStatus(st: any, me?: string): string {
	const L: string[] = [];
	L.push(`agents.teams  you=${me ?? "?"}${st.paused ? "  ALL WORKERS PAUSED" : ""}`);
	const agents: any[] = st.agents ?? [];
	const projects: any[] = st.projects ?? [];
	L.push("", `Projects (${projects.length})`);
	for (const p of projects) {
		const res = [...new Set([...Object.keys(p.caps ?? {}), ...Object.keys(p.used ?? {})])].sort();
		const use = res.map((r) => `${r} ${p.used?.[r] ?? 0}${p.caps?.[r] ? "/" + p.caps[r] : ""}`).join(", ");
		L.push(`  ${p.name}${p.agents?.includes(me) ? " (yours)" : ""}  ${use || "nothing leased"}  subagents ${p.delegate ? "on" : "off"}  ${p.dir}`);
	}
	L.push("", `Agents (${agents.length})`);
	for (const a of agents)
		L.push(`  ${a.id}${a.id === me ? " (you)" : ""}  ${a.harness ?? ""}${a.model ? "/" + a.model : ""}  ${a.kind ?? ""}  ${a.state ?? ""}${a.role ? "  role=" + a.role : ""}${a.task_id ? "  task=" + a.task_id : ""}`);
	const tasks: any[] = st.tasks ?? [];
	L.push("", `Open tasks (${tasks.length})`);
	for (const t of tasks) L.push(`  ${t.id}  [${t.state}]  ${t.title ?? ""}${t.agent_id ? "  -> " + t.agent_id : ""}`);
	const res: any[] = st.resources ?? [];
	L.push("", `Resources (${res.length})`);
	for (const r of res) L.push(`  ${r.name}  ${r.used ?? 0}/${r.total ?? "?"} used${r.reserved ? ", " + r.reserved + " reserved" : ""}`);
	const leases: any[] = st.leases ?? [];
	if (leases.length) {
		L.push("", `Leases (${leases.length})`);
		for (const l of leases) L.push(`  ${l.id}  ${l.resource} x${l.amount}  ${l.owner}  ${l.reason ?? ""}`);
	}
	const ap: any[] = st.approvals ?? [];
	if (ap.length) {
		L.push("", `Pending approvals (${ap.length})`);
		for (const a of ap) L.push(`  ${a.id}  ${a.from} ${a.verb} ${a.role ?? a.target ?? ""}  ${a.summary ?? ""}`);
	}
	return L.join("\n");
}

export default function (pi: ExtensionAPI) {
	const envAgent = process.env.AT_AGENT_ID || undefined;
	const attached = !envAgent;
	let agentId: string | undefined = envAgent;
	let connected = false;
	let toolsRegistered = false;
	let loopAbort: AbortController | undefined;
	let loopGen = 0;
	let lastCtx: ExtensionContext | undefined;

	const modelId = (ctx: ExtensionContext) => {
		const m: any = ctx.model;
		return m ? (m.provider ? `${m.provider}/${m.id}` : m.id) : undefined;
	};

	function registerTools() {
		if (toolsRegistered) return;
		toolsRegistered = true;
		for (const spec of TOOLS) {
			pi.registerTool({
				name: spec.name,
				label: spec.label,
				description: spec.description,
				promptSnippet: spec.description.replace(/^agents\.teams: /, "").split(". ")[0],
				parameters: spec.parameters,
				async execute(_id: string, params: any, signal?: AbortSignal) {
					const rpcParams = spec.map ? spec.map(params) : { ...params };
					try {
						const result = await rpc(spec.method, rpcParams, agentId, {
							timeoutMs: spec.timeoutMs?.(params),
							signal,
						});
						return { content: [{ type: "text", text: asText(result) }], details: { result } };
					} catch (e: any) {
						if (e instanceof RpcError && e.code === "unreachable") throw new Error(DOWN);
						throw new Error(e instanceof RpcError ? `${e.code}: ${e.message}` : String(e));
					}
				},
			});
		}
	}

	/** Try to reach the broker and establish identity. Returns true when usable. */
	async function connect(ctx: ExtensionContext): Promise<boolean> {
		try {
			if (attached) {
				const r = await rpc(
					"register",
					{ harness: "pi", cwd: ctx.cwd, pid: process.pid, model: modelId(ctx) },
					undefined,
					{ timeoutMs: 3000 },
				);
				agentId = r?.agent_id;
				if (!agentId) throw new RpcError("internal", "register returned no agent_id");
			} else {
				await rpc("status", {}, agentId, { timeoutMs: 3000 });
			}
			connected = true;
			registerTools();
			return true;
		} catch {
			connected = false;
			return false;
		}
	}

	function inject(ev: any) {
		const text = `[agents.teams] ${describeEvent(ev)}`;
		try {
			pi.sendMessage(
				{ customType: CUSTOM_TYPE, content: text, display: true, details: { event: ev } },
				{ deliverAs: isUrgent(ev) ? "steer" : "followUp", triggerTurn: true },
			);
		} catch {
			/* session may be tearing down */
		}
	}

	function startLoop() {
		if (!attached || loopAbort) return;
		const ac = new AbortController();
		loopAbort = ac;
		const gen = ++loopGen;
		void (async () => {
			let cursor: number | undefined;
			// Establish a cursor so stale inbox history is not replayed into this session.
			while (!ac.signal.aborted && cursor === undefined) {
				try {
					const r = await rpc("inbox", {}, agentId, { timeoutMs: 5000, signal: ac.signal, unref: true });
					cursor = typeof r?.cursor === "number" ? r.cursor : 0;
				} catch (e: any) {
					await sleep(5000, ac.signal);
					if (lastCtx && e?.code === "unreachable") await reconnect();
				}
			}
			while (!ac.signal.aborted && gen === loopGen) {
				try {
					const r = await rpc("wait", { me: true, cursor, timeout_s: 60 }, agentId, {
						timeoutMs: 75000,
						signal: ac.signal,
						unref: true,
					});
					if (ac.signal.aborted) break;
					if (typeof r?.cursor === "number") cursor = r.cursor;
					for (const ev of r?.events ?? []) inject(ev);
				} catch (e: any) {
					if (ac.signal.aborted) break;
					connected = false;
					await sleep(5000, ac.signal);
					if (e?.code === "unreachable") await reconnect();
				}
			}
		})();
	}

	async function reconnect() {
		if (lastCtx) await connect(lastCtx);
	}

	function stopLoop() {
		loopAbort?.abort();
		loopAbort = undefined;
		loopGen++;
	}

	pi.on("session_start", async (_event, ctx) => {
		lastCtx = ctx;
		// Inbox injection only makes sense where something is listening (TUI / RPC), and a
		// background poll must not run in one-shot print/json mode.
		if (await connect(ctx) && (ctx.mode === "tui" || ctx.mode === "rpc")) startLoop();
	});

	pi.on("session_shutdown", async () => {
		stopLoop();
		if (attached && connected && agentId) {
			try {
				await rpc("unregister", {}, agentId, { timeoutMs: 2000 });
			} catch {
				/* best effort */
			}
		}
		connected = false;
	});

	// Tell the broker when this session runs a turn and which model it uses, so a local
	// model's capacity (llama-server slots) counts this session while it works.
	let working = false;
	function activity(model?: string) {
		if (!attached || !connected || !agentId) return;
		rpc("activity", { state: working ? "working" : "idle", model }, agentId, { timeoutMs: 2000 }).catch(() => {
			/* best effort */
		});
	}
	pi.on("agent_start", async (_event, ctx) => {
		working = true;
		activity(modelId(ctx));
	});
	pi.on("agent_end", async (_event, ctx) => {
		working = false;
		activity(modelId(ctx));
	});
	pi.on("model_select", async (event) => {
		const m: any = event.model;
		activity(m ? (m.provider ? `${m.provider}/${m.id}` : m.id) : undefined);
	});

	pi.registerCommand("teams", {
		description: "Show agents.teams status (agents, tasks, leases). `/teams reconnect` retries the broker.",
		handler: async (args, ctx) => {
			lastCtx = ctx;
			if (!connected || args.trim() === "reconnect") {
				if (await connect(ctx)) startLoop();
			}
			if (!connected) {
				ctx.ui.notify(DOWN, "warning");
				return;
			}
			try {
				const st = await rpc("status", {}, agentId, { timeoutMs: 5000 });
				const text = formatStatus(st, agentId);
				ctx.ui.notify(text, "info");
			} catch (e: any) {
				ctx.ui.notify(e?.code === "unreachable" ? DOWN : String(e?.message ?? e), "error");
			}
		},
	});
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
	return new Promise((resolve) => {
		const t = setTimeout(resolve, ms);
		t.unref?.();
		signal?.addEventListener("abort", () => (clearTimeout(t), resolve()), { once: true });
	});
}
