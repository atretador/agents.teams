package broker

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/atretador/agents.teams/internal/config"
)

// fakeUnswarm stands in for the unswarm CLI: it records calls and keeps one runtime's status.
type fakeUnswarm struct {
	mu       sync.Mutex
	status   string
	inflight int    // requests in flight on the runtime
	queue    string // queue snapshot JSON
	calls    []string
}

func (f *fakeUnswarm) run(_ brokerConn, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := strings.Join(args, " ")
	f.calls = append(f.calls, call)
	switch {
	case len(args) >= 2 && args[0] == "runtimes" && args[1] == "get":
		return []byte(fmt.Sprintf(`{"id":"id1","status":"%s","currentCount":%d}`, f.status, f.inflight)), nil
	case len(args) >= 2 && args[0] == "queue":
		return []byte(f.queue), nil
	case len(args) >= 2 && args[0] == "runtimes" && args[1] == "start":
		f.status = "ready"
	case len(args) >= 2 && args[0] == "runtimes" && args[1] == "stop":
		f.status = "stopped"
	}
	return nil, nil
}

func (f *fakeUnswarm) saw(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

// A managed model's runtime is never started by the broker (the model server loads it on the first
// request), and is stopped once the worker is gone. An unmanaged model never touches the CLI.
func TestManagedRuntimeStartsAndStops(t *testing.T) {
	fu := &fakeUnswarm{status: "stopped", queue: `{"processing":[],"waiting":[]}`}
	old := unswarmRun
	unswarmRun = fu.run
	t.Cleanup(func() { unswarmRun = old })

	b, _ := newTestBrokerWith(t, func(c *config.Config) {
		c.Brokers = map[string]config.Broker{"gpu": {Type: "unswarm", URL: "http://x:1", IdleStop: "20ms"}}
		c.Classes["mg"] = "local"
		c.Providers["mg"] = config.Provider{Type: "local"}
		c.Models["mg:A"] = config.Model{Harness: map[string]string{"pi": "mg/A"},
			Managed: &config.Managed{Broker: "gpu"}}
		c.Models["plain:B"] = config.Model{Harness: map[string]string{"pi": "plain/B"}}
		c.Roles["explorer"] = config.Role{Description: "x", Profile: "read-only", Models: config.RoleModels{{Model: "mg:A", Harness: "pi"}}}
		c.Roles["tester"] = config.Role{Description: "t", Profile: "read-only", Models: config.RoleModels{{Model: "plain:B", Harness: "pi"}}}
	})
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})

	r, _ := b.Delegate(me, DelegateParams{Role: "explorer", Task: "a"})
	if r.State != "running" {
		t.Fatalf("managed worker did not start: %+v", r)
	}

	// the worker finishes and exits: nothing else occupies the model, so the runtime is stopped
	waitFor(t, "runtime stopped", func() bool { return fu.saw("runtimes stop A") })
	if fu.saw("runtimes start A") {
		t.Fatal("the broker started the runtime itself")
	}

	before := len(fu.calls)
	if r2, _ := b.Delegate(me, DelegateParams{Role: "tester", Task: "b"}); r2.State != "running" {
		t.Fatalf("unmanaged worker: %+v", r2)
	}
	for _, c := range fu.calls[before:] {
		if strings.Contains(c, "runtimes start A") {
			t.Fatalf("unmanaged model touched the managed runtime: %q", c)
		}
	}
}

func TestBrokerKeyStoredPrivately(t *testing.T) {
	t.Setenv("AT_CONFIG_DIR", t.TempDir())
	b, _ := newTestBrokerWith(t, func(c *config.Config) {
		c.Brokers = map[string]config.Broker{"gpu": {Type: "unswarm"}, "other": {Type: "unswarm"}}
	})
	if err := b.BrokerSetKey("gpu", "  secret-key  "); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(brokerKeyPath("gpu"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v, want 0600", fi.Mode().Perm())
	}
	if got := readBrokerKey("gpu"); got != "secret-key" {
		t.Fatalf("read %q", got)
	}
	info := b.BrokersGet()
	if strings.Contains(fmt.Sprint(info), "secret-key") || len(info) != 2 || !info[0].KeySet || info[1].KeySet {
		t.Fatalf("info %+v must report only gpu's key as set, without showing it", info)
	}
	if err := b.BrokerSetKey("../evil", "x"); err == nil {
		t.Fatal("path-like broker name accepted")
	}
	if err := b.BrokerSetKey("gpu", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(brokerKeyPath("gpu")); !os.IsNotExist(err) {
		t.Fatalf("empty key should remove the file, stat err %v", err)
	}
}

// A runtime with a request in flight or a queued request on the server is left running until the
// server is idle, even when no worker of ours uses it.
func TestStopWaitsForServerIdle(t *testing.T) {
	fu := &fakeUnswarm{status: "ready", inflight: 1, queue: `{"processing":[],"waiting":[]}`}
	c := brokerConn{Name: "gpu", Type: "unswarm"}
	old := unswarmRun
	unswarmRun = fu.run
	t.Cleanup(func() { unswarmRun = old })
	why, _ := unswarmInUse(c, "A")
	if !strings.Contains(why, "in flight") {
		t.Fatalf("in flight: %q", why)
	}
	fu.inflight = 0
	fu.queue = `{"processing":[],"waiting":[{"runtimeId":"id1"}]}`
	if why, _ = unswarmInUse(c, "A"); !strings.Contains(why, "queued") {
		t.Fatalf("queued for it: %q", why)
	}
	fu.queue = `{"processing":[{"runtimeId":"other"}],"waiting":[{"runtimeId":"other"}]}`
	if why, _ = unswarmInUse(c, "A"); why != "" {
		t.Fatalf("other runtime's work must not block: %q", why)
	}
	fu.queue = `{"processing":[],"waiting":[{"runtimeId":""}]}`
	if why, _ = unswarmInUse(c, "A"); !strings.Contains(why, "queued") {
		t.Fatalf("unassigned queued entry: %q", why)
	}
}

// An attached session whose process is still alive keeps its agent id across a broker restart,
// so its MCP shim does not start getting "unknown or exited agent".
func TestAttachedAgentSurvivesRestart(t *testing.T) {
	b, _ := newTestBrokerWith(t, nil)
	live, err := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj", Pid: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	dead, err := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj2", Pid: 2147483000}) // no such process
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	delete(b.agents, live) // what a restart does: the in-memory registry starts empty
	delete(b.agents, dead)
	b.mu.Unlock()
	if err := b.load(); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if a := b.agents[live]; a == nil || a.State == "exited" || a.Pid != os.Getpid() {
		t.Fatalf("live attached agent not restored: %+v", a)
	}
	if b.agents[dead] != nil {
		t.Fatalf("agent whose process is gone was restored")
	}
}

// When the first model's worker fails to start and the task falls back to the next model, the
// capacity reserved for the first one is released, not held for the life of the task.
func TestFailedStartReleasesCapacity(t *testing.T) {
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		c.Resources["gpu.vram"] = config.Resource{Kind: "counted", Total: 16, Unit: "GiB"}
		c.Classes["lp"] = "local"
		c.Providers["lp"] = config.Provider{Type: "local"}
		c.Models["lp:Q"] = config.Model{Harness: map[string]string{"pi": "lp/Q"}, Uses: map[string]int{"gpu.vram": 14}}
		c.Roles["explorer"] = config.Role{Description: "x", Profile: "read-only",
			Models: config.RoleModels{{Model: "lp:Q", Harness: "pi", Priority: 0}, {Model: "anthropic:sonnet", Harness: "claude", Priority: 1}}}
	})
	ads["pi"].failStart = true
	me, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj"})
	r, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "a"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "fell back to the claude worker", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		tk := b.tasks[r.TaskID]
		return tk != nil && strings.HasPrefix(tk.Model, "claude:")
	})
	_, ls := b.leases.Status()
	for _, l := range ls {
		if l.Resource == "gpu.vram" {
			t.Fatalf("capacity for the model that failed to start is still held: %+v", l)
		}
	}
}
