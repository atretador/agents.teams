#!/usr/bin/env node
// Tiny mock of the agents.teams broker for testing the pi extension.
// Usage: node mock-broker.mjs <socket-path> [--log file] [--push-after-ms N]
// Canned replies for register/unregister/guide/status/inbox/wait/delegate (+ generic echo for others).
// `wait` blocks up to timeout_s, but releases early with a canned task.result once
// (after --push-after-ms of the first wait, default 3000) so inbox injection can be observed.
import http from "node:http";
import fs from "node:fs";

const [sock, ...rest] = process.argv.slice(2);
const opt = (n, d) => { const i = rest.indexOf(n); return i >= 0 ? rest[i + 1] : d; };
const logFile = opt("--log");
const pushAfter = Number(opt("--push-after-ms", 3000));
try { fs.unlinkSync(sock); } catch {}

let seq = 100;
const pending = []; // queued events for `me`
const waiters = [];
const log = (o) => logFile && fs.appendFileSync(logFile, JSON.stringify(o) + "\n");
function push(ev) { ev.seq = ++seq; pending.push(ev); for (const w of waiters.splice(0)) w(); }

let pushed = false;
const handlers = {
  register: (p) => ({ agent_id: "pi-1" }),
  unregister: () => ({}),
  guide: () => ({ enabled: true, project: { name: "mock", dir: "/mock", delegate: true, caps: { "cpu.threads": 8 }, used: { "cpu.threads": 2 }, agents: ["pi-1"] }, guidance: "Mock guidance: delegate exploration to `explorer`.",
    roles: [{ name: "explorer", description: "read-only explorer", when: "survey code", profile: "readonly", class: "cheap", models: ["pi/qwen"] }],
    can: { delegate: "allow", create_task: "allow", message: "allow", ask_user: "ask" }, leases_hint: "gpu: acquire before heavy work" }),
  status: () => ({ paused: false, projects: [{ name: "mock", dir: "/mock", delegate: true, caps: { "cpu.threads": 8 }, used: { "cpu.threads": 2 }, agents: ["pi-1"] }],
    agents: [{ id: "pi-1", kind: "attached", harness: "pi", model: "mock", state: "working" }, { id: "oc-2", kind: "spawned", harness: "opencode", model: "x", role: "explorer", state: "idle", task_id: "t-12" }],
    tasks: [{ id: "t-12", title: "Explore repo", state: "working", agent_id: "oc-2" }], leases: [], resources: [{ name: "gpu", kind: "exclusive", total: 1, used: 0, reserved: 0, holders: [] }], approvals: [], ops: [] }),
  inbox: (p) => ({ items: [], cursor: seq }),
  delegate: (p) => ({ task_id: "t-12", state: "running", agent_id: "oc-2", echo: p }),
};

async function wait(p, res) {
  const cursor = p.cursor ?? 0;
  const deadline = Date.now() + Math.min(p.timeout_s ?? 60, 300) * 1000;
  if (!pushed) { pushed = true; setTimeout(() => push({ ts: new Date().toISOString(), type: "task.result", agent: "oc-2", task: "t-12", to: "pi-1",
    data: { outcome: "success", role: "explorer", harness: "opencode", result: "Found 3 entrypoints: cmd/a, cmd/b, cmd/c." } }), pushAfter); }
  for (;;) {
    const evs = pending.filter((e) => e.seq > cursor);
    if (evs.length) return { events: evs, cursor: evs[evs.length - 1].seq, timed_out: false };
    const left = deadline - Date.now();
    if (left <= 0) return { events: [], cursor, timed_out: true };
    await new Promise((r) => { const t = setTimeout(r, left); waiters.push(() => { clearTimeout(t); r(); }); });
  }
}

http.createServer((req, res) => {
  let b = "";
  req.on("data", (c) => (b += c));
  req.on("end", async () => {
    if (req.method !== "POST" || req.url !== "/rpc") { res.statusCode = 404; return res.end(); }
    const { method, params } = JSON.parse(b || "{}");
    log({ method, params, agent: req.headers["x-at-agent"] ?? null });
    let out;
    try {
      if (method === "wait") out = { result: await wait(params ?? {}) };
      else if (handlers[method]) out = { result: handlers[method](params ?? {}) };
      else if (method === "fail") out = { error: { code: "denied", message: "mock denial" } };
      else out = { result: { ok: true, method, params } };
    } catch (e) { out = { error: { code: "internal", message: String(e) } }; }
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify(out));
  });
}).listen(sock, () => console.error("mock broker on", sock));
