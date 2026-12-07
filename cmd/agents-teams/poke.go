package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/atretador/agents.teams/internal/model"
)

// poke types a message into an attached session's terminal when that session runs in tmux.
// Claude Code has no way to push into a running session, so an idle one never sees its inbox;
// this is the direct route, for a person (or an agent the person told to) who needs it now.
// It finds the agent's pane through the tty of its pid, refuses a prompt with unsent text
// unless force is set, and pastes with bracketed paste so the text arrives as one block.
func poke(a model.Agent, text, from string, force bool) error {
	if a.Kind != "attached" || a.Pid <= 0 {
		return fmt.Errorf("%s is not an attached session (spawned workers take `send`)", a.ID)
	}
	tty, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", a.Pid))
	if err != nil || !strings.HasPrefix(tty, "/dev/pts/") {
		return fmt.Errorf("%s (pid %d) has no terminal I can find", a.ID, a.Pid)
	}
	sock, pane := findPane(tty)
	if pane == "" {
		return fmt.Errorf("%s runs on %s, which is not a tmux pane: nothing to type into", a.ID, tty)
	}
	tm := func(args ...string) ([]byte, error) {
		return exec.Command("tmux", append([]string{"-S", sock}, args...)...).Output()
	}
	if !force {
		out, _ := tm("capture-pane", "-p", "-t", pane)
		if line := lastPromptLine(string(out)); line != "" {
			return fmt.Errorf("the prompt of %s holds unsent text (%q); use --force to type after it anyway", a.ID, truncateStr(line, 40))
		}
	}
	msg := fmt.Sprintf("[from %s via agents-teams poke] %s", from, text)
	load := exec.Command("tmux", "-S", sock, "load-buffer", "-b", "at-poke", "-")
	load.Stdin = strings.NewReader(msg)
	if err := load.Run(); err != nil {
		return fmt.Errorf("tmux load-buffer: %w", err)
	}
	if _, err := tm("paste-buffer", "-p", "-d", "-b", "at-poke", "-t", pane); err != nil {
		return fmt.Errorf("tmux paste-buffer: %w", err)
	}
	time.Sleep(400 * time.Millisecond)
	if _, err := tm("send-keys", "-t", pane, "Enter"); err != nil {
		return fmt.Errorf("tmux send-keys: %w", err)
	}
	return nil
}

// findPane looks for the pane on tty in the default tmux server and every socket under /tmp/tmux-<uid>.
func findPane(tty string) (sock, pane string) {
	socks := []string{}
	m, _ := filepath.Glob(fmt.Sprintf("/tmp/tmux-%d/*", os.Getuid()))
	socks = append(socks, m...)
	for _, s := range socks {
		out, err := exec.Command("tmux", "-S", s, "list-panes", "-a", "-F", "#{pane_tty} #{pane_id}").Output()
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(out), "\n") {
			if f := strings.Fields(l); len(f) == 2 && f[0] == tty {
				return s, f[1]
			}
		}
	}
	return "", ""
}

// lastPromptLine returns the text after the last "❯" input marker on screen ("" when empty).
func lastPromptLine(screen string) string {
	last := ""
	for _, l := range strings.Split(screen, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "❯") {
			last = strings.TrimSpace(strings.TrimPrefix(t, "❯"))
		}
	}
	return last
}

func truncateStr(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
