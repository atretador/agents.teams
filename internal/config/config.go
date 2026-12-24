// Package config loads, validates and saves ~/.config/agents-teams/config.toml.
// The JSON form of Config (json tags) is what the API and dashboard exchange.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

type Config struct {
	Server     Server                `toml:"server" json:"server"`
	Policy     Policy                `toml:"policy" json:"policy"`
	Classes    map[string]string     `toml:"classes" json:"classes"` // provider -> local|cloud|claude (overrides inference)
	Limits     Limits                `toml:"limits" json:"limits"`
	Harnesses  map[string]HarnessCfg `toml:"harnesses" json:"harnesses"` // pi | opencode | claude | codex -> priority, disabled
	Providers  map[string]Provider   `toml:"providers" json:"providers"` // what a provider's models share
	Models     map[string]Model      `toml:"models" json:"models"`       // model registry, keyed "provider:model"
	Roles      map[string]Role       `toml:"roles" json:"roles"`
	Grants     map[string]Grant      `toml:"grants" json:"grants"` // caller pattern -> grant
	Guidance   Guidance              `toml:"guidance" json:"guidance"`
	Resources  map[string]Resource   `toml:"resources" json:"resources"`
	Projects   map[string]Project    `toml:"projects" json:"projects"` // project registry, keyed by name
	Retention  Retention             `toml:"retention" json:"retention"`
	Notify     Notify                `toml:"notify" json:"notify"`
	Messaging  Messaging             `toml:"messaging" json:"messaging"`
	Workers    Workers               `toml:"workers" json:"workers"`
	Discovered map[string]ProvInfo   `toml:"-" json:"discovered,omitempty"`              // providers found in pi's models.json, read-only
	Installed  map[string]bool       `toml:"-" json:"installed,omitempty"`               // harness -> its binary is on PATH, read-only
	Brokers    map[string]Broker     `toml:"brokers,omitempty" json:"brokers,omitempty"` // model-runtime servers whose idle runtimes the broker stops; API keys are kept apart (see broker/managed.go)
}

// BrokerTypes are the kinds of model-runtime server a broker entry can talk to.
var BrokerTypes = []string{"unswarm"}

// Broker is a server that loads and unloads local models. Empty URL = the backend CLI's own address.
type Broker struct {
	Type string `toml:"type" json:"type"`
	URL  string `toml:"url,omitempty" json:"url,omitempty"`
	// IdleStop is how long a runtime must stay unused (no worker, no request, nothing queued)
	// before the broker stops it. Empty = DefaultIdleStop.
	IdleStop string `toml:"idle_stop,omitempty" json:"idle_stop,omitempty"`
}

const DefaultIdleStop = 2 * time.Minute

// IdleStopDur is the broker's idle-stop delay.
func (b Broker) IdleStopDur() time.Duration {
	if d, err := time.ParseDuration(b.IdleStop); err == nil && d >= 0 {
		return d
	}
	return DefaultIdleStop
}

var brokerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidBrokerName reports whether a broker name is safe to use as a key-file name.
func ValidBrokerName(n string) bool { return brokerName.MatchString(n) }

type Server struct {
	Listen string `toml:"listen" json:"listen"`
}

type Policy struct {
	// NewProjectsDelegate is the delegation switch a project starts with; the user changes it per project.
	NewProjectsDelegate bool `toml:"new_projects_delegate" json:"new_projects_delegate"`

	AskTimeout string `toml:"ask_timeout" json:"ask_timeout"`
	MaxDepth   int    `toml:"max_depth" json:"max_depth"`
	MaxHops    int    `toml:"max_hops" json:"max_hops"`
	Rules      []Rule `toml:"rule" json:"rules"`
}

// Rule fields are glob patterns ("*" or empty = any). First match wins.
type Rule struct {
	From          string `toml:"from" json:"from"`         // caller: "user", "claude", "pi:*", "spawned:*", "claude-2", ...
	To            string `toml:"to" json:"to"`             // "role:explorer", "claude", agent id
	ToClass       string `toml:"to_class" json:"to_class"` // local|cloud|claude
	Verb          string `toml:"verb" json:"verb"`         // delegate|create_task|message|ask_user
	Profile       string `toml:"profile" json:"profile"`
	Project       string `toml:"project" json:"project"` // glob on project dir
	Action        string `toml:"action" json:"action"`   // allow|ask|deny
	MaxConcurrent int    `toml:"max_concurrent" json:"max_concurrent,omitempty"`
	MaxPerHour    int    `toml:"max_per_hour" json:"max_per_hour,omitempty"`
	Fallback      string `toml:"fallback" json:"fallback,omitempty"` // "create_task": a denied delegate becomes a backlog card
	Note          string `toml:"note,omitempty" json:"note,omitempty"`
}

type Limits struct {
	Class      map[string]int `toml:"class" json:"class"`             // optional extra cap on busy spawned workers per class; 0 or absent = none
	MaxSpawned int            `toml:"max_spawned" json:"max_spawned"` // total live spawned workers
	WhenFull   string         `toml:"when_full" json:"when_full"`     // what an agent's delegation gets when nothing has room: reject | queue (the user's always queue)
}

type Budget struct {
	MaxTurns   int   `toml:"max_turns" json:"max_turns,omitempty"`
	MaxMinutes int   `toml:"max_minutes" json:"max_minutes,omitempty"`
	MaxTokens  int64 `toml:"max_tokens" json:"max_tokens,omitempty"`
}

type Role struct {
	Description string     `toml:"description" json:"description"`
	Profile     string     `toml:"profile" json:"profile"`
	Models      RoleModels `toml:"models" json:"models"`     // registry models by priority (lower first)
	Guidance    string     `toml:"guidance" json:"guidance"` // appended to the worker's system prompt
	Budget      Budget     `toml:"budget" json:"budget"`
	Thinking    string     `toml:"thinking" json:"thinking,omitempty"` // reasoning effort for this role's workers (pi: off..xhigh, claude: low..max, opencode: model variant, codex: minimal..xhigh); empty = harness default
	Color       string     `toml:"color" json:"color,omitempty"`       // dashboard card colour, "#rrggbb"; empty = automatic
	Skills      []string   `toml:"skills" json:"skills,omitempty"`     // extra skills for this role, added to [workers].skills
}

type Grant struct {
	Roles []string          `toml:"roles" json:"roles"`
	When  map[string]string `toml:"when" json:"when"` // role -> when-to-use text for this caller
}

type Guidance struct {
	Global  string            `toml:"global" json:"global"`
	Harness map[string]string `toml:"harness" json:"harness"`
	Project map[string]string `toml:"project" json:"project"` // glob on dir -> text
}

type Resource struct {
	Kind     string `toml:"kind" json:"kind"` // counted|exclusive
	Total    int    `toml:"total" json:"total"`
	Reserved int    `toml:"reserved" json:"reserved"` // standing reservation (e.g. VRAM of loaded models)
	Unit     string `toml:"unit" json:"unit,omitempty"`
	Note     string `toml:"note,omitempty" json:"note,omitempty"`
}

type Retention struct {
	Audit       string `toml:"audit" json:"audit"`             // forever | <N>d | off
	Transcripts string `toml:"transcripts" json:"transcripts"` // forever | <N>d | off
}

type Notify struct {
	Desktop    bool   `toml:"desktop" json:"desktop"`
	AgentsAway string `toml:"agents_away" json:"agents_away"` // never | always
}

// Messaging is about reaching the sessions the user has open. opencode and pi sessions can always be woken.
type Messaging struct {
	// TypeIntoTerminals wakes a Claude Code or Codex session that is not waiting on its inbox by typing
	// "call at_inbox" into its tmux pane. Off by default: it types where the user types.
	TypeIntoTerminals bool `toml:"type_into_terminals" json:"type_into_terminals"`
}

type Workers struct {
	IdleTimeout  string `toml:"idle_timeout" json:"idle_timeout"`
	WorktreeRoot string `toml:"worktree_root" json:"worktree_root"` // default ~/.local/share/agents-teams/worktrees
	ClaudeModel  string `toml:"claude_model" json:"claude_model"`
	// Skills are the only skills a pi worker sees (paths to a skill file or directory, ~ allowed).
	// Everything pi would otherwise discover under the home directory is switched off.
	Skills []string `toml:"skills" json:"skills"`
}

type ProvInfo struct {
	BaseURL string   `json:"base_url"`
	Class   string   `json:"class"`
	Models  []string `json:"models"`
}

func Dir() string {
	if d := os.Getenv("AT_CONFIG_DIR"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "agents-teams")
}

func DataDir() string {
	if d := os.Getenv("AT_DATA_DIR"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".local", "share", "agents-teams")
}

func Path() string { return filepath.Join(Dir(), "config.toml") }

// Default is the config written on first run.
func Default() *Config {
	c := &Config{
		Server: Server{Listen: "127.0.0.1:7878"},
		Policy: Policy{
			NewProjectsDelegate: true, AskTimeout: "5m", MaxDepth: 3, MaxHops: 6,
			Rules: []Rule{
				{From: "*", Profile: "full", Action: "deny", Note: "full access is never granted by default"},
				{From: "user", Action: "allow", Note: "the human may do anything"},
				{From: "*", Verb: "delegate", ToClass: "claude", Action: "ask", MaxConcurrent: 2, Note: "Claude workers spend Claude plan usage"},
				{From: "spawned:*", Verb: "delegate", ToClass: "local", Action: "deny", Fallback: "create_task", Note: "workers may not start more GPU work; it becomes a backlog card"},
				{From: "spawned:*", Verb: "delegate", ToClass: "cloud", Action: "allow", MaxConcurrent: 4},
				{From: "*", Verb: "delegate", Action: "allow", MaxPerHour: 30},
				{From: "*", Action: "allow"},
			},
		},
		Classes:   map[string]string{},
		Limits:    Limits{Class: map[string]int{"claude": 2}, MaxSpawned: 8, WhenFull: "reject"},
		Harnesses: map[string]HarnessCfg{"pi": {Priority: 0}, "opencode": {Priority: 1}, "claude": {Priority: 2}, "codex": {Priority: 3}},
		Providers: map[string]Provider{
			"local": {Type: "local", Limit: 1, BlockedBy: []string{"gpu"},
				Note: "placeholder: rename to your local server's provider and set limit to its parallel requests"},
			"opencode":  {Type: "cloud"},
			"anthropic": {Type: "cloud"},
			"openai":    {Type: "cloud"},
		},
		Models: map[string]Model{
			"local:fast-model":                  {Harness: map[string]string{"pi": "local/fast-model"}, Note: "placeholder"},
			"local:large-model":                 {Harness: map[string]string{"pi": "local/large-model"}, Note: "placeholder"},
			"opencode:deepseek-v4.1-flash-free": {Harness: map[string]string{"opencode": "opencode/deepseek-v4.1-flash-free"}},
			"anthropic:sonnet":                  {Harness: map[string]string{"claude": "sonnet"}},
		},
		Roles: map[string]Role{
			"explorer": {Description: "Read-only survey of a codebase; answers 'where is X' / 'how does Y work' with file:line citations.",
				Profile: "read-only", Models: RoleModels{{Model: "local:fast-model", Priority: 0}, {Model: "opencode:deepseek-v4.1-flash-free", Priority: 1}},
				Guidance: "You are an explorer. Do not modify files. Read what you need and finish with a concise report that cites file paths with line numbers.",
				Budget:   Budget{MaxTurns: 30, MaxMinutes: 15}},
			"researcher": {Description: "Docs and web lookups; returns sourced answers.",
				Profile: "read-web", Models: RoleModels{{Model: "opencode:deepseek-v4.1-flash-free", Priority: 0}},
				Guidance: "You are a researcher. Find the answer in documentation or on the web and finish with a short answer plus source URLs.",
				Budget:   Budget{MaxTurns: 30, MaxMinutes: 15}},
			"tester": {Description: "Runs an existing build or test command and reports failures. Does not edit source.",
				Profile: "shell", Models: RoleModels{{Model: "local:fast-model", Priority: 0}},
				Guidance: "You are a tester. Run the requested build/test commands, do not edit source files, and finish with a report of what passed and what failed (with the key error lines).",
				Budget:   Budget{MaxTurns: 20, MaxMinutes: 30}},
			"planner": {Description: "Turns a goal into concrete steps; no edits.",
				Profile: "read-only", Models: RoleModels{{Model: "opencode:deepseek-v4.1-flash-free", Priority: 0}, {Model: "local:large-model", Priority: 1}},
				Guidance: "You are a planner. Do not modify files. Finish with a numbered plan; each step names the files involved.",
				Budget:   Budget{MaxTurns: 30, MaxMinutes: 20}},
			"reviewer": {Description: "Reviews a diff or worktree and reports findings.",
				Profile: "read-only", Models: RoleModels{{Model: "opencode:deepseek-v4.1-flash-free", Priority: 0}, {Model: "local:large-model", Priority: 1}},
				Guidance: "You are a reviewer. Do not modify files. Finish with findings ranked by severity, each with file:line and a concrete failure scenario.",
				Budget:   Budget{MaxTurns: 30, MaxMinutes: 20}},
			"implementer": {Description: "Makes a change in its own git worktree and runs the tests.",
				Profile: "edit-worktree", Models: RoleModels{{Model: "anthropic:sonnet", Priority: 0}, {Model: "local:large-model", Priority: 1}},
				Guidance: "You are an implementer working in your own git worktree. Make the change, run the relevant tests, commit on the worktree branch, and finish with a summary of what changed and the test results.",
				Budget:   Budget{MaxTurns: 80, MaxMinutes: 60}},
		},
		Grants: map[string]Grant{
			"claude": {Roles: []string{"explorer", "researcher", "tester"}, When: map[string]string{
				"explorer":   "Surveys touching more than 5 files, or 'where is X' questions you would otherwise answer by reading many files.",
				"researcher": "Docs and web lookups whose answer you will verify before relying on it.",
				"tester":     "Run an existing build or test command and report failures. Not for writing tests or debugging.",
			}},
			"pi:*":       {Roles: []string{"explorer", "reviewer", "implementer"}},
			"opencode:*": {Roles: []string{"explorer", "reviewer", "implementer"}},
			"codex:*":    {Roles: []string{"explorer", "reviewer", "implementer"}},
			"spawned:*":  {Roles: []string{"explorer"}},
			"user":       {Roles: []string{"*"}},
		},
		Guidance: Guidance{
			Global: "Delegate only work that is clearly smaller than doing it yourself, and verify results before relying on them. " +
				"Acquire a lease (at_lease_acquire) before heavy GPU or CPU work, and release it when done.",
			Harness: map[string]string{}, Project: map[string]string{},
		},
		Resources: map[string]Resource{
			"cpu.threads": {Kind: "counted", Total: runtime.NumCPU(), Unit: "threads"},
			"gpu":         {Kind: "exclusive", Total: 1, Note: "whole-GPU jobs (image/3D generation, training)"},
		},
		Projects:  map[string]Project{},
		Retention: Retention{Audit: "forever", Transcripts: "30d"},
		Notify:    Notify{Desktop: true, AgentsAway: "never"},
		Workers:   Workers{IdleTimeout: "15m"},
	}
	if g := memGiB(); g > 0 {
		c.Resources["ram"] = Resource{Kind: "counted", Total: g, Unit: "GiB", Note: "system memory"}
	}
	return c
}

// memGiB is this machine's RAM in whole GiB (Linux /proc/meminfo); 0 when unknown.
func memGiB() int {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
			var kb int
			fmt.Sscan(f[1], &kb)
			return kb / (1 << 20)
		}
	}
	return 0
}

// Load reads the config file, writing the default first if it does not exist.
func Load() (*Config, string, error) {
	p := Path()
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		c := Default()
		if err := Save(c); err != nil {
			return nil, "", err
		}
		b, _ = os.ReadFile(p)
		return c, string(b), nil
	}
	if err != nil {
		return nil, "", err
	}
	c, err := Parse(string(b))
	return c, string(b), err
}

// Parse decodes TOML on top of zero values and validates it.
func Parse(s string) (*Config, error) {
	c := &Config{}
	md, err := toml.Decode(s, c)
	if err != nil {
		return nil, err
	}
	c.fill()
	c.fillProjects(s, md)
	return c, c.Validate()
}

func (c *Config) fill() {
	d := Default()
	if c.Server.Listen == "" {
		c.Server.Listen = d.Server.Listen
	}
	if c.Policy.AskTimeout == "" {
		c.Policy.AskTimeout = d.Policy.AskTimeout
	}
	if c.Policy.MaxDepth == 0 {
		c.Policy.MaxDepth = d.Policy.MaxDepth
	}
	if c.Policy.MaxHops == 0 {
		c.Policy.MaxHops = d.Policy.MaxHops
	}
	if c.Classes == nil {
		c.Classes = map[string]string{}
	}
	if c.Limits.Class == nil {
		c.Limits.Class = map[string]int{}
	}
	if c.Limits.MaxSpawned == 0 {
		c.Limits.MaxSpawned = d.Limits.MaxSpawned
	}
	if c.Limits.WhenFull == "" {
		c.Limits.WhenFull = d.Limits.WhenFull
	}
	if c.Models == nil {
		c.Models = map[string]Model{}
	}
	if c.Providers == nil {
		c.Providers = map[string]Provider{}
	}
	if c.Harnesses == nil {
		c.Harnesses = map[string]HarnessCfg{}
	}
	for i, h := range HarnessNames { // a harness missing from [harnesses] keeps its default place
		if _, ok := c.Harnesses[h]; !ok {
			c.Harnesses[h] = HarnessCfg{Priority: i}
		}
	}
	if c.Roles == nil {
		c.Roles = map[string]Role{}
	}
	if c.Grants == nil {
		c.Grants = map[string]Grant{}
	}
	if c.Guidance.Harness == nil {
		c.Guidance.Harness = map[string]string{}
	}
	if c.Guidance.Project == nil {
		c.Guidance.Project = map[string]string{}
	}
	if c.Resources == nil {
		c.Resources = map[string]Resource{}
	}
	if c.Projects == nil {
		c.Projects = map[string]Project{}
	}
	if c.Retention.Audit == "" {
		c.Retention.Audit = "forever"
	}
	if c.Retention.Transcripts == "" {
		c.Retention.Transcripts = "30d"
	}
	if c.Notify.AgentsAway == "" {
		c.Notify.AgentsAway = "never"
	}
	if c.Workers.IdleTimeout == "" {
		c.Workers.IdleTimeout = "15m"
	}
	if c.Workers.WorktreeRoot == "" {
		c.Workers.WorktreeRoot = filepath.Join(DataDir(), "worktrees")
	}
}

func (c *Config) Validate() error {
	for n, br := range c.Brokers {
		if !ValidBrokerName(n) {
			return fmt.Errorf("brokers.%q: name may only use letters, digits, . _ -", n)
		}
		if d, err := time.ParseDuration(br.IdleStop); br.IdleStop != "" && (err != nil || d < 0) {
			return fmt.Errorf("brokers.%s: idle_stop must be a duration like 2m, got %q", n, br.IdleStop)
		}
		if !slices.Contains(BrokerTypes, br.Type) {
			return fmt.Errorf("brokers.%s: type must be one of %v, got %q", n, BrokerTypes, br.Type)
		}
	}
	for k, m := range c.Models {
		if m.Managed == nil {
			continue
		}
		if _, ok := c.Brokers[m.Managed.Broker]; !ok {
			return fmt.Errorf("models.%q: managed broker %q is not defined under [brokers]", k, m.Managed.Broker)
		}
	}
	if _, err := time.ParseDuration(c.Policy.AskTimeout); err != nil {
		return fmt.Errorf("policy.ask_timeout: %v", err)
	}
	if _, err := time.ParseDuration(c.Workers.IdleTimeout); err != nil {
		return fmt.Errorf("workers.idle_timeout: %v", err)
	}
	for i, r := range c.Policy.Rules {
		switch r.Action {
		case "allow", "ask", "deny":
		default:
			return fmt.Errorf("policy.rule[%d]: action must be allow, ask or deny, got %q", i, r.Action)
		}
		switch r.Verb {
		case "", "*", "delegate", "create_task", "message", "ask_user":
		default:
			return fmt.Errorf("policy.rule[%d]: unknown verb %q", i, r.Verb)
		}
		if r.Fallback != "" && r.Fallback != "create_task" {
			return fmt.Errorf("policy.rule[%d]: fallback must be create_task", i)
		}
	}
	switch c.Limits.WhenFull {
	case "reject", "queue":
	default:
		return fmt.Errorf("limits.when_full must be reject or queue, got %q", c.Limits.WhenFull)
	}
	if err := c.validateRegistry(); err != nil {
		return err
	}
	for name, r := range c.Roles {
		switch r.Profile {
		case "read-only", "read-web", "shell", "edit-worktree", "full":
		default:
			return fmt.Errorf("roles.%s: unknown profile %q", name, r.Profile)
		}
	}
	for name, r := range c.Resources {
		switch r.Kind {
		case "counted", "exclusive", "switched":
		default:
			return fmt.Errorf("resources.%s: kind must be counted, exclusive or switched", name)
		}
	}
	if err := c.validateProjects(); err != nil {
		return err
	}
	for _, v := range []string{c.Retention.Audit, c.Retention.Transcripts} {
		if _, err := ParseRetention(v); err != nil {
			return err
		}
	}
	return nil
}

// ParseRetention returns the max age; 0 = forever, -1 = off (keep nothing).
func ParseRetention(s string) (time.Duration, error) {
	switch s {
	case "forever":
		return 0, nil
	case "off":
		return -1, nil
	}
	var n int
	if _, err := fmt.Sscanf(s, "%dd", &n); err != nil || n <= 0 || !strings.HasSuffix(s, "d") {
		return 0, fmt.Errorf("retention %q: use forever, off or <N>d", s)
	}
	return time.Duration(n) * 24 * time.Hour, nil
}

func Encode(c *Config) (string, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func Save(c *Config) error {
	s, err := Encode(c)
	if err != nil {
		return err
	}
	return SaveRaw(s)
}

func SaveRaw(s string) error {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	tmp := Path() + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, Path())
}

func (c *Config) AskTimeout() time.Duration {
	d, _ := time.ParseDuration(c.Policy.AskTimeout)
	return d
}

func (c *Config) IdleTimeout() time.Duration {
	d, _ := time.ParseDuration(c.Workers.IdleTimeout)
	return d
}
