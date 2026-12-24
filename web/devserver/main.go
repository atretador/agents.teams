//go:build ignore

// Dev-only mock of the agents.teams broker API for working on the dashboard.
//
//	go run ./web/devserver [-addr 127.0.0.1:7979] [-static web/static]
//
// Open http://127.0.0.1:7979/?token=dev
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/config"
)

type M = map[string]any

var (
	mu      sync.Mutex
	seq     int
	events  []M
	subs    = map[chan M]bool{}
	cfg     = config.Default()
	cfgTOML string
	paused  bool
	agents  []M
	tasks   []M
	posts   []M
	leases  []M
	apprs   []M
	nextID  = 100
	// a model out of the rotation after a provider error, as the broker reports it
	modelsDown = []M{{"entry": "opencode:muse-ember-1.1-free@opencode", "label": "opencode:muse-ember-1.1-free (opencode)", "kind": "unavailable",
		"reason": "server_error: Upstream request failed: Endpoint is unavailable.", "since": time.Now().Add(-12 * time.Minute).Format(time.RFC3339),
		"last_probe": time.Now().Add(-2 * time.Minute).Format(time.RFC3339), "probe_note": "server_error: Upstream request failed: Endpoint is unavailable.",
		"next_probe": time.Now().Add(3 * time.Minute).Format(time.RFC3339)}}
)

func now(off time.Duration) string { return time.Now().Add(off).UTC().Format(time.RFC3339) }
func id(p string) string           { nextID++; return fmt.Sprintf("%s%d", p, nextID) }

func emit(typ, agent, task string, data M) {
	seq++
	e := M{"seq": seq, "ts": now(0), "type": typ, "data": data}
	if agent != "" {
		e["agent"] = agent
	}
	if task != "" {
		e["task"] = task
	}
	events = append(events, e)
	for ch := range subs {
		select {
		case ch <- e:
		default:
		}
	}
}

func usage(in, out int, cost float64) M {
	return M{"input_tokens": in, "output_tokens": out, "cost_usd": cost}
}

func seed() {
	agents = []M{
		{"id": "claude-1", "kind": "attached", "harness": "claude", "model": "claude-opus-4", "role": "", "cwd": "/home/dev/src/agents.teams", "pid": 4242, "state": "working", "task_id": "", "name": "main", "project": "agents.teams", "started_at": now(-3 * time.Hour), "usage": usage(120000, 18000, 2.4), "turns": 41},
		{"id": "pi-1", "kind": "attached", "harness": "pi", "model": "local/large-model", "cwd": "/home/dev/src/game", "pid": 5151, "state": "idle", "project": "game", "started_at": now(-80 * time.Minute), "usage": usage(54000, 6000, 0), "turns": 12},
		{"id": "codex-1", "kind": "attached", "harness": "codex", "model": "gpt-5.5-codex", "cwd": "/home/dev/src/website", "pid": 6161, "state": "idle", "started_at": now(-9 * time.Minute), "usage": usage(8000, 900, 0), "turns": 2},
		{"id": "w-ex1", "kind": "spawned", "harness": "opencode", "model": "opencode/mimo-v2.5", "role": "explorer", "project": "agents.teams", "parent": "claude-1", "state": "working", "task_id": "t3", "started_at": now(-6 * time.Minute), "usage": usage(31000, 2200, 0.01), "turns": 9},
		{"id": "w-im1", "kind": "spawned", "harness": "pi", "model": "local/large-model", "role": "implementer", "project": "agents.teams", "parent": "pi-1", "state": "waiting_user", "task_id": "t4", "started_at": now(-25 * time.Minute), "usage": usage(88000, 9100, 0), "turns": 22},
		{"id": "w-rv0", "kind": "spawned", "harness": "opencode", "model": "opencode/deepseek-v4-flash-free", "role": "reviewer", "state": "exited", "task_id": "t6", "started_at": now(-2 * time.Hour), "usage": usage(40000, 3000, 0), "turns": 7},
	}
	mk := func(i, title, state, role, agent string, age time.Duration) M {
		return M{"id": i, "title": title, "body": "Details for: " + title, "state": state, "role": role, "agent_id": agent, "created_by": "claude-1", "project_dir": "/home/dev/src/agents.teams", "project": "agents.teams", "worktree": "", "chain": []string{"claude-1"}, "outcome": "", "result": "", "created_at": now(-age), "updated_at": now(-age / 2), "budget": M{"max_turns": 30, "max_minutes": 15}}
	}
	tasks = []M{
		mk("t1", "Write integration tests for lease expiry", "backlog", "tester", "", 50*time.Minute),
		mk("t2", "Survey adapter interfaces for streaming gaps", "queued", "explorer", "", 12*time.Minute),
		mk("t5", "Implement retention pruning with VACUUM", "pending_approval", "implementer", "", 9*time.Minute),
		mk("t3", "Where is policy.Evaluate called from?", "working", "explorer", "w-ex1", 7*time.Minute),
		mk("t4", "Add grants matrix endpoint", "needs_user", "implementer", "w-im1", 26*time.Minute),
	}
	tasks[4]["worktree"] = "/home/dev/.local/share/agents-teams/worktrees/t4"
	tasks[4]["chain"] = []string{"claude-1", "pi-1", "w-im1"}
	for i := 6; i < 30; i++ {
		t := mk(fmt.Sprintf("t%d", i), fmt.Sprintf("Finished chore #%d", i), "done", "explorer", "w-rv0", time.Duration(i)*20*time.Minute)
		t["outcome"] = "ok"
		t["result"] = "Completed. See src/foo.go:42."
		if i == 8 {
			t["outcome"] = "failed"
			t["result"] = "Budget exceeded after 30 turns."
		}
		tasks = append(tasks, t)
	}
	apprs = []M{{"id": "a1", "from": "pi-1", "verb": "delegate", "target": "role:implementer", "role": "implementer", "class": "claude", "task_id": "t5", "summary": "pi-1 wants to start an implementer on claude:sonnet for 'Implement retention pruning'", "state": "pending", "created_at": now(-9 * time.Minute)}}
	leases = []M{
		{"id": "l1", "resource": "gpu.vram", "amount": 14, "owner": "claude-1", "worker": "w-im1", "auto": true, "reason": "local/large-model in use", "acquired_at": now(-5 * time.Minute), "expires_at": now(10 * time.Minute)},
		{"id": "l2", "resource": "cpu.threads", "amount": 6, "owner": "claude-1", "project": "agents.teams", "reason": "go test ./...", "acquired_at": now(-2 * time.Minute), "expires_at": now(13 * time.Minute)},
		{"id": "l3", "resource": "cpu.threads", "amount": 4, "owner": "w-im1", "project": "agents.teams", "reason": "build", "acquired_at": now(-9 * time.Minute), "expires_at": now(6 * time.Minute)},
		{"id": "l4", "resource": "gpu", "amount": 1, "exclusive": true, "owner": "pi-1", "project": "game", "reason": "3D asset generation", "acquired_at": now(-1 * time.Minute), "expires_at": now(14 * time.Minute)},
	}
	cfg.Resources["gpu.vram"] = config.Resource{Kind: "counted", Total: 24, Reserved: 10, Unit: "GiB"}
	cfg.Resources["cpu.threads"] = config.Resource{Kind: "counted", Total: 16, Reserved: 2, Unit: "threads"} // fixed so demo screenshots do not show the host
	cfg.Resources["ram"] = config.Resource{Kind: "counted", Total: 64, Reserved: 14, Unit: "GiB", Note: "system memory"}
	cfg.Projects["agents.teams"] = config.Project{Dir: "/home/dev/src/agents.teams", Delegate: true, Caps: map[string]int{"cpu.threads": 10}}
	cfg.Projects["game"] = config.Project{Dir: "/home/dev/src/game", Caps: map[string]int{"cpu.threads": 4, "ram": 16}}
	posts = []M{
		{"id": "p1", "channel": "ops", "author": "broker", "project": "agents.teams", "text": "🔒 cpu.threads ×6 → claude-1: go test ./... · agents.teams 10/10", "ts": now(-5 * time.Minute)},
		{"id": "p2", "channel": "ops", "author": "broker", "text": "policy: pi-1 -> role:implementer needs approval (a1)", "ts": now(-9 * time.Minute)},
		{"id": "p3", "channel": "lobby", "author": "claude-1", "project": "agents.teams", "text": "Anyone touched internal/policy recently?", "ts": now(-30 * time.Minute)},
		{"id": "p4", "channel": "lobby", "author": "pi-1", "project": "game", "text": "No, but w-im1 is working in the api package.", "ts": now(-28 * time.Minute)},
		{"id": "p5", "channel": "task:t4", "author": "w-im1", "text": "Started on the matrix endpoint; need to know the JSON shape.", "ts": now(-20 * time.Minute)},
	}
	emit("agent.text", "w-ex1", "t3", M{"text": "Searching for callers of policy.Evaluate."})
	emit("agent.tool", "w-ex1", "t3", M{"name": "grep", "input": M{"pattern": "Evaluate\\("}, "output": "internal/broker/delegate.go:88\ninternal/api/rpc.go:140"})
	emit("agent.text", "w-im1", "t4", M{"text": "I have the handler drafted. Need a decision on pagination."})
	emit("question", "w-im1", "t4", M{"question_id": "q1", "question": "Should the matrix endpoint paginate callers?", "options": []string{"yes", "no"}})
	emit("agent.tool", "w-im1", "t4", M{"name": "bash", "input": M{"command": "go build ./..."}, "output": "ok"})
}

func find(list []M, id string) M {
	for _, x := range list {
		if x["id"] == id {
			return x
		}
	}
	return nil
}

func status() M {
	var open []M
	for _, t := range tasks {
		if t["state"] != "done" {
			open = append(open, t)
		}
	}
	var ops []M
	for _, p := range posts {
		if p["channel"] == "ops" {
			ops = append(ops, p)
		}
	}
	return M{"agents": agents, "tasks": open, "leases": leases, "resources": resources(), "approvals": pending(), "ops": ops, "projects": projects()["projects"], "paused": paused,
		"models_down": modelsDown}
}

func pending() []M {
	out := []M{}
	for _, a := range apprs {
		if a["state"] == "pending" {
			out = append(out, a)
		}
	}
	return out
}

// crowd adds what a busy day looks like: a dozen workers and the per-model pools the registry makes.
func crowd() {
	for i, m := range []string{"opencode-go/deepseek-v4.1-flash", "opencode-go/deepseek-v4.1-flash", "", "opencode-go/deepseek-v4.1-flash",
		"opencode-go/deepseek-v4.1-flash", "opencode-go/muse-ember-1.1-free", "opencode-go/deepseek-v4.1-flash", "local/qwen4-35b-exe"} {
		h, st := "opencode", "working"
		if m == "" {
			h = "claude"
		}
		if i%3 == 1 {
			st = "idle"
		}
		agents = append(agents, M{"id": fmt.Sprintf("%s-%d", h, 313+i), "kind": "spawned", "harness": h, "model": m, "role": "implementer-big-cloud-only",
			"state": st, "started_at": now(-time.Duration(i+1) * 7 * time.Minute), "usage": usage(20000*(i+1), 3000, 0), "turns": 4 + i})
	}
	for _, n := range []string{"model:anhanga:qwen4-35b-exe", "model:anhanga:qwen4-35b-exp", "provider:anhanga", "provider:anhanga-nf", "gpu-perf"} {
		cfg.Resources[n] = config.Resource{Kind: "counted", Total: 2}
	}
	tasks = append(tasks, M{"id": "t-240", "title": "SG modding gaps (sim), resumed on new model", "body": "x", "state": "working",
		"role": "implementer-big-cloud-only", "agent_id": "opencode-318", "created_by": "user", "chain": []string{"user"}, "created_at": now(-40 * time.Minute),
		"updated_at": now(-time.Minute), "budget": M{}})
}

// projects is the registry with what each project leases, as the broker lists it.
func projects() M {
	names := []string{}
	for n := range cfg.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	out := []M{}
	for _, n := range names {
		p, used, ids := cfg.Projects[n], map[string]int{}, []string{}
		for _, l := range leases {
			if l["project"] == n {
				used[l["resource"].(string)] += l["amount"].(int)
			}
		}
		for _, a := range agents {
			if a["project"] == n && a["state"] != "exited" {
				ids = append(ids, a["id"].(string))
			}
		}
		out = append(out, M{"name": n, "dir": p.Dir, "delegate": p.Delegate, "caps": p.Caps, "used": used, "agents": ids})
	}
	free := []M{}
	for _, a := range agents {
		if a["project"] == nil && a["kind"] == "attached" {
			free = append(free, M{"dir": a["cwd"], "agents": []string{a["id"].(string)}})
		}
	}
	return M{"projects": out, "unregistered": free}
}

// setProjects saves a changed registry the way the broker does: validated, or not at all.
func setProjects(ps map[string]config.Project) (any, string, string) {
	old := cfg.Projects
	cfg.Projects = ps
	if err := cfg.Validate(); err != nil {
		cfg.Projects = old
		return nil, "bad_request", err.Error()
	}
	cfgTOML, _ = config.Encode(cfg)
	emit("config.changed", "", "", M{})
	return M{}, "", ""
}

func resources() []M {
	var out []M
	for name, r := range cfg.Resources {
		used := 0
		hold := []M{}
		for _, l := range leases {
			if l["resource"] == name {
				used += l["amount"].(int)
				hold = append(hold, l)
			}
		}
		out = append(out, M{"name": name, "kind": r.Kind, "total": r.Total, "used": used, "reserved": r.Reserved, "holders": hold})
	}
	return out
}

func rpc(method string, p M) (any, string, string) {
	mu.Lock()
	defer mu.Unlock()
	str := func(k string) string { s, _ := p[k].(string); return s }
	switch method {
	case "status":
		return status(), "", ""
	case "models.probe":
		if p["clear"] == true {
			modelsDown = []M{}
		}
		return M{"ok": true}, "", ""
	case "agents.list":
		out := []M{}
		for _, a := range agents {
			if p["all"] == true || a["state"] != "exited" {
				out = append(out, a)
			}
		}
		return M{"agents": out}, "", ""
	case "task.list":
		return M{"tasks": tasks}, "", ""
	case "task.get":
		t := find(tasks, str("id"))
		if t == nil {
			return nil, "not_found", "no such task"
		}
		th := []M{}
		for _, x := range posts {
			if x["channel"] == "task:"+str("id") {
				th = append(th, x)
			}
		}
		ev := []M{}
		for _, e := range events {
			if e["task"] == t["id"] {
				ev = append(ev, e)
			}
		}
		return M{"task": t, "thread": th, "events": ev}, "", ""
	case "task.create":
		t := M{"id": id("t"), "title": str("title"), "body": str("body"), "state": "backlog", "role": str("role"), "agent_id": "", "created_by": "user", "project_dir": str("project_dir"), "chain": []string{}, "created_at": now(0), "updated_at": now(0)}
		tasks = append(tasks, t)
		emit("task.created", "", t["id"].(string), M{"task": t})
		return t, "", ""
	case "task.update":
		t := find(tasks, str("id"))
		if t == nil {
			return nil, "not_found", "no such task"
		}
		for _, k := range []string{"state", "title", "body", "outcome"} {
			if v, ok := p[k]; ok {
				t[k] = v
			}
		}
		t["updated_at"] = now(0)
		emit("task.updated", "", str("id"), M{"state": t["state"]})
		return t, "", ""
	case "task.comment", "post":
		ch := str("channel")
		if method == "task.comment" {
			ch = "task:" + str("id")
		}
		po := M{"id": id("p"), "channel": ch, "author": "user", "text": str("text"), "ts": now(0)}
		posts = append(posts, po)
		emit("post", "", "", po)
		return po, "", ""
	case "channel.read":
		out := []M{}
		for _, x := range posts {
			if x["channel"] == str("channel") {
				out = append(out, x)
			}
		}
		return M{"posts": out}, "", ""
	case "approval.list":
		return M{"approvals": pending()}, "", ""
	case "approval.decide":
		a := find(apprs, str("id"))
		if a == nil {
			return nil, "not_found", "no such approval"
		}
		a["state"] = map[string]string{"allow": "allowed", "always": "allowed", "block": "blocked"}[str("decision")]
		a["decided_by"] = "user"
		if t := find(tasks, a["task_id"].(string)); t != nil {
			if a["state"] == "allowed" {
				t["state"] = "queued"
			} else {
				t["state"] = "backlog"
			}
		}
		emit("approval.decided", "", a["task_id"].(string), M{"id": a["id"], "state": a["state"]})
		emit("task.updated", "", a["task_id"].(string), M{})
		return a, "", ""
	case "lease.status":
		return M{"resources": resources(), "leases": leases}, "", ""
	case "lease.release":
		for i, l := range leases {
			if l["id"] == str("id") {
				leases = append(leases[:i], leases[i+1:]...)
				emit("lease.released", "", "", M{"id": l["id"], "resource": l["resource"]})
				return M{}, "", ""
			}
		}
		return nil, "not_found", "no such lease"
	case "project.list":
		return projects(), "", ""
	case "project.register":
		ps, name := maps.Clone(cfg.Projects), str("name")
		if name == "" {
			name = filepath.Base(str("dir"))
		}
		if _, taken := ps[name]; taken {
			return nil, "conflict", "there is a project named " + name + " already: pass another name"
		}
		ps[name] = config.Project{Dir: str("dir"), Delegate: cfg.Policy.NewProjectsDelegate}
		if _, code, msg := setProjects(ps); code != "" {
			return nil, code, msg
		}
		for _, a := range agents {
			if a["cwd"] == str("dir") {
				a["project"] = name
			}
		}
		return M{"registered": true, "project": M{"name": name}}, "", ""
	case "project.set":
		ps, name := maps.Clone(cfg.Projects), str("name")
		pr, ok := ps[name]
		if !ok {
			return nil, "not_found", "no project " + name
		}
		if d, ok := p["delegate"].(bool); ok {
			pr.Delegate = d
		}
		if d := str("dir"); d != "" {
			pr.Dir = d
		}
		if caps, ok := p["caps"].(M); ok {
			pr.Caps = maps.Clone(pr.Caps)
			if pr.Caps == nil {
				pr.Caps = map[string]int{}
			}
			for r, n := range caps {
				if pr.Caps[r] = int(n.(float64)); pr.Caps[r] == 0 {
					delete(pr.Caps, r)
				}
			}
		}
		if to := str("rename"); to != "" && to != name {
			delete(ps, name)
			for _, list := range [][]M{agents, tasks, leases, posts} {
				for _, x := range list {
					if x["project"] == name {
						x["project"] = to
					}
				}
			}
			name = to
		}
		ps[name] = pr
		return setProjects(ps)
	case "project.remove":
		ps := maps.Clone(cfg.Projects)
		delete(ps, str("name"))
		for _, a := range agents {
			if a["project"] == str("name") {
				delete(a, "project")
			}
		}
		return setProjects(ps)
	case "pause.set":
		paused, _ = p["paused"].(bool)
		emit("pause.changed", "", "", M{"paused": paused})
		return M{}, "", ""
	case "send", "answer":
		emit("message", "user", "", M{"text": str("text")})
		if method == "answer" {
			emit("answer", "", "t4", M{"question_id": str("question_id"), "text": str("text")})
			if t := find(tasks, "t4"); t != nil {
				t["state"] = "working"
				emit("task.updated", "", "t4", M{})
			}
			return M{}, "", ""
		}
		return M{"message_id": id("m"), "delivered": true}, "", ""
	case "abort", "close":
		if a := find(agents, str("id")); a != nil {
			a["state"] = map[string]string{"abort": "idle", "close": "exited"}[method]
			emit("agent.state", str("id"), "", M{"state": a["state"]})
		}
		return M{}, "", ""
	case "config.get":
		return M{"config": cfg, "toml": cfgTOML}, "", ""
	case "config.put":
		c, err := config.Parse(str("toml"))
		if err != nil {
			return nil, "bad_request", err.Error()
		}
		cfg = c
		cfgTOML = str("toml")
		emit("config.changed", "", "", M{})
		return M{"config": cfg}, "", ""
	case "config.set":
		b, _ := json.Marshal(cfg)
		var m M
		json.Unmarshal(b, &m)
		parts := strings.Split(str("path"), ".")
		cur := m
		for _, k := range parts[:len(parts)-1] {
			n, ok := cur[k].(M)
			if !ok {
				n = M{}
				cur[k] = n
			}
			cur = n
		}
		cur[parts[len(parts)-1]] = p["value"]
		b, _ = json.Marshal(m)
		c, err := config.Parse("")
		if err == nil {
			c = &config.Config{}
			err = json.Unmarshal(b, c)
		}
		if err != nil {
			return nil, "bad_request", err.Error()
		}
		if err := c.Validate(); err != nil {
			return nil, "bad_request", err.Error()
		}
		cfg = c
		cfgTOML, _ = config.Encode(cfg)
		emit("config.changed", "", "", M{})
		return M{"config": cfg}, "", ""
	case "transcript":
		return M{"events": events}, "", ""
	}
	return nil, "bad_request", "unknown method " + method
}

func ticker() {
	n := 0
	for range time.Tick(4 * time.Second) {
		mu.Lock()
		n++
		switch n % 4 {
		case 0:
			emit("agent.text", "w-ex1", "t3", M{"text": fmt.Sprintf("Found another call site (#%d) in internal/broker.", n)})
		case 1:
			emit("agent.tool", "w-ex1", "t3", M{"name": "read", "input": M{"path": "internal/broker/delegate.go"}, "output": "package broker ..."})
		case 2:
			if a := find(agents, "w-ex1"); a != nil {
				u := a["usage"].(M)
				u["input_tokens"] = u["input_tokens"].(int) + 900
				u["output_tokens"] = u["output_tokens"].(int) + 120
				emit("agent.usage", "w-ex1", "t3", M{"usage": u})
			}
		case 3:
			po := M{"id": id("p"), "channel": "ops", "author": "broker", "text": fmt.Sprintf("heartbeat %d", n), "ts": now(0)}
			posts = append(posts, po)
			emit("post", "", "", po)
		}
		mu.Unlock()
	}
}

func auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if tok != "dev" {
			http.Error(w, "unauthorized", 401)
			return
		}
		next(w, r)
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:7979", "listen address")
	static := flag.String("static", "web/static", "static dir")
	crowded := flag.Bool("crowded", false, "a busy day: many workers and resource pools, to check the layout holds")
	flag.Parse()
	seed()
	if *crowded {
		crowd()
	}
	cfgTOML, _ = config.Encode(cfg)
	go ticker()
	http.HandleFunc("/rpc", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params M      `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Params == nil {
			req.Params = M{}
		}
		res, code, msg := rpc(req.Method, req.Params)
		w.Header().Set("Content-Type", "application/json")
		if code != "" {
			json.NewEncoder(w).Encode(M{"error": M{"code": code, "message": msg}})
			return
		}
		json.NewEncoder(w).Encode(M{"result": res})
	}))
	http.HandleFunc("/events", auth(func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		var since int
		fmt.Sscanf(r.URL.Query().Get("since"), "%d", &since)
		ch := make(chan M, 64)
		mu.Lock()
		var replay []M
		for _, e := range events {
			if e["seq"].(int) > since {
				replay = append(replay, e)
			}
		}
		subs[ch] = true
		mu.Unlock()
		defer func() { mu.Lock(); delete(subs, ch); mu.Unlock() }()
		send := func(e M) {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], b)
			fl.Flush()
		}
		fmt.Fprint(w, ": hello\n\n")
		fl.Flush()
		for _, e := range replay {
			send(e)
		}
		hb := time.NewTicker(15 * time.Second)
		for {
			select {
			case e := <-ch:
				send(e)
			case <-hb.C:
				fmt.Fprint(w, ": hb\n\n")
				fl.Flush()
			case <-r.Context().Done():
				return
			}
		}
	}))
	http.Handle("/", http.FileServer(http.Dir(*static)))
	log.Printf("dashboard dev server: http://%s/?token=dev", *addr)
	if _, err := os.Stat(*static); err != nil {
		log.Fatal(err)
	}
	log.Fatal(http.ListenAndServe(*addr, nil))
}
