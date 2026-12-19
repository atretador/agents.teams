// Package opencode drives opencode workers with one `opencode run` process per
// turn (option (b) of the brief).
//
//	opencode run --standalone --format json [--model m] [--session <id>] <message>
//
// Why not the HTTP server (option (a))? opencode 2.3 does have `opencode serve`
// (basic-auth, OpenAPI at /openapi.json, ~150 experimental /api/* operations,
// SSE at /api/event, permission replies at /api/session/{id}/permission/...), but:
// the OpenAPI document describes itself as an "Experimental HttpApi surface";
// permissions and MCP servers are server-wide configuration, so per-worker
// profiles need one private server (about 300 MB RSS) per worker; and the user's
// own background service must not be reconfigured. `run --standalone` gives a
// private, isolated server per turn for free, takes per-worker permissions and
// MCP servers from OPENCODE_CONFIG_CONTENT, emits a stable JSON event stream
// (this is what delegate-mcp has used reliably), and resumes with --session.
//
// Consequences:
//   - Multi-turn = `--session <id>` (id learned from the first event, EvSession).
//   - Send on a busy worker queues. ModeSteer is queued at the FRONT (next turn),
//     there is no mid-turn steering. Abort kills the run's process group; the
//     session survives and queued messages still run afterwards.
//   - Permissions are explicit allow/deny (run mode auto-rejects `ask`), so the
//     adapter never raises EvQuestion and Answer returns an error.
//   - A tool call is reported by opencode only once finished, so EvToolStart and
//     EvToolEnd are emitted back to back.
//   - SystemAppend is written to a temp file referenced through the config
//     `instructions` list; it is removed on Close.
//
// Profiles map to the `permission` config (edit / bash / webfetch). The v2
// build also exposes a "code mode" `execute` tool whose catalog follows the same
// permissions (verified: with edit and bash denied the model found no way to
// write a file).
package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/adapter/adapterutil"
)

// Adapter implements adapter.Adapter for opencode.
type Adapter struct {
	// Bin is the opencode executable (default "opencode").
	Bin string
	// ExtraConfig is merged (top-level keys) into the per-run OPENCODE_CONFIG_CONTENT,
	// e.g. {"provider": ...}. Optional.
	ExtraConfig map[string]any
}

// Option configures the adapter.
type Option func(*Adapter)

// WithBin sets the opencode binary.
func WithBin(bin string) Option { return func(a *Adapter) { a.Bin = bin } }

// WithConfig merges extra top-level config keys into every run's config.
func WithConfig(cfg map[string]any) Option { return func(a *Adapter) { a.ExtraConfig = cfg } }

// New returns the opencode adapter.
func New(opts ...Option) adapter.Adapter {
	a := &Adapter{Bin: "opencode"}
	for _, o := range opts {
		o(a)
	}
	return a
}

func (a *Adapter) Harness() string { return "opencode" }

// PermissionFor maps a profile to opencode's permission config.
func PermissionFor(p adapter.Profile) map[string]any {
	allow := map[string]any{"*": "allow"}
	deny := map[string]any{"*": "deny"}
	switch p {
	case adapter.ProfileEditWorktree:
		return map[string]any{"edit": "allow", "bash": allow, "webfetch": "allow"}
	case adapter.ProfileFull:
		return map[string]any{"edit": "allow", "bash": allow, "webfetch": "allow", "external_directory": "allow"}
	case adapter.ProfileShell:
		return map[string]any{"edit": "deny", "bash": allow, "webfetch": "deny"}
	case adapter.ProfileReadWeb:
		return map[string]any{"edit": "deny", "bash": deny, "webfetch": "allow"}
	default:
		return map[string]any{"edit": "deny", "bash": deny, "webfetch": "deny"}
	}
}

// Config builds the OPENCODE_CONFIG_CONTENT JSON (exported for tests).
func Config(spec adapter.Spec, instructionsFile string, extra map[string]any) string {
	cfg := map[string]any{}
	for k, v := range extra {
		cfg[k] = v
	}
	cfg["permission"] = PermissionFor(spec.Profile)
	if instructionsFile != "" {
		cfg["instructions"] = []string{instructionsFile}
	}
	if len(spec.MCPCommand) > 0 {
		env := map[string]string{}
		if spec.AgentID != "" {
			env["AT_AGENT_ID"] = spec.AgentID
		}
		for k, v := range spec.Env {
			env[k] = v
		}
		mcp := map[string]any{}
		if m, ok := cfg["mcp"].(map[string]any); ok {
			for k, v := range m {
				mcp[k] = v
			}
		}
		mcp["agents-teams"] = map[string]any{"type": "local", "command": spec.MCPCommand, "environment": env, "enabled": true}
		cfg["mcp"] = mcp
	}
	b, _ := json.Marshal(cfg)
	return string(b)
}

type worker struct {
	a      *Adapter
	spec   Spec
	em     *adapterutil.Emitter
	tmpDir string
	cfg    string

	mu       sync.Mutex
	session  string
	running  bool
	cmd      *exec.Cmd
	aborting bool
	closed   bool
	queue    []string
	usage    adapter.Usage
	finished bool
}

// Spec alias to keep the struct readable.
type Spec = adapter.Spec

func (a *Adapter) Start(ctx context.Context, spec adapter.Spec) (adapter.Worker, error) {
	bin := a.Bin
	if bin == "" {
		bin = "opencode"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("opencode: %w", err)
	}
	w := &worker{a: a, spec: spec, em: adapterutil.NewEmitter(), session: spec.ResumeSession}
	instr := ""
	if spec.SystemAppend != "" {
		dir, err := os.MkdirTemp("", "at-opencode-")
		if err != nil {
			return nil, err
		}
		w.tmpDir = dir
		instr = filepath.Join(dir, "instructions.md")
		if err := os.WriteFile(instr, []byte(spec.SystemAppend), 0o600); err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
	}
	w.cfg = Config(spec, instr, a.ExtraConfig)
	if w.session != "" {
		w.em.Emit(adapter.Event{Kind: adapter.EvSession, Session: w.session})
	}
	return w, nil
}

func (w *worker) Events() <-chan adapter.Event { return w.em.Events() }

func (w *worker) Send(ctx context.Context, text string, mode adapter.Mode) error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return errors.New("opencode: worker closed")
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
	return errors.New("opencode: adapter never raises questions (permissions are explicit allow/deny)")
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
	if w.tmpDir != "" {
		os.RemoveAll(w.tmpDir)
	}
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
	args := []string{"run", "--standalone", "--format", "json"}
	if w.spec.Model != "" {
		m := w.spec.Model
		if w.spec.Thinking != "" && !strings.Contains(m, "#") {
			m += "#" + w.spec.Thinking // provider/model#variant
		}
		args = append(args, "--model", m)
	}
	w.mu.Lock()
	sess := w.session
	w.mu.Unlock()
	if sess != "" {
		args = append(args, "--session", sess)
	}
	args = append(args, text)
	bin := w.a.Bin
	if bin == "" {
		bin = "opencode"
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = w.spec.Cwd
	cmd.Env = adapterutil.SetEnv(adapterutil.SpecEnv(w.spec), "OPENCODE_CONFIG_CONTENT", w.cfg)
	adapterutil.Setpgid(cmd) // stdin stays nil = /dev/null: never inherited
	stderr := &adapterutil.Tail{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: "opencode: start: " + err.Error()})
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

	st := &turnState{}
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
			te.Text = "opencode run failed: " + waitErr.Error()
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
}

type ocEvent struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
	Part      struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Tool  string `json:"tool"`
		State struct {
			Status string          `json:"status"`
			Input  json.RawMessage `json:"input"`
			Output json.RawMessage `json:"output"`
			Error  string          `json:"error"`
		} `json:"state"`
		Cost   float64 `json:"cost"`
		Tokens struct {
			Input  int64 `json:"input"`
			Output int64 `json:"output"`
			Cache  struct {
				Read  int64 `json:"read"`
				Write int64 `json:"write"`
			} `json:"cache"`
		} `json:"tokens"`
	} `json:"part"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (w *worker) handleLine(line []byte, st *turnState) {
	var ev ocEvent
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	if ev.SessionID != "" {
		w.mu.Lock()
		changed := w.session != ev.SessionID
		w.session = ev.SessionID
		w.mu.Unlock()
		if changed {
			w.em.Emit(adapter.Event{Kind: adapter.EvSession, Session: ev.SessionID})
		}
	}
	switch ev.Type {
	case "text":
		if ev.Part.Text != "" {
			st.lastText = ev.Part.Text
			w.em.Emit(adapter.Event{Kind: adapter.EvText, Text: ev.Part.Text})
		}
	case "tool_use":
		s := ev.Part.State
		w.em.Emit(adapter.Event{Kind: adapter.EvToolStart, Tool: ev.Part.Tool, Detail: inputDetail(s.Input)})
		out := ""
		_ = json.Unmarshal(s.Output, &out)
		if out == "" {
			out = string(s.Output)
		}
		isErr := s.Status == "error"
		if isErr {
			out = s.Error
		}
		w.em.Emit(adapter.Event{Kind: adapter.EvToolEnd, Tool: ev.Part.Tool, Detail: adapterutil.Detail(out), IsError: isErr})
	case "step_finish":
		t := ev.Part.Tokens
		w.mu.Lock()
		w.usage.InputTokens += t.Input + t.Cache.Read + t.Cache.Write
		w.usage.OutputTokens += t.Output
		w.usage.CostUSD += ev.Part.Cost
		u := w.usage
		w.mu.Unlock()
		w.em.Emit(adapter.Event{Kind: adapter.EvUsage, Usage: u})
	case "error":
		msg := ev.Error.Message
		if msg == "" {
			msg = ev.Error.Type
		}
		st.errText = msg
		w.em.Emit(adapter.Event{Kind: adapter.EvError, Text: msg})
	}
}

func inputDetail(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return adapterutil.Detail(string(raw))
	}
	for _, k := range []string{"command", "filePath", "file_path", "path", "pattern", "url", "query", "code"} {
		if v, ok := m[k].(string); ok && v != "" {
			return adapterutil.Detail(v)
		}
	}
	return adapterutil.Detail(string(raw))
}

// Available reports whether the opencode binary is on PATH.
func (a *Adapter) Available() bool {
	bin := a.Bin
	if bin == "" {
		bin = "opencode"
	}
	_, err := exec.LookPath(bin)
	return err == nil
}
