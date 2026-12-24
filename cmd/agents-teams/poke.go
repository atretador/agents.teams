package main

import (
	"fmt"

	"github.com/atretador/agents.teams/internal/model"
	"github.com/atretador/agents.teams/internal/terminal"
)

// poke types a message into an attached session's terminal when that session runs in tmux: the direct
// route, for a person (or an agent the person told to) who needs a session to see something now. It
// refuses a prompt with unsent text unless force is set.
func poke(a model.Agent, text, from string, force bool) error {
	if a.Kind != "attached" || a.Pid <= 0 {
		return fmt.Errorf("%s is not an attached session (spawned workers take `send`)", a.ID)
	}
	p, err := terminal.Find(a.Pid)
	if err != nil {
		return fmt.Errorf("%s: %w: nothing to type into", a.ID, err)
	}
	if !force {
		if err := p.Ready(); err != nil {
			return fmt.Errorf("%s: %w; use --force to type anyway", a.ID, err)
		}
	}
	return p.Type(fmt.Sprintf("[from %s via agents-teams poke] %s", from, text))
}
