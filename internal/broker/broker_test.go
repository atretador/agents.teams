package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/lease"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/store"
)

// fake adapter: each prompt produces a turn whose final text echoes the prompt.
type fakeAdapter struct {
	harness   string
	mu        sync.Mutex
	specs     []adapter.Spec
	ask       bool              // emit a harness question on the first turn
	failStart bool              // Start returns an error (the model server is down)
	turnErr   map[string]string // model -> every turn on it ends with this error (a provider failure)
	prompts   []string          // every message sent to its workers
}

type fakeWorker struct {
	ev     chan adapter.Event
	a      *fakeAdapter
	model  string
	mu     sync.Mutex
	closed bool
	ask    bool
	turns  int
}

func (a *fakeAdapter) Harness() string { return a.harness }
func (a *fakeAdapter) Start(ctx context.Context, s adapter.Spec) (adapter.Worker, error) {
	a.mu.Lock()
	a.specs = append(a.specs, s)
	fail := a.failStart
	a.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("model server down")
	}
	w := &fakeWorker{ev: make(chan adapter.Event, 100), ask: a.ask, a: a, model: s.Model}
	w.ev <- adapter.Event{Kind: adapter.EvSession, Session: "sess-" + s.AgentID}
	return w, nil
}

func (w *fakeWorker) Send(ctx context.Context, text string, mode adapter.Mode) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.turns++
	w.a.mu.Lock()
	w.a.prompts = append(w.a.prompts, text)
	terr := w.a.turnErr[w.model]
	w.a.mu.Unlock()
	w.ev <- adapter.Event{Kind: adapter.EvTurnStart}
	if terr != "" {
		w.ev <- adapter.Event{Kind: adapter.EvText, Text: "editing the parser"}
		w.ev <- adapter.Event{Kind: adapter.EvError, Text: terr}
		w.ev <- adapter.Event{Kind: adapter.EvTurnEnd, Text: "editing the parser", IsError: true, Err: terr}
		return nil
	}
	if w.ask && w.turns == 1 {
		w.ev <- adapter.Event{Kind: adapter.EvQuestion, QuestionID: "ui-1", Text: "Allow rm?", Options: []string{"yes", "no"}}
		return nil
	}
	w.ev <- adapter.Event{Kind: adapter.EvText, Text: "working on it"}
	w.ev <- adapter.Event{Kind: adapter.EvUsage, Usage: adapter.Usage{InputTokens: 100, OutputTokens: 10}}
	w.ev <- adapter.Event{Kind: adapter.EvTurnEnd, Text: "DONE: " + text}
	return nil
}
func (w *fakeWorker) Answer(ctx context.Context, qid, text string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ev <- adapter.Event{Kind: adapter.EvTurnEnd, Text: "answered " + qid + "=" + text}
	return nil
}
func (w *fakeWorker) Abort(ctx context.Context) error { return nil }
func (w *fakeWorker) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		w.ev <- adapter.Event{Kind: adapter.EvExit, Text: "closed"}
		close(w.ev)
	}
	return nil
}
func (w *fakeWorker) Events() <-chan adapter.Event { return w.ev }

func newTestBroker(t *testing.T) (*Broker, map[string]*fakeAdapter) {
	t.Helper()
	return newTestBrokerWith(t, nil)
}

func newTestBrokerWith(t *testing.T, mod func(*config.Config)) (*Broker, map[string]*fakeAdapter) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AT_CONFIG_DIR", filepath.Join(dir, "cfg"))
	t.Setenv("AT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("HOME", dir) // no pi models.json: classes come from config
	cfg := config.Default()
	cfg.Notify.Desktop = false
	cfg.Classes = map[string]string{"localprov": "local", "cloudprov": "cloud"}
	cfg.Roles["explorer"] = config.Role{Description: "x", Profile: "read-only", Models: raw("pi:localprov/m", "opencode:cloudprov/m")}
	cfg.Roles["implementer"] = config.Role{Description: "y", Profile: "read-only", Models: raw("claude:haiku")}
	cfg.Projects["proj"] = config.Project{Dir: "/proj", Delegate: true}
	if mod != nil {
		mod(cfg)
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	cfg, raw, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "data", "db"))
	if err != nil {
		t.Fatal(err)
	}
	ads := map[string]*fakeAdapter{"pi": {harness: "pi"}, "opencode": {harness: "opencode"}, "claude": {harness: "claude"}}
	b, err := New(Options{Store: st, Config: cfg, ConfigRaw: raw, Socket: "/tmp/x.sock",
		Adapters: map[string]adapter.Adapter{"pi": ads["pi"], "opencode": ads["opencode"], "claude": ads["claude"]}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(); st.Close() })
	return b, ads
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func taskState(b *Broker, id string) (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tasks[id]
	return t.State, t.Outcome
}

func TestDelegateResultReachesInbox(t *testing.T) {
	b, ads := newTestBroker(t)
	me, err := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj", Pid: 0})
	if err != nil {
		t.Fatal(err)
	}
	g, _ := b.Guide(me)
	if len(g.Roles) != 3 || g.Roles[0].Name != "explorer" || g.Roles[0].Action != "allow" || g.Roles[0].Class != "local" {
		t.Fatalf("guide roles = %+v", g.Roles)
	}
	if !strings.Contains(g.HowToWait, me) {
		t.Fatalf("how to wait = %q", g.HowToWait)
	}
	res, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "find the main loop"})
	if err != nil || res.State != "running" {
		t.Fatalf("delegate = %+v %v", res, err)
	}
	w := b.Wait(context.Background(), me, WaitParams{Me: true, TimeoutS: 3})
	if len(w.Events) == 0 || w.Events[0].Type != "task.result" {
		t.Fatalf("wait = %+v", w)
	}
	var d map[string]any
	json.Unmarshal(w.Events[0].Data, &d)
	if !strings.Contains(d["result"].(string), "find the main loop") || d["outcome"] != "completed" {
		t.Fatalf("result = %v", d)
	}
	// worker got the role guidance and connect info, and ran on the local model first
	s := ads["pi"].specs[0]
	if s.Model != "localprov/m" || s.Env["AT_AGENT_ID"] == "" || !strings.Contains(s.SystemAppend, res.TaskID) {
		t.Fatalf("spec = %+v", s)
	}
	// a finished worker idles without holding capacity: a second explorer runs on the local model again
	res2, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "second"})
	waitFor(t, "second done", func() bool { st, _ := taskState(b, res2.TaskID); return st == model.TaskDone })
	if len(ads["pi"].specs) != 2 || len(ads["opencode"].specs) != 0 {
		t.Fatalf("second task should run locally; pi=%d opencode=%d", len(ads["pi"].specs), len(ads["opencode"].specs))
	}
	// inbox cursor advanced: the first result is not returned again
	in := b.Inbox(me, nil)
	for _, e := range in.Items {
		if e.Task == res.TaskID {
			t.Fatalf("old item returned again: %+v", e)
		}
	}
}

func TestApprovalFlowAndAlways(t *testing.T) {
	b, ads := newTestBroker(t)
	pi1, _ := b.Register(RegisterParams{Harness: "pi", Cwd: "/proj"})
	res, err := b.Delegate(pi1, DelegateParams{Role: "implementer", Task: "implement X"})
	if err != nil || res.State != "pending_approval" {
		t.Fatalf("delegate to claude should ask: %+v %v", res, err)
	}
	aps := b.ApprovalList()
	if len(aps) != 1 || !strings.Contains(aps[0].Summary, pi1) {
		t.Fatalf("approvals = %+v", aps)
	}
	if _, err := b.ApprovalDecide("user", aps[0].ID, "always"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "approved task done", func() bool { st, _ := taskState(b, res.TaskID); return st == model.TaskDone })
	if len(ads["claude"].specs) != 1 {
		t.Fatal("claude worker not started")
	}
	// always-allow rule now lets it through without asking
	res2, _ := b.Delegate(pi1, DelegateParams{Role: "implementer", Task: "implement Y"})
	if res2.State != "running" {
		t.Fatalf("after always: %+v", res2)
	}
	// block path
	b.mu.Lock()
	b.cfg.Policy.Rules = config.Default().Policy.Rules
	b.mu.Unlock()
	res3, _ := b.Delegate(pi1, DelegateParams{Role: "implementer", Task: "implement Z"})
	aps = b.ApprovalList()
	b.ApprovalDecide("user", aps[0].ID, "block")
	if st, out := taskState(b, res3.TaskID); st != model.TaskDone || out != "blocked" {
		t.Fatalf("blocked task = %s/%s", st, out)
	}
}

func TestWorkerLimitsAndGuards(t *testing.T) {
	b, _ := newTestBroker(t)
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	// roles not granted are invisible and refused
	res, _ := b.Delegate(me, DelegateParams{Role: "implementer", Task: "x"})
	if res.State != "denied" || !strings.Contains(res.Reason, "not granted") {
		t.Fatalf("ungranted role: %+v", res)
	}
	// a spawned worker delegating to a local model gets a backlog card; to cloud it runs
	b.mu.Lock()
	b.agents["pi-99"] = &agentRT{Agent: model.Agent{ID: "pi-99", Kind: "spawned", Harness: "pi", State: "idle", Cwd: "/proj"}}
	b.cfg.Roles["explorer"] = config.Role{Profile: "read-only", Models: raw("pi:localprov/m")}
	b.mu.Unlock()
	res, _ = b.Delegate("pi-99", DelegateParams{Role: "explorer", Task: "more local work"})
	if res.State != "backlog" {
		t.Fatalf("worker→local should become backlog: %+v", res)
	}
	// the project's switch off: its agents can't delegate, guide says so
	off, on := false, true
	if _, err := b.ProjectSet(ProjectSetParams{Name: "proj", Delegate: &off}); err != nil {
		t.Fatal(err)
	}
	res, _ = b.Delegate(me, DelegateParams{Role: "explorer", Task: "x"})
	if res.State != "denied" || !strings.Contains(res.Reason, "project proj") {
		t.Fatalf("project switched off: %+v", res)
	}
	if g, _ := b.Guide(me); g.Enabled || len(g.Roles) != 0 || !strings.Contains(g.Guidance, "OFF for project proj") {
		t.Fatalf("guide with the project switched off: %+v", g)
	}
	b.ProjectSet(ProjectSetParams{Name: "proj", Delegate: &on})
	// hop limit
	other, _ := b.Register(RegisterParams{Harness: "pi", Cwd: "/proj"})
	var err error
	for i := 0; i < 10 && err == nil; i++ {
		if i%2 == 0 {
			_, err = b.Send(me, SendParams{To: other, Text: "ping"})
		} else {
			_, err = b.Send(other, SendParams{To: me, Text: "pong"})
		}
	}
	if err == nil || !strings.Contains(err.Error(), "hop limit") {
		t.Fatalf("expected hop limit, got %v", err)
	}
	if _, err := b.Send("user", SendParams{To: me, Text: "reset"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(me, SendParams{To: other, Text: "ok again"}); err != nil {
		t.Fatalf("user message should reset hops: %v", err)
	}
}

func TestWorkerQuestionAndLeases(t *testing.T) {
	b, ads := newTestBroker(t)
	ads["pi"].ask = true
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	res, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "risky"})
	waitFor(t, "question", func() bool { return len(b.Questions()) == 1 })
	q := b.Questions()[0]
	if q.To != "user" || q.WorkerQID != "ui-1" {
		t.Fatalf("q = %+v", q)
	}
	if st, _ := taskState(b, res.TaskID); st != model.TaskNeedsUser {
		t.Fatalf("task should need the user, is %s", st)
	}
	if err := b.Answer(me, q.ID, "no"); err == nil {
		t.Fatal("claude must not answer a question addressed to the user")
	}
	if err := b.Answer("user", q.ID, "no"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "done after answer", func() bool { st, _ := taskState(b, res.TaskID); return st == model.TaskDone })

	// GPU lease blocks local workers; the explorer falls back to cloud
	l, err := b.LeaseAcquire(me, LeaseParams{Resource: "gpu", Reason: "image generation"})
	if err != nil || !l.Granted {
		t.Fatalf("lease = %+v %v", l, err)
	}
	b.mu.Lock()
	for _, a := range b.agents {
		if a.Kind == "spawned" && a.worker != nil {
			go a.worker.Close()
		}
	}
	b.mu.Unlock()
	waitFor(t, "workers closed", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.runningInClassLocked("local") == 0
	})
	ads["pi"].ask = false
	before := len(ads["pi"].specs)
	r2, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "while gpu busy"})
	waitFor(t, "cloud fallback", func() bool { st, _ := taskState(b, r2.TaskID); return st == model.TaskDone })
	if len(ads["pi"].specs) != before {
		t.Fatal("local worker started while the GPU was leased")
	}
	// agent exit releases its leases
	b.Unregister(me)
	_, leases := b.LeaseStatus()
	if len(leases) != 0 {
		t.Fatalf("leases should be released with the agent: %+v", leases)
	}
}

func TestAnswerMidTurnDoesNotFinishTask(t *testing.T) {
	b, _ := newTestBroker(t)
	b.mu.Lock()
	tk := &model.Task{ID: "t-x", State: model.TaskWorking, CreatedBy: "user", AgentID: "pi-x"}
	b.tasks["t-x"] = tk
	a := &agentRT{Agent: model.Agent{ID: "pi-x", Kind: "spawned", Harness: "pi", State: "working", TaskID: "t-x"},
		outbox: make(chan delivery, 4), busy: true}
	b.agents["pi-x"] = a
	b.pushToAgentLocked("pi-x", "[answer] DESIGN", adapter.ModeFollowUp) // arrives while the asking turn still runs
	b.turnEndedLocked(a, tk, "I've asked, waiting", nil)
	if tk.State != model.TaskWorking {
		t.Fatalf("first turn end must not finish the task: %s", tk.State)
	}
	b.turnEndedLocked(a, tk, "final answer", nil)
	if tk.State != model.TaskDone || tk.Result != "final answer" {
		t.Fatalf("second turn should finish with the real result: %s %q", tk.State, tk.Result)
	}
	// a steer on pi merges into the current turn: no extra turn expected
	tk.State, tk.Outcome = model.TaskWorking, ""
	a.busy = true
	b.pushToAgentLocked("pi-x", "go faster", adapter.ModeSteer)
	b.turnEndedLocked(a, tk, "done", nil)
	if tk.State != model.TaskDone {
		t.Fatalf("steer should not hold the task open: %s", tk.State)
	}
	b.mu.Unlock()
}

// capacityConfig: one local slot shared by the "lm" model; "cm" is a cloud model with no cap.
func capacityConfig(c *config.Config) {
	c.Providers["localprov"] = config.Provider{Type: "local", Limit: 1, BlockedBy: []string{"gpu"}}
	c.Models["localprov:m"] = config.Model{Harness: map[string]string{"pi": "localprov/m"}}
	c.Models["cloudprov:m"] = config.Model{Harness: map[string]string{"opencode": "cloudprov/m"}}
	c.Roles["explorer"] = config.Role{Description: "x", Profile: "read-only", Models: prio("localprov:m")}
	c.Roles["tester"] = config.Role{Description: "t", Profile: "read-only", Models: prio("localprov:m", "cloudprov:m")}
}

func countTasks(b *Broker) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.tasks)
}

func guideRole(t *testing.T, b *Broker, caller, role string) model.GuideRole {
	t.Helper()
	g, err := b.Guide(caller)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range g.Roles {
		if r.Name == role {
			return r
		}
	}
	t.Fatalf("role %s not in guide", role)
	return model.GuideRole{}
}

func TestModelCapacity(t *testing.T) {
	b, ads := newTestBrokerWith(t, capacityConfig)
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	if g, _ := b.Guide(me); g.WhenFull != "reject" {
		t.Fatalf("when_full = %q", g.WhenFull)
	}
	if r := guideRole(t, b, me, "explorer"); !r.Available {
		t.Fatalf("explorer should be available: %+v", r)
	}

	// the first explorer takes the only local slot and stays busy (it waits on a question)
	ads["pi"].ask = true
	r1, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "one"})
	if r1.State != "running" {
		t.Fatalf("first = %+v", r1)
	}
	waitFor(t, "question", func() bool { return len(b.Questions()) == 1 })
	if r := guideRole(t, b, me, "explorer"); r.Available || !strings.Contains(r.BusyReason, "provider:localprov is full") {
		t.Fatalf("guide should say busy: %+v", r)
	}

	// an agent is told no, and nothing is created
	n := countTasks(b)
	r2, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "two"})
	if r2.State != "busy" || r2.TaskID != "" || !strings.Contains(r2.Reason, "provider:localprov") || countTasks(b) != n {
		t.Fatalf("second = %+v (tasks %d→%d)", r2, n, countTasks(b))
	}
	// a chain falls through to a model that has room
	r3, _ := b.Delegate(me, DelegateParams{Role: "tester", Task: "three"})
	if r3.State != "running" {
		t.Fatalf("tester = %+v", r3)
	}
	waitFor(t, "tester done", func() bool { st, _ := taskState(b, r3.TaskID); return st == model.TaskDone })
	if len(ads["opencode"].specs) != 1 {
		t.Fatalf("tester should have run on the cloud model")
	}
	// asking to queue, and the user's delegations, wait instead
	yes := true
	r4, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "four", Queue: &yes})
	r5, _ := b.Delegate("user", DelegateParams{Role: "explorer", Task: "five"})
	if r4.State != "queued" || r5.State != "queued" {
		t.Fatalf("queued = %+v %+v", r4, r5)
	}
	// answering frees the slot; the queued ones run one after the other
	ads["pi"].ask = false
	if err := b.Answer("user", b.Questions()[0].ID, "ok"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{r1.TaskID, r4.TaskID, r5.TaskID} {
		id := id
		waitFor(t, "done "+id, func() bool { st, _ := taskState(b, id); return st == model.TaskDone })
	}
	if res, _ := b.LeaseStatus(); res[slices(res, "provider:localprov")].Used != 0 {
		t.Fatalf("slot not released: %+v", res)
	}

	// an attached pi session on the same model holds the slot while it works
	pi1, _ := b.Register(RegisterParams{Harness: "pi", Cwd: "/proj", Model: "localprov/m"})
	if err := b.Activity(pi1, ActivityParams{State: "working"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "six"}); r.State != "busy" || !strings.Contains(r.Reason, pi1) {
		t.Fatalf("attached session should hold the slot: %+v", r)
	}
	b.Activity(pi1, ActivityParams{State: "idle"})
	r7, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "seven"})
	if r7.State != "running" {
		t.Fatalf("after idle: %+v", r7)
	}
	waitFor(t, "seven done", func() bool { st, _ := taskState(b, r7.TaskID); return st == model.TaskDone })

	// an exclusive GPU lease blocks the local model, and says who holds it
	l, _ := b.LeaseAcquire(me, LeaseParams{Resource: "gpu", Reason: "trellis"})
	if r, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "eight"}); r.State != "busy" || !strings.Contains(r.Reason, "gpu is held exclusively by "+me+" (trellis)") {
		t.Fatalf("gpu lease: %+v", r)
	}
	b.LeaseRelease(me, l.Lease.ID)

	// concurrent callers: exactly one gets the slot
	ads["pi"].ask = true
	var wg sync.WaitGroup
	states := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "race"})
			states <- r.State
		}()
	}
	wg.Wait()
	close(states)
	got := map[string]int{}
	for s := range states {
		got[s]++
	}
	if got["running"] != 1 || got["busy"] != 7 {
		t.Fatalf("race: %v", got)
	}

	// paused: no
	b.SetPaused(true)
	if r := guideRole(t, b, me, "tester"); r.Available || !strings.Contains(r.BusyReason, "paused") {
		t.Fatalf("paused guide: %+v", r)
	}
}

func slices(res []model.Resource, name string) int {
	for i, r := range res {
		if r.Name == name {
			return i
		}
	}
	return -1
}

func TestMaxParallel(t *testing.T) {
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		capacityConfig(c)
		c.Models["cloudprov:m"] = config.Model{Limit: 1, Harness: map[string]string{"opencode": "cloudprov/m"}}
		c.Roles["tester"] = config.Role{Description: "t", Profile: "read-only", Models: prio("cloudprov:m")}
	})
	ads["opencode"].ask = true
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	if r, _ := b.Delegate(me, DelegateParams{Role: "tester", Task: "a"}); r.State != "running" {
		t.Fatalf("first: %+v", r)
	}
	waitFor(t, "question", func() bool { return len(b.Questions()) == 1 })
	if r, _ := b.Delegate(me, DelegateParams{Role: "tester", Task: "b"}); r.State != "busy" || !strings.Contains(r.Reason, "model:cloudprov:m is full") {
		t.Fatalf("second: %+v", r)
	}
}

// A model-swapping server reached from two harnesses: A takes 2 at once, B takes 1,
// and it serves one of them at a time.
func TestSwitchedResource(t *testing.T) {
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		c.Classes["sw"] = "local"
		c.Providers["sw"] = config.Provider{Type: "local", OneAtATime: true}
		c.Models["sw:A"] = config.Model{Limit: 2, Harness: map[string]string{"pi": "sw/A", "opencode": "sw/A"}}
		c.Models["sw:B"] = config.Model{Limit: 1, Harness: map[string]string{"pi": "sw/B"}}
		c.Roles["explorer"] = config.Role{Description: "x", Profile: "read-only", Models: config.RoleModels{{Model: "sw:A", Harness: "pi"}}}
		c.Roles["researcher"] = config.Role{Description: "r", Profile: "read-only", Models: config.RoleModels{{Model: "sw:A", Harness: "opencode"}}}
		c.Roles["tester"] = config.Role{Description: "t", Profile: "read-only", Models: prio("sw:B")}
	})
	ads["pi"].ask, ads["opencode"].ask = true, true
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})

	// A on pi and A on opencode share A's 2 slots
	r1, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "a1"})
	r2, _ := b.Delegate(me, DelegateParams{Role: "researcher", Task: "a2"})
	if r1.State != "running" || r2.State != "running" {
		t.Fatalf("A twice: %+v %+v", r1, r2)
	}
	waitFor(t, "questions", func() bool { return len(b.Questions()) == 2 })
	if r, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "a3"}); r.State != "busy" || !strings.Contains(r.Reason, "model:sw:A is full: 2 of 2") {
		t.Fatalf("third A: %+v", r)
	}
	// B has to wait while A is served
	if r, _ := b.Delegate(me, DelegateParams{Role: "tester", Task: "b1"}); r.State != "busy" || !strings.Contains(r.Reason, "busy with sw:A") {
		t.Fatalf("B while A: %+v", r)
	}
	if r := guideRole(t, b, me, "tester"); r.Available {
		t.Fatalf("guide should show B busy: %+v", r)
	}
	res, _ := b.LeaseStatus()
	if u := res[slices(res, "provider:sw:serving")]; u.Key != "sw:A" || u.Used != 2 || u.Total != 2 {
		t.Fatalf("status = %+v", u)
	}

	// once A is idle, B gets the server, and then A waits
	ads["pi"].ask, ads["opencode"].ask = false, false
	for _, q := range b.Questions() {
		b.Answer("user", q.ID, "ok")
	}
	for _, id := range []string{r1.TaskID, r2.TaskID} {
		id := id
		waitFor(t, "A done "+id, func() bool { st, _ := taskState(b, id); return st == model.TaskDone })
	}
	ads["pi"].ask = true
	rb, _ := b.Delegate(me, DelegateParams{Role: "tester", Task: "b2"})
	if rb.State != "running" {
		t.Fatalf("B after A: %+v", rb)
	}
	waitFor(t, "B question", func() bool { return len(b.Questions()) == 1 })
	if r, _ := b.Delegate(me, DelegateParams{Role: "researcher", Task: "a4"}); r.State != "busy" || !strings.Contains(r.Reason, "busy with sw:B") {
		t.Fatalf("A while B: %+v", r)
	}
}

func raw(refs ...string) config.RoleModels {
	out := config.RoleModels{}
	for i, r := range refs {
		out = append(out, config.RoleModel{Model: r, Priority: i})
	}
	return out
}

func prio(keys ...string) config.RoleModels { return raw(keys...) }

// One model on two harnesses: the harness priority picks where it runs; a harness
// that is not installed is never used, and a role left with nothing is unavailable.
func TestHarnessPriority(t *testing.T) {
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		c.Models["p:m"] = config.Model{Harness: map[string]string{"pi": "p/m", "opencode": "p/m"}}
		c.Models["p:only-pi"] = config.Model{Harness: map[string]string{"pi": "p/only-pi"}}
		c.Roles["explorer"] = config.Role{Description: "x", Profile: "read-only", Models: prio("p:m")}
		c.Roles["tester"] = config.Role{Description: "t", Profile: "read-only", Models: prio("p:only-pi")}
		c.Harnesses["opencode"] = config.HarnessCfg{Priority: -1}
	})
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	r, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "x"})
	waitFor(t, "done", func() bool { st, _ := taskState(b, r.TaskID); return st == model.TaskDone })
	if len(ads["opencode"].specs) != 1 || len(ads["pi"].specs) != 0 {
		t.Fatalf("opencode has priority: pi=%d opencode=%d", len(ads["pi"].specs), len(ads["opencode"].specs))
	}
	// pi is not installed
	b.mu.Lock()
	b.installed["pi"] = false
	b.mu.Unlock()
	if g := guideRole(t, b, me, "tester"); g.Available || !strings.Contains(g.BusyReason, "installed") {
		t.Fatalf("pi-only role without pi: %+v", g)
	}
	if r, _ := b.Delegate(me, DelegateParams{Role: "tester", Task: "y"}); r.State != "denied" {
		t.Fatalf("pi-only role without pi: %+v", r)
	}
}

func TestAutoLeaseSharesAndWarns(t *testing.T) {
	b, _ := newTestBrokerWith(t, func(c *config.Config) {
		capacityConfig(c)
		c.Resources["gpu.vram"] = config.Resource{Kind: "counted", Total: 16, Unit: "GiB"}
		m := c.Models["cloudprov:m"]
		m.Uses = map[string]int{"gpu.vram": 12}
		c.Models["cloudprov:m"] = m
		c.Roles["explorer"] = config.Role{Description: "c", Profile: "read-only", Models: prio("cloudprov:m")}
	})
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	// profiling takes the hardware whole: the start is refused
	x, _, _ := b.leases.Acquire(lease.Request{Owner: "perf", Resource: "gpu.vram", Amount: 1, Exclusive: true})
	if x == nil {
		t.Fatal("exclusive setup")
	}
	r2, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "again"})
	if r2.State != "busy" || !strings.Contains(r2.Reason, "gpu.vram") {
		t.Fatalf("exclusive hold should refuse: %+v", r2)
	}
	b.leases.Release(x.ID)
	// otherwise sharing is allowed, with a warning naming what is in use
	hold, _, _ := b.leases.Acquire(lease.Request{Owner: "other", Resource: "gpu.vram", Amount: 10})
	if hold == nil {
		t.Fatal("setup lease")
	}
	r, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "go"})
	if r.State != "running" || !strings.Contains(r.Warning, "gpu.vram 12 GiB") || !strings.Contains(r.Warning, "shared") {
		t.Fatalf("shared hardware should start with a warning: %+v", r)
	}
}

func TestPendingExclusivePausesDelegationAndWarnsRequesters(t *testing.T) {
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		capacityConfig(c)
		c.Resources["gpu.vram"] = config.Resource{Kind: "counted", Total: 16, Unit: "GiB"}
		m := c.Models["cloudprov:m"]
		m.Uses = map[string]int{"gpu.vram": 4}
		c.Models["cloudprov:m"] = m
		c.Roles["explorer"] = config.Role{Description: "c", Profile: "read-only", Models: prio("cloudprov:m")}
	})
	a, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	other, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	ads["opencode"].ask = true // the worker stays busy
	r, _ := b.Delegate(a, DelegateParams{Role: "explorer", Task: "long"})
	if r.State != "running" {
		t.Fatalf("delegate = %+v", r)
	}
	waitFor(t, "worker holds its lease", func() bool {
		_, ls := b.LeaseStatus()
		for _, l := range ls {
			if l.Resource == "gpu.vram" && l.Worker != "" {
				return true
			}
		}
		return false
	})
	_, ls := b.LeaseStatus()
	for _, l := range ls {
		if l.Resource == "gpu.vram" && (l.Owner != a || l.Worker == "" || l.Task != r.TaskID) {
			t.Fatalf("lease should be owned by the requester with the worker as a note: %+v", l)
		}
	}

	// another agent asks for the hardware exclusively and waits for it
	done := make(chan LeaseResult, 1)
	go func() {
		res, _ := b.LeaseAcquire(other, LeaseParams{Resource: "gpu.vram", Exclusive: true, Reason: "profiling", WaitS: 3})
		done <- res
	}()
	waitFor(t, "pending request", func() bool {
		res, _ := b.LeaseStatus()
		for _, x := range res {
			if x.Name == "gpu.vram" && len(x.Pending) == 1 {
				return true
			}
		}
		return false
	})
	// the requester of the running work is told, and new delegations on that hardware wait
	waitFor(t, "requester told", func() bool {
		for _, e := range b.Inbox(a, nil).Items {
			if e.Type == "message" && strings.Contains(string(e.Data), "needs exclusive access to gpu.vram") {
				return true
			}
		}
		return false
	})
	r2, _ := b.Delegate(a, DelegateParams{Role: "explorer", Task: "more"})
	if r2.State != "busy" || !strings.Contains(r2.Reason, "being cleared for exclusive use by "+other) {
		t.Fatalf("delegation should pause behind the pending request: %+v", r2)
	}
	// a requester cannot release work leases by hand; the worker ending does it
	for _, l := range ls {
		if l.Resource == "gpu.vram" {
			if err := b.LeaseRelease(a, l.ID); err == nil {
				t.Fatal("work lease released by hand")
			}
		}
	}
	if res := <-done; res.Granted {
		t.Fatalf("should time out while the worker still runs: %+v", res)
	}
}

func TestTimeBudgetAsksForStatusThenRequesterExtends(t *testing.T) {
	b, _ := newTestBroker(t)
	b.mu.Lock()
	tk := &model.Task{ID: "t-b", State: model.TaskWorking, CreatedBy: "user", AgentID: "pi-b", Role: "explorer",
		StartedAt: time.Now().Add(-2 * time.Hour), Budget: model.Budget{MaxMinutes: 60}}
	b.tasks["t-b"] = tk
	a := &agentRT{Agent: model.Agent{ID: "pi-b", Kind: "spawned", Harness: "pi", State: "working", TaskID: "t-b"},
		outbox: make(chan delivery, 8), busy: true}
	b.agents["pi-b"] = a
	if !budgetDeadline(tk).Before(time.Now()) {
		t.Fatal("budget should be over")
	}
	if !b.askBudgetStatusLocked(a, tk, time.Now()) || a.budgetPhase != "status" {
		t.Fatal("worker should be interrupted for a status")
	}
	a.busy = false
	b.turnEndedLocked(a, tk, "half done", nil) // its status reply
	if tk.State != model.TaskNeedsUser || a.budgetPhase != "extend" || a.extQID == "" {
		t.Fatalf("task should wait for the requester: %s %q", tk.State, a.budgetPhase)
	}
	qid := a.extQID
	b.mu.Unlock()
	if err := b.Answer("user", qid, "continue, focus on tests"); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	if tk.State != model.TaskWorking || tk.Extensions != 1 || !budgetDeadline(tk).After(time.Now()) || a.budgetPhase != "" {
		t.Fatalf("continue should extend by one budget: %s ext=%d phase=%q", tk.State, tk.Extensions, a.budgetPhase)
	}
	// second round: the worker ran its continuation turn, then the requester stops it
	a.busy, a.pendingIn = false, 0
	b.askBudgetStatusLocked(a, tk, time.Now())
	b.turnEndedLocked(a, tk, "still going", nil)
	qid = a.extQID
	b.mu.Unlock()
	if err := b.Answer("user", qid, "stop"); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if tk.State != model.TaskDone || tk.Outcome != "budget" || tk.Result != "still going" {
		t.Fatalf("stop should end the task with the status: %s %s %q", tk.State, tk.Outcome, tk.Result)
	}
}

// Regression (t-59): an idle spawned worker reused for a new task kept its old TaskID,
// so closing it closed the old done card, killed the new task's turn, and orphaned the
// new card in "working" with no live agent and no way to close it from the dashboard.
func TestReusedSpawnedWorkerAndClosingOrphanedCard(t *testing.T) {
	b, ads := newTestBroker(t)
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	r1, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "first job"})
	waitFor(t, "first done", func() bool { st, _ := taskState(b, r1.TaskID); return st == model.TaskDone })
	b.mu.Lock()
	workerID := b.tasks[r1.TaskID].AgentID
	b.mu.Unlock()
	if workerID == "" {
		t.Fatal("first task has no worker")
	}
	// hand the same idle worker a second task, as `delegate --to` does
	r2, err := b.Delegate(me, DelegateParams{To: workerID, Task: "second job"})
	if err != nil || r2.State != "running" {
		t.Fatalf("delegate to worker = %+v %v", r2, err)
	}
	b.mu.Lock()
	if got := b.agents[workerID].TaskID; got != r2.TaskID {
		t.Fatalf("reused worker TaskID = %q, want %q (its events would attribute to the old task)", got, r2.TaskID)
	}
	res1 := b.tasks[r1.TaskID].Result
	b.mu.Unlock()
	waitFor(t, "second done", func() bool { st, _ := taskState(b, r2.TaskID); return st == model.TaskDone })
	if st, out := taskState(b, r1.TaskID); st != model.TaskDone || out != "completed" {
		t.Fatalf("first task disturbed by reuse: %s/%s", st, out)
	}
	b.mu.Lock()
	if b.tasks[r1.TaskID].Result != res1 {
		t.Fatal("first task result overwritten by the second task's turns")
	}
	b.mu.Unlock()

	// a worker that dies mid-task fails the task it is actually on (by AgentID),
	// even if its TaskID still points at its previous, completed task
	b.mu.Lock()
	a := &agentRT{Agent: model.Agent{ID: "pi-stale", Kind: "spawned", Harness: "pi", State: "working", TaskID: r1.TaskID}}
	b.tasks["t-stale"] = &model.Task{ID: "t-stale", State: model.TaskWorking, CreatedBy: me, AgentID: "pi-stale"}
	b.agents["pi-stale"] = a
	b.agentGoneLocked(a, "closed")
	b.mu.Unlock()
	if st, out := taskState(b, "t-stale"); st != model.TaskDone || out != "failed" {
		t.Fatalf("orphaned task = %s/%s, want done/failed", st, out)
	}
	if st, out := taskState(b, r1.TaskID); st != model.TaskDone || out != "completed" {
		t.Fatalf("previous task rewritten by worker exit: %s/%s", st, out)
	}

	// closing a card whose agent is already gone closes the card instead of erroring
	b.mu.Lock()
	b.tasks["t-gone"] = &model.Task{ID: "t-gone", State: model.TaskWorking, CreatedBy: me, AgentID: "pi-gone"}
	b.mu.Unlock()
	if err := b.CloseAgent("user", "pi-gone"); err != nil {
		t.Fatalf("close gone agent with open card: %v", err)
	}
	if st, out := taskState(b, "t-gone"); st != model.TaskDone || out != "closed" {
		t.Fatalf("gone-agent card = %s/%s, want done/closed", st, out)
	}
	if err := b.CloseAgent("user", "pi-nope"); err == nil {
		t.Fatal("closing an unknown agent with no open card should still fail")
	}

	// a live worker stays busy on a harness question; closing it closes only its
	// current card, not the completed ones it ran before
	ads["pi"].ask = true
	r3, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "third job"})
	if r3.State != "running" {
		t.Fatalf("third delegate = %+v", r3)
	}
	waitFor(t, "third needs user", func() bool { st, _ := taskState(b, r3.TaskID); return st == model.TaskNeedsUser })
	b.mu.Lock()
	worker3 := b.tasks[r3.TaskID].AgentID
	b.mu.Unlock()
	if err := b.CloseAgent("user", worker3); err != nil {
		t.Fatalf("close live worker: %v", err)
	}
	if st, out := taskState(b, r3.TaskID); st != model.TaskDone || out != "closed" {
		t.Fatalf("third task = %s/%s, want done/closed", st, out)
	}
	for id, want := range map[string]string{r1.TaskID: "completed", r2.TaskID: "completed"} {
		if st, out := taskState(b, id); st != model.TaskDone || out != want {
			t.Fatalf("%s disturbed by close: %s/%s", id, st, out)
		}
	}
}

func TestResumeFollowUpAndRestart(t *testing.T) {
	b, ads := newTestBroker(t)
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj", Pid: 0})
	res, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "first job"})
	if err != nil || res.State != "running" {
		t.Fatalf("delegate = %+v %v", res, err)
	}
	waitFor(t, "first done", func() bool { st, _ := taskState(b, res.TaskID); return st == model.TaskDone })
	b.mu.Lock()
	sess := b.tasks[res.TaskID].Session
	b.mu.Unlock()
	if sess == "" {
		t.Fatal("the task should remember its worker session")
	}
	// a follow-up resumes that session on the same harness
	r2, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "now the second part", Resume: res.TaskID})
	if err != nil || r2.State != "running" {
		t.Fatalf("resume delegate = %+v %v", r2, err)
	}
	waitFor(t, "follow-up done", func() bool { st, _ := taskState(b, r2.TaskID); return st == model.TaskDone })
	specs := ads["pi"].specs
	if len(specs) != 2 || specs[1].ResumeSession != sess {
		t.Fatalf("second worker should resume %q: %+v", sess, specs)
	}
	if _, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "x", Resume: "t-999"}); err == nil {
		t.Fatal("resuming an unknown task must fail")
	}
	if _, err := b.Delegate("user", DelegateParams{Role: "implementer", Task: "x", Resume: res.TaskID}); err != nil {
		t.Fatalf("denial is a result, not an error: %v", err)
	}

	// a task that was working when the broker stopped is queued to resume its session
	b.mu.Lock()
	tk := &model.Task{ID: "t-r", Title: "r", Body: "long job", State: model.TaskWorking, Role: "explorer", CreatedBy: me, AgentID: "pi-gone",
		Model: "pi:localprov/m", Session: "sess-gone", Candidates: []string{"localprov:m@pi", "cloudprov:m@opencode"}, StartedAt: time.Now().Add(-time.Hour)}
	b.st.Put("task", tk.ID, tk)
	b.mu.Unlock()
	if err := b.load(); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	got := b.tasks["t-r"]
	ok := got.State == model.TaskQueued && got.Resume == "sess-gone" && got.ResumeKind == "restart" && len(got.Candidates) == 1 && got.StartedAt.IsZero()
	prompt := b.taskPrompt(got)
	b.mu.Unlock()
	if !ok || !strings.Contains(prompt, "resumed") {
		t.Fatalf("restart recovery: %+v prompt=%q", got, prompt)
	}
}

func (a *fakeAdapter) setTurnErr(model, err string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turnErr == nil {
		a.turnErr = map[string]string{}
	}
	if err == "" {
		delete(a.turnErr, model)
	} else {
		a.turnErr[model] = err
	}
}

func (a *fakeAdapter) snapshot() ([]adapter.Spec, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]adapter.Spec(nil), a.specs...), append([]string(nil), a.prompts...)
}

func TestProviderErrorFailsOverOnSameHarnessAndProbeBringsModelBack(t *testing.T) {
	old := probeEvery
	probeEvery = 50 * time.Millisecond
	t.Cleanup(func() { probeEvery = old })
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		c.Roles["coder"] = config.Role{Description: "c", Profile: "read-only", Models: raw("opencode:cloudprov/ember", "opencode:cloudprov/deepseek")}
	})
	oc := ads["opencode"]
	oc.setTurnErr("cloudprov/ember", "server_error: Upstream request failed: Endpoint is unavailable.")
	res, err := b.Delegate("user", DelegateParams{Role: "coder", Task: "fix the parser"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "task done", func() bool { st, _ := taskState(b, res.TaskID); return st == model.TaskDone })
	if _, out := taskState(b, res.TaskID); out != "completed" {
		b.mu.Lock()
		t.Fatalf("outcome = %s (%s)", out, b.tasks[res.TaskID].Note)
	}
	specs, prompts := oc.snapshot()
	if len(specs) != 2 || specs[0].Model != "cloudprov/ember" || specs[1].Model != "cloudprov/deepseek" {
		t.Fatalf("specs = %+v", specs)
	}
	// same harness: the new worker resumes the stopped worker's session, on the new model
	if specs[1].ResumeSession != "sess-"+specs[0].AgentID {
		t.Fatalf("resume = %q, want the first worker's session", specs[1].ResumeSession)
	}
	if !strings.Contains(prompts[1], "same session on another model") || !strings.Contains(prompts[1], "Endpoint is unavailable") {
		t.Fatalf("failover prompt = %q", prompts[1])
	}
	b.mu.Lock()
	tk := b.tasks[res.TaskID]
	if tk.Failovers != 1 || tk.Failover == nil || tk.Failover.Kind != adapter.ProviderUnavailable {
		b.mu.Unlock()
		t.Fatalf("failover = %+v (%d)", tk.Failover, tk.Failovers)
	}
	b.mu.Unlock()
	down := b.ModelsDown()
	if len(down) != 1 || down[0].Kind != adapter.ProviderUnavailable {
		t.Fatalf("down = %+v", down)
	}

	// while it is down a new task skips it; its probe fails and keeps it out
	res2, _ := b.Delegate("user", DelegateParams{Role: "coder", Task: "second"})
	waitFor(t, "second done", func() bool { st, _ := taskState(b, res2.TaskID); return st == model.TaskDone })
	specs, _ = oc.snapshot()
	if len(specs) < 3 || specs[2].Model != "cloudprov/deepseek" || specs[2].ResumeSession != "" {
		t.Fatalf("the second task should start fresh on deepseek, skipping the model that is down: %+v", specs[2:])
	}
	b.probeDue()
	waitFor(t, "a failed probe", func() bool { d := b.ModelsDown(); return len(d) == 1 && !d[0].LastProbe.IsZero() })
	if d := b.ModelsDown()[0]; !strings.Contains(d.ProbeNote, "Endpoint is unavailable") {
		t.Fatalf("probe note = %q", d.ProbeNote)
	}
	// the endpoint is back: the next probe answers and the model returns to the rotation
	oc.setTurnErr("cloudprov/ember", "")
	time.Sleep(60 * time.Millisecond)
	b.probeDue()
	waitFor(t, "model back", func() bool { return len(b.ModelsDown()) == 0 })
	_, prompts = oc.snapshot()
	if prompts[len(prompts)-1] != probePrompt {
		t.Fatalf("last prompt = %q, want the probe", prompts[len(prompts)-1])
	}
}

func TestProviderErrorHandsOffToAnotherHarness(t *testing.T) {
	b, ads := newTestBroker(t) // explorer: pi:localprov/m, then opencode:cloudprov/m
	ads["pi"].setTurnErr("localprov/m", `API Error: 429 {"type":"error","error":{"type":"rate_limit_error"}}`)
	res, err := b.Delegate("user", DelegateParams{Role: "explorer", Task: "map the codebase"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "task done", func() bool { st, _ := taskState(b, res.TaskID); return st == model.TaskDone })
	if _, out := taskState(b, res.TaskID); out != "completed" {
		t.Fatalf("outcome = %s", out)
	}
	specs, prompts := ads["opencode"].snapshot()
	if len(specs) != 1 || specs[0].ResumeSession != "" {
		t.Fatalf("opencode specs = %+v: another harness starts fresh", specs)
	}
	p := prompts[0]
	for _, want := range []string{"HANDOFF", "rate_limit", "map the codebase", "editing the parser"} {
		if !strings.Contains(p, want) {
			t.Fatalf("handoff prompt lacks %q:\n%s", want, p)
		}
	}
	if d := b.ModelsDown(); len(d) != 1 || d[0].Kind != adapter.ProviderRateLimit {
		t.Fatalf("down = %+v", d)
	}
	// the user clears it by hand
	if err := b.ModelProbe(b.ModelsDown()[0].Entry, true); err != nil || len(b.ModelsDown()) != 0 {
		t.Fatalf("clear: %v %+v", err, b.ModelsDown())
	}
}

func TestOtherTurnErrorsStillFailTheTask(t *testing.T) {
	b, ads := newTestBroker(t)
	ads["pi"].setTurnErr("localprov/m", "Location not found: /tmp/worktrees/x-t-1")
	res, _ := b.Delegate("user", DelegateParams{Role: "explorer", Task: "x"})
	waitFor(t, "task done", func() bool { st, _ := taskState(b, res.TaskID); return st == model.TaskDone })
	if _, out := taskState(b, res.TaskID); out != "failed" {
		t.Fatalf("outcome = %s, want failed", out)
	}
	if specs, _ := ads["opencode"].snapshot(); len(specs) != 0 || len(b.ModelsDown()) != 0 {
		t.Fatalf("a task error must not fail over: opencode=%d down=%+v", len(specs), b.ModelsDown())
	}
}
