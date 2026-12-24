package lease

import (
	"strings"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/model"
)

func byOwner(owners map[string]string) func(model.Lease) string {
	return func(l model.Lease) string { return owners[l.Owner] }
}

func setCap(m *Manager, project string, n int) {
	m.SetProjects(map[string]map[string]int{project: {"cpu.threads": n}}, func(l model.Lease) string { return l.Project })
}

func TestProjectCap(t *testing.T) {
	m := New(res()) // 16 threads
	setCap(m, "game", 8)
	ask := func(owner, project string, amount, least int) *model.Lease {
		t.Helper()
		l, _, err := m.Acquire(Request{Owner: owner, Project: project, Resource: "cpu.threads", Amount: amount, Min: least})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	// two sessions of one project share its cap
	if l := ask("a", "game", 5, 0); l == nil || l.Amount != 5 || l.Project != "game" {
		t.Fatalf("first = %+v", l)
	}
	if l := ask("b", "game", 4, 0); l != nil {
		t.Fatalf("5+4 goes over the cap of 8: %+v", l)
	}
	if l := ask("b", "game", 6, 2); l == nil || l.Amount != 3 {
		t.Fatalf("a request with a min takes what the project has left: %+v", l)
	}
	left := m.Left("cpu.threads", "game")
	if left.Free != 0 || *left.Project != (model.ProjectRoom{Name: "game", Cap: 8, Used: 8}) || left.Machine != (model.MachineRoom{Total: 16, Used: 8, Free: 8}) {
		t.Fatalf("left = %+v %+v", left, left.Project)
	}
	// the cap is the project's alone: another project, and one without a cap, have the rest of the machine
	if l := ask("c", "site", 6, 0); l == nil {
		t.Fatal("another project is not held to this cap")
	}
	if left := m.Left("cpu.threads", "site"); left.Free != 2 || left.Project.Cap != 0 || left.Project.Used != 6 || left.Project.Free != 2 {
		t.Fatalf("no cap: free is what the machine has: %+v %+v", left, left.Project)
	}
	// what can never fit is said at once, not waited for
	start := time.Now()
	_, _, err := m.Acquire(Request{Owner: "a", Project: "game", Resource: "cpu.threads", Amount: 12, Wait: 5 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "capped at 8") || time.Since(start) > time.Second {
		t.Fatalf("over the whole cap: %v", err)
	}
	if m.Left("gpu", "game") != nil {
		t.Fatal("an exclusive resource has no count to report")
	}
}

// A lease the broker takes for a model's capacity counts for the machine and for no project.
func TestAutoLeasesCountForTheMachineOnly(t *testing.T) {
	m := New(res())
	setCap(m, "game", 8)
	eng, _, _ := m.Acquire(Request{Owner: "a", Task: "t-1", Resource: "cpu.threads", Amount: 14, Soft: true, Auto: true})
	m.SetProjects(map[string]map[string]int{"game": {"cpu.threads": 8}}, byOwner(map[string]string{"a": "game"}))
	if eng == nil || m.Left("cpu.threads", "game").Project.Used != 0 {
		t.Fatalf("a local model's threads count against the project: %+v", m.Left("cpu.threads", "game").Project)
	}
	if left := m.Left("cpu.threads", "game"); left.Machine.Used != 14 || left.Free != 2 {
		t.Fatalf("they still count for the machine: %+v", left)
	}
}

func TestRaisedCapLetsAWaiterThrough(t *testing.T) {
	m := New(res())
	setCap(m, "game", 4)
	m.Acquire(Request{Owner: "a", Project: "game", Resource: "cpu.threads", Amount: 4})
	got := make(chan *model.Lease, 1)
	go func() {
		l, _, _ := m.Acquire(Request{Owner: "b", Project: "game", Resource: "cpu.threads", Amount: 3, Wait: 5 * time.Second})
		got <- l
	}()
	select {
	case l := <-got:
		t.Fatalf("granted over the cap: %+v", l)
	case <-time.After(100 * time.Millisecond):
	}
	setCap(m, "game", 8)
	select {
	case l := <-got:
		if l == nil || l.Amount != 3 {
			t.Fatalf("after raising the cap: %+v", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the waiting request did not notice the new cap")
	}
}

// Lowering a cap takes nothing away; the holders give back part of what they have.
func TestLoweredCapAndGivingBack(t *testing.T) {
	m := New(res())
	now := time.Now()
	m.now = func() time.Time { return now }
	setCap(m, "game", 12)
	a, _, _ := m.Acquire(Request{Owner: "a", Project: "game", Resource: "cpu.threads", Amount: 6, TTL: 3 * time.Hour})
	b, _, _ := m.Acquire(Request{Owner: "b", Project: "game", Resource: "cpu.threads", Amount: 6})
	setCap(m, "game", 6)
	if p := m.Left("cpu.threads", "game").Project; p.Used != 12 || p.Free != 0 {
		t.Fatalf("over the new cap: %+v", p)
	}
	if l, _, _ := m.Acquire(Request{Owner: "a", Project: "game", Resource: "cpu.threads", Amount: 1}); l != nil {
		t.Fatal("nothing new while the project is over its cap")
	}
	// one session gives back 4 of its 6 and keeps the rest, for as long as it had it
	got, err := m.Renew(a.ID, 0, 2)
	if err != nil || got.Amount != 2 || !got.ExpiresAt.Equal(a.ExpiresAt) {
		t.Fatalf("give back = %+v %v (was until %s)", got, err, a.ExpiresAt)
	}
	if got, _ := m.Renew(b.ID, time.Hour, 3); got.Amount != 3 || !got.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("less and longer in one call = %+v", got)
	}
	if l, _, _ := m.Acquire(Request{Owner: "a", Project: "game", Resource: "cpu.threads", Amount: 1}); l == nil {
		t.Fatal("5 of 6 in use: one more fits")
	}
	if _, err := m.Renew(b.ID, 0, 5); err == nil {
		t.Fatal("renewing must not grow a lease past the checks")
	}
	x, _, _ := New(res()).Acquire(Request{Owner: "x", Resource: "cpu.threads", Exclusive: true})
	if x == nil || x.Amount != 16 {
		t.Fatalf("exclusive = %+v", x)
	}
}

// An exclusive hold keeps everybody else off, but the project still uses no more than its cap.
func TestExclusiveKeepsToTheCap(t *testing.T) {
	m := New(res())
	setCap(m, "game", 8)
	x, _, _ := m.Acquire(Request{Owner: "a", Project: "game", Resource: "cpu.threads", Exclusive: true})
	if x == nil || x.Amount != 8 {
		t.Fatalf("exclusive under a cap = %+v", x)
	}
	if l, _, _ := m.Acquire(Request{Owner: "b", Project: "site", Resource: "cpu.threads", Amount: 1}); l != nil {
		t.Fatal("exclusive means nobody else")
	}
	if _, err := m.Renew(x.ID, 0, 2); err == nil {
		t.Fatal("part of an exclusive lease cannot be given back")
	}
}

// Looking at what is left must not make a lease that ran out disappear unreported.
func TestLeftLeavesExpiryToExpire(t *testing.T) {
	m := New(res())
	now := time.Now()
	m.now = func() time.Time { return now }
	l, _, _ := m.Acquire(Request{Owner: "a", Project: "game", Resource: "cpu.threads", Amount: 4, TTL: time.Minute})
	now = now.Add(2 * time.Minute)
	m.Left("cpu.threads", "game")
	if out := m.Expire(); len(out) != 1 || out[0].ID != l.ID || out[0].Project != "game" {
		t.Fatalf("expired = %+v", out)
	}
}

func TestProjectsAreWorkedOutAgain(t *testing.T) {
	m := New(res())
	m.Acquire(Request{Owner: "a", Resource: "cpu.threads", Amount: 6})
	if u := m.Left("cpu.threads", "game").Project.Used; u != 0 {
		t.Fatalf("not registered yet: %d", u)
	}
	// the project is registered while its session already holds a lease
	m.SetProjects(map[string]map[string]int{"game": {"cpu.threads": 8}}, byOwner(map[string]string{"a": "game"}))
	if l, _, _ := m.Acquire(Request{Owner: "b", Project: "game", Resource: "cpu.threads", Amount: 3}); l != nil {
		t.Fatal("the lease from before does not count")
	}
}

func TestRestoreKeepsIdsApart(t *testing.T) {
	m := New(res())
	var last int
	var saved []model.Lease
	m.OnChange = func(n int, ls []model.Lease) { last, saved = n, ls }
	a, _, _ := m.Acquire(Request{Owner: "a", Resource: "cpu.threads", Amount: 6})
	b, _, _ := m.Acquire(Request{Owner: "b", Resource: "cpu.threads", Amount: 2})
	m.Release(b.ID)
	if len(saved) != 1 || saved[0].ID != a.ID {
		t.Fatalf("saved = %+v", saved)
	}
	m2 := New(res())
	m2.Restore(last, saved)
	if l, ok := m2.Get(a.ID); !ok || l.Amount != 6 || !l.ExpiresAt.Equal(a.ExpiresAt) {
		t.Fatalf("restored = %+v", l)
	}
	if c, _, _ := m2.Acquire(Request{Owner: "c", Resource: "cpu.threads", Amount: 1}); c.ID == a.ID || c.ID == b.ID {
		t.Fatalf("id %s given out twice", c.ID)
	}
}
