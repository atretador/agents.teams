package opencode

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

func feed(t *testing.T, file string) ([]adapter.Event, *turnState) {
	t.Helper()
	w := &worker{em: adapterutil.NewEmitter()}
	st := &turnState{}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		w.handleLine(sc.Bytes(), st)
	}
	w.em.Finish("done")
	var evs []adapter.Event
	for e := range w.em.Events() {
		evs = append(evs, e)
	}
	return evs, st
}

func TestRunToolText(t *testing.T) {
	evs, st := feed(t, "testdata/run_tool_text.jsonl")
	if !strings.HasPrefix(st.lastText, "ALPHA") {
		t.Fatalf("lastText %q", st.lastText)
	}
	var sess, tools, usage int
	for _, e := range evs {
		switch e.Kind {
		case adapter.EvSession:
			sess++
			if !strings.HasPrefix(e.Session, "ses_") {
				t.Errorf("session %q", e.Session)
			}
		case adapter.EvToolStart:
			tools++
		case adapter.EvUsage:
			usage++
			if e.Usage.InputTokens == 0 {
				t.Error("zero usage")
			}
		}
	}
	if sess != 1 || tools != 2 || usage != 3 {
		t.Fatalf("sess=%d tools=%d usage=%d", sess, tools, usage)
	}
}

func TestPermissionsAndConfig(t *testing.T) {
	ro := PermissionFor(adapter.ProfileReadOnly)
	if ro["edit"] != "deny" || ro["webfetch"] != "deny" {
		t.Errorf("read-only %v", ro)
	}
	if PermissionFor(adapter.ProfileShell)["edit"] != "deny" {
		t.Error("shell can edit")
	}
	if PermissionFor(adapter.ProfileReadWeb)["webfetch"] != "allow" {
		t.Error("read-web lacks webfetch")
	}
	var cfg map[string]any
	c := Config(adapter.Spec{Profile: adapter.ProfileReadOnly, AgentID: "oc-1", MCPCommand: []string{"/bin/at", "mcp"}}, "/tmp/i.md", nil)
	if err := json.Unmarshal([]byte(c), &cfg); err != nil {
		t.Fatal(err)
	}
	mcp := cfg["mcp"].(map[string]any)["agents-teams"].(map[string]any)
	if mcp["type"] != "local" || cfg["instructions"] == nil {
		t.Errorf("cfg %s", c)
	}
}
