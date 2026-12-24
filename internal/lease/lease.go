// Package lease implements counted and exclusive resource leases with TTLs.
package lease

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/atretador/agents.teams/internal/config"
	"github.com/atretador/agents.teams/internal/model"
)

type Manager struct {
	mu        sync.Mutex
	cond      *sync.Cond
	resources map[string]config.Resource
	caps      map[string]map[string]int // project -> counted resource -> the most its leases may hold together
	leases    map[string]*model.Lease
	next      int
	now       func() time.Time
	pending   []*model.PendingLease
	// OnPending is called (on its own goroutine) when an exclusive request starts waiting
	// (started) and when it stops, granted or not.
	OnPending func(p model.PendingLease, started bool)
	// OnChange is called with the last id given out and all leases whenever a lease is granted, changes
	// or ends. The manager is locked meanwhile: it must not call back into it.
	OnChange func(last int, leases []model.Lease)
}

func New(res map[string]config.Resource) *Manager {
	m := &Manager{resources: res, leases: map[string]*model.Lease{}, now: time.Now}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// SetResources swaps in a new resource table (config reload). Existing leases stay.
func (m *Manager) SetResources(res map[string]config.Resource) {
	m.mu.Lock()
	m.resources = res
	m.mu.Unlock()
	m.cond.Broadcast()
}

// SetProjects swaps in the projects' caps and works out again which project each lease counts for:
// projects come and go, and move to another folder. Requests that wait look again, so a raised cap
// lets them through.
func (m *Manager) SetProjects(caps map[string]map[string]int, projectOf func(model.Lease) string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.caps = caps
	for _, l := range m.leases {
		if !l.Auto {
			l.Project = projectOf(*l)
		}
	}
	m.changedLocked()
	m.cond.Broadcast()
}

// Restore puts back the leases held before the broker restarted, under their old ids. last is the last
// id that was given out then: no id is used twice.
func (m *Manager) Restore(last int, leases []model.Lease) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next = max(m.next, last)
	for _, l := range leases {
		m.leases[l.ID] = &l
	}
}

func (m *Manager) changedLocked() {
	if m.OnChange == nil {
		return
	}
	all := make([]model.Lease, 0, len(m.leases))
	for _, l := range m.leases {
		all = append(all, *l)
	}
	m.OnChange(m.next, all)
}

type Request struct {
	Owner     string
	Resource  string
	Amount    int
	Min       int
	Exclusive bool
	Reason    string
	TTL       time.Duration
	Wait      time.Duration
	// Force grants the full amount even over capacity. The broker uses it for work it
	// cannot refuse (an attached session that is already running a local model), so the
	// resource shows as over-subscribed and new requests are turned away.
	Force bool
	// Soft grants the amount even when the resource is over-subscribed, so sharing is allowed
	// and only reported; it is still refused while someone holds the resource exclusively
	// (a profiling run needs the hardware to itself).
	Soft bool
	// Key and Slots apply to switched resources: a server that serves one model at a
	// time. A lease is granted while every holder has the same Key and fewer than
	// Slots of them hold it; a different Key waits until the resource is idle.
	Key   string
	Slots int
	// Share groups leases on one resource that use the same hardware (workers on different
	// models of one provider): the group holds the largest amount among them, not the sum,
	// and keeps it until its last member is released.
	Share string
	// Task and Worker are notes carried on the lease: what it was taken for, and which subagent
	// is using it. A lease with a Worker ends when that worker does.
	Task, Worker string
	// Project is whose cap the lease counts against ("" = no project's).
	Project string
	// Auto marks a lease the broker takes for a model's capacity. It counts for the machine and for no
	// project: one worker on a local model would otherwise use up a small project's threads.
	Auto bool
}

func (r Request) wantsExclusive(res config.Resource) bool {
	return r.Exclusive || res.Kind == "exclusive"
}

// blockedByPendingLocked: an exclusive request that has been waiting longer than this one comes first,
// so a resource being drained for it takes no new holders.
func (m *Manager) blockedByPendingLocked(resource, owner string, since time.Time) *model.PendingLease {
	for _, p := range m.pending {
		if p.Resource == resource && p.Owner != owner && p.Since.Before(since) {
			return p
		}
	}
	return nil
}

// PendingFor returns the exclusive request waiting on resource that owner would queue behind, if any.
func (m *Manager) PendingFor(resource, owner string) *model.PendingLease {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.blockedByPendingLocked(resource, owner, m.now().Add(time.Hour)); p != nil {
		c := *p
		return &c
	}
	return nil
}

func (m *Manager) usedLocked(name string) (used int, exclusiveHeld bool, holders []model.Lease) {
	for _, l := range m.leases {
		if l.Resource == name {
			if l.Share == "" {
				used += l.Amount
			}
			if l.Exclusive {
				exclusiveHeld = true
			}
			holders = append(holders, *l)
		}
	}
	groups := map[string]int{}
	for _, l := range holders {
		if l.Share != "" {
			groups[l.Share] = max(groups[l.Share], l.Amount)
		}
	}
	for _, a := range groups {
		used += a
	}
	sort.Slice(holders, func(i, j int) bool { return holders[i].AcquiredAt.Before(holders[j].AcquiredAt) })
	return
}

// projectUsedLocked is what a project's leases on a resource hold together.
func (m *Manager) projectUsedLocked(project, resource string) int {
	n := 0
	for _, l := range m.leases {
		if l.Project == project && l.Resource == resource {
			n += l.Amount
		}
	}
	return n
}

// capLocked is a project's cap on a resource; 0 = none.
func (m *Manager) capLocked(project, resource string) int {
	if project == "" {
		return 0
	}
	return m.caps[project][resource]
}

// Left says what is left of a counted resource, for the machine and for project ("" = no project).
// It is nil for a resource that is not counted.
func (m *Manager) Left(resource, project string) *model.Available {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.resources[resource]
	if !ok || res.Kind != "counted" {
		return nil
	}
	used, _, _ := m.usedLocked(resource) // what ran out is left to Expire, which reports it
	total := max(res.Total-res.Reserved, 0)
	a := &model.Available{Machine: model.MachineRoom{Total: total, Used: used, Free: max(total-used, 0)}}
	a.Free = a.Machine.Free
	if project != "" {
		p := &model.ProjectRoom{Name: project, Cap: m.capLocked(project, resource), Used: m.projectUsedLocked(project, resource), Free: a.Free}
		if p.Cap > 0 {
			p.Free = max(p.Cap-p.Used, 0)
			a.Free = min(a.Free, p.Free)
		}
		a.Project = p
	}
	return a
}

// tryLocked returns the granted amount (0 = not now).
func (m *Manager) tryLocked(r Request, since time.Time) (int, error) {
	res, ok := m.resources[r.Resource]
	if !ok {
		return 0, fmt.Errorf("unknown resource %q", r.Resource)
	}
	if !r.Force && m.blockedByPendingLocked(r.Resource, r.Owner, since) != nil {
		return 0, nil
	}
	if r.Force {
		if r.Amount <= 0 {
			return 1, nil
		}
		return r.Amount, nil
	}
	used, excl, holders := m.usedLocked(r.Resource)
	if excl {
		return 0, nil
	}
	if r.Share != "" && res.Kind == "counted" && !r.Exclusive {
		// the hardware is already held for this group: another member costs nothing extra
		for _, h := range holders {
			if h.Share == r.Share && h.Amount >= max(r.Amount, 1) {
				return max(r.Amount, 1), nil
			}
		}
	}
	if r.Soft && res.Kind == "counted" {
		return max(r.Amount, 1), nil
	}
	if res.Kind == "switched" {
		if r.Exclusive { // the whole server: only when idle
			if len(holders) > 0 {
				return 0, nil
			}
			return 1, nil
		}
		for _, h := range holders {
			if h.Key != r.Key {
				return 0, nil
			}
		}
		amt, slots := max(r.Amount, 1), max(r.Slots, 1)
		if used+amt > slots {
			return 0, nil
		}
		return amt, nil
	}
	if res.Kind == "exclusive" || r.Exclusive {
		if len(holders) > 0 {
			return 0, nil
		}
		if res.Kind == "exclusive" {
			return 1, nil
		}
		free := res.Total - res.Reserved // exclusive on a counted resource takes all that is free
		if c := m.capLocked(r.Project, r.Resource); c > 0 {
			free = min(free, c) // nobody else may use it meanwhile, but the project still keeps to its cap
		}
		return max(free, 0), nil
	}
	free := res.Total - res.Reserved - used
	amt := max(r.Amount, 1)
	least := r.Min
	if least <= 0 || least > amt {
		least = amt
	}
	if amt > res.Total-res.Reserved {
		return 0, fmt.Errorf("%s: asked for %d but only %d exist (total %d, reserved %d)", r.Resource, amt, res.Total-res.Reserved, res.Total, res.Reserved)
	}
	if c := m.capLocked(r.Project, r.Resource); c > 0 {
		if least > c {
			return 0, fmt.Errorf("%s: asked for %d but project %s is capped at %d for all its sessions together", r.Resource, least, r.Project, c)
		}
		free = min(free, c-m.projectUsedLocked(r.Project, r.Resource))
	}
	if free >= amt {
		return amt, nil
	}
	if free >= least {
		return free, nil
	}
	return 0, nil
}

// Acquire grants a lease, blocking up to r.Wait. Returns nil lease (and current holders) if not granted.
func (m *Manager) Acquire(r Request) (*model.Lease, []model.Lease, error) {
	if r.TTL <= 0 {
		r.TTL = 15 * time.Minute
	}
	deadline := m.now().Add(r.Wait)
	m.mu.Lock()
	defer m.mu.Unlock()
	var timer *time.Timer
	if r.Wait > 0 {
		timer = time.AfterFunc(r.Wait, func() { m.cond.Broadcast() })
		defer timer.Stop()
	}
	since := m.now()
	var mine *model.PendingLease
	defer func() {
		if mine == nil {
			return
		}
		for i, p := range m.pending {
			if p == mine {
				m.pending = append(m.pending[:i], m.pending[i+1:]...)
				break
			}
		}
		if m.OnPending != nil {
			go m.OnPending(*mine, false)
		}
		m.cond.Broadcast()
	}()
	for {
		m.expireLocked()
		amt, err := m.tryLocked(r, since)
		if err != nil {
			return nil, nil, err
		}
		if amt > 0 {
			m.next++
			now := m.now()
			l := &model.Lease{ID: fmt.Sprintf("l-%d", m.next), Resource: r.Resource, Amount: amt,
				Exclusive: r.Exclusive || m.resources[r.Resource].Kind == "exclusive", Owner: r.Owner, Reason: r.Reason,
				Task: r.Task, Worker: r.Worker, Project: r.Project, Auto: r.Auto,
				Key: r.Key, Slots: r.Slots, Share: r.Share, AcquiredAt: now, ExpiresAt: now.Add(r.TTL)}
			m.leases[l.ID] = l
			m.changedLocked()
			c := *l
			return &c, nil, nil
		}
		if r.Wait <= 0 || !m.now().Before(deadline) {
			_, _, holders := m.usedLocked(r.Resource)
			return nil, holders, nil
		}
		if mine == nil && r.wantsExclusive(m.resources[r.Resource]) {
			m.next++
			mine = &model.PendingLease{ID: fmt.Sprintf("p-%d", m.next), Resource: r.Resource, Owner: r.Owner, Reason: r.Reason, Since: since}
			m.pending = append(m.pending, mine)
			if m.OnPending != nil {
				go m.OnPending(*mine, true)
			}
		}
		m.cond.Wait()
	}
}

// Check reports, without granting anything, whether r could be granted right now,
// and who holds the resource.
func (m *Manager) Check(r Request) (bool, []model.Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked()
	amt, err := m.tryLocked(r, m.now())
	_, _, holders := m.usedLocked(r.Resource)
	return amt > 0, holders, err
}

// SetWorker notes which subagent now uses these leases (a reservation becoming a worker's).
// The owner stays whoever asked for the work.
func (m *Manager) SetWorker(ids []string, worker string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		if l, ok := m.leases[id]; ok {
			l.Worker = worker
		}
	}
}

// ExclusiveHolder returns the lease holding resource exclusively, if any.
func (m *Manager) ExclusiveHolder(resource string) (model.Lease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.leases {
		if l.Resource == resource && l.Exclusive {
			return *l, true
		}
	}
	return model.Lease{}, false
}

// Renew extends a lease by ttl from now (0 = 15 minutes). With an amount it lowers what the lease holds,
// which gives part of it back without letting go of the rest; the expiry then only changes when ttl is
// given too. More than it holds takes a new lease.
func (m *Manager) Renew(id string, ttl time.Duration, amount int) (*model.Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.leases[id]
	if !ok {
		return nil, fmt.Errorf("no lease %s (expired or released)", id)
	}
	if amount > 0 && amount != l.Amount {
		if l.Exclusive {
			return nil, fmt.Errorf("lease %s holds all of %s: release it instead", id, l.Resource)
		}
		if amount > l.Amount {
			return nil, fmt.Errorf("lease %s holds %d: renewing can only lower that, acquire another lease for more", id, l.Amount)
		}
		l.Amount = amount
		m.cond.Broadcast()
	}
	if ttl <= 0 && amount <= 0 {
		ttl = 15 * time.Minute
	}
	if ttl > 0 {
		l.ExpiresAt = m.now().Add(ttl)
	}
	m.changedLocked()
	c := *l
	return &c, nil
}

func (m *Manager) Get(id string) (model.Lease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.leases[id]
	if !ok {
		return model.Lease{}, false
	}
	return *l, true
}

func (m *Manager) Release(id string) (model.Lease, bool) {
	m.mu.Lock()
	l, ok := m.leases[id]
	if ok {
		delete(m.leases, id)
		m.changedLocked()
	}
	m.mu.Unlock()
	m.cond.Broadcast()
	if !ok {
		return model.Lease{}, false
	}
	return *l, true
}

// ReleaseFor drops what goes when agent id goes: leases it uses as a worker, and leases it took
// for itself. Leases it requested for its workers stay until those workers end.
func (m *Manager) ReleaseFor(id string) []model.Lease {
	m.mu.Lock()
	var out []model.Lease
	for lid, l := range m.leases {
		if l.Worker == id || (l.Owner == id && l.Worker == "" && l.Task == "") {
			out = append(out, *l)
			delete(m.leases, lid)
		}
	}
	if len(out) > 0 {
		m.changedLocked()
	}
	m.mu.Unlock()
	m.cond.Broadcast()
	return out
}

func (m *Manager) expireLocked() []model.Lease {
	now := m.now()
	var out []model.Lease
	for id, l := range m.leases {
		if !now.Before(l.ExpiresAt) {
			out = append(out, *l)
			delete(m.leases, id)
		}
	}
	if len(out) > 0 {
		m.changedLocked()
	}
	return out
}

// Expire drops expired leases and returns them.
func (m *Manager) Expire() []model.Lease {
	m.mu.Lock()
	out := m.expireLocked()
	m.mu.Unlock()
	if len(out) > 0 {
		m.cond.Broadcast()
	}
	return out
}

// Held reports whether any lease on resource is held by someone other than owner.
func (m *Manager) HeldByOther(resource, owner string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.leases {
		if l.Resource == resource && l.Owner != owner && l.Exclusive {
			return true
		}
	}
	return false
}

// Holds reports whether owner has any lease.
func (m *Manager) Holds(owner string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.leases {
		if l.Owner == owner {
			return true
		}
	}
	return false
}

func (m *Manager) Status() ([]model.Resource, []model.Lease) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var res []model.Resource
	var all []model.Lease
	names := make([]string, 0, len(m.resources))
	for n := range m.resources {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := m.resources[n]
		used, _, holders := m.usedLocked(n)
		if holders == nil {
			holders = []model.Lease{}
		}
		mr := model.Resource{Name: n, Kind: r.Kind, Total: r.Total, Used: used, Reserved: r.Reserved, Unit: r.Unit, Note: r.Note, Holders: holders}
		for _, p := range m.pending {
			if p.Resource == n {
				mr.Pending = append(mr.Pending, *p)
			}
		}
		if r.Kind == "switched" {
			// total is the serving model's slots (1 when idle or held whole)
			mr.Total = 1
			if len(holders) > 0 && !holders[0].Exclusive {
				mr.Key, mr.Total = holders[0].Key, max(holders[0].Slots, 1)
			}
		}
		res = append(res, mr)
		all = append(all, holders...)
	}
	// leases on resources removed from config
	for _, l := range m.leases {
		if _, ok := m.resources[l.Resource]; !ok {
			all = append(all, *l)
		}
	}
	if all == nil {
		all = []model.Lease{}
	}
	return res, all
}
