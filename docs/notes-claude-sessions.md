# Gaps found delegating from a Claude Code session (2026-12-07, a game project)

Found while a Claude session ran M3 work through `implementer-light` (pi workers, local Qwen). Each item says what
happened, why, and a suggested change. Items 1, 2, 3 and 4 are fixed in the code already (see git log); 5 to 7 are open.

## Fixed

1. **MCP shim lost its identity after a broker restart.** The shim cached the agent id from its first `register` and
   never registered again; every `at_*` call then failed with `unknown or exited agent "claude-77" (register first)`
   for the rest of the session. Fix: on that error the shim registers again and retries the call once
   (`internal/mcp/mcp.go`, `lostIdentity`).
2. **A backend error ended a task as "completed".** pi's turn ended with `backend: device budget exceeded: ... of a
   14336 MiB budget`; the adapter marked the turn as an error but the broker ignored `IsError` and finished the task
   as completed with the error as its result. Fix: an errored turn finishes the task as `failed`.
3. **A missed status deadline killed the worker.** After the time budget the worker is steered for a status and given
   `budgetGrace`. A worker inside a long tool call (a 10-minute `dotnet run`) cannot answer, so the task ended as
   `budget ... did not report` and the unreported work was left uncommitted. Fix: the requester is asked
   "continue or stop?" with a note that the worker may be in a long tool call; only "stop" ends the task. A late
   status that arrives while that question is open is recorded and does not finish the task.
4. **Budget too short for build-and-run work.** `implementer-light` had 45 minutes and 60 turns; raised to 120 and 120
   in the config (a config value, not code).

   Fixed 2026-12-24 as well: **several opencode sessions were one agent.** opencode hosts all sessions in one process and
   the broker told sessions apart by pid, so messages for one could not be addressed. Sessions now register by session id.

## Open

5. **Tasks started from the CLI inside a Claude session belong to the user, not the session.** `agents-teams delegate`
   without `--agent` acts as the user (`by user`), so the task result, the budget-extension question and the
   worktree note go to the user and never reach the Claude session that launched the task. The session only finds
   out by polling. Suggestion: when `AT_AGENT_ID` is set (or the CLI can find its parent Claude session by pid, as
   the MCP shim does), attribute the task to that session; or add `--notify-session`. At minimum `delegate`
   should print "results will go to the user, not to you" when no agent id is set.
6. **`wait` returns on every tool event.** `agents-teams wait --ids <task-or-agent>` wakes on each `agent.tool`
   event, so it cannot be used to wait for completion in one call. Suggestion: `wait --task t-5 --until done|needs_user|failed`
   that blocks until the task reaches one of those states and prints the result.
7. **Claude sessions only get messages while a background `wait --agent <id>` is running** (unless `messaging.type_into_terminals` is on, 2026-12-24). There is no push. The
   delegate result should say so, and `at_guide` / the skill should tell a session to start the background wait
   straight after its first delegation. Suggestion: `poke` the session's tmux pane automatically for task results
   (opt-in), since `poke` already exists.

8. **An engine or broker interruption looks like a normal completion.** A worker stopped mid-fix by a quick engine
   change (2026-12-07, t-14) ended with its half-written last line ("Fix the assertion:") and the task state
   `completed`, so the requester cannot tell it from a finished task except by reading the text. Suggestion: mark a
   task `interrupted` (or `failed` with a note) when the worker process ends without a final answer after a tool
   result, or when the broker/engine restarts under it, and tell the requester to resume it with `--resume`.

## Observations on the worker (not broker issues)

- The model did well on mid-size, test-shaped work; the failures above came from the service, not from it.
- Workers should commit and write partial results early; the project's prompts now say so.
- Long runs (SimLab 12-cycle scenarios, 5 to 10 minutes under a 4-thread cap) should be started in the background
  with output to a file; a prompt hint for the role may be worth adding to the role text.
