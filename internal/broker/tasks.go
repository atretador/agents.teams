package broker

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/notify"
	"github.com/atretador/agents.teams/internal/policy"
)

type DelegateParams struct {
	Role       string `json:"role"`
	To         string `json:"to"`
	Task       string `json:"task"`
	Title      string `json:"title"`
	ProjectDir string `json:"project_dir"`
	// Resume continues the worker session of an earlier task (its id) instead of starting fresh:
	// the conversation, and the earlier worktree if it still exists, carry over. Same harness only.
	Resume string `json:"resume,omitempty"`
	// Queue says what to do when no model in the role's chain has room right now:
	// true waits in the queue, false returns state "busy". Unset follows
	// limits.when_full for agents; the user's delegations always queue.
	Queue *bool `json:"queue,omitempty"`
}

type DelegateResult struct {
	TaskID  string `json:"task_id,omitempty"`
	State   string `json:"state"` // running | queued | pending_approval | backlog | busy | denied
	AgentID string `json:"agent_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Warning lists the hardware the worker will hold and where that is shared with other work.
	// It never blocks: only an exclusive hold (a profiling run) refuses the start.
	Warning string `json:"warning,omitempty"`
}

func (b *Broker) chainOfLocked(caller string) []string {
	if a := b.agents[caller]; a != nil {
		if t := b.tasks[a.TaskID]; t != nil {
			return append(append([]string{}, t.Chain...), caller)
		}
		return []string{caller}
	}
	return []string{}
}

func (b *Broker) Delegate(callerID string, p DelegateParams) (DelegateResult, error) {
	if strings.TrimSpace(p.Task) == "" {
		return DelegateResult{}, errf("bad_request", "task is required")
	}
	if (p.Role == "") == (p.To == "") {
		return DelegateResult{}, errf("bad_request", "give exactly one of role or to")
	}
	p.Role = strings.TrimPrefix(p.Role, "role:")
	b.mu.Lock()
	defer b.mu.Unlock()
	caller := b.callerLocked(callerID)
	if caller.ID != "user" && b.agents[callerID] == nil {
		return DelegateResult{}, errf("not_found", "unknown agent %q", callerID)
	}
	deny := func(reason string) (DelegateResult, error) {
		b.emit("policy.denied", caller.ID, "", caller.ID, map[string]any{"verb": "delegate", "role": p.Role, "to": p.To, "reason": reason})
		return DelegateResult{State: "denied", Reason: reason}, nil
	}
	project := p.ProjectDir
	if a := b.agents[caller.ID]; a != nil {
		if project == "" {
			project = b.workDirLocked(a)
		}
		// both its own project and the one the work is in must allow subagents
		mine, err := b.needProjectLocked(a.ID)
		if err != nil {
			return DelegateResult{}, err
		}
		theirs := b.projectOfDirLocked(project)
		if theirs == "" {
			return DelegateResult{}, b.noProjectLocked(a, project)
		}
		for _, n := range []string{mine, theirs} {
			if !b.cfg.Projects[n].Delegate {
				return deny("the user has switched delegation off for project " + n)
			}
		}
	}
	chain := b.chainOfLocked(caller.ID)
	if len(chain) >= b.cfg.Policy.MaxDepth && caller.ID != "user" {
		return deny(fmt.Sprintf("delegation depth limit (%d) reached: %s", b.cfg.Policy.MaxDepth, strings.Join(chain, " → ")))
	}
	title := p.Title
	if title == "" {
		title = truncate(strings.SplitN(strings.TrimSpace(p.Task), "\n", 2)[0], 80)
	}
	t := &model.Task{Title: title, Body: p.Task, CreatedBy: caller.ID, ProjectDir: project, Chain: chain, CreatedAt: time.Now(), RuleIndex: -1}

	if p.To != "" { // to an existing agent
		target := b.agents[p.To]
		if target == nil || target.State == "exited" {
			return DelegateResult{}, errf("not_found", "no live agent %q", p.To)
		}
		for _, c := range chain {
			if c == p.To {
				return deny(fmt.Sprintf("%s is already in this delegation chain (%s): no delegating back", p.To, strings.Join(chain, " → ")))
			}
		}
		d := policy.Evaluate(b.cfg.Policy.Rules, policy.Request{Caller: caller, Verb: "delegate", To: p.To, ToClass: target.Class, Project: project})
		if d.Action == "deny" {
			return deny(ruleReason(d))
		}
		t.TargetID, t.RuleIndex = p.To, d.RuleIndex
		t.ID = b.nextID("t")
		b.tasks[t.ID] = t
		if d.Action == "ask" {
			t.State = model.TaskPendingApproval
			b.saveTask(t)
			b.emit("task.created", caller.ID, t.ID, "", t)
			ap := b.requestApprovalLocked(caller, "delegate", p.To, "", target.Class, t)
			return DelegateResult{TaskID: t.ID, State: "pending_approval", Reason: "waiting for the user to approve (" + ap.ID + ")"}, nil
		}
		b.assignExistingLocked(t, target)
		b.emit("task.created", caller.ID, t.ID, "", t)
		return DelegateResult{TaskID: t.ID, State: "running", AgentID: target.ID}, nil
	}

	// to a role
	role, ok := b.cfg.Roles[p.Role]
	if !ok {
		return deny(fmt.Sprintf("no role %q", p.Role))
	}
	if caller.ID != "user" {
		granted := false
		for _, r := range policy.GrantedRoles(b.cfg, caller) {
			if r == p.Role {
				granted = true
			}
		}
		if !granted {
			return deny(fmt.Sprintf("role %q is not granted to %s (see at_guide for your roles)", p.Role, caller.ID))
		}
	}
	t.Role, t.Profile = p.Role, role.Profile
	t.Budget = model.Budget{MaxTurns: role.Budget.MaxTurns, MaxMinutes: role.Budget.MaxMinutes, MaxTokens: role.Budget.MaxTokens}
	action, ruleIdx, firstDeny := "", -1, policy.Decision{RuleIndex: -1}
	cands := b.candidatesLocked(role)
	if p.Resume != "" {
		prev := b.tasks[p.Resume]
		switch {
		case prev == nil:
			return DelegateResult{}, errf("not_found", "no task %q to resume", p.Resume)
		case prev.Session == "":
			return DelegateResult{}, errf("bad_request", "task %s has no worker session to resume (it never started, or ran on an attached agent)", prev.ID)
		case prev.State != model.TaskDone:
			return DelegateResult{}, errf("bad_request", "task %s is still %s: message its worker with at_send instead of resuming it", prev.ID, prev.State)
		case caller.ID != "user" && prev.CreatedBy != caller.ID:
			return deny(fmt.Sprintf("task %s was delegated by %s: you can only resume your own", prev.ID, prev.CreatedBy))
		}
		harness, _ := policy.SplitModel(prev.Model)
		kept := cands[:0:0]
		for _, tg := range cands {
			if tg.Harness == harness {
				kept = append(kept, tg)
			}
		}
		if len(kept) == 0 {
			return deny(fmt.Sprintf("role %s has no model on %s, where task %s ran: a session resumes only on its own harness", p.Role, harness, prev.ID))
		}
		cands = kept
		t.Resume, t.ResumeKind, t.ResumedFrom = prev.Session, "followup", prev.ID
		if t.ProjectDir == "" {
			t.ProjectDir = prev.ProjectDir
		}
		if prev.Worktree != "" {
			if _, err := os.Stat(prev.Worktree); err == nil {
				t.Worktree, t.Branch = prev.Worktree, prev.Branch
			}
		}
	}
	if len(cands) == 0 {
		return deny(fmt.Sprintf("none of role %s's models can run on an installed, enabled harness", p.Role))
	}
	for _, tg := range cands {
		m := tg.ID()
		d := policy.Evaluate(b.cfg.Policy.Rules, policy.Request{Caller: caller, Verb: "delegate", To: "role:" + p.Role,
			ToClass: b.classOfTarget(tg), Profile: role.Profile, Project: project})
		if d.Action == "deny" {
			if firstDeny.RuleIndex < 0 {
				firstDeny = d
			}
			continue
		}
		t.Candidates = append(t.Candidates, m)
		if action == "" {
			action, ruleIdx = d.Action, d.RuleIndex
		} else if d.Action == "ask" && action == "allow" {
			// keep allow for the first model; asking is decided by the first allowed candidate
		}
	}
	t.ID = b.nextID("t")
	if len(t.Candidates) == 0 {
		if firstDeny.Rule.Fallback == "create_task" {
			t.State, t.Note, t.Candidates = model.TaskBacklog, "delegation denied ("+ruleReason(firstDeny)+"); kept as a backlog card", nil
			b.tasks[t.ID] = t
			b.saveTask(t)
			b.emit("task.created", caller.ID, t.ID, "", t)
			return DelegateResult{TaskID: t.ID, State: "backlog", Reason: t.Note}, nil
		}
		t.ID = ""
		return deny(ruleReason(firstDeny))
	}
	t.RuleIndex = ruleIdx
	now := time.Now()
	if action == "ask" {
		b.tasks[t.ID] = t
		b.ruleHist[ruleIdx] = append(b.ruleHist[ruleIdx], now)
		t.State = model.TaskPendingApproval
		b.saveTask(t)
		b.emit("task.created", caller.ID, t.ID, "", t)
		ap := b.requestApprovalLocked(caller, "delegate", "role:"+p.Role, p.Role, b.classOf(t.Candidates[0]), t)
		return DelegateResult{TaskID: t.ID, State: "pending_approval", Reason: "waiting for the user to approve (" + ap.ID + ")"}, nil
	}
	queue := caller.ID == "user" || b.cfg.Limits.WhenFull == "queue"
	if p.Queue != nil {
		queue = *p.Queue
	}
	if why := b.tryStartLocked(t, now, 1); why != "" {
		if !queue {
			reason := "no capacity right now (" + why + "). Do the work yourself, or try again later; queue=true waits for capacity instead."
			b.emit("delegate.busy", caller.ID, "", caller.ID, map[string]any{"role": p.Role, "reason": why})
			return DelegateResult{State: "busy", Reason: reason}, nil
		}
		b.tasks[t.ID] = t
		b.ruleHist[ruleIdx] = append(b.ruleHist[ruleIdx], now)
		t.State, t.Note = model.TaskQueued, "waiting for capacity: "+why
		b.saveTask(t)
		b.emit("task.created", caller.ID, t.ID, "", t)
		return DelegateResult{TaskID: t.ID, State: "queued", Reason: t.Note}, nil
	}
	b.tasks[t.ID] = t
	b.ruleHist[ruleIdx] = append(b.ruleHist[ruleIdx], now)
	t.State = model.TaskWorking
	b.saveTask(t)
	b.emit("task.created", caller.ID, t.ID, "", t)
	warn := strings.Join(b.reserved[t.ID].notes, "; ")
	go b.startWorker(t.ID)
	return DelegateResult{TaskID: t.ID, State: "running", Warning: warn}, nil
}

func ruleReason(d policy.Decision) string {
	if d.RuleIndex < 0 {
		return "no policy rule allows this"
	}
	if d.Rule.Note != "" {
		return fmt.Sprintf("policy rule %d: %s", d.RuleIndex, d.Rule.Note)
	}
	return fmt.Sprintf("policy rule %d denies it", d.RuleIndex)
}

// assignExistingLocked hands a task to a live agent.
func (b *Broker) assignExistingLocked(t *model.Task, target *agentRT) {
	t.AgentID, t.State, t.StartedAt = target.ID, model.TaskWorking, time.Now()
	b.saveTask(t)
	text := b.taskPrompt(t) + "\n\nWhen finished, call at_task_update with id=\"" + t.ID + "\", state=\"done\" and result=<your report>."
	if target.Kind == "spawned" {
		// An idle spawned worker keeps its previous TaskID after finishing a task; without
		// resetting it here the reused worker's events, exit cleanup and close all keep
		// attributing to the old (already done) task, orphaning this one.
		target.TaskID = t.ID
		b.saveAgent(target)
		b.pushToAgentLocked(target.ID, text, adapter.ModeFollowUp)
	}
	b.emit("message", t.CreatedBy, t.ID, target.ID, map[string]any{"from": t.CreatedBy, "text": text, "kind": "task.assigned"})
}

// schedule starts queued tasks while capacity allows.
func (b *Broker) schedule() {
	b.mu.Lock()
	if b.paused {
		b.mu.Unlock()
		return
	}
	var queued []*model.Task
	for _, t := range b.tasks {
		if t.State == model.TaskQueued {
			queued = append(queued, t)
		}
	}
	sort.Slice(queued, func(i, j int) bool { return queued[i].CreatedAt.Before(queued[j].CreatedAt) })
	var start []string
	now := time.Now()
	for _, t := range queued {
		if t.TargetID != "" {
			continue
		}
		if why := b.tryStartLocked(t, now, 0); why != "" {
			t.Note = "waiting for capacity: " + why
			continue
		}
		t.Note = ""
		t.State = model.TaskWorking
		b.saveTask(t)
		start = append(start, t.ID)
	}
	b.mu.Unlock()
	for _, id := range start {
		b.startWorker(id) // sequential so capacity checks see each new worker
	}
}

func (b *Broker) runningForRuleLocked(idx int) int {
	n := 0
	for _, t := range b.tasks {
		if t.RuleIndex == idx && (t.State == model.TaskWorking || t.State == model.TaskNeedsUser) && t.TargetID == "" {
			n++
		}
	}
	return n
}

// ---- board ----

type TaskCreateParams struct {
	Title      string `json:"title"`
	Body       string `json:"body"`
	ProjectDir string `json:"project_dir"`
	Role       string `json:"role"`
}

func (b *Broker) TaskCreate(callerID string, p TaskCreateParams) (*model.Task, error) {
	if strings.TrimSpace(p.Title) == "" {
		return nil, errf("bad_request", "title is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.needProjectLocked(callerID); err != nil {
		return nil, err
	}
	caller := b.callerLocked(callerID)
	d := policy.Evaluate(b.cfg.Policy.Rules, policy.Request{Caller: caller, Verb: "create_task", Project: p.ProjectDir})
	if d.Action == "deny" {
		return nil, errf("denied", "%s", ruleReason(d))
	}
	if p.ProjectDir == "" {
		if a := b.agents[callerID]; a != nil {
			p.ProjectDir = b.workDirLocked(a)
		}
	}
	t := &model.Task{ID: b.nextID("t"), Title: p.Title, Body: firstNonEmpty(p.Body, p.Title), State: model.TaskBacklog, Role: p.Role,
		CreatedBy: caller.ID, ProjectDir: p.ProjectDir, Chain: b.chainOfLocked(caller.ID), CreatedAt: time.Now(), RuleIndex: -1}
	b.tasks[t.ID] = t
	b.saveTask(t)
	b.emit("task.created", caller.ID, t.ID, "", t)
	return t, nil
}

type TaskUpdateParams struct {
	ID      string  `json:"id"`
	State   *string `json:"state"`
	Title   *string `json:"title"`
	Body    *string `json:"body"`
	Outcome *string `json:"outcome"`
	Result  *string `json:"result"`
}

func (b *Broker) TaskUpdate(callerID string, p TaskUpdateParams) (*model.Task, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tasks[p.ID]
	if t == nil {
		return nil, errf("not_found", "no task %q", p.ID)
	}
	if callerID != "" && callerID != "user" && t.CreatedBy != callerID && t.AgentID != callerID {
		return nil, errf("denied", "only the user, the creator or the assignee may update %s", p.ID)
	}
	if p.Title != nil {
		t.Title = *p.Title
	}
	if p.Body != nil {
		t.Body = *p.Body
	}
	if p.Result != nil {
		t.Result = *p.Result
	}
	if p.State != nil {
		switch *p.State {
		case model.TaskDone:
			out := "completed"
			if p.Outcome != nil {
				out = *p.Outcome
			}
			b.finishTaskLocked(t, out, "")
			return t, nil
		case model.TaskQueued:
			if t.Role == "" {
				return nil, errf("bad_request", "a task needs a role to be queued; use delegate or set role")
			}
			if t.State == model.TaskBacklog && len(t.Candidates) == 0 {
				role := b.cfg.Roles[t.Role]
				t.Candidates, t.Profile = nil, role.Profile
				for _, tg := range b.candidatesLocked(role) {
					t.Candidates = append(t.Candidates, tg.ID())
				}
				t.Budget = model.Budget{MaxTurns: role.Budget.MaxTurns, MaxMinutes: role.Budget.MaxMinutes, MaxTokens: role.Budget.MaxTokens}
				t.BudgetUntil, t.Extensions = time.Time{}, 0
				t.RuleIndex = -1
			}
			t.State = model.TaskQueued
			go b.schedule()
		case model.TaskBacklog, model.TaskWorking, model.TaskNeedsUser:
			t.State = *p.State
		default:
			return nil, errf("bad_request", "unknown state %q", *p.State)
		}
	}
	if p.Outcome != nil {
		t.Outcome = *p.Outcome
	}
	b.saveTask(t)
	return t, nil
}

func (b *Broker) TaskClaim(callerID, id string) (*model.Task, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tasks[id]
	if t == nil {
		return nil, errf("not_found", "no task %q", id)
	}
	if t.State != model.TaskBacklog && t.State != model.TaskQueued {
		return nil, errf("conflict", "task %s is %s", id, t.State)
	}
	if callerID == "" || callerID == "user" {
		return nil, errf("bad_request", "the user claims a task by delegating it (queue it with a role)")
	}
	t.AgentID, t.State, t.StartedAt, t.TargetID = callerID, model.TaskWorking, time.Now(), callerID
	b.saveTask(t)
	return t, nil
}

func (b *Broker) TaskComment(callerID, id, text string) (*model.Post, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tasks[id]
	if t == nil {
		return nil, errf("not_found", "no task %q", id)
	}
	project, err := b.needProjectLocked(callerID)
	if err != nil {
		return nil, err
	}
	p := b.postForLocked(project, "task:"+id, firstNonEmpty(callerID, "user"), text)
	// a comment on a card reaches its assignee
	if t.AgentID != "" && t.AgentID != callerID && t.State != model.TaskDone {
		b.pushToAgentLocked(t.AgentID, fmt.Sprintf("[comment on %s from %s] %s", id, firstNonEmpty(callerID, "user"), text), adapter.ModeFollowUp)
	}
	return p, nil
}

func (b *Broker) TaskList(state string, limit int) []model.Task {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []model.Task{}
	for _, t := range b.tasks {
		if state == "" || t.State == state {
			c := *t
			c.Project = b.projectOfDirLocked(t.ProjectDir)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit <= 0 {
		limit = 200
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (b *Broker) TaskGet(id string) (*model.Task, []model.Post, []model.Event, error) {
	b.mu.Lock()
	t := b.tasks[id]
	if t == nil {
		b.mu.Unlock()
		return nil, nil, nil, errf("not_found", "no task %q", id)
	}
	c := *t
	c.Project = b.projectOfDirLocked(t.ProjectDir)
	b.mu.Unlock()
	posts, _ := b.st.Posts("task:"+id, 0, 500)
	evs, _ := b.eventsForTask(id)
	return &c, posts, evs, nil
}

// ---- approvals ----

type approvalRT struct {
	model.Approval
	cancel context.CancelFunc
}

func (b *Broker) requestApprovalLocked(caller policy.Caller, verb, target, role, class string, t *model.Task) *approvalRT {
	ap := &approvalRT{Approval: model.Approval{ID: b.nextID("a"), From: caller.ID, Verb: verb, Target: target, Role: role, Class: class,
		TaskID: t.ID, State: "pending", CreatedAt: time.Now()}}
	who := caller.ID
	if a := b.agents[caller.ID]; a != nil && a.Cwd != "" {
		who = fmt.Sprintf("%s (%s)", caller.ID, shortPath(a.Cwd))
	}
	ap.Summary = fmt.Sprintf("%s wants to dispatch %s: %s", who, strings.TrimPrefix(target, "role:"), truncate(t.Title, 100))
	b.approvals[ap.ID] = ap
	b.st.Put("approval", ap.ID, &ap.Approval)
	b.emit("approval.requested", caller.ID, t.ID, "user", ap.Approval)
	ctx, cancel := context.WithTimeout(b.ctx, b.cfg.AskTimeout())
	ap.cancel = cancel
	if b.cfg.Notify.Desktop {
		go func(id, summary string) {
			act, err := notify.Desktop(ctx, "agents.teams: approval needed", summary, []notify.Action{
				{Key: "allow", Label: "Allow"}, {Key: "block", Label: "Block"}, {Key: "always", Label: "Always allow"}, {Key: "open", Label: "Open"}})
			if err != nil || act == "" {
				return
			}
			if act == "open" {
				notify.OpenURL(b.opts.DashboardURL + "#/task/" + t.ID)
				return
			}
			b.ApprovalDecide("user", id, act)
		}(ap.ID, ap.Summary)
	}
	if b.cfg.Notify.AgentsAway == "always" {
		go notify.Phone(b.ctx, "agents.teams: approval needed", ap.Summary)
	}
	return ap
}

func shortPath(p string) string {
	parts := strings.Split(strings.TrimRight(p, "/"), "/")
	if len(parts) > 2 {
		return strings.Join(parts[len(parts)-2:], "/")
	}
	return p
}

func (b *Broker) ApprovalList() []model.Approval {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []model.Approval{}
	for _, a := range b.approvals {
		if a.State == "pending" {
			out = append(out, a.Approval)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (b *Broker) ApprovalDecide(by, id, decision string) (*model.Approval, error) {
	switch decision {
	case "allow", "block", "always":
	default:
		return nil, errf("bad_request", "decision must be allow, block or always")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ap := b.approvals[id]
	if ap == nil {
		return nil, errf("not_found", "no pending approval %q", id)
	}
	if ap.State != "pending" {
		return nil, errf("conflict", "approval %s is already %s", id, ap.State)
	}
	b.decideLocked(ap, decision, by)
	a := ap.Approval
	return &a, nil
}

func (b *Broker) decideLocked(ap *approvalRT, decision, by string) {
	if ap.cancel != nil {
		ap.cancel()
	}
	ap.DecidedBy, ap.DecidedAt = by, time.Now()
	t := b.tasks[ap.TaskID]
	switch decision {
	case "allow", "always":
		ap.State = "allowed"
		if decision == "always" {
			b.addAlwaysRuleLocked(ap)
		}
		if t != nil && t.State == model.TaskPendingApproval {
			if t.TargetID != "" {
				if target := b.agents[t.TargetID]; target != nil && target.State != "exited" {
					b.assignExistingLocked(t, target)
				} else {
					b.finishTaskLocked(t, "failed", "target agent left before approval")
				}
			} else {
				t.State = model.TaskQueued
				b.saveTask(t)
				go b.schedule()
			}
		}
	default: // block / expired
		if decision == "expired" {
			ap.State = "expired"
		} else {
			ap.State = "blocked"
		}
		if t != nil && t.State == model.TaskPendingApproval {
			b.finishTaskLocked(t, "blocked", "the user did not approve ("+ap.State+")")
		}
	}
	b.st.Put("approval", ap.ID, &ap.Approval)
	delete(b.approvals, ap.ID)
	b.emit("approval.decided", ap.From, ap.TaskID, ap.From, ap.Approval)
}

// addAlwaysRuleLocked inserts an allow rule after the leading deny rules.
func (b *Broker) addAlwaysRuleLocked(ap *approvalRT) {
	from := ap.From
	if a := b.agents[ap.From]; a != nil {
		if a.Kind == "spawned" {
			from = "spawned:*"
		} else {
			from = a.Harness
		}
	}
	r := config.Rule{From: from, Verb: ap.Verb, To: ap.Target, ToClass: ap.Class, Action: "allow", Note: "added by 'Always allow' on " + ap.ID}
	rules := b.cfg.Policy.Rules
	i := 0
	for i < len(rules) && rules[i].Action == "deny" {
		i++
	}
	nr := append(append(append([]config.Rule{}, rules[:i]...), r), rules[i:]...)
	nc := *b.cfg
	nc.Policy.Rules = nr
	if err := config.Save(&nc); err != nil {
		b.log.Printf("save config: %v", err)
		return
	}
	b.applyConfigLocked(&nc)
}

func (b *Broker) notifyUser(title, body string) {
	b.mu.Lock()
	desk, phone := b.cfg.Notify.Desktop, b.cfg.Notify.AgentsAway == "always"
	b.mu.Unlock()
	if desk {
		notify.Desktop(b.ctx, title, body, nil)
	}
	if phone {
		notify.Phone(b.ctx, title, body)
	}
}
