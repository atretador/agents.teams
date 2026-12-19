// Package codex drives OpenAI Codex CLI workers with one `codex exec` process per
// turn, all turns sharing one Codex thread:
//
//	codex exec --json --skip-git-repo-check [-m model] -c ... -- <message>
//	codex exec resume --json --skip-git-repo-check [-m model] -c ... -- <thread-id> <message>
//
// Verified behaviour (codex-cli 0.177.x):
//   - stdout is JSONL: thread.started{thread_id}, turn.started, item.started /
//     item.completed{item:{type: agent_message | command_execution | mcp_tool_call |
//     web_search | file_change | reasoning | todo_list | error}}, then turn.completed
//     {usage} or turn.failed{error} (plus a top-level error event).
//   - turn.completed usage is cumulative for the thread, also across `resume`.
//   - `-c key=value` overrides (TOML values) apply to `exec resume` too, which has no
//     --sandbox flag, so every setting goes through -c.
//   - developer_instructions carries SystemAppend.
//   - With approval_policy="never", MCP tool calls are rejected unless the server
//     sets default_tools_approval_mode="approve", so the agents-teams server does.
//   - stdin is read when it is not a terminal; it stays nil (= /dev/null) here.
//
// Consequences, as for opencode: there is no mid-turn steering, so ModeSteer on a
// busy worker is queued at the FRONT (next turn); Abort kills the run's process
// group and the thread survives; nothing ever asks a question (approval_policy
// "never"), so Answer returns an error.
//
// Profiles (approval_policy is always "never": anything the sandbox does not allow
// fails instead of waiting for a human):
//
//	read-only     sandbox read-only,           web search off
//	read-web      sandbox read-only,           web search live
//	shell         sandbox workspace-write,     network on, web search off
//	edit-worktree sandbox workspace-write,     network on, web search live
//	full          sandbox danger-full-access,  web search live
//
// Codex has no switch that allows the shell but not file edits, so `shell` can
// write inside the workspace (as opencode's shell profile can through bash); the
// role guidance is what keeps a tester from editing source.
//
// The user's ~/.codex/config.toml is still loaded (model providers, auth), so
// MCP servers configured there start too; under approval "never" their tools are
// refused unless the user approved them in that config.
package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

// Adapter implements adapter.Adapter for Codex.
type Adapter struct {
	// Bin is the codex executable (default "codex").
	Bin string
}

// New returns the codex adapter.
func New() adapter.Adapter { return &Adapter{Bin: "codex"} }

func (a *Adapter) Harness() string { return "codex" }

func (a *Adapter) bin() string {
	if a.Bin == "" {
		return "codex"
	}
	return a.Bin
}

// tomlStr encodes s as a TOML basic string (JSON string escapes are valid TOML
// as long as HTML escaping is off).
func tomlStr(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimRight(b.String(), "\n")
}

func tomlArr(ss []string) string {
	parts := make([]string, len(ss))
	for i, s := range ss {
		parts[i] = tomlStr(s)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func tomlTable(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = tomlStr(k) + "=" + tomlStr(m[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// Overrides builds the -c key=value settings for a spec (exported for tests).
func Overrides(spec adapter.Spec) []string {
	sandbox, web, network := "read-only", "disabled", false
	switch spec.Profile {
	case adapter.ProfileReadWeb:
		web = "live"
	case adapter.ProfileShell:
		sandbox, network = "workspace-write", true
	case adapter.ProfileEditWorktree:
		sandbox, web, network = "workspace-write", "live", true
	case adapter.ProfileFull:
		sandbox, web = "danger-full-access", "live"
	}
	out := []string{
		`approval_policy="never"`,
		"sandbox_mode=" + tomlStr(sandbox),
		"web_search=" + tomlStr(web),
	}
	if network {
		out = append(out, "sandbox_workspace_write.network_access=true")
	}
	if spec.Thinking != "" {
		out = append(out, "model_reasoning_effort="+tomlStr(spec.Thinking))
	}
	if spec.SystemAppend != "" {
		out = append(out, "developer_instructions="+tomlStr(spec.SystemAppend))
	}
	if len(spec.MCPCommand) > 0 {
		const p = "mcp_servers.agents-teams."
		env := map[string]string{"AT_HARNESS": "codex"}
		if spec.AgentID != "" {
			env["AT_AGENT_ID"] = spec.AgentID
		}
		for k, v := range spec.Env {
			env[k] = v
		}
		out = append(out,
			p+"command="+tomlStr(spec.MCPCommand[0]),
			p+"args="+tomlArr(spec.MCPCommand[1:]),
			p+"env="+tomlTable(env),
			p+`default_tools_approval_mode="approve"`,
		)
	}
	return out
}

// Args builds the command line for one turn (exported for tests).
func Args(spec adapter.Spec, thread, text string) []string {
	args := []string{"exec"}
	if thread != "" {
		args = append(args, "resume")
	}
	args = append(args, "--json", "--skip-git-repo-check")
	if spec.Model != "" {
		args = append(args, "-m", spec.Model)
	}
	for _, o := range Overrides(spec) {
		args = append(args, "-c", o)
	}
	args = append(args, "--")
	if thread != "" {
		args = append(args, thread)
	}
	return append(args, text)
}

type worker struct {
	a    *Adapter
	spec adapter.Spec
	em   *adapterutil.Emitter

	mu       sync.Mutex
	thread   string
	running  bool
	cmd      *exec.Cmd
	aborting bool
	closed   bool
	queue    []string
	usage    adapter.Usage
	finished bool
}

func (a *Adapter) Start(ctx context.Context, spec adapter.Spec) (adapter.Worker, error) {
	if _, err := exec.LookPath(a.bin()); err != nil {
		return nil, fmt.Errorf("codex: %w", err)
	}
	w := &worker{a: a, spec: spec, em: adapterutil.NewEmitter(), thread: spec.ResumeSession}
	if w.thread != "" {
		w.em.Emit(adapter.Event{Kind: adapter.EvSession, Session: w.thread})
	}
	return w, nil
}

func (w *worker) Events() <-chan adapter.Event { return w.em.Events() }

func (w *worker) Send(ctx context.Context, text string, mode adapter.Mode) error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return errors.New("codex: worker closed")
	}
	if w.running {
		if mode == adapter.ModeSteer {
			w.queue = append([]string{text}, w.queue...)
		} else {
			w.queue = append(w.queue, text)
		}
		w.mu.Unlock()
		return nil
	}
	w.running = true
	w.mu.Unlock()
	go w.turnLoop(text)
	return nil
}

func (w *worker) Answer(ctx context.Context, questionID, text string) error {
	return errors.New("codex: adapter never raises questions (approval policy is never)")
}

func (w *worker) Abort(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running && w.cmd != nil && w.cmd.Process != nil {
		w.aborting = true
		adapterutil.KillGroup(w.cmd.Process.Pid, 2*time.Second)
	}
	return nil
}

func (w *worker) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.queue = nil
	idle := !w.running
	if w.cmd != nil && w.cmd.Process != nil && w.running {
		adapterutil.KillGroup(w.cmd.Process.Pid, 2*time.Second)
	}
	w.mu.Unlock()
	w.em.Closing()
	if idle {
		w.finish("closed")
	}
	return nil
}

func (w *worker) finish(reason string) {
	w.mu.Lock()
	if w.finished {
		w.mu.Unlock()
		return
	}
	w.finished = true
	w.mu.Unlock()
	w.em.Finish(reason)
}

// turnLoop runs the given message, then drains the queue.
func (w *worker) turnLoop(text string) {
	for {
		w.runTurn(text)
		w.mu.Lock()
		if w.closed {
			w.running = false
			w.mu.Unlock()
			w.finish("closed")
			return
		}
		if len(w.queue) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		text, w.queue = w.queue[0], w.queue[1:]
		w.mu.Unlock()
	}
}

func (w *worker) runTurn(text string) {
	w.em.Emit(adapter.Event{Kind: adapter.EvTurnStart})
	w.mu.Lock()
	thread := w.thread
	w.mu.Unlock()
	cmd := exec.Command(w.a.bin(), Args(w.spec, thread, text)...)
	cmd.Dir = w.spec.Cwd
	cmd.Env = adapterutil.SpecEnv(w.spec)
	adapterutil.Setpgid(cmd) // stdin stays nil = /dev/null: codex reads piped stdin
	stderr := &adapterutil.Tail{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: "codex: start: " + err.Error()})
		w.em.Emit(adapter.Event{Kind: adapter.EvTurnEnd, Text: err.Error(), IsError: true, Err: err.Error()})
		return
	}
	w.mu.Lock()
	w.cmd = cmd
	w.aborting = false
	closed := w.closed
	w.mu.Unlock()
	if closed { // Close raced with the start
		adapterutil.KillGroupNow(cmd.Process.Pid)
	}

	st := newTurnState()
	_ = adapterutil.ReadLines(stdout, func(l []byte) { w.handleLine(l, st) })
	waitErr := cmd.Wait()
	w.mu.Lock()
	aborted := w.aborting || w.closed
	w.cmd = nil
	w.aborting = false
	usage := w.usage
	w.mu.Unlock()

	w.em.Emit(adapter.Event{Kind: adapter.EvUsage, Usage: usage})
	te := adapter.Event{Kind: adapter.EvTurnEnd, Text: st.lastText}
	if !aborted {
		switch {
		case st.errText != "":
			te.IsError, te.Err = true, st.errText
			if te.Text == "" {
				te.Text = st.errText
			}
		case waitErr != nil && st.lastText == "":
			te.IsError = true
			te.Text = "codex exec failed: " + waitErr.Error()
			if t := stderr.String(); t != "" {
				te.Text += " (" + adapterutil.Truncate(t, 300) + ")"
			}
			te.Err = te.Text
		}
	}
	w.em.Emit(te)
}

type turnState struct {
	lastText string
	errText  string
	started  map[string]bool // item ids that already got an EvToolStart
}

func newTurnState() *turnState { return &turnState{started: map[string]bool{}} }

type cxItem struct {
	ID               string          `json:"id"`
	Type             string          `json:"type"`
	Text             string          `json:"text"`
	Message          string          `json:"message"`
	Command          string          `json:"command"`
	AggregatedOutput string          `json:"aggregated_output"`
	ExitCode         *int            `json:"exit_code"`
	Status           string          `json:"status"`
	Server           string          `json:"server"`
	Tool             string          `json:"tool"`
	Arguments        json.RawMessage `json:"arguments"`
	Result           *struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Query   string `json:"query"`
	Changes []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
}

type cxEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Item     cxItem `json:"item"`
	Error    struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
}

// toolName is how an item shows up in transcripts; "" means it is not a tool.
func toolName(it *cxItem) string {
	switch it.Type {
	case "command_execution":
		return "shell"
	case "mcp_tool_call":
		if it.Server != "" {
			return "mcp__" + it.Server + "__" + it.Tool
		}
		return it.Tool
	case "web_search":
		return "web_search"
	case "file_change":
		return "edit"
	}
	return ""
}

func startDetail(it *cxItem) string {
	switch it.Type {
	case "command_execution":
		return adapterutil.Detail(it.Command)
	case "mcp_tool_call":
		return adapterutil.Detail(string(it.Arguments))
	case "web_search":
		return adapterutil.Detail(it.Query)
	case "file_change":
		var ps []string
		for _, c := range it.Changes {
			ps = append(ps, c.Kind+" "+c.Path)
		}
		return adapterutil.Detail(strings.Join(ps, ", "))
	}
	return ""
}

func endDetail(it *cxItem) (string, bool) {
	isErr := it.Status == "failed" || it.Status == "declined"
	switch it.Type {
	case "command_execution":
		if it.ExitCode != nil && *it.ExitCode != 0 {
			isErr = true
		}
		return adapterutil.Detail(it.AggregatedOutput), isErr
	case "mcp_tool_call":
		if it.Error != nil && it.Error.Message != "" {
			return adapterutil.Detail(it.Error.Message), true
		}
		var s string
		if it.Result != nil {
			for _, c := range it.Result.Content {
				s += c.Text
			}
		}
		return adapterutil.Detail(s), isErr
	case "web_search":
		return adapterutil.Detail(it.Query), isErr
	case "file_change":
		return startDetail(it), isErr
	}
	return "", isErr
}

func (w *worker) handleLine(line []byte, st *turnState) {
	var ev cxEvent
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "thread.started":
		if ev.ThreadID == "" {
			return
		}
		w.mu.Lock()
		changed := w.thread != ev.ThreadID
		w.thread = ev.ThreadID
		w.mu.Unlock()
		if changed {
			w.em.Emit(adapter.Event{Kind: adapter.EvSession, Session: ev.ThreadID})
		}
	case "item.started":
		it := &ev.Item
		if name := toolName(it); name != "" {
			st.started[it.ID] = true
			w.em.Emit(adapter.Event{Kind: adapter.EvToolStart, Tool: name, Detail: startDetail(it)})
		}
	case "item.completed":
		it := &ev.Item
		switch it.Type {
		case "agent_message":
			if strings.TrimSpace(it.Text) != "" {
				st.lastText = it.Text
				w.em.Emit(adapter.Event{Kind: adapter.EvText, Text: it.Text})
			}
		case "error": // a warning; the turn goes on
			if it.Message != "" {
				w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: it.Message})
			}
		default:
			name := toolName(it)
			if name == "" {
				return
			}
			if !st.started[it.ID] { // e.g. file_change is only reported once done
				w.em.Emit(adapter.Event{Kind: adapter.EvToolStart, Tool: name, Detail: startDetail(it)})
			}
			delete(st.started, it.ID)
			d, isErr := endDetail(it)
			w.em.Emit(adapter.Event{Kind: adapter.EvToolEnd, Tool: name, Detail: d, IsError: isErr})
		}
	case "turn.completed":
		w.mu.Lock()
		w.usage.InputTokens = ev.Usage.InputTokens // cumulative for the thread; includes cached input
		w.usage.OutputTokens = ev.Usage.OutputTokens
		u := w.usage
		w.mu.Unlock()
		w.em.Emit(adapter.Event{Kind: adapter.EvUsage, Usage: u})
	case "turn.failed":
		if ev.Error.Message != "" {
			st.errText = ev.Error.Message
		} else if st.errText == "" {
			st.errText = "turn failed"
		}
	case "error":
		if ev.Message != "" {
			st.errText = ev.Message
			w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: ev.Message})
		}
	}
}

// Available reports whether the codex binary is on PATH.
func (a *Adapter) Available() bool {
	_, err := exec.LookPath(a.bin())
	return err == nil
}
