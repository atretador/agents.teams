package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/policy"
)

type delivery struct {
	text string
	mode adapter.Mode
}

type agentRT struct {
	model.Agent
	worker      adapter.Worker
	outbox      chan delivery
	inboxCursor int64
	lastHops    int // hop count of the last agent→agent message this agent received, at lastHopAt
	lastHopAt   time.Time
	busy        bool
	// Time budget: "" running, "status" interrupted and asked for a status (reportAsked), "extend" the
	// requester was asked (extQID) whether it may continue.
	waiters     int       // waits running for this agent
	lastWaitEnd time.Time // when its last wait returned
	// Waking an attached session (see wake.go)
	wakeSeq      int64     // the latest event it should read
	wakeSteer    bool      // one of them asked to steer
	waking       bool      // a wakeLoop runs for it
	wokenSeq     int64     // what it was last told about, at wokenAt
	wokenAt      time.Time //
	budgetPhase  string
	reportAsked  time.Time
	extQID       string
	budgetStatus string
	lastActive   time.Time
	pendingIn    int               // messages queued while busy: each runs as its own turn after the current one
	workerQs     map[string]string // our question id -> worker question id
	modelEntry   string            // registry name or "harness:model" this agent runs on
	modelLeases  []string          // leases held for its model's capacity (see capacity.go)
	occupied     bool              // last known occupancy of its model (see syncModelLeasesLocked)
}

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// Caller builds the policy identity for an agent id ("" or "user" = the human).
func (b *Broker) Caller(id string) (policy.Caller, error) {
	if id == "" || id == "user" {
		return policy.Caller{ID: "user", Kind: "user"}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a, ok := b.agents[id]
	if !ok || a.State == "exited" {
		return policy.Caller{}, errf("not_found", "unknown or exited agent %q (register first)", id)
	}
	if a.Kind == "attached" {
		a.lastActive = time.Now()
	}
	return policy.Caller{ID: a.ID, Kind: a.Kind, Harness: a.Harness, Project: a.Cwd}, nil
}

func (b *Broker) callerLocked(id string) policy.Caller {
	if a, ok := b.agents[id]; ok {
		return policy.Caller{ID: a.ID, Kind: a.Kind, Harness: a.Harness, Project: a.Cwd}
	}
	return policy.Caller{ID: "user", Kind: "user"}
}

type RegisterParams struct {
	Harness string `json:"harness"`
	Cwd     string `json:"cwd"`
	Pid     int    `json:"pid"`
	Name    string `json:"name"`
	Model   string `json:"model"`
	// Session is the harness's own id of the session. opencode hosts every session in one process, so
	// there the pid does not tell them apart.
	Session string `json:"session"`
}

func (b *Broker) Register(p RegisterParams) (string, error) {
	switch p.Harness {
	case "claude", "pi", "opencode", "codex":
	default:
		return "", errf("bad_request", "harness must be claude, pi, opencode or codex")
	}
	if p.Harness == "opencode" && p.Session != "" {
		p = b.ocSession(p)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attachLocked(p).ID, nil
}

// attachLocked returns the agent of a session: the one it has, also when it left the board, or a new one.
func (b *Broker) attachLocked(p RegisterParams) *agentRT {
	for _, a := range b.agents {
		if a.Kind != "attached" || a.Harness != p.Harness {
			continue
		}
		if p.Session != "" {
			if a.Session != p.Session {
				continue
			}
			back := a.State == "exited"
			moved := a.Pid != p.Pid || a.Cwd != p.Cwd
			a.Pid, a.Cwd, a.Name, a.lastActive = p.Pid, p.Cwd, firstNonEmpty(p.Name, a.Name), time.Now()
			if back {
				a.State, a.ExitedAt, a.ExitNote, a.inboxCursor = "idle", time.Time{}, "", b.seq
				b.emit("agent.registered", a.ID, "", "", a.Agent)
			}
			if back || moved {
				b.saveAgent(a)
			}
		} else if a.State == "exited" || a.Session != "" || p.Pid <= 0 || a.Pid != p.Pid || (p.Harness == "opencode" && a.Cwd != p.Cwd) {
			continue
		}
		if p.Model != "" && p.Model != a.Model {
			b.setModelLocked(a, p.Model)
		}
		return a
	}
	id := b.nextID(p.Harness)
	a := &agentRT{Agent: model.Agent{ID: id, Kind: "attached", Harness: p.Harness, Model: p.Model, Cwd: p.Cwd, Pid: p.Pid,
		Name: p.Name, Session: p.Session, State: "idle", StartedAt: time.Now()}, lastActive: time.Now()}
	a.modelEntry = p.Harness + ":" + p.Model
	a.Class = b.classOf(a.modelEntry)
	a.inboxCursor = b.seq
	b.agents[id] = a
	b.saveAgent(a)
	b.emit("agent.registered", id, "", "", a.Agent)
	b.syncModelLeasesLocked(a)
	return a
}

func (b *Broker) Unregister(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if a, ok := b.agents[id]; ok && a.Kind == "attached" {
		b.agentGoneLocked(a, "unregistered")
	}
}

// agentGoneLocked marks an agent exited and cleans up after it.
func (b *Broker) agentGoneLocked(a *agentRT, note string) {
	if a.State == "exited" {
		return
	}
	a.State, a.ExitedAt, a.ExitNote = "exited", time.Now(), note
	a.busy = false
	if a.outbox != nil {
		close(a.outbox)
		a.outbox = nil
	}
	held := map[string]bool{}
	for _, id := range a.modelLeases {
		held[id] = true
	}
	a.modelLeases = nil
	b.unloadIfIdleLocked(a.modelEntry)
	for _, l := range b.leases.ReleaseFor(a.ID) {
		b.emit("lease.released", a.ID, "", "", l)
		if !held[l.ID] { // model capacity comes and goes with every worker: not worth an #ops post
			b.postForLocked(l.Project, "ops", "agents.teams", fmt.Sprintf("lease %s on %s released (%s %s)", l.ID, l.Resource, a.ID, note))
		}
	}
	// Every open task this agent was on ends with it: a spawned worker's task fails, an
	// attached session's go back to the backlog. Keyed on AgentID as well as TaskID so a
	// stale TaskID (worker reused for a new task) cannot orphan the current one.
	var orphaned []*model.Task
	seen := map[string]bool{}
	for _, t := range b.tasks {
		if seen[t.ID] || (t.AgentID != a.ID && t.ID != a.TaskID) {
			continue
		}
		seen[t.ID] = true
		switch {
		case a.Kind == "spawned" && !b.closing && t.State != model.TaskDone && t.State != model.TaskBacklog:
			b.finishTaskLocked(t, "failed", "worker exited: "+note)
			orphaned = append(orphaned, t)
		case a.Kind == "attached" && t.AgentID == a.ID && t.State != model.TaskDone:
			t.State, t.AgentID, t.Note = model.TaskBacklog, "", "assignee "+a.ID+" left"
			b.saveTask(t)
		}
	}
	b.saveAgent(a)
	b.emit("agent.exited", a.ID, a.TaskID, "", map[string]any{"note": note})
	if a.Kind == "spawned" && !b.closing {
		if len(orphaned) == 0 && a.TaskID != "" {
			orphaned = []*model.Task{b.tasks[a.TaskID]}
		}
		for _, t := range orphaned {
			b.cleanupWorktreeLocked(t)
		}
	}
	go b.schedule()
}

func (b *Broker) setStateLocked(a *agentRT, state string) {
	if a.State == state || a.State == "exited" {
		return
	}
	a.State = state
	b.emit("agent.state", a.ID, a.TaskID, "", map[string]string{"state": state})
	b.syncModelLeasesLocked(a)
}

// ---- spawning workers ----

// startWorker runs outside mu: creates the worktree, starts the harness, and wires events.
// On failure it tries the next candidate model.
func (b *Broker) startWorker(taskID string) {
	b.mu.Lock()
	t := b.tasks[taskID]
	res, hasRes := b.reserved[taskID]
	delete(b.reserved, taskID)
	if t == nil || t.State != model.TaskWorking || t.AgentID != "" {
		b.releaseLeasesLocked(res.leases)
		b.mu.Unlock()
		return
	}
	cands := append([]string(nil), t.Candidates...)
	if hasRes && len(res.notes) > 0 {
		b.postLocked("task:"+t.ID, "agents.teams", strings.Join(res.notes, "\n"))
	}
	if hasRes {
		// start with the model whose capacity was reserved; earlier ones had no room
		for i, c := range cands {
			if c == res.entry {
				cands = cands[i:]
				break
			}
		}
	}
	role := b.cfg.Roles[t.Role]
	b.mu.Unlock()

	var lastErr error
	for i, cand := range cands {
		b.mu.Lock()
		if b.down[cand] != nil { // out of the rotation after a provider error
			if i == 0 && hasRes && cand == res.entry {
				b.releaseLeasesLocked(res.leases)
			}
			b.mu.Unlock()
			continue
		}
		var leases []string
		if i == 0 && hasRes && cand == res.entry {
			leases = res.leases
		} else {
			ids, notes, why := b.reserveNotedLocked(cand, firstNonEmpty(t.CreatedBy, "user"), t.ID, fmt.Sprintf("worker for %s (%s on %s)", t.ID, firstNonEmpty(t.Role, "task"), cand))
			if why != "" {
				b.mu.Unlock()
				continue
			}
			leases = ids
			if len(notes) > 0 {
				b.postLocked("task:"+t.ID, "agents.teams", strings.Join(notes, "\n"))
			}
		}
		ref := b.refOf(cand)
		harness, mdl := policy.SplitModel(ref)
		ad := b.opts.Adapters[harness]
		if ad == nil {
			b.releaseLeasesLocked(leases)
			b.mu.Unlock()
			lastErr = fmt.Errorf("no adapter for %s", harness)
			continue
		}
		id := b.nextID(harness)
		a := &agentRT{Agent: model.Agent{ID: id, Kind: "spawned", Harness: harness, Model: mdl, Class: b.classOf(cand), Role: t.Role,
			Cwd: t.ProjectDir, State: "working", TaskID: t.ID, Parent: t.CreatedBy, StartedAt: time.Now()},
			lastActive: time.Now(), busy: true, workerQs: map[string]string{}, modelEntry: cand, modelLeases: leases}
		b.leases.SetWorker(leases, id) // owner stays the requester; the leases end with this worker
		a.inboxCursor = b.seq
		b.agents[id] = a
		t.AgentID, t.Model = id, ref
		if t.StartedAt.IsZero() {
			t.StartedAt = time.Now()
		}
		b.saveTask(t)
		b.emit("agent.registered", id, t.ID, "", a.Agent)
		cwd := t.ProjectDir
		needWT := t.Profile == string(adapter.ProfileEditWorktree)
		if t.Worktree != "" { // a resumed task keeps the worktree its session worked in
			if _, err := os.Stat(t.Worktree); err == nil {
				cwd, needWT = t.Worktree, false
				a.Cwd = t.Worktree
			}
		}
		b.mu.Unlock()

		if needWT {
			wt, branch, err := b.makeWorktree(t.ProjectDir, t.ID)
			if err != nil {
				b.mu.Lock()
				t.AgentID, a.TaskID = "", ""
				b.agentGoneLocked(a, "worktree: "+err.Error())
				b.finishTaskLocked(t, "failed", "could not create a worktree: "+err.Error())
				b.mu.Unlock()
				return
			}
			cwd = wt
			b.mu.Lock()
			t.Worktree, t.Branch, a.Cwd = wt, branch, wt
			b.saveTask(t)
			b.mu.Unlock()
		}

		resume, prompt := t.Resume, ""
		if t.ResumeKind == "failover" && t.Failover != nil {
			// a session resumes only on its own harness; elsewhere the new worker gets a handoff
			if harness != t.Failover.Harness {
				resume = ""
			}
			prompt = b.failoverPrompt(t, resume != "", cwd)
		}
		spec := adapter.Spec{
			AgentID: id, Model: mdl, Thinking: role.Thinking, ResumeSession: resume, Cwd: cwd, Profile: adapter.Profile(t.Profile),
			Skills:       workerSkills(b.cfg.Workers.Skills, role.Skills),
			SystemAppend: b.workerSystemPrompt(a, t, role),
			Env:          map[string]string{"AT_AGENT_ID": id, "AT_SOCKET": b.opts.Socket},
			MCPCommand:   b.opts.MCPCommand, PiExtension: b.opts.PiExtension,
		}
		ctx, cancel := context.WithTimeout(b.ctx, 2*time.Minute)
		w, err := ad.Start(ctx, spec)
		cancel()
		b.mu.Lock()
		if err != nil {
			lastErr = err
			b.emit("agent.text", id, t.ID, "", map[string]any{"text": "start failed: " + err.Error(), "error": true})
			a.TaskID = "" // don't fail the task, try the next model
			b.agentGoneLocked(a, "start failed: "+err.Error())
			t.AgentID = ""
			b.postLocked("task:"+t.ID, "agents.teams", fmt.Sprintf("%s failed to start (%v); trying the next model", cand, err))
			b.mu.Unlock()
			continue
		}
		a.worker = w
		a.outbox = make(chan delivery, 64)
		go b.deliverLoop(a.ID, w, a.outbox)
		go b.pump(a.ID, w)
		a.outbox <- delivery{text: firstNonEmpty(prompt, b.taskPrompt(t)), mode: adapter.ModePrompt}
		b.saveAgent(a)
		b.mu.Unlock()
		return
	}
	b.mu.Lock()
	if t.AgentID == "" && t.State == model.TaskWorking {
		if lastErr == nil {
			// no room right now: back to the queue
			t.State = model.TaskQueued
			b.saveTask(t)
		} else {
			b.finishTaskLocked(t, "failed", "no model in the chain could start: "+lastErr.Error())
		}
	}
	b.mu.Unlock()
}

func (b *Broker) deliverLoop(id string, w adapter.Worker, ch chan delivery) {
	for d := range ch {
		ctx, cancel := context.WithTimeout(b.ctx, 30*time.Second)
		if err := w.Send(ctx, d.text, d.mode); err != nil {
			b.mu.Lock()
			b.emit("agent.text", id, "", "", map[string]any{"text": "delivery failed: " + err.Error(), "error": true})
			b.mu.Unlock()
		}
		cancel()
	}
}

func (b *Broker) workerSystemPrompt(a *agentRT, t *model.Task, role config.Role) string {
	var sb strings.Builder
	sb.WriteString(role.Guidance)
	fmt.Fprintf(&sb, "\n\nYou are agents.teams worker %s (role %s), working on task %s for %s.", a.ID, t.Role, t.ID, t.CreatedBy)
	sb.WriteString(" Your final message of each turn is sent back to them as the task result, so make it a complete, self-contained report.")
	sb.WriteString(" If you are blocked on a decision, use at_ask (to \"" + t.CreatedBy + "\" or \"user\") and then end your turn; the answer arrives as your next message.")
	sb.WriteString(" Before heavy CPU or GPU work, call at_lease_acquire and use only the amount granted.")
	if g := b.cfg.Guidance.Global; g != "" {
		sb.WriteString("\n\n" + g)
	}
	return sb.String()
}

func (b *Broker) taskPrompt(t *model.Task) string {
	var sb strings.Builder
	if t.ResumeKind == "restart" {
		fmt.Fprintf(&sb, "[agents.teams task %s from %s] The broker was restarted and interrupted your work; this is your session, resumed. Check where you were (git status, your last steps) and carry on with the task. Do not start over.", t.ID, t.CreatedBy)
		if t.Worktree != "" {
			fmt.Fprintf(&sb, " You are in your git worktree on branch %s.", t.Branch)
		}
		return sb.String()
	}
	fmt.Fprintf(&sb, "[agents.teams task %s from %s]\n", t.ID, t.CreatedBy)
	if t.ResumeKind == "followup" {
		fmt.Fprintf(&sb, "This continues your earlier task %s in the same session: you keep that context. New instructions:\n\n", t.ResumedFrom)
	}
	if t.Title != "" && t.Title != t.Body {
		sb.WriteString("# " + t.Title + "\n\n")
	}
	sb.WriteString(t.Body)
	if t.Worktree != "" {
		fmt.Fprintf(&sb, "\n\nYou are in a git worktree on branch %s (created from %s). Commit your work on this branch.", t.Branch, t.ProjectDir)
	}
	return sb.String()
}

// pump turns adapter events into broker state and events.
func (b *Broker) pump(id string, w adapter.Worker) {
	for ev := range w.Events() {
		b.mu.Lock()
		a := b.agents[id]
		if a == nil {
			b.mu.Unlock()
			continue
		}
		t := b.tasks[a.TaskID]
		tid := a.TaskID
		a.lastActive = time.Now()
		switch ev.Kind {
		case adapter.EvSession:
			a.Session = ev.Session
			b.saveAgent(a)
			if t != nil && ev.Session != "" {
				t.Session = ev.Session
				b.saveTask(t)
			}
		case adapter.EvTurnStart:
			a.busy = true
			b.setStateLocked(a, "working")
			if t != nil && t.State == model.TaskDone && t.Outcome == "completed" {
				t.State, t.Outcome = model.TaskWorking, ""
				b.saveTask(t)
			}
		case adapter.EvText:
			b.emit("agent.text", id, tid, "", map[string]any{"text": ev.Text})
		case adapter.EvToolStart:
			b.emit("agent.tool", id, tid, "", map[string]any{"tool": ev.Tool, "phase": "start", "detail": ev.Detail, "input": ev.Detail})
		case adapter.EvToolEnd:
			b.emit("agent.tool", id, tid, "", map[string]any{"tool": ev.Tool, "phase": "end", "detail": ev.Detail, "output": ev.Detail, "is_error": ev.IsError})
		case adapter.EvUsage:
			a.Usage = model.Usage{InputTokens: ev.Usage.InputTokens, OutputTokens: ev.Usage.OutputTokens, CostUSD: ev.Usage.CostUSD}
			b.emit("agent.usage", id, tid, "", map[string]any{"usage": a.Usage})
			if t != nil && t.Budget.MaxTokens > 0 && a.Usage.InputTokens+a.Usage.OutputTokens > t.Budget.MaxTokens && t.State != model.TaskDone {
				b.finishTaskLocked(t, "budget", fmt.Sprintf("token budget of %d used up", t.Budget.MaxTokens))
				go w.Close()
			}
		case adapter.EvTurnEnd:
			a.busy = false
			a.Turns++
			b.saveAgent(a)
			b.setStateLocked(a, "idle")
			if t != nil && ev.IsError && a.pendingIn == 0 && t.State != model.TaskDone && a.budgetPhase != "status" {
				// the backend ended the turn with an error. A provider error (endpoint down, rate or usage
				// limit, unknown model): the model leaves the rotation and the task moves to the next one.
				if kind := adapter.ProviderErrorKind(ev.Err); kind != "" && a.Kind == "spawned" && a.modelEntry != "" {
					b.markDownLocked(a.modelEntry, kind, ev.Err)
					if b.failoverLocked(a, t, kind, ev.Err, w) {
						break
					}
				}
				// anything else (a device budget, a tool or harness failure) is a failed task, not a completed one
				t.Result = ev.Text
				b.finishTaskLocked(t, "failed", ev.Text)
			} else if t != nil {
				b.turnEndedLocked(a, t, ev.Text, w)
			}
		case adapter.EvQuestion:
			qid := b.nextID("q")
			to := "user"
			q := &model.Question{ID: qid, From: id, To: to, TaskID: tid, Text: ev.Text, Options: ev.Options, CreatedAt: time.Now(), WorkerQID: ev.QuestionID}
			b.questions[qid] = q
			a.workerQs[qid] = ev.QuestionID
			b.st.Put("question", qid, q)
			b.setStateLocked(a, "waiting_user")
			if t != nil && t.State == model.TaskWorking {
				t.State = model.TaskNeedsUser
				b.saveTask(t)
			}
			b.emit("question", id, tid, to, questionData(q))
			go b.notifyUser(fmt.Sprintf("%s asks", id), ev.Text)
		case adapter.EvError:
			b.emit("agent.text", id, tid, "", map[string]any{"text": ev.Text, "error": true})
		case adapter.EvExit:
			a.worker = nil
			b.agentGoneLocked(a, firstNonEmpty(ev.Text, "exited"))
		}
		b.mu.Unlock()
	}
	b.mu.Lock()
	if a := b.agents[id]; a != nil && a.State != "exited" {
		a.worker = nil
		b.agentGoneLocked(a, "event stream ended")
	}
	b.mu.Unlock()
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func (b *Broker) turnEndedLocked(a *agentRT, t *model.Task, text string, w adapter.Worker) {
	if a.pendingIn > 0 {
		// more input is queued (e.g. an answer that arrived mid-turn): this turn is not the final one
		a.pendingIn--
		a.busy = true
		b.setStateLocked(a, "working")
		return
	}
	if t.State == model.TaskDone {
		return
	}
	if a.budgetPhase == "extend" { // its late status answer arrives while the requester still decides: record it, do not finish
		t.Result = text
		a.budgetStatus = firstNonEmpty(text, a.budgetStatus)
		b.saveTask(t)
		return
	}
	if a.budgetPhase == "status" { // the interrupted worker answered with its status: ask the requester
		b.askExtensionLocked(a, t, text)
		return
	}
	// waiting on its own question: not finished yet
	for _, q := range b.questions {
		if q.From == a.ID && !q.Answered && q.WorkerQID == "" {
			t.State = model.TaskNeedsUser
			if q.To != "user" {
				b.setStateLocked(a, "waiting_peer")
			} else {
				b.setStateLocked(a, "waiting_user")
			}
			t.Result = text
			b.saveTask(t)
			return
		}
	}
	if t.Budget.MaxTurns > 0 && a.Turns >= t.Budget.MaxTurns {
		b.finishTaskLocked(t, "budget", fmt.Sprintf("turn budget of %d used up", t.Budget.MaxTurns))
		go w.Close()
		return
	}
	t.Result = text
	b.finishTaskLocked(t, "completed", "")
}

// finishTaskLocked marks a task done and reports the result to whoever delegated it.
func (b *Broker) finishTaskLocked(t *model.Task, outcome, note string) {
	t.State, t.Outcome = model.TaskDone, outcome
	if note != "" {
		t.Note = note
	}
	b.saveTask(t)
	if a := b.agents[t.AgentID]; a != nil && a.Kind == "spawned" && a.TaskID == t.ID {
		b.syncModelLeasesLocked(a) // a finished worker idles without holding its model's capacity
	}
	data := map[string]any{"task_id": t.ID, "title": t.Title, "agent": t.AgentID, "role": t.Role, "outcome": outcome, "result": t.Result, "note": t.Note}
	b.emit("task.result", t.AgentID, t.ID, t.CreatedBy, data)
	b.pushToAgentLocked(t.CreatedBy, fmt.Sprintf("[agents.teams] task %s (%s on %s) %s.%s\n\n%s", t.ID, t.Role, t.AgentID, outcome,
		optional(" "+note), t.Result), adapter.ModeFollowUp)
	if t.CreatedBy == "user" {
		go b.notifyUser(fmt.Sprintf("Task %s %s", t.ID, outcome), truncate(firstNonEmpty(t.Title, t.Body), 120))
	}
	if t.Worktree != "" {
		b.postLocked("task:"+t.ID, "agents.teams", fmt.Sprintf("worktree %s (branch %s) — review and merge, or close the card to remove it if unchanged", t.Worktree, t.Branch))
	}
	go b.schedule()
}

func optional(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// pushToAgentLocked delivers text into a spawned worker's conversation. Attached
// sessions and the user read it from their inbox instead (the event was emitted already).
func (b *Broker) pushToAgentLocked(id, text string, mode adapter.Mode) bool {
	a := b.agents[id]
	if a == nil || a.Kind != "spawned" || a.outbox == nil || a.State == "exited" {
		return false
	}
	select {
	case a.outbox <- delivery{text: text, mode: mode}:
		// pi and claude merge a steer into the running turn; everything else gets its own turn
		if a.busy && (mode != adapter.ModeSteer || a.Harness == "opencode" || a.Harness == "codex") {
			a.pendingIn++
		}
		a.busy = true
		return true
	default:
		return false
	}
}

// discoverProviders reads pi's models.json to learn which providers are local.
func discoverProviders() map[string]config.ProvInfo {
	out := map[string]config.ProvInfo{}
	h, _ := os.UserHomeDir()
	raw, err := os.ReadFile(filepath.Join(h, ".pi", "agent", "models.json"))
	if err != nil {
		return out
	}
	var mj struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			Models  []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &mj) != nil {
		return out
	}
	for name, p := range mj.Providers {
		class := "cloud"
		if isLocalURL(p.BaseURL) {
			class = "local"
		}
		info := config.ProvInfo{BaseURL: p.BaseURL, Class: class}
		for _, m := range p.Models {
			info.Models = append(info.Models, m.ID)
		}
		sort.Strings(info.Models)
		out[name] = info
	}
	return out
}

func isLocalURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// ---- worktrees ----

func (b *Broker) makeWorktree(dir, taskID string) (string, string, error) {
	if dir == "" {
		return "", "", fmt.Errorf("task has no project_dir")
	}
	top, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", "", fmt.Errorf("%s is not a git repository", dir)
	}
	repo := strings.TrimSpace(string(top))
	b.mu.Lock()
	root := b.cfg.Workers.WorktreeRoot
	b.mu.Unlock()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", "", err
	}
	wt := filepath.Join(root, filepath.Base(repo)+"-"+taskID)
	branch := "at/" + taskID
	out, err := exec.Command("git", "-C", repo, "worktree", "add", "-b", branch, wt, "HEAD").CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("git worktree add: %s", strings.TrimSpace(string(out)))
	}
	return wt, branch, nil
}

// cleanupWorktreeLocked removes a task's worktree when it holds no changes:
// a clean working tree and no commits beyond the project's current HEAD.
func (b *Broker) cleanupWorktreeLocked(t *model.Task) {
	if t == nil || t.Worktree == "" {
		return
	}
	id, wt, branch, project := t.ID, t.Worktree, t.Branch, t.ProjectDir
	go func() {
		status, err := exec.Command("git", "-C", wt, "status", "--porcelain").Output()
		if err != nil || len(strings.TrimSpace(string(status))) > 0 {
			return // gone already, or uncommitted changes: keep for review
		}
		base, err := exec.Command("git", "-C", project, "rev-parse", "HEAD").Output()
		if err != nil {
			return
		}
		if exec.Command("git", "-C", wt, "merge-base", "--is-ancestor", "HEAD", strings.TrimSpace(string(base))).Run() != nil {
			return // the branch has commits the project does not: keep for review
		}
		exec.Command("git", "-C", project, "worktree", "remove", wt).Run()
		exec.Command("git", "-C", project, "branch", "-D", branch).Run()
		exec.Command("git", "-C", project, "worktree", "prune").Run()
		b.mu.Lock()
		if tt := b.tasks[id]; tt != nil {
			tt.Note = strings.TrimSpace(tt.Note + " (worktree had no changes and was removed)")
			tt.Worktree = ""
			b.saveTask(tt)
		}
		b.mu.Unlock()
	}()
}

// workerSkills is the global allowlist plus the role's, without duplicates.
func workerSkills(global, role []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range append(append([]string(nil), global...), role...) {
		if s = strings.TrimSpace(s); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
