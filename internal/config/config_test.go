package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDefaultRoundTrip(t *testing.T) {
	d := Default()
	if err := d.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	s, err := Encode(d)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(s)
	if err != nil {
		t.Fatalf("re-parse: %v\n%s", err, s)
	}
	if c.Providers["local"].Limit != 1 || c.Models["local:fast-model"].Harness["pi"] != "local/fast-model" || c.Limits.WhenFull != "reject" {
		t.Fatalf("round trip lost the registry: %+v %+v", c.Providers, c.Models)
	}
	if rm := c.Roles["explorer"].Models; len(rm) != 2 || rm[1].Model != "opencode:deepseek-v4.1-flash-free" || rm[1].Priority != 1 {
		t.Fatalf("role models = %+v", rm)
	}
	if strings.Contains(s, "limit = 0") || strings.Contains(s, "one_at_a_time = false") {
		t.Fatalf("empty fields written:\n%s", s)
	}
}

// A config written before the registry: roles list raw refs as strings, no [models].
func TestPreRegistryConfig(t *testing.T) {
	c, err := Parse(`
[limits.class]
local = 1
[roles.explorer]
profile = "read-only"
models = ["pi:local/fast-model", "opencode:opencode/x"]
`)
	if err != nil {
		t.Fatal(err)
	}
	rm := c.Roles["explorer"].Models
	if len(rm) != 2 || rm[0].Model != "pi:local/fast-model" || rm[1].Priority != 1 {
		t.Fatalf("string models = %+v", rm)
	}
	ts := c.Candidates(c.Roles["explorer"], nil)
	if len(ts) != 2 || ts[0].Ref() != "pi:local/fast-model" || ts[0].Model != "" || len(c.Needs(ts[0])) != 0 {
		t.Fatalf("raw refs should run with no limits: %+v", ts)
	}
	// JSON from the dashboard can carry either form too
	var r Role
	if err := json.Unmarshal([]byte(`{"profile":"read-only","models":["pi:a/b",{"model":"p:m","priority":5,"harness":"pi"}]}`), &r); err != nil ||
		len(r.Models) != 2 || r.Models[1].Priority != 5 || r.Models[1].Harness != "pi" {
		t.Fatalf("json = %+v %v", r.Models, err)
	}
}

func registry() *Config {
	c := Default()
	c.Providers["unswarm"] = Provider{Type: "local", OneAtATime: true, Limit: 4}
	c.Models["unswarm:A"] = Model{Limit: 3, Harness: map[string]string{"pi": "unswarm/A", "opencode": "unswarm/A"}}
	c.Models["unswarm:B"] = Model{Limit: 2, Harness: map[string]string{"opencode": "unswarm/B"}}
	c.Models["cloud:C"] = Model{Type: "cloud", Harness: map[string]string{"opencode": "cloud/C", "pi": "cloud/C"}}
	c.Roles["explorer"] = Role{Profile: "read-only", Models: RoleModels{{Model: "cloud:C", Priority: 1}, {Model: "unswarm:A", Priority: 0}, {Model: "unswarm:B", Priority: 0}}}
	return c
}

func TestCandidatesOrder(t *testing.T) {
	c := registry()
	ids := func(ts []Target) string {
		var s []string
		for _, t := range ts {
			s = append(s, t.ID())
		}
		return strings.Join(s, " ")
	}
	// model priority first (ties keep list order), then harness priority (pi 0, opencode 1)
	if got := ids(c.Candidates(c.Roles["explorer"], nil)); got != "unswarm:A@pi unswarm:A@opencode unswarm:B@opencode cloud:C@pi cloud:C@opencode" {
		t.Fatalf("order = %s", got)
	}
	// opencode first; pi not installed
	c.Harnesses["opencode"] = HarnessCfg{Priority: -1}
	onlyOC := func(h string) bool { return h == "opencode" }
	if got := ids(c.Candidates(c.Roles["explorer"], onlyOC)); got != "unswarm:A@opencode unswarm:B@opencode cloud:C@opencode" {
		t.Fatalf("opencode only = %s", got)
	}
	// a disabled harness is skipped; a pinned one is used alone
	c.Harnesses["opencode"] = HarnessCfg{Disabled: true}
	r := c.Roles["explorer"]
	r.Models[0].Harness = "pi"
	if got := ids(c.Candidates(r, nil)); got != "unswarm:A@pi cloud:C@pi" {
		t.Fatalf("disabled/pinned = %s", got)
	}
	// attached sessions are found by the name their harness uses
	if tg, ok := c.TargetFor("opencode", "unswarm/B"); !ok || tg.Model != "unswarm:B" {
		t.Fatalf("target for = %+v %v", tg, ok)
	}
	if tg, ok := c.TargetByID("unswarm:A@pi"); !ok || tg.Ref() != "pi:unswarm/A" {
		t.Fatalf("by id = %+v", tg)
	}
}

func TestNeeds(t *testing.T) {
	c := registry()
	a, _ := c.TargetByID("unswarm:A@opencode")
	n := c.Needs(a)
	if len(n) != 3 || n[0].Resource != "model:unswarm:A" || n[1].Resource != "provider:unswarm" ||
		n[2].Resource != "provider:unswarm:serving" || n[2].Key != "unswarm:A" || n[2].Slots != 3 {
		t.Fatalf("needs = %+v", n)
	}
	cl, _ := c.TargetByID("cloud:C@pi")
	if len(c.Needs(cl)) != 0 {
		t.Fatal("an unlimited cloud model holds nothing")
	}
	res := c.LeaseResources()
	if res["model:unswarm:A"].Total != 3 || res["provider:unswarm"].Total != 4 || res["provider:unswarm:serving"].Kind != "switched" {
		t.Fatalf("lease resources = %+v", res)
	}
}

func TestProviderUsesShared(t *testing.T) {
	c := registry()
	p := c.Providers["unswarm"]
	p.Uses = map[string]int{"ram": 10}
	c.Providers["unswarm"] = p
	for _, id := range []string{"unswarm:A@opencode", "unswarm:B@opencode"} {
		tg, _ := c.TargetByID(id)
		var got *Need
		for _, n := range c.Needs(tg) {
			if n.Resource == "ram" {
				got = &n
			}
		}
		if got == nil || got.Amount != 10 || got.Share != "provider:unswarm" || !got.Soft {
			t.Fatalf("%s: provider need = %+v", id, got)
		}
	}
}

func TestRegistryValidation(t *testing.T) {
	for _, tc := range []struct {
		mod  func(*Config)
		want string
	}{
		{func(c *Config) { c.Models["nokey"] = Model{Harness: map[string]string{"pi": "x"}} }, "provider:model"},
		{func(c *Config) { c.Models["p:m"] = Model{} }, "at least one harness"},
		{func(c *Config) { c.Models["p:m"] = Model{Harness: map[string]string{"vim": "x"}} }, "unknown harness"},
		{func(c *Config) { c.Models["p:m"] = Model{Harness: map[string]string{"pi": ""}} }, "needs the name"},
		{func(c *Config) { c.Models["p:m"] = Model{Type: "gpu", Harness: map[string]string{"pi": "x"}} }, "type must be"},
		{func(c *Config) {
			c.Models["p:m"] = Model{Harness: map[string]string{"pi": "x"}, Uses: map[string]int{"vram": 1}}
		}, "unknown resource"},
		{func(c *Config) { c.Providers["p"] = Provider{BlockedBy: []string{"tpu"}} }, "blocked_by unknown"},
		{func(c *Config) { c.Harnesses["vim"] = HarnessCfg{} }, "unknown harness"},
		{func(c *Config) {
			c.Roles["explorer"] = Role{Profile: "read-only", Models: RoleModels{{Model: "missing"}}}
		}, "not in the registry"},
		{func(c *Config) {
			c.Roles["explorer"] = Role{Profile: "read-only", Models: RoleModels{{Model: "local:fast-model", Harness: "opencode"}}}
		}, "not turned on for harness opencode"},
		{func(c *Config) { c.Resources["model:x"] = Resource{Kind: "counted", Total: 1} }, "reserved"},
		{func(c *Config) { c.Limits.WhenFull = "maybe" }, "when_full"},
	} {
		c := Default()
		tc.mod(c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want error containing %q, got %v", tc.want, err)
		}
	}
}

func TestAutoLeaseUses(t *testing.T) {
	off, on := false, true
	uses := map[string]int{"cpu.threads": 4}
	for name, tc := range map[string]struct {
		m    Model
		want int
	}{
		"unset":   {Model{Uses: uses}, 1},
		"on":      {Model{Uses: uses, AutoLease: &on}, 1},
		"off":     {Model{Uses: uses, AutoLease: &off}, 0},
		"no uses": {Model{AutoLease: &on}, 0},
	} {
		if got := len(tc.m.LeaseUses()); got != tc.want {
			t.Errorf("%s: %d uses, want %d", name, got, tc.want)
		}
	}
}

func TestValidateBrokers(t *testing.T) {
	c := Default()
	c.Brokers = map[string]Broker{"gpu": {Type: "unswarm"}}
	c.Models["local:m"] = Model{Harness: map[string]string{"pi": "x"}, Managed: &Managed{Broker: "gpu", Runtime: "rt"}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Models["local:m"] = Model{Harness: map[string]string{"pi": "x"}, Managed: &Managed{Broker: "nope", Runtime: "rt"}}
	if c.Validate() == nil {
		t.Fatal("undefined broker accepted")
	}
	c.Models["local:m"] = Model{Harness: map[string]string{"pi": "x"}, Managed: &Managed{Broker: "gpu"}} // runtime defaults to the model name
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	delete(c.Models, "local:m")
	c.Brokers["../x"] = Broker{Type: "unswarm"}
	if c.Validate() == nil {
		t.Fatal("bad broker name accepted")
	}
	delete(c.Brokers, "../x")
	c.Brokers["a"] = Broker{Type: "bogus"}
	if c.Validate() == nil {
		t.Fatal("bad broker type accepted")
	}
}

func TestBrokerIdleStop(t *testing.T) {
	if (Broker{}).IdleStopDur() != 2*time.Minute || (Broker{IdleStop: "30s"}).IdleStopDur() != 30*time.Second {
		t.Fatal("idle stop default or parse wrong")
	}
	c := Default()
	c.Brokers = map[string]Broker{"gpu": {Type: "unswarm", IdleStop: "soon"}}
	if c.Validate() == nil {
		t.Fatal("bad idle_stop accepted")
	}
}
