package broker

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
)

// Projects. An agent belongs to the registered project its folder is in, and needs one to lease, post
// or delegate: its leases count against the project's caps, and the project's switch says whether it
// may use subagents. An agent in a folder nobody registered yet does that itself (ProjectRegister);
// caps, the delegation switch, renaming and removing are the user's.

// ---- which project a folder is in ----

// place is where a folder really is: its path without symlinks, and the main checkout of the git
// repository it is in ("" outside one). Worktrees usually live outside their project's folder, so
// their project is found through the main checkout.
type place struct{ real, checkout string }

// placeLocked remembers what it found: it is asked for every agent and card of every listing.
func (b *Broker) placeLocked(dir string) place {
	if !filepath.IsAbs(dir) { // an agent that did not say where it works
		return place{}
	}
	if p, ok := b.places[dir]; ok {
		return p
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return place{real: filepath.Clean(dir)} // not there (any more, or yet): look again next time
	}
	p := place{real: real, checkout: MainCheckout(real)}
	b.places[dir] = p
	return p
}

// MainCheckout returns the main checkout of the git repository dir is in, also when dir is in one of its
// linked worktrees, and "" outside a repository. It reads git's own files (gitrepository-layout(5))
// instead of running git, because the broker asks while it holds its lock.
func MainCheckout(dir string) string {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		dotgit := filepath.Join(d, ".git")
		if fi, err := os.Stat(dotgit); err == nil && !fi.IsDir() {
			return checkoutOfFile(d, dotgit)
		}
		if _, err := os.Stat(filepath.Join(dotgit, "HEAD")); err == nil { // like git, pass over a stray folder of that name
			return d
		}
		if d == filepath.Dir(d) {
			return ""
		}
	}
}

// checkoutOfFile resolves a checkout whose .git is a file naming the real git directory: a linked
// worktree (its main checkout) or a submodule (a checkout of its own).
func checkoutOfFile(d, dotgit string) string {
	raw, err := os.ReadFile(dotgit)
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if err != nil || !ok {
		return d
	}
	gitdir = absFrom(d, gitdir)
	if raw, err = os.ReadFile(filepath.Join(gitdir, "commondir")); err != nil {
		return d // only linked worktrees have one
	}
	common := absFrom(gitdir, string(raw))
	if filepath.Base(common) != ".git" {
		return d // a worktree of a bare repository: there is no main checkout
	}
	return filepath.Dir(common)
}

func absFrom(base, p string) string {
	if p = strings.TrimSpace(p); filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// within reports whether dir is parent or below it.
func within(dir, parent string) bool {
	return dir == parent || strings.HasPrefix(dir, strings.TrimSuffix(parent, "/")+"/")
}

// projectOfDirLocked returns the registered project dir is in ("" = none): the closest one above it, or
// above its repository's main checkout.
func (b *Broker) projectOfDirLocked(dir string) string {
	if dir == "" {
		return ""
	}
	at := b.placeLocked(dir)
	name, best := "", 0
	for n, p := range b.cfg.Projects {
		pd := b.placeLocked(p.Dir).real
		if !within(at.real, pd) && (at.checkout == "" || !within(at.checkout, pd)) {
			continue
		}
		if len(pd) > best || len(pd) == best && n < name {
			name, best = n, len(pd)
		}
	}
	return name
}

// projectOfLocked returns the project an agent works in, "" when it has none. A worker's is its task's
// project (it runs in a worktree elsewhere). A session's is the one its folder is in; only when the
// folder is in none does the one it named itself count, so that a session started in the home folder can
// work on a project while one started in a project stays with it.
func (b *Broker) projectOfLocked(a *agentRT) string {
	if n := b.projectOfDirLocked(b.ownDirLocked(a)); n != "" {
		return n
	}
	if _, ok := b.cfg.Projects[a.Project]; ok {
		return a.Project
	}
	return ""
}

// ownDirLocked is the folder an agent works in: for a worker its task's project folder.
func (b *Broker) ownDirLocked(a *agentRT) string {
	if t := b.tasks[a.TaskID]; t != nil && t.ProjectDir != "" && a.Kind == "spawned" {
		return t.ProjectDir
	}
	return a.Cwd
}

// workDirLocked is where an agent's new tasks run unless it says otherwise: in its own folder, or in its
// project's when it works on the project from somewhere else. Workers delegate on behalf of the
// original project, not their worktree.
func (b *Broker) workDirLocked(a *agentRT) string {
	if t := b.tasks[a.TaskID]; t != nil && t.ProjectDir != "" {
		return t.ProjectDir
	}
	if b.projectOfDirLocked(a.Cwd) == "" {
		if p, ok := b.cfg.Projects[a.Project]; ok {
			return p.Dir
		}
	}
	return a.Cwd
}

// needProjectLocked returns the project of an agent that wants to lease, post or delegate, and an error
// that tells it what to do when it has none. The user needs none ("").
func (b *Broker) needProjectLocked(callerID string) (string, error) {
	a := b.agents[callerID]
	if a == nil {
		return "", nil
	}
	if n := b.projectOfLocked(a); n != "" {
		return n, nil
	}
	return "", b.noProjectLocked(a, b.ownDirLocked(a))
}

func (b *Broker) noProjectLocked(a *agentRT, dir string) error {
	msg := fmt.Sprintf("%s is not in a registered project, and leasing, posting and delegating need one. ", dir)
	cmd := "agents-teams project add"
	switch why := b.tooBroadLocked(b.placeLocked(dir).real); {
	case !filepath.IsAbs(dir):
		msg = "Leasing, posting and delegating need a registered project, and the broker does not know which folder you work in. Call at_project_register with dir = the folder of your project"
		cmd += " <folder>"
	case why != "":
		msg += fmt.Sprintf("It cannot be a project itself (%s): call at_project_register with dir = the folder of the project you work on", why)
		cmd += " <folder>"
	case dir != b.ownDirLocked(a):
		msg += fmt.Sprintf("Register it: at_project_register with dir = %s", dir)
		cmd += fmt.Sprintf(" '%s'", dir)
	default:
		msg += "Register it: at_project_register, no arguments needed"
	}
	msg += fmt.Sprintf(". Then repeat this call. Without that tool, run: %s --agent %s.", cmd, a.ID)
	if len(b.cfg.Projects) > 0 {
		var known []string
		for _, n := range sortedKeys(b.cfg.Projects) {
			known = append(known, fmt.Sprintf("%s (%s)", n, b.cfg.Projects[n].Dir))
		}
		if len(known) > 12 {
			known = append(known[:12], "…")
		}
		msg += " Registered: " + strings.Join(known, ", ") + "."
	}
	return errf("no_project", "%s", msg)
}

// tooBroadLocked says why an agent may not make dir a project: everything below a project's folder
// belongs to it, so a folder that holds other projects or the user's whole home would swallow projects
// nobody registered yet. "" = fine. The user may register any folder.
func (b *Broker) tooBroadLocked(dir string) string {
	if home, err := os.UserHomeDir(); err == nil && within(b.placeLocked(home).real, dir) {
		return "it holds the whole home folder"
	}
	for _, n := range sortedKeys(b.cfg.Projects) {
		if pd := b.placeLocked(b.cfg.Projects[n].Dir).real; pd != dir && within(pd, dir) {
			return "it holds the project " + n
		}
	}
	return ""
}

// ---- registering and managing ----

type ProjectRegisterParams struct {
	Name string `json:"name"` // default: the folder's name
	Dir  string `json:"dir"`  // default: the calling agent's folder
}

type ProjectRegisterResult struct {
	Project    model.Project `json:"project"`
	Registered bool          `json:"registered"`      // false: the folder was in this registered project already
	Yours      string        `json:"yours,omitempty"` // the project the calling agent's leases, posts and tasks count for now
}

// ProjectRegister makes a folder a project, with no caps and the default delegation switch. For an
// agent that is the whole repository its folder is in. A folder that is in a registered project already
// is left as it is, so an agent can call this without checking first.
func (b *Broker) ProjectRegister(callerID string, p ProjectRegisterParams) (ProjectRegisterResult, error) {
	b.checkConfigFile() // an edit made by hand a moment ago must not be written over
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.agents[callerID]
	dir := strings.TrimSpace(p.Dir)
	if dir == "" && a != nil {
		dir = b.ownDirLocked(a)
	}
	if !filepath.IsAbs(dir) {
		return ProjectRegisterResult{}, errf("bad_request", "dir must be the absolute path of the project's folder, got %q", dir)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return ProjectRegisterResult{}, errf("bad_request", "there is no folder %s", dir)
	}
	name, isNew := b.projectOfDirLocked(dir), false
	if name == "" || a == nil && b.placeLocked(b.cfg.Projects[name].Dir).real != b.placeLocked(dir).real { // the user may split a folder off a project
		if a != nil {
			at := b.placeLocked(dir)
			dir = at.checkout
			if dir == "" || b.tooBroadLocked(dir) != "" {
				dir = at.real
			}
			if why := b.tooBroadLocked(dir); why != "" {
				return ProjectRegisterResult{}, errf("bad_request", "%s cannot be a project: %s. Pass dir, the folder of the project you work on.", dir, why)
			}
		}
		dir = filepath.Clean(dir)
		name = firstNonEmpty(strings.TrimSpace(p.Name), filepath.Base(dir))
		if o, taken := b.cfg.Projects[name]; taken {
			return ProjectRegisterResult{}, errf("conflict", "there is a project named %q already, in %s: pass another name", name, o.Dir)
		}
		nc := b.projectsCopyLocked()
		nc.Projects[name] = config.Project{Dir: dir, Delegate: nc.Policy.NewProjectsDelegate}
		if err := b.saveConfigLocked(nc); err != nil {
			return ProjectRegisterResult{}, err
		}
		isNew = true
		b.postForLocked(name, "ops", "agents.teams", fmt.Sprintf("%s registered project %s (%s), %s", firstNonEmpty(callerID, "user"), name, dir, delegateText(nc.Projects[name].Delegate)))
	}
	res := ProjectRegisterResult{Registered: isNew}
	if a != nil {
		if b.projectOfDirLocked(b.ownDirLocked(a)) == "" && a.Project != name { // its own folder says nothing: it works where it just said
			a.Project = name
			b.saveAgent(a)
			b.syncProjectsLocked()
			b.emit("agent.project", a.ID, a.TaskID, "", map[string]string{"project": name})
		}
		res.Yours = b.projectOfLocked(a)
	}
	res.Project = b.projectLocked(name)
	return res, nil
}

type ProjectSetParams struct {
	Name     string         `json:"name"`
	Rename   string         `json:"rename"`
	Dir      string         `json:"dir"`
	Delegate *bool          `json:"delegate"`
	Caps     map[string]int `json:"caps"` // changes only the resources named here; 0 takes a cap away
}

// ProjectSet changes what is given and leaves the rest of the project alone.
func (b *Broker) ProjectSet(p ProjectSetParams) (model.Project, error) {
	b.checkConfigFile()
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.cfg.Projects[p.Name]; !ok {
		return model.Project{}, errf("not_found", "no project %q", p.Name)
	}
	name := p.Name
	if to := strings.TrimSpace(p.Rename); to != "" && to != name {
		if err := b.renameProjectLocked(name, to); err != nil {
			return model.Project{}, err
		}
		name = to
	}
	nc := b.projectsCopyLocked()
	pr := nc.Projects[name]
	if p.Dir != "" {
		if fi, err := os.Stat(p.Dir); err != nil || !fi.IsDir() {
			return model.Project{}, errf("bad_request", "there is no folder %s", p.Dir)
		}
		pr.Dir = filepath.Clean(p.Dir)
	}
	if p.Delegate != nil {
		pr.Delegate = *p.Delegate
	}
	if len(p.Caps) > 0 {
		caps := maps.Clone(pr.Caps)
		if caps == nil {
			caps = map[string]int{}
		}
		maps.Copy(caps, p.Caps)
		maps.DeleteFunc(caps, func(_ string, n int) bool { return n == 0 })
		pr.Caps = caps
	}
	nc.Projects[name] = pr
	if err := b.saveConfigLocked(nc); err != nil {
		return model.Project{}, err
	}
	return b.projectLocked(name), nil
}

func (b *Broker) renameProjectLocked(from, to string) error {
	nc := b.projectsCopyLocked()
	if o, taken := nc.Projects[to]; taken {
		return errf("conflict", "there is a project named %q already, in %s", to, o.Dir)
	}
	nc.Projects[to] = nc.Projects[from]
	delete(nc.Projects, from)
	if err := b.saveConfigLocked(nc); err != nil {
		return err
	}
	for _, a := range b.agents {
		if a.Project == from {
			a.Project = to
			b.saveAgent(a)
		}
	}
	if err := b.st.RenameProject(from, to); err != nil {
		b.log.Printf("rename project in posts: %v", err)
	}
	b.syncProjectsLocked()
	return nil
}

// ProjectRemove forgets a project. Its agents keep what they lease, without a cap, and have to register
// it again before the next lease, post or delegation.
func (b *Broker) ProjectRemove(name string) error {
	b.checkConfigFile()
	b.mu.Lock()
	defer b.mu.Unlock()
	nc := b.projectsCopyLocked()
	if _, ok := nc.Projects[name]; !ok {
		return errf("not_found", "no project %q", name)
	}
	delete(nc.Projects, name)
	if err := b.saveConfigLocked(nc); err != nil {
		return err
	}
	b.postForLocked("", "ops", "agents.teams", fmt.Sprintf("the user removed project %s", name))
	return nil
}

// projectsCopyLocked is the config with a projects map of its own, to change and save.
func (b *Broker) projectsCopyLocked() *config.Config {
	nc := *b.cfg
	nc.Projects = maps.Clone(b.cfg.Projects)
	if nc.Projects == nil {
		nc.Projects = map[string]config.Project{}
	}
	return &nc
}

// saveConfigLocked writes a config the broker changed itself. While the file on disk has errors (the user
// is in the middle of an edit) it refuses: writing would throw that edit away.
func (b *Broker) saveConfigLocked(nc *config.Config) error {
	if b.cfgBroken {
		return errf("conflict", "%s has errors: the user has to fix it before the broker can change it", config.Path())
	}
	if err := nc.Validate(); err != nil {
		return errf("bad_request", "%v", err)
	}
	if err := config.Save(nc); err != nil {
		return err
	}
	b.applyConfigLocked(nc)
	return nil
}

// ---- keeping leases and posts in step ----

// syncProjectsLocked hands the caps to the lease manager and has it work out again whose lease is whose.
func (b *Broker) syncProjectsLocked() {
	caps := map[string]map[string]int{}
	for n, p := range b.cfg.Projects {
		caps[n] = p.Caps
	}
	b.leases.SetProjects(caps, func(l model.Lease) string {
		if a := b.agents[l.Owner]; a != nil {
			return b.projectOfLocked(a)
		}
		if _, ok := b.cfg.Projects[l.Project]; ok { // the user's: it was worked out from the folder it was taken in
			return l.Project
		}
		return ""
	})
}

// postProjectChangesLocked tells #ops when a project's caps or delegation switch changed, wherever that
// was done: dashboard, CLI or the config file. Sessions see the new numbers in their next lease answer.
func (b *Broker) postProjectChangesLocked(old map[string]config.Project) {
	for _, n := range sortedKeys(b.cfg.Projects) {
		was, ok := old[n]
		if !ok {
			continue
		}
		is := b.cfg.Projects[n]
		all := maps.Clone(was.Caps)
		if all == nil {
			all = map[string]int{}
		}
		maps.Copy(all, is.Caps)
		for _, res := range sortedKeys(all) {
			if from, to := was.Caps[res], is.Caps[res]; from != to {
				b.postForLocked(n, "ops", "agents.teams", fmt.Sprintf("📐 %s: %s cap %s → %s%s", n, res, capText(from), capText(to), b.capUseLocked(n, res)))
			}
		}
		if was.Delegate != is.Delegate {
			b.postForLocked(n, "ops", "agents.teams", fmt.Sprintf("%s: %s now", n, delegateText(is.Delegate)))
		}
	}
}

func capText(n int) string {
	if n == 0 {
		return "none"
	}
	return fmt.Sprint(n)
}

func delegateText(on bool) string {
	if on {
		return "may use subagents"
	}
	return "may not use subagents"
}

// capUseLocked is how a project stands against its cap on a resource, for a post.
func (b *Broker) capUseLocked(project, resource string) string {
	left := b.leases.Left(resource, project)
	if left == nil {
		return ""
	}
	p := left.Project
	switch {
	case p.Cap == 0:
		return fmt.Sprintf(" (%d in use)", p.Used)
	case p.Used > p.Cap:
		return fmt.Sprintf(" (%d in use, %d over: %s)", p.Used, p.Used-p.Cap, b.projectHolders(project, resource))
	}
	return fmt.Sprintf(" (%d in use, %d free)", p.Used, p.Cap-p.Used)
}

// projectHolders lists what each agent of a project leases of a resource, most first.
func (b *Broker) projectHolders(project, resource string) string {
	held := map[string]int{}
	_, leases := b.leases.Status()
	for _, l := range leases {
		if l.Project == project && l.Resource == resource {
			held[l.Owner] += l.Amount
		}
	}
	who := sortedKeys(held)
	sort.SliceStable(who, func(i, j int) bool { return held[who[i]] > held[who[j]] })
	for i, w := range who {
		who[i] = fmt.Sprintf("%s ×%d", w, held[w])
	}
	return strings.Join(who, ", ")
}

// left is what is left of a resource for an agent of project, with what to do when the project is over.
func (b *Broker) left(resource, project string) *model.Available {
	a := b.leases.Left(resource, project)
	if a != nil && a.Project != nil && a.Project.Cap > 0 && a.Project.Used > a.Project.Cap {
		a.Note = fmt.Sprintf("%s holds %d more than its cap of %d. Give back what you can do without: at_lease_renew with a lower amount keeps the rest of the lease, at_lease_release returns all of it.",
			project, a.Project.Used-a.Project.Cap, a.Project.Cap)
	}
	return a
}

// totalText is the project's total for a lease post, so nobody has to add it up in the reason.
func totalText(a *model.Available) string {
	if a == nil || a.Project == nil {
		return ""
	}
	if a.Project.Cap > 0 {
		return fmt.Sprintf(" · %s %d/%d", a.Project.Name, a.Project.Used, a.Project.Cap)
	}
	return fmt.Sprintf(" · %s %d", a.Project.Name, a.Project.Used)
}

// ---- listing ----

type ProjectList struct {
	Projects     []model.Project      `json:"projects"`
	Unregistered []model.Unregistered `json:"unregistered"` // folders agents work in that are in no project
}

func (b *Broker) Projects() ProjectList {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.projectsLocked()
}

func (b *Broker) projectLocked(name string) model.Project {
	for _, p := range b.projectsLocked().Projects {
		if p.Name == name {
			return p
		}
	}
	return model.Project{Name: name}
}

func (b *Broker) projectsLocked() ProjectList {
	out := ProjectList{Projects: []model.Project{}, Unregistered: []model.Unregistered{}}
	at := map[string]*model.Project{}
	for n, p := range b.cfg.Projects {
		caps := maps.Clone(p.Caps)
		maps.DeleteFunc(caps, func(_ string, n int) bool { return n == 0 })
		at[n] = &model.Project{Name: n, Dir: p.Dir, Delegate: p.Delegate, Caps: caps, Used: map[string]int{}, Agents: []string{}}
	}
	_, leases := b.leases.Status()
	for _, l := range leases {
		if p := at[l.Project]; p != nil {
			p.Used[l.Resource] += l.Amount
		}
	}
	stray := map[string]*model.Unregistered{}
	ids := sortedKeys(b.agents)
	sort.SliceStable(ids, func(i, j int) bool { return b.agents[ids[i]].StartedAt.Before(b.agents[ids[j]].StartedAt) })
	for _, id := range ids {
		a := b.agents[id]
		if a.State == "exited" {
			continue
		}
		if p := at[b.projectOfLocked(a)]; p != nil {
			p.Agents = append(p.Agents, id)
			continue
		}
		dir := b.ownDirLocked(a)
		if !filepath.IsAbs(dir) {
			continue
		}
		if c := b.placeLocked(dir).checkout; c != "" && b.tooBroadLocked(c) == "" {
			dir = c
		}
		if stray[dir] == nil {
			stray[dir] = &model.Unregistered{Dir: dir, TooBroad: b.tooBroadLocked(b.placeLocked(dir).real)}
		}
		stray[dir].Agents = append(stray[dir].Agents, id)
	}
	for _, n := range sortedKeys(at) {
		out.Projects = append(out.Projects, *at[n])
	}
	for _, d := range sortedKeys(stray) {
		out.Unregistered = append(out.Unregistered, *stray[d])
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
