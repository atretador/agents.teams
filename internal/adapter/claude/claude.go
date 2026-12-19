// Package claude drives Claude Code headless:
//
//	claude -p --input-format stream-json --output-format stream-json --verbose
//
// The process stays alive between turns while stdin is open; each user message
// is one JSON line and each finished turn ends with a `result` line.
//
// Verified behaviour (claude 2.1.x):
//   - Messages written while a turn is running are injected into that same turn
//     at the next tool boundary and answered by ONE result. So Send(ModeSteer)
//     on a busy worker is real steering: the line is written immediately.
//     ModePrompt/ModeFollowUp on a busy worker are held in the adapter and
//     written after the current turn's result, so each yields its own turn.
//   - Abort sends a stream-json `control_request` {subtype:"interrupt"}. The turn
//     ends with a result (subtype error_during_execution), the process stays
//     alive and accepts the next message. No kill/--resume fallback is needed.
//     Messages queued in the adapter survive an abort and are sent afterwards.
//   - Each turn re-emits system/init; the first one carries the session id.
//
// Profiles (never bypassPermissions; --permission-prompts none so nothing can
// block waiting for a human, anything not allowed is denied):
//
//	read-only     --tools Read,Grep,Glob              permission-mode dontAsk
//	read-web      + WebFetch,WebSearch                permission-mode dontAsk
//	shell         Read,Grep,Glob,Bash                 permission-mode dontAsk
//	edit-worktree default tools (minus AskUserQuestion), permission-mode acceptEdits,
//	full          allowedTools Bash,WebFetch,WebSearch
//
// `--tools` removes the other built-ins entirely, `--allowedTools` pre-approves
// the rest. --strict-mcp-config is always set so the user's own MCP servers and
// claude.ai connectors are not loaded; with Spec.MCPCommand an `agents-teams`
// server is added and mcp__agents-teams__* is allowed.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

// Adapter implements adapter.Adapter for Claude Code.
type Adapter struct {
	// Bin is the claude executable (default "claude").
	Bin string
}

// New returns the claude adapter.
func New() adapter.Adapter { return &Adapter{Bin: "claude"} }

func (a *Adapter) Harness() string { return "claude" }

// Args builds the command line (exported for tests).
func Args(spec adapter.Spec) []string {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-prompts", "none", "--strict-mcp-config"}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Thinking != "" {
		args = append(args, "--effort", spec.Thinking)
	}
	if spec.SystemAppend != "" {
		args = append(args, "--append-system-prompt", spec.SystemAppend)
	}
	if spec.ResumeSession != "" {
		args = append(args, "--resume", spec.ResumeSession)
	}
	allowed := []string{}
	switch spec.Profile {
	case adapter.ProfileEditWorktree, adapter.ProfileFull:
		args = append(args, "--permission-mode", "acceptEdits", "--disallowedTools", "AskUserQuestion")
		allowed = append(allowed, "Bash", "WebFetch", "WebSearch")
	case adapter.ProfileShell:
		args = append(args, "--permission-mode", "dontAsk", "--tools", "Read,Grep,Glob,Bash")
		allowed = append(allowed, "Read", "Grep", "Glob", "Bash")
	case adapter.ProfileReadWeb:
		args = append(args, "--permission-mode", "dontAsk", "--tools", "Read,Grep,Glob,WebFetch,WebSearch")
		allowed = append(allowed, "Read", "Grep", "Glob", "WebFetch", "WebSearch")
	default: // read-only and anything unknown
		args = append(args, "--permission-mode", "dontAsk", "--tools", "Read,Grep,Glob")
		allowed = append(allowed, "Read", "Grep", "Glob")
	}
	cfg := map[string]any{"mcpServers": map[string]any{}}
	if len(spec.MCPCommand) > 0 {
		srv := map[string]any{"command": spec.MCPCommand[0]}
		if len(spec.MCPCommand) > 1 {
			srv["args"] = spec.MCPCommand[1:]
		}
		env := map[string]string{}
		if spec.AgentID != "" {
			env["AT_AGENT_ID"] = spec.AgentID
		}
		for k, v := range spec.Env {
			env[k] = v
		}
		if len(env) > 0 {
			srv["env"] = env
		}
		cfg["mcpServers"].(map[string]any)["agents-teams"] = srv
		allowed = append(allowed, "mcp__agents-teams__*")
	}
	b, _ := json.Marshal(cfg)
	args = append(args, "--mcp-config", string(b), "--allowedTools", strings.Join(allowed, ","))
	return args
}

type worker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	em     *adapterutil.Emitter
	stderr *adapterutil.Tail

	wmu sync.Mutex

	mu       sync.Mutex
	busy     bool
	queue    []string
	session  string
	lastText string
	tools    map[string]string
	ctrlSeq  int
	aborted  bool

	closeOnce sync.Once
	exited    chan struct{}
}

func (a *Adapter) Start(ctx context.Context, spec adapter.Spec) (adapter.Worker, error) {
	bin := a.Bin
	if bin == "" {
		bin = "claude"
	}
	cmd := exec.Command(bin, Args(spec)...)
	cmd.Dir = spec.Cwd
	cmd.Env = adapterutil.SpecEnv(spec)
	adapterutil.Setpgid(cmd)
	w := &worker{cmd: cmd, em: adapterutil.NewEmitter(), stderr: &adapterutil.Tail{},
		tools: map[string]string{}, exited: make(chan struct{})}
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
		return nil, fmt.Errorf("claude: start: %w", err)
	}
	go w.readLoop(stdout)
	return w, nil
}

func (w *worker) readLoop(r io.Reader) {
	_ = adapterutil.ReadLines(r, w.handleLine)
	err := w.cmd.Wait()
	reason := "exited"
	if err != nil {
		reason = "exited: " + err.Error()
		if t := w.stderr.String(); t != "" {
			reason += " (" + adapterutil.Truncate(t, 300) + ")"
		}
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
		return errors.New("claude: worker exited")
	default:
	}
	_, err = w.stdin.Write(append(b, '\n'))
	return err
}

func userMsg(text string) map[string]any {
	return map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}}
}

func (w *worker) Events() <-chan adapter.Event { return w.em.Events() }

func (w *worker) Send(ctx context.Context, text string, mode adapter.Mode) error {
	w.mu.Lock()
	if w.busy {
		if mode == adapter.ModeSteer {
			w.mu.Unlock()
			return w.write(userMsg(text)) // injected into the running turn at the next tool boundary
		}
		w.queue = append(w.queue, text)
		w.mu.Unlock()
		return nil
	}
	w.busy = true
	w.lastText = ""
	w.mu.Unlock()
	if err := w.write(userMsg(text)); err != nil {
		w.mu.Lock()
		w.busy = false
		w.mu.Unlock()
		return err
	}
	w.em.Emit(adapter.Event{Kind: adapter.EvTurnStart})
	return nil
}

func (w *worker) Answer(ctx context.Context, questionID, text string) error {
	return errors.New("claude: adapter never raises questions (permission prompts are denied, AskUserQuestion is disabled)")
}

func (w *worker) Abort(ctx context.Context) error {
	w.mu.Lock()
	busy := w.busy
	w.ctrlSeq++
	if busy {
		w.aborted = true
	}
	id := fmt.Sprintf("abort-%d", w.ctrlSeq)
	w.mu.Unlock()
	if !busy {
		return nil
	}
	return w.write(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": "interrupt"}})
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

// ---- parsing ----

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type rawLine struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Message   struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// result
	Result       string  `json:"result"`
	IsError      bool    `json:"is_error"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	ModelUsage   map[string]struct {
		InputTokens         int64 `json:"inputTokens"`
		OutputTokens        int64 `json:"outputTokens"`
		CacheReadInputs     int64 `json:"cacheReadInputTokens"`
		CacheCreationInputs int64 `json:"cacheCreationInputTokens"`
	} `json:"modelUsage"`
}

func blocks(raw json.RawMessage) []block {
	var bs []block
	if json.Unmarshal(raw, &bs) == nil {
		return bs
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return []block{{Type: "text", Text: s}}
	}
	return nil
}

func (w *worker) handleLine(line []byte) {
	var ev rawLine
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "system":
		if ev.Subtype != "init" {
			return
		}
		w.mu.Lock()
		changed := ev.SessionID != "" && ev.SessionID != w.session
		if changed {
			w.session = ev.SessionID
		}
		unsolicited := !w.busy
		if unsolicited {
			w.busy = true // a steer written late started a fresh turn
			w.lastText = ""
		}
		w.mu.Unlock()
		if changed {
			w.em.Emit(adapter.Event{Kind: adapter.EvSession, Session: ev.SessionID})
		}
		if unsolicited {
			w.em.Emit(adapter.Event{Kind: adapter.EvTurnStart})
		}
	case "assistant":
		for _, b := range blocks(ev.Message.Content) {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) == "" {
					continue
				}
				w.mu.Lock()
				w.lastText = b.Text
				w.mu.Unlock()
				w.em.Emit(adapter.Event{Kind: adapter.EvText, Text: b.Text})
			case "tool_use":
				w.mu.Lock()
				w.tools[b.ID] = b.Name
				w.mu.Unlock()
				w.em.Emit(adapter.Event{Kind: adapter.EvToolStart, Tool: b.Name, Detail: inputDetail(b.Input)})
			}
		}
	case "user":
		for _, b := range blocks(ev.Message.Content) {
			if b.Type != "tool_result" {
				continue
			}
			w.mu.Lock()
			name := w.tools[b.ToolUseID]
			delete(w.tools, b.ToolUseID)
			w.mu.Unlock()
			var text string
			for _, c := range blocks(b.Content) {
				text += c.Text
			}
			w.em.Emit(adapter.Event{Kind: adapter.EvToolEnd, Tool: name, Detail: adapterutil.Detail(text), IsError: b.IsError})
		}
	case "result":
		w.handleResult(&ev)
	}
}

func (w *worker) handleResult(ev *rawLine) {
	var u adapter.Usage
	for _, m := range ev.ModelUsage {
		u.InputTokens += m.InputTokens + m.CacheReadInputs + m.CacheCreationInputs
		u.OutputTokens += m.OutputTokens
	}
	u.CostUSD = ev.TotalCostUSD
	w.mu.Lock()
	text := ev.Result
	if text == "" {
		text = w.lastText
	}
	var next string
	hasNext := false
	if len(w.queue) > 0 {
		next, w.queue = w.queue[0], w.queue[1:]
		hasNext = true
	} else {
		w.busy = false
	}
	w.lastText = ""
	isErr := ev.IsError && !w.aborted // an operator abort is not a failure
	w.aborted = false
	w.mu.Unlock()
	w.em.Emit(adapter.Event{Kind: adapter.EvUsage, Usage: u})
	te := adapter.Event{Kind: adapter.EvTurnEnd, Text: text, IsError: isErr}
	if isErr {
		te.Err = firstNonEmpty(ev.Result, ev.Subtype) // not lastText: that is the model's own reply
	}
	w.em.Emit(te)
	if hasNext {
		if err := w.write(userMsg(next)); err != nil {
			w.mu.Lock()
			w.busy = false
			w.mu.Unlock()
			w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: "claude: queued message not sent: " + err.Error()})
			return
		}
		w.em.Emit(adapter.Event{Kind: adapter.EvTurnStart})
	}
}

func inputDetail(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return adapterutil.Detail(string(raw))
	}
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query"} {
		if v, ok := m[k].(string); ok && v != "" {
			return adapterutil.Detail(v)
		}
	}
	return adapterutil.Detail(string(raw))
}

// Available reports whether the claude binary is on PATH.
func (a *Adapter) Available() bool {
	bin := a.Bin
	if bin == "" {
		bin = "claude"
	}
	_, err := exec.LookPath(bin)
	return err == nil
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
