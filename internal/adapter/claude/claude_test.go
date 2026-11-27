package claude

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func feed(t *testing.T, file string, busy bool) []adapter.Event {
	t.Helper()
	w := &worker{em: adapterutil.NewEmitter(), tools: map[string]string{}, cmd: &exec.Cmd{},
		stdin: nopCloser{io.Discard}, exited: make(chan struct{}), busy: busy}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		w.handleLine(sc.Bytes())
	}
	w.em.Finish("done")
	var evs []adapter.Event
	for e := range w.em.Events() {
		evs = append(evs, e)
	}
	return evs
}

func kinds(evs []adapter.Event) string {
	var s []string
	for _, e := range evs {
		s = append(s, string(e.Kind))
	}
	return strings.Join(s, ",")
}

func TestTwoTurns(t *testing.T) {
	evs := feed(t, "testdata/two_turns.jsonl", true)
	// turn 1 was started by Send (busy=true); turn 2's init arrives while idle (after result) -> turn_start.
	want := "session,text,usage,turn_end,turn_start,text,usage,turn_end,exit"
	if got := kinds(evs); got != want {
		t.Fatalf("kinds = %s\nwant    %s", got, want)
	}
	if evs[3].Text != "ALPHA" || evs[7].Text != "ALPHA" {
		t.Errorf("turn texts %q %q", evs[3].Text, evs[7].Text)
	}
	if evs[0].Session == "" {
		t.Error("no session")
	}
	if u := evs[6].Usage; u.OutputTokens != 14 || u.InputTokens < 11000 || u.CostUSD <= 0 {
		t.Errorf("cumulative usage %+v", u)
	}
}

func TestInterruptAndMergedSteer(t *testing.T) {
	evs := feed(t, "testdata/interrupt.jsonl", true)
	var ends []adapter.Event
	var tools int
	for _, e := range evs {
		if e.Kind == adapter.EvTurnEnd {
			ends = append(ends, e)
		}
		if e.Kind == adapter.EvToolStart {
			tools++
			if !strings.Contains(e.Detail, "sleep 5") || e.Tool != "Bash" {
				t.Errorf("tool start %+v", e)
			}
		}
	}
	if len(ends) != 2 || ends[1].Text != "BETA" || tools != 1 {
		t.Fatalf("ends=%+v tools=%d kinds=%s", ends, tools, kinds(evs))
	}
	evs = feed(t, "testdata/merged_steer.jsonl", true)
	var n int
	for _, e := range evs {
		if e.Kind == adapter.EvTurnEnd {
			n++
			if !strings.Contains(e.Text, "BETA") {
				t.Errorf("merged result %q", e.Text)
			}
		}
	}
	if n != 1 {
		t.Fatalf("want 1 turn_end for merged steer, got %d", n)
	}
}

func TestArgsProfiles(t *testing.T) {
	ro := strings.Join(Args(adapter.Spec{Profile: adapter.ProfileReadOnly}), " ")
	for _, want := range []string{"--tools Read,Grep,Glob ", "--permission-mode dontAsk", "--strict-mcp-config", "--allowedTools Read,Grep,Glob"} {
		if !strings.Contains(ro, want) {
			t.Errorf("read-only missing %q: %s", want, ro)
		}
	}
	if strings.Contains(ro, "Bash") || strings.Contains(ro, "bypass") || strings.Contains(ro, "Write") {
		t.Errorf("read-only leaks: %s", ro)
	}
	full := strings.Join(Args(adapter.Spec{Profile: adapter.ProfileFull, MCPCommand: []string{"/bin/at", "mcp"}, AgentID: "claude-1", Model: "haiku", ResumeSession: "sid"}), " ")
	for _, want := range []string{"acceptEdits", "mcp__agents-teams__*", `"command":"/bin/at"`, "--model haiku", "--resume sid", "Bash"} {
		if !strings.Contains(full, want) {
			t.Errorf("full missing %q: %s", want, full)
		}
	}
	if strings.Contains(full, "bypassPermissions") || strings.Contains(full, "dangerously") {
		t.Error("bypass used")
	}
}
