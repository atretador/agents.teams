package lease

import (
	"sync"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
)

func res() map[string]config.Resource {
	return map[string]config.Resource{
		"cpu.threads": {Kind: "counted", Total: 16},
		"gpu":         {Kind: "exclusive", Total: 1},
		"gpu.vram":    {Kind: "counted", Total: 32, Reserved: 20},
	}
}

func TestCounted(t *testing.T) {
	m := New(res())
	a, _, err := m.Acquire(Request{Owner: "a", Resource: "cpu.threads", Amount: 10})
	if err != nil || a == nil || a.Amount != 10 {
		t.Fatalf("a = %+v %v", a, err)
	}
	// 6 free; asking 8 with min 4 gets 6
	b, _, _ := m.Acquire(Request{Owner: "b", Resource: "cpu.threads", Amount: 8, Min: 4})
	if b == nil || b.Amount != 6 {
		t.Fatalf("partial grant = %+v", b)
	}
	c, holders, _ := m.Acquire(Request{Owner: "c", Resource: "cpu.threads", Amount: 2})
	if c != nil || len(holders) != 2 {
		t.Fatalf("should be full: %+v %v", c, holders)
	}
	if n := len(m.ReleaseFor("a")); n != 1 {
		t.Fatalf("release owner = %d", n)
	}
	c, _, _ = m.Acquire(Request{Owner: "c", Resource: "cpu.threads", Amount: 2})
	if c == nil {
		t.Fatal("should fit after release")
	}
	if _, _, err := m.Acquire(Request{Owner: "d", Resource: "gpu.vram", Amount: 14}); err == nil {
		t.Fatal("14 GiB with 20 reserved of 32 should be an error (can never fit)")
	}
}

func TestExclusiveAndWait(t *testing.T) {
	m := New(res())
	g, _, _ := m.Acquire(Request{Owner: "a", Resource: "gpu", Reason: "image generation"})
	if g == nil {
		t.Fatal("gpu not granted")
	}
	if !m.HeldByOther("gpu", "b") || m.HeldByOther("gpu", "a") {
		t.Fatal("HeldByOther wrong")
	}
	done := make(chan bool)
	go func() {
		l, _, _ := m.Acquire(Request{Owner: "b", Resource: "gpu", Wait: 2 * time.Second})
		done <- l != nil
	}()
	time.Sleep(100 * time.Millisecond)
	m.Release(g.ID)
	if !<-done {
		t.Fatal("waiter should get the gpu after release")
	}
	l, _, _ := m.Acquire(Request{Owner: "c", Resource: "gpu", Wait: 50 * time.Millisecond})
	if l != nil {
		t.Fatal("should time out")
	}
}

func TestExpiry(t *testing.T) {
	m := New(res())
	now := time.Now()
	m.now = func() time.Time { return now }
	l, _, _ := m.Acquire(Request{Owner: "a", Resource: "gpu", TTL: time.Minute})
	now = now.Add(2 * time.Minute)
	if exp := m.Expire(); len(exp) != 1 || exp[0].ID != l.ID {
		t.Fatalf("expire = %v", exp)
	}
	if _, err := m.Renew(l.ID, 0, 0); err == nil {
		t.Fatal("renew of expired should fail")
	}
}

func TestSoftSharesButNotExclusive(t *testing.T) {
	m := New(res())
	a, _, _ := m.Acquire(Request{Owner: "a", Resource: "cpu.threads", Amount: 12})
	b, _, err := m.Acquire(Request{Owner: "b", Resource: "cpu.threads", Amount: 12, Soft: true})
	if err != nil || a == nil || b == nil || b.Amount != 12 {
		t.Fatalf("soft lease over capacity = %+v %v", b, err)
	}
	m.Release(a.ID)
	m.Release(b.ID)
	x, _, _ := m.Acquire(Request{Owner: "x", Resource: "cpu.threads", Amount: 1, Exclusive: true})
	if x == nil {
		t.Fatal("exclusive hold")
	}
	if l, _, _ := m.Acquire(Request{Owner: "c", Resource: "cpu.threads", Amount: 2, Soft: true}); l != nil {
		t.Fatalf("soft lease granted while held exclusively: %+v", l)
	}
}

func TestPendingExclusiveDrains(t *testing.T) {
	m := New(res())
	var started, ended int
	var mu sync.Mutex
	m.OnPending = func(p model.PendingLease, s bool) {
		mu.Lock()
		defer mu.Unlock()
		if s {
			started++
		} else {
			ended++
		}
	}
	a, _, _ := m.Acquire(Request{Owner: "a", Resource: "cpu.threads", Amount: 4})
	done := make(chan *model.Lease, 1)
	go func() {
		l, _, _ := m.Acquire(Request{Owner: "b", Resource: "cpu.threads", Amount: 1, Exclusive: true, Reason: "bench", Wait: 5 * time.Second})
		done <- l
	}()
	deadline := time.Now().Add(2 * time.Second)
	for m.PendingFor("cpu.threads", "c") == nil {
		if time.Now().After(deadline) {
			t.Fatal("request never became pending")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// while it waits, new work on the resource waits too, including soft leases; its owner is not held back
	if l, _, _ := m.Acquire(Request{Owner: "c", Resource: "cpu.threads", Amount: 1, Soft: true}); l != nil {
		t.Fatalf("new work was granted behind a pending exclusive request: %+v", l)
	}
	if m.PendingFor("cpu.threads", "b") != nil {
		t.Fatal("a request should not queue behind itself")
	}
	m.Release(a.ID)
	l := <-done
	if l == nil || !l.Exclusive {
		t.Fatalf("exclusive lease after drain = %+v", l)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if started != 1 || ended != 1 || m.PendingFor("cpu.threads", "c") != nil {
		t.Fatalf("started %d ended %d pending %v", started, ended, m.PendingFor("cpu.threads", "c"))
	}
}

func TestReleaseForKeepsRequestedLeases(t *testing.T) {
	m := New(res())
	work, _, _ := m.Acquire(Request{Owner: "a", Resource: "cpu.threads", Amount: 2, Task: "T-1"})
	m.SetWorker([]string{work.ID}, "pi-1")
	mine, _, _ := m.Acquire(Request{Owner: "a", Resource: "cpu.threads", Amount: 2})
	if n := len(m.ReleaseFor("a")); n != 1 {
		t.Fatalf("requester exit released %d leases, want only its own", n)
	}
	if _, ok := m.Get(mine.ID); ok {
		t.Fatal("its own lease should be gone")
	}
	if n := len(m.ReleaseFor("pi-1")); n != 1 {
		t.Fatalf("worker exit released %d leases", n)
	}
}

func TestShareHoldsOnce(t *testing.T) {
	m := New(res())
	m.resources["ram"] = config.Resource{Kind: "counted", Total: 30}
	a, _, _ := m.Acquire(Request{Owner: "a", Resource: "ram", Amount: 20, Share: "provider:p"})
	b, _, _ := m.Acquire(Request{Owner: "b", Resource: "ram", Amount: 20, Share: "provider:p"})
	if a == nil || b == nil {
		t.Fatalf("both models of one provider should fit: %v %v", a, b)
	}
	if rs, _ := m.Status(); usedOf(rs, "ram") != 20 {
		t.Fatalf("shared hold counted twice: %d", usedOf(rs, "ram"))
	}
	// another owner's unshared request sees only 10 free
	if c, _, _ := m.Acquire(Request{Owner: "c", Resource: "ram", Amount: 11}); c != nil {
		t.Fatal("11 should not fit beside a 20 hold")
	}
	m.Release(a.ID) // the hardware stays held while b is busy
	if rs, _ := m.Status(); usedOf(rs, "ram") != 20 {
		t.Fatalf("hold dropped early: %d", usedOf(rs, "ram"))
	}
	m.Release(b.ID)
	if rs, _ := m.Status(); usedOf(rs, "ram") != 0 {
		t.Fatal("hold should end with its last member")
	}
}

func usedOf(rs []model.Resource, name string) int {
	for _, r := range rs {
		if r.Name == name {
			return r.Used
		}
	}
	return -1
}
