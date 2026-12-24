package broker

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/lease"
	"github.com/atretador/agents.teams/internal/model"
)

// Capacity: every model in the registry ([models]) says which counted resources a
// busy worker on it holds (uses, plus a private pool for max_parallel) and which
// exclusive leases block it (blocked_by). Those holdings are ordinary leases, so the
// lease bars, at_lease_status and at_lease_acquire all see the same numbers.
//
// The decision to start a worker and the reservation of its capacity happen together
// under b.mu, so a caller told "running" really has a slot, and a caller told "busy"
// really had none.

// modelLeaseTTL keeps model leases alive for as long as their holder occupies capacity;
// they are released explicitly, never by expiry.
const modelLeaseTTL = 10 * 365 * 24 * time.Hour

// reservation is capacity taken for a task between deciding to start it and its worker existing.
type reservation struct {
	entry  string
	leases []string
	notes  []string // what the worker will hold, and where it shares hardware
}

// targetLocked resolves a candidate id or an agent's model entry. An attached
// session's entry is "harness:name"; it is found in the registry by the name its
// harness uses for the model.
func (b *Broker) targetLocked(entry string) config.Target {
	if t, ok := b.cfg.TargetByID(entry); ok && t.Model != "" {
		return t
	}
	if h, name, ok := strings.Cut(entry, ":"); ok {
		t, _ := b.cfg.TargetFor(h, name)
		return t
	}
	return config.Target{Name: entry}
}

// refOf returns the "harness:model" a candidate runs.
func (b *Broker) refOf(entry string) string { return b.targetLocked(entry).Ref() }

func (b *Broker) classOf(entry string) string { return b.classOfTarget(b.targetLocked(entry)) }

// classOfTarget: claude for the claude harness (Claude plan usage), else the model's
// or provider's type, else inferred from pi's provider URLs, else cloud.
func (b *Broker) classOfTarget(t config.Target) string {
	if t.Harness == "claude" {
		return "claude"
	}
	if ty := t.Type(); ty != "" {
		return ty
	}
	prov := t.Provider
	if t.Model == "" {
		prov, _, _ = strings.Cut(t.Name, "/")
	}
	if c, ok := b.cfg.Classes[prov]; ok && c != "" {
		return c
	}
	if p, ok := b.providers[prov]; ok {
		return p.Class
	}
	return "cloud"
}

// availLocked reports whether a harness can start workers here (its binary is installed).
func (b *Broker) availLocked(h string) bool { return b.installed[h] }

// candidatesLocked expands a role into the targets to try, in order.
func (b *Broker) candidatesLocked(r config.Role) []config.Target {
	return b.cfg.Candidates(r, b.availLocked)
}

// occupyingLocked reports whether an agent holds model capacity right now.
// A spawned worker does while it has a turn running or its task is open; an idle
// worker whose task is done does not, even though its process lives until idle_timeout.
// An attached session does according to its model's `attached` setting.
func (b *Broker) occupyingLocked(a *agentRT) bool {
	if a.State == "exited" {
		return false
	}
	if a.Kind == "spawned" {
		if a.busy {
			return true
		}
		t := b.tasks[a.TaskID]
		return t != nil && t.State != model.TaskDone && t.State != model.TaskBacklog
	}
	t := b.targetLocked(a.modelEntry)
	if t.Model == "" {
		return false // not in the registry: nothing to hold
	}
	switch t.Def.Attached {
	case "always":
		return true
	case "never":
		return false
	}
	return a.State == "working"
}

func (b *Broker) runningInClassLocked(class string) int {
	n := 0
	for _, a := range b.agents {
		if a.Kind == "spawned" && a.Class == class && b.occupyingLocked(a) {
			n++
		}
	}
	return n
}

func (b *Broker) spawnedLocked() int {
	n := 0
	for _, a := range b.agents {
		if a.Kind == "spawned" && a.State != "exited" {
			n++
		}
	}
	return n
}

func (b *Broker) needsLocked(t config.Target) []lease.Request {
	var out []lease.Request
	for _, n := range b.cfg.Needs(t) {
		out = append(out, lease.Request{Resource: n.Resource, Amount: n.Amount, Key: n.Key, Slots: n.Slots, Soft: n.Soft, Share: n.Share})
	}
	return out
}

// modelRoomLocked returns "" if a new worker on entry could start now, else why not.
func (b *Broker) modelRoomLocked(entry string) string {
	t := b.targetLocked(entry)
	class := b.classOfTarget(t)
	if b.cfg.Limits.MaxSpawned > 0 && b.spawnedLocked() >= b.cfg.Limits.MaxSpawned {
		return fmt.Sprintf("%d workers are already running (limits.max_spawned)", b.cfg.Limits.MaxSpawned)
	}
	if lim := b.cfg.Limits.Class[class]; lim > 0 && b.runningInClassLocked(class) >= lim {
		return fmt.Sprintf("the %s class is at its limit of %d busy workers (limits.class.%s)", class, lim, class)
	}
	blocked := append([]string(nil), t.Prov.BlockedBy...)
	if t.Model == "" && class == "local" {
		// not in the registry: a local model is blocked by any whole-GPU lease, as before the registry
		for rn, r := range b.cfg.Resources {
			if r.Kind == "exclusive" && strings.HasPrefix(rn, "gpu") {
				blocked = append(blocked, rn)
			}
		}
		sort.Strings(blocked)
	}
	for _, rn := range blocked {
		if l, held := b.leases.ExclusiveHolder(rn); held {
			return fmt.Sprintf("%s is held exclusively by %s (%s)", rn, leaseWho(l), firstNonEmpty(l.Reason, "no reason given"))
		}
		if p := b.leases.PendingFor(rn, ""); p != nil {
			return fmt.Sprintf("%s is about to be held exclusively by %s (%s); new work waits", rn, p.Owner, firstNonEmpty(p.Reason, "no reason given"))
		}
	}
	for _, req := range b.needsLocked(t) {
		ok, holders, err := b.leases.Check(req)
		if err != nil {
			return err.Error()
		}
		if !ok {
			return b.fullReason(req, holders)
		}
	}
	return ""
}

func (b *Broker) fullReason(req lease.Request, holders []model.Lease) string {
	if p := b.leases.PendingFor(req.Resource, req.Owner); p != nil {
		return fmt.Sprintf("%s is being cleared for exclusive use by %s (%s); new work on it waits until that is done", req.Resource, p.Owner, firstNonEmpty(p.Reason, "no reason given"))
	}
	used := 0
	var who []string
	for _, h := range holders {
		used += h.Amount
		w := leaseWho(h)
		if h.Amount > 1 {
			w += fmt.Sprintf(" ×%d", h.Amount)
		}
		if h.Key != "" && h.Key != req.Key {
			w += " on " + h.Key
		}
		if h.Reason != "" {
			w += " (" + h.Reason + ")"
		}
		who = append(who, w)
	}
	by := ""
	if len(who) > 0 {
		by = " by " + strings.Join(who, ", ")
	}
	r := b.cfg.LeaseResources()[req.Resource]
	if r.Kind == "switched" {
		for _, h := range holders {
			if h.Exclusive {
				return fmt.Sprintf("%s is held whole%s", req.Resource, by)
			}
			if h.Key != req.Key {
				return fmt.Sprintf("%s serves one model at a time and is busy with %s%s; %s has to wait until it is idle", req.Resource, h.Key, by, req.Key)
			}
		}
		return fmt.Sprintf("%s: %s is at %d of %d requests%s", req.Resource, req.Key, used, max(req.Slots, 1), by)
	}
	return fmt.Sprintf("%s is full: %d of %d in use%s", req.Resource, used+r.Reserved, r.Total, by)
}

// reserveLocked takes the capacity a worker on entry needs, all or nothing.
func (b *Broker) reserveLocked(entry, owner, why string) ([]string, string) {
	ids, _, r := b.reserveNotedLocked(entry, owner, "", why)
	return ids, r
}

// leaseNotesLocked says which hardware a worker on entry will hold while it is busy, and
// warns where that is already in use (shared hardware: not refused, but timings will not be clean).
func (b *Broker) leaseNotesLocked(entry string) []string {
	var held, warn []string
	for _, req := range b.needsLocked(b.targetLocked(entry)) {
		if !req.Soft {
			continue
		}
		res := b.cfg.LeaseResources()[req.Resource]
		held = append(held, fmt.Sprintf("%s %d%s", req.Resource, req.Amount, unitSuffix(res.Unit)))
		hard := req
		hard.Soft = false
		if ok, holders, err := b.leases.Check(hard); err == nil && !ok {
			warn = append(warn, "shared: "+b.fullReason(req, holders))
		}
	}
	if len(held) == 0 {
		return nil
	}
	return append([]string{"while busy this worker holds " + strings.Join(held, ", ")}, warn...)
}

func unitSuffix(u string) string {
	if u == "" {
		return ""
	}
	return " " + u
}

// reserveNotedLocked takes a worker's capacity for requester (the agent or user that asked for the work);
// task is a note on the leases.
func (b *Broker) reserveNotedLocked(entry, owner, task, why string) ([]string, []string, string) {
	if r := b.modelRoomLocked(entry); r != "" {
		return nil, nil, r
	}
	notes := b.leaseNotesLocked(entry)
	var ids []string
	for _, req := range b.needsLocked(b.targetLocked(entry)) {
		req.Owner, req.Task, req.Reason, req.TTL, req.Auto = owner, task, why, modelLeaseTTL, true
		l, holders, err := b.leases.Acquire(req)
		if err != nil || l == nil {
			b.releaseLeasesLocked(ids)
			if err != nil {
				return nil, nil, err.Error()
			}
			return nil, nil, b.fullReason(req, holders)
		}
		ids = append(ids, l.ID)
		b.emit("lease.granted", owner, "", "", l)
	}
	return ids, notes, ""
}

func (b *Broker) releaseLeasesLocked(ids []string) {
	for _, id := range ids {
		if l, ok := b.leases.Release(id); ok {
			b.emit("lease.released", l.Owner, "", "", l)
		}
	}
}

// syncModelLeasesLocked makes an agent's model leases match whether it occupies capacity.
// Re-taking capacity here is forced: the work is already running (an attached session,
// or a follow-up turn for an idle worker), so the pool shows over-subscribed and new
// delegations are turned away instead.
func (b *Broker) syncModelLeasesLocked(a *agentRT) {
	want := b.occupyingLocked(a)
	switch {
	case want && len(a.modelLeases) == 0:
		t := b.targetLocked(a.modelEntry)
		for _, req := range b.needsLocked(t) {
			req.Owner, req.Force, req.Reason, req.TTL, req.Auto = a.ID, true, t.Label()+" in use", modelLeaseTTL, true
			l, _, err := b.leases.Acquire(req)
			if err == nil && l != nil {
				a.modelLeases = append(a.modelLeases, l.ID)
				b.emit("lease.granted", a.ID, a.TaskID, "", l)
			}
		}
	case !want && len(a.modelLeases) > 0:
		b.releaseLeasesLocked(a.modelLeases)
		a.modelLeases = nil
		go b.schedule()
	}
	// A managed model's runtime is stopped when its occupancy ends, whether or not it held leases.
	if a.occupied && !want {
		b.unloadIfIdleLocked(a.modelEntry)
	}
	a.occupied = want
}

// ruleRoomLocked checks a policy rule's max_concurrent and max_per_hour for one more
// start. extra is 1 when the new delegation is not yet in the rule's history.
func (b *Broker) ruleRoomLocked(idx int, now time.Time, extra int) string {
	if idx < 0 || idx >= len(b.cfg.Policy.Rules) {
		return ""
	}
	r := b.cfg.Policy.Rules[idx]
	if r.MaxConcurrent > 0 && b.runningForRuleLocked(idx) >= r.MaxConcurrent {
		return fmt.Sprintf("policy rule %d allows %d at once", idx, r.MaxConcurrent)
	}
	if r.MaxPerHour > 0 {
		n := extra
		for _, ts := range b.ruleHist[idx] {
			if now.Sub(ts) < time.Hour {
				n++
			}
		}
		if n > r.MaxPerHour {
			return fmt.Sprintf("rate limit: policy rule %d allows %d per hour", idx, r.MaxPerHour)
		}
	}
	return ""
}

// tryStartLocked decides whether t can start now and, if so, reserves the capacity of
// the first model in its chain that has room. It returns "" on success, else why not.
func (b *Broker) tryStartLocked(t *model.Task, now time.Time, extra int) string {
	if b.paused {
		return "the user has paused all workers"
	}
	if r := b.ruleRoomLocked(t.RuleIndex, now, extra); r != "" {
		return r
	}
	var why []string
	for _, c := range t.Candidates {
		label := b.targetLocked(c).Label()
		if d := b.down[c]; d != nil {
			why = append(why, label+": out of the rotation after a provider error ("+d.Kind+"), probed every "+probeEvery.String())
			continue
		}
		ids, notes, r := b.reserveNotedLocked(c, firstNonEmpty(t.CreatedBy, "user"), t.ID, fmt.Sprintf("worker for %s (%s on %s)", t.ID, firstNonEmpty(t.Role, "task"), label))
		if r == "" {
			b.reserved[t.ID] = reservation{entry: c, leases: ids, notes: notes}
			return ""
		}
		why = append(why, label+": "+r)
	}
	return strings.Join(why, "; ")
}

// ActivityParams reports what an attached session is doing, so its model's capacity
// can be counted while it works.
type ActivityParams struct {
	State string `json:"state"` // working | idle
	Model string `json:"model"` // optional: the session switched model
}

func (b *Broker) Activity(id string, p ActivityParams) error {
	switch p.State {
	case "working", "idle":
	default:
		return errf("bad_request", "state must be working or idle")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.agents[id]
	if a == nil || a.State == "exited" {
		return errf("not_found", "unknown agent %q", id)
	}
	if a.Kind != "attached" {
		return errf("bad_request", "only attached sessions report activity")
	}
	if p.Model != "" && p.Model != a.Model {
		b.setModelLocked(a, p.Model)
	}
	b.setStateLocked(a, p.State)
	return nil
}

// setModelLocked switches an attached session's model, moving any capacity it holds.
func (b *Broker) setModelLocked(a *agentRT, mdl string) {
	a.Model = mdl
	a.modelEntry = a.Harness + ":" + mdl
	a.Class = b.classOf(a.modelEntry)
	b.releaseLeasesLocked(a.modelLeases)
	a.modelLeases = nil
	b.syncModelLeasesLocked(a)
	b.saveAgent(a)
}

// leaseWho names a lease's holder: whoever asked for it, and the subagent using it.
func leaseWho(l model.Lease) string {
	if l.Worker != "" && l.Worker != l.Owner {
		return l.Owner + " (via " + l.Worker + ")"
	}
	return l.Owner
}

// leasePendingLocked reacts to an exclusive request that has to wait: it tells the ops channel and the
// agents that requested the work now holding the resource, so they can wrap up and stop delegating.
func (b *Broker) leasePendingLocked(p model.PendingLease, holders []model.Lease) {
	b.emit("lease.pending", p.Owner, "", "", p)
	seen := map[string]bool{p.Owner: true}
	var names []string
	for _, h := range holders {
		names = append(names, leaseWho(h))
		if seen[h.Owner] {
			continue
		}
		seen[h.Owner] = true
		a := b.agents[h.Owner]
		if a == nil || a.State == "exited" {
			continue
		}
		text := fmt.Sprintf("[agents.teams] %s needs exclusive access to %s (%s). Let the work already running finish, do not delegate anything new that uses %s, and release any lease you hold on it. New delegations on it are paused until %s is done.",
			p.Owner, p.Resource, firstNonEmpty(p.Reason, "no reason given"), p.Resource, p.Owner)
		if a.Kind == "spawned" {
			b.pushToAgentLocked(a.ID, text, adapter.ModeSteer)
			continue
		}
		b.emit("message", "agents.teams", "", a.ID, map[string]any{"id": b.nextID("m"), "from": "agents.teams", "text": text, "mode": string(adapter.ModeSteer), "urgent": true})
	}
	b.postLocked("ops", "agents.teams", fmt.Sprintf("⏳ %s wants %s exclusively (%s); new work on it is paused. Held by: %s", p.Owner, p.Resource, firstNonEmpty(p.Reason, "no reason given"), firstNonEmpty(strings.Join(names, ", "), "nobody")))
}

func (b *Broker) onLeasePending(p model.PendingLease, started bool) {
	if started {
		b.mu.Lock()
		var holders []model.Lease
		res, _ := b.leases.Status()
		for _, r := range res {
			if r.Name == p.Resource {
				holders = r.Holders
			}
		}
		b.leasePendingLocked(p, holders)
		b.mu.Unlock()
		return
	}
	b.mu.Lock()
	b.emit("lease.pending_ended", p.Owner, "", "", p)
	b.mu.Unlock()
	b.schedule()
}
