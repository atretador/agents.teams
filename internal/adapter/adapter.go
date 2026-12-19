// Package adapter defines how the broker drives one headless worker of a given
// harness (pi, claude, opencode, codex). Each harness lives in its own subpackage and
// implements Adapter. The broker only ever sees these normalized types.
package adapter

import "context"

// Mode says how a message is delivered to a worker that may be mid-turn.
type Mode string

const (
	ModePrompt   Mode = "prompt"    // start a turn (worker must be idle; adapters may queue)
	ModeSteer    Mode = "steer"     // interrupt the current turn with new direction
	ModeFollowUp Mode = "follow_up" // deliver after the current turn ends
)

// Profile is the permission profile a worker runs under.
type Profile string

const (
	ProfileReadOnly     Profile = "read-only"     // read/search tools only
	ProfileReadWeb      Profile = "read-web"      // read-only + web fetch/search
	ProfileShell        Profile = "shell"         // read + shell, no file edits (tester)
	ProfileEditWorktree Profile = "edit-worktree" // full tools; Cwd is a dedicated git worktree
	ProfileFull         Profile = "full"          // everything
)

// Spec describes the worker to start.
type Spec struct {
	AgentID string // broker id, e.g. "pi-3"; also exported to the child as AT_AGENT_ID
	// Model is "provider/model-id" for pi and opencode (e.g. "local/qwen3-coder"),
	// a Claude model alias/id for claude (e.g. "sonnet", "claude-sonnet-5-5"), or a Codex model
	// name for codex (its -m). Empty = harness default.
	Model        string
	Cwd          string
	Thinking     string // reasoning effort / variant from the role; empty = harness default
	Profile      Profile
	Skills       []string          // the only skills the worker may load (pi); nothing is discovered from the home directory
	SystemAppend string            // role guidance appended to the harness system prompt
	Env          map[string]string // extra env for the child (AT_AGENT_ID, AT_SOCKET, ...)
	// ResumeSession, if set, resumes a previous harness session id instead of starting fresh.
	ResumeSession string
	// Connect is how the worker reaches the broker so it can use the at_* tools itself.
	// MCPCommand runs the stdio MCP shim (claude, opencode, codex); PiExtension is the path to
	// the pi extension file (pi). Either may be empty: then the worker gets no at_* tools.
	MCPCommand  []string // e.g. ["/home/u/.local/bin/agents-teams", "mcp"]
	PiExtension string   // e.g. "/home/u/.local/share/agents-teams/pi-extension/index.ts"
}

// EventKind enumerates normalized worker events.
type EventKind string

const (
	EvSession   EventKind = "session"    // harness session id known (Session field)
	EvTurnStart EventKind = "turn_start" // worker began working
	EvText      EventKind = "text"       // a complete assistant message (not deltas)
	EvToolStart EventKind = "tool_start" // Tool, Detail (short summary of args)
	EvToolEnd   EventKind = "tool_end"   // Tool, Detail (short result summary), IsError
	EvUsage     EventKind = "usage"      // cumulative token usage for the session
	EvTurnEnd   EventKind = "turn_end"   // worker is idle again; Text = final assistant text of the turn
	EvQuestion  EventKind = "question"   // worker needs an answer: QuestionID, Text, Options
	EvError     EventKind = "error"      // non-fatal error (Text)
	EvExit      EventKind = "exit"       // process gone; Text = reason; no events follow
)

// Event is one normalized event from a worker.
type Event struct {
	Kind    EventKind
	Text    string
	Tool    string
	Detail  string
	IsError bool
	// Err is the error itself on an EvTurnEnd with IsError, apart from Text (which may be the
	// model's last reply): what ProviderErrorKind looks at.
	Err        string
	QuestionID string
	Options    []string
	Session    string
	Usage      Usage
}

// Usage is cumulative for the worker's session.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
}

// Worker is a running headless session.
type Worker interface {
	// Send delivers a user message. ModePrompt on a busy worker must not fail:
	// adapters queue it as a follow-up.
	Send(ctx context.Context, text string, mode Mode) error
	// Answer replies to an EvQuestion.
	Answer(ctx context.Context, questionID, text string) error
	// Abort stops the current turn; the worker stays alive and becomes idle.
	Abort(ctx context.Context) error
	// Close terminates the worker. Idempotent. Events() is closed after EvExit.
	Close() error
	// Events streams normalized events; closed after EvExit.
	Events() <-chan Event
}

// Adapter starts workers for one harness.
type Adapter interface {
	Harness() string // "pi" | "claude" | "opencode" | "codex"
	Start(ctx context.Context, spec Spec) (Worker, error)
}

// Availabler is implemented by adapters that can tell whether their harness is
// installed. Harnesses that are not get no workers.
type Availabler interface {
	Available() bool
}
