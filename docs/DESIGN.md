# agents.teams — design

Status: draft v0.1 (2026-11-26). Sibling project of [agents.away](https://github.com/atretador/agents.away).

agents.teams is a local broker that lets Claude Code, pi, opencode and Codex sessions
delegate work to each other, talk to each other, and budget the machine's GPU, CPU
and RAM between them so parallel sessions don't overload it, under rules the user
controls live from a CLI and a web dashboard.

## 1. Goals

- Any harness can delegate to any other: a pi session can hand implementation to
  a Claude worker, Claude can dispatch local-model explorers on pi or opencode,
  and so on.
- Two-way messaging: send, steer, follow up, abort; workers can ask questions
  back and get answers.
- The user decides who may delegate to whom (allow / ask / deny), with a switch
  per project, concurrency limits and budgets, editable live.
- Approval requests reach the user as desktop notifications (Allow | Block), and
  through agents.away on the phone when away.
- Sessions budget the machine's resources (GPU, VRAM, CPU threads, RAM) through leases, so they queue or scale down instead of overloading the host.
- A dashboard shows a kanban board of tasks, each with its thread, live
  transcripts, the `#ops` channel, leases and policy.

Non-goals for v1: remote machines, multiple users, a hosted service.

## 2. Architecture

```
 Claude Code ─┐                                ┌─ pi adapter       → pi --mode rpc (per worker)
 opencode    ─┤
 Codex       ─┼─ MCP (agents-teams mcp, stdio) ┤
 pi          ─┴─ pi extension (TS) ────────────┤  agents-teams serve (daemon)
 CLI         ─── agents-teams <cmd> ───────────┤   ├─ event store (SQLite, append-only)
 Dashboard   ─── HTTP + WebSocket (127.0.0.1) ─┤   ├─ policy engine
 Desktop     ─── notify-send actions ──────────┤   ├─ lease manager
 Phone       ─── agents.away ──────────────────┘   ├─ router / mailbox
                                                    ├─ claude adapter  → claude -p stream-json
                                                    ├─ opencode adapter → opencode run per turn
                                                    └─ codex adapter    → codex exec --json per turn
```

- One Go binary, `agents-teams`:
  - `serve` runs the daemon, as the `agents-teams.service` systemd user unit.
  - `mcp` is the stdio shim for MCP clients.
  - Everything else is CLI.
- The daemon listens on a unix socket (`$XDG_RUNTIME_DIR/agents-teams.sock`,
  mode 0600) and on HTTP at `127.0.0.1:<port>` with a token, for the dashboard.
- The dashboard is static files embedded with `go:embed`, so no Node is needed
  at runtime.
- Storage is SQLite (`modernc.org/sqlite`, no cgo). Every change is an event;
  boards, transcripts and replay are views over the event table.
- The config is a TOML file (`~/.config/agents-teams/config.toml`). The CLI and
  the dashboard both write to it, and the daemon reloads it live.

## 3. Participants

| Kind | What it is | Lifecycle |
|---|---|---|
| attached | A session the user started (pi TUI, Claude Code, opencode TUI) that registered as a peer | Never killed by the broker; leaves on exit |
| spawned | A headless worker the broker started for a task | Owned by the broker; has a profile, a budget and optionally a worktree |

Each participant has an id (`pi-3`, `claude-1`, `oc-2`), a harness, a model, a
project dir, a state (`idle | working | waiting_user | waiting_peer | queued |
done | failed`), and who it reports to.

### Harness adapters

| Harness | Worker (driven by the broker) | Client (calls the broker) | Pushing a message into a session the user is using |
|---|---|---|---|
| pi | `pi --mode rpc`: `prompt`, `steer`, `follow_up`, `abort`, events, `extension_ui_request` | pi extension registering `at_*` tools | Extension: `pi.sendMessage(…, {deliverAs: "steer" or "followUp"})` |
| opencode | `opencode run --standalone --format json --session <id>`, one process per turn (the server API is experimental and its permissions are server-wide); permissions are explicit allow/deny | Native MCP (`agents-teams mcp`); the calling session is in each request's `_meta` | A prompt through the background service's API |
| Codex | `codex exec --json`, then `codex exec resume <thread>`, one process per turn; settings (sandbox, approval `never`, MCP server, developer instructions) are `-c` overrides | Native MCP (`agents-teams mcp`) | Typed into its tmux pane (opt-in), else the inbox |
| Claude Code | `claude -p --input-format stream-json --output-format stream-json`, `--resume <id>` | MCP + skill | Typed into its tmux pane (opt-in); else the session runs `agents-teams wait` in the background, which exits when mail arrives |
| ACP (later) | Generic adapter for other ACP agents | — | — |

How a message is delivered to a worker:
- **idle:** start a new prompt.
- **working:** pi gets a `follow_up`, or a `steer` if the message is marked
  urgent. opencode, Codex and Claude get it queued until the turn ends.

How something addressed to a session the user has open is delivered (`internal/broker/wake.go`):
- It always lands in the session's inbox. A session that is not waiting on it is woken with one
  line saying what is there and from whom. The line never quotes the message: what another agent
  wrote reaches a session as the result of its own `at_inbox` call, so it cannot pass for the user.
- One wake covers everything that arrives until the session reads its inbox.
- Typing into a terminal needs `messaging.type_into_terminals`, an empty prompt, and no open dialog;
  otherwise it is tried again for 15 minutes and the user is notified once.
- opencode runs all sessions in one background process, so an agent there is a session, not a process. A
  subagent's session counts as its parent's.

## 4. Tools (MCP, and the same set in the pi extension)

| Tool | Purpose |
|---|---|
| `at_guide()` | The current live "when to use" guidance and what this caller may do right now |
| `at_project_register(dir?, name?)` | Register the project the caller works in (section 7a) |
| `at_status()` | Agents, tasks, queue, leases, projects, recent `#ops` posts |
| `at_delegate(to, task, profile?, budget?, wait?)` | Create a card and assign it to an agent id, a harness or a role; spawns if needed. Subject to policy. |
| `at_send(to, text, mode?)` | Message an agent (`prompt`, `steer` or `follow_up`) |
| `at_inbox(since?)` | Messages, answers and results addressed to me |
| `at_wait(ids or "any", timeout<=90s)` | Block until something changes; returns what changed since the cursor |
| `at_ask(to, question, options?)` / `at_answer(question_id, text)` | Questions between agents and the user |
| `at_task_create / _update / _comment / _claim` | Board operations |
| `at_post(channel, text)` | Post to `#ops`, `#lobby` or a task thread |
| `at_lease_acquire(resource, amount or exclusive, reason, ttl)` / `at_lease_renew` / `at_lease_release` / `at_lease_status` | Resource coordination |
| `at_abort(id)` / `at_close(id)` / `at_transcript(id, last_n)` | Worker control |

The CLI mirrors all of these: `agents-teams delegate|send|wait|ls|lease|policy|project|…`.

## 5. Policy

An ordered rule list; the first rule that matches decides the action.

```toml
[policy]
new_projects_delegate = true   # the switch a newly registered project starts with (section 7a)
ask_timeout = "5m"       # unanswered ask = deny

[[policy.rule]]
from = "*"
to = "claude"
action = "ask"           # Claude workers spend Claude plan usage

[[policy.rule]]
from = "pi:*"
to = "role:explorer"
action = "allow"
max_concurrent = 3
max_per_hour = 20

[[policy.rule]]
from = "*"
to = "*"
profile = "full"
action = "deny"
```

- A rule can match on `from`, `to`, `to_class`, `profile`, `project` and `verb`.
- `to_class` sorts every model into one of three classes, inferred from the
  provider's base URL and overridable in config:
  - `local`: loopback or LAN endpoints such as llama-server, Ollama or vLLM. Limited by
    GPU, so tight caps.
  - `cloud`: hosted API models such as opencode Zen and DeepSeek. Limited by
    money and rate limits, so looser caps.
  - `claude`: the user's Claude plan, ask by default.
- `verb` is what the caller is doing:
  - `delegate`: spawn or assign a worker;
  - `create_task`: put a card on the board without assigning it;
  - `message`: send to another agent;
  - `ask_user`: ask the user a question.

  This answers whether subagents may create tasks: a policy setting per class.
  ```toml
  [[policy.rule]]            # spawned workers may hand work to cloud models
  from = "spawned:*"
  verb = "delegate"
  to_class = "cloud"
  action = "allow"
  max_concurrent = 4

  [[policy.rule]]            # but may only suggest local work; it waits for a human or attached session
  from = "spawned:*"
  verb = "delegate"
  to_class = "local"
  action = "deny"
  fallback = "create_task"   # the work becomes an unassigned card in Backlog instead of being lost
  ```
- An `allow` that finds no capacity (section 8c) or is over a rule's
  `max_concurrent` / `max_per_hour` is answered `busy` for agents (nothing is
  created, the reason names who holds the capacity), or queued on the board if
  `limits.when_full = "queue"` or the call passes `queue = true`. The user's
  delegations always queue.
- An `ask` sends a desktop notification
  (`notify-send -A allow=Allow -A block=Block -A always=Always -A edit=Edit`)
  and, if the user has marked themselves away, an agents.away push. **Always**
  writes a rule; **Edit** opens the card.
- Guards that always apply, whatever the rules say:
  - Every card carries its delegation chain; an agent can't delegate back to one
    already on it.
  - Delegation depth is at most 3 by default.
  - A chain of agent-to-agent messages with no human or task change in between
    stops after N hops.
  - Budgets per worker and per task: tokens, turns, wall-clock.
  - **Pause all** and **kill** on both the dashboard and the CLI.

## 6. Live guidance (the "when to use" text)

- Each harness gets one small global skill whose text doesn't change: "You can
  delegate and coordinate through agents.teams. Call `at_guide()` before
  delegating and follow what it returns. Acquire a lease before heavy GPU or CPU
  work."
- `at_guide()` returns the current guidance from the dashboard:
  - a global text, with overrides per harness and per project;
  - the role → harness/model map;
  - this caller's allowed actions right now.
- The user edits the guidance live; no skill files are touched.

## 7. Resource leases

- **Resources:**
  - `gpu` (exclusive lease)
  - `gpu.vram` (counted in GiB, optional: add it with your card's size)
  - `cpu.threads` (counted, total = the machine's thread count)
  - custom names
- **Grants:** an agent asks for an amount and gets told how much it was
  granted, which it then uses in `CPUQuota=` and `-m:N` / `blender -t N`.
- **Expiry:** a lease expires after its TTL unless renewed, and is released when
  its owning session ends.
- **Enforcement:** for spawned workers the broker enforces leases. For attached
  sessions they are cooperative, which is why the skill tells agents to use them.
- **Standing reservations:** for local inference servers (llama-server, Ollama, …),
  covering the VRAM of their loaded models. Local-model workers queue behind an
  exclusive GPU lease, and a job that needs, say, 14 GiB can check that it is really free.
- **Integration:** existing ad-hoc GPU locks (lock files in skills or scripts)
  can move onto `at_lease_acquire`, so there is one lock.
- **Visibility:** every grant and release is posted to `#ops` automatically.
- **Restart:** what sessions hold is saved and put back when the broker starts, under the
  same ids. Counting from 0 would lease the threads of running work out again.

## 7a. Projects

What the user limits is a project, not a session: six sessions on one game share its
threads. A project is a folder with a name, caps and a switch for using subagents.

```toml
[projects.game]
dir = "/home/you/src/game"
delegate = true                   # its sessions and workers may use subagents
caps = { "cpu.threads" = 24 }     # what all its agents may lease together, per counted resource
```

- **Required for agents.** Leasing, posting and delegating need a project; without one
  the call fails with `no_project`. The user needs none.
- **By folder.** An agent belongs to the closest registered folder above its own. Git
  worktrees usually live elsewhere, so the main checkout counts too. A worker belongs to
  its task's project. A session started outside any project (the home folder) belongs to
  the one it names; one started inside a project cannot leave it, or the cap would mean
  little.
- **Agents register, the user manages.** An agent may register the repository it is in,
  which then has no caps and the default switch. It may not register a folder that holds
  other projects or the home folder: everything below would silently belong to it. Caps,
  the switch, renaming and removing are the user's.
- **The switch** replaces the former master switch. The caller's project and the project
  the work is in must both allow it. `pause` still stops all workers at once.
- **Caps are checked where leases are granted**, on top of the machine's total. A cap is
  a limit and reserves nothing. Leases the broker takes for a local model (`uses`) count
  for the machine only: the engine is shared, and one explorer would use up a small cap.
- **A changed cap is not pushed.** Claude Code sessions cannot be reached reliably, but
  every session that does heavy work calls the lease tools. So each lease answer carries
  the cap, the project's total and what is left, and the change itself is one post in
  `#ops`. A lowered cap takes nothing away; `at_lease_renew` with an `amount` lets a
  session give part of a lease back, which releasing and leasing again could not do while
  the project is over its cap.
- **The config file is shared.** Agents registering a project write `config.toml`. The
  broker first picks up an edit made by hand, and refuses while the file has errors.

## 8. Profiles

| Profile | pi | opencode | Claude | Codex |
|---|---|---|---|---|
| `read-only` | `--tools read,grep,find,ls` | `edit: deny`, `bash: deny`, `webfetch: deny` | `--allowedTools Read,Grep,Glob` | sandbox `read-only`, web search off |
| `edit-worktree` | Full tools, cwd = a new git worktree | Same | Same | sandbox `workspace-write` + network, web search live |
| `full` | Everything; denied by default policy | Same | Same | sandbox `danger-full-access` |

Worktrees are removed when the card is closed. Unmerged ones are listed on the
card until dealt with.

## 8a. Roles

A role is a named recipe: profile + harness + model chain + guidance snippet +
budget. Callers delegate to `role:<name>`; the user edits the recipe live.

| Role | What it does | Profile | Default model chain |
|---|---|---|---|
| `explorer` | Read-only survey, "where is X", reports with file:line | read-only | local fast model → cloud deepseek-v4.1-flash-free |
| `planner` | Turns a goal into steps and cards; no edits | read-only | cloud deepseek-v4.1-flash-free → local large model |
| `implementer` | Makes the change in a worktree, runs the tests | edit-worktree | claude (ask) → local large model |
| `reviewer` | Reviews a diff or worktree, posts findings on the card | read-only | cloud deepseek-v4.1-flash-free → local large model |
| `tester` | Runs builds and tests, reports failures; must hold a CPU lease | edit-worktree (shell, no source edits) | local fast model |
| `researcher` | Web and docs lookups | read-only + web | cloud deepseek-v4.1-flash-free |

### Role grants: each caller sees only its own menu

`at_guide()` returns only the roles the caller has been granted. Roles that
aren't granted are left out completely, not listed as denied, so they cost no
tokens and the caller isn't tempted to use them. Each grant can carry its own
"when to use" text and caps.

```toml
[grants.claude]              # Claude is the strong implementer: give it cheap helpers only
roles = ["explorer", "researcher", "tester"]

[grants.claude.when]
explorer   = "Surveys touching more than 5 files, or 'where is X' questions you'd otherwise answer by reading many files."
researcher = "Docs and web lookups whose answer you'll verify before relying on it."
tester     = "Run an existing build or test command and report failures. Not for writing tests or debugging."

[grants."pi:*"]              # local pi sessions can hand hard work upward
roles = ["explorer", "reviewer", "implementer"]   # implementer → Claude, so policy says ask

[grants."spawned:*"]         # workers only get cheap read-only helpers
roles = ["explorer"]
```

- Grants decide what is on the menu. Policy rules (section 5) still decide
  allow, ask or deny, caps and model class for every call.
- Matching goes from specific to general: an agent id, then harness and
  project, then a harness wildcard, then a default.
- The dashboard has a grants matrix (callers × roles) with on/off cells and
  editable "when" text, which takes effect on the caller's next `at_guide()`.

- Chains fall back in order when a model is down, over its cap, or behind a
  GPU lease. Each fallback is logged on the card.
- A provider error in the middle of a task (endpoint down, overloaded, 5xx, rate
  or usage limit, unknown model, refused key) moves the task to the next model in
  its chain rather than failing it. On the same harness the new worker resumes the
  stopped worker's session on the new model, so it keeps the context. On another
  harness it starts fresh in the same directory (worktree, branch and uncommitted
  changes kept) with a handoff: the task, the error, the git state, and the stopped
  worker's last messages, tool calls and edited files from the event log. The
  failed model leaves the rotation and is probed with "Reply with just: hi" every
  5 minutes; the first good answer brings it back (`#ops` says when it goes and
  returns). Other errors fail the task as before.
- The first run imports the user's existing pi roles (`scout`, `planner`,
  `worker`, `reviewer`, `context-builder`, `researcher`, `oracle`, `delegate`)
  from `~/.pi/agent/settings.json`, mapping `scout` to `explorer` and `worker`
  to `implementer`.
- Local inference servers usually share one GPU, so the default `local`
  provider has a limit of 1 shared by its models (section 8c).

## 8c. Model registry and capacity

Capacity belongs to the model and its server, not to a role or a harness. So the
registry is keyed by `provider:model`; each model says how many requests it takes
at once and which harnesses can run it, under which name. Roles list registry
models with priorities.

```toml
[harnesses]                      # tried in this order when a model is on several
pi       = { priority = 0 }
opencode = { priority = 1 }
claude   = { priority = 2, disabled = true }   # never start workers on it

[providers.unswarm]
type = "local"                   # local | cloud; the default for its models
one_at_a_time = true             # serves one model at a time; others wait until it is idle
limit = 0                        # requests at once across all its models; 0 = none
blocked_by = ["gpu"]             # an exclusive lease on these pauses it

[models."unswarm:qwen3.6-35b-a3b-iq4nl-mtp"]
limit = 3                        # requests of this model at once; 0 = unlimited
harness = { pi = "unswarm/qwen3.6-35b-a3b-iq4nl-mtp", opencode = "unswarm/qwen3.6-35b-a3b-iq4nl-mtp" }

[models."opencode:deepseek-v4.1-flash-free"]
type = "cloud"
harness = { opencode = "opencode/deepseek-v4.1-flash-free" }

[[roles.explorer.models]]
model = "unswarm:qwen3.6-35b-a3b-iq4nl-mtp"
priority = 0                     # lower first; ties keep list order
[[roles.explorer.models]]
model = "opencode:deepseek-v4.1-flash-free"
priority = 1
# harness = "opencode"           # optional: pin one harness instead of the harness order

[limits]
when_full = "reject"             # agents get "busy" when nothing has room; "queue" queues them
max_spawned = 8                  # live worker processes
class = { claude = 2 }           # optional extra cap on busy workers per class
```

- **Order of attempts.** A role expands into (model, harness) pairs: models by
  priority, and each model on its harnesses by harness priority, skipping
  harnesses that are not installed (binary not on PATH) or are disabled. The
  first pair with room runs. With one harness installed there is nothing to
  order; a role whose models are on no usable harness is unavailable.
- **Fill local first.** Give the local model priority 0 and the cloud one 1:
  workers go local until the local model (or its provider) is full, then spill
  to cloud. A role with only the local model is `busy` while it is full, and
  `at_guide` shows it `available: false` to every harness, because the count is
  per model, not per harness.
- **Limits are leases.** A busy worker holds `model:<key>` (its limit),
  `provider:<name>` (the provider limit) and, for a one-at-a-time provider, a
  place on `provider:<name>:serving` tagged with the model. That resource grants
  while every holder has the same model and fewer than its limit hold it, so a
  different model is told "busy with …" until the provider is idle. The lease
  bars and `at_lease_status` show all of them; scripts can take the whole
  provider with an exclusive `at_lease_acquire`.
- **Decide and reserve together.** `at_delegate` reserves the first pair with
  room under the broker lock: a caller told `running` has its place; two callers
  racing for the last place get one `running` and one `busy`.
- **Busy means a turn in flight or an open task.** A worker whose task is done
  idles until `idle_timeout` without holding capacity.
- **Your own sessions** count while they run a turn (`attached` on the model:
  never | working | always). A session is matched to a model by the name its
  harness uses. The pi extension reports turns; Claude Code and opencode
  sessions are not counted. Their place is taken even over the limit, so new
  delegations are turned away until it drains.
- **Class for policy:** the model's type (or its provider's), or `claude` for
  anything run through the claude harness, so Claude workers still ask.
- **Raw refs.** A role entry `"pi:local/x"` (the old string form) still works,
  with no limits.
- **Advanced:** `uses = { "gpu.vram" = 14 }` on a model holds counted resources
  per request (TOML only). On a provider, `uses` is the engine's hardware: held
  once while any worker on any of its models is busy (leases carry a `share`
  and a group counts its largest member, not the sum). Use model `uses` for
  what each model adds on its own.

## 8b. Retention

Two tiers, both set in the config, the CLI and on the dashboard:

```toml
[retention]
audit = "forever"        # policy decisions, approvals, delegations, leases, kills (small)
transcripts = "30d"      # full agent transcripts and tool output (large)
worktree_diffs = "30d"   # final diff for each closed card
export = "jsonl"         # agents-teams export --since … writes an audit file
```

- Each value is `forever`, `<N>d`, or `off`.
- Pruning drops transcript bodies but keeps a stub (agent, card, tokens,
  outcome), so the audit trail never refers to something that no longer exists.
- Pruning runs daily with a `VACUUM`; the dashboard shows the database size.

## 9. Dashboard

- **Board:** columns Backlog / Queued / Working / Needs you / Done. Each card
  shows its agent, model, tokens and time.
- **Card view:**
  - its thread, and a live transcript with tool calls;
  - the worktree diff;
  - buttons to post, answer, steer, abort and approve.
- **Channels:** `#ops` and `#lobby`.
- **Projects:** each project's caps and use, its switch for subagents, who works in it,
  and folders with sessions that are in no project.
- **Header:** pause all, agents strip, lease bars (GPU, VRAM, CPU).
- **Settings:** policy rules, guidance text, role map, provider limits, budgets,
  profiles.

## 10. Build order

1. Go core: daemon, SQLite events, socket, CLI (`spawn`, `send`, `wait`, `ls`),
   pi RPC adapter, attached sessions, MCP shim.
2. Claude worker adapter (stream-json), `at_delegate`, inbox and results back to
   the delegator.
3. Board model, policy engine with the guards, desktop notifications.
4. Leases, and the `#ops` channel.
5. Dashboard: read-only first, then the controls and settings.
6. opencode adapter on both sides; pi extension published as a pi package.
7. Replace `delegate-mcp`; move existing GPU locks onto leases; agents.away
   for approvals.

## 11. Open questions

- Settled: roles (8a), delegation and task creation as policy verbs per model
  class (5), retention as a setting (8b).
- Whether `explorer` should default to local first or cloud first. Local is
  free but holds the GPU.
