package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	agentsteams "github.com/atretador/agents.teams"
	"github.com/atretador/agents.teams/internal/config"
)

// install / uninstall wire agents.teams into the harnesses. Everything it writes comes from the
// binary itself (see assets.go), so it works from `go install` and release downloads.

type installer struct {
	exe    string // the broker binary the harnesses are pointed at
	dry    bool
	notes  []string
	failed bool
}

func (in *installer) say(f string, a ...any) { fmt.Printf("==> "+f+"\n", a...) }

// run executes an external command (printed instead under --dry-run).
func (in *installer) run(name string, args ...string) error {
	if in.dry {
		fmt.Printf("[dry-run] %s %s\n", name, strings.Join(args, " "))
		return nil
	}
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// try runs a best-effort command: a failure is reported, not fatal.
func (in *installer) try(name string, args ...string) {
	if err := in.run(name, args...); err != nil {
		in.say("warning: %s %s: %v", name, strings.Join(args, " "), err)
	}
}

func have(name string) bool { _, err := exec.LookPath(name); return err == nil }

func (in *installer) mkdirAll(p string) error {
	if in.dry {
		return nil
	}
	return os.MkdirAll(p, 0o755)
}

// writeAsset writes one embedded file.
func (in *installer) writeAsset(src, dst string, mode os.FileMode) error {
	b, err := agentsteams.Assets.ReadFile(src)
	if err != nil {
		return err
	}
	return in.writeBytes(dst, b, mode)
}

func (in *installer) writeBytes(dst string, b []byte, mode os.FileMode) error {
	if in.dry {
		fmt.Printf("[dry-run] write %s\n", dst)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, mode)
}

// writeTree replaces dst with the embedded directory src.
func (in *installer) writeTree(src, dst string) error {
	if !in.dry {
		os.RemoveAll(dst)
	}
	return fs.WalkDir(agentsteams.Assets, src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return in.writeAsset(p, filepath.Join(dst, strings.TrimPrefix(p, src+"/")), 0o644)
	})
}

func (in *installer) remove(p string) {
	if in.dry {
		fmt.Printf("[dry-run] remove %s\n", p)
		return
	}
	os.RemoveAll(p)
}

func (in *installer) backup(f string) {
	b, err := os.ReadFile(f)
	if err != nil || in.dry {
		return
	}
	bak := f + ".bak-agents-teams-" + time.Now().Format("20060102-150405")
	if os.WriteFile(bak, b, 0o600) == nil {
		in.say("backed up %s", f)
	}
}

func home() string { h, _ := os.UserHomeDir(); return h }

func xdgConfig() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return d
	}
	return filepath.Join(home(), ".config")
}

func (in *installer) unitPath() string {
	return filepath.Join(xdgConfig(), "systemd", "user", "agents-teams.service")
}
func (in *installer) piExt() string { return filepath.Join(config.DataDir(), "pi-extension") }
func (in *installer) claudeSkill() string {
	return filepath.Join(home(), ".claude", "skills", "agents-teams")
}
func (in *installer) piSkill() string {
	return filepath.Join(home(), ".pi", "agent", "skills", "agents-teams")
}
func (in *installer) codexHome() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	return filepath.Join(home(), ".codex")
}
func (in *installer) codexSkill() string {
	return filepath.Join(in.codexHome(), "skills", "agents-teams")
}
func (in *installer) ocDir() string { return filepath.Join(xdgConfig(), "opencode") }

func (in *installer) ocConfigs() []string {
	var out []string
	for _, n := range []string{"opencode.jsonc", "opencode.json"} {
		if p := filepath.Join(in.ocDir(), n); fileExists(p) {
			out = append(out, p)
		}
	}
	return out
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func (in *installer) ocHasMCP() bool {
	for _, f := range in.ocConfigs() {
		if b, _ := os.ReadFile(f); bytes.Contains(b, []byte(`"agents-teams"`)) {
			return true
		}
	}
	return false
}

// ---- install

func (in *installer) service() error {
	if runtime.GOOS != "linux" || !have("systemctl") {
		in.say("no systemd here: start the broker yourself with `%s serve`", in.exe)
		return nil
	}
	in.say("installing systemd user unit")
	b, err := agentsteams.Assets.ReadFile("deploy/agents-teams.service")
	if err != nil {
		return err
	}
	unit := strings.Replace(string(b), "ExecStart=%h/.local/bin/agents-teams serve", "ExecStart="+in.exe+" serve", 1)
	if err := in.writeBytes(in.unitPath(), []byte(unit), 0o644); err != nil {
		return err
	}
	if err := in.run("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if err := in.run("systemctl", "--user", "enable", "--now", "agents-teams.service"); err != nil {
		return err
	}
	in.try("systemctl", "--user", "restart", "agents-teams.service") // pick up a new binary
	return nil
}

func (in *installer) piExtension() error {
	in.say("installing the pi extension copy to %s", in.piExt())
	for _, f := range []string{"index.ts", "package.json"} {
		if err := in.writeAsset("pi-extension/"+f, filepath.Join(in.piExt(), f), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (in *installer) claude() error {
	in.say("wiring Claude Code")
	switch {
	case !have("claude"):
		in.say("claude not found; skipped MCP registration")
	case !in.dry && exec.Command("claude", "mcp", "get", "agents-teams").Run() == nil:
		in.say("claude MCP server already registered")
	default:
		if err := in.run("claude", "mcp", "add", "--scope", "user", "agents-teams", "--", in.exe, "mcp"); err != nil {
			return err
		}
	}
	if err := in.writeTree("skills/claude/agents-teams", in.claudeSkill()); err != nil {
		return err
	}
	in.say("skill installed to %s", in.claudeSkill())
	return nil
}

func (in *installer) pi() error {
	in.say("wiring pi")
	if err := in.piExtension(); err != nil {
		return err
	}
	switch {
	case !have("pi"):
		in.say("pi not found; skipped extension install")
	case !in.dry && piHas(in.piExt()):
		in.say("pi package already installed")
	default:
		if err := in.run("pi", "install", in.piExt()); err != nil {
			return err
		}
	}
	if err := in.writeTree("skills/pi/agents-teams", in.piSkill()); err != nil {
		return err
	}
	in.say("skill installed to %s", in.piSkill())
	return nil
}

func piHas(ext string) bool {
	out, err := exec.Command("pi", "list").Output()
	return err == nil && bytes.Contains(out, []byte(ext))
}

func (in *installer) opencode() error {
	in.say("wiring opencode")
	switch {
	case in.ocHasMCP():
		in.say("opencode MCP server already configured")
	case !have("opencode"):
		in.say("opencode not found; skipped MCP registration")
	default:
		for _, f := range in.ocConfigs() {
			in.backup(f)
		}
		if err := in.run("opencode", "mcp", "add", "--global", "agents-teams", "--", in.exe, "mcp"); err != nil {
			return err
		}
	}
	dst := filepath.Join(in.ocDir(), "skills", "agents-teams", "SKILL.md")
	if err := in.writeAsset("skills/opencode/agents-teams.md", dst, 0o644); err != nil {
		return err
	}
	in.say("skill installed to %s", dst)
	return nil
}

func (in *installer) codex() error {
	in.say("wiring Codex")
	switch {
	case !have("codex"):
		in.say("codex not found; skipped MCP registration")
	case !in.dry && exec.Command("codex", "mcp", "get", "agents-teams").Run() == nil:
		in.say("codex MCP server already registered")
	default:
		if err := in.run("codex", "mcp", "add", "agents-teams", "--", in.exe, "mcp"); err != nil {
			return err
		}
	}
	if err := in.writeTree("skills/codex/agents-teams", in.codexSkill()); err != nil {
		return err
	}
	in.say("skill installed to %s", in.codexSkill())
	return nil
}

// ---- uninstall

func (in *installer) ocRemoveMCP() {
	for _, f := range in.ocConfigs() {
		b, _ := os.ReadFile(f)
		if !bytes.Contains(b, []byte(`"agents-teams"`)) {
			continue
		}
		in.backup(f)
		var d map[string]any
		if err := json.Unmarshal(b, &d); err != nil { // jsonc with comments
			in.say("could not edit %s automatically (comments?); remove the \"agents-teams\" entry under mcp by hand", f)
			continue
		}
		if m, ok := d["mcp"].(map[string]any); ok {
			delete(m, "agents-teams")
			if s, ok := m["servers"].(map[string]any); ok {
				delete(s, "agents-teams")
				if len(s) == 0 {
					delete(m, "servers")
				}
			}
		}
		if out, err := json.MarshalIndent(d, "", "  "); err == nil && !in.dry {
			os.WriteFile(f, append(out, '\n'), 0o644)
		}
	}
}

func (in *installer) uninstall(harnesses []string, service bool) {
	if service && runtime.GOOS == "linux" && have("systemctl") {
		in.try("systemctl", "--user", "disable", "--now", "agents-teams.service")
		in.remove(in.unitPath())
		in.try("systemctl", "--user", "daemon-reload")
	}
	for _, h := range harnesses {
		switch h {
		case "claude":
			if have("claude") {
				in.try("claude", "mcp", "remove", "--scope", "user", "agents-teams")
			}
			in.remove(in.claudeSkill())
		case "pi":
			if have("pi") {
				in.try("pi", "remove", in.piExt())
			}
			in.remove(in.piSkill())
		case "opencode":
			in.ocRemoveMCP()
			in.remove(filepath.Join(in.ocDir(), "skills", "agents-teams"))
		case "codex":
			if have("codex") {
				in.try("codex", "mcp", "remove", "agents-teams")
			}
			in.remove(in.codexSkill())
		}
	}
	in.remove(in.piExt())
	in.say("uninstalled (config and state under %s and the data folder are kept)", config.Dir())
}

// cmdInstall implements `install` and `uninstall`:
//
//	agents-teams install [claude] [pi] [opencode] [codex] [all] [--no-service] [--dry-run]
func cmdInstall(args []string, uninstall bool) error {
	in := &installer{}
	service := true
	var hs []string
	for _, a := range args {
		switch a {
		case "claude", "pi", "opencode", "codex":
			hs = append(hs, a)
		case "all":
			hs = []string{"claude", "pi", "opencode", "codex"}
		case "--no-service":
			service = false
		case "--dry-run":
			in.dry = true
		default:
			return fmt.Errorf("unknown argument %q (use claude, pi, opencode, codex, all, --no-service, --dry-run)", a)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	if strings.Contains(exe, "go-build") {
		return fmt.Errorf("run the built binary (go build / go install), not go run: harnesses are pointed at %s", exe)
	}
	in.exe = exe
	if uninstall {
		in.uninstall(hs, service)
		return nil
	}
	if service {
		if err := in.service(); err != nil {
			return err
		}
	}
	if err := in.piExtension(); err != nil { // the broker hands this copy to pi workers
		return err
	}
	for _, h := range hs {
		var err error
		switch h {
		case "claude":
			err = in.claude()
		case "pi":
			err = in.pi()
		case "opencode":
			err = in.opencode()
		case "codex":
			err = in.codex()
		}
		if err != nil {
			return fmt.Errorf("%s: %w", h, err)
		}
	}
	in.say("done. Dashboard: %s dashboard", exe)
	return nil
}
