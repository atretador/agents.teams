# agents.teams broker API (v1)

The daemon (`agents-teams serve`) serves one HTTP API on two listeners:

| Listener | Address | Auth |
|---|---|---|
| Unix socket | `$AT_SOCKET`, default `$XDG_RUNTIME_DIR/agents-teams/broker.sock` (mode 0600) | none (file permissions) |
| TCP | `127.0.0.1:7878` (config `server.listen`) | `Authorization: Bearer <token>` header or `?token=<token>` query. Token file: `~/.config/agents-teams/token` |

The dashboard is served from `GET /` on the TCP listener; `agents-teams dashboard`
opens `http://127.0.0.1:7878/?token=<token>`. The page should keep the token in
`localStorage` and strip it from the URL.

## Identity

Every request carries the caller in header `X-AT-Agent: <agent id>`.
- Missing header, or `user` = the human (CLI, dashboard).
- Spawned workers get `AT_AGENT_ID` in their environment; their MCP shim / pi extension sends it.
- Attached sessions call `register` first and use the returned id.

## RPC

`POST /rpc` with body `{"method": "<name>", "params": {...}}`.
Reply: `{"result": ...}` or `{"error": {"code": "<code>", "message": "..."}}` (HTTP 200 either way;
HTTP 401 for bad token). Error codes: `bad_request`, `not_found`, `denied`, `conflict`, `internal`, and
`no_project`: the calling agent is in no registered project and wants to lease, post or delegate. The message says
how to register one; then the call can be repeated.

### Participants

| Method | Params | Result |
|---|---|---|
| `register` | `{harness: "claude"\|"pi"\|"opencode"\|"codex", cwd, pid, name?, model?, session?}` | `{agent_id}` — an attached participant. Liveness is tracked by `pid`. Re-registering the same pid returns the same id. `session` is the harness's own session id, for harnesses that host several sessions in one process (opencode): then it is what identifies the agent, it keeps its id across restarts, and it leaves the board after 12 quiet hours without a lease. |
| `unregister` | `{}` | `{}` |
| `activity` | `{state: "working"\|"idle", model?}` | `{}` — an attached session reports when it runs a turn (and model switches), so its model's capacity counts it (`models.*.attached`). The pi extension sends it; Claude Code and opencode sessions don't. |
| `agents.list` | `{all?: bool}` | `{agents: [Agent]}` (live only unless `all`) |
| `abort` | `{id}` | `{}` — abort a spawned worker's current turn |
| `close` | `{id}` | `{}` — terminate a spawned worker; its card goes to `done` with outcome `closed` if open. If the worker is already gone (interrupted/exited), its still-open card is closed instead of erroring |
| `transcript` | `{id, last_n?: 50}` | `{events: [Event]}` — `agent.*` events of that agent |

### Projects

An agent belongs to the registered project its folder is in: the closest registered folder above its own, or above
the main checkout when it is in a git worktree. A worker belongs to its task's project. An agent whose folder is in
none belongs to the project it registered or joined itself. Agents need a project for `lease.acquire`, `post`,
`task.create`, `task.comment` and `delegate`; the user does not.

| Method | Params | Result |
|---|---|---|
| `project.list` | `{}` | `{projects: [Project], unregistered: [{dir, agents: [ids], too_broad?}]}`. `unregistered` are folders agents work in that are in no project; `too_broad` says why such a folder cannot be registered by an agent (it is or holds the home folder, or holds another project). |
| `project.register` | `{dir?, name?}` | `{project: Project, registered: bool, yours?}`. For an agent, `dir` defaults to its own folder and stands for the whole repository it is in; for the user it is taken as given. `name` defaults to the folder's name (`conflict` if another folder has it). A folder that is in a registered project already is left alone: `registered` is false. An agent whose own folder is in no project works in the one it names from then on; `yours` is the project the agent is in after the call. New projects have no caps and `policy.new_projects_delegate` as their switch. |
| `project.set` (user) | `{name, rename?, dir?, delegate?: bool, caps?: {resource: n}}` | `Project`. Changes only what is given; in `caps` only the resources named, and 0 takes a cap away. A changed cap or switch is posted to `#ops`, also when it was changed in the config file. |
| `project.remove` (user) | `{name}` | `{}`. Its agents keep what they lease, and have to register it again for the next lease, post or delegation. |

### Guidance & status

| Method | Params | Result |
|---|---|---|
| `guide` | `{}` | `Guide` (see types). Only the caller's granted roles are included. |
| `status` | `{}` | `{agents: [Agent], tasks: [Task] (not done), leases: [Lease], resources: [Resource], approvals: [Approval] (pending), ops: [Post] (last 10), projects: [Project], paused: bool, models_down: [ModelDown], other_sessions?: [{harness, session, name, cwd, updated_at}]}` — `other_sessions` are opencode sessions of the last 12 hours that have no agent id yet; a message to one gives it one |
| `models.down` | `{}` | `{models_down: [ModelDown]}` — models out of the rotation after a provider error |

### Delegation & messaging

| Method | Params | Result |
|---|---|---|
| `delegate` | `{role?, to?, task, title?, project_dir?, queue?: bool, resume?: task id}` — exactly one of `role` (a granted role) or `to` (a live agent id) | `{task_id, state, agent_id?, reason?, warning?}`. `warning` names the hardware the worker will hold while busy (the model's auto-lease: `uses` in the registry) and where that is already in use. Sharing never refuses a start; only an exclusive hold on the resource does (e.g. a profiling run). `state` is `running` (capacity reserved, worker starting), `queued` (waiting for capacity; `reason` says why), `pending_approval`, `backlog` (denied but kept as an unassigned card), `busy` (no model in the role's chain has room now; nothing was created, `reason` names the full resources and who holds them) or `denied`. When nothing has room, `queue` picks `queued` (true) or `busy` (false); unset follows `limits.when_full` for agents, and the user's delegations always queue. `resume` (with `role`) continues the worker session of one of your finished tasks: same harness (the role's models are narrowed to it), same worktree if it still exists, and `task` is the follow-up. A task whose worker was running when the broker stopped is requeued the same way on the next start (`resume_kind: "restart"`). |
| `send` | `{to, text, mode?: "prompt"\|"steer"\|"follow_up", task_id?}` | `{message_id, delivered: bool, to?, via?, note?}` — `to` is an agent id, a session's name (when only one has it), a session id, or `user`. `via` is how it gets there (see `Agent.reach`); `delivered` is false when the recipient only sees it the next time it looks at its inbox, and `note` says so |
| `inbox` | `{since?: cursor}` | `{items: [Event], cursor}` — events addressed to the caller: `message`, `answer`, `question` (to caller), `task.result`, `approval.decided` for its requests |
| `wait` | `{ids?: [agent or task ids], me?: bool, cursor?: int, timeout_s?: 60 (max 300)}` | `{events: [Event], cursor, timed_out}` — blocks until a matching event after `cursor`. `me` matches the caller's inbox events. `ids` matches events whose `agent` or `task` is in the list. With neither, any event. |
| `ask` | `{to: "user"\|agent id, question, options?: [string], task_id?}` | `{question_id}` — answer arrives as an `answer` event to the asker |
| `answer` | `{question_id, text}` | `{}` |

### Board

| Method | Params | Result |
|---|---|---|
| `task.create` | `{title, body?, project_dir?, role?}` | `Task` (state `backlog`) |
| `task.update` | `{id, state?, title?, body?, outcome?}` | `Task` |
| `task.comment` | `{id, text}` | `Post` |
| `task.claim` | `{id}` | `Task` — assign to caller, state `working` |
| `task.list` | `{state?, limit?: 200}` | `{tasks: [Task]}` |
| `task.get` | `{id}` | `{task: Task, thread: [Post], events: [Event]}` |

Task states: `backlog`, `queued`, `pending_approval`, `working`, `needs_user`, `done`.

### Channels

| Method | Params | Result |
|---|---|---|
| `post` | `{channel, text}` — channel `ops`, `lobby` or `task:<id>` | `Post` |
| `channel.read` | `{channel, since_id?, limit?: 100}` | `{posts: [Post]}` |

### Leases

| Method | Params | Result |
|---|---|---|
| `lease.acquire` | `{resource, amount?, min?, exclusive?: bool, reason, ttl_s?: 900, wait_s?: 0, project_dir?}` | `{granted: bool, lease?: Lease, reason?, holders?: [Lease], available?: Available}`. The lease counts for the caller's project and is not granted over the project's cap; more than the whole cap (with no `min` that fits) is a `bad_request`. `available` is what is left after the call, granted or not (counted resources). When it is not granted, `reason` says why and `holders` who is in the way: only the project's own leases if its cap is the reason. `project_dir` says which project a lease of the user's is for; an agent's always counts for its own. A lease's `owner` is whoever asked for the work; `worker` (the subagent using it) and `task` are notes, and a lease with a `worker` ends when that worker does. An exclusive request with `wait_s` > 0 that cannot be granted yet is *pending* (listed under the resource): new delegations on it wait behind it, and the agents whose work holds it get a steering `message` from `agents.teams`. Events `lease.pending` / `lease.pending_ended`. For counted resources `amount` may be partially granted (`lease.amount` ≤ requested, ≥ 1); `min?` param sets the lowest acceptable amount. |
| `lease.renew` | `{id, ttl_s?, amount?}` | `Lease` plus `available: Available`. `amount` lowers what the lease holds and keeps the rest (event `lease.resized`); the expiry then only changes if `ttl_s` is given too. Asking for more than it holds is a `bad_request`: acquire another lease. |
| `lease.release` | `{id}` | `{}` |
| `lease.status` | `{}` | `{resources: [Resource], leases: [Lease], projects: [Project]}` |

Leases that sessions and the user took survive a broker restart, under the same ids. Leases the broker takes for a
model's capacity (`auto`) are taken again as needed; they count for the machine and for no project.

### Approvals, policy, config (user only unless noted)

| Method | Params | Result |
|---|---|---|
| `approval.list` | `{}` | `{approvals: [Approval]}` |
| `approval.decide` | `{id, decision: "allow"\|"block"\|"always"}` | `Approval` |
| `pause.set` | `{paused: bool}` | `{}` — paused: no new spawns, queued stays queued, running workers get aborted |
| `config.get` | `{}` | `{config: Config (JSON form), toml: string}` |
| `config.put` | `{toml}` | `{config}` — validates, writes the file, reloads |
| `config.set` | `{path: "limits.max_spawned", value: any}` | `{config}` — dotted path into the JSON form |
| `brokers.get` | `{}` | `{brokers: [{name, key_set}]}` — whether each broker has a key stored; the key itself is never returned |
| `brokers.key.set` | `{name, key}` | `{}` — stores the key (mode 0600) under the config dir; empty key removes it |
| `brokers.test` | `{name, broker?: {type, url}}` | `{output}` — runs the backend's connection test; `broker` tests unsaved settings |
| `brokers.runtimes` | `{name, broker?: {type, url}}` | `{runtimes: [{name, status}]}` — the runtimes the broker offers |
| `managed.status` | `{broker, runtime}` | `{status}` — a runtime's status (`ready`, `starting`, `error`, ...) |
| `models.probe` | `{entry, clear?: bool}` | `{ok}` — probe a model that is out of the rotation now; `clear` brings it back without a probe |
| `export` | `{since?: RFC3339, types?: [string]}` | streamed JSONL is CLI-only; RPC returns `{events: [Event]}` (max 10000) |

## Server-sent events

`GET /events?since=<seq>` — SSE stream; each message `event: <type>` and `data: <Event JSON>`.
Replays events after `since`, then live. Heartbeat comment every 15 s.

## Types

```jsonc
Agent    {id, kind: "attached"|"spawned", harness, model, role, cwd, project?, pid, state, task_id, parent, name,
          started_at, usage: {input_tokens, output_tokens, cost_usd}, turns, session?, reach?}
          // reach: how a message gets to it: worker (spawned) | listening (it runs a wait) | opencode (a prompt
          // through opencode's service) | terminal (typed into its tmux pane) | inbox (when it next looks)
          // state: idle | working | waiting_user | waiting_peer | queued | exited
Task     {id, title, body, state, role, agent_id, created_by, project_dir, project?, worktree, chain: [agent ids],
          outcome, result, created_at, updated_at, budget: {max_turns, max_tokens, max_minutes},
          failover?: {agent, entry, model, harness, session, kind, error, at}, failovers}
          // failover: the worker a provider error stopped; the task moved on to the next model
ModelDown {entry, label, kind: "unavailable"|"rate_limit"|"quota"|"model"|"auth", reason, since,
          last_probe, next_probe, probe_note} // probed with "Reply with just: hi" every 5 minutes
Post     {id, channel, author, project?, text, ts}
Project  {name, dir, delegate: bool, caps?: {resource: n}, used?: {resource: n}, agents: [ids]}
          // caps: for all its agents together; a resource that is not listed has none
Event    {seq, ts, type, agent?, task?, to?, data: {...}}
Lease    {id, resource, amount, exclusive, owner, project?, auto?: bool, reason, acquired_at, expires_at}
Available {free, project?: {name, cap?, used, free}, machine: {total, used, free}, note?}
          // free: what the caller could lease now, the smaller of the two; machine.total is without what is
          // reserved for the user; note: what to do when the project holds more than its cap
Resource {name, kind: "counted"|"exclusive", total, used, reserved, holders: [Lease]}
Approval {id, from, verb, target, role, class, task_id, summary, state: "pending"|"allowed"|"blocked"|"expired", created_at, decided_by}
Guide    {project?: Project,        // the caller's; absent = it has to register one first
          enabled: bool,            // its project may use subagents
          guidance: string,
          roles: [{name, description, when, profile, class, models: [string], action,
                   available: bool,      // a delegation now would start at once
                   busy_reason?: string}], // why not
          can: {delegate, create_task, message, ask_user}, // "allow"|"ask"|"deny" as a summary for this caller
          when_full: "reject"|"queue", // what this caller's delegation gets when nothing has room
          leases_hint: string}
```

Event `type` values:
`agent.registered`, `agent.state`, `agent.exited`, `agent.project`, `agent.text`, `agent.tool`, `agent.usage`,
`message`, `question`, `answer`, `task.created`, `task.updated`, `task.result`, `post`,
`approval.requested`, `approval.decided`, `policy.denied`, `delegate.busy`, `lease.granted`, `lease.released`,
`lease.expired`, `lease.resized`, `config.changed`, `pause.changed`,
`task.failover`, `model.down`, `model.probe`, `model.up`.

## MCP tools (mapping)

The MCP shim (`agents-teams mcp`) and the pi extension expose these tools, each a thin call to the RPC above:

| Tool | RPC |
|---|---|
| `at_guide` | `guide` |
| `at_project_register` | `project.register` |
| `at_status` | `status` |
| `at_delegate` | `delegate` |
| `at_send` | `send` |
| `at_inbox` | `inbox` |
| `at_wait` | `wait` (timeout capped at 90 s) |
| `at_ask` / `at_answer` | `ask` / `answer` |
| `at_task_create` / `at_task_update` / `at_task_comment` / `at_task_claim` / `at_task_get` | `task.*` |
| `at_post` | `post` |
| `at_lease_acquire` / `at_lease_renew` / `at_lease_release` / `at_lease_status` | `lease.*` |
| `at_abort` / `at_close` / `at_transcript` | `abort` / `close` / `transcript` |
