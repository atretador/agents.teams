package policy

import (
	"testing"

	"github.com/atretador/agents.teams/internal/config"
)

func TestDefaultRules(t *testing.T) {
	cfg := config.Default()
	claude := Caller{ID: "claude-1", Kind: "attached", Harness: "claude"}
	worker := Caller{ID: "pi-3", Kind: "spawned", Harness: "pi"}
	user := Caller{ID: "user", Kind: "user"}

	cases := []struct {
		name string
		req  Request
		want string
	}{
		{"claude delegates local explorer", Request{Caller: claude, Verb: "delegate", To: "role:explorer", ToClass: "local", Profile: "read-only"}, "allow"},
		{"anyone to claude asks", Request{Caller: claude, Verb: "delegate", To: "role:implementer", ToClass: "claude", Profile: "edit-worktree"}, "ask"},
		{"worker to local denied", Request{Caller: worker, Verb: "delegate", To: "role:explorer", ToClass: "local", Profile: "read-only"}, "deny"},
		{"worker to cloud allowed", Request{Caller: worker, Verb: "delegate", To: "role:explorer", ToClass: "cloud", Profile: "read-only"}, "allow"},
		{"full denied even for user", Request{Caller: user, Verb: "delegate", ToClass: "local", Profile: "full"}, "deny"},
		{"user allowed", Request{Caller: user, Verb: "delegate", ToClass: "claude", Profile: "edit-worktree"}, "allow"},
		{"message allowed", Request{Caller: worker, Verb: "message", To: "claude-1"}, "allow"},
	}
	for _, c := range cases {
		if got := Evaluate(cfg.Policy.Rules, c.req); got.Action != c.want {
			t.Errorf("%s: got %s (rule %d), want %s", c.name, got.Action, got.RuleIndex, c.want)
		}
	}
	d := Evaluate(cfg.Policy.Rules, Request{Caller: worker, Verb: "delegate", ToClass: "local", Profile: "read-only"})
	if d.Rule.Fallback != "create_task" {
		t.Errorf("worker local deny should fall back to create_task, got %+v", d.Rule)
	}
}

func TestGrants(t *testing.T) {
	cfg := config.Default()
	got := GrantedRoles(cfg, Caller{ID: "claude-1", Kind: "attached", Harness: "claude"})
	if len(got) != 3 || got[0] != "explorer" || got[1] != "researcher" || got[2] != "tester" {
		t.Errorf("claude roles = %v", got)
	}
	// a spawned pi worker matches both "pi:*" and "spawned:*" — spawned wins
	got = GrantedRoles(cfg, Caller{ID: "pi-3", Kind: "spawned", Harness: "pi"})
	if len(got) != 1 || got[0] != "explorer" {
		t.Errorf("spawned pi roles = %v", got)
	}
	got = GrantedRoles(cfg, Caller{ID: "pi-1", Kind: "attached", Harness: "pi"})
	if len(got) != 3 || got[2] != "implementer" {
		t.Errorf("attached pi roles = %v", got)
	}
	if n := len(GrantedRoles(cfg, Caller{ID: "user", Kind: "user"})); n != len(cfg.Roles) {
		t.Errorf("user should see all %d roles, got %d", len(cfg.Roles), n)
	}
	// exact id beats everything
	cfg.Grants["pi-3"] = config.Grant{Roles: []string{"reviewer"}}
	got = GrantedRoles(cfg, Caller{ID: "pi-3", Kind: "spawned", Harness: "pi"})
	if len(got) != 1 || got[0] != "reviewer" {
		t.Errorf("exact id grant = %v", got)
	}
	if w := WhenText(cfg, Caller{ID: "claude-9", Kind: "attached", Harness: "claude"}, "tester"); w == "" {
		t.Error("claude tester when text missing")
	}
}
