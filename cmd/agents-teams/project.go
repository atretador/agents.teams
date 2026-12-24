package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/atretador/agents.teams/internal/broker"
	"github.com/atretador/agents.teams/internal/model"
)

const threads = "cpu.threads"

const projectUsage = `usage: project add [folder] [--name N]        register a project (default: the repository you are in)
       project cap <name> <n|none> [--resource R]   what all its sessions may lease together (default R: cpu.threads)
       project rename <name> <new name>
       project rm <name>
       on <name> | off <name>                 may its sessions use subagents
       projects                               list them`

func cmdProjects() error {
	var r broker.ProjectList
	if _, err := call("", "project.list", nil, &r); err != nil {
		return err
	}
	if len(r.Projects) == 0 {
		fmt.Println("no projects yet: sessions register theirs when they first lease, post or delegate, or use `agents-teams project add`")
	} else {
		printProjects(os.Stdout, r.Projects)
	}
	if len(r.Unregistered) > 0 {
		fmt.Println("\nWorking without a project:")
		for _, u := range r.Unregistered {
			how := fmt.Sprintf("agents-teams project add '%s'", u.Dir)
			if u.TooBroad != "" {
				how = "not a project's folder: " + u.TooBroad
			}
			fmt.Printf("  %s  %s   (%s)\n", u.Dir, strings.Join(u.Agents, ", "), how)
		}
	}
	return nil
}

func printProjects(out io.Writer, ps []model.Project) {
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "PROJECT\tLEASED\tSUBAGENTS\tAGENTS\tFOLDER")
	for _, p := range ps {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", p.Name, leasedText(p), map[bool]string{true: "on", false: "off"}[p.Delegate], len(p.Agents), p.Dir)
	}
	w.Flush()
}

// leasedText is what a project leases, against its caps: "cpu.threads 18/24, ram 6".
func leasedText(p model.Project) string {
	res := map[string]bool{threads: true}
	for r := range p.Used {
		res[r] = true
	}
	for r := range p.Caps {
		res[r] = true
	}
	names := make([]string, 0, len(res))
	for r := range res {
		names = append(names, r)
	}
	sort.Strings(names)
	for i, r := range names {
		names[i] = fmt.Sprintf("%s %d", r, p.Used[r])
		if c := p.Caps[r]; c > 0 {
			names[i] += fmt.Sprintf("/%d", c)
			if over := p.Used[r] - c; over > 0 {
				names[i] += fmt.Sprintf(" (%d over)", over)
			}
		}
	}
	return strings.Join(names, ", ")
}

func setProject(params map[string]any) error {
	var p model.Project
	if _, err := call("", "project.set", params, &p); err != nil {
		return err
	}
	printProjects(os.Stdout, []model.Project{p})
	return nil
}

func projectCmd(rest []string) error {
	if len(rest) == 0 {
		return cmdProjects()
	}
	var agent, name, resource *string
	_, pos, err := parse("project", rest[1:], func(fs *flag.FlagSet) {
		agent = agentFlag(fs)
		name = fs.String("name", "", "project name (default: the folder's)")
		resource = fs.String("resource", threads, "counted resource to cap")
	})
	if err != nil {
		return err
	}
	switch {
	case rest[0] == "add" && len(pos) <= 1:
		cwd, _ := os.Getwd()
		dir := ""
		if len(pos) == 1 {
			if dir = pos[0]; !filepath.IsAbs(dir) {
				dir = filepath.Join(cwd, dir)
			}
		} else if *agent == "" { // an agent's own folder is known to the broker
			dir = firstNonEmptyStr(broker.MainCheckout(cwd), cwd)
		}
		var r broker.ProjectRegisterResult
		if _, err := call(*agent, "project.register", map[string]any{"dir": dir, "name": *name}, &r); err != nil {
			return err
		}
		if !r.Registered {
			fmt.Println("already registered:")
		}
		printProjects(os.Stdout, []model.Project{r.Project})
		if *agent != "" {
			fmt.Printf("%s works in %s\n", *agent, r.Yours)
		}
		return nil
	case rest[0] == "cap" && len(pos) == 2:
		n := 0
		if pos[1] != "none" {
			if n, err = strconv.Atoi(pos[1]); err != nil || n < 0 {
				return fmt.Errorf("the cap must be a number, or none; got %q", pos[1])
			}
		}
		return setProject(map[string]any{"name": pos[0], "caps": map[string]int{*resource: n}})
	case rest[0] == "rename" && len(pos) == 2:
		return setProject(map[string]any{"name": pos[0], "rename": pos[1]})
	case rest[0] == "rm" && len(pos) == 1:
		_, err := call("", "project.remove", map[string]any{"name": pos[0]}, nil)
		if err == nil {
			fmt.Printf("removed %s; its sessions have to register it again to lease, post or delegate\n", pos[0])
		}
		return err
	}
	return fmt.Errorf("%s", projectUsage)
}
