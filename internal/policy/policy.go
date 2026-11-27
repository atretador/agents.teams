// Package policy evaluates delegation rules and role grants. It is pure: no I/O.
package policy

import (
	"path/filepath"
	"strings"

	"github.com/atretador/agents.teams/internal/config"
)

// Caller identifies who is asking.
type Caller struct {
	ID      string // "user" or an agent id
	Kind    string // "user" | "attached" | "spawned"
	Harness string // "" for user
	Project string // cwd / project dir
}

// Names are the strings a caller pattern is matched against.
func (c Caller) Names() []string {
	if c.ID == "user" || c.Kind == "user" {
		return []string{"user"}
	}
	return []string{c.ID, c.Harness, c.Harness + ":" + c.ID, c.Kind + ":" + c.ID, c.Kind}
}

// Request is one thing a caller wants to do.
type Request struct {
	Caller  Caller
	Verb    string // delegate | create_task | message | ask_user
	To      string // "role:explorer", agent id, "user", or ""
	ToClass string // local | cloud | claude | ""
	Profile string
	Project string
}

type Decision struct {
	Action    string // allow | ask | deny
	RuleIndex int    // -1 = no rule matched (default deny)
	Rule      config.Rule
}

func glob(pattern, s string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	ok, err := filepath.Match(pattern, s)
	return err == nil && ok
}

// fieldMatch: an empty/"*" pattern matches anything; otherwise s must be non-empty and match.
func fieldMatch(pattern, s string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	return s != "" && glob(pattern, s)
}

func callerMatch(pattern string, c Caller) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	for _, n := range c.Names() {
		if n != "" && glob(pattern, n) {
			return true
		}
	}
	return false
}

// Evaluate returns the first matching rule's decision. No match = deny.
func Evaluate(rules []config.Rule, r Request) Decision {
	for i, rule := range rules {
		if !callerMatch(rule.From, r.Caller) {
			continue
		}
		if !fieldMatch(rule.Verb, r.Verb) || !fieldMatch(rule.To, r.To) || !fieldMatch(rule.ToClass, r.ToClass) ||
			!fieldMatch(rule.Profile, r.Profile) || !fieldMatch(rule.Project, r.Project) {
			continue
		}
		return Decision{Action: rule.Action, RuleIndex: i, Rule: rule}
	}
	return Decision{Action: "deny", RuleIndex: -1}
}

// specificity of a grant/caller pattern for c; -1 = no match.
func specificity(pattern string, c Caller) int {
	switch {
	case pattern == c.ID:
		return 100
	case !callerMatch(pattern, c):
		return -1
	case pattern == "*":
		return 1
	case strings.HasPrefix(pattern, c.Kind+":") || pattern == c.Kind:
		return 30 // spawned:* / attached:* — kind beats harness so workers stay restricted
	case strings.HasPrefix(pattern, c.Harness+":") || pattern == c.Harness:
		return 20
	default:
		return 10
	}
}

// ResolveGrant picks the most specific grant for the caller.
func ResolveGrant(grants map[string]config.Grant, c Caller) (string, config.Grant, bool) {
	best, bestKey := -1, ""
	for k := range grants {
		if s := specificity(k, c); s > best || (s == best && s >= 0 && k < bestKey) {
			best, bestKey = s, k
		}
	}
	if best < 0 {
		return "", config.Grant{}, false
	}
	return bestKey, grants[bestKey], true
}

// GrantedRoles returns the role names the caller may see, in config order of the grant,
// expanding "*" to all roles (sorted).
func GrantedRoles(cfg *config.Config, c Caller) []string {
	_, g, ok := ResolveGrant(cfg.Grants, c)
	if !ok {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range g.Roles {
		if r == "*" {
			for _, name := range sortedKeys(cfg.Roles) {
				if !seen[name] {
					seen[name] = true
					out = append(out, name)
				}
			}
			continue
		}
		if _, ok := cfg.Roles[r]; ok && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// WhenText returns the caller-specific when-to-use text for a role.
func WhenText(cfg *config.Config, c Caller, role string) string {
	_, g, ok := ResolveGrant(cfg.Grants, c)
	if !ok {
		return ""
	}
	return g.When[role]
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// SplitModel splits "harness:provider/model" into harness and model.
func SplitModel(m string) (harness, model string) {
	h, rest, _ := strings.Cut(m, ":")
	return h, rest
}
