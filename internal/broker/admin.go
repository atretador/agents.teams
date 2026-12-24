package broker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/lease"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/policy"
	"github.com/atretador/agents.teams/internal/store"
)

// ---- leases ----

type LeaseParams struct {
	Resource  string `json:"resource"`
	Amount    int    `json:"amount"`
	Min       int    `json:"min"`
	Exclusive bool   `json:"exclusive"`
	Reason    string `json:"reason"`
	TTLS      int    `json:"ttl_s"`
	WaitS     int    `json:"wait_s"`
	// ProjectDir is where the user's lease (CLI) is for; an agent's lease counts for its own project.
	ProjectDir string `json:"project_dir"`
}

type LeaseResult struct {
	Granted bool          `json:"granted"`
	Lease   *model.Lease  `json:"lease,omitempty"`
	Reason  string        `json:"reason,omitempty"` // why it was not granted
	Holders []model.Lease `json:"holders,omitempty"`
	// Available is what is left now, for the caller's project and for the machine (counted resources).
	Available *model.Available `json:"available,omitempty"`
}

func (b *Broker) LeaseAcquire(callerID string, p LeaseParams) (LeaseResult, error) {
	owner := firstNonEmpty(callerID, "user")
	b.mu.Lock()
	project, err := b.needProjectLocked(owner)
	if owner == "user" {
		project = b.projectOfDirLocked(p.ProjectDir)
	}
	b.mu.Unlock()
	if err != nil {
		return LeaseResult{}, err
	}
	if p.WaitS > 600 {
		p.WaitS = 600
	}
	l, holders, err := b.leases.Acquire(lease.Request{Owner: owner, Project: project, Resource: p.Resource, Amount: p.Amount, Min: p.Min, Exclusive: p.Exclusive,
		Reason: p.Reason, TTL: time.Duration(p.TTLS) * time.Second, Wait: time.Duration(p.WaitS) * time.Second})
	if err != nil {
		return LeaseResult{}, errf("bad_request", "%v", err)
	}
	left := b.left(p.Resource, project)
	if l == nil {
		why, holders := b.leaseRefusal(p, owner, left, holders)
		return LeaseResult{Granted: false, Reason: why, Holders: holders, Available: left}, nil
	}
	b.mu.Lock()
	b.emit("lease.granted", owner, "", "", l)
	amt := ""
	if !l.Exclusive {
		amt = fmt.Sprintf(" ×%d", l.Amount)
	}
	b.postForLocked(project, "ops", "agents.teams", fmt.Sprintf("🔒 %s%s → %s: %s (until %s)%s", l.Resource, amt, owner, l.Reason, l.ExpiresAt.Format("15:04"), totalText(left)))
	b.mu.Unlock()
	return LeaseResult{Granted: true, Lease: l, Available: left}, nil
}

// leaseRefusal says why a lease was not granted, and who is in the way: when that is the project's own
// cap, only the project's leases.
func (b *Broker) leaseRefusal(p LeaseParams, owner string, left *model.Available, holders []model.Lease) (string, []model.Lease) {
	for _, h := range holders {
		if h.Exclusive {
			return fmt.Sprintf("%s is held exclusively by %s", p.Resource, leaseWho(h)), holders
		}
	}
	if w := b.leases.PendingFor(p.Resource, owner); w != nil {
		return fmt.Sprintf("%s is waiting to have %s to itself; new leases wait until it is done", w.Owner, p.Resource), holders
	}
	if p.Exclusive || left == nil {
		return fmt.Sprintf("%s is in use; an exclusive lease has to wait until nobody holds any", p.Resource), holders
	}
	want := max(p.Amount, 1)
	if p.Min > 0 && p.Min < want {
		want = p.Min
	}
	if pr := left.Project; pr != nil && pr.Cap > 0 && pr.Free < want {
		mine := []model.Lease{}
		for _, h := range holders {
			if h.Project == pr.Name {
				mine = append(mine, h)
			}
		}
		if pr.Free == 0 {
			return fmt.Sprintf("%s is at its cap: %d of %d %s", pr.Name, pr.Used, pr.Cap, p.Resource), mine
		}
		return fmt.Sprintf("%s has %d of its %d %s left; you asked for %d", pr.Name, pr.Free, pr.Cap, p.Resource, want), mine
	}
	if left.Machine.Free >= want {
		return fmt.Sprintf("there was no room for %d %s, but there is now: ask again", want, p.Resource), nil
	}
	return fmt.Sprintf("the machine has %d of %d %s left; you asked for %d", left.Machine.Free, left.Machine.Total, p.Resource, want), holders
}

type RenewResult struct {
	model.Lease
	Available *model.Available `json:"available,omitempty"`
}

// LeaseRenew extends a lease, and with an amount gives part of it back.
func (b *Broker) LeaseRenew(callerID, id string, ttlS, amount int) (*RenewResult, error) {
	was, ok := b.leases.Get(id)
	if ok && callerID != "" && callerID != "user" && was.Owner != callerID {
		return nil, errf("denied", "lease %s belongs to %s", id, was.Owner)
	}
	if ok && was.Auto {
		return nil, errf("denied", "the broker holds lease %s for a model at work: it ends with that work", id)
	}
	l, err := b.leases.Renew(id, time.Duration(ttlS)*time.Second, amount)
	if err != nil {
		if !ok {
			return nil, errf("not_found", "%v", err)
		}
		return nil, errf("bad_request", "%v", err)
	}
	left := b.left(l.Resource, l.Project)
	if l.Amount < was.Amount {
		b.mu.Lock()
		b.emit("lease.resized", l.Owner, "", "", l)
		b.postForLocked(l.Project, "ops", "agents.teams", fmt.Sprintf("🔓 %s ×%d → ×%d by %s%s", l.Resource, was.Amount, l.Amount, firstNonEmpty(callerID, "user"), totalText(left)))
		b.mu.Unlock()
		go b.schedule()
	}
	return &RenewResult{Lease: *l, Available: left}, nil
}

func (b *Broker) LeaseRelease(callerID, id string) error {
	if l, ok := b.leases.Get(id); ok && callerID != "" && callerID != "user" {
		if l.Owner != callerID {
			return errf("denied", "lease %s belongs to %s", id, l.Owner)
		}
		if l.Worker != "" || l.Task != "" || l.Auto {
			return errf("denied", "lease %s is held for %s's work and ends with it (abort the task to release it early)", id, firstNonEmpty(l.Worker, l.Task))
		}
	}
	l, ok := b.leases.Release(id)
	if !ok {
		return errf("not_found", "no lease %q", id)
	}
	b.mu.Lock()
	b.emit("lease.released", l.Owner, "", "", l)
	b.postForLocked(l.Project, "ops", "agents.teams", fmt.Sprintf("🔓 %s released by %s", l.Resource, firstNonEmpty(callerID, "user")))
	b.mu.Unlock()
	go b.schedule()
	return nil
}

func (b *Broker) LeaseStatus() ([]model.Resource, []model.Lease) { return b.leases.Status() }

// ---- guide & status ----

func (b *Broker) Guide(callerID string) (model.Guide, error) {
	caller, err := b.Caller(callerID)
	if err != nil {
		return model.Guide{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	g := model.Guide{AgentID: caller.ID, Paused: b.paused, Can: map[string]string{}, Roles: []model.GuideRole{}}
	g.Enabled = caller.ID == "user"
	var needProject error
	if a := b.agents[caller.ID]; a != nil {
		var name string
		if name, needProject = b.needProjectLocked(a.ID); needProject == nil {
			pr := b.projectLocked(name)
			g.Project, g.Enabled = &pr, pr.Delegate
		}
	}
	now := time.Now()
	g.WhenFull = b.cfg.Limits.WhenFull
	if caller.ID == "user" {
		g.WhenFull = "queue"
	}
	var guidance []string
	if b.cfg.Guidance.Global != "" {
		guidance = append(guidance, b.cfg.Guidance.Global)
	}
	if s := b.cfg.Guidance.Harness[caller.Harness]; s != "" {
		guidance = append(guidance, s)
	}
	for pat, s := range b.cfg.Guidance.Project {
		if ok, _ := filepath.Match(pat, caller.Project); ok || strings.HasPrefix(caller.Project, strings.TrimSuffix(pat, "*")) && strings.HasSuffix(pat, "*") {
			guidance = append(guidance, s)
		}
	}
	if needProject != nil {
		guidance = append([]string{needProject.(*Err).Msg}, guidance...)
	} else if !g.Enabled {
		guidance = append([]string{"The user has switched delegation OFF for project " + g.Project.Name + ". Do the work yourself."}, guidance...)
	}
	g.Guidance = strings.Join(guidance, "\n\n")
	if g.Enabled {
		for _, name := range policy.GrantedRoles(b.cfg, caller) {
			r := b.cfg.Roles[name]
			gr := model.GuideRole{Name: name, Description: r.Description, When: policy.WhenText(b.cfg, caller, name), Profile: r.Profile, Models: []string{}, Action: "deny"}
			allowed := false
			var busy []string
			cands := b.candidatesLocked(r)
			for _, tg := range cands {
				gr.Models = append(gr.Models, tg.Label())
			}
			if len(cands) == 0 {
				busy = append(busy, "none of this role's models can run on an installed, enabled harness")
			}
			for _, tg := range cands {
				m := tg.ID()
				d := policy.Evaluate(b.cfg.Policy.Rules, policy.Request{Caller: caller, Verb: "delegate", To: "role:" + name, ToClass: b.classOfTarget(tg), Profile: r.Profile, Project: caller.Project})
				if d.Action == "deny" {
					if d.Rule.Fallback == "create_task" && !allowed {
						gr.Action = "backlog"
					}
					continue
				}
				if !allowed {
					allowed = true
					gr.Action, gr.Class = d.Action, b.classOfTarget(tg)
				}
				if gr.Available {
					continue
				}
				why := ""
				if b.paused {
					why = "the user has paused all workers"
				} else if why = b.ruleRoomLocked(d.RuleIndex, now, 1); why == "" {
					why = b.modelRoomLocked(m)
				}
				if why == "" {
					gr.Available = true
				} else {
					busy = append(busy, tg.Label()+": "+why)
				}
			}
			if !gr.Available && (allowed || len(cands) == 0) {
				gr.BusyReason = strings.Join(busy, "; ")
			}
			if gr.Class == "" && len(cands) > 0 {
				gr.Class = b.classOfTarget(cands[0])
			}
			g.Roles = append(g.Roles, gr)
		}
	}
	for _, verb := range []string{"create_task", "message", "ask_user"} {
		g.Can[verb] = policy.Evaluate(b.cfg.Policy.Rules, policy.Request{Caller: caller, Verb: verb, Project: caller.Project}).Action
	}
	g.Can["delegate"] = "deny"
	for _, r := range g.Roles {
		if r.Action == "allow" || (r.Action == "ask" && g.Can["delegate"] != "allow") {
			g.Can["delegate"] = r.Action
		}
	}
	g.LeasesHint = "Before heavy work call at_lease_acquire: resource \"cpu.threads\" with amount = threads you want (use the granted amount in CPUQuota/-m:N/-t N), or an exclusive GPU resource from at_lease_status. Release with at_lease_release when done. Every answer says what is left for your project and on the machine: go by that, not by a limit you were told earlier."
	if g.Project != nil {
		for _, res := range sortedKeys(g.Project.Caps) {
			g.LeasesHint += fmt.Sprintf(" All sessions of %s together may lease %d %s%s.", g.Project.Name, g.Project.Caps[res], res, b.capUseLocked(g.Project.Name, res))
		}
	}
	if a := b.agents[caller.ID]; a != nil && (b.reachLocked(a) == reachOpencode || b.reachLocked(a) == reachTerminal) {
		g.HowToWait = "When results, messages or questions arrive you are told so with a message; then call at_inbox. You can end your turn meanwhile: no need to wait or poll."
	} else if caller.Harness == "claude" && caller.Kind == "attached" {
		g.HowToWait = fmt.Sprintf("To be woken when results or questions arrive, run as a background Bash command: agents-teams wait --agent %s --timeout 600 — it exits when something lands in your inbox; then call at_inbox.", caller.ID)
	}
	return g, nil
}

type Status struct {
	Agents    []model.Agent     `json:"agents"`
	Tasks     []model.Task      `json:"tasks"`
	Leases    []model.Lease     `json:"leases"`
	Resources []model.Resource  `json:"resources"`
	Approvals []model.Approval  `json:"approvals"`
	Questions []model.Question  `json:"questions"`
	Ops       []model.Post      `json:"ops"`
	Projects  []model.Project   `json:"projects"` // caps, what is in use, and who works in them
	Paused    bool              `json:"paused"`
	You       string            `json:"you"`
	Seq       int64             `json:"seq"`
	Down      []model.ModelDown `json:"models_down"` // models out of the rotation after a provider error
	Others    []OtherSession    `json:"other_sessions,omitempty"`
	DBBytes   int64             `json:"db_bytes"`
}

func (b *Broker) Status(callerID string) Status {
	res, leases := b.leases.Status()
	ops, _ := b.st.Posts("ops", 0, 10)
	s := Status{Agents: b.Agents(false), Resources: res, Leases: leases, Approvals: b.ApprovalList(), Questions: b.Questions(), Ops: ops,
		You: firstNonEmpty(callerID, "user"), DBBytes: b.st.SizeBytes()}
	s.Tasks = []model.Task{}
	for _, t := range b.TaskList("", 500) {
		if t.State != model.TaskDone {
			s.Tasks = append(s.Tasks, t)
		}
	}
	b.mu.Lock()
	s.Paused, s.Seq = b.paused, b.seq
	s.Down = b.modelsDownLocked()
	s.Others = b.otherSessionsLocked()
	s.Projects = b.projectsLocked().Projects
	b.mu.Unlock()
	return s
}

// ---- control & config ----

func (b *Broker) SetPaused(paused bool) {
	b.mu.Lock()
	b.paused = paused
	b.st.SetMeta("paused", strconv.FormatBool(paused))
	b.emit("pause.changed", "user", "", "", map[string]bool{"paused": paused})
	var busy []*agentRT
	if paused {
		for _, a := range b.agents {
			if a.Kind == "spawned" && a.worker != nil && a.busy {
				busy = append(busy, a)
			}
		}
	}
	b.mu.Unlock()
	for _, a := range busy {
		a.worker.Abort(b.ctx)
	}
	if !paused {
		go b.schedule()
	}
}

func (b *Broker) ConfigGet() (*config.Config, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := *b.cfg
	c.Discovered, c.Installed = b.providers, b.installed
	return &c, b.cfgRaw
}

func (b *Broker) ConfigPut(raw string) (*config.Config, error) {
	c, err := config.Parse(raw)
	if err != nil {
		return nil, errf("bad_request", "%v", err)
	}
	if err := config.SaveRaw(raw); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.applyConfigLocked(c)
	b.mu.Unlock()
	go b.schedule()
	return c, nil
}

// ConfigSet sets one dotted path in the JSON form, e.g. "limits.max_spawned" or "grants.claude.roles".
func (b *Broker) ConfigSet(path string, value json.RawMessage) (*config.Config, error) {
	b.mu.Lock()
	cur, _ := json.Marshal(b.cfg)
	b.mu.Unlock()
	var tree any
	json.Unmarshal(cur, &tree)
	var val any
	if err := json.Unmarshal(value, &val); err != nil {
		return nil, errf("bad_request", "value: %v", err)
	}
	tree, err := setPath(tree, strings.Split(path, "."), val)
	if err != nil {
		return nil, errf("bad_request", "%v", err)
	}
	raw, _ := json.Marshal(tree)
	var nc config.Config
	if err := json.Unmarshal(raw, &nc); err != nil {
		return nil, errf("bad_request", "%v", err)
	}
	enc, err := config.Encode(&nc)
	if err != nil {
		return nil, err
	}
	return b.ConfigPut(enc)
}

func setPath(node any, path []string, val any) (any, error) {
	if len(path) == 0 {
		return val, nil
	}
	key := path[0]
	switch n := node.(type) {
	case map[string]any:
		child, err := setPath(n[key], path[1:], val)
		if err != nil {
			return nil, err
		}
		if child == nil {
			delete(n, key)
		} else {
			n[key] = child
		}
		return n, nil
	case []any:
		i, err := strconv.Atoi(key)
		if err != nil || i < 0 || i > len(n) {
			return nil, fmt.Errorf("bad index %q", key)
		}
		if i == len(n) {
			n = append(n, nil)
		}
		child, err := setPath(n[i], path[1:], val)
		if err != nil {
			return nil, err
		}
		n[i] = child
		return n, nil
	case nil:
		m := map[string]any{}
		return setPath(m, path, val)
	default:
		return nil, fmt.Errorf("cannot set %q inside a %T", key, node)
	}
}

func (b *Broker) applyConfigLocked(c *config.Config) {
	old := b.cfg.Projects
	b.cfg, b.cfgBroken = c, false
	if s, err := config.Encode(c); err == nil {
		if raw, err := os.ReadFile(config.Path()); err == nil {
			b.cfgRaw = string(raw)
		} else {
			b.cfgRaw = s
		}
	}
	if fi, err := os.Stat(config.Path()); err == nil {
		b.cfgMod = fi.ModTime()
	}
	b.leases.SetResources(c.LeaseResources())
	b.syncProjectsLocked()
	b.emit("config.changed", "user", "", "", map[string]any{})
	b.postProjectChangesLocked(old)
}

func (b *Broker) checkConfigFile() {
	fi, err := os.Stat(config.Path())
	if err != nil {
		return
	}
	b.mu.Lock()
	changed := fi.ModTime().After(b.cfgMod)
	b.mu.Unlock()
	if !changed {
		return
	}
	raw, err := os.ReadFile(config.Path())
	if err != nil {
		return
	}
	c, err := config.Parse(string(raw))
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cfgMod = fi.ModTime()
	if err != nil {
		b.cfgBroken = true
		b.log.Printf("config file has errors, keeping the previous config: %v", err)
		b.postLocked("ops", "agents.teams", "config.toml has errors, keeping the previous config: "+err.Error())
		return
	}
	b.applyConfigLocked(c)
	go b.schedule()
}

func (b *Broker) Export(since time.Time, types []string) ([]model.Event, error) {
	return b.st.Events(store.EventFilter{Since: since, Types: types, Limit: 10000})
}

// ExportAll streams every matching event to fn (CLI export).
func (b *Broker) ExportAll(since time.Time, types []string, fn func(model.Event) error) error {
	var after int64
	for {
		evs, err := b.st.Events(store.EventFilter{AfterSeq: after, Since: since, Types: types, Limit: 5000})
		if err != nil {
			return err
		}
		for _, e := range evs {
			if err := fn(e); err != nil {
				return err
			}
		}
		if len(evs) < 5000 {
			return nil
		}
		after = evs[len(evs)-1].Seq
	}
}
