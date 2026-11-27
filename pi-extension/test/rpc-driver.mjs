#!/usr/bin/env node
// Drives `pi --mode rpc` against the mock broker and prints what happened.
// Usage: node rpc-driver.mjs <socket> <model> [prompt]
// With no prompt it only checks session start, get_commands, and waits for inbox injection.
import { spawn } from "node:child_process";
import readline from "node:readline";
import path from "node:path";
import { fileURLToPath } from "node:url";
const here = path.dirname(fileURLToPath(import.meta.url));
const [sock, model, prompt] = process.argv.slice(2);
const pi = spawn("pi", ["--mode", "rpc", "--no-session", "-e", path.join(here, "..", "index.ts"), "--model", model, "--no-skills", "--no-context-files"],
  { env: { ...process.env, AT_SOCKET: sock }, stdio: ["pipe", "pipe", "inherit"] });
const send = (o) => pi.stdin.write(JSON.stringify(o) + "\n");
const rl = readline.createInterface({ input: pi.stdout });
let stage = 0;
const timer = setTimeout(() => { console.log("TIMEOUT"); pi.kill(); }, Number(process.env.DRIVER_TIMEOUT_MS ?? 90000));
rl.on("line", (l) => {
  let m; try { m = JSON.parse(l); } catch { return console.log("RAW", l); }
  if (m.type === "response") {
    if (m.command === "get_commands") console.log("COMMANDS", m.data.commands.filter((c) => c.source === "extension").map((c) => c.name));
    else console.log("RESPONSE", m.command, m.success, m.error ?? "");
  } else if (m.type === "extension_ui_request") console.log("UI", m.method, JSON.stringify(m.message ?? m.title ?? "").slice(0, 300));
  else if (m.type === "message_end" || m.type === "message_start") {
    const x = m.message; const c = typeof x?.content === "string" ? x.content : JSON.stringify(x?.content);
    if (m.type === "message_end") console.log("MSG", x?.role, x?.customType ?? "", c?.slice(0, 400), x?.stopReason ?? "", x?.errorMessage ?? "");
  } else if (m.type === "tool_execution_end") console.log("TOOL", m.toolName, m.isError ? "ERROR" : "ok", JSON.stringify(m.result).slice(0, 300));
  else if (m.type === "agent_end") { console.log("AGENT_END"); if (++stage >= Number(process.env.WAIT_AGENT_ENDS ?? 1)) { clearTimeout(timer); pi.stdin.end(); setTimeout(() => pi.kill(), 2000); } }
});
pi.on("exit", (c) => { console.log("pi exited", c); process.exit(0); });
setTimeout(() => send({ type: "get_commands" }), 1500);
if (prompt) setTimeout(() => send({ type: "prompt", message: prompt }), 2500);
