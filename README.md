# agents.teams

A local broker that lets **Claude Code, pi and opencode** sessions delegate work to
each other, message each other, and share the machine's GPU and CPU, under rules
you control live from a CLI and a web dashboard. Sibling of [agents.away](https://github.com/atretador/agents.away).

- **Any direction:** a pi session can hand implementation to a Claude worker,
  Claude can dispatch local-model explorers on pi, opencode workers can be
  research helpers, and so on.
- **Two-way:** you or an agent can send a worker a message, steer it, or abort
  it, and a worker can ask its parent or you a question. Results come back to
  whoever delegated.
- **Your rules:**
  - Role grants decide which roles each caller sees at all.
  - Policy rules decide allow, ask or deny per caller, model class (local /
    cloud / claude) and verb.
  - There is a master off switch.
  - Requests that need approval pop a desktop notification with Allow / Block /
    Always allow buttons.
- **Shared resources:** GPU and CPU-thread leases. A whole-GPU lease holds back
  local-model workers until it is released.
- **Dashboard:** a kanban board where each card is a task with its own thread.
  It also shows live transcripts, `#ops`, the lease bars, approvals and all
  settings.

Design: [docs/DESIGN.md](docs/DESIGN.md). Wire protocol: [docs/API.md](docs/API.md).

![The dashboard board: one card per delegated task, grouped by state, with live agents and lease bars in the header](docs/screenshots/board.png)

| Task drawer | Leases | Settings: role grants |
|---|---|---|
| [![A task card opened: state, agent, token use, message box, thread and live transcript](docs/screenshots/task.png)](docs/screenshots/task.png) | [![Shared resources and the leases held on them](docs/screenshots/leases.png)](docs/screenshots/leases.png) | [![Choosing which roles each caller can delegate to](docs/screenshots/settings.png)](docs/screenshots/settings.png) |

*Screenshots use the mock data from `web/devserver`.*

## Install

```sh
./install.sh                           # binary → ~/.local/bin, systemd user service, pi extension copy
./install.sh --claude --pi --opencode  # also wire each harness (MCP server / pi extension + skill)
./install.sh --uninstall --claude --pi --opencode
agents-teams dashboard                 # opens http://127.0.0.1:7878/?token=…
```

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

The other default resources are `cpu.threads` (this machine's thread count) and
one exclusive `gpu`, which pauses local models while held. To track VRAM too,
add a counted resource with your card's size (a model can then `uses` some):

```toml
[resources."gpu.vram"]
kind = "counted"
total = 24          # GiB on your GPU
unit = "GiB"
reserved = 0        # VRAM your local inference server keeps loaded
```

## How each harness takes part

| Harness | Calls the broker (client) | Runs as a worker | Gets pushed messages when attached |
|---|---|---|---|
| Claude Code | MCP shim `agents-teams mcp` + skill | `claude -p` stream-json (multi-turn, interrupt, steer) | No push: it runs `agents-teams wait --agent <id>` in the background, which exits when mail arrives |
| pi | pi extension (`at_*` tools, `/teams`) | `pi --mode rpc` | Yes: the extension injects inbox events and starts a turn |
| opencode | MCP shim + skill | `opencode run --standalone` per turn, sharing one session | Through the inbox (`at_inbox` / `at_wait`) |

Workers get the same `at_*` tools, so they can ask questions, take leases and,
if the policy allows it, delegate further.

## CLI

```
agents-teams status | agents | tasks | task <id> | transcript <agent>
agents-teams delegate --role explorer "…"         # as the user
agents-teams send <agent> [--mode steer] "…"      # message or steer a worker
agents-teams approvals | approve|block|always <id>
agents-teams off | on | pause | resume
agents-teams lease acquire cpu.threads --amount 8 "dotnet test" | lease status
agents-teams config get | set limits.class.local 2 | edit
agents-teams export --since 2026-11-01T00:00:00Z > audit.jsonl
```

## Default policy (all editable)

- Claude sees `explorer`, `researcher` and `tester`.
- pi and opencode sessions also see `reviewer` and `implementer`.
- Spawned workers see only `explorer`.
- Delegating to Claude asks you first.
- Workers may not start more local-model work; it becomes a backlog card
  instead.
- `full` access is always denied.
- Limits: 1 local worker at a time (local servers usually share one GPU), 4
  cloud, 2 Claude.

## Development

```sh
go test ./...                                  # unit tests + broker tests with a fake adapter
AT_IT=1 go test ./internal/adapter/adaptertest # real harness runs (local pi model, claude haiku, opencode)
go run web/devserver/main.go                   # dashboard against a mock broker on :7979 (token "dev")
```

Run a sandboxed broker without touching your real setup:
`AT_CONFIG_DIR=… AT_DATA_DIR=… AT_SOCKET=… agents-teams serve`.

## Known limits

- **Identity is trusted.** Anything running as your user can claim to be any
  agent, or the user, on the unix socket. Policy is guard rails against agents
  wandering off, not a security boundary.
- **opencode workers** run one process per turn. Steering takes effect at the
  next turn, and tool start/end events arrive together.
- **Attached Claude Code sessions** can't be interrupted from outside. Messages
  wait in the inbox until the session's background `wait` wakes it.
