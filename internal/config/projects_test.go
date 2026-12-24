package config

import (
	"strings"
	"testing"
)

const projectsTOML = `
[resources."cpu.threads"]
kind = "counted"
total = 40
[resources.gpu]
kind = "exclusive"
total = 1
`

func TestProjectsRoundTrip(t *testing.T) {
	d := Default()
	d.Resources["cpu.threads"] = Resource{Kind: "counted", Total: 40}
	d.Projects["agents.teams"] = Project{Dir: "/src/agents.teams", Delegate: true}
	d.Projects["Big Game"] = Project{Dir: "/src/big-game", Caps: map[string]int{"cpu.threads": 8}}
	s, err := Encode(d)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(s)
	if err != nil {
		t.Fatalf("%v\n%s", err, s)
	}
	if p := c.Projects["agents.teams"]; p.Dir != "/src/agents.teams" || !p.Delegate || len(p.Caps) != 0 {
		t.Fatalf("agents.teams = %+v", p)
	}
	// delegate = false is written, so it is not taken for "left out" when the default is on
	if p := c.Projects["Big Game"]; p.Delegate || p.Caps["cpu.threads"] != 8 || !c.Policy.NewProjectsDelegate {
		t.Fatalf("Big Game = %+v", p)
	}
}

// policy.master was the one delegation switch. A file that still has it keeps its meaning: whoever had
// delegation off does not find it on in every project after an upgrade.
func TestOldMasterSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		v := map[bool]string{false: "false", true: "true"}[on]
		c, err := Parse(projectsTOML + "[policy]\nmaster = " + v + "\n[projects.A]\ndir = \"/a\"\n[projects.B]\ndir = \"/b\"\ndelegate = true\n")
		if err != nil {
			t.Fatal(err)
		}
		if c.Policy.NewProjectsDelegate != on || c.Projects["A"].Delegate != on || !c.Projects["B"].Delegate {
			t.Fatalf("master = %v: default %v, A %v, B %v", on, c.Policy.NewProjectsDelegate, c.Projects["A"].Delegate, c.Projects["B"].Delegate)
		}
		s, _ := Encode(c)
		if strings.Contains(s, "master") {
			t.Fatalf("the old key is written back:\n%s", s)
		}
	}
	// once the new key is there, it wins
	c, err := Parse("[policy]\nmaster = true\nnew_projects_delegate = false\n")
	if err != nil || c.Policy.NewProjectsDelegate {
		t.Fatalf("new key should win: %+v %v", c, err)
	}
}

func TestProjectsValidation(t *testing.T) {
	for name, tc := range map[string]struct{ toml, want string }{
		"relative dir":    {"[projects.A]\ndir = \"src/a\"", "absolute"},
		"no dir":          {"[projects.A]", "absolute"},
		"same dir twice":  {"[projects.A]\ndir = \"/a\"\n[projects.B]\ndir = \"/a/\"", "same dir"},
		"unknown cap":     {"[projects.A]\ndir = \"/a\"\ncaps = { cores = 4 }", "unknown resource"},
		"exclusive cap":   {"[projects.A]\ndir = \"/a\"\ncaps = { gpu = 1 }", "not a counted"},
		"negative cap":    {"[projects.A]\ndir = \"/a\"\ncaps = { \"cpu.threads\" = -1 }", "0 (none) or more"},
		"blank name":      {"[projects.\" \"]\ndir = \"/a\"", "needs a name"},
		"line break":      {"[projects.\"a\\nb\"]\ndir = \"/a\"", "printable"},
		"looks like flag": {"[projects.\"--rm\"]\ndir = \"/a\"", "may not start with"},
	} {
		if _, err := Parse(projectsTOML + tc.toml); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
	// a cap above what the machine has does no harm: the machine's total still holds
	if _, err := Parse(projectsTOML + "[projects.A]\ndir = \"/a\"\ncaps = { \"cpu.threads\" = 400 }"); err != nil {
		t.Fatal(err)
	}
}
