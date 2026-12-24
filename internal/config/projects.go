package config

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// Project is a codebase the broker keeps accounts for: what its sessions and workers may lease
// together, and whether they may delegate. An agent belongs to the project its folder is in
// (see broker/projects.go).
type Project struct {
	Dir string `toml:"dir" json:"dir"`
	// Delegate lets its sessions and workers hand work to subagents. Grants and policy rules still
	// decide which ones. Left out of the file = policy.new_projects_delegate.
	Delegate bool `toml:"delegate" json:"delegate"`
	// Caps limit what all its sessions and workers lease together, per counted resource, e.g.
	// {"cpu.threads" = 24}. A resource that is not listed (or 0) is limited only by the machine.
	Caps map[string]int `toml:"caps,omitempty" json:"caps,omitempty"`
}

// CheckProjectName says what is wrong with a project name: it has to fit on one line of a table and
// be typed on a command line.
func CheckProjectName(n string) error {
	switch {
	case strings.TrimSpace(n) == "":
		return fmt.Errorf("a project needs a name")
	case n != strings.TrimSpace(n):
		return fmt.Errorf("a project name may not start or end with a space")
	case utf8.RuneCountInString(n) > 64:
		return fmt.Errorf("a project name may have at most 64 characters")
	case strings.HasPrefix(n, "-"):
		return fmt.Errorf("a project name may not start with '-'")
	case strings.ContainsFunc(n, func(r rune) bool { return !unicode.IsPrint(r) }):
		return fmt.Errorf("a project name may only have printable characters")
	}
	return nil
}

// fillProjects gives projects what the file leaves out. policy.master was one delegation switch for
// everybody; each project has its own now, and a file that still has the old key keeps its value as
// the one new projects start with.
func (c *Config) fillProjects(text string, md toml.MetaData) {
	if md.IsDefined("policy", "master") && !md.IsDefined("policy", "new_projects_delegate") {
		var old struct{ Policy struct{ Master bool } }
		if _, err := toml.Decode(text, &old); err == nil {
			c.Policy.NewProjectsDelegate = old.Policy.Master
		}
	}
	for n, p := range c.Projects {
		if !md.IsDefined("projects", n, "delegate") {
			p.Delegate = c.Policy.NewProjectsDelegate
			c.Projects[n] = p
		}
	}
}

func (c *Config) validateProjects() error {
	names := make([]string, 0, len(c.Projects))
	for n := range c.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	at := map[string]string{} // folder -> project
	for _, n := range names {
		p := c.Projects[n]
		if err := CheckProjectName(n); err != nil {
			return fmt.Errorf("projects.%q: %v", n, err)
		}
		if !filepath.IsAbs(p.Dir) {
			return fmt.Errorf("projects.%q: dir must be an absolute path, got %q", n, p.Dir)
		}
		d := filepath.Clean(p.Dir)
		if o, ok := at[d]; ok {
			return fmt.Errorf("projects %q and %q have the same dir (%s)", o, n, d)
		}
		at[d] = n
		for res, amt := range p.Caps {
			r, ok := c.Resources[res]
			if !ok {
				return fmt.Errorf("projects.%q: caps unknown resource %q", n, res)
			}
			if r.Kind != "counted" {
				return fmt.Errorf("projects.%q: caps %q, which is not a counted resource", n, res)
			}
			if amt < 0 {
				return fmt.Errorf("projects.%q: the cap on %s must be 0 (none) or more", n, res)
			}
		}
	}
	return nil
}
