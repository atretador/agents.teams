package broker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	d := filepath.Join(parts...)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

// mkrepo makes a git repository with one commit, so worktrees can be added to it.
func mkrepo(t *testing.T, parts ...string) string {
	t.Helper()
	d := mkdir(t, parts...)
	git(t, d, "init", "-q")
	git(t, d, "commit", "-q", "--allow-empty", "-m", "first")
	return d
}

func session(t *testing.T, b *Broker, dir string) string {
	t.Helper()
	id, err := b.Register(RegisterParams{Harness: "claude", Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func code(err error) string {
	var e *Err
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func ops(t *testing.T, b *Broker) []model.Post {
	t.Helper()
	ps, err := b.ChannelRead("ops", 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func opsWith(t *testing.T, b *Broker, text string) []model.Post {
	t.Helper()
	var out []model.Post
	for _, p := range ops(t, b) {
		if strings.Contains(p.Text, text) {
			out = append(out, p)
		}
	}
	return out
}

func TestMainCheckout(t *testing.T) {
	root := t.TempDir()
	game := mkrepo(t, root, "game")
	sub := mkdir(t, game, "src", "deep")
	wt := filepath.Join(root, "game-worktrees", "feature")
	git(t, game, "worktree", "add", "-q", wt)
	inWT := mkdir(t, wt, "src")
	// a repository inside another one is a checkout of its own, as a submodule or on its own
	lib := mkrepo(t, root, "lib")
	git(t, game, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "vendor/lib")
	// a worktree of a bare repository has no main checkout to go to
	bare := filepath.Join(root, "site.git")
	git(t, root, "clone", "-q", "--bare", game, bare)
	bareWT := filepath.Join(root, "site-main")
	git(t, bare, "worktree", "add", "-q", bareWT)

	// an empty .git folder is not a repository; what is below it belongs to the one further up, if any
	stray := mkdir(t, game, "stray")
	mkdir(t, stray, ".git")
	notARepo := mkdir(t, root, "plain", "deep")
	mkdir(t, root, "plain", ".git")

	for _, tc := range []struct{ dir, want string }{
		{game, game}, {sub, game}, {wt, game}, {inWT, game}, {stray, game}, {notARepo, ""},
		{filepath.Join(game, "vendor", "lib"), filepath.Join(game, "vendor", "lib")},
		{bareWT, bareWT}, {root, ""},
	} {
		if got := MainCheckout(tc.dir); got != tc.want {
			t.Errorf("MainCheckout(%s) = %q, want %q", tc.dir, got, tc.want)
		}
	}
}

func TestWhichProjectAnAgentIsIn(t *testing.T) {
	root := t.TempDir()
	game := mkrepo(t, root, "game")
	wt := filepath.Join(root, "game-worktrees", "feature")
	git(t, game, "worktree", "add", "-q", wt)
	tools := mkdir(t, game, "tools")
	lookalike := mkdir(t, root, "game2")
	link := filepath.Join(root, "link")
	if err := os.Symlink(game, link); err != nil {
		t.Fatal(err)
	}
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		c.Projects["game"] = config.Project{Dir: game, Delegate: true}
		c.Projects["tools"] = config.Project{Dir: tools, Delegate: true}
	})
	in := func(id string) string {
		for _, a := range b.Agents(false) {
			if a.ID == id {
				return a.Project
			}
		}
		return "(gone)"
	}
	for _, tc := range []struct{ dir, want string }{
		{game, "game"}, {mkdir(t, game, "src"), "game"}, {wt, "game"}, {link, "game"},
		{tools, "tools"}, // the closest registered folder wins
		{lookalike, ""},  // the same beginning of the path is not the same folder
	} {
		if got := in(session(t, b, tc.dir)); got != tc.want {
			t.Errorf("%s is in %q, want %q", tc.dir, got, tc.want)
		}
	}
	// a worker belongs to the project its task is for, though it runs somewhere else
	me := session(t, b, game)
	ads["pi"].ask = true // it stays busy
	r, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "x"})
	if err != nil || r.State != "running" {
		t.Fatalf("delegate = %+v %v", r, err)
	}
	waitFor(t, "worker", func() bool { return len(b.Questions()) == 1 })
	worker := b.Questions()[0].From
	b.mu.Lock()
	b.agents[worker].Cwd = "/elsewhere/worktrees/game-t-1"
	b.mu.Unlock()
	if got := in(worker); got != "game" {
		t.Errorf("worker is in %q", got)
	}
	if tk, _, _, _ := b.TaskGet(r.TaskID); tk.Project != "game" {
		t.Errorf("card is in %q", tk.Project)
	}
	if p, err := b.Post(worker, "ops", "starting a long build"); err != nil || p.Project != "game" {
		t.Errorf("a worker's post = %+v %v", p, err)
	}
}

// An agent needs a project to lease, post or delegate, and can register its own.
func TestAgentsNeedAProjectAndRegisterIt(t *testing.T) {
	root := t.TempDir()
	site := mkrepo(t, root, "site")
	b, _ := newTestBroker(t)
	b.mu.Lock()
	b.cfg.Policy.NewProjectsDelegate = true
	b.mu.Unlock()
	me := session(t, b, mkdir(t, site, "web"))
	tk, _ := b.TaskCreate("user", TaskCreateParams{Title: "a card"})

	tries := map[string]func() error{
		"lease": func() error {
			_, err := b.LeaseAcquire(me, LeaseParams{Resource: "cpu.threads", Amount: 1})
			return err
		},
		"post":    func() error { _, err := b.Post(me, "ops", "hello"); return err },
		"comment": func() error { _, err := b.TaskComment(me, tk.ID, "hello"); return err },
		"card":    func() error { _, err := b.TaskCreate(me, TaskCreateParams{Title: "x"}); return err },
		"delegate": func() error {
			_, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "x"})
			return err
		},
	}
	for what, try := range tries {
		err := try()
		if code(err) != "no_project" || !strings.Contains(err.Error(), "at_project_register") || !strings.Contains(err.Error(), "project add --agent "+me) {
			t.Errorf("%s without a project: %v", what, err)
		}
	}
	if g, _ := b.Guide(me); g.Project != nil || g.Enabled || !strings.Contains(g.Guidance, "at_project_register") {
		t.Fatalf("guide = %+v", g)
	}
	if l := b.Projects(); len(l.Unregistered) != 1 || l.Unregistered[0].Dir != site || l.Unregistered[0].Agents[0] != me {
		t.Fatalf("unregistered = %+v", l.Unregistered)
	}

	// no arguments: the whole repository, under its folder's name, with no caps
	r, err := b.ProjectRegister(me, ProjectRegisterParams{})
	if err != nil || !r.Registered || r.Yours != "site" || r.Project.Dir != site || len(r.Project.Caps) != 0 || !r.Project.Delegate {
		t.Fatalf("register = %+v %v", r, err)
	}
	if ps := opsWith(t, b, me+" registered project site"); len(ps) != 1 || ps[0].Project != "site" {
		t.Fatalf("post = %+v", ps)
	}
	for what, try := range tries {
		if err := try(); err != nil {
			t.Errorf("%s with a project: %v", what, err)
		}
	}
	// it is in the config file, where the user can manage it
	if c, _, err := config.Load(); err != nil || c.Projects["site"].Dir != site {
		t.Fatalf("config file = %+v %v", c.Projects, err)
	}
	// again, and from another session of the same project: nothing new
	if r, err := b.ProjectRegister(session(t, b, site), ProjectRegisterParams{Name: "other"}); err != nil || r.Registered || r.Project.Name != "site" {
		t.Fatalf("again = %+v %v", r, err)
	}
	// new projects start with the switch the user chose for them
	b.mu.Lock()
	b.cfg.Policy.NewProjectsDelegate = false
	b.mu.Unlock()
	shop := mkrepo(t, root, "shop")
	if r, _ := b.ProjectRegister(session(t, b, shop), ProjectRegisterParams{}); r.Project.Delegate {
		t.Fatalf("shop = %+v", r)
	}
	// a name can only be used once
	if _, err := b.ProjectRegister(session(t, b, mkrepo(t, root, "old", "shop")), ProjectRegisterParams{}); code(err) != "conflict" || !strings.Contains(err.Error(), "another name") {
		t.Fatalf("taken name: %v", err)
	}
	// the user needs no project
	if _, err := b.Post("user", "ops", "hello"); err != nil {
		t.Fatal(err)
	}
	if l, err := b.LeaseAcquire("user", LeaseParams{Resource: "cpu.threads", Amount: 1, ProjectDir: site}); err != nil || l.Lease.Project != "site" {
		t.Fatalf("the user's lease counts for the folder it was taken in: %+v %v", l, err)
	}
}

// A session started in the home folder names the project it works on; one started in a project stays in it.
func TestSessionOutsideItsProject(t *testing.T) {
	b, ads := newTestBroker(t)
	home, _ := os.UserHomeDir()
	src := mkdir(t, home, "src")
	game := mkrepo(t, src, "game")
	me := session(t, b, home)
	if _, err := b.LeaseAcquire(me, LeaseParams{Resource: "cpu.threads", Amount: 1}); code(err) != "no_project" || !strings.Contains(err.Error(), "home folder") || !strings.Contains(err.Error(), "project add <folder> --agent "+me) {
		t.Fatalf("lease = %v", err)
	}
	if _, err := b.ProjectRegister(me, ProjectRegisterParams{}); code(err) != "bad_request" || !strings.Contains(err.Error(), "home folder") {
		t.Fatalf("the home folder became a project: %v", err)
	}
	r, err := b.ProjectRegister(me, ProjectRegisterParams{Dir: game})
	if err != nil || !r.Registered || r.Yours != "game" {
		t.Fatalf("register = %+v %v", r, err)
	}
	if l, err := b.LeaseAcquire(me, LeaseParams{Resource: "cpu.threads", Amount: 1}); err != nil || l.Lease.Project != "game" {
		t.Fatalf("lease = %+v %v", l, err)
	}
	// one that did not say where it works is asked for the folder too
	lost := session(t, b, "")
	if _, err := b.Post(lost, "ops", "x"); code(err) != "no_project" || !strings.Contains(err.Error(), "does not know which folder") || strings.Contains(err.Error(), "home folder") {
		t.Fatalf("no folder: %v", err)
	}
	if r, err := b.ProjectRegister(lost, ProjectRegisterParams{Dir: game}); err != nil || r.Yours != "game" {
		t.Fatalf("register without a folder of its own = %+v %v", r, err)
	}
	// its tasks run in the project, not in the home folder
	yes := true
	b.ProjectSet(ProjectSetParams{Name: "game", Delegate: &yes})
	if d, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "x"}); err != nil || d.State != "running" {
		t.Fatalf("delegate = %+v %v", d, err)
	}
	waitFor(t, "worker", func() bool { ads["pi"].mu.Lock(); defer ads["pi"].mu.Unlock(); return len(ads["pi"].specs) == 1 })
	if got := ads["pi"].specs[0].Cwd; got != game {
		t.Fatalf("worker ran in %s", got)
	}
	// a folder that holds registered projects would swallow the unregistered ones beside them
	if _, err := b.ProjectRegister(session(t, b, src), ProjectRegisterParams{}); code(err) != "bad_request" || !strings.Contains(err.Error(), "holds the project game") {
		t.Fatalf("parent folder: %v", err)
	}
	// a session in a project may register another one, and stays where it is
	site := mkrepo(t, src, "site")
	other := session(t, b, game)
	if r, err := b.ProjectRegister(other, ProjectRegisterParams{Dir: site}); err != nil || !r.Registered || r.Project.Name != "site" || r.Yours != "game" {
		t.Fatalf("from inside another project = %+v %v", r, err)
	}
	// the one that named its project keeps it over a rename
	if _, err := b.ProjectSet(ProjectSetParams{Name: "game", Rename: "The Game"}); err != nil {
		t.Fatal(err)
	}
	if l, err := b.LeaseAcquire(me, LeaseParams{Resource: "cpu.threads", Amount: 1}); err != nil || l.Lease.Project != "The Game" || l.Available.Project.Used != 2 {
		t.Fatalf("after the rename = %+v %v", l, err)
	}
	if ps := opsWith(t, b, "registered project game"); len(ps) != 1 || ps[0].Project != "The Game" {
		t.Fatalf("old posts should follow the rename: %+v", ps)
	}
}

// The delegation switch is per project, and holds for the project the caller is in and the one the work is in.
func TestDelegationSwitchPerProject(t *testing.T) {
	root := t.TempDir()
	game, site := mkrepo(t, root, "game"), mkrepo(t, root, "site")
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		c.Projects["game"] = config.Project{Dir: game, Delegate: true}
		c.Projects["site"] = config.Project{Dir: site}
	})
	gamer, webber := session(t, b, game), session(t, b, site)
	state := func(who, dir string) DelegateResult {
		t.Helper()
		r, err := b.Delegate(who, DelegateParams{Role: "explorer", Task: "x", ProjectDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := state(webber, ""); r.State != "denied" || !strings.Contains(r.Reason, "site") {
		t.Fatalf("site is off: %+v", r)
	}
	if r := state(webber, game); r.State != "denied" || !strings.Contains(r.Reason, "site") {
		t.Fatalf("a session of site, into game: %+v", r)
	}
	if r := state(gamer, site); r.State != "denied" || !strings.Contains(r.Reason, "site") {
		t.Fatalf("a session of game, into site: %+v", r)
	}
	if _, err := b.Delegate(gamer, DelegateParams{Role: "explorer", Task: "x", ProjectDir: mkdir(t, root, "new")}); code(err) != "no_project" || !strings.Contains(err.Error(), "dir = "+filepath.Join(root, "new")) {
		t.Fatalf("into a folder nobody registered: %v", err)
	}
	if r := state(gamer, ""); r.State != "running" {
		t.Fatalf("game is on: %+v", r)
	}
	waitFor(t, "the first worker is done", func() bool { ts := b.TaskList(model.TaskDone, 0); return len(ts) == 1 })
	// the user is not held to it
	if r := state("user", site); r.State != "running" {
		t.Fatalf("the user into site: %+v", r)
	}
	waitFor(t, "both workers", func() bool { ads["pi"].mu.Lock(); defer ads["pi"].mu.Unlock(); return len(ads["pi"].specs) == 2 })
	on := true
	if _, err := b.ProjectSet(ProjectSetParams{Name: "site", Delegate: &on}); err != nil {
		t.Fatal(err)
	}
	if ps := opsWith(t, b, "site: may use subagents now"); len(ps) != 1 || ps[0].Project != "site" {
		t.Fatalf("posts = %+v", ps)
	}
	if g, _ := b.Guide(webber); !g.Enabled || g.Project.Name != "site" || len(g.Roles) == 0 {
		t.Fatalf("guide = %+v", g)
	}
}

func TestProjectCapInLeaseAnswers(t *testing.T) {
	root := t.TempDir()
	game, site := mkrepo(t, root, "game"), mkrepo(t, root, "site")
	b, _ := newTestBrokerWith(t, func(c *config.Config) {
		c.Resources["cpu.threads"] = config.Resource{Kind: "counted", Total: 40, Reserved: 4}
		c.Projects["game"] = config.Project{Dir: game, Caps: map[string]int{"cpu.threads": 18}}
		c.Projects["site"] = config.Project{Dir: site}
	})
	one, two, webber := session(t, b, game), session(t, b, game), session(t, b, site)
	threads := func(who string, n, least int) LeaseResult {
		t.Helper()
		r, err := b.LeaseAcquire(who, LeaseParams{Resource: "cpu.threads", Amount: n, Min: least, Reason: "tests", TTLS: 3600})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// every answer says what is left for the project and on the machine
	r := threads(one, 11, 0)
	if !r.Granted || r.Lease.Project != "game" || r.Available.Free != 7 || r.Available.Project.Used != 11 || r.Available.Project.Cap != 18 || r.Available.Machine != (model.MachineRoom{Total: 36, Used: 11, Free: 25}) {
		t.Fatalf("first = %+v %+v", r, r.Available)
	}
	if ps := opsWith(t, b, "tests"); len(ps) != 1 || !strings.HasSuffix(ps[0].Text, "· game 11/18") || ps[0].Project != "game" {
		t.Fatalf("the post should carry the project's total: %+v", ps)
	}
	web := threads(webber, 10, 0)
	if !web.Granted || web.Available.Project.Cap != 0 || web.Available.Free != 15 {
		t.Fatalf("no cap: the machine decides: %+v %+v", web, web.Available)
	}
	threads(two, 7, 0)
	full := threads(two, 2, 0)
	if full.Granted || full.Reason != "game is at its cap: 18 of 18 cpu.threads" || full.Available.Free != 0 || full.Available.Machine.Free != 8 {
		t.Fatalf("at the cap = %+v %+v", full, full.Available)
	}
	if len(full.Holders) != 2 { // not site's lease: it is not in the way
		t.Fatalf("holders = %+v", full.Holders)
	}
	if r := threads(webber, 9, 0); r.Granted || !strings.Contains(r.Reason, "the machine has 8 of 36") || len(r.Holders) != 3 {
		t.Fatalf("machine full = %+v", r)
	}

	// raising the cap: one post, and the next answer has the new number
	before := len(ops(t, b))
	if _, err := b.ProjectSet(ProjectSetParams{Name: "game", Caps: map[string]int{"cpu.threads": 24}}); err != nil {
		t.Fatal(err)
	}
	if ps := ops(t, b)[before:]; len(ps) != 1 || !strings.Contains(ps[0].Text, "game: cpu.threads cap 18 → 24 (18 in use, 6 free)") || ps[0].Project != "game" {
		t.Fatalf("posts = %+v", ps)
	}
	if r := threads(two, 2, 0); !r.Granted || r.Available.Project.Used != 20 || r.Available.Project.Cap != 24 {
		t.Fatalf("after raising = %+v", r)
	}
	// other config changes say nothing about projects
	before = len(ops(t, b))
	if _, err := b.ConfigSet("limits.max_spawned", []byte("9")); err != nil {
		t.Fatal(err)
	}
	if ps := ops(t, b)[before:]; len(ps) != 0 {
		t.Fatalf("unrelated change posted %+v", ps)
	}

	// lowering it takes nothing away; the holders are told in their next answer and can give part back
	b.ProjectSet(ProjectSetParams{Name: "game", Caps: map[string]int{"cpu.threads": 12}})
	if ps := opsWith(t, b, "cap 24 → 12"); len(ps) != 1 || !strings.Contains(ps[0].Text, "20 in use, 8 over: "+one+" ×11, "+two+" ×9") {
		t.Fatalf("posts = %+v", ps)
	}
	n, err := b.LeaseRenew(one, r.Lease.ID, 3600, 0)
	if err != nil || n.Amount != 11 || !strings.Contains(n.Available.Note, "8 more than its cap of 12") {
		t.Fatalf("renew = %+v %v", n, err)
	}
	n, err = b.LeaseRenew(one, r.Lease.ID, 0, 3)
	if err != nil || n.Amount != 3 || n.Available.Note != "" || n.Available.Project.Used != 12 {
		t.Fatalf("give back = %+v %+v %v", n, n.Available, err)
	}
	if ps := opsWith(t, b, "×11 → ×3 by "+one); len(ps) != 1 {
		t.Fatalf("posts = %+v", ops(t, b))
	}
	if _, err := b.LeaseRenew(two, r.Lease.ID, 0, 1); code(err) != "denied" {
		t.Fatalf("somebody else's lease: %v", err)
	}
	if _, err := b.LeaseRenew(one, r.Lease.ID, 0, 9); code(err) != "bad_request" {
		t.Fatalf("growing by renewing: %v", err)
	}
	if g, _ := b.Guide(one); g.Project.Used["cpu.threads"] != 12 || !strings.Contains(g.LeasesHint, "All sessions of game together may lease 12 cpu.threads (12 in use, 0 free)") {
		t.Fatalf("guide = %+v %q", g.Project, g.LeasesHint)
	}

	// 0 takes the cap away again
	p, err := b.ProjectSet(ProjectSetParams{Name: "game", Caps: map[string]int{"cpu.threads": 0}})
	if err != nil || len(p.Caps) != 0 || len(opsWith(t, b, "cap 12 → none")) != 1 {
		t.Fatalf("no cap = %+v %v", p, err)
	}
	// a removed project no longer holds anybody to anything; registered again, its leases count again
	if err := b.ProjectRemove("game"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.LeaseAcquire(one, LeaseParams{Resource: "cpu.threads", Amount: 1}); code(err) != "no_project" {
		t.Fatalf("removed: %v", err)
	}
	if again, err := b.ProjectRegister(two, ProjectRegisterParams{}); err != nil || again.Project.Used["cpu.threads"] != 12 {
		t.Fatalf("registered again = %+v %v", again, err)
	}
}

// What a local model's engine reserves counts for the machine: one worker on it would otherwise use up a
// small project's cap.
func TestLocalModelDoesNotUseUpTheCap(t *testing.T) {
	b, ads := newTestBrokerWith(t, func(c *config.Config) {
		capacityConfig(c)
		c.Resources["cpu.threads"] = config.Resource{Kind: "counted", Total: 40}
		pv := c.Providers["localprov"]
		pv.Uses = map[string]int{"cpu.threads": 14}
		c.Providers["localprov"] = pv
		c.Projects["proj"] = config.Project{Dir: "/proj", Delegate: true, Caps: map[string]int{"cpu.threads": 8}}
	})
	ads["pi"].ask = true
	me := session(t, b, "/proj")
	if r, err := b.Delegate(me, DelegateParams{Role: "explorer", Task: "x"}); err != nil || r.State != "running" {
		t.Fatalf("delegate = %+v %v", r, err)
	}
	waitFor(t, "worker", func() bool { return len(b.Questions()) == 1 })
	r, err := b.LeaseAcquire(me, LeaseParams{Resource: "cpu.threads", Amount: 8})
	if err != nil || !r.Granted || r.Available.Project.Used != 8 || r.Available.Machine.Used != 22 {
		t.Fatalf("lease beside a local worker = %+v %+v %v", r, r.Available, err)
	}
	_, ls := b.LeaseStatus()
	for _, l := range ls {
		if l.Auto {
			if _, err := b.LeaseRenew(me, l.ID, 60, 0); code(err) != "denied" { // it would end after a minute
				t.Fatalf("renewed the broker's own lease %s: %v", l.ID, err)
			}
		}
	}
}

// A restarted broker still knows what running sessions hold; counting from 0 would lease it out twice.
func TestLeasesSurviveRestart(t *testing.T) {
	b, _ := newTestBrokerWith(t, func(c *config.Config) {
		c.Resources["cpu.threads"] = config.Resource{Kind: "counted", Total: 40}
		c.Projects["proj"] = config.Project{Dir: "/proj", Caps: map[string]int{"cpu.threads": 10}}
	})
	live, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj", Pid: os.Getpid()})
	gone, _ := b.Register(RegisterParams{Harness: "claude", Cwd: "/proj", Pid: 2147483000}) // no such process
	mine, err := b.LeaseAcquire(live, LeaseParams{Resource: "cpu.threads", Amount: 6, Reason: "suite", TTLS: 7200})
	if err != nil {
		t.Fatal(err)
	}
	theirs, _ := b.LeaseAcquire(gone, LeaseParams{Resource: "cpu.threads", Amount: 3})
	if !mine.Granted || !theirs.Granted {
		t.Fatalf("setup: %+v %+v", mine, theirs)
	}
	cfg, raw := b.ConfigGet()
	opts := b.opts
	b.Close()
	opts.Config, opts.ConfigRaw = cfg, raw
	b2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	_, ls := b2.LeaseStatus()
	if len(ls) != 1 || ls[0].ID != mine.Lease.ID || ls[0].Amount != 6 || ls[0].Project != "proj" || !ls[0].ExpiresAt.Equal(mine.Lease.ExpiresAt) {
		t.Fatalf("after the restart = %+v", ls)
	}
	// the cap counts it, the session can renew it, and ids go on where they stopped
	r, err := b2.LeaseAcquire(live, LeaseParams{Resource: "cpu.threads", Amount: 8, Min: 1})
	if err != nil || !r.Granted || r.Lease.Amount != 4 || r.Lease.ID == theirs.Lease.ID {
		t.Fatalf("new lease = %+v %v", r, err)
	}
	if n, err := b2.LeaseRenew(live, mine.Lease.ID, 60, 0); err != nil || n.Amount != 6 {
		t.Fatalf("renew = %+v %v", n, err)
	}
}

// Agents now change config.toml too. They must not write over an edit the user is making by hand.
func TestRegisteringKeepsHandEdits(t *testing.T) {
	root := t.TempDir()
	b, _ := newTestBroker(t)
	edit := func(f func(string) string) {
		t.Helper()
		raw, err := os.ReadFile(config.Path())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config.Path(), []byte(f(string(raw))), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Hour) // later than the last look, whatever the clock's resolution
		os.Chtimes(config.Path(), at, at)
	}
	// saved a moment ago and not picked up yet: it is kept
	edit(func(s string) string { return strings.Replace(s, "max_spawned = 8", "max_spawned = 21", 1) })
	if _, err := b.ProjectRegister(session(t, b, mkrepo(t, root, "a")), ProjectRegisterParams{}); err != nil {
		t.Fatal(err)
	}
	if c, _, err := config.Load(); err != nil || c.Limits.MaxSpawned != 21 || c.Projects["a"].Dir == "" {
		t.Fatalf("config = %+v %v", c, err)
	}
	// half finished: nothing is written until it is right again
	edit(func(s string) string { return s + "\n[limits\n" })
	broken, _ := os.ReadFile(config.Path())
	other := session(t, b, mkrepo(t, root, "b"))
	if _, err := b.ProjectRegister(other, ProjectRegisterParams{}); code(err) != "conflict" || !strings.Contains(err.Error(), "has errors") {
		t.Fatalf("registered over a broken file: %v", err)
	}
	if now, _ := os.ReadFile(config.Path()); string(now) != string(broken) {
		t.Fatal("the user's unfinished edit was written over")
	}
	edit(func(s string) string { return strings.TrimSuffix(s, "\n[limits\n") })
	os.Chtimes(config.Path(), time.Now().Add(2*time.Hour), time.Now().Add(2*time.Hour))
	if _, err := b.ProjectRegister(other, ProjectRegisterParams{}); err != nil {
		t.Fatalf("after the fix: %v", err)
	}
}

// A cap changed in the config file is posted like any other.
func TestCapChangedInTheFile(t *testing.T) {
	b, _ := newTestBrokerWith(t, func(c *config.Config) {
		c.Resources["cpu.threads"] = config.Resource{Kind: "counted", Total: 40}
		c.Projects["proj"] = config.Project{Dir: "/proj", Delegate: true}
	})
	c, _, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	c.Projects["proj"] = config.Project{Dir: "/proj", Delegate: true, Caps: map[string]int{"cpu.threads": 8}}
	if err := config.Save(c); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	os.Chtimes(config.Path(), at, at)
	b.checkConfigFile()
	if ps := opsWith(t, b, "proj: cpu.threads cap none → 8"); len(ps) != 1 {
		t.Fatalf("posts = %+v", ops(t, b))
	}
}
