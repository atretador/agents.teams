package broker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/store"
)

// fake adapter: each prompt produces a turn whose final text echoes the prompt.
type fakeAdapter struct {
	harness string
	mu      sync.Mutex
	specs   []adapter.Spec
	ask     bool // emit a harness question on the first turn
}

type fakeWorker struct {
	ev     chan adapter.Event
	mu     sync.Mutex
	closed bool
	ask    bool
	turns  int
}

func (a *fakeAdapter) Harness() string { return a.harness }
func (a *fakeAdapter) Start(ctx context.Context, s adapter.Spec) (adapter.Worker, error) {
	a.mu.Lock()
	a.specs = append(a.specs, s)
	a.mu.Unlock()
	w := &fakeWorker{ev: make(chan adapter.Event, 100), ask: a.ask}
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
	w.ev <- adapter.Event{Kind: adapter.EvTurnStart}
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
	dir := t.TempDir()
	t.Setenv("AT_CONFIG_DIR", filepath.Join(dir, "cfg"))
	t.Setenv("AT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("HOME", dir) // no pi models.json: classes come from config
	cfg := config.Default()
	cfg.Notify.Desktop = false
	cfg.Classes = map[string]string{"localprov": "local", "cloudprov": "cloud"}
	cfg.Roles["explorer"] = config.Role{Description: "x", Profile: "read-only", Models: []string{"pi:localprov/m", "opencode:cloudprov/m"}}
	cfg.Roles["implementer"] = config.Role{Description: "y", Profile: "read-only", Models: []string{"claude:haiku"}}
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
	if err != nil || res.State != "queued" {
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
	// local class limit 1: a second explorer while the first worker is still alive goes to the cloud model
	res2, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "second"})
	waitFor(t, "second done", func() bool { st, _ := taskState(b, res2.TaskID); return st == model.TaskDone })
	if len(ads["opencode"].specs) != 1 {
		t.Fatalf("second task should fall back to the cloud model; pi=%d opencode=%d", len(ads["pi"].specs), len(ads["opencode"].specs))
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
	if res2.State != "queued" {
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
	b.agents["pi-99"] = &agentRT{Agent: model.Agent{ID: "pi-99", Kind: "spawned", Harness: "pi", State: "idle"}}
	b.cfg.Roles["explorer"] = config.Role{Profile: "read-only", Models: []string{"pi:localprov/m"}}
	b.mu.Unlock()
	res, _ = b.Delegate("pi-99", DelegateParams{Role: "explorer", Task: "more local work"})
	if res.State != "backlog" {
		t.Fatalf("worker→local should become backlog: %+v", res)
	}
	// master off: agents can't delegate, guide says so
	if err := b.SetMaster(false); err != nil {
		t.Fatal(err)
	}
	res, _ = b.Delegate(me, DelegateParams{Role: "explorer", Task: "x"})
	if res.State != "denied" {
		t.Fatalf("master off: %+v", res)
	}
	if g, _ := b.Guide(me); g.Enabled || len(g.Roles) != 0 {
		t.Fatalf("guide with master off: %+v", g)
	}
	b.SetMaster(true)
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
