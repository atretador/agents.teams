// Package broker is the agents.teams core: participants, tasks, delegation,
// messaging, approvals, leases and the event log. All state lives behind one
// mutex; adapters and notifications run in their own goroutines.
package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/lease"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/ocserver"
	"github.com/atretador/agents.teams/internal/policy"
	"github.com/atretador/agents.teams/internal/store"
)

// Err is an API-level error with a code from docs/API.md.
type Err struct {
	Code string
	Msg  string
}

func (e *Err) Error() string { return e.Code + ": " + e.Msg }

func errf(code, format string, a ...any) error {
	return &Err{Code: code, Msg: fmt.Sprintf(format, a...)}
}

type Options struct {
	Store        *store.Store
	Config       *config.Config
	ConfigRaw    string
	Adapters     map[string]adapter.Adapter
	MCPCommand   []string // how workers run the MCP shim
	PiExtension  string   // path to the pi extension for pi workers
	Socket       string   // exported to workers as AT_SOCKET
	DashboardURL string   // for notifications
	Logger       *log.Logger
}

type Broker struct {
	mu      sync.Mutex
	closing bool // set by Close: worker exits during shutdown must not fail their tasks
	opts    Options
	log     *log.Logger
	st      *store.Store

	cfg       *config.Config
	cfgRaw    string
	cfgMod    time.Time
	cfgBroken bool // the file on disk has errors; cfg is the last good one

	seq     int64
	ring    []model.Event // recent events for wait/SSE
	changed chan struct{} // closed and replaced on every event
	subs    map[chan model.Event]struct{}

	agents    map[string]*agentRT
	tasks     map[string]*model.Task
	approvals map[string]*approvalRT
	questions map[string]*model.Question
	leases    *lease.Manager
	ruleHist  map[int][]time.Time    // rule index -> delegate times (max_per_hour)
	reserved  map[string]reservation // task id -> capacity reserved for its worker, until it starts
	paused    bool
	providers map[string]config.ProvInfo
	installed map[string]bool             // harness -> it can start workers here
	down      map[string]*model.ModelDown // model entry -> out of the rotation after a provider error (health.go)
	probing   map[string]bool             // model entry -> a probe is running

	oc       *ocserver.Server   // opencode's background service, nil when it is not running (wake.go)
	ocRecent []ocserver.Session // its latest sessions
	wake     waker

	places      map[string]place // folder -> where it really is (projects.go)
	leasesSaved string           // the leases last written to the store; guarded by the lease manager's lock

	ctx    context.Context
	cancel context.CancelFunc
	bg     sync.WaitGroup // background runtime stops (managed.go); Close waits for them
}

const ringSize = 5000

func New(o Options) (*Broker, error) {
	if o.Logger == nil {
		o.Logger = log.New(os.Stderr, "agents-teams ", log.LstdFlags)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Broker{
		opts: o, log: o.Logger, st: o.Store, cfg: o.Config, cfgRaw: o.ConfigRaw,
		changed: make(chan struct{}), subs: map[chan model.Event]struct{}{},
		agents: map[string]*agentRT{}, tasks: map[string]*model.Task{}, approvals: map[string]*approvalRT{},
		questions: map[string]*model.Question{}, ruleHist: map[int][]time.Time{}, reserved: map[string]reservation{},
		down: map[string]*model.ModelDown{}, probing: map[string]bool{}, places: map[string]place{}, wake: newWaker(),
		leases: lease.New(o.Config.LeaseResources()), ctx: ctx, cancel: cancel,
	}
	b.leases.OnPending = b.onLeasePending
	if fi, err := os.Stat(config.Path()); err == nil {
		b.cfgMod = fi.ModTime()
	}
	b.providers = discoverProviders()
	b.installed = map[string]bool{}
	for h, ad := range o.Adapters {
		av, ok := ad.(adapter.Availabler)
		b.installed[h] = !ok || av.Available()
	}
	b.seq = b.st.LastSeq()
	b.paused = b.st.GetMeta("paused") == "true"
	if err := b.load(); err != nil {
		return nil, err
	}
	b.restoreLeases()
	b.leases.OnChange = b.saveLeases
	b.syncProjectsLocked() // nothing else runs yet
	go b.loop()
	go b.watchSessions()
	go b.schedule() // tasks requeued by a restart
	return b, nil
}

// budgetGrace is how long a worker gets to report after its time budget ran out.
const budgetGrace = 5 * time.Minute

func (b *Broker) Close() {
	b.cancel()
	defer b.bg.Wait() // a pending runtime stop sees the cancel and returns; none runs the CLI after Close
	b.mu.Lock()
	b.closing = true // workers exiting now are the shutdown, not their tasks failing: they resume on the next start
	var ws []adapter.Worker
	for _, a := range b.agents {
		if a.worker != nil {
			ws = append(ws, a.worker)
		}
	}
	b.mu.Unlock()
	for _, w := range ws {
		w.Close()
	}
}

func (b *Broker) load() error {
	now := time.Now()
	sessions := map[string]string{} // agent id -> harness session id, from the stored agent records
	if err := b.st.All("agent", func(d []byte) error {
		var a model.Agent
		if json.Unmarshal(d, &a) != nil {
			return nil
		}
		if a.Session != "" {
			sessions[a.ID] = a.Session
		}
		// An attached session whose process outlived the broker keeps its id: its MCP shim or
		// extension registered once and would otherwise be told "unknown agent" on every call.
		// An opencode session outlives its process, so it also keeps its id while it is not on the board.
		live := a.State != "exited" && a.Pid > 0 && pidAlive(a.Pid)
		keep := a.Session != "" && now.Sub(a.ExitedAt) < 30*24*time.Hour
		if a.Kind == "attached" && (live || keep || a.State != "exited" && a.Session != "") {
			if !live && a.State != "exited" {
				a.State, a.ExitedAt, a.ExitNote = "exited", now, "process exited"
			}
			rt := &agentRT{Agent: a, lastActive: now, inboxCursor: b.seq}
			rt.modelEntry = a.Harness + ":" + a.Model
			rt.Class = b.classOf(rt.modelEntry)
			b.agents[a.ID] = rt
		}
		return nil
	}); err != nil {
		return err
	}
	var resave []*model.Task // written after the scan: the store has one connection, so no Put inside All
	if err := b.st.All("task", func(d []byte) error {
		var t model.Task
		if err := json.Unmarshal(d, &t); err != nil {
			return err
		}
		if t.State == model.TaskWorking || t.State == model.TaskNeedsUser {
			if sess := firstNonEmpty(t.Session, sessions[t.AgentID]); t.Role != "" && t.TargetID == "" && sess != "" {
				// the worker process is gone but its session is on disk: queue the task to resume it
				harness, _ := policy.SplitModel(t.Model)
				var cands []string
				for _, c := range t.Candidates {
					if strings.HasSuffix(c, "@"+harness) {
						cands = append(cands, c)
					}
				}
				if len(cands) > 0 {
					t.Candidates, t.Session, t.Resume, t.ResumeKind = cands, sess, sess, "restart"
					t.State, t.AgentID, t.UpdatedAt = model.TaskQueued, "", now
					t.StartedAt, t.BudgetUntil = time.Time{}, time.Time{}
					t.Note = "broker restarted; resuming the worker's session"
					resave = append(resave, &t)
					b.tasks[t.ID] = &t
					return nil
				}
			}
			// its worker (or the attached session's id) did not survive the broker restart
			t.State, t.Outcome, t.Note, t.UpdatedAt = model.TaskDone, "failed", "broker restarted while the task was running", now
			resave = append(resave, &t)
		}
		b.tasks[t.ID] = &t
		return nil
	}); err != nil {
		return err
	}
	for _, t := range resave {
		b.st.Put("task", t.ID, t)
	}
	if err := b.st.All("approval", func(d []byte) error {
		var a model.Approval
		if err := json.Unmarshal(d, &a); err != nil {
			return err
		}
		if a.State == "pending" {
			b.approvals[a.ID] = &approvalRT{Approval: a}
		}
		return nil
	}); err != nil {
		return err
	}
	return b.st.All("question", func(d []byte) error {
		var q model.Question
		if err := json.Unmarshal(d, &q); err != nil {
			return err
		}
		if !q.Answered && q.WorkerQID == "" {
			b.questions[q.ID] = &q
		}
		return nil
	})
}

// nextID allocates "<prefix>-<n>" from a persisted counter. Caller holds mu.
func (b *Broker) nextID(prefix string) string {
	key := "id:" + prefix
	n, _ := strconv.Atoi(b.st.GetMeta(key))
	n++
	b.st.SetMeta(key, strconv.Itoa(n))
	return fmt.Sprintf("%s-%d", prefix, n)
}

// emit appends an event. Caller holds mu.
func (b *Broker) emit(typ, agent, task, to string, data any) model.Event {
	raw, _ := json.Marshal(data)
	if data == nil {
		raw = []byte("{}")
	}
	b.seq++
	e := model.Event{Seq: b.seq, TS: time.Now(), Type: typ, Agent: agent, Task: task, To: to, Data: raw}
	if !(store.Tier(typ) == "transcript" && b.cfg.Retention.Transcripts == "off") {
		if err := b.st.AppendEvent(e); err != nil {
			b.log.Printf("store event: %v", err)
		}
	}
	b.ring = append(b.ring, e)
	if len(b.ring) > ringSize {
		b.ring = append([]model.Event(nil), b.ring[len(b.ring)-ringSize/2:]...)
	}
	close(b.changed)
	b.changed = make(chan struct{})
	b.noteForInboxLocked(e)
	for ch := range b.subs {
		select {
		case ch <- e:
		default: // slow subscriber: drop it, it reconnects with since=
			close(ch)
			delete(b.subs, ch)
		}
	}
	return e
}

// Subscribe returns a channel of live events (closed if the subscriber falls behind)
// and the events after since (replay).
func (b *Broker) Subscribe(since int64) (chan model.Event, []model.Event, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan model.Event, 512)
	b.subs[ch] = struct{}{}
	replay := b.eventsAfterLocked(since, func(model.Event) bool { return true }, 2000)
	return ch, replay, func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// eventsAfterLocked returns matching events with seq > since from the ring, falling back to the store.
func (b *Broker) eventsAfterLocked(since int64, match func(model.Event) bool, limit int) []model.Event {
	out := []model.Event{}
	if len(b.ring) == 0 || since < b.ring[0].Seq-1 {
		evs, err := b.st.Events(store.EventFilter{AfterSeq: since, Limit: 20000})
		if err == nil {
			for _, e := range evs {
				if match(e) {
					out = append(out, e)
					if len(out) >= limit {
						return out
					}
				}
			}
			if len(evs) > 0 {
				since = evs[len(evs)-1].Seq
			}
		}
	}
	for _, e := range b.ring {
		if e.Seq > since && match(e) {
			out = append(out, e)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (b *Broker) Seq() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

func (b *Broker) saveTask(t *model.Task) {
	t.UpdatedAt = time.Now()
	if err := b.st.Put("task", t.ID, t); err != nil {
		b.log.Printf("store task: %v", err)
	}
	b.emit("task.updated", t.AgentID, t.ID, "", t)
}

func (b *Broker) saveAgent(a *agentRT) {
	if err := b.st.Put("agent", a.ID, &a.Agent); err != nil {
		b.log.Printf("store agent: %v", err)
	}
}

// watchSessions keeps the list of the user's sessions fresh.
func (b *Broker) watchSessions() {
	for {
		b.refreshSessions()
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(20 * time.Second):
		}
	}
}

// loop runs periodic housekeeping.
func (b *Broker) loop() {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	daily := time.NewTicker(time.Hour)
	defer daily.Stop()
	b.prune()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-tick.C:
			b.housekeep()
		case <-daily.C:
			b.prune()
		}
	}
}

func (b *Broker) housekeep() {
	b.checkConfigFile()
	b.probeDue()
	for _, l := range b.leases.Expire() {
		b.mu.Lock()
		b.emit("lease.expired", l.Owner, "", "", l)
		b.postForLocked(l.Project, "ops", "agents.teams", fmt.Sprintf("lease %s on %s (%s) expired", l.ID, l.Resource, l.Owner))
		b.mu.Unlock()
	}
	b.mu.Lock()
	now := time.Now()
	var toClose []adapter.Worker
	for _, a := range b.agents {
		if a.State == "exited" {
			continue
		}
		switch a.Kind {
		case "attached":
			if a.Pid > 0 && !pidAlive(a.Pid) {
				b.agentGoneLocked(a, "process exited")
			} else if a.Session != "" && now.Sub(a.lastActive) > quietSession && !b.leases.Holds(a.ID) {
				b.agentGoneLocked(a, "quiet") // its process says nothing about it: opencode hosts all sessions in one
			}
		case "spawned":
			t := b.tasks[a.TaskID]
			if a.worker != nil && t != nil && t.Budget.MaxMinutes > 0 && !t.StartedAt.IsZero() && t.State != model.TaskDone {
				// Time budget: interrupt for a status, give budgetGrace to answer, then ask the requester
				// whether it may continue for another budget (see askExtensionLocked, resolveExtensionLocked).
				switch a.budgetPhase {
				case "":
					if now.After(budgetDeadline(t)) {
						if !b.askBudgetStatusLocked(a, t, now) {
							b.finishTaskLocked(t, "budget", fmt.Sprintf("time budget of %d minutes used up", t.Budget.MaxMinutes))
							toClose = append(toClose, a.worker)
						}
						continue
					}
				case "status":
					if now.Sub(a.reportAsked) > budgetGrace {
						// A worker deep in a long tool call cannot answer in time: that must not kill it. Put the question
						// to the requester anyway (continue or stop); only "stop" ends the task.
						b.askExtensionLocked(a, t, "(the worker has not answered the status request yet; it may be in a long tool call)")
					}
					continue
				case "extend":
					continue // parked until the requester answers
				}
			}
			if a.worker != nil && !a.busy && now.Sub(a.lastActive) > b.cfg.IdleTimeout() {
				toClose = append(toClose, a.worker)
			}
		}
	}
	for _, ap := range b.approvals {
		if ap.State == "pending" && now.Sub(ap.CreatedAt) > b.cfg.AskTimeout() {
			b.decideLocked(ap, "expired", "timeout")
		}
	}
	b.mu.Unlock()
	for _, w := range toClose {
		w.Close()
	}
	b.schedule()
}

func (b *Broker) prune() {
	b.mu.Lock()
	r := b.cfg.Retention
	b.mu.Unlock()
	var total int64
	for tier, v := range map[string]string{"audit": r.Audit, "transcript": r.Transcripts} {
		d, err := config.ParseRetention(v)
		if err != nil || d == 0 {
			continue
		}
		cutoff := time.Now().Add(-d)
		if d < 0 {
			cutoff = time.Now()
		}
		n, err := b.st.Prune(tier, cutoff)
		if err != nil {
			b.log.Printf("prune %s: %v", tier, err)
		}
		total += n
	}
	if total > 0 {
		b.st.Vacuum()
		b.log.Printf("pruned %d rows", total)
	}
}

// BudgetDeadline is when the task's time budget runs out (extended each time the requester allows more).
func budgetDeadline(t *model.Task) time.Time {
	if !t.BudgetUntil.IsZero() {
		return t.BudgetUntil
	}
	return t.StartedAt.Add(time.Duration(t.Budget.MaxMinutes) * time.Minute)
}

// askBudgetStatusLocked interrupts a worker whose time budget ran out and asks for a status.
func (b *Broker) askBudgetStatusLocked(a *agentRT, t *model.Task, now time.Time) bool {
	msg := fmt.Sprintf("[agents.teams] Your time budget of %d minutes is used up. Interrupt what you are doing and reply within %d minutes with a short status: what is done, what is left, and what you changed (commit work in progress on your branch). Do not finish the task: your requester decides whether you may continue.", t.Budget.MaxMinutes, int(budgetGrace.Minutes()))
	if !b.pushToAgentLocked(a.ID, msg, adapter.ModeSteer) {
		return false
	}
	a.budgetPhase, a.reportAsked = "status", now
	t.Note = fmt.Sprintf("time budget of %d minutes used up; status requested", t.Budget.MaxMinutes)
	b.saveTask(t)
	b.emit("task.budget", a.ID, t.ID, t.CreatedBy, map[string]any{"task_id": t.ID, "title": t.Title, "agent": a.ID, "minutes": t.Budget.MaxMinutes})
	b.postLocked("task:"+t.ID, "agents.teams", fmt.Sprintf("%s used up its %d-minute time budget and was asked for a status", a.ID, t.Budget.MaxMinutes))
	return true
}

// askExtensionLocked puts the worker's status to the requester, with the question whether it may continue.
func (b *Broker) askExtensionLocked(a *agentRT, t *model.Task, status string) {
	to := firstNonEmpty(t.CreatedBy, "user")
	if to != "user" {
		if r := b.agents[to]; r == nil || r.State == "exited" {
			to = "user"
		}
	}
	text := fmt.Sprintf("Task %s (%s on %s) used up its %d-minute time budget. Its status:\n\n%s\n\nMay it continue for another %d minutes? Answer \"continue\" (anything after it is passed to the worker) or \"stop\" to end the task with this status.",
		t.ID, t.Role, a.ID, t.Budget.MaxMinutes, firstNonEmpty(status, "(no status)"), t.Budget.MaxMinutes)
	q := &model.Question{ID: b.nextID("q"), From: a.ID, To: to, TaskID: t.ID, Text: text, Options: []string{"continue", "stop"}, CreatedAt: time.Now()}
	b.questions[q.ID] = q
	b.st.Put("question", q.ID, q)
	a.budgetPhase, a.extQID, a.budgetStatus = "extend", q.ID, status
	t.Result = status
	b.emit("question", a.ID, t.ID, to, questionData(q))
	if to == "user" {
		b.setStateLocked(a, "waiting_user")
		t.State = model.TaskNeedsUser
		go b.notifyUser(fmt.Sprintf("Task %s over its time budget", t.ID), truncate(firstNonEmpty(t.Title, t.Body), 120))
	} else {
		b.setStateLocked(a, "waiting_peer")
		b.pushToAgentLocked(to, fmt.Sprintf("[question %s from %s] %s\nReply with at_answer(question_id=%q, text=...).", q.ID, a.ID, text, q.ID), adapter.ModeFollowUp)
	}
	b.saveTask(t)
}

// resolveExtensionLocked applies the requester's answer: continue (one more budget) or stop with the status.
func (b *Broker) resolveExtensionLocked(a *agentRT, t *model.Task, by, answer string) {
	status := a.budgetStatus
	a.budgetPhase, a.extQID, a.budgetStatus, a.reportAsked = "", "", "", time.Time{}
	if t == nil || t.State == model.TaskDone {
		return
	}
	first := strings.ToLower(strings.Trim(strings.Fields(answer + " x")[0], ".,!:;"))
	switch first {
	case "continue", "yes", "y", "ok", "go", "extend":
		t.Extensions++
		t.BudgetUntil = time.Now().Add(time.Duration(t.Budget.MaxMinutes) * time.Minute)
		t.State, t.Note = model.TaskWorking, fmt.Sprintf("continued by %s (extension %d)", by, t.Extensions)
		b.saveTask(t)
		b.setStateLocked(a, "working")
		b.pushToAgentLocked(a.ID, fmt.Sprintf("[agents.teams] %s allowed %d more minutes. Continue your task where you left off. %s", by, t.Budget.MaxMinutes, strings.TrimSpace(answer)), adapter.ModeFollowUp)
	default:
		t.Result = status
		b.finishTaskLocked(t, "budget", "stopped at the time budget by "+by)
		if a.worker != nil {
			go a.worker.Close()
		}
	}
}
