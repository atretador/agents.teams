package broker

import (
	"encoding/json"
	"sort"

	"github.com/atretador/agents.teams/internal/model"
)

// Leases agents took for themselves are saved, so that a restarted broker still knows what their running
// work uses; counting from 0 would hand it all out a second time. Leases for a model's capacity (Auto)
// are not: the broker takes those again by itself.

const savedLeasesKey = "leases"

type savedLeases struct {
	Last   int           `json:"last"` // the last lease id given out
	Leases []model.Lease `json:"leases"`
}

// saveLeases runs under the lease manager's lock on every change (see lease.Manager.OnChange).
func (b *Broker) saveLeases(last int, all []model.Lease) {
	s := savedLeases{Last: last, Leases: []model.Lease{}}
	for _, l := range all {
		if !l.Auto {
			s.Leases = append(s.Leases, l)
		}
	}
	sort.Slice(s.Leases, func(i, j int) bool { return s.Leases[i].ID < s.Leases[j].ID })
	own, _ := json.Marshal(s.Leases)
	if string(own) == b.leasesSaved { // only a model's capacity changed
		return
	}
	raw, _ := json.Marshal(s)
	if err := b.st.SetMeta(savedLeasesKey, string(raw)); err != nil {
		b.log.Printf("store leases: %v", err)
		return
	}
	b.leasesSaved = string(own)
}

// restoreLeases puts back what the user and the sessions that are still running held. Workers do not
// outlive the broker, so theirs are over. What ran out meanwhile expires in the usual way.
func (b *Broker) restoreLeases() {
	var s savedLeases
	if raw := b.st.GetMeta(savedLeasesKey); raw == "" || json.Unmarshal([]byte(raw), &s) != nil {
		return
	}
	var keep []model.Lease
	for _, l := range s.Leases {
		if a := b.agents[l.Owner]; l.Owner == "user" || a != nil && a.State != "exited" {
			keep = append(keep, l)
		}
	}
	b.leases.Restore(s.Last, keep)
}
