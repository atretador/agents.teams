package config

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// The model registry. A model is keyed "provider:model" and says how many requests
// it takes at once and which harnesses can run it (and the name each one uses for
// it). A provider holds what its models share: type, a total limit, serving one
// model at a time. Roles list registry models with priorities; which harness runs
// a model follows the harness priority, among the harnesses that are installed and
// not disabled.

// HarnessNames are the harnesses agents.teams can run workers on.
var HarnessNames = []string{"pi", "opencode", "claude", "codex"}

func knownHarness(h string) bool {
	for _, x := range HarnessNames {
		if x == h {
			return true
		}
	}
	return false
}

type HarnessCfg struct {
	Disabled bool `toml:"disabled,omitempty" json:"disabled,omitempty"` // never start workers on it
	Priority int  `toml:"priority" json:"priority"`                     // lower is tried first
}

type Provider struct {
	Type       string   `toml:"type,omitempty" json:"type,omitempty"`                   // local | cloud; the default for its models
	Limit      int      `toml:"limit,omitzero" json:"limit,omitempty"`                  // requests at once across all its models; 0 = none
	OneAtATime bool     `toml:"one_at_a_time,omitempty" json:"one_at_a_time,omitempty"` // serves one model at a time (model swapping); others wait until it is idle
	BlockedBy  []string `toml:"blocked_by,omitempty" json:"blocked_by,omitempty"`       // resources whose exclusive lease pauses it, e.g. ["gpu"]
	// Uses is the hardware the provider's engine takes while any worker on any of its models is
	// busy, e.g. {"gpu.vram" = 20}. It is held once however many of its models are in use.
	Uses map[string]int `toml:"uses,omitempty" json:"uses,omitempty"`
	Note string         `toml:"note,omitempty" json:"note,omitempty"`
}

type Model struct {
	Type    string            `toml:"type,omitempty" json:"type,omitempty"`  // local | cloud; empty = the provider's
	Limit   int               `toml:"limit,omitzero" json:"limit,omitempty"` // requests of this model at once; 0 = unlimited
	Harness map[string]string `toml:"harness" json:"harness"`                // harness -> the name it calls this model; a missing harness can't run it
	Uses    map[string]int    `toml:"uses,omitempty" json:"uses,omitempty"`  // counted resources each busy worker on this model holds automatically, e.g. {"gpu.vram" = 14}
	// AutoLease switches Uses on or off without losing them; unset means on (so Uses alone works as before).
	AutoLease *bool  `toml:"auto_lease,omitempty" json:"auto_lease,omitempty"`
	Attached  string `toml:"attached,omitempty" json:"attached,omitempty"` // your own sessions on it count: never | working (default) | always
	Note      string `toml:"note,omitempty" json:"note,omitempty"`
	// Managed lets the broker stop the model's runtime when the
	// last worker on it is gone. Nil = the broker does not touch the runtime.
	Managed *Managed `toml:"managed,omitempty" json:"managed,omitempty"`
}

// Managed names a local model's runtime and the [brokers] entry that runs it. The broker's address
// and key come from that entry.
type Managed struct {
	Broker  string `toml:"broker" json:"broker"`
	Runtime string `toml:"runtime,omitempty" json:"runtime,omitempty"` // empty = the model's own name
}

// LeaseUses is what a busy worker on the model holds automatically: Uses, unless auto_lease is off.
func (m Model) LeaseUses() map[string]int {
	if m.AutoLease != nil && !*m.AutoLease {
		return nil
	}
	return m.Uses
}

// RoleModel is one model in a role's list. Lower priority is tried first; ties keep list order.
type RoleModel struct {
	Model    string `toml:"model" json:"model"`                         // registry key, or a raw "harness:model" ref (no limits)
	Priority int    `toml:"priority" json:"priority"`                   //
	Harness  string `toml:"harness,omitempty" json:"harness,omitempty"` // pin one harness instead of following the harness priority
}

// RoleModels accepts the old form (a list of strings) as well as tables.
type RoleModels []RoleModel

func (r *RoleModels) UnmarshalTOML(v any) error {
	var list []any
	switch x := v.(type) {
	case []any:
		list = x
	case []map[string]any: // [[roles.x.models]] tables
		for _, m := range x {
			list = append(list, m)
		}
	default:
		return fmt.Errorf("models must be a list")
	}
	out := RoleModels{}
	for i, x := range list {
		switch e := x.(type) {
		case string:
			out = append(out, RoleModel{Model: e, Priority: i})
		case map[string]any:
			m := RoleModel{}
			m.Model, _ = e["model"].(string)
			m.Harness, _ = e["harness"].(string)
			switch p := e["priority"].(type) {
			case int64:
				m.Priority = int(p)
			case float64:
				m.Priority = int(p)
			}
			out = append(out, m)
		default:
			return fmt.Errorf("models[%d]: want a string or {model, priority, harness}", i)
		}
	}
	*r = out
	return nil
}

func (r *RoleModels) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := RoleModels{}
	for i, x := range raw {
		var s string
		if json.Unmarshal(x, &s) == nil {
			out = append(out, RoleModel{Model: s, Priority: i})
			continue
		}
		var m RoleModel
		if err := json.Unmarshal(x, &m); err != nil {
			return fmt.Errorf("models[%d]: %v", i, err)
		}
		out = append(out, m)
	}
	*r = out
	return nil
}

// ProviderOf returns the provider part of a model key.
func ProviderOf(key string) string {
	p, _, _ := strings.Cut(key, ":")
	return p
}

// Target is one way to run a model: a registry model on one harness, or a raw ref.
type Target struct {
	Model    string // registry key; "" for a raw ref
	Provider string
	Harness  string
	Name     string // what the harness calls the model
	Def      Model
	Prov     Provider
}

// Ref is the "harness:model" the adapter runs.
func (t Target) Ref() string { return t.Harness + ":" + t.Name }

// ID identifies the target in a task's candidate list.
func (t Target) ID() string {
	if t.Model == "" {
		return t.Ref()
	}
	return t.Model + "@" + t.Harness
}

// Label is how the target reads in reasons and on cards.
func (t Target) Label() string {
	if t.Model == "" {
		return t.Ref()
	}
	return t.Model + " (" + t.Harness + ")"
}

// Type is local, cloud or "" (unknown: the broker infers it).
func (t Target) Type() string {
	if t.Def.Type != "" {
		return t.Def.Type
	}
	return t.Prov.Type
}

func (c *Config) target(key, harness string) Target {
	m := c.Models[key]
	p := ProviderOf(key)
	return Target{Model: key, Provider: p, Harness: harness, Name: m.Harness[harness], Def: m, Prov: c.Providers[p]}
}

func rawTarget(ref string) (Target, bool) {
	h, name, ok := strings.Cut(ref, ":")
	if !ok || name == "" || !knownHarness(h) {
		return Target{}, false
	}
	return Target{Harness: h, Name: name, Provider: ProviderOf(strings.Replace(name, "/", ":", 1))}, true
}

// TargetByID resolves a candidate id (see Target.ID).
func (c *Config) TargetByID(id string) (Target, bool) {
	if i := strings.LastIndex(id, "@"); i > 0 {
		key, h := id[:i], id[i+1:]
		if m, ok := c.Models[key]; ok && m.Harness[h] != "" {
			return c.target(key, h), true
		}
	}
	return rawTarget(id)
}

// TargetFor finds the registry model a harness session is using, by the name the
// harness calls it. ok is false when it is not in the registry.
func (c *Config) TargetFor(harness, name string) (Target, bool) {
	keys := make([]string, 0, len(c.Models))
	for k := range c.Models {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if c.Models[k].Harness[harness] == name && name != "" {
			return c.target(k, harness), true
		}
	}
	t, _ := rawTarget(harness + ":" + name)
	return t, false
}

// HarnessOrder lists the harnesses workers may start on, by priority. avail
// reports whether a harness is installed (nil = all are).
func (c *Config) HarnessOrder(avail func(string) bool) []string {
	var out []string
	for _, h := range HarnessNames {
		if c.Harnesses[h].Disabled || (avail != nil && !avail(h)) {
			continue
		}
		out = append(out, h)
	}
	idx := func(h string) int {
		for i, x := range HarnessNames {
			if x == h {
				return i
			}
		}
		return 0
	}
	sort.SliceStable(out, func(i, j int) bool {
		pi, pj := c.Harnesses[out[i]].Priority, c.Harnesses[out[j]].Priority
		if pi != pj {
			return pi < pj
		}
		return idx(out[i]) < idx(out[j])
	})
	return out
}

// Candidates expands a role into the targets to try, in order: models by
// priority, and each model on its harnesses by harness priority.
func (c *Config) Candidates(r Role, avail func(string) bool) []Target {
	ms := append(RoleModels(nil), r.Models...)
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].Priority < ms[j].Priority })
	order := c.HarnessOrder(avail)
	usable := func(h string) bool {
		for _, x := range order {
			if x == h {
				return true
			}
		}
		return false
	}
	var out []Target
	for _, rm := range ms {
		m, ok := c.Models[rm.Model]
		if !ok {
			if t, ok := rawTarget(rm.Model); ok && usable(t.Harness) {
				out = append(out, t)
			}
			continue
		}
		hs := order
		if rm.Harness != "" {
			hs = []string{rm.Harness}
		}
		for _, h := range hs {
			if m.Harness[h] != "" && usable(h) {
				out = append(out, c.target(rm.Model, h))
			}
		}
	}
	return out
}

// Need is one lease a busy worker on a target holds.
type Need struct {
	Resource string
	Amount   int
	Key      string // switched resources
	Slots    int    // switched resources
	Soft     bool   // a model's auto-lease: shared (over-subscribed) rather than refused
	Share    string // leases with the same share hold the hardware once between them (a provider's models)
}

func ModelPool(key string) string       { return "model:" + key }
func ProviderPool(name string) string   { return "provider:" + name }
func ProviderSwitch(name string) string { return "provider:" + name + ":serving" }

// Needs lists the leases a busy worker on t holds. A raw ref holds nothing.
func (c *Config) Needs(t Target) []Need {
	if t.Model == "" {
		return nil
	}
	var out []Need
	if t.Def.Limit > 0 {
		out = append(out, Need{Resource: ModelPool(t.Model), Amount: 1})
	}
	if t.Prov.Limit > 0 {
		out = append(out, Need{Resource: ProviderPool(t.Provider), Amount: 1})
	}
	uses := t.Def.LeaseUses()
	keys := make([]string, 0, len(uses))
	for k := range uses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, Need{Resource: k, Amount: uses[k], Soft: true})
	}
	puses := make([]string, 0, len(t.Prov.Uses))
	for k := range t.Prov.Uses {
		puses = append(puses, k)
	}
	sort.Strings(puses)
	for _, k := range puses {
		out = append(out, Need{Resource: k, Amount: t.Prov.Uses[k], Soft: true, Share: "provider:" + t.Provider})
	}
	if t.Prov.OneAtATime {
		slots := t.Def.Limit
		if slots <= 0 {
			slots = math.MaxInt32
		}
		out = append(out, Need{Resource: ProviderSwitch(t.Provider), Amount: 1, Key: t.Model, Slots: slots})
	}
	return out
}

// LeaseResources is the resource table the lease manager runs on: the configured
// resources plus the pools behind model and provider limits.
func (c *Config) LeaseResources() map[string]Resource {
	out := make(map[string]Resource, len(c.Resources)+len(c.Models))
	for k, v := range c.Resources {
		out[k] = v
	}
	for k, m := range c.Models {
		if m.Limit > 0 {
			out[ModelPool(k)] = Resource{Kind: "counted", Total: m.Limit, Unit: "requests", Note: "limit of model " + k}
		}
	}
	for p, v := range c.Providers {
		if v.Limit > 0 {
			out[ProviderPool(p)] = Resource{Kind: "counted", Total: v.Limit, Unit: "requests", Note: "limit of provider " + p}
		}
		if v.OneAtATime {
			out[ProviderSwitch(p)] = Resource{Kind: "switched", Note: "provider " + p + " serves one model at a time"}
		}
	}
	return out
}

func (c *Config) validateRegistry() error {
	for h := range c.Harnesses {
		if !knownHarness(h) {
			return fmt.Errorf("harnesses.%s: unknown harness (pi, opencode, claude or codex)", h)
		}
	}
	for name := range c.Resources {
		if strings.HasPrefix(name, "model:") || strings.HasPrefix(name, "provider:") {
			return fmt.Errorf("resources.%s: names starting with model: or provider: are reserved", name)
		}
	}
	checkType := func(where, t string) error {
		if t != "" && t != "local" && t != "cloud" {
			return fmt.Errorf("%s: type must be local or cloud", where)
		}
		return nil
	}
	for p, v := range c.Providers {
		if p == "" || strings.ContainsAny(p, ": ") {
			return fmt.Errorf("providers.%q: a provider name may not contain ':' or spaces", p)
		}
		if err := checkType("providers."+p, v.Type); err != nil {
			return err
		}
		if v.Limit < 0 {
			return fmt.Errorf("providers.%s: limit must be 0 (none) or more", p)
		}
		for _, r := range v.BlockedBy {
			if _, ok := c.Resources[r]; !ok {
				return fmt.Errorf("providers.%s: blocked_by unknown resource %q", p, r)
			}
		}
		for res, amt := range v.Uses {
			r, ok := c.Resources[res]
			if !ok {
				return fmt.Errorf("providers.%s: uses unknown resource %q", p, res)
			}
			if r.Kind != "counted" {
				return fmt.Errorf("providers.%s: uses %q, which is not a counted resource", p, res)
			}
			if amt <= 0 || amt > r.Total-r.Reserved {
				return fmt.Errorf("providers.%s: uses %d of %q, which has %d available", p, amt, res, r.Total-r.Reserved)
			}
		}
	}
	for k, m := range c.Models {
		p, name, _ := strings.Cut(k, ":")
		if p == "" || name == "" {
			return fmt.Errorf("models.%q: key must be provider:model", k)
		}
		if err := checkType("models."+k, m.Type); err != nil {
			return err
		}
		if m.Limit < 0 {
			return fmt.Errorf("models.%s: limit must be 0 (unlimited) or more", k)
		}
		if len(m.Harness) == 0 {
			return fmt.Errorf("models.%s: turn on at least one harness", k)
		}
		for h, n := range m.Harness {
			if !knownHarness(h) {
				return fmt.Errorf("models.%s: unknown harness %q", k, h)
			}
			if strings.TrimSpace(n) == "" {
				return fmt.Errorf("models.%s: harness %s needs the name it calls the model", k, h)
			}
		}
		switch m.Attached {
		case "", "never", "working", "always":
		default:
			return fmt.Errorf("models.%s: attached must be never, working or always", k)
		}
		for res, amt := range m.Uses {
			r, ok := c.Resources[res]
			if !ok {
				return fmt.Errorf("models.%s: uses unknown resource %q", k, res)
			}
			if r.Kind != "counted" {
				return fmt.Errorf("models.%s: uses %q, which is not a counted resource", k, res)
			}
			if amt <= 0 || amt > r.Total-r.Reserved {
				return fmt.Errorf("models.%s: uses %d of %q, which has %d available", k, amt, res, r.Total-r.Reserved)
			}
		}
	}
	for name, r := range c.Roles {
		if len(r.Models) == 0 {
			return fmt.Errorf("roles.%s: needs at least one model", name)
		}
		for _, rm := range r.Models {
			if rm.Harness != "" && !knownHarness(rm.Harness) {
				return fmt.Errorf("roles.%s: unknown harness %q", name, rm.Harness)
			}
			if m, ok := c.Models[rm.Model]; ok {
				if rm.Harness != "" && m.Harness[rm.Harness] == "" {
					return fmt.Errorf("roles.%s: model %s is not turned on for harness %s", name, rm.Model, rm.Harness)
				}
				continue
			}
			if _, ok := rawTarget(rm.Model); !ok {
				return fmt.Errorf("roles.%s: model %q is not in the registry ([models]) and is not a harness:model ref", name, rm.Model)
			}
		}
	}
	return nil
}
