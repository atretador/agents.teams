// Package model holds the JSON types the broker exchanges (see docs/API.md).
package model

import (
	"encoding/json"
	"time"
)

type Usage struct {
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

type Agent struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // attached | spawned
	Harness string `json:"harness"`
	Model   string `json:"model"`
	Class   string `json:"class,omitempty"`
	Role    string `json:"role,omitempty"`
	Cwd     string `json:"cwd"`
	Pid     int    `json:"pid,omitempty"`
	State   string `json:"state"` // idle | working | waiting_user | waiting_peer | queued | exited
	TaskID  string `json:"task_id,omitempty"`
	Parent  string `json:"parent,omitempty"`
	Name    string `json:"name,omitempty"`
	// Project is the registered project the agent works in. Stored, it is only the one it named itself
	// because its folder is in none; Agents() fills in the project its folder is in.
	Project   string    `json:"project,omitempty"`
	Session   string    `json:"session,omitempty"`
	StartedAt time.Time `json:"started_at"`
	ExitedAt  time.Time `json:"exited_at,omitempty"`
	ExitNote  string    `json:"exit_note,omitempty"`
	Usage     Usage     `json:"usage"`
	Turns     int       `json:"turns"`
	// Listening: an attached agent has a wait running (or ended one moments ago), so a message
	// sent to it wakes it. Filled in by Agents(); not stored.
	Listening bool `json:"listening,omitempty"`
	// Reach is how a message gets to it: worker | listening | opencode | terminal | inbox (it only sees
	// it when it next looks). Filled in by Agents(); not stored.
	Reach string `json:"reach,omitempty"`
}

type Budget struct {
	MaxTurns   int   `json:"max_turns,omitempty"`
	MaxTokens  int64 `json:"max_tokens,omitempty"`
	MaxMinutes int   `json:"max_minutes,omitempty"`
}

const (
	TaskBacklog         = "backlog"
	TaskQueued          = "queued"
	TaskPendingApproval = "pending_approval"
	TaskWorking         = "working"
	TaskNeedsUser       = "needs_user"
	TaskDone            = "done"
)

type Task struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	State      string    `json:"state"`
	Role       string    `json:"role,omitempty"`
	AgentID    string    `json:"agent_id,omitempty"`
	CreatedBy  string    `json:"created_by"`
	ProjectDir string    `json:"project_dir,omitempty"`
	Project    string    `json:"project,omitempty"` // the registered project ProjectDir is in; filled in when listed, not stored
	Worktree   string    `json:"worktree,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Chain      []string  `json:"chain"`
	Outcome    string    `json:"outcome,omitempty"` // completed | failed | blocked | denied | closed | budget | aborted
	Result     string    `json:"result,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	Budget     Budget    `json:"budget"`
	// BudgetUntil is the extended time-budget deadline once the requester allowed more time
	// (zero: StartedAt + Budget.MaxMinutes); Extensions counts how many times that happened.
	BudgetUntil time.Time `json:"budget_until,omitempty"`
	Extensions  int       `json:"extensions,omitempty"`
	// Scheduling (set at delegate time)
	Profile    string   `json:"profile,omitempty"`
	Candidates []string `json:"candidates,omitempty"` // harness:model chain still allowed by policy
	Model      string   `json:"model,omitempty"`      // the one that got started
	RuleIndex  int      `json:"rule_index"`
	TargetID   string   `json:"target_id,omitempty"` // delegate to an existing agent
	// Session is the harness session id of the worker that ran this task (set once known); it is
	// what a later task resumes. Resume is the session this task's worker continues instead of
	// starting fresh, ResumeKind says why ("followup" a new task on an earlier one, "restart" the
	// broker restarted mid-task) and ResumedFrom is the earlier task of a follow-up.
	Session     string `json:"session,omitempty"`
	Resume      string `json:"resume,omitempty"`
	ResumeKind  string `json:"resume_kind,omitempty"`
	ResumedFrom string `json:"resumed_from,omitempty"`
	Note        string `json:"note,omitempty"`
	// Failover is set when a provider error stopped the task's worker and the task moved on to
	// the next model in its chain (ResumeKind "failover"); Failovers counts the moves.
	Failover  *Failover `json:"failover,omitempty"`
	Failovers int       `json:"failovers,omitempty"`
}

// Failover records the worker a provider error stopped, for the one that carries on.
type Failover struct {
	Agent   string    `json:"agent"`   // the stopped worker
	Entry   string    `json:"entry"`   // its registry entry (harness:model chain key)
	Model   string    `json:"model"`   // harness:model it ran
	Harness string    `json:"harness"` // the next worker resumes its session only on the same harness
	Session string    `json:"session,omitempty"`
	Kind    string    `json:"kind"` // adapter.Provider* kind
	Error   string    `json:"error"`
	At      time.Time `json:"at"`
}

// ModelDown is a model taken out of the rotation after a provider error. A probe asks it for a
// one-word reply every few minutes; the first good answer brings it back.
type ModelDown struct {
	Entry     string    `json:"entry"`
	Label     string    `json:"label"`
	Kind      string    `json:"kind"`
	Reason    string    `json:"reason"`
	Since     time.Time `json:"since"`
	LastProbe time.Time `json:"last_probe,omitempty"`
	NextProbe time.Time `json:"next_probe"`
	ProbeNote string    `json:"probe_note,omitempty"` // what the last probe got back
}

type Post struct {
	ID      int64     `json:"id"`
	Channel string    `json:"channel"`
	Author  string    `json:"author"`
	Project string    `json:"project,omitempty"` // the project it is about; empty = everybody's
	Text    string    `json:"text"`
	TS      time.Time `json:"ts"`
}

type Event struct {
	Seq   int64           `json:"seq"`
	TS    time.Time       `json:"ts"`
	Type  string          `json:"type"`
	Agent string          `json:"agent,omitempty"`
	Task  string          `json:"task,omitempty"`
	To    string          `json:"to,omitempty"`
	Data  json.RawMessage `json:"data"`
}

type Lease struct {
	ID         string    `json:"id"`
	Resource   string    `json:"resource"`
	Amount     int       `json:"amount"`
	Exclusive  bool      `json:"exclusive"`
	Owner      string    `json:"owner"`             // who asked for it: the agent (or user) that requested the work
	Worker     string    `json:"worker,omitempty"`  // the subagent doing that work, as a note; the lease ends with it
	Task       string    `json:"task,omitempty"`    // the task the lease was taken for
	Project    string    `json:"project,omitempty"` // whose cap it counts against; empty for Auto leases and the user's own
	Auto       bool      `json:"auto,omitempty"`    // taken by the broker for a model's capacity: counts for the machine, for no project
	Reason     string    `json:"reason"`
	Share      string    `json:"share,omitempty"` // leases with the same share on a resource hold one amount between them (the largest)
	Key        string    `json:"key,omitempty"`   // switched resources: the model this lease uses
	Slots      int       `json:"slots,omitempty"` // switched resources: how many leases that model allows at once
	AcquiredAt time.Time `json:"acquired_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// PendingLease is a request for exclusive access that is waiting for the current holders to finish.
// While it waits, new work on that resource waits too, so the holders can drain.
type PendingLease struct {
	ID       string    `json:"id"`
	Resource string    `json:"resource"`
	Owner    string    `json:"owner"`
	Reason   string    `json:"reason"`
	Since    time.Time `json:"since"`
}

type Resource struct {
	Name     string         `json:"name"`
	Kind     string         `json:"kind"`
	Total    int            `json:"total"`
	Used     int            `json:"used"`
	Reserved int            `json:"reserved"`
	Unit     string         `json:"unit,omitempty"`
	Note     string         `json:"note,omitempty"`
	Key      string         `json:"key,omitempty"` // switched: the model being served now (empty = idle)
	Holders  []Lease        `json:"holders"`
	Pending  []PendingLease `json:"pending,omitempty"` // exclusive requests waiting; new work waits behind them
}

// Available is what is left of a counted resource. Free is what the asking agent could lease now: the
// smaller of what its project and the machine have left.
type Available struct {
	Free    int          `json:"free"`
	Project *ProjectRoom `json:"project,omitempty"`
	Machine MachineRoom  `json:"machine"`
	Note    string       `json:"note,omitempty"` // what to do when the project holds more than its cap
}

type ProjectRoom struct {
	Name string `json:"name"`
	Cap  int    `json:"cap,omitempty"` // for all its sessions and workers together; absent = none
	Used int    `json:"used"`
	Free int    `json:"free"`
}

type MachineRoom struct {
	Total int `json:"total"` // without what is reserved for the user
	Used  int `json:"used"`
	Free  int `json:"free"`
}

// Project is a registered project and what is going on in it.
type Project struct {
	Name     string         `json:"name"`
	Dir      string         `json:"dir"`
	Delegate bool           `json:"delegate"`       // its sessions and workers may use subagents
	Caps     map[string]int `json:"caps,omitempty"` // resource -> the most its agents may lease together; not listed = no cap
	Used     map[string]int `json:"used,omitempty"` // resource -> what they lease now
	Agents   []string       `json:"agents"`         // live sessions and workers in it
}

// Unregistered is a folder agents work in that is in no registered project.
type Unregistered struct {
	Dir      string   `json:"dir"`
	Agents   []string `json:"agents"`
	TooBroad string   `json:"too_broad,omitempty"` // why its agents cannot register it: they name a project's folder instead
}

type Approval struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	Verb      string    `json:"verb"`
	Target    string    `json:"target"`
	Role      string    `json:"role,omitempty"`
	Class     string    `json:"class,omitempty"`
	TaskID    string    `json:"task_id,omitempty"`
	Summary   string    `json:"summary"`
	State     string    `json:"state"` // pending | allowed | blocked | expired
	CreatedAt time.Time `json:"created_at"`
	DecidedBy string    `json:"decided_by,omitempty"`
	DecidedAt time.Time `json:"decided_at,omitempty"`
}

type Question struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	TaskID    string    `json:"task_id,omitempty"`
	Text      string    `json:"text"`
	Options   []string  `json:"options,omitempty"`
	Answer    string    `json:"answer,omitempty"`
	Answered  bool      `json:"answered"`
	CreatedAt time.Time `json:"created_at"`
	// Harness-level question (permission prompt etc.) from a worker; answered through the adapter.
	WorkerQID string `json:"worker_qid,omitempty"`
}

type GuideRole struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	When        string   `json:"when,omitempty"`
	Profile     string   `json:"profile"`
	Class       string   `json:"class"`
	Models      []string `json:"models"`
	Action      string   `json:"action"`                // allow | ask | deny (for this caller, first allowed model)
	Available   bool     `json:"available"`             // a delegation now would start at once
	BusyReason  string   `json:"busy_reason,omitempty"` // why not, when it would not
}

type Guide struct {
	AgentID    string            `json:"agent_id"`
	Project    *Project          `json:"project,omitempty"` // the caller's project; absent = it has to register one first
	Enabled    bool              `json:"enabled"`           // the caller may delegate: its project's switch
	Paused     bool              `json:"paused"`
	Guidance   string            `json:"guidance"`
	Roles      []GuideRole       `json:"roles"`
	Can        map[string]string `json:"can"`
	LeasesHint string            `json:"leases_hint"`
	HowToWait  string            `json:"how_to_wait,omitempty"`
	WhenFull   string            `json:"when_full"` // what your delegation gets when no model has room: reject (state busy) | queue
}
