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
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/lease"
	"github.com/atretador/agents.teams/internal/model"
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
	mu   sync.Mutex
	opts Options
	log  *log.Logger
	st   *store.Store

	cfg    *config.Config
	cfgRaw string
	cfgMod time.Time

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
	installed map[string]bool // harness -> it can start workers here

	ctx    context.Context
	cancel context.CancelFunc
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
	go b.loop()
	return b, nil
}

func (b *Broker) Close() {
	b.cancel()
	b.mu.Lock()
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
	if err := b.st.All("task", func(d []byte) error {
		var t model.Task
		if err := json.Unmarshal(d, &t); err != nil {
			return err
		}
		if t.State == model.TaskWorking || t.State == model.TaskNeedsUser {
			// its worker (or the attached session's id) did not survive the broker restart
			t.State, t.Outcome, t.Note, t.UpdatedAt = model.TaskDone, "failed", "broker restarted while the task was running", now
			b.st.Put("task", t.ID, &t)
		}
		b.tasks[t.ID] = &t
		return nil
	}); err != nil {
		return err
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
	for _, l := range b.leases.Expire() {
		b.mu.Lock()
		b.emit("lease.expired", l.Owner, "", "", l)
		b.postLocked("ops", "agents.teams", fmt.Sprintf("lease %s on %s (%s) expired", l.ID, l.Resource, l.Owner))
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
			}
		case "spawned":
			t := b.tasks[a.TaskID]
			if a.worker != nil && t != nil && t.Budget.MaxMinutes > 0 && !t.StartedAt.IsZero() && t.State != model.TaskDone &&
				now.Sub(t.StartedAt) > time.Duration(t.Budget.MaxMinutes)*time.Minute {
				b.finishTaskLocked(t, "budget", fmt.Sprintf("time budget of %d minutes used up", t.Budget.MaxMinutes))
				toClose = append(toClose, a.worker)
				continue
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
