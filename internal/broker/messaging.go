package broker

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/atretador/agents.teams/internal/adapter"
	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/policy"
	"github.com/atretador/agents.teams/internal/store"
)

type SendParams struct {
	To     string `json:"to"`
	Text   string `json:"text"`
	Mode   string `json:"mode"`
	TaskID string `json:"task_id"`
}

type SendResult struct {
	MessageID string `json:"message_id"`
	Delivered bool   `json:"delivered"`     // it gets there by itself; false: only when the recipient next looks at its inbox
	To        string `json:"to,omitempty"`  // the agent id, when `to` was a session's name or id
	Via       string `json:"via,omitempty"` // how it reaches the agent: worker | listening | opencode | terminal | inbox
	// Note says when the recipient will see it.
	Note string `json:"note,omitempty"`
}

// listeningLocked: an attached agent is blocked in a wait (or only just left one, e.g. a wait loop restarting).
func (a *agentRT) listeningLocked() bool {
	return a.waiters > 0 || time.Since(a.lastWaitEnd) < 20*time.Second
}

func (b *Broker) Send(callerID string, p SendParams) (SendResult, error) {
	if p.To == "" || strings.TrimSpace(p.Text) == "" {
		return SendResult{}, errf("bad_request", "to and text are required")
	}
	mode := adapter.Mode(p.Mode)
	switch mode {
	case "":
		mode = adapter.ModePrompt
	case adapter.ModePrompt, adapter.ModeSteer, adapter.ModeFollowUp:
	default:
		return SendResult{}, errf("bad_request", "mode must be prompt, steer or follow_up")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	caller := b.callerLocked(callerID)
	from := caller.ID
	var target *agentRT
	if p.To != "user" {
		var err error
		if target, err = b.findLocked(p.To); err != nil {
			return SendResult{}, err
		}
		p.To = target.ID
	}
	d := policy.Evaluate(b.cfg.Policy.Rules, policy.Request{Caller: caller, Verb: "message", To: p.To})
	if d.Action == "deny" {
		return SendResult{}, errf("denied", "%s", ruleReason(d))
	}
	// hop limit: agent→agent chains without a human in between
	hops := 0
	if from != "user" && p.To != "user" {
		hops = 1
		if src := b.agents[from]; src != nil && time.Since(src.lastHopAt) < hopMemory {
			hops = src.lastHops + 1
		}
		if hops > b.cfg.Policy.MaxHops {
			b.emit("policy.denied", from, p.TaskID, from, map[string]any{"verb": "message", "to": p.To, "reason": "hop limit"})
			return SendResult{}, errf("denied", "hop limit: %d agent-to-agent messages in a row without the user; ask the user (at_ask to \"user\") instead", b.cfg.Policy.MaxHops)
		}
	}
	if target != nil {
		target.lastHops, target.lastHopAt = hops, time.Now()
	}
	if src := b.agents[from]; src != nil && p.To == "user" {
		src.lastHops = 0
	}
	if from == "user" {
		for _, a := range b.agents {
			a.lastHops = 0
		}
	}
	id := b.nextID("m")
	b.emit("message", from, p.TaskID, p.To, map[string]any{"id": id, "from": from, "text": p.Text, "mode": string(mode)})
	delivered := false
	if target != nil && target.Kind == "spawned" {
		delivered = b.pushToAgentLocked(target.ID, fmt.Sprintf("[message from %s] %s", from, p.Text), mode)
		if t := b.tasks[target.TaskID]; delivered && t != nil && t.AgentID == target.ID && t.State == model.TaskDone && t.Outcome == "completed" {
			t.State, t.Outcome = model.TaskWorking, ""
			b.saveTask(t)
		}
	}
	res := SendResult{MessageID: id, Delivered: delivered}
	if target != nil {
		res.To, res.Via = target.ID, b.reachLocked(target)
		if target.Kind == "attached" {
			res.Delivered = res.Via != reachInbox
		}
		switch res.Via {
		case reachOpencode, reachTerminal:
			res.Note = target.ID + " is being told to read its inbox. A reply reaches yours; do not wait or poll for it unless you need it to go on."
		case reachInbox:
			res.Note = fmt.Sprintf("%s is not waiting on its inbox and cannot be woken from here, so it only sees this at its next at_inbox or when the user prompts it. The user was notified; `agents-teams poke %s <text>` types into the session's tmux pane.", target.ID, target.ID)
			if from != "user" {
				go b.notifyUser(fmt.Sprintf("%s has a message from %s but is not listening", target.ID, from), truncate(p.Text, 120))
			}
		}
	}
	return res, nil
}

// inboxMatch: events addressed to agent id.
func inboxMatch(id string) func(model.Event) bool {
	return func(e model.Event) bool { return e.To == id }
}

type InboxResult struct {
	Items  []model.Event `json:"items"`
	Cursor int64         `json:"cursor"`
}

func (b *Broker) Inbox(callerID string, since *int64) InboxResult {
	id := firstNonEmpty(callerID, "user")
	b.mu.Lock()
	defer b.mu.Unlock()
	cur := int64(0)
	a := b.agents[id]
	if since != nil {
		cur = *since
	} else if a != nil {
		cur = a.inboxCursor
	}
	items := b.eventsAfterLocked(cur, inboxMatch(id), 200)
	next := b.seq
	if len(items) == 200 {
		next = items[len(items)-1].Seq
	}
	if a != nil && next > a.inboxCursor {
		a.inboxCursor = next
	}
	return InboxResult{Items: items, Cursor: next}
}

type WaitParams struct {
	IDs      []string `json:"ids"`
	Me       bool     `json:"me"`
	Cursor   *int64   `json:"cursor"`
	TimeoutS int      `json:"timeout_s"`
}

type WaitResult struct {
	Events   []model.Event `json:"events"`
	Cursor   int64         `json:"cursor"`
	TimedOut bool          `json:"timed_out"`
}

func (b *Broker) Wait(ctx context.Context, callerID string, p WaitParams) WaitResult {
	if p.TimeoutS <= 0 {
		p.TimeoutS = 60
	}
	if p.TimeoutS > 300 {
		p.TimeoutS = 300
	}
	me := firstNonEmpty(callerID, "user")
	ids := map[string]bool{}
	for _, id := range p.IDs {
		ids[id] = true
	}
	match := func(e model.Event) bool {
		if p.Me && e.To == me {
			return true
		}
		if len(ids) > 0 && (ids[e.Agent] || ids[e.Task]) {
			return true
		}
		return !p.Me && len(ids) == 0
	}
	b.mu.Lock()
	if a := b.agents[me]; a != nil && (p.Me || len(ids) == 0) {
		a.waiters++
		defer func() {
			b.mu.Lock()
			a.waiters--
			a.lastWaitEnd = time.Now()
			b.mu.Unlock()
		}()
	}
	cur := b.seq
	if p.Cursor != nil {
		cur = *p.Cursor
	} else if a := b.agents[me]; a != nil && p.Me {
		cur = a.inboxCursor
	}
	b.mu.Unlock()
	deadline := time.NewTimer(time.Duration(p.TimeoutS) * time.Second)
	defer deadline.Stop()
	for {
		b.mu.Lock()
		evs := b.eventsAfterLocked(cur, match, 200)
		ch := b.changed
		seq := b.seq
		if len(evs) > 0 {
			next := evs[len(evs)-1].Seq
			if len(evs) < 200 {
				next = seq
			}
			if a := b.agents[me]; a != nil && p.Me && next > a.inboxCursor {
				a.inboxCursor = next
			}
			b.mu.Unlock()
			return WaitResult{Events: evs, Cursor: next}
		}
		b.mu.Unlock()
		cur = seq
		select {
		case <-ch:
		case <-deadline.C:
			return WaitResult{Events: []model.Event{}, Cursor: cur, TimedOut: true}
		case <-ctx.Done():
			return WaitResult{Events: []model.Event{}, Cursor: cur, TimedOut: true}
		}
	}
}

type AskParams struct {
	To       string   `json:"to"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
	TaskID   string   `json:"task_id"`
}

func (b *Broker) Ask(callerID string, p AskParams) (string, error) {
	if strings.TrimSpace(p.Question) == "" {
		return "", errf("bad_request", "question is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	caller := b.callerLocked(callerID)
	if p.To == "" {
		p.To = "user"
	}
	if p.To == "parent" {
		p.To = "user"
		if a := b.agents[caller.ID]; a != nil && a.Parent != "" {
			p.To = a.Parent
		}
	}
	verb := "message"
	if p.To == "user" {
		verb = "ask_user"
	} else if t, err := b.findLocked(p.To); err != nil {
		return "", err
	} else {
		p.To = t.ID
	}
	if d := policy.Evaluate(b.cfg.Policy.Rules, policy.Request{Caller: caller, Verb: verb, To: p.To}); d.Action == "deny" {
		return "", errf("denied", "%s", ruleReason(d))
	}
	if p.TaskID == "" {
		if a := b.agents[caller.ID]; a != nil {
			p.TaskID = a.TaskID
		}
	}
	q := &model.Question{ID: b.nextID("q"), From: caller.ID, To: p.To, TaskID: p.TaskID, Text: p.Question, Options: p.Options, CreatedAt: time.Now()}
	b.questions[q.ID] = q
	b.st.Put("question", q.ID, q)
	b.emit("question", caller.ID, p.TaskID, p.To, questionData(q))
	if a := b.agents[caller.ID]; a != nil {
		if p.To == "user" {
			b.setStateLocked(a, "waiting_user")
		} else {
			b.setStateLocked(a, "waiting_peer")
		}
	}
	if p.To == "user" {
		if t := b.tasks[p.TaskID]; t != nil && t.State == model.TaskWorking {
			t.State = model.TaskNeedsUser
			b.saveTask(t)
		}
		go b.notifyUser(fmt.Sprintf("%s asks", caller.ID), p.Question)
	} else {
		opts := ""
		if len(p.Options) > 0 {
			opts = " Options: " + strings.Join(p.Options, " | ") + "."
		}
		b.pushToAgentLocked(p.To, fmt.Sprintf("[question %s from %s] %s%s\nReply with at_answer(question_id=%q, text=...).", q.ID, caller.ID, p.Question, opts, q.ID), adapter.ModeFollowUp)
	}
	return q.ID, nil
}

func (b *Broker) Answer(callerID, qid, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := b.questions[qid]
	if q == nil {
		return errf("not_found", "no open question %q", qid)
	}
	me := firstNonEmpty(callerID, "user")
	if me != "user" && me != q.To {
		return errf("denied", "question %s is addressed to %s", qid, q.To)
	}
	q.Answer, q.Answered = text, true
	b.st.Put("question", qid, q)
	delete(b.questions, qid)
	b.emit("answer", me, q.TaskID, q.From, map[string]any{"question_id": qid, "question": q.Text, "answer": text, "by": me})
	a := b.agents[q.From]
	if a == nil {
		return nil
	}
	if a.extQID == qid { // the requester's answer to "may it continue after the time budget?"
		b.resolveExtensionLocked(a, b.tasks[q.TaskID], me, text)
		return nil
	}
	if q.WorkerQID != "" { // harness-level question: answer through the adapter
		delete(a.workerQs, qid)
		if a.worker != nil {
			w := a.worker
			go w.Answer(b.ctx, q.WorkerQID, text)
		}
		b.setStateLocked(a, "working")
	} else {
		b.pushToAgentLocked(a.ID, fmt.Sprintf("[answer to %s from %s] %s", qid, me, text), adapter.ModeFollowUp)
	}
	if t := b.tasks[q.TaskID]; t != nil && t.State == model.TaskNeedsUser {
		t.State = model.TaskWorking
		b.saveTask(t)
	}
	return nil
}

func (b *Broker) Questions() []model.Question {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []model.Question{}
	for _, q := range b.questions {
		out = append(out, *q)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// ---- channels ----

func (b *Broker) postLocked(channel, author, text string) *model.Post {
	return b.postForLocked("", channel, author, text)
}

// postForLocked posts something about one project ("" = about none in particular).
func (b *Broker) postForLocked(project, channel, author, text string) *model.Post {
	p := &model.Post{Channel: channel, Author: author, Project: project, Text: text, TS: time.Now()}
	if err := b.st.AddPost(p); err != nil {
		b.log.Printf("store post: %v", err)
	}
	task := ""
	if strings.HasPrefix(channel, "task:") {
		task = strings.TrimPrefix(channel, "task:")
	}
	b.emit("post", author, task, "", p)
	return p
}

func (b *Broker) Post(callerID, channel, text string) (*model.Post, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errf("bad_request", "text is required")
	}
	switch {
	case channel == "ops", channel == "lobby", strings.HasPrefix(channel, "task:"):
	default:
		return nil, errf("bad_request", "channel must be ops, lobby or task:<id>")
	}
	if strings.HasPrefix(channel, "task:") {
		return b.TaskComment(callerID, strings.TrimPrefix(channel, "task:"), text)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	project, err := b.needProjectLocked(callerID)
	if err != nil {
		return nil, err
	}
	return b.postForLocked(project, channel, firstNonEmpty(callerID, "user"), text), nil
}

func (b *Broker) ChannelRead(channel string, sinceID int64, limit int) ([]model.Post, error) {
	return b.st.Posts(channel, sinceID, limit)
}

func (b *Broker) eventsForTask(id string) ([]model.Event, error) {
	return b.st.Events(store.EventFilter{Task: id, Limit: 2000, Last: true})
}

func (b *Broker) Transcript(id string, last int) ([]model.Event, error) {
	if last <= 0 {
		last = 50
	}
	return b.st.Events(store.EventFilter{Agent: id, Types: []string{"agent.text", "agent.tool", "message", "agent.state", "task.result", "question", "answer"}, Limit: last, Last: true})
}

// ---- worker control ----

func (b *Broker) workerOf(callerID, id string) (adapter.Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.agents[id]
	if a == nil || a.State == "exited" {
		return nil, errf("not_found", "no live agent %q", id)
	}
	if a.Kind != "spawned" || a.worker == nil {
		return nil, errf("bad_request", "%s is not a spawned worker", id)
	}
	if callerID != "" && callerID != "user" && a.Parent != callerID {
		return nil, errf("denied", "only the user or %s (who started it) can control %s", a.Parent, id)
	}
	return a.worker, nil
}

func (b *Broker) Abort(callerID, id string) error {
	w, err := b.workerOf(callerID, id)
	if err != nil {
		return err
	}
	return w.Abort(b.ctx)
}

// CloseAgent terminates a spawned worker and closes its open card. If the worker is
// already gone (interrupted, exited, or forgotten across a broker restart) there is
// nothing to terminate, but its still-open card must not be stuck: close that instead.
func (b *Broker) CloseAgent(callerID, id string) error {
	b.mu.Lock()
	a := b.agents[id]
	var mine []*model.Task
	for _, t := range b.tasks {
		if t.State != model.TaskDone && (t.AgentID == id || (a != nil && t.ID == a.TaskID)) {
			mine = append(mine, t)
		}
	}
	if callerID != "" && callerID != "user" {
		ok := a != nil && a.Parent == callerID
		for _, t := range mine {
			ok = ok || t.CreatedBy == callerID
		}
		if !ok {
			b.mu.Unlock()
			return errf("denied", "only the user or the agent that started it can close %s", id)
		}
	}
	var w adapter.Worker
	if a != nil && a.State != "exited" && a.Kind == "spawned" {
		w = a.worker
	}
	if w == nil && len(mine) == 0 {
		b.mu.Unlock()
		if a == nil || a.State == "exited" {
			return errf("not_found", "no live agent %q", id)
		}
		return errf("bad_request", "%s is not a spawned worker", id)
	}
	for _, t := range mine {
		b.finishTaskLocked(t, "closed", "closed by "+firstNonEmpty(callerID, "user"))
	}
	b.mu.Unlock()
	if w != nil {
		return w.Close()
	}
	return nil
}

func (b *Broker) Agents(all bool) []model.Agent {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []model.Agent{}
	for _, a := range b.agents {
		if all || a.State != "exited" {
			ag := a.Agent
			ag.Listening = a.Kind == "attached" && a.State != "exited" && a.listeningLocked()
			if a.State != "exited" {
				ag.Reach = b.reachLocked(a)
			}
			ag.Project = b.projectOfLocked(a)
			out = append(out, ag)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out
}

func questionData(q *model.Question) map[string]any {
	return map[string]any{"question_id": q.ID, "question": q.Text, "text": q.Text, "options": q.Options, "from": q.From, "to": q.To, "task_id": q.TaskID}
}
