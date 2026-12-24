# agents.teams

[![CI](https://github.com/atretador/agents.teams/actions/workflows/ci.yml/badge.svg)](https://github.com/atretador/agents.teams/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/atretador/agents.teams)](https://github.com/atretador/agents.teams/releases)

A local broker that lets **Claude Code, pi, opencode and Codex** sessions delegate work to
each other, message each other, and budget the machine's GPU, CPU and RAM between
them so parallel sessions don't overload it, under rules you control live from a
CLI and a web dashboard. Sibling of [agents.away](https://github.com/atretador/agents.away).

- **Any direction:** a pi session can hand implementation to a Claude worker,
  Claude can dispatch local-model explorers on pi, opencode or Codex workers
  can be research helpers, and so on.
- **Two-way:** you or an agent can send a worker a message, steer it, or abort
  it, and a worker can ask its parent or you a question. Results come back to
  whoever delegated.
- **Survives reboots and power cuts:** tasks and worker sessions are persisted on
  disk, so if the host goes down mid-work the broker comes back with its systemd
  service and automatically resumes every subagent it had running — requeueing
  each task onto its existing harness session instead of starting over. We know
  because twelve subagents in flight through a real power cut all resumed
  flawlessly on reboot.
- **Rides out provider outages:** when a model's provider fails mid-task (endpoint
  down, overloaded, rate or usage limit, unknown model), the task moves to the next
  model in its role's chain: the same session on the new model when it is on the
  same harness, otherwise a fresh worker in the same worktree with a handoff (the
  task, the error, the git state, what the last worker said and ran). The failed
  model leaves the rotation, shown on the board, and is probed with "Reply with
  just: hi" every 5 minutes until it answers.
- **Your rules:**
  - Role grants decide which roles each caller sees at all.
  - Policy rules decide allow, ask or deny per caller, model class (local /
    cloud / claude) and verb.
  - Each project has its own switch for using subagents.
  - Requests that need approval pop a desktop notification with Allow / Block /
    Always allow buttons.
- **Resource budgets:** before heavy work (a build, a test run, a local model)
  an agent reserves GPU, CPU threads and RAM with a lease. If the machine is
  full it waits or takes less, so ten sessions no longer start ten test suites
  and OOM the host ([Leases](#leases-budgeting-the-machine)). A whole-GPU lease
  holds back local-model workers until it is released.
- **Projects:** give each project its share of the machine, say 24 threads for one
  and 8 for another. The broker adds up what all sessions of a project hold, and
  every lease answer says what is left ([Projects](#projects-who-gets-how-much)).
- **Dashboard:** a kanban board where each card is a task with its own thread.
  It also shows live transcripts, `#ops`, the lease bars, approvals and all
  settings.

Design: [docs/DESIGN.md](docs/DESIGN.md). Wire protocol: [docs/API.md](docs/API.md).

![The dashboard board: one card per delegated task, grouped by state, with live agents and lease bars in the header](docs/screenshots/board.png)

| Projects | Task drawer | Leases | Settings: role grants |
|---|---|---|---|
| [![Each project with what its agents lease against its caps, and its switch for using subagents](docs/screenshots/projects.png)](docs/screenshots/projects.png) | [![A task card opened: state, agent, token use, message box, thread and live transcript](docs/screenshots/task.png)](docs/screenshots/task.png) | [![Shared resources and the leases held on them](docs/screenshots/leases.png)](docs/screenshots/leases.png) | [![Choosing which roles each caller can delegate to](docs/screenshots/settings.png)](docs/screenshots/settings.png) |

*Screenshots use the mock data from `web/devserver`.*

## Install

From a release binary or `go install` (Linux with systemd; elsewhere pass `--no-service` and run `agents-teams serve` yourself):

```sh
go install github.com/atretador/agents.teams/cmd/agents-teams@latest   # or download a release binary
agents-teams install claude            # service + Claude Code: MCP server and skill
agents-teams install pi opencode       # any mix of claude, pi, opencode, codex (or `all`)
agents-teams install --dry-run all     # print what it would do
agents-teams uninstall all
agents-teams dashboard                 # opens http://127.0.0.1:7878/?token=…
```

`install` writes the systemd user unit, the pi extension copy and each harness's
skill from files embedded in the binary, and registers the MCP server through the
harness's own CLI (`claude mcp add`, `pi install`, `opencode mcp add`, `codex mcp add`). It is safe
to re-run, backs up opencode's config first, and skips a harness whose CLI is not
installed. Re-running restarts the broker, which interrupts live workers.

From a checkout, `./install.sh [--claude] [--pi] [--opencode] [--codex]` builds the binary
into `~/.local/bin` and then does the same (`--uninstall`, `--no-service`,
`--dry-run` also work).

The dashboard listens on `127.0.0.1` only and its API needs the token in
`~/.config/agents-teams/token`. The `dashboard` command puts the token in the
URL, so it ends up in browser history; the page does not need it after loading.
Requests with a non-loopback `Origin` or `Host` are refused.

Config: `~/.config/agents-teams/config.toml` (written with defaults on first
run). Edit it with `agents-teams config edit`, on the dashboard, or with
`agents-teams config set <path> <json>`. The broker reloads it live. Data
lives in `~/.local/share/agents-teams/`.

Models live in a registry keyed `provider:model` (Settings → Models, or
`[providers.*]` / `[models.*]`). Each model has a type (local or cloud), a limit
on requests at once, and the harnesses that can run it with the name each uses
for it. A provider can have a total limit and can serve one model at a time
(model-swapping servers). Roles list models by priority; a model on several
harnesses runs on the first by harness priority among those installed. When
nothing in a role has room, an agent that delegates gets `busy` and does the
work itself; your own delegations queue. The defaults under provider `local` are
placeholders: replace them with your own. See
[DESIGN §8c](docs/DESIGN.md#8c-model-registry-and-capacity).

The default resources are `cpu.threads` (this machine's thread count), `ram`
(its memory, in GiB) and one exclusive `gpu`, which pauses local models while
held. To track VRAM too, add a counted resource with your card's size (a model
can then `uses` some):

```toml
[resources."gpu.vram"]
kind = "counted"
total = 24          # GiB on your GPU
unit = "GiB"
reserved = 0        # VRAM your local inference server keeps loaded
```

## Brokers: stop local models when they are idle

A broker is a server that runs local model runtimes and loads them on demand (today:
unswarm, driven through its CLI, which must be on `PATH`).
Define one under Settings → Brokers (address, API key, idle time), then switch a
local model to *managed* on the Models tab and pick its broker and runtime:

```toml
[brokers.homelab]
type = "unswarm"
url = "http://localhost:22301"   # empty = the CLI's own address
idle_stop = "2m"                 # stop a runtime after it has been unused this long

[models."local:qwen"]
harness = { pi = "local/qwen" }
managed = { broker = "homelab", runtime = "qwen" }   # runtime empty = the model's own name
```

The broker never starts a runtime: the model server loads it when the first
request reaches it. When the last worker on a managed model is gone and nothing
is in flight or queued on the server, the broker waits `idle_stop`, checks again,
and stops the runtime. API keys are stored per
broker in `~/.config/agents-teams/brokers/<name>.key` (mode 0600), never in
`config.toml` and never sent back to the dashboard.

## Messages between your sessions

Any session you have open can message any other, whatever harness it runs in and also
when both are in the same folder: `at_send` takes an agent id, a session's name or its
session id. The message waits in the recipient's inbox and the recipient is told to look:

| Recipient | How it is told |
|---|---|
| opencode | a prompt through opencode's background service |
| pi | the pi extension puts it into the session |
| Claude Code, Codex | one line typed into its tmux pane, if you allow it; else when its background `agents-teams wait` returns, or at its next `at_inbox` |

Typing into terminals is off by default. Turn it on under Settings → Limits &
resources, or:

```toml
[messaging]
type_into_terminals = true
```

It only types when the prompt is empty and no dialog is open. What it types says who
wrote, never what: the text itself is read with `at_inbox`, so another agent's words do
not look like yours.

## Leases: budgeting the machine

The problem this exists for: several agent sessions work on the same machine at
once, and each one decides on its own to run the test suite, a big
build or a local model. Ten agents each starting `dotnet test` or `cargo test`
use every core, and a handful of test hosts or model loads exhaust RAM until the
kernel's OOM killer takes out something important (often the session that was
doing real work, or your desktop). No single agent did anything wrong; nothing
coordinated them.

A **lease** is a claim on part of a shared resource. Before heavy work an agent
asks the broker for an amount, is told how much it got, works within that, and
releases it:

```sh
agents-teams lease acquire ram --amount 6 --wait 120 "dotnet test, ~6 GiB"
agents-teams lease acquire cpu.threads --amount 8 --min 4 "full build"
systemd-run --user --scope -p CPUQuota=800% -p MemoryMax=6G -- dotnet test -m:8
agents-teams lease renew <lease id> --amount 4   # give part of it back, keep the rest
agents-teams lease release <lease id>   # the id comes from acquire / lease status
```

Agents use the same calls as MCP tools (`at_lease_acquire`, `at_lease_renew`,
`at_lease_release`, `at_lease_status`), and the bundled skills tell them to.

- **Pools:** counted resources (`cpu.threads`, `ram`, `gpu.vram`, anything you
  name) hold a total; an exclusive resource (`gpu`) has one holder at a time.
  When there is not enough left, `--wait` queues the request, and `--min` accepts
  a smaller grant (4 threads instead of 8) instead of waiting.
- **Headroom for you:** `reserved` on a resource is held back from agents. With 64
  GiB and 40 threads, `reserved = 14` on `ram` and `reserved = 8` on
  `cpu.threads` leaves agents 50 GiB and 32 threads, and your desktop the rest.
- **They clean up:** a lease expires after its TTL unless renewed and is released
  when its owner exits, so a crashed session does not hold RAM forever.
- **They survive a broker restart:** what running sessions hold is saved, so an
  upgrade does not make the machine look empty.
- **Local models are leased for you:** put `uses = { "ram" = 20, "gpu.vram" = 14 }`
  on a model and every busy worker on it holds that automatically; a model with
  no room is skipped for the role's next model, or the delegation is told `busy`.
  Models that share one engine put it on the provider instead
  (`[providers.anhanga] uses = { "gpu.vram" = 20 }`): it is held once while any
  of its models is busy, however many are in use at the same time.
- **Visible:** the dashboard shows every pool and holder, and each grant and
  release is posted to `#ops`.

```toml
[resources.ram]
kind = "counted"
total = 62            # GiB
unit = "GiB"
reserved = 14         # kept free for you and the OS

[resources."cpu.threads"]
kind = "counted"
total = 40
unit = "threads"
reserved = 8
```

**Limits:** for workers the broker starts, it enforces leases itself (a model's
`uses` and `limit` decide whether a worker may start). For your own attached
sessions they are cooperative: a lease is a promise the agent makes, and nothing
stops a process that ignores it. Wrap heavy commands in
`systemd-run --user --scope -p CPUQuota=… -p MemoryMax=…` with the granted amount
for a hard cap. Leases coordinate agents that follow the rules; they are not a
sandbox.

## Projects: who gets how much

Several sessions often work on the same project, and the limit you have in mind is
for the project: "the game may use 24 threads, the website 8". Give each project a
cap and the broker keeps the total:

```sh
agents-teams project add ~/src/game        # or let the first session register it
agents-teams project cap game 24           # cpu.threads, for all its sessions together
agents-teams project cap game 32 --resource ram
agents-teams on game                       # its sessions may use subagents (off: they may not)
agents-teams projects                      # caps, what is leased, who works where
```

The same is on the dashboard's Projects page, and in `config.toml`:

```toml
[projects.game]
dir = "/home/you/src/game"
delegate = true                  # may its sessions use subagents
caps = { "cpu.threads" = 24 }    # leave a resource out = limited by the machine only

[policy]
new_projects_delegate = true     # what a newly registered project starts with (was: master)
```

- **Agents need a project** to lease, post or delegate. A session belongs to the
  project its folder is in; subfolders and the repository's git worktrees count too,
  and a worker belongs to its task's project. In a folder nobody registered yet the
  call answers `no_project` and the session registers it with `at_project_register`
  (or `agents-teams project add --agent <id>`). It starts without caps. Caps, the
  subagents switch and removing a project are yours. You need no project yourself.
  Registering writes `config.toml`, like every change on the dashboard does; comments
  in it are not kept.
- **Every lease answer carries the numbers:** `available.project` is the cap, what
  all its sessions hold and what is left; `available.machine` is the same for
  everybody. Nobody has to keep the total by hand.
- **Changing a cap** posts one line to `#ops`. Sessions are not interrupted: they see
  the new cap in their next lease answer, and a request that is waiting goes through
  as soon as a raised cap has room. After lowering one, nothing is taken away. Nothing
  new is granted while the project is over, and each session is told how much it is
  over when it renews. `agents-teams poke` reaches a session at once if it cannot wait.
- **Local models** count for the machine, not for the project: what a model or
  provider `uses` is one engine that everybody shares.

## How each harness takes part

| Harness | Calls the broker (client) | Runs as a worker | Gets pushed messages when attached |
|---|---|---|---|
| Claude Code | MCP shim `agents-teams mcp` + skill | `claude -p` stream-json (multi-turn, interrupt, steer) | No push: it runs `agents-teams wait --agent <id>` in the background, which exits when mail arrives |
| pi | pi extension (`at_*` tools, `/teams`) | `pi --mode rpc` | Yes: the extension injects inbox events and starts a turn |
| opencode | MCP shim + skill | `opencode run --standalone` per turn, sharing one session | Through the inbox (`at_inbox` / `at_wait`) |
| Codex | MCP shim + skill | `codex exec --json` per turn, resuming one thread | Through the inbox (`at_inbox` / `at_wait`) |

Workers get the same `at_*` tools, so they can ask questions, take leases and,
if the policy allows it, delegate further.

## CLI

```
agents-teams status | agents | tasks | task <id> | transcript <agent>
agents-teams delegate --role explorer "…"         # as the user
agents-teams send <agent> [--mode steer] "…"      # message or steer a worker
agents-teams approvals | approve|block|always <id>
agents-teams projects | project add|cap|rename|rm | on <project> | off <project>
agents-teams pause | resume                       # all workers, everywhere
agents-teams lease acquire cpu.threads --amount 8 "dotnet test" | lease status
agents-teams config get | set limits.class.local 2 | edit
agents-teams export --since 2026-11-01T00:00:00Z > audit.jsonl
```

## Default policy (all editable)

- Claude sees `explorer`, `researcher` and `tester`.
- pi, opencode and Codex sessions also see `reviewer` and `implementer`.
- Spawned workers see only `explorer`.
- Delegating to Claude asks you first.
- Workers may not start more local-model work; it becomes a backlog card
  instead.
- `full` access is always denied.
- New projects may use subagents and have no caps.
- Limits: 1 local worker at a time (local servers usually share one GPU), 4
  cloud, 2 Claude.

## Development

```sh
go test ./...                                  # unit tests + broker tests with a fake adapter
AT_IT=1 go test ./internal/adapter/adaptertest # real harness runs (local pi model, claude haiku, opencode, codex)
go run web/devserver/main.go                   # dashboard against a mock broker on :7979 (token "dev")
```

Run a sandboxed broker without touching your real setup:
`AT_CONFIG_DIR=… AT_DATA_DIR=… AT_SOCKET=… agents-teams serve`.

## Known limits

- **Delegating from a shell inside a Claude session** (`agents-teams delegate`
  without `--agent`) attributes the task to you, so results and questions do not
  reach that session. Use the MCP tools, or pass `--agent`.
- **`agents-teams wait`** wakes on every tool event; it cannot yet block until a
  task finishes. Claude sessions get messages only while a background
  `wait --agent <id>` runs, unless you let the broker type into terminals
  ([Messages](#messages-between-your-sessions)).
- **A worker killed by an engine restart** can end its task as `completed` with
  a half-written answer; there is no `interrupted` state yet.

- **Identity is trusted.** Anything running as your user can claim to be any
  agent, or the user, on the unix socket. Policy is guard rails against agents
  wandering off, not a security boundary.
- **opencode workers** run one process per turn. Steering takes effect at the
  next turn, and tool start/end events arrive together.
- **Codex workers** also run one process per turn (`codex exec`, then
  `codex exec resume <thread>`), so steering takes effect at the next turn. Codex
  has no "shell but no edits" mode: the `shell` profile uses the
  `workspace-write` sandbox, and the tester role's guidance is what keeps it
  from editing source. Your `~/.codex/config.toml` is still loaded (auth, model
  providers).
- **Private opencode servers** (`opencode --standalone`): their sessions are told
  apart, but cannot be woken; they see messages when they next look.
