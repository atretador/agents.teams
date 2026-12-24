// Package mcp is the stdio MCP shim (`agents-teams mcp`): newline-delimited
// JSON-RPC 2.0 on stdin/stdout, each tool a thin call to the broker RPC.
//
// Identity: a spawned worker has AT_AGENT_ID in its environment. Otherwise the
// shim registers an attached participant with pid = its parent (the harness
// process: Claude Code, opencode or Codex) and harness = AT_HARNESS, or a guess from
// the parent's process name. opencode runs one shim per folder for all its sessions there and names
// the calling session in every request, so there each session registers as an agent of its own.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/client"
)

const protocolVersion = "2025-06-18"

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	method      string
	maxWait     int // cap for timeout_s / wait_s
}

func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}
func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
func boo(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
func strs(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

var tools = []tool{
	{Name: "at_guide", method: "guide", Description: "agents.teams: what you may delegate right now. Returns your agent id, your project with its caps and whether it may use subagents, the roles granted to you (with when-to-use text, whether each is allowed, needs the user's approval, or is denied, and whether it has capacity right now: available / busy_reason), live guidance from the user, and how to wait for results. Call this before delegating; only the roles it lists exist for you.",
		InputSchema: obj(map[string]any{})},
	{Name: "at_project_register", method: "project.register", Description: "agents.teams: register the project you work in. You need one to lease, post or delegate; a call that answers no_project tells you so. Without arguments it registers the repository you were started in, under its folder's name. Pass `dir` when you work on a project in another folder than that. If the folder is registered already, nothing changes. New projects have no caps; only the user sets those, and whether the project may use subagents.",
		InputSchema: obj(map[string]any{"dir": str("Absolute folder of the project (default: yours)"), "name": str("Name for it (default: the folder's name)")})},
	{Name: "at_status", method: "status", Description: "agents.teams: live agents (reach says how a message gets to each), other opencode sessions you can message, projects with their caps and what they lease, open tasks, resource leases (GPU/CPU), pending approvals and questions, and the latest #ops posts.",
		InputSchema: obj(map[string]any{})},
	{Name: "at_delegate", method: "delegate", Description: "agents.teams: hand a task to a worker. Give `role` (one of your granted roles from at_guide) to start a new worker, or `to` (a live agent id) to assign it to an existing agent. Returns task_id and state: running (started), queued (waits for capacity), pending_approval (the user must approve), backlog (denied but kept as a card), busy (no model for the role has capacity right now: nothing was created; do the work yourself or try later) or denied (with reason). The result arrives in your inbox as a task.result event.",
		InputSchema: obj(map[string]any{"role": str("Role name from at_guide"), "to": str("Live agent id (instead of role)"),
			"task": str("The full task: goal, context, constraints, and what the final report must contain"), "title": str("Short card title"),
			"project_dir": str("Absolute project directory (defaults to yours)"),
			"resume":      str("Task id of one of your finished tasks: its worker session is resumed (same harness, same worktree if it still exists) and `task` is the follow-up. Use when that worker's context is useful again."),
			"queue":       boo("When nothing has capacity: true waits in the queue, false returns busy. Default: the user's setting (see when_full in at_guide)")}, "task")},
	{Name: "at_send", method: "send", Description: "agents.teams: message another session or worker, in any harness (Claude Code, opencode, pi, Codex), or \"user\". at_status lists the agents with their names, and opencode sessions that have no agent id yet under other_sessions. mode: prompt (default), steer (interrupt its current turn), follow_up (after its current turn). `via` and `note` in the answer say how and when it gets there; a reply arrives in your inbox.",
		InputSchema: obj(map[string]any{"to": str("Agent id, a session's name or session id, or \"user\""), "text": str("Message"), "mode": str("prompt | steer | follow_up"), "task_id": str("Related task (optional)")}, "to", "text")},
	{Name: "at_inbox", method: "inbox", Description: "agents.teams: events addressed to you since you last read: messages, questions to you, answers, task results, approval decisions. Advances your read cursor.",
		InputSchema: obj(map[string]any{"since": num("Optional explicit cursor")})},
	{Name: "at_wait", method: "wait", maxWait: 90, Description: "agents.teams: block until something happens (max 90 s). me=true waits for your inbox; ids waits for events of those agents/tasks. Returns the events and a cursor.",
		InputSchema: obj(map[string]any{"me": boo("Wait for your inbox"), "ids": strs("Agent or task ids"), "cursor": num("Cursor from a previous call"), "timeout_s": num("Seconds, max 90")})},
	{Name: "at_ask", method: "ask", Description: "agents.teams: ask the user (to=\"user\"), the agent that delegated to you (to=\"parent\"), or an agent id a question. Returns question_id at once; the answer arrives later in your inbox (spawned workers get it as their next message), so end your turn or keep working on something else.",
		InputSchema: obj(map[string]any{"to": str("\"user\", \"parent\" or an agent id"), "question": str("The question"), "options": strs("Optional choices"), "task_id": str("Related task")}, "question")},
	{Name: "at_answer", method: "answer", Description: "agents.teams: answer a question addressed to you.",
		InputSchema: obj(map[string]any{"question_id": str("Question id"), "text": str("Your answer")}, "question_id", "text")},
	{Name: "at_task_create", method: "task.create", Description: "agents.teams: put a card on the board (backlog) without assigning it.",
		InputSchema: obj(map[string]any{"title": str("Title"), "body": str("Details"), "project_dir": str("Project dir"), "role": str("Suggested role")}, "title")},
	{Name: "at_task_update", method: "task.update", Description: "agents.teams: update a task you created or are assigned: state (backlog|queued|working|needs_user|done), title, body, result, outcome. Set state=done with result=<report> to finish a task assigned to you.",
		InputSchema: obj(map[string]any{"id": str("Task id"), "state": str("New state"), "title": str("Title"), "body": str("Body"), "result": str("Result/report"), "outcome": str("completed | failed | ...")}, "id")},
	{Name: "at_task_comment", method: "task.comment", Description: "agents.teams: comment on a task's thread (the assignee sees it).",
		InputSchema: obj(map[string]any{"id": str("Task id"), "text": str("Comment")}, "id", "text")},
	{Name: "at_task_claim", method: "task.claim", Description: "agents.teams: take a backlog task yourself.",
		InputSchema: obj(map[string]any{"id": str("Task id")}, "id")},
	{Name: "at_task_get", method: "task.get", Description: "agents.teams: a task with its thread and recent events.",
		InputSchema: obj(map[string]any{"id": str("Task id")}, "id")},
	{Name: "at_post", method: "post", Description: "agents.teams: post to a channel: \"ops\" (status other sessions should know, e.g. 'starting a 20 min build on project X'), \"lobby\", or \"task:<id>\".",
		InputSchema: obj(map[string]any{"channel": str("ops | lobby | task:<id>"), "text": str("Text")}, "channel", "text")},
	{Name: "at_lease_acquire", method: "lease.acquire", maxWait: 90, Description: "agents.teams: lease a shared resource before heavy work, e.g. resource=\"cpu.threads\" amount=8 (may be partially granted down to `min`; use the granted amount), or an exclusive GPU resource. Every answer says what is left in `available`: `project` counts all sessions of your project together against the cap the user set, `machine` is everybody. Go by those numbers, not by a limit you were told earlier. Returns granted=false with the reason and the holders in the way if there is no room; wait_s blocks up to 90 s. An exclusive request that has to wait is marked pending: new delegations on that resource pause and the agents whose work holds it are told to finish up and not delegate more.",
		InputSchema: obj(map[string]any{"resource": str("Resource name (see at_lease_status)"), "amount": num("Amount for counted resources"), "min": num("Lowest acceptable amount"),
			"exclusive": boo("Whole resource"), "reason": str("What it is for (shown to everyone)"), "ttl_s": num("Lease time, default 900; renew for longer"), "wait_s": num("Seconds to wait if busy, max 90")}, "resource", "reason")},
	{Name: "at_lease_renew", method: "lease.renew", Description: "agents.teams: extend a lease you hold, or give part of it back: with `amount` you keep only that much, which is what to do when you need less now or when your project is over its cap (`available.note` says so).",
		InputSchema: obj(map[string]any{"id": str("Lease id"), "ttl_s": num("New time to live from now, default 900; with amount: unchanged unless given"), "amount": num("Keep only this much of it")}, "id")},
	{Name: "at_lease_release", method: "lease.release", Description: "agents.teams: release a lease as soon as the heavy work is done.",
		InputSchema: obj(map[string]any{"id": str("Lease id")}, "id")},
	{Name: "at_lease_status", method: "lease.status", Description: "agents.teams: resources (GPU, VRAM, CPU threads) with totals, use and holders, and each project's caps and use.",
		InputSchema: obj(map[string]any{})},
	{Name: "at_abort", method: "abort", Description: "agents.teams: stop the current turn of a worker you started.",
		InputSchema: obj(map[string]any{"id": str("Agent id")}, "id")},
	{Name: "at_close", method: "close", Description: "agents.teams: shut down a worker you started (its task closes). If the worker is already gone, closes its still-open task instead.",
		InputSchema: obj(map[string]any{"id": str("Agent id")}, "id")},
	{Name: "at_transcript", method: "transcript", Description: "agents.teams: recent activity of an agent (text, tool calls, messages).",
		InputSchema: obj(map[string]any{"id": str("Agent id"), "last_n": num("How many events, default 50")}, "id")},
}

type server struct {
	c       *client.Client
	mu      sync.Mutex
	out     *json.Encoder
	harness string

	idMu sync.Mutex
	ids  map[string]string // harness session ("" = the only one) -> agent id
}

// sessionKey is where opencode puts the calling session in a request's _meta.
const sessionKey = "ai.opencode/sessionID"

func detectHarness() string {
	if h := os.Getenv("AT_HARNESS"); h != "" {
		return h
	}
	comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", os.Getppid()))
	cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", os.Getppid()))
	s := strings.ToLower(string(comm) + " " + strings.ReplaceAll(string(cmdline), "\x00", " "))
	switch {
	case strings.Contains(s, "opencode"):
		return "opencode"
	case strings.TrimSpace(string(comm)) == "codex" || strings.Contains(s, "@openai/codex"):
		return "codex"
	case strings.Contains(s, "pi-coding-agent") || strings.TrimSpace(string(comm)) == "pi":
		return "pi"
	default:
		return "claude"
	}
}

// workDir is the folder the harness started the shim in, by the name the user knows it by (a symlink)
// when $PWD is that same folder. It often is not: opencode's service passes on its own.
func workDir() string {
	cwd, _ := os.Getwd()
	p := os.Getenv("PWD")
	if !filepath.IsAbs(p) {
		return cwd
	}
	a, err1 := os.Stat(p)
	b, err2 := os.Stat(cwd)
	if err1 == nil && err2 == nil && os.SameFile(a, b) {
		return p
	}
	return cwd
}

// as returns a client that speaks for the agent of a session, registering it the first time.
func (s *server) as(ctx context.Context, session string) (*client.Client, error) {
	if id := os.Getenv("AT_AGENT_ID"); id != "" {
		return s.c.As(id), nil
	}
	s.idMu.Lock()
	defer s.idMu.Unlock()
	if id := s.ids[session]; id != "" {
		return s.c.As(id), nil
	}
	var r struct {
		AgentID string `json:"agent_id"`
	}
	_, err := s.c.Call(ctx, "register", map[string]any{"harness": s.harness, "cwd": workDir(), "pid": os.Getppid(), "model": os.Getenv("AT_MODEL"), "session": session}, &r)
	if err != nil {
		return nil, err
	}
	s.ids[session] = r.AgentID
	return s.c.As(r.AgentID), nil
}

func (s *server) forget(session string) {
	s.idMu.Lock()
	defer s.idMu.Unlock()
	delete(s.ids, session)
}

// lostIdentity reports that the broker no longer knows the agent id this shim registered with (it restarted).
func lostIdentity(err error) bool {
	m := err.Error()
	return strings.Contains(m, "unknown or exited agent") || strings.Contains(m, "register first")
}

func (s *server) send(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Encode(v)
}

func (s *server) reply(id json.RawMessage, result any) {
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func textResult(text string, isErr bool) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}
}

func (s *server) callTool(ctx context.Context, session, name string, args map[string]any) map[string]any {
	var t *tool
	for i := range tools {
		if tools[i].Name == name {
			t = &tools[i]
		}
	}
	if t == nil {
		return textResult("unknown tool "+name, true)
	}
	c, err := s.as(ctx, session)
	if err != nil {
		return textResult(err.Error(), true)
	}
	if args == nil {
		args = map[string]any{}
	}
	if t.maxWait > 0 {
		for _, k := range []string{"timeout_s", "wait_s"} {
			if v, ok := args[k].(float64); ok && int(v) > t.maxWait {
				args[k] = t.maxWait
			}
		}
		if _, ok := args["timeout_s"]; !ok && t.method == "wait" {
			args["timeout_s"] = 60
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	raw, err := c.Call(cctx, t.method, args, nil)
	if err != nil && lostIdentity(err) && os.Getenv("AT_AGENT_ID") == "" {
		// The broker restarted and forgot this session: register again and retry the call once.
		s.forget(session)
		if c, rerr := s.as(ctx, session); rerr == nil {
			raw, err = c.Call(cctx, t.method, args, nil)
		}
	}
	if err != nil {
		return textResult(err.Error(), true)
	}
	var pretty any
	json.Unmarshal(raw, &pretty)
	b, _ := json.MarshalIndent(pretty, "", " ")
	return textResult(string(b), false)
}

// Run serves MCP on r/w until EOF.
func Run(ctx context.Context, socket string, r io.Reader, w io.Writer) error {
	s := &server{c: client.New(socket, ""), out: json.NewEncoder(w), harness: detectHarness(), ids: map[string]string{}}
	defer func() {
		// Sessions named by the harness outlive this shim: opencode stops and starts it as it likes.
		s.idMu.Lock()
		id := s.ids[""]
		s.idMu.Unlock()
		if id != "" {
			c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			s.c.As(id).Call(c, "unregister", nil, nil)
			cancel()
		}
	}()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var wg sync.WaitGroup
	defer wg.Wait()
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if len(msg.ID) == 0 || string(msg.ID) == "null" {
			if msg.Method == "notifications/initialized" && s.harness != "opencode" {
				go s.as(ctx, "") // register early so the user sees the session on the board
			}
			continue
		}
		switch msg.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			json.Unmarshal(msg.Params, &p)
			pv := protocolVersion
			if p.ProtocolVersion != "" {
				pv = p.ProtocolVersion
			}
			s.reply(msg.ID, map[string]any{
				"protocolVersion": pv,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "agents-teams", "version": "0.1.0"},
				"instructions": "agents.teams lets you delegate to other agents (pi, opencode, Codex, Claude) and coordinate shared GPU/CPU. " +
					"Call at_guide before delegating and follow it: only the roles it returns exist for you. " +
					"Lease resources (at_lease_acquire) before heavy GPU/CPU work and release them after; the answer says what your project may still take. " +
					"Leasing, posting and delegating need a registered project: if a call answers no_project, call at_project_register and repeat it.",
			})
		case "tools/list":
			s.reply(msg.ID, map[string]any{"tools": tools})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
				Meta      map[string]any `json:"_meta"`
			}
			json.Unmarshal(msg.Params, &p)
			wg.Add(1)
			go func(id json.RawMessage) {
				defer wg.Done()
				session, _ := p.Meta[sessionKey].(string)
				s.reply(id, s.callTool(ctx, session, p.Name, p.Arguments))
			}(msg.ID)
		case "ping":
			s.reply(msg.ID, map[string]any{})
		default:
			s.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "method not found: " + msg.Method}})
		}
	}
	return sc.Err()
}
