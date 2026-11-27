package lease

import (
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/config"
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
	if n := len(m.ReleaseOwner("a")); n != 1 {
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
	if _, err := m.Renew(l.ID, 0); err == nil {
		t.Fatal("renew of expired should fail")
	}
}
