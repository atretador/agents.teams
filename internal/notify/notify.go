// Package notify sends desktop notifications (with action buttons) and phone
// pushes through agents.away.
package notify

import (
	"context"
	"os/exec"
	"strings"
)

type Action struct{ Key, Label string }

// Desktop shows a notification and, if actions are given, blocks until the user
// clicks one (returns its key), dismisses it (""), or ctx ends.
func Desktop(ctx context.Context, title, body string, actions []Action) (string, error) {
	path, err := exec.LookPath("notify-send")
	if err != nil {
		return "", err
	}
	args := []string{"--app-name=agents.teams", "--icon=dialog-question"}
	if len(actions) > 0 {
		args = append(args, "--wait", "--urgency=critical")
		for _, a := range actions {
			args = append(args, "-A", a.Key+"="+a.Label)
		}
	}
	args = append(args, title, body)
	cmd := exec.CommandContext(ctx, path, args...)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Phone sends a plain push through the agents-away CLI if installed.
func Phone(ctx context.Context, title, body string) error {
	path, err := exec.LookPath("agents-away")
	if err != nil {
		return err
	}
	return exec.CommandContext(ctx, path, "notify", title, body).Run()
}

// OpenURL opens a URL in the user's browser.
func OpenURL(url string) error {
	return exec.Command("xdg-open", url).Start()
}
