// Command agents-teams is the agents.teams broker daemon, its MCP shim and its CLI.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/claude"
	"github.com/atretador/agents.teams/internal/adapter/codex"
	"github.com/atretador/agents.teams/internal/adapter/opencode"
	"github.com/atretador/agents.teams/internal/adapter/pi"
	"github.com/atretador/agents.teams/internal/api"
	"github.com/atretador/agents.teams/internal/broker"
	"github.com/atretador/agents.teams/internal/client"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/mcp"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/notify"
	"github.com/atretador/agents.teams/internal/store"
	"github.com/atretador/agents.teams/web"
)

const usage = `agents-teams — local broker for Claude Code, pi, opencode and Codex agents

Daemon:
  serve                          run the broker (systemd: agents-teams.service)
  mcp                            stdio MCP server for Claude Code / opencode / Codex
  dashboard                      open the dashboard in the browser

Setup:
  install [claude] [pi] [opencode] [codex | all] [--no-service] [--dry-run]
                                 install the systemd user service and wire the named harnesses
                                 (MCP server / extension + skill); safe to re-run
  uninstall [claude] [pi] [opencode] [codex | all] [--no-service] [--dry-run]

Overview:
  status                         agents, open tasks, leases, approvals, #ops
  agents [--all]                 list agents
  tasks [--state S]              list tasks
  task <id>                      a task with its thread
  transcript <agent> [-n 50]     recent activity of an agent

Work:
  delegate --role R [--dir D] [--title T] [--resume TASK] <task text>
  delegate --to <agent> <task text>
  send <agent|user> [--mode prompt|steer|follow_up] <text>
  poke <agent> [--force] <text>  type a message into an attached session's tmux pane (Claude sessions have no push; use when
                                 send says the recipient is not listening)
  ask [--to user|<agent>] <question>
  answer <question-id> <text>
  questions                      open questions
  inbox [--agent ID]
  wait [--agent ID] [--me] [--ids a,b] [--timeout 600]
                                 block until something arrives; prints it (exit 0) or times out (exit 2)
  post <ops|lobby|task:ID> <text>
  abort <agent> | close <agent>

Projects (agents need one to lease, post or delegate; they register their own folder themselves):
  projects                       registered projects: what they lease, caps, agents; and who works without one
  project add [folder] [--name N]     register one (default: the repository you are in)
  project cap <name> <n|none> [--resource R]
                                 what all its sessions may lease together (default: cpu.threads)
  project rename <name> <new> | project rm <name>
  off <project> | on <project>   may its sessions and workers use subagents

Control:
  pause | resume                 pause: no new workers anywhere, running turns aborted
  approvals                      pending approvals
  approve <id> | block <id> | always <id>
  lease acquire <resource> [--amount N] [--min N] [--exclusive] [--ttl S] [--wait S] <reason>
  lease release <id> | lease renew <id> [--ttl S] [--amount N: keep only N of it] | lease status
  config path|get|edit|set <dotted.path> <json value>
  export [--since RFC3339] [--types a,b]   audit log as JSONL on stdout
  rpc <method> [json params]     raw call

Global: --agent ID (or AT_AGENT_ID) acts as that agent instead of the user.
`

func main() {
	log.SetFlags(0)
	args := os.Args[1:]
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(usage)
		return
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "serve":
		if err := serve(); err != nil {
			log.Fatal(err)
		}
		return
	case "install", "uninstall":
		if err := cmdInstall(rest, cmd == "uninstall"); err != nil {
			log.Fatal(err)
		}
		return
	case "mcp":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		if err := mcp.Run(ctx, api.SocketPath(), os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := cli(cmd, rest); err != nil {
		fmt.Fprintln(os.Stderr, "agents-teams:", err)
		os.Exit(1)
	}
}

func serve() error {
	cfg, raw, err := config.Load()
	if err != nil {
		return fmt.Errorf("config %s: %w", config.Path(), err)
	}
	st, err := store.Open(filepath.Join(config.DataDir(), "agents-teams.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	tok, err := api.Token()
	if err != nil {
		return err
	}
	self, _ := os.Executable()
	piExt := os.Getenv("AT_PI_EXTENSION")
	if piExt == "" {
		for _, p := range []string{
			filepath.Join(config.DataDir(), "pi-extension", "index.ts"),
			filepath.Join(filepath.Dir(self), "..", "share", "agents-teams", "pi-extension", "index.ts"),
		} {
			if _, err := os.Stat(p); err == nil {
				piExt = p
				break
			}
		}
	}
	socket := api.SocketPath()
	dash := "http://" + cfg.Server.Listen + "/"
	b, err := broker.New(broker.Options{
		Store: st, Config: cfg, ConfigRaw: raw,
		Adapters:   map[string]adapter.Adapter{"pi": pi.New(), "claude": claude.New(), "opencode": opencode.New(), "codex": codex.New()},
		MCPCommand: []string{self, "mcp"}, PiExtension: piExt, Socket: socket,
		DashboardURL: dash + "?token=" + tok,
		Logger:       log.New(os.Stderr, "", log.LstdFlags),
	})
	if err != nil {
		return err
	}
	defer b.Close()
	webFS, _ := fs.Sub(web.FS, "static")
	srv := &api.Server{B: b, Token: tok, Web: webFS}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log.Printf("agents-teams: socket %s, dashboard %s (token in %s), pi extension %q", socket, dash, api.TokenPath(), piExt)
	return srv.Serve(ctx, socket, cfg.Server.Listen)
}

// ---- CLI ----

type flags struct {
	fs   *flag.FlagSet
	args []string
}

func parse(name string, rest []string, def func(*flag.FlagSet)) (*flag.FlagSet, []string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	def(fs)
	// allow flags after positional args
	var pos []string
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return nil, nil, err
		}
		rest = fs.Args()
		if len(rest) > 0 {
			pos = append(pos, rest[0])
			rest = rest[1:]
		}
	}
	return fs, pos, nil
}

func agentFlag(fs *flag.FlagSet) *string {
	return fs.String("agent", os.Getenv("AT_AGENT_ID"), "act as this agent id")
}

func call(agent, method string, params any, out any) (json.RawMessage, error) {
	c := client.New(api.SocketPath(), agent)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	return c.Call(ctx, method, params, out)
}

func printJSON(raw json.RawMessage) {
	var v any
	json.Unmarshal(raw, &v)
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t).Round(time.Second)
	switch {
	case d < time.Minute:
		return d.String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%.1fh", d.Hours())
	}
}

func cli(cmd string, rest []string) error {
	var agent *string
	switch cmd {
	case "dashboard":
		tok, err := api.Token()
		if err != nil {
			return err
		}
		cfg, _, err := config.Load()
		if err != nil {
			return err
		}
		url := "http://" + cfg.Server.Listen + "/?token=" + tok
		fmt.Println(url)
		return notify.OpenURL(url)

	case "status":
		fs, _, err := parse(cmd, rest, func(fs *flag.FlagSet) { agent = agentFlag(fs) })
		if err != nil {
			return err
		}
		_ = fs
		var s broker.Status
		if _, err := call(*agent, "status", nil, &s); err != nil {
			return err
		}
		fmt.Printf("events %d   db %.1f MB%s\n", s.Seq, float64(s.DBBytes)/1e6, map[bool]string{true: "   ALL WORKERS PAUSED", false: ""}[s.Paused])
		printAgents(s.Agents)
		if len(s.Projects) > 0 {
			fmt.Println("\nProjects:")
			printProjects(os.Stdout, s.Projects)
		}
		if len(s.Tasks) > 0 {
			fmt.Println("\nOpen tasks:")
			printTasks(s.Tasks)
		}
		if len(s.Approvals) > 0 {
			fmt.Println("\nPending approvals:")
			for _, a := range s.Approvals {
				fmt.Printf("  %s  %s   (agents-teams approve|block|always %s)\n", a.ID, a.Summary, a.ID)
			}
		}
		if len(s.Questions) > 0 {
			fmt.Println("\nOpen questions:")
			for _, q := range s.Questions {
				fmt.Printf("  %s  %s → %s: %s\n", q.ID, q.From, q.To, q.Text)
			}
		}
		fmt.Println("\nResources:")
		for _, r := range s.Resources {
			hold := []string{}
			for _, l := range r.Holders {
				hold = append(hold, fmt.Sprintf("%s×%d (%s)", l.Owner, l.Amount, l.Reason))
			}
			fmt.Printf("  %-16s %s  %d/%d used, %d reserved  %s\n", r.Name, r.Kind, r.Used, r.Total, r.Reserved, strings.Join(hold, ", "))
		}
		if len(s.Ops) > 0 {
			fmt.Println("\n#ops:")
			for _, p := range s.Ops {
				fmt.Printf("  %s %s: %s\n", p.TS.Format("15:04"), p.Author, p.Text)
			}
		}
		return nil

	case "agents":
		var all *bool
		if _, _, err := parse(cmd, rest, func(fs *flag.FlagSet) { all = fs.Bool("all", false, "include exited") }); err != nil {
			return err
		}
		var r struct{ Agents []model.Agent }
		if _, err := call("", "agents.list", map[string]any{"all": *all}, &r); err != nil {
			return err
		}
		printAgents(r.Agents)
		return nil

	case "tasks":
		var state *string
		if _, _, err := parse(cmd, rest, func(fs *flag.FlagSet) { state = fs.String("state", "", "filter by state") }); err != nil {
			return err
		}
		var r struct{ Tasks []model.Task }
		if _, err := call("", "task.list", map[string]any{"state": *state}, &r); err != nil {
			return err
		}
		printTasks(r.Tasks)
		return nil

	case "task":
		if len(rest) != 1 {
			return fmt.Errorf("usage: task <id>")
		}
		var r struct {
			Task   model.Task
			Thread []model.Post
		}
		if _, err := call("", "task.get", map[string]any{"id": rest[0]}, &r); err != nil {
			return err
		}
		t := r.Task
		fmt.Printf("%s  [%s] %s\n  role %s  agent %s  model %s  by %s  chain %v\n", t.ID, t.State, t.Title, t.Role, t.AgentID, t.Model, t.CreatedBy, t.Chain)
		if t.Worktree != "" {
			fmt.Printf("  worktree %s (branch %s)\n", t.Worktree, t.Branch)
		}
		if t.Outcome != "" {
			fmt.Printf("  outcome %s %s\n", t.Outcome, t.Note)
		}
		fmt.Printf("\n%s\n", t.Body)
		if t.Result != "" {
			fmt.Printf("\n--- result ---\n%s\n", t.Result)
		}
		for _, p := range r.Thread {
			fmt.Printf("\n%s %s: %s", p.TS.Format("15:04"), p.Author, p.Text)
		}
		fmt.Println()
		return nil

	case "transcript":
		var n *int
		_, pos, err := parse(cmd, rest, func(fs *flag.FlagSet) { n = fs.Int("n", 50, "events") })
		if err != nil || len(pos) != 1 {
			return fmt.Errorf("usage: transcript <agent> [-n 50]")
		}
		var r struct{ Events []model.Event }
		if _, err := call("", "transcript", map[string]any{"id": pos[0], "last_n": *n}, &r); err != nil {
			return err
		}
		for _, e := range r.Events {
			fmt.Println(formatEvent(e))
		}
		return nil

	case "delegate":
		var role, to, dir, title, resume *string
		_, pos, err := parse(cmd, rest, func(fs *flag.FlagSet) {
			agent = agentFlag(fs)
			role = fs.String("role", "", "role")
			to = fs.String("to", "", "agent id")
			dir = fs.String("dir", "", "project dir (default: current dir)")
			title = fs.String("title", "", "card title")
			resume = fs.String("resume", "", "task id whose worker session to resume")
		})
		if err != nil {
			return err
		}
		if *dir == "" {
			*dir, _ = os.Getwd()
		}
		raw, err := call(*agent, "delegate", map[string]any{"role": *role, "to": *to, "task": strings.Join(pos, " "), "title": *title, "project_dir": *dir, "resume": *resume}, nil)
		if err != nil {
			return err
		}
		printJSON(raw)
		return nil

	case "send":
		var mode *string
		_, pos, err := parse(cmd, rest, func(fs *flag.FlagSet) { agent = agentFlag(fs); mode = fs.String("mode", "", "prompt|steer|follow_up") })
		if err != nil || len(pos) < 2 {
			return fmt.Errorf("usage: send <agent|user> [--mode m] <text>")
		}
		raw, err := call(*agent, "send", map[string]any{"to": pos[0], "text": strings.Join(pos[1:], " "), "mode": *mode}, nil)
		if err == nil {
			printJSON(raw)
		}
		return err

	case "poke":
		var force *bool
		_, pos, err := parse(cmd, rest, func(fs *flag.FlagSet) {
			agent = agentFlag(fs)
			force = fs.Bool("force", false, "type even if the prompt holds unsent text")
		})
		if err != nil || len(pos) < 2 {
			return fmt.Errorf("usage: poke <agent> [--force] <text>")
		}
		var r struct{ Agents []model.Agent }
		if _, err := call("", "agents.list", map[string]any{"all": false}, &r); err != nil {
			return err
		}
		for _, a := range r.Agents {
			if a.ID == pos[0] {
				return poke(a, strings.Join(pos[1:], " "), firstNonEmptyStr(*agent, "user"), *force)
			}
		}
		return fmt.Errorf("no live agent %q", pos[0])

	case "ask":
		var to *string
		_, pos, err := parse(cmd, rest, func(fs *flag.FlagSet) { agent = agentFlag(fs); to = fs.String("to", "user", "user or agent id") })
		if err != nil || len(pos) == 0 {
			return fmt.Errorf("usage: ask [--to X] <question>")
		}
		raw, err := call(*agent, "ask", map[string]any{"to": *to, "question": strings.Join(pos, " ")}, nil)
		if err == nil {
			printJSON(raw)
		}
		return err

	case "answer":
		_, pos, err := parse(cmd, rest, func(fs *flag.FlagSet) { agent = agentFlag(fs) })
		if err != nil || len(pos) < 2 {
			return fmt.Errorf("usage: answer <question-id> <text>")
		}
		_, err = call(*agent, "answer", map[string]any{"question_id": pos[0], "text": strings.Join(pos[1:], " ")}, nil)
		return err

	case "questions":
		var r struct{ Questions []model.Question }
		if _, err := call("", "questions", nil, &r); err != nil {
			return err
		}
		for _, q := range r.Questions {
			fmt.Printf("%s  %s → %s  [%s] %s %v\n", q.ID, q.From, q.To, q.TaskID, q.Text, q.Options)
		}
		return nil

	case "inbox":
		if _, _, err := parse(cmd, rest, func(fs *flag.FlagSet) { agent = agentFlag(fs) }); err != nil {
			return err
		}
		var r broker.InboxResult
		if _, err := call(*agent, "inbox", nil, &r); err != nil {
			return err
		}
		for _, e := range r.Items {
			fmt.Println(formatEvent(e))
		}
		return nil

	case "wait":
		var me *bool
		var ids *string
		var timeout *int
		if _, _, err := parse(cmd, rest, func(fs *flag.FlagSet) {
			agent = agentFlag(fs)
			me = fs.Bool("me", false, "wait for my inbox (default when --agent is set)")
			ids = fs.String("ids", "", "comma-separated agent/task ids")
			timeout = fs.Int("timeout", 600, "seconds")
		}); err != nil {
			return err
		}
		p := map[string]any{"me": *me || (*agent != "" && *ids == "")}
		if *ids != "" {
			p["ids"] = strings.Split(*ids, ",")
		}
		deadline := time.Now().Add(time.Duration(*timeout) * time.Second)
		var cursor *int64
		for time.Now().Before(deadline) {
			left := int(time.Until(deadline).Seconds())
			if left > 300 {
				left = 300
			}
			if left < 1 {
				left = 1
			}
			p["timeout_s"] = left
			if cursor != nil {
				p["cursor"] = *cursor
			}
			var r broker.WaitResult
			if _, err := call(*agent, "wait", p, &r); err != nil {
				return err
			}
			if len(r.Events) > 0 {
				for _, e := range r.Events {
					fmt.Println(formatEvent(e))
				}
				if *agent != "" && p["me"] == true {
					fmt.Println("\n(read the full items with at_inbox)")
				}
				return nil
			}
			c := r.Cursor
			cursor = &c
		}
		fmt.Println("timed out, nothing arrived")
		os.Exit(2)

	case "post":
		_, pos, err := parse(cmd, rest, func(fs *flag.FlagSet) { agent = agentFlag(fs) })
		if err != nil || len(pos) < 2 {
			return fmt.Errorf("usage: post <channel> <text>")
		}
		_, err = call(*agent, "post", map[string]any{"channel": pos[0], "text": strings.Join(pos[1:], " ")}, nil)
		return err

	case "abort", "close":
		if len(rest) != 1 {
			return fmt.Errorf("usage: %s <agent>", cmd)
		}
		_, err := call(os.Getenv("AT_AGENT_ID"), cmd, map[string]any{"id": rest[0]}, nil)
		return err

	case "projects":
		return cmdProjects()

	case "project":
		return projectCmd(rest)

	case "off", "on":
		if len(rest) != 1 {
			return fmt.Errorf("usage: %s <project>   (`agents-teams projects` lists them; `agents-teams pause` stops all workers)", cmd)
		}
		return setProject(map[string]any{"name": rest[0], "delegate": cmd == "on"})

	case "pause", "resume":
		_, err := call("", "pause.set", map[string]any{"paused": cmd == "pause"}, nil)
		return err

	case "approvals":
		var r struct{ Approvals []model.Approval }
		if _, err := call("", "approval.list", nil, &r); err != nil {
			return err
		}
		for _, a := range r.Approvals {
			fmt.Printf("%s  %s  (%s ago)\n", a.ID, a.Summary, ago(a.CreatedAt))
		}
		return nil

	case "approve", "block", "always":
		if len(rest) != 1 {
			return fmt.Errorf("usage: %s <approval-id>", cmd)
		}
		d := map[string]string{"approve": "allow", "block": "block", "always": "always"}[cmd]
		raw, err := call("", "approval.decide", map[string]any{"id": rest[0], "decision": d}, nil)
		if err == nil {
			printJSON(raw)
		}
		return err

	case "lease":
		return leaseCmd(rest)

	case "config":
		return configCmd(rest)

	case "export":
		var since, types *string
		if _, _, err := parse(cmd, rest, func(fs *flag.FlagSet) {
			since = fs.String("since", "", "RFC3339")
			types = fs.String("types", "", "comma-separated event types")
		}); err != nil {
			return err
		}
		p := map[string]any{"since": *since}
		if *types != "" {
			p["types"] = strings.Split(*types, ",")
		}
		var r struct{ Events []json.RawMessage }
		if _, err := call("", "export", p, &r); err != nil {
			return err
		}
		for _, e := range r.Events {
			fmt.Println(string(e))
		}
		return nil

	case "rpc":
		if len(rest) < 1 {
			return fmt.Errorf("usage: rpc <method> [json]")
		}
		var params any = map[string]any{}
		if len(rest) > 1 {
			if err := json.Unmarshal([]byte(rest[1]), &params); err != nil {
				return fmt.Errorf("params: %w", err)
			}
		}
		raw, err := call(os.Getenv("AT_AGENT_ID"), rest[0], params, nil)
		if err == nil {
			printJSON(raw)
		}
		return err
	}
	return fmt.Errorf("unknown command %q (see agents-teams help)", cmd)
}

func leaseCmd(rest []string) error {
	if len(rest) == 0 {
		rest = []string{"status"}
	}
	var agent *string
	switch rest[0] {
	case "status":
		var r struct {
			Resources []model.Resource
			Leases    []model.Lease
		}
		if _, err := call("", "lease.status", nil, &r); err != nil {
			return err
		}
		for _, x := range r.Resources {
			fmt.Printf("%-16s %-9s %d/%d used, %d reserved %s\n", x.Name, x.Kind, x.Used, x.Total, x.Reserved, x.Unit)
		}
		for _, l := range r.Leases {
			fmt.Printf("  %s  %s ×%d  %s  %q  expires in %s\n", l.ID, l.Resource, l.Amount, l.Owner, l.Reason, time.Until(l.ExpiresAt).Round(time.Second))
		}
		return nil
	case "acquire":
		var amount, min, ttl, wait *int
		var excl *bool
		_, pos, err := parse("lease acquire", rest[1:], func(fs *flag.FlagSet) {
			agent = agentFlag(fs)
			amount = fs.Int("amount", 0, "amount")
			min = fs.Int("min", 0, "minimum")
			excl = fs.Bool("exclusive", false, "exclusive")
			ttl = fs.Int("ttl", 900, "seconds")
			wait = fs.Int("wait", 0, "seconds to wait")
		})
		if err != nil || len(pos) < 2 {
			return fmt.Errorf("usage: lease acquire <resource> [--amount N] <reason>")
		}
		cwd, _ := os.Getwd() // whose project a lease of the user's counts for
		raw, err := call(*agent, "lease.acquire", map[string]any{"resource": pos[0], "amount": *amount, "min": *min, "exclusive": *excl,
			"ttl_s": *ttl, "wait_s": *wait, "reason": strings.Join(pos[1:], " "), "project_dir": cwd}, nil)
		if err == nil {
			printJSON(raw)
		}
		return err
	case "release", "renew":
		var ttl, amount *int
		_, pos, err := parse("lease", rest[1:], func(fs *flag.FlagSet) {
			agent = agentFlag(fs)
			ttl = fs.Int("ttl", 0, "seconds from now (default 900; with --amount: unchanged)")
			amount = fs.Int("amount", 0, "keep only this much of it")
		})
		if err != nil || len(pos) != 1 {
			return fmt.Errorf("usage: lease release <id> | lease renew <id> [--ttl S] [--amount N]")
		}
		if rest[0] == "release" {
			_, err = call(*agent, "lease.release", map[string]any{"id": pos[0]}, nil)
			return err
		}
		raw, err := call(*agent, "lease.renew", map[string]any{"id": pos[0], "ttl_s": *ttl, "amount": *amount}, nil)
		if err == nil {
			printJSON(raw)
		}
		return err
	}
	return fmt.Errorf("lease: unknown subcommand %q", rest[0])
}

func configCmd(rest []string) error {
	if len(rest) == 0 {
		rest = []string{"get"}
	}
	switch rest[0] {
	case "path":
		fmt.Println(config.Path())
		return nil
	case "get":
		var r struct{ TOML string }
		if _, err := call("", "config.get", nil, &r); err != nil {
			return err
		}
		fmt.Print(r.TOML)
		return nil
	case "set":
		if len(rest) != 3 {
			return fmt.Errorf("usage: config set <dotted.path> <json value>   e.g. config set limits.class.local 2")
		}
		var v json.RawMessage
		if json.Valid([]byte(rest[2])) {
			v = json.RawMessage(rest[2])
		} else {
			b, _ := json.Marshal(rest[2]) // bare string
			v = b
		}
		_, err := call("", "config.set", map[string]any{"path": rest[1], "value": v}, nil)
		if err == nil {
			fmt.Println("ok")
		}
		return err
	case "edit":
		ed := os.Getenv("EDITOR")
		if ed == "" {
			ed = "nano"
		}
		c := execCmd(ed, config.Path())
		if err := c.Run(); err != nil {
			return err
		}
		raw, _ := os.ReadFile(config.Path())
		if _, err := config.Parse(string(raw)); err != nil {
			return fmt.Errorf("the file has errors; the broker keeps its previous config until fixed: %w", err)
		}
		fmt.Println("saved; the broker reloads it within a few seconds")
		return nil
	}
	return fmt.Errorf("config: unknown subcommand %q", rest[0])
}

func printAgents(as []model.Agent) {
	if len(as) == 0 {
		fmt.Println("no agents")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tPROJECT\tKIND\tSTATE\tROLE\tMODEL\tTASK\tTOKENS\tAGE\tDIR")
	sort.Slice(as, func(i, j int) bool { return as[i].StartedAt.Before(as[j].StartedAt) })
	for _, a := range as {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", a.ID, firstNonEmptyStr(a.Project, "-"), a.Kind, a.State, a.Role, a.Model, a.TaskID,
			a.Usage.InputTokens+a.Usage.OutputTokens, ago(a.StartedAt), a.Cwd)
	}
	w.Flush()
}

func printTasks(ts []model.Task) {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATE\tROLE\tAGENT\tBY\tOUTCOME\tUPDATED\tTITLE")
	for _, t := range ts {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.State, t.Role, t.AgentID, t.CreatedBy, t.Outcome, ago(t.UpdatedAt), truncate(t.Title, 60))
	}
	w.Flush()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func formatEvent(e model.Event) string {
	var d map[string]any
	json.Unmarshal(e.Data, &d)
	s := func(k string) string {
		if v, ok := d[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	head := fmt.Sprintf("#%d %s %s", e.Seq, e.TS.Format("15:04:05"), e.Type)
	switch e.Type {
	case "task.result":
		return fmt.Sprintf("%s  task %s (%s on %s) %s %s\n%s", head, s("task_id"), s("role"), s("agent"), s("outcome"), s("note"), s("result"))
	case "message":
		return fmt.Sprintf("%s  from %s: %s", head, s("from"), s("text"))
	case "question":
		return fmt.Sprintf("%s  %s from %s: %s %s", head, s("question_id"), s("from"), s("question"), s("options"))
	case "answer":
		return fmt.Sprintf("%s  %s by %s: %s", head, s("question_id"), s("by"), s("answer"))
	case "agent.text":
		return fmt.Sprintf("%s  %s: %s", head, e.Agent, s("text"))
	case "agent.tool":
		return fmt.Sprintf("%s  %s %s %s %s", head, e.Agent, s("phase"), s("tool"), truncate(s("detail"), 160))
	case "approval.decided":
		return fmt.Sprintf("%s  %s %s", head, s("id"), s("state"))
	}
	return fmt.Sprintf("%s  agent=%s task=%s %s", head, e.Agent, e.Task, truncate(string(e.Data), 300))
}

func firstNonEmptyStr(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
