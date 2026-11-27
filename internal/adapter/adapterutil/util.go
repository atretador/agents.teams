// Package adapterutil holds the plumbing shared by the harness adapters:
// process-group handling, the event channel with its exit-once semantics, env
// merging and string helpers.
package adapterutil

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
)

// Env returns os.Environ() overlaid with extra (extra wins).
func Env(extra map[string]string) []string {
	base := os.Environ()
	if len(extra) == 0 {
		return base
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := extra[k]; ok {
			continue
		}
		out = append(out, kv)
	}
	for _, k := range keys {
		out = append(out, k+"="+extra[k])
	}
	return out
}

// SetEnv replaces/sets a single variable in an env slice.
func SetEnv(env []string, k, v string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, k+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, k+"="+v)
}

// Truncate shortens s to at most n runes (adding an ellipsis) and collapses newlines.
func Truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// Detail is the standard ~300 char summary used for tool events.
func Detail(s string) string { return Truncate(s, 300) }

// Setpgid configures cmd to run in its own process group so the whole tree can be killed.
func Setpgid(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// KillGroup terminates the process group led by pid: SIGTERM, then SIGKILL after grace.
func KillGroup(pid int, grace time.Duration) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.AfterFunc(grace, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
}

// KillGroupNow sends SIGKILL to the process group.
func KillGroupNow(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// ReadLines calls fn for every LF-delimited record (any length) until EOF.
func ReadLines(r io.Reader, fn func(line []byte)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = []byte(strings.TrimRight(string(line), "\r\n"))
			if len(line) > 0 {
				fn(line)
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// Emitter owns the events channel. Emit is safe for concurrent use and never
// panics after Finish; Finish emits exactly one EvExit and closes the channel.
type Emitter struct {
	ch       chan adapter.Event
	done     chan struct{}
	mu       sync.Mutex
	finished bool
	doneOnce sync.Once
}

func NewEmitter() *Emitter {
	return &Emitter{ch: make(chan adapter.Event, 1024), done: make(chan struct{})}
}

func (e *Emitter) Events() <-chan adapter.Event { return e.ch }

// Done is closed when Finish starts.
func (e *Emitter) Done() <-chan struct{} { return e.done }

// Emit delivers ev, blocking while the consumer is slow, unless Finish began.
func (e *Emitter) Emit(ev adapter.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.finished {
		return
	}
	select {
	case e.ch <- ev:
	case <-e.done:
		select {
		case e.ch <- ev:
		default:
		}
	}
}

// Finish emits EvExit(reason) once and closes the channel.
func (e *Emitter) Finish(reason string) {
	e.doneOnce.Do(func() { close(e.done) })
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.finished {
		return
	}
	e.finished = true
	select {
	case e.ch <- adapter.Event{Kind: adapter.EvExit, Text: reason}:
	case <-time.After(3 * time.Second):
	}
	close(e.ch)
}

// Closing marks the emitter as shutting down (unblocks pending Emit calls) without exiting.
func (e *Emitter) Closing() { e.doneOnce.Do(func() { close(e.done) }) }

// Profile helpers.

// AllowsWeb reports whether the profile may use web tools.
func AllowsWeb(p adapter.Profile) bool {
	return p == adapter.ProfileReadWeb || p == adapter.ProfileEditWorktree || p == adapter.ProfileFull
}

// AllowsShell reports whether the profile may run shell commands.
func AllowsShell(p adapter.Profile) bool {
	return p == adapter.ProfileShell || p == adapter.ProfileEditWorktree || p == adapter.ProfileFull
}

// AllowsEdit reports whether the profile may edit files.
func AllowsEdit(p adapter.Profile) bool {
	return p == adapter.ProfileEditWorktree || p == adapter.ProfileFull
}

// SpecEnv builds the child environment: os.Environ() + AT_AGENT_ID + PWD=Cwd + Spec.Env.
func SpecEnv(spec adapter.Spec) []string {
	m := map[string]string{}
	if spec.AgentID != "" {
		m["AT_AGENT_ID"] = spec.AgentID
	}
	if spec.Cwd != "" {
		m["PWD"] = spec.Cwd // some harnesses read $PWD rather than the process cwd
	}
	for k, v := range spec.Env {
		m[k] = v
	}
	return Env(m)
}

// Tail keeps the last N bytes written to it (for stderr diagnostics).
type Tail struct {
	mu  sync.Mutex
	buf []byte
	N   int
}

func (t *Tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if t.N == 0 {
		t.N = 2048
	}
	if len(t.buf) > t.N {
		t.buf = t.buf[len(t.buf)-t.N:]
	}
	return len(p), nil
}

func (t *Tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}
