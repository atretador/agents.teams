package api

import (
	"context"
	"encoding/json"
	"time"

	"github.com/atretador/agents.teams/internal/broker"
	"github.com/atretador/agents.teams/internal/config"
)

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, &broker.Err{Code: "bad_request", Msg: "params: " + err.Error()}
	}
	return v, nil
}

type idParam struct {
	ID string `json:"id"`
}

func userOnly(caller string) error {
	if caller != "" && caller != "user" {
		return &broker.Err{Code: "denied", Msg: "only the user can do this (dashboard or CLI)"}
	}
	return nil
}

func (s *Server) dispatch(ctx context.Context, caller, method string, raw json.RawMessage) (any, error) {
	b := s.B
	if caller != "" && caller != "user" && method != "register" {
		if _, err := b.Caller(caller); err != nil {
			return nil, err
		}
	}
	switch method {
	case "register":
		p, err := decode[broker.RegisterParams](raw)
		if err != nil {
			return nil, err
		}
		id, err := b.Register(p)
		return map[string]string{"agent_id": id}, err
	case "unregister":
		b.Unregister(caller)
		return nil, nil
	case "activity":
		p, err := decode[broker.ActivityParams](raw)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, b.Activity(caller, p)
	case "agents.list":
		p, _ := decode[struct {
			All bool `json:"all"`
		}](raw)
		return map[string]any{"agents": b.Agents(p.All)}, nil
	case "abort":
		p, err := decode[idParam](raw)
		if err != nil {
			return nil, err
		}
		return nil, b.Abort(caller, p.ID)
	case "close":
		p, err := decode[idParam](raw)
		if err != nil {
			return nil, err
		}
		return nil, b.CloseAgent(caller, p.ID)
	case "transcript":
		p, err := decode[struct {
			ID    string `json:"id"`
			LastN int    `json:"last_n"`
		}](raw)
		if err != nil {
			return nil, err
		}
		evs, err := b.Transcript(p.ID, p.LastN)
		return map[string]any{"events": evs}, err
	case "guide":
		return b.Guide(caller)
	case "status":
		return b.Status(caller), nil
	case "delegate":
		p, err := decode[broker.DelegateParams](raw)
		if err != nil {
			return nil, err
		}
		return b.Delegate(caller, p)
	case "send":
		p, err := decode[broker.SendParams](raw)
		if err != nil {
			return nil, err
		}
		return b.Send(caller, p)
	case "inbox":
		p, err := decode[struct {
			Since *int64 `json:"since"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return b.Inbox(caller, p.Since), nil
	case "wait":
		p, err := decode[broker.WaitParams](raw)
		if err != nil {
			return nil, err
		}
		return b.Wait(ctx, caller, p), nil
	case "ask":
		p, err := decode[broker.AskParams](raw)
		if err != nil {
			return nil, err
		}
		id, err := b.Ask(caller, p)
		return map[string]string{"question_id": id}, err
	case "answer":
		p, err := decode[struct {
			QuestionID string `json:"question_id"`
			Text       string `json:"text"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return nil, b.Answer(caller, p.QuestionID, p.Text)
	case "questions":
		return map[string]any{"questions": b.Questions()}, nil
	case "task.create":
		p, err := decode[broker.TaskCreateParams](raw)
		if err != nil {
			return nil, err
		}
		return b.TaskCreate(caller, p)
	case "task.update":
		p, err := decode[broker.TaskUpdateParams](raw)
		if err != nil {
			return nil, err
		}
		return b.TaskUpdate(caller, p)
	case "task.comment":
		p, err := decode[struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return b.TaskComment(caller, p.ID, p.Text)
	case "task.claim":
		p, err := decode[idParam](raw)
		if err != nil {
			return nil, err
		}
		return b.TaskClaim(caller, p.ID)
	case "task.list":
		p, _ := decode[struct {
			State string `json:"state"`
			Limit int    `json:"limit"`
		}](raw)
		return map[string]any{"tasks": b.TaskList(p.State, p.Limit)}, nil
	case "task.get":
		p, err := decode[idParam](raw)
		if err != nil {
			return nil, err
		}
		t, posts, evs, err := b.TaskGet(p.ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"task": t, "thread": posts, "events": evs}, nil
	case "post":
		p, err := decode[struct {
			Channel string `json:"channel"`
			Text    string `json:"text"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return b.Post(caller, p.Channel, p.Text)
	case "channel.read":
		p, err := decode[struct {
			Channel string `json:"channel"`
			SinceID int64  `json:"since_id"`
			Limit   int    `json:"limit"`
		}](raw)
		if err != nil {
			return nil, err
		}
		posts, err := b.ChannelRead(p.Channel, p.SinceID, p.Limit)
		return map[string]any{"posts": posts}, err
	case "lease.acquire":
		p, err := decode[broker.LeaseParams](raw)
		if err != nil {
			return nil, err
		}
		return b.LeaseAcquire(caller, p)
	case "lease.renew":
		p, err := decode[struct {
			ID     string `json:"id"`
			TTLS   int    `json:"ttl_s"`
			Amount int    `json:"amount"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return b.LeaseRenew(caller, p.ID, p.TTLS, p.Amount)
	case "lease.release":
		p, err := decode[idParam](raw)
		if err != nil {
			return nil, err
		}
		return nil, b.LeaseRelease(caller, p.ID)
	case "lease.status":
		res, leases := b.LeaseStatus()
		return map[string]any{"resources": res, "leases": leases, "projects": b.Projects().Projects}, nil
	case "project.list":
		return b.Projects(), nil
	case "project.register":
		p, err := decode[broker.ProjectRegisterParams](raw)
		if err != nil {
			return nil, err
		}
		return b.ProjectRegister(caller, p)
	}

	// user-only methods
	if err := userOnly(caller); err != nil {
		switch method {
		case "approval.list", "approval.decide", "project.set", "project.remove", "pause.set", "config.get", "config.put", "config.set", "export", "managed.status", "brokers.get", "brokers.runtimes", "brokers.key.set", "brokers.test", "models.probe":
			return nil, err
		}
	}
	switch method {
	case "approval.list":
		return map[string]any{"approvals": b.ApprovalList()}, nil
	case "approval.decide":
		p, err := decode[struct {
			ID       string `json:"id"`
			Decision string `json:"decision"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return b.ApprovalDecide("user", p.ID, p.Decision)
	case "project.set":
		p, err := decode[broker.ProjectSetParams](raw)
		if err != nil {
			return nil, err
		}
		return b.ProjectSet(p)
	case "project.remove":
		p, err := decode[struct {
			Name string `json:"name"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return nil, b.ProjectRemove(p.Name)
	case "pause.set":
		p, err := decode[struct {
			Paused bool `json:"paused"`
		}](raw)
		if err != nil {
			return nil, err
		}
		b.SetPaused(p.Paused)
		return nil, nil
	case "config.get":
		c, raw := b.ConfigGet()
		return map[string]any{"config": c, "toml": raw}, nil
	case "config.put":
		p, err := decode[struct {
			TOML string `json:"toml"`
		}](raw)
		if err != nil {
			return nil, err
		}
		c, err := b.ConfigPut(p.TOML)
		return map[string]any{"config": c}, err
	case "config.set":
		p, err := decode[struct {
			Path  string          `json:"path"`
			Value json.RawMessage `json:"value"`
		}](raw)
		if err != nil {
			return nil, err
		}
		c, err := b.ConfigSet(p.Path, p.Value)
		return map[string]any{"config": c}, err
	case "managed.status":
		p, err := decode[struct {
			Broker  string `json:"broker"`
			Runtime string `json:"runtime"`
		}](raw)
		if err != nil {
			return nil, err
		}
		st, err := b.ManagedCheck(p.Broker, p.Runtime)
		return map[string]any{"status": st}, err
	case "brokers.get":
		return map[string]any{"brokers": b.BrokersGet()}, nil
	case "brokers.key.set":
		p, err := decode[struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return nil, b.BrokerSetKey(p.Name, p.Key)
	case "brokers.runtimes":
		p, err := decode[struct {
			Name   string         `json:"name"`
			Broker *config.Broker `json:"broker"` // unsaved settings to use instead of the saved entry
		}](raw)
		if err != nil {
			return nil, err
		}
		rts, err := b.BrokerRuntimes(p.Name, p.Broker)
		return map[string]any{"runtimes": rts}, err
	case "brokers.test":
		p, err := decode[struct {
			Name   string         `json:"name"`
			Broker *config.Broker `json:"broker"`
		}](raw)
		if err != nil {
			return nil, err
		}
		out, err := b.BrokerTest(p.Name, p.Broker)
		return map[string]any{"output": out}, err
	case "models.down":
		return map[string]any{"models_down": b.ModelsDown()}, nil
	case "models.probe":
		p, err := decode[struct {
			Entry string `json:"entry"`
			Clear bool   `json:"clear"` // back in the rotation without a probe
		}](raw)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, b.ModelProbe(p.Entry, p.Clear)
	case "export":
		p, err := decode[struct {
			Since string   `json:"since"`
			Types []string `json:"types"`
		}](raw)
		if err != nil {
			return nil, err
		}
		var since time.Time
		if p.Since != "" {
			if since, err = time.Parse(time.RFC3339, p.Since); err != nil {
				return nil, &broker.Err{Code: "bad_request", Msg: "since must be RFC3339"}
			}
		}
		evs, err := b.Export(since, p.Types)
		return map[string]any{"events": evs}, err
	}
	return nil, &broker.Err{Code: "bad_request", Msg: "unknown method " + method}
}
