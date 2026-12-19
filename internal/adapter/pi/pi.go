// Package pi drives `pi --mode rpc` (pi-coding-agent) as a broker worker.
//
// Protocol: JSON lines on stdin (prompt / steer / follow_up / abort / get_state /
// extension_ui_response) and JSON lines on stdout (responses, agent events,
// extension_ui_request).
//
// Profiles are enforced with `--tools <allowlist>`. In pi the allowlist applies
// to built-in, extension AND custom tools, so when an extension is loaded the
// broker's at_* tool names (ExtensionTools) are appended to the allowlist.
// (The denylist `--exclude-tools` was rejected: pi's default active set is only
// read,bash,edit,write, so a denylist could not enable grep/find/ls for
// read-only workers.) Names in the allowlist that nothing registers are ignored
// by pi.
//
//	read-only / read-web : read, grep, find, ls   (pi has no built-in web tools; an
//	                       extension that provides them must be added to the list)
//	shell                : read, grep, find, ls, bash
//	edit-worktree / full : read, grep, find, ls, bash, edit, write
//
// Steer maps to RPC `steer`, follow-up to `follow_up`; ModePrompt on a busy
// worker becomes `follow_up`. EvTurnStart is emitted on pi's agent_start and
// EvTurnEnd on agent_end. Follow-ups that pi delivers inside the same agent run
// get their own turn_end/turn_start pair when their user message is delivered
// (matched by text), so every prompt or follow-up yields one turn_end with that
// turn's final assistant text. A steer does not split the turn.
package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

// ExtensionTools are the broker tool names the pi extension registers; they are
// added to the --tools allowlist when Spec.PiExtension is set.
var ExtensionTools = []string{
	"at_guide", "at_status", "at_delegate", "at_send", "at_inbox", "at_wait",
	"at_ask", "at_answer", "at_task_create", "at_task_update", "at_task_comment",
	"at_task_claim", "at_task_get", "at_post", "at_lease_acquire", "at_lease_renew",
	"at_lease_release", "at_lease_status", "at_abort", "at_close", "at_transcript",
}

// Adapter implements adapter.Adapter for pi.
type Adapter struct {
	// Bin is the pi executable (default "pi").
	Bin string
}

// New returns the pi adapter.
func New() adapter.Adapter { return &Adapter{Bin: "pi"} }

func (a *Adapter) Harness() string { return "pi" }

// ToolsFor returns the --tools allowlist for a profile.
func ToolsFor(p adapter.Profile, withExt bool) []string {
	tools := []string{"read", "grep", "find", "ls"}
	if adapterutil.AllowsShell(p) {
		tools = append(tools, "bash")
	}
	if adapterutil.AllowsEdit(p) {
		tools = append(tools, "edit", "write")
	}
	if withExt {
		tools = append(tools, ExtensionTools...)
	}
	return tools
}

// Args builds the command line (exported for tests).
func Args(spec adapter.Spec) []string {
	args := []string{"--mode", "rpc",
		// A worker sees only what the broker gives it: no skills, prompt templates, extensions or
		// AGENTS.md/CLAUDE.md discovered from ~/.pi, ~/.agents or parent directories.
		"--no-skills", "--no-prompt-templates", "--no-extensions", "--no-context-files"}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Thinking != "" {
		args = append(args, "--thinking", spec.Thinking)
	}
	for _, s := range spec.Skills {
		args = append(args, "--skill", expandHome(s))
	}
	if f := projectContextFile(spec.Cwd); f != "" {
		args = append(args, "--append-system-prompt", f) // pi reads a path's contents
	}
	if spec.SystemAppend != "" {
		args = append(args, "--append-system-prompt", spec.SystemAppend)
	}
	args = append(args, "--tools", strings.Join(ToolsFor(spec.Profile, spec.PiExtension != ""), ","))
	if spec.PiExtension != "" {
		args = append(args, "-e", spec.PiExtension)
	}
	if spec.ResumeSession != "" {
		args = append(args, "--session", spec.ResumeSession)
	}
	return args
}

// projectContextFile returns AGENTS.md (else CLAUDE.md) directly inside the project directory, or "".
func projectContextFile(cwd string) string {
	if cwd == "" {
		return ""
	}
	for _, n := range []string{"AGENTS.md", "CLAUDE.md"} {
		p := filepath.Join(cwd, n)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

type worker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	em     *adapterutil.Emitter
	stderr *adapterutil.Tail

	wmu sync.Mutex // serialises stdin writes

	mu        sync.Mutex
	busy      bool
	session   string
	lastText  string
	lastErr   string
	usage     adapter.Usage
	questions map[string]string // question id -> ui method
	tools     map[string]string // toolCallId -> tool name
	followUps []string          // texts sent as follow_up, not yet delivered
	userSeen  int               // user messages seen in the current agent run

	closeOnce sync.Once
	exited    chan struct{}
}

func (a *Adapter) Start(ctx context.Context, spec adapter.Spec) (adapter.Worker, error) {
	bin := a.Bin
	if bin == "" {
		bin = "pi"
	}
	cmd := exec.Command(bin, Args(spec)...)
	cmd.Dir = spec.Cwd
	cmd.Env = adapterutil.SpecEnv(spec)
	adapterutil.Setpgid(cmd)
	w := &worker{
		cmd: cmd, em: adapterutil.NewEmitter(), stderr: &adapterutil.Tail{},
		questions: map[string]string{}, tools: map[string]string{}, exited: make(chan struct{}),
	}
	cmd.Stderr = w.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	w.stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("pi: start: %w", err)
	}
	go w.readLoop(stdout)
	_ = w.write(map[string]any{"type": "get_state", "id": "init"})
	return w, nil
}

func (w *worker) readLoop(r io.Reader) {
	_ = adapterutil.ReadLines(r, w.handleLine)
	err := w.cmd.Wait()
	reason := "exited"
	if err != nil {
		reason = "exited: " + err.Error()
	}
	if t := w.stderr.String(); t != "" && err != nil {
		reason += " (" + adapterutil.Truncate(t, 300) + ")"
	}
	select {
	case <-w.em.Done():
		reason = "closed"
	default:
	}
	close(w.exited)
	w.em.Finish(reason)
}

func (w *worker) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	select {
	case <-w.exited:
		return errors.New("pi: worker exited")
	default:
	}
	_, err = w.stdin.Write(append(b, '\n'))
	return err
}

func (w *worker) Events() <-chan adapter.Event { return w.em.Events() }

func (w *worker) Send(ctx context.Context, text string, mode adapter.Mode) error {
	w.mu.Lock()
	busy := w.busy
	if !busy {
		w.busy = true
	}
	typ := "prompt"
	if busy {
		switch mode {
		case adapter.ModeSteer:
			typ = "steer"
		default:
			typ = "follow_up"
			w.followUps = append(w.followUps, text)
		}
	}
	w.mu.Unlock()
	if err := w.write(map[string]any{"type": typ, "message": text, "id": "send-" + typ}); err != nil {
		if !busy {
			w.mu.Lock()
			w.busy = false
			w.mu.Unlock()
		}
		return err
	}
	return nil
}

func (w *worker) Answer(ctx context.Context, questionID, text string) error {
	w.mu.Lock()
	method, ok := w.questions[questionID]
	delete(w.questions, questionID)
	w.mu.Unlock()
	if !ok {
		return fmt.Errorf("pi: unknown question %q", questionID)
	}
	resp := map[string]any{"type": "extension_ui_response", "id": questionID}
	if method == "confirm" {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "y", "yes", "true", "ok", "allow", "confirm", "approve", "1":
			resp["confirmed"] = true
		default:
			resp["confirmed"] = false
		}
	} else {
		resp["value"] = text
	}
	return w.write(resp)
}

func (w *worker) Abort(ctx context.Context) error {
	return w.write(map[string]any{"type": "abort", "id": "abort"})
}

func (w *worker) Close() error {
	w.closeOnce.Do(func() {
		w.em.Closing()
		_ = w.stdin.Close()
		adapterutil.KillGroup(w.cmd.Process.Pid, 2*time.Second)
	})
	select {
	case <-w.exited:
	case <-time.After(5 * time.Second):
		adapterutil.KillGroupNow(w.cmd.Process.Pid)
	}
	return nil
}

// ---- event parsing ----

type rawEvent struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Command string          `json:"command"`
	Success *bool           `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
	Message json.RawMessage `json:"message"`
	// tool events
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	Result     json.RawMessage `json:"result"`
	IsError    bool            `json:"isError"`
	// ui
	Method  string   `json:"method"`
	Title   string   `json:"title"`
	Options []string `json:"options"`
	Prefill string   `json:"prefill"`
	// retry
	FinalError string `json:"finalError"`
}

type msg struct {
	Role         string `json:"role"`
	Content      json.RawMessage
	StopReason   string `json:"stopReason"`
	ErrorMessage string `json:"errorMessage"`
	Usage        struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
		Cost       struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

// contentText concatenates the text blocks of a message content (string or block array).
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (w *worker) handleLine(line []byte) {
	var ev rawEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return
	}
	switch ev.Type {
	case "response":
		w.handleResponse(&ev)
	case "agent_start":
		w.mu.Lock()
		w.busy = true
		w.lastText, w.lastErr = "", ""
		w.userSeen = 0
		w.mu.Unlock()
		w.em.Emit(adapter.Event{Kind: adapter.EvTurnStart})
	case "message_start":
		// A queued follow-up being delivered starts a new logical turn inside the same
		// agent run: close the previous one so every prompt gets its own turn_end.
		var m msg
		if json.Unmarshal(ev.Message, &m) != nil || m.Role != "user" {
			return
		}
		text := contentText(m.Content)
		w.mu.Lock()
		w.userSeen++
		boundary := w.userSeen > 1 && len(w.followUps) > 0 && w.followUps[0] == text
		var prevText, prevErr string
		var usage adapter.Usage
		if boundary {
			w.followUps = w.followUps[1:]
			prevText, prevErr, usage = w.lastText, w.lastErr, w.usage
			w.lastText, w.lastErr = "", ""
		}
		w.mu.Unlock()
		if boundary {
			w.emitTurnEnd(prevText, prevErr, usage)
			w.em.Emit(adapter.Event{Kind: adapter.EvTurnStart})
		}
	case "message_end":
		var m msg
		if json.Unmarshal(ev.Message, &m) != nil || m.Role != "assistant" {
			return
		}
		text := contentText(m.Content)
		w.mu.Lock()
		w.lastText = text
		w.lastErr = ""
		if m.StopReason == "error" {
			w.lastErr = m.ErrorMessage
			if w.lastErr == "" {
				w.lastErr = "model error"
			}
		}
		w.usage.InputTokens += m.Usage.Input + m.Usage.CacheRead + m.Usage.CacheWrite
		w.usage.OutputTokens += m.Usage.Output
		w.usage.CostUSD += m.Usage.Cost.Total
		lastErr := w.lastErr
		w.mu.Unlock()
		if text != "" {
			w.em.Emit(adapter.Event{Kind: adapter.EvText, Text: text})
		}
		if lastErr != "" {
			w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: lastErr})
		}
	case "tool_execution_start":
		w.mu.Lock()
		w.tools[ev.ToolCallID] = ev.ToolName
		w.mu.Unlock()
		w.em.Emit(adapter.Event{Kind: adapter.EvToolStart, Tool: ev.ToolName, Detail: argsDetail(ev.ToolName, ev.Args)})
	case "tool_execution_end":
		w.mu.Lock()
		delete(w.tools, ev.ToolCallID)
		w.mu.Unlock()
		var res struct {
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(ev.Result, &res)
		w.em.Emit(adapter.Event{Kind: adapter.EvToolEnd, Tool: ev.ToolName, Detail: adapterutil.Detail(contentText(res.Content)), IsError: ev.IsError})
	case "agent_end":
		w.mu.Lock()
		w.busy = false
		w.followUps = nil
		text, errText, usage := w.lastText, w.lastErr, w.usage
		w.mu.Unlock()
		w.emitTurnEnd(text, errText, usage)
	case "auto_retry_end":
		var raw map[string]json.RawMessage
		_ = json.Unmarshal(line, &raw)
		if s, ok := raw["success"]; ok && string(s) == "false" {
			w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: "auto-retry failed: " + ev.FinalError})
		}
	case "extension_error":
		var raw struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(line, &raw)
		w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: "extension error: " + adapterutil.Truncate(raw.Error, 300)})
	case "extension_ui_request":
		w.handleUI(line, &ev)
	}
}

func (w *worker) emitTurnEnd(text, errText string, usage adapter.Usage) {
	w.em.Emit(adapter.Event{Kind: adapter.EvUsage, Usage: usage})
	te := adapter.Event{Kind: adapter.EvTurnEnd, Text: text}
	if errText != "" {
		te.IsError, te.Err = true, errText
		if text == "" {
			te.Text = errText
		}
	}
	w.em.Emit(te)
}

func (w *worker) handleResponse(ev *rawEvent) {
	ok := ev.Success == nil || *ev.Success
	if !ok {
		// A rejected prompt never produces agent_start/agent_end: release the busy flag.
		if ev.Command == "prompt" {
			w.mu.Lock()
			w.busy = false
			w.mu.Unlock()
		}
		w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: fmt.Sprintf("pi %s failed: %s", ev.Command, ev.Error)})
		return
	}
	if ev.Command == "get_state" {
		var d struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.SessionID != "" {
			w.mu.Lock()
			changed := w.session != d.SessionID
			w.session = d.SessionID
			w.mu.Unlock()
			if changed {
				w.em.Emit(adapter.Event{Kind: adapter.EvSession, Session: d.SessionID})
			}
		}
	}
}

func (w *worker) handleUI(line []byte, ev *rawEvent) {
	switch ev.Method {
	case "select", "confirm", "input", "editor":
	default:
		return // notify, setStatus, setWidget, setTitle, set_editor_text: fire-and-forget
	}
	var raw struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(line, &raw)
	text := ev.Title
	if raw.Message != "" {
		text += "\n" + raw.Message
	}
	if ev.Method == "editor" && ev.Prefill != "" {
		text += "\n" + ev.Prefill
	}
	opts := ev.Options
	if ev.Method == "confirm" {
		opts = []string{"Yes", "No"}
	}
	w.mu.Lock()
	w.questions[ev.ID] = ev.Method
	w.mu.Unlock()
	w.em.Emit(adapter.Event{Kind: adapter.EvQuestion, QuestionID: ev.ID, Text: text, Options: opts})
}

// argsDetail summarises tool arguments in one short line.
func argsDetail(tool string, raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return adapterutil.Detail(string(raw))
	}
	for _, k := range []string{"command", "path", "file_path", "pattern", "query", "url"} {
		if v, ok := m[k].(string); ok && v != "" {
			return adapterutil.Detail(v)
		}
	}
	return adapterutil.Detail(string(raw))
}

// Available reports whether the pi binary is on PATH.
func (a *Adapter) Available() bool {
	bin := a.Bin
	if bin == "" {
		bin = "pi"
	}
	_, err := exec.LookPath(bin)
	return err == nil
}
