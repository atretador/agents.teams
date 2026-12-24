// Package terminal types into the tmux pane an attached session runs in. It is the only way to
// reach an idle Claude Code or Codex session from outside.
package terminal

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Pane is a tmux pane on some tmux server of this user.
type Pane struct{ sock, id string }

// Find returns the pane the process pid runs in.
func Find(pid int) (Pane, error) {
	if pid <= 0 {
		return Pane{}, errors.New("no process id")
	}
	tty, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", pid))
	if err != nil || !strings.HasPrefix(tty, "/dev/pts/") {
		return Pane{}, fmt.Errorf("process %d has no terminal I can find", pid)
	}
	socks, _ := filepath.Glob(fmt.Sprintf("/tmp/tmux-%d/*", os.Getuid()))
	for _, s := range socks {
		out, err := exec.Command("tmux", "-S", s, "list-panes", "-a", "-F", "#{pane_tty} #{pane_id}").Output()
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(out), "\n") {
			if f := strings.Fields(l); len(f) == 2 && f[0] == tty {
				return Pane{s, f[1]}, nil
			}
		}
	}
	return Pane{}, fmt.Errorf("process %d runs on %s, which is not a tmux pane", pid, tty)
}

func (p Pane) tmux(args ...string) *exec.Cmd {
	return exec.Command("tmux", append([]string{"-S", p.sock}, args...)...)
}

// Ready says whether text can be typed without disturbing anything: the pane shows an empty prompt,
// not the user's unsent text, a menu, or scrollback.
func (p Pane) Ready() error {
	mode, err := p.tmux("display-message", "-p", "-t", p.id, "#{pane_in_mode}").Output()
	if err != nil {
		return fmt.Errorf("tmux: %w", err)
	}
	if strings.TrimSpace(string(mode)) != "0" {
		return errors.New("its terminal is scrolled back")
	}
	out, err := p.tmux("capture-pane", "-e", "-p", "-t", p.id).Output()
	if err != nil {
		return fmt.Errorf("tmux: %w", err)
	}
	text, ok := promptText(string(out))
	switch {
	case !ok:
		return errors.New("its prompt is not on the screen")
	case text != "":
		if r := []rune(text); len(r) > 40 {
			text = string(r[:40]) + "…"
		}
		return fmt.Errorf("its prompt holds unsent text or a menu (%q)", text)
	}
	return nil
}

// Type pastes text as one block and presses Enter.
func (p Pane) Type(text string) error {
	buf := "at-" + strings.TrimPrefix(p.id, "%")
	load := p.tmux("load-buffer", "-b", buf, "-")
	load.Stdin = strings.NewReader(text)
	if err := load.Run(); err != nil {
		return fmt.Errorf("tmux load-buffer: %w", err)
	}
	if err := p.tmux("paste-buffer", "-p", "-d", "-b", buf, "-t", p.id).Run(); err != nil {
		return fmt.Errorf("tmux paste-buffer: %w", err)
	}
	time.Sleep(400 * time.Millisecond) // the TUI takes the paste in before Enter
	if err := p.tmux("send-keys", "-t", p.id, "Enter").Run(); err != nil {
		return fmt.Errorf("tmux send-keys: %w", err)
	}
	return nil
}

var sgr = regexp.MustCompile("\x1b\\[([0-9;:]*)m")

// promptText returns what stands after the last input marker (❯ in Claude Code, › in Codex) of a
// screen captured with its colours. Dim text is the TUI's own placeholder and does not count.
func promptText(screen string) (text string, found bool) {
	dim := false
	for _, line := range strings.Split(screen, "\n") {
		var all, typed strings.Builder
		add := func(s string) {
			all.WriteString(s)
			if !dim {
				typed.WriteString(s)
			}
		}
		pos := 0
		for _, m := range sgr.FindAllStringSubmatchIndex(line, -1) {
			add(line[pos:m[0]])
			dim = dimAfter(line[m[2]:m[3]], dim)
			pos = m[1]
		}
		add(line[pos:])
		plain := strings.TrimSpace(all.String())
		for _, mark := range []string{"❯", "›"} {
			if strings.HasPrefix(plain, mark) {
				found = true
				text = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(typed.String()), mark))
			}
		}
	}
	return text, found
}

// dimAfter applies one SGR sequence's codes to the dim attribute.
func dimAfter(codes string, dim bool) bool {
	f := strings.Split(codes, ";")
	for i := 0; i < len(f); i++ {
		n, _ := strconv.Atoi(f[i]) // "" is 0, a reset
		switch n {
		case 0, 22:
			dim = false
		case 2:
			dim = true
		case 38, 48, 58: // a colour: skip its arguments
			if i+1 < len(f) && f[i+1] == "5" {
				i += 2
			} else if i+1 < len(f) && f[i+1] == "2" {
				i += 4
			}
		}
	}
	return dim
}
