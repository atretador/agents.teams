package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/ocserver"
)

// fakeOpencode is opencode's background service: this process, hosting the given sessions.
type fakeOpencode struct {
	mu       sync.Mutex
	sessions map[string]map[string]any
	prompts  []string // "<session> <delivery>: <text>"
}

func ocSes(id, title, dir, parent string) map[string]any {
	return map[string]any{"id": id, "title": title, "parentID": parent, "location": map[string]any{"directory": dir},
		"time": map[string]any{"updated": float64(time.Now().UnixMilli())}}
}

func (f *fakeOpencode) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.prompts...)
}

func startOpencode(t *testing.T, sessions ...map[string]any) *fakeOpencode {
	t.Helper()
	f := &fakeOpencode{sessions: map[string]map[string]any{}}
	for _, s := range sessions {
		f.sessions[s["id"].(string)] = s
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pw, _ := r.BasicAuth(); pw != "pw" {
			w.WriteHeader(401)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/api/session" {
			var all []any
			for _, s := range f.sessions {
				all = append(all, s)
			}
			json.NewEncoder(w).Encode(map[string]any{"data": all})
			return
		}
		id, prompt := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/session/"), "/prompt")
		s := f.sessions[id]
		if s == nil {
			w.WriteHeader(404)
			return
		}
		if prompt {
			var p struct{ Text, Delivery string }
			json.NewDecoder(r.Body).Decode(&p)
			f.prompts = append(f.prompts, id+" "+p.Delivery+": "+p.Text)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": s})
	}))
	t.Cleanup(srv.Close)
	home, _ := os.UserHomeDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	dir := filepath.Join(home, "state", "opencode")
	os.MkdirAll(dir, 0o755)
	raw, _ := json.Marshal(ocserver.Server{URL: srv.URL, Pid: os.Getpid(), Password: "pw"})
	if err := os.WriteFile(filepath.Join(dir, "service.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func fastWakes(b *Broker) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.wake.delay, b.wake.retry = 20*time.Millisecond, 20*time.Millisecond
}

func reg(t *testing.T, b *Broker, p RegisterParams) string {
	t.Helper()
	id, err := b.Register(p)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func agentOf(b *Broker, id string) model.Agent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.agents[id].Agent
}

func TestOpencodeSessionsInOneProcessAreSeparateAgents(t *testing.T) {
	b, _ := newTestBroker(t)
	fastWakes(b)
	oc := startOpencode(t, ocSes("ses_a", "Ship design", "/game", ""), ocSes("ses_b", "Map editor", "/game", ""), ocSes("ses_sub", "explore", "/game", "ses_b"))
	pid := os.Getpid()
	x := reg(t, b, RegisterParams{Harness: "opencode", Cwd: "/elsewhere", Pid: pid, Session: "ses_a"})
	y := reg(t, b, RegisterParams{Harness: "opencode", Cwd: "/elsewhere", Pid: pid, Session: "ses_b"})
	if x == y {
		t.Fatalf("both sessions are %s", x)
	}
	if again := reg(t, b, RegisterParams{Harness: "opencode", Pid: pid, Session: "ses_a"}); again != x {
		t.Fatalf("the same session became %s, was %s", again, x)
	}
	if sub := reg(t, b, RegisterParams{Harness: "opencode", Pid: pid, Session: "ses_sub"}); sub != y {
		t.Fatalf("a subagent's session is %s, want its parent's %s", sub, y)
	}
	if a := agentOf(b, x); a.Cwd != "/game" || a.Name != "Ship design" {
		t.Fatalf("agent = %+v", a)
	}
	claude := reg(t, b, RegisterParams{Harness: "claude", Cwd: "/game", Pid: pid})
	r, err := b.Send(claude, SendParams{To: "map editor", Text: "SECRET-BODY", Mode: "steer"})
	if err != nil || r.To != y || r.Via != "opencode" {
		t.Fatalf("send = %+v, %v", r, err)
	}
	waitFor(t, "the prompt", func() bool { return len(oc.got()) > 0 })
	p := oc.got()
	if len(p) != 1 || !strings.HasPrefix(p[0], "ses_b steer: ") || !strings.Contains(p[0], "a message from "+claude) || !strings.Contains(p[0], "at_inbox") {
		t.Fatalf("prompts = %q", p)
	}
	if strings.Contains(p[0], "SECRET-BODY") {
		t.Fatal("another agent's words were put into the session as a prompt")
	}
	if in := b.Inbox(y, nil).Items; len(in) != 1 || !strings.Contains(string(in[0].Data), "SECRET-BODY") {
		t.Fatalf("inbox of %s = %+v", y, in)
	}
	if in := b.Inbox(x, nil).Items; len(in) != 0 {
		t.Fatalf("%s got it too: %+v", x, in)
	}
}

func TestASessionThatNeverCalledTheBrokerCanBeMessaged(t *testing.T) {
	b, _ := newTestBroker(t)
	fastWakes(b)
	oc := startOpencode(t, ocSes("ses_a", "Ship design", "/game", ""), ocSes("ses_b", "Twin", "/game", ""), ocSes("ses_c", "twin", "/site", ""), ocSes("ses_sub", "explore", "/game", "ses_a"))
	b.refreshSessions()
	claude := reg(t, b, RegisterParams{Harness: "claude", Cwd: "/game", Pid: os.Getpid()})
	if o := b.Status(claude).Others; len(o) != 3 {
		t.Fatalf("other sessions = %+v", o)
	}
	if _, err := b.Send(claude, SendParams{To: "Twin", Text: "hi"}); err == nil || !strings.Contains(err.Error(), "ses_b, ses_c") {
		t.Fatalf("an ambiguous name: %v", err)
	}
	r, err := b.Send(claude, SendParams{To: "ses_a", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the prompt", func() bool { return len(oc.got()) == 1 })
	if id := reg(t, b, RegisterParams{Harness: "opencode", Pid: os.Getpid(), Session: "ses_a"}); id != r.To {
		t.Fatalf("it registered as %s, the message went to %s", id, r.To)
	}
	if o := b.Status(claude).Others; len(o) != 2 {
		t.Fatalf("other sessions = %+v", o)
	}
	// deleted meanwhile: it leaves the board
	oc.mu.Lock()
	delete(oc.sessions, "ses_a")
	oc.mu.Unlock()
	b.Inbox(r.To, nil)
	if _, err := b.Send(claude, SendParams{To: r.To, Text: "still there?"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the agent to go", func() bool { return agentOf(b, r.To).State == "exited" })
}

func TestWakingClaudeSessionsIsOptInAndRetries(t *testing.T) {
	var mu sync.Mutex
	var typed []string
	fails := 2
	with := func(_ context.Context, via string, a model.Agent, _ *ocserver.Server, text string, _ bool) error {
		mu.Lock()
		defer mu.Unlock()
		if fails > 0 {
			fails--
			return errors.New("its prompt holds unsent text")
		}
		typed = append(typed, via+" "+a.ID+" "+text)
		return nil
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(typed) }

	b, _ := newTestBroker(t)
	fastWakes(b)
	b.wake.with = with
	c1 := reg(t, b, RegisterParams{Harness: "claude", Cwd: "/a", Pid: os.Getpid()})
	c2 := reg(t, b, RegisterParams{Harness: "claude", Cwd: "/b", Pid: os.Getppid()})
	r, err := b.Send(c1, SendParams{To: c2, Text: "one"})
	if err != nil || r.Via != "inbox" || r.Note == "" {
		t.Fatalf("off: %+v, %v", r, err)
	}
	time.Sleep(100 * time.Millisecond)
	if count() != 0 {
		t.Fatal("typed into a terminal without being allowed to")
	}
	b.mu.Lock()
	b.cfg.Messaging = config.Messaging{TypeIntoTerminals: true}
	b.mu.Unlock()
	if r, _ = b.Send(c1, SendParams{To: c2, Text: "two"}); r.Via != "terminal" {
		t.Fatalf("on: %+v", r)
	}
	waitFor(t, "the terminal", func() bool { return count() == 1 })
	if !strings.Contains(typed[0], "a message from "+c1+" (×2)") {
		t.Fatalf("typed %q", typed[0])
	}
	b.Send(c1, SendParams{To: c2, Text: "three"}) // told already, has not looked yet
	time.Sleep(100 * time.Millisecond)
	if count() != 1 {
		t.Fatalf("told again before it read its inbox: %q", typed)
	}
	b.Inbox(c2, nil)
	b.Send(c1, SendParams{To: c2, Text: "four"})
	waitFor(t, "a second wake", func() bool { return count() == 2 })
}

func TestAWaitingSessionIsNotWoken(t *testing.T) {
	b, _ := newTestBroker(t)
	fastWakes(b)
	oc := startOpencode(t, ocSes("ses_a", "A", "/game", ""))
	a := reg(t, b, RegisterParams{Harness: "opencode", Pid: os.Getpid(), Session: "ses_a"})
	got := make(chan WaitResult)
	go func() { got <- b.Wait(context.Background(), a, WaitParams{Me: true, TimeoutS: 5}) }()
	waitFor(t, "the wait", func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.agents[a].waiters > 0 })
	b.Send("user", SendParams{To: a, Text: "hi"})
	if r := <-got; len(r.Events) != 1 {
		t.Fatalf("wait = %+v", r)
	}
	time.Sleep(100 * time.Millisecond)
	if p := oc.got(); len(p) != 0 {
		t.Fatalf("woken as well: %q", p)
	}
}

func TestOpencodeSessionKeepsItsIDAcrossRestarts(t *testing.T) {
	b, _ := newTestBroker(t)
	fastWakes(b)
	startOpencode(t, ocSes("ses_a", "A", "/game", ""))
	a := reg(t, b, RegisterParams{Harness: "opencode", Pid: os.Getpid(), Session: "ses_a"})
	b.mu.Lock()
	b.agentGoneLocked(b.agents[a], "process exited")
	b.mu.Unlock()
	nb, err := New(Options{Store: b.st, Config: b.cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer nb.Close()
	if s := agentOf(nb, a).State; s != "exited" {
		t.Fatalf("state after the restart = %s", s)
	}
	if again := reg(t, nb, RegisterParams{Harness: "opencode", Pid: os.Getpid(), Session: "ses_a"}); again != a {
		t.Fatalf("came back as %s, was %s", again, a)
	}
}

func TestHopLimitForgetsOldExchanges(t *testing.T) {
	b, _ := newTestBroker(t)
	fastWakes(b)
	x := reg(t, b, RegisterParams{Harness: "claude", Cwd: "/a", Pid: os.Getpid()})
	y := reg(t, b, RegisterParams{Harness: "claude", Cwd: "/b", Pid: os.Getppid()})
	var err error
	for i := 0; i < 10 && err == nil; i++ {
		if _, err = b.Send(x, SendParams{To: y, Text: "ping"}); err == nil {
			_, err = b.Send(y, SendParams{To: x, Text: "pong"})
		}
	}
	if err == nil {
		t.Fatal("no hop limit")
	}
	b.mu.Lock()
	for _, a := range b.agents {
		a.lastHopAt = time.Now().Add(-hopMemory - time.Second)
	}
	b.mu.Unlock()
	if _, err := b.Send(x, SendParams{To: y, Text: "later"}); err != nil {
		t.Fatal(err)
	}
}
