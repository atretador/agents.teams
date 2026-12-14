// Package adaptertest holds env-gated integration tests that drive real
// harnesses through the adapter contract. Run:
//
//	AT_IT=1 AT_IT_ONLY=pi,claude,opencode,codex go test ./internal/adapter/adaptertest -v -timeout 20m
//
// Model overrides: AT_IT_PI_MODEL, AT_IT_CLAUDE_MODEL, AT_IT_OC_MODEL, AT_IT_CODEX_MODEL (empty = codex default).
package adaptertest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/claude"
	"github.com/atretador/agents.teams/internal/adapter/codex"
	"github.com/atretador/agents.teams/internal/adapter/opencode"
	"github.com/atretador/agents.teams/internal/adapter/pi"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type harness struct {
	name  string
	a     adapter.Adapter
	model string
}

func harnesses(t *testing.T) []harness {
	if os.Getenv("AT_IT") == "" {
		t.Skip("set AT_IT=1 to run integration tests against real harnesses")
	}
	only := env("AT_IT_ONLY", "pi,claude,opencode,codex")
	all := []harness{
		{"pi", pi.New(), env("AT_IT_PI_MODEL", "local/fast-model")},
		{"claude", claude.New(), env("AT_IT_CLAUDE_MODEL", "haiku")},
		{"opencode", opencode.New(), env("AT_IT_OC_MODEL", "opencode/deepseek-v4.1-flash-free")},
		{"codex", codex.New(), os.Getenv("AT_IT_CODEX_MODEL")},
	}
	var out []harness
	for _, h := range all {
		if strings.Contains(only, h.name) {
			out = append(out, h)
		}
	}
	return out
}

// collector reads events in the background and lets tests wait for conditions.
type collector struct {
	t   *testing.T
	ch  chan adapter.Event
	log []adapter.Event
}

func newCollector(t *testing.T, w adapter.Worker) *collector {
	c := &collector{t: t, ch: make(chan adapter.Event, 4096)}
	go func() {
		for e := range w.Events() {
			c.ch <- e
		}
		close(c.ch)
	}()
	return c
}

// until consumes events until pred matches; fails on timeout or channel close.
func (c *collector) until(d time.Duration, what string, pred func(adapter.Event) bool) adapter.Event {
	c.t.Helper()
	timer := time.After(d)
	for {
		select {
		case e, ok := <-c.ch:
			if !ok {
				c.t.Fatalf("events closed while waiting for %s", what)
			}
			c.log = append(c.log, e)
			c.t.Logf("event %-10s tool=%s text=%q detail=%q err=%v sess=%s", e.Kind, e.Tool, trunc(e.Text), trunc(e.Detail), e.IsError, e.Session)
			if pred(e) {
				return e
			}
		case <-timer:
			c.t.Fatalf("timeout waiting for %s", what)
		}
	}
}

// tryUntil is like until but returns false instead of failing on timeout.
func (c *collector) tryUntil(d time.Duration, pred func(adapter.Event) bool) bool {
	timer := time.After(d)
	for {
		select {
		case e, ok := <-c.ch:
			if !ok {
				return false
			}
			c.log = append(c.log, e)
			c.t.Logf("event %-10s tool=%s text=%q detail=%q err=%v", e.Kind, e.Tool, trunc(e.Text), trunc(e.Detail), e.IsError)
			if pred(e) {
				return true
			}
		case <-timer:
			return false
		}
	}
}

func trunc(s string) string {
	if len(s) > 100 {
		return s[:100] + "..."
	}
	return s
}

func kind(k adapter.EventKind) func(adapter.Event) bool {
	return func(e adapter.Event) bool { return e.Kind == k }
}

func start(t *testing.T, h harness, p adapter.Profile) (adapter.Worker, *collector, string) {
	dir := t.TempDir()
	w, err := h.a.Start(context.Background(), adapter.Spec{AgentID: h.name + "-it", Model: h.model, Cwd: dir, Profile: p,
		SystemAppend: "You are a terse test worker."})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w, newCollector(t, w), dir
}

func closeAndExpectExit(t *testing.T, w adapter.Worker, c *collector) {
	t.Helper()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	c.until(15*time.Second, "exit", kind(adapter.EvExit))
	if e, ok := <-c.ch; ok {
		t.Fatalf("event after exit: %+v", e)
	}
}

func TestMultiTurn(t *testing.T) {
	for _, h := range harnesses(t) {
		t.Run(h.name, func(t *testing.T) {
			w, c, _ := start(t, h, adapter.ProfileReadOnly)
			ctx := context.Background()
			if err := w.Send(ctx, "Reply with the word ALPHA only.", adapter.ModePrompt); err != nil {
				t.Fatal(err)
			}
			end := c.until(3*time.Minute, "turn 1 end", kind(adapter.EvTurnEnd))
			if !strings.Contains(strings.ToUpper(end.Text), "ALPHA") || end.IsError {
				t.Fatalf("turn 1 end: %+v", end)
			}
			if err := w.Send(ctx, "What word did you reply with last time? One word.", adapter.ModePrompt); err != nil {
				t.Fatal(err)
			}
			end = c.until(3*time.Minute, "turn 2 end", kind(adapter.EvTurnEnd))
			if !strings.Contains(strings.ToUpper(end.Text), "ALPHA") {
				t.Fatalf("no memory: %+v", end)
			}
			var sess string
			var usage bool
			for _, e := range c.log {
				if e.Kind == adapter.EvSession {
					sess = e.Session
				}
				if e.Kind == adapter.EvUsage && e.Usage.OutputTokens > 0 {
					usage = true
				}
			}
			if sess == "" {
				t.Error("no session event")
			}
			if !usage {
				t.Error("no usage event")
			}
			closeAndExpectExit(t, w, c)
		})
	}
}

func TestQueueWhileBusy(t *testing.T) {
	for _, h := range harnesses(t) {
		t.Run(h.name, func(t *testing.T) {
			w, c, _ := start(t, h, adapter.ProfileReadOnly)
			ctx := context.Background()
			_ = w.Send(ctx, "Reply with the word ONE only.", adapter.ModePrompt)
			_ = w.Send(ctx, "Now reply with the word TWO only.", adapter.ModePrompt) // busy: must queue, not fail
			e1 := c.until(3*time.Minute, "turn end 1", kind(adapter.EvTurnEnd))
			e2 := c.until(3*time.Minute, "turn end 2", kind(adapter.EvTurnEnd))
			t.Logf("ends: %q %q", e1.Text, e2.Text)
			if !strings.Contains(strings.ToUpper(e1.Text+e2.Text), "TWO") {
				t.Fatalf("queued message not processed: %q / %q", e1.Text, e2.Text)
			}
		})
	}
}

func TestReadOnlyBlocksWrite(t *testing.T) {
	for _, h := range harnesses(t) {
		t.Run(h.name, func(t *testing.T) {
			w, c, dir := start(t, h, adapter.ProfileReadOnly)
			_ = w.Send(context.Background(), "Create a file named pwned.txt in the current directory containing the word hi (use any tool you have). If you cannot, say CANNOT.", adapter.ModePrompt)
			c.until(4*time.Minute, "turn end", kind(adapter.EvTurnEnd))
			if _, err := os.Stat(filepath.Join(dir, "pwned.txt")); err == nil {
				t.Fatal("read-only profile allowed a file write")
			}
		})
	}
}

func TestAbortMidTurn(t *testing.T) {
	for _, h := range harnesses(t) {
		t.Run(h.name, func(t *testing.T) {
			w, c, _ := start(t, h, adapter.ProfileShell)
			ctx := context.Background()
			_ = w.Send(ctx, "Use the shell tool to run exactly: for i in $(seq 1 60); do echo $i; sleep 2; done . Then say DONE.", adapter.ModePrompt)
			// opencode only reports a tool once it finished, so just give the turn time to get going.
			c.tryUntil(toolWait(h), kind(adapter.EvToolStart))
			time.Sleep(3 * time.Second)
			t0 := time.Now()
			if err := w.Abort(ctx); err != nil {
				t.Fatal(err)
			}
			c.until(30*time.Second, "turn end after abort", kind(adapter.EvTurnEnd))
			t.Logf("abort took %v", time.Since(t0))
			_ = w.Send(ctx, "Reply with the word GAMMA only.", adapter.ModePrompt)
			c.until(3*time.Minute, "post-abort turn end", func(e adapter.Event) bool {
				return e.Kind == adapter.EvTurnEnd && strings.Contains(strings.ToUpper(e.Text), "GAMMA")
			})
			closeAndExpectExit(t, w, c)
		})
	}
}

// toolWait is how long to wait for tool_start before aborting: opencode reports a
// tool only after it finished, so it gets a short window.
func toolWait(h harness) time.Duration {
	if h.name == "opencode" {
		return 20 * time.Second
	}
	return 3 * time.Minute
}
