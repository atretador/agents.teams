package codex

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

func feed(t *testing.T, file string) ([]adapter.Event, *turnState, *worker) {
	t.Helper()
	w := &worker{em: adapterutil.NewEmitter()}
	st := newTurnState()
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
	return evs, st, w
}

func kinds(evs []adapter.Event, k adapter.EventKind) []adapter.Event {
	var out []adapter.Event
	for _, e := range evs {
		if e.Kind == k {
			out = append(out, e)
		}
	}
	return out
}

func TestToolText(t *testing.T) {
	evs, st, w := feed(t, "testdata/tool_text.jsonl")
	if !strings.Contains(st.lastText, "hello") || st.errText != "" {
		t.Fatalf("lastText %q err %q", st.lastText, st.errText)
	}
	if s := kinds(evs, adapter.EvSession); len(s) != 1 || s[0].Session != w.thread || w.thread == "" {
		t.Fatalf("session %v thread %q", s, w.thread)
	}
	starts, ends := kinds(evs, adapter.EvToolStart), kinds(evs, adapter.EvToolEnd)
	if len(starts) != 1 || len(ends) != 1 || starts[0].Tool != "shell" || !strings.Contains(starts[0].Detail, "cat a.txt") {
		t.Fatalf("starts %v ends %v", starts, ends)
	}
	if ends[0].IsError || !strings.Contains(ends[0].Detail, "hello") {
		t.Fatalf("end %+v", ends[0])
	}
	if u := kinds(evs, adapter.EvUsage); len(u) != 1 || u[0].Usage.InputTokens == 0 || u[0].Usage.OutputTokens == 0 {
		t.Fatalf("usage %v", u)
	}
	if len(kinds(evs, adapter.EvText)) != 2 {
		t.Fatal("want both agent messages as text")
	}
}

func TestMCPAndWebSearch(t *testing.T) {
	evs, _, _ := feed(t, "testdata/mcp_web.jsonl")
	ends := kinds(evs, adapter.EvToolEnd)
	if len(ends) != 2 || ends[0].Tool != "mcp__agents-teams__at_status" || ends[1].Tool != "web_search" {
		t.Fatalf("ends %+v", ends)
	}
	if !strings.Contains(ends[0].Detail, "not reachable") || ends[1].Detail != "golang release notes" {
		t.Fatalf("details %q / %q", ends[0].Detail, ends[1].Detail)
	}
}

func TestModelError(t *testing.T) {
	evs, st, _ := feed(t, "testdata/model_error.jsonl")
	if !strings.Contains(st.errText, "not supported") {
		t.Fatalf("errText %q", st.errText)
	}
	if len(kinds(evs, adapter.EvError)) != 2 { // the metadata warning item + the error
		t.Fatalf("errors %v", kinds(evs, adapter.EvError))
	}
}

func TestArgs(t *testing.T) {
	spec := adapter.Spec{AgentID: "codex-1", Model: "gpt-x", Thinking: "high", Profile: adapter.ProfileReadOnly,
		SystemAppend: "Be \"brief\".\n<ok>", MCPCommand: []string{"/bin/at", "mcp"}}
	a := Args(spec, "", "-hi")
	if a[0] != "exec" || a[1] == "resume" || a[len(a)-2] != "--" || a[len(a)-1] != "-hi" {
		t.Fatalf("args %q", a)
	}
	for _, want := range []string{`sandbox_mode="read-only"`, `web_search="disabled"`, `approval_policy="never"`,
		`model_reasoning_effort="high"`, `developer_instructions="Be \"brief\".\n<ok>"`,
		`mcp_servers.agents-teams.command="/bin/at"`, `mcp_servers.agents-teams.args=["mcp"]`,
		`mcp_servers.agents-teams.env={"AT_AGENT_ID"="codex-1","AT_HARNESS"="codex"}`,
		`mcp_servers.agents-teams.default_tools_approval_mode="approve"`} {
		if !slices.Contains(a, want) {
			t.Errorf("missing %s in %q", want, a)
		}
	}
	r := Args(spec, "tid", "next")
	if r[1] != "resume" || r[len(r)-2] != "tid" || r[len(r)-1] != "next" {
		t.Fatalf("resume args %q", r)
	}
	ew := Overrides(adapter.Spec{Profile: adapter.ProfileEditWorktree})
	if !slices.Contains(ew, `sandbox_mode="workspace-write"`) || !slices.Contains(ew, "sandbox_workspace_write.network_access=true") || !slices.Contains(ew, `web_search="live"`) {
		t.Errorf("edit-worktree %q", ew)
	}
	if !slices.Contains(Overrides(adapter.Spec{Profile: adapter.ProfileReadWeb}), `web_search="live"`) {
		t.Error("read-web without web search")
	}
	if !slices.Contains(Overrides(adapter.Spec{Profile: adapter.ProfileFull}), `sandbox_mode="danger-full-access"`) {
		t.Error("full not unsandboxed")
	}
}
