package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/policy"
	"github.com/atretador/agents.teams/internal/store"
)

// Provider failover. When a worker's turn ends on a provider error (endpoint down, rate limit,
// usage limit, unknown model, refused key: adapter.ProviderErrorKind), the model it ran on is
// taken out of the rotation and the task moves on to the next model in its chain:
//   - on the same harness the new worker resumes the stopped worker's session, so it keeps the
//     whole context, on the new model;
//   - on another harness it starts fresh in the same directory (worktree and branch kept,
//     uncommitted work untouched) with a handoff: the task, the provider error, the git state
//     and what the stopped worker last said and ran. The failed model cannot write notes, it is
//     down, so the handoff comes from the broker's own record.
//
// A model out of the rotation gets a probe ("reply with just hi") every probeEvery until it
// answers; then it is back and queued tasks may start on it.

var (
	probeEvery   = 5 * time.Minute
	probeTimeout = 90 * time.Second
)

const (
	probePrompt  = "Reply with just: hi"
	maxFailovers = 8 // per task: a chain that keeps failing ends the task instead of cycling
)

// markDownLocked takes entry out of the rotation (or refreshes why it is out).
func (b *Broker) markDownLocked(entry, kind, reason string) {
	now := time.Now()
	if d := b.down[entry]; d != nil {
		d.Kind, d.Reason = kind, truncate(reason, 300)
		return
	}
	d := &model.ModelDown{Entry: entry, Label: b.targetLocked(entry).Label(), Kind: kind, Reason: truncate(reason, 300),
		Since: now, NextProbe: now.Add(probeEvery)}
	b.down[entry] = d
	b.emit("model.down", "agents.teams", "", "", *d)
	b.postLocked("ops", "agents.teams", fmt.Sprintf("%s is out of the rotation: provider error (%s): %s. Probing it every %s.",
		d.Label, kind, d.Reason, probeEvery))
}

func (b *Broker) markUpLocked(entry, how string) {
	d := b.down[entry]
	if d == nil {
		return
	}
	delete(b.down, entry)
	b.emit("model.up", "agents.teams", "", "", map[string]string{"entry": entry, "label": d.Label, "how": how})
	b.postLocked("ops", "agents.teams", fmt.Sprintf("%s is back in the rotation (%s)", d.Label, how))
	go b.schedule()
}

// ModelsDown lists the models out of the rotation, oldest first.
func (b *Broker) ModelsDown() []model.ModelDown {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.modelsDownLocked()
}

func (b *Broker) modelsDownLocked() []model.ModelDown {
	out := []model.ModelDown{}
	for _, d := range b.down {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// ModelProbe probes a model now (the user's "retry now"); clear brings it back without asking it.
func (b *Broker) ModelProbe(entry string, clear bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.down[entry]
	if d == nil {
		return errf("not_found", "%s is not out of the rotation", entry)
	}
	if clear {
		b.markUpLocked(entry, "cleared by the user")
		return nil
	}
	d.NextProbe = time.Now()
	go b.probeDue()
	return nil
}

// failoverLocked moves t off worker a after a provider error. False: the task cannot move
// (not a role task, or it moved too often) and fails as before.
func (b *Broker) failoverLocked(a *agentRT, t *model.Task, kind, errText string, w adapter.Worker) bool {
	if a.Kind != "spawned" || t.Role == "" || t.TargetID != "" || len(t.Candidates) == 0 {
		return false
	}
	if t.Failovers >= maxFailovers {
		b.postLocked("task:"+t.ID, "agents.teams", fmt.Sprintf("provider error again after %d model changes; giving up", t.Failovers))
		return false
	}
	t.Failover = &model.Failover{Agent: a.ID, Entry: a.modelEntry, Model: a.Harness + ":" + a.Model, Harness: a.Harness,
		Session: firstNonEmpty(a.Session, t.Session), Kind: kind, Error: truncate(errText, 500), At: time.Now()}
	t.Failovers++
	t.Resume, t.ResumeKind = t.Failover.Session, "failover"
	t.State, t.AgentID = model.TaskQueued, ""
	t.Note = fmt.Sprintf("%s hit a provider error (%s); moving to the next model", b.targetLocked(a.modelEntry).Label(), kind)
	b.saveTask(t)
	b.postLocked("task:"+t.ID, "agents.teams", fmt.Sprintf("%s on %s stopped: provider error (%s): %s\nMoving the task to the next model in its chain.",
		a.ID, b.targetLocked(a.modelEntry).Label(), kind, truncate(errText, 300)))
	b.emit("task.failover", a.ID, t.ID, "", map[string]any{"from": t.Failover.Model, "kind": kind, "error": t.Failover.Error})
	a.TaskID = "" // detached: its exit must not fail the task or remove the worktree
	go w.Close()
	go b.schedule()
	return true
}

// failoverPrompt is the first message of the worker that takes over. resumed: it continues the
// stopped worker's session (same harness), so it already has the context.
func (b *Broker) failoverPrompt(t *model.Task, resumed bool, cwd string) string {
	f := t.Failover
	var sb strings.Builder
	if resumed {
		fmt.Fprintf(&sb, "[agents.teams task %s from %s] The model this session was running on (%s) stopped with a provider error (%s: %s). "+
			"You are the same session on another model: carry on with the task from where it stopped. Do not start over.",
			t.ID, t.CreatedBy, f.Model, f.Kind, truncate(f.Error, 200))
		if t.Worktree != "" {
			fmt.Fprintf(&sb, " You are in your git worktree on branch %s.", t.Branch)
		}
		return sb.String()
	}
	fmt.Fprintf(&sb, "[agents.teams task %s from %s] HANDOFF: worker %s on %s was working on this task and stopped at %s with a provider error (%s: %s). "+
		"That was the provider's failure, not the task's. You take over: continue its work, do not start over.\n\n",
		t.ID, t.CreatedBy, f.Agent, f.Model, f.At.Format("15:04"), f.Kind, truncate(f.Error, 200))
	sb.WriteString("## The task\n\n")
	if t.Title != "" && t.Title != t.Body {
		sb.WriteString("# " + t.Title + "\n\n")
	}
	sb.WriteString(t.Body)
	if g := gitState(cwd, t); g != "" {
		sb.WriteString("\n\n## Where the work stands (git, now)\n\n" + g)
	}
	if r := b.workerRecord(f.Agent, t.ID); r != "" {
		sb.WriteString("\n\n## What the previous worker last said and did\n\n" + r)
	}
	sb.WriteString("\n\nFirst check the state for yourself (git status, the last test run), then carry on.")
	if t.Worktree != "" {
		fmt.Fprintf(&sb, " You are in its git worktree on branch %s: its uncommitted changes are still there. Commit your work on this branch.", t.Branch)
	}
	return sb.String()
}

// gitState summarises the directory's branch, commits since its base and uncommitted changes.
func gitState(dir string, t *model.Task) string {
	if dir == "" {
		return ""
	}
	run := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimRight(string(out), "\n")
	}
	head := run("rev-parse", "--short", "HEAD")
	if head == "" {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Directory %s, branch %s, HEAD %s.\n", dir, firstNonEmpty(run("rev-parse", "--abbrev-ref", "HEAD"), t.Branch), head)
	if t.Worktree != "" && t.ProjectDir != "" {
		// the worktree was branched from the project's HEAD at the time: its commits are the ones
		// not on the project's current branch
		if base := run("merge-base", "HEAD", gitHead(t.ProjectDir)); base != "" {
			if log := run("log", "--oneline", "-n", "30", base+"..HEAD"); log != "" {
				sb.WriteString("\nCommits so far on this branch:\n" + log + "\n")
			} else {
				sb.WriteString("\nNo commits on this branch yet.\n")
			}
		}
	}
	if st := run("status", "--short"); st != "" {
		sb.WriteString("\nUncommitted changes (git status --short):\n" + truncate(st, 3000) + "\n")
		if ds := run("diff", "--stat", "HEAD"); ds != "" {
			sb.WriteString("\n" + truncate(ds, 2000) + "\n")
		}
	} else {
		sb.WriteString("\nNo uncommitted changes.\n")
	}
	return sb.String()
}

func gitHead(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "HEAD"
	}
	return strings.TrimSpace(string(out))
}

// workerRecord is the stopped worker's last messages and tool calls on the task, from the event log.
func (b *Broker) workerRecord(agent, task string) string {
	evs, err := b.st.Events(store.EventFilter{Agent: agent, Task: task, Types: []string{"agent.text", "agent.tool"}, Limit: 400, Last: true})
	if err != nil || len(evs) == 0 {
		return ""
	}
	var texts, tools []string
	files := map[string]bool{}
	var fileOrder []string
	for _, e := range evs {
		var d map[string]any
		if json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		str := func(k string) string { s, _ := d[k].(string); return s }
		switch e.Type {
		case "agent.text":
			if d["error"] == true {
				continue
			}
			if s := strings.TrimSpace(str("text")); s != "" {
				texts = append(texts, s)
			}
		case "agent.tool":
			if str("phase") != "start" {
				continue
			}
			tool, detail := str("tool"), str("detail")
			tools = append(tools, fmt.Sprintf("%s %s", tool, truncate(detail, 160)))
			lt := strings.ToLower(tool)
			if (strings.Contains(lt, "edit") || strings.Contains(lt, "write") || strings.Contains(lt, "patch")) && detail != "" && !files[detail] {
				files[detail] = true
				fileOrder = append(fileOrder, detail)
			}
		}
	}
	last := func(xs []string, n int) []string {
		if len(xs) > n {
			return xs[len(xs)-n:]
		}
		return xs
	}
	var sb strings.Builder
	if len(fileOrder) > 0 {
		sb.WriteString("Files it edited:\n")
		for _, f := range last(fileOrder, 40) {
			sb.WriteString("- " + f + "\n")
		}
		sb.WriteString("\n")
	}
	if len(texts) > 0 {
		sb.WriteString("Its last messages, oldest first:\n")
		for _, s := range last(texts, 8) {
			sb.WriteString("> " + strings.ReplaceAll(truncate(s, 1200), "\n", "\n> ") + "\n\n")
		}
	}
	if len(tools) > 0 {
		sb.WriteString("Its last tool calls, oldest first:\n")
		for _, s := range last(tools, 20) {
			sb.WriteString("- " + s + "\n")
		}
	}
	return strings.TrimSpace(sb.String())
}

// probeDue starts a probe for every model out of the rotation whose next probe is due.
func (b *Broker) probeDue() {
	b.mu.Lock()
	now := time.Now()
	var due []string
	for e, d := range b.down {
		if b.probing[e] || now.Before(d.NextProbe) {
			continue
		}
		if b.classOf(e) == "local" && b.modelRoomLocked(e) != "" {
			continue // a local model's hardware is busy: try again on the next tick
		}
		b.probing[e] = true
		due = append(due, e)
	}
	b.mu.Unlock()
	for _, e := range due {
		go b.probe(e)
	}
}

// probe asks a model for a one-word reply through its harness, without tools, in a scratch directory.
func (b *Broker) probe(entry string) {
	ok, note := b.runProbe(entry)
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.probing, entry)
	d := b.down[entry]
	if d == nil {
		return
	}
	now := time.Now()
	d.LastProbe, d.ProbeNote = now, truncate(note, 300)
	if ok {
		b.markUpLocked(entry, "it answered a probe")
		return
	}
	d.NextProbe = now.Add(probeEvery)
	if k := adapter.ProviderErrorKind(note); k != "" {
		d.Kind = k
	}
	b.emit("model.probe", "agents.teams", "", "", *d)
}

func (b *Broker) runProbe(entry string) (bool, string) {
	b.mu.Lock()
	harness, mdl := policy.SplitModel(b.refOf(entry))
	ad := b.opts.Adapters[harness]
	id := b.nextID("probe")
	b.mu.Unlock()
	if ad == nil {
		return false, "no adapter for " + harness
	}
	dir, err := os.MkdirTemp("", "agents-teams-probe-")
	if err != nil {
		return false, err.Error()
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(b.ctx, probeTimeout)
	defer cancel()
	w, err := ad.Start(ctx, adapter.Spec{AgentID: id, Model: mdl, Cwd: dir, Profile: adapter.ProfileReadOnly,
		SystemAppend: "This is a health check. Answer with the single word asked for and nothing else."})
	if err != nil {
		return false, "start: " + err.Error()
	}
	defer w.Close()
	if err := w.Send(ctx, probePrompt, adapter.ModePrompt); err != nil {
		return false, "send: " + err.Error()
	}
	var lastErr string
	for {
		select {
		case <-ctx.Done():
			return false, "no answer within " + probeTimeout.String()
		case ev, open := <-w.Events():
			if !open {
				return false, firstNonEmpty(lastErr, "the harness exited")
			}
			switch ev.Kind {
			case adapter.EvError:
				lastErr = ev.Text
			case adapter.EvTurnEnd:
				if ev.IsError {
					return false, firstNonEmpty(ev.Err, ev.Text, lastErr, "error")
				}
				if strings.TrimSpace(ev.Text) == "" {
					return false, firstNonEmpty(lastErr, "empty reply")
				}
				return true, "replied: " + truncate(strings.TrimSpace(ev.Text), 60)
			case adapter.EvQuestion:
				return false, "asked a question instead of answering"
			case adapter.EvExit:
				return false, firstNonEmpty(ev.Text, lastErr, "the harness exited")
			}
		}
	}
}
