# agents.teams pi extension

`index.ts` is a pi extension (pi 0.80.2 loads `.ts` directly through jiti; no build step). `package.json`
carries the `pi.extensions` manifest, so the directory is a pi package: `pi install <dir>` or
`pi -e <dir>/index.ts` for a one-off.

## Behaviour

- Transport: `http.request({socketPath, path: "/rpc", method: "POST"})`, socket = `$AT_SOCKET` or
  `$XDG_RUNTIME_DIR/agents-teams/broker.sock`, header `X-AT-Agent: <id>`.
- Identity: `AT_AGENT_ID` set (spawned worker) means use it, no registration, no inbox loop.
  Otherwise (attached session) `session_start` calls `register {harness:"pi", cwd, pid, model}`; the
  returned `agent_id` is used for all calls; `session_shutdown` calls `unregister`.
- Broker unreachable at `session_start`: nothing is registered, nothing runs, pi starts normally. `/teams`
  (or `/teams reconnect`) retries; on success the tools appear (`pi.registerTool` works after startup).
  If the broker dies later, tool calls throw "agents.teams broker is not running" (reported to the model
  as a tool error) and the inbox loop reconnects (re-`register`) every 5 s.
- Tools (all 22 from API.md): `at_guide at_project_register at_status at_delegate at_send at_inbox at_wait at_ask at_answer
  at_task_create/update/comment/claim/get at_post at_lease_acquire/renew/release/status at_abort at_close
  at_transcript`. TypeBox schemas, each a thin RPC call returning the JSON result as text (truncated at
  40 kB). RPC errors are thrown, so pi marks them `isError`. `at_wait` caps at 90 s.
- Inbox injection (attached sessions in TUI or RPC mode only): background loop `inbox {}` once to learn
  the current cursor (so old history is not replayed), then `wait {me:true, cursor, timeout_s:60}` forever.
  Each event becomes
  `pi.sendMessage({customType:"agents-teams", content:"[agents.teams] ...", display:true, details:{event}},
  {deliverAs: "followUp" | "steer", triggerTurn:true})`.
  `steer` when `event.data.urgent === true` or `data.mode === "steer"`, else `followUp`. `triggerTurn:true`
  wakes an idle session; if it is mid-turn the message is queued (steer: after current tool calls;
  followUp: when the agent would stop). The custom message goes into LLM context as user-visible text.
  The loop is not started in print/json mode (it would keep a one-shot process busy) and is aborted on shutdown.
- Activity (attached sessions): `agent_start` / `agent_end` send `activity {state: "working"|"idle", model}`,
  and `model_select` sends the new model, so a local model's capacity counts this session while it runs a turn.
- `/teams`: `at_status` formatted as text via `ctx.ui.notify` (works in TUI and RPC).

## Verified (real pi 0.80.2, mock broker, a local model)

`test/mock-broker.mjs <sock> [--log f] [--push-after-ms N]` is a canned broker (register, unregister, guide,
status, inbox, wait, delegate; everything else echoes). `test/rpc-driver.mjs <sock> <model> [prompt]` runs
`pi --mode rpc -e index.ts` against it.

- `get_commands` lists `/teams`; the broker log shows `register` (no header), `inbox`, `wait` loop,
  then `unregister` on exit.
- Model called `at_status`, `at_delegate {role, task}` and `at_guide` with correct arguments; results returned.
  Request header was `X-AT-Agent: pi-1`.
- Injection: the mock pushed a `task.result`; pi showed the `agents.teams` custom message, started a new
  turn on its own (idle -> triggerTurn) and the model relayed the result.
- Broker socket missing: pi starts, no `at_*` tools, model sees only built-ins.
- `AT_AGENT_ID=w-9`: only `status` calls with `X-AT-Agent: w-9`, no register, no loop.
- `pi install <dir>` into a scratch `PI_CODING_AGENT_DIR` succeeds; the same extension loaded via `-e` works in `pi -p`.

Not verified: TUI rendering (default custom-message rendering is used; add `registerMessageRenderer` if
wanted), behaviour against the real broker's `event.data` shapes (formatting in `describeEvent` is defensive
and falls back to raw JSON).

## Gaps / notes

- `wait` cursor semantics: there is no way to ask for "the current cursor" except `inbox {}`; the extension
  relies on `inbox {}` returning the latest `cursor` even when it has items (and discards the items).
- Event `data` shapes are not specified in API.md. The extension reads `data.result|text|summary|outcome`
  (task.result), `data.question|text|options|question_id` (question), `data.text|answer` (answer/message),
  `data.decision|state` (approval.decided), `data.urgent|mode` (steer).
- The model may see an event twice if it also calls `at_inbox`: the injection loop uses its own cursor.
- Observed: plain `pi -p` (no extension) run with cwd = this repo hung for 30 s+ while the same command in /tmp
  returned; cause not investigated (unrelated to the extension).
