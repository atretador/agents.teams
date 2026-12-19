package pi

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

func feed(t *testing.T, file string) (*worker, []adapter.Event) {
	t.Helper()
	w := &worker{em: adapterutil.NewEmitter(), questions: map[string]string{}, tools: map[string]string{}, cmd: &exec.Cmd{}}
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
	return w, evs
}

func kinds(evs []adapter.Event) string {
	var s []string
	for _, e := range evs {
		s = append(s, string(e.Kind))
	}
	return strings.Join(s, ",")
}

func TestToolAndUI(t *testing.T) {
	w, evs := feed(t, "testdata/tool_and_ui.jsonl")
	want := "session,turn_start,tool_start,tool_end,question,text,usage,turn_end,exit"
	if got := kinds(evs); got != want {
		t.Fatalf("kinds = %s, want %s", got, want)
	}
	if evs[0].Session != "abc123" {
		t.Errorf("session %q", evs[0].Session)
	}
	if evs[2].Tool != "bash" || evs[2].Detail != "ls -la" {
		t.Errorf("tool start %+v", evs[2])
	}
	if evs[3].Detail != "total 48 foo" {
		t.Errorf("tool end detail %q", evs[3].Detail)
	}
	if q := evs[4]; q.QuestionID != "u1" || len(q.Options) != 2 || q.Text != "Allow?" {
		t.Errorf("question %+v", q)
	}
	te := evs[7]
	if te.Text != "ALPHA" || te.IsError {
		t.Errorf("turn end %+v", te)
	}
	if u := evs[6].Usage; u.InputTokens != 15 || u.OutputTokens != 2 || u.CostUSD != 0.01 {
		t.Errorf("usage %+v", u)
	}
	if w.questions["u1"] != "select" {
		t.Errorf("question not recorded")
	}
}

func TestModelError(t *testing.T) {
	_, evs := feed(t, "testdata/model_error.jsonl")
	var gotErr, gotEnd bool
	for _, e := range evs {
		if e.Kind == adapter.EvError && strings.Contains(e.Text, "401") {
			gotErr = true
		}
		if e.Kind == adapter.EvTurnEnd && e.IsError && strings.Contains(e.Text, "401") {
			gotEnd = true
			if adapter.ProviderErrorKind(e.Err) != adapter.ProviderAuth {
				t.Errorf("Err %q should read as a refused key", e.Err)
			}
		}
	}
	if !gotErr || !gotEnd {
		t.Fatalf("error=%v turnEndErr=%v events=%s", gotErr, gotEnd, kinds(evs))
	}
}

func TestArgs(t *testing.T) {
	a := strings.Join(Args(adapter.Spec{Model: "p/m", Profile: adapter.ProfileReadOnly, SystemAppend: "S", ResumeSession: "r1", PiExtension: "/x.ts", Thinking: "xhigh"}), " ")
	for _, want := range []string{"--mode rpc", "--model p/m", "--thinking xhigh", "--append-system-prompt S", "--session r1", "-e /x.ts", "read,grep,find,ls,at_guide"} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	if strings.Contains(a, "bash") || strings.Contains(a, "write") {
		t.Errorf("read-only args leak tools: %s", a)
	}
	if !strings.Contains(strings.Join(Args(adapter.Spec{Profile: adapter.ProfileShell}), " "), "ls,bash") {
		t.Error("shell lacks bash")
	}
	if strings.Contains(strings.Join(Args(adapter.Spec{Profile: adapter.ProfileShell}), " "), "edit") {
		t.Error("shell has edit")
	}
}

func TestFollowUpBoundary(t *testing.T) {
	w := &worker{em: adapterutil.NewEmitter(), questions: map[string]string{}, tools: map[string]string{}, cmd: &exec.Cmd{}, busy: true,
		followUps: []string{"two"}}
	lines := []string{
		`{"type":"agent_start"}`,
		`{"type":"message_start","message":{"role":"user","content":[{"type":"text","text":"one"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"ONE"}],"stopReason":"stop","usage":{}}}`,
		`{"type":"message_start","message":{"role":"user","content":[{"type":"text","text":"two"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"TWO"}],"stopReason":"stop","usage":{}}}`,
		`{"type":"agent_end","messages":[]}`,
	}
	for _, l := range lines {
		w.handleLine([]byte(l))
	}
	w.em.Finish("x")
	var ends []string
	for e := range w.em.Events() {
		if e.Kind == adapter.EvTurnEnd {
			ends = append(ends, e.Text)
		}
	}
	if strings.Join(ends, ",") != "ONE,TWO" {
		t.Fatalf("ends %v", ends)
	}
}

func TestArgsIsolation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := strings.Join(Args(adapter.Spec{Cwd: dir, Skills: []string{"/s/one", "/s/two"}, PiExtension: "/x.ts"}), " ")
	for _, want := range []string{"--no-skills", "--no-prompt-templates", "--no-extensions", "--no-context-files",
		"--skill /s/one", "--skill /s/two", "--append-system-prompt " + filepath.Join(dir, "AGENTS.md"), "-e /x.ts"} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	if strings.Contains(strings.Join(Args(adapter.Spec{Cwd: t.TempDir()}), " "), "--append-system-prompt") {
		t.Error("context file added without one in the project")
	}
}
