#!/usr/bin/env bash
# agents.teams installer. Idempotent. Run from the repo root.
#
#   ./install.sh                  build + install binary, pi extension copy, systemd user unit (enable --now)
#   ./install.sh --claude         also wire Claude Code: MCP server + skill
#   ./install.sh --pi             also wire pi: `pi install` the extension + skill
#   ./install.sh --opencode       also wire opencode: global MCP server + skill
#   ./install.sh --uninstall      remove everything this script installs (combine with --claude/--pi/--opencode
#                                 to also unwire those; without them only binary/unit/data are removed)
#   --no-build  skip `go build` (use an existing binary)
#   --no-service  do not touch systemd
#   --dry-run   print the external commands instead of running them (files are still left alone)
#
# Claude MCP shim note: the shim (`agents-teams mcp`) takes its identity from the environment: when
# AT_AGENT_ID is set (spawned worker) it uses it; otherwise it registers itself with the broker as
# harness "claude" with pid = its parent pid (the Claude Code process), cwd = its cwd.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="$HOME/.local/bin/agents-teams"
DATA="$HOME/.local/share/agents-teams"
UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
UNIT="$UNIT_DIR/agents-teams.service"
CLAUDE_SKILL="$HOME/.claude/skills/agents-teams"
PI_SKILL="$HOME/.pi/agent/skills/agents-teams"
OC_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/opencode"
OC_SKILL="$OC_DIR/skills/agents-teams"

DO_CLAUDE=0 DO_PI=0 DO_OC=0 UNINSTALL=0 BUILD=1 SERVICE=1 DRY=0
for a in "$@"; do
  case "$a" in
    --claude) DO_CLAUDE=1 ;;
    --pi) DO_PI=1 ;;
    --opencode) DO_OC=1 ;;
    --uninstall) UNINSTALL=1 ;;
    --no-build) BUILD=0 ;;
    --no-service) SERVICE=0 ;;
    --dry-run) DRY=1 ;;
    -h|--help) sed -n '2,17p' "$0"; exit 0 ;;
    *) echo "unknown flag: $a" >&2; exit 2 ;;
  esac
done

say() { printf '==> %s\n' "$*"; }
have() { command -v "$1" >/dev/null 2>&1; }
# run external commands (honours --dry-run)
run() { if [ "$DRY" = 1 ]; then printf '[dry-run] %s\n' "$*"; else "$@"; fi; }
# run, but never fail the script (best-effort)
try() { run "$@" || say "warning: failed: $*"; }

backup() { # backup <file>: timestamped copy once per run
  [ -f "$1" ] && cp -p "$1" "$1.bak-agents-teams-$(date +%Y%m%d-%H%M%S)" && say "backed up $1"
  return 0
}

install_dir() { # install_dir <src> <dst>: replace dst with a copy of src (without test scratch)
  rm -rf "$2"; mkdir -p "$(dirname "$2")"; cp -r "$1" "$2"
}

oc_config_files() { for f in "$OC_DIR/opencode.jsonc" "$OC_DIR/opencode.json"; do [ -f "$f" ] && echo "$f"; done; return 0; }

oc_has_mcp() { oc_config_files | xargs -r grep -qs '"agents-teams"'; }

oc_remove_mcp() {
  local f
  for f in $(oc_config_files); do
    grep -qs '"agents-teams"' "$f" || continue
    backup "$f"
    python3 - "$f" <<'PY' || say "could not edit $f automatically (comments?); remove the \"agents-teams\" entry under mcp by hand"
import json, sys
p = sys.argv[1]
d = json.load(open(p))
m = d.get("mcp", {})
for scope in (m, m.get("servers", {})):
    if isinstance(scope, dict):
        scope.pop("agents-teams", None)
if m.get("servers") == {}:
    m.pop("servers")
json.dump(d, open(p, "w"), indent=2)
open(p, "a").write("\n")
PY
  done
}

# ---------------------------------------------------------------- uninstall
if [ "$UNINSTALL" = 1 ]; then
  if [ "$SERVICE" = 1 ] && have systemctl; then
    try systemctl --user disable --now agents-teams.service
  fi
  rm -f "$UNIT" && say "removed unit"
  [ "$SERVICE" = 1 ] && have systemctl && try systemctl --user daemon-reload
  if [ "$DO_CLAUDE" = 1 ]; then
    have claude && try claude mcp remove --scope user agents-teams
    rm -rf "$CLAUDE_SKILL"
  fi
  if [ "$DO_PI" = 1 ]; then
    have pi && try pi remove "$DATA/pi-extension"
    rm -rf "$PI_SKILL"
  fi
  if [ "$DO_OC" = 1 ]; then
    oc_remove_mcp
    rm -rf "$OC_SKILL"
  fi
  rm -rf "$DATA/pi-extension"
  rm -f "$BIN"
  say "uninstalled (config and state under ~/.config/agents-teams and ~/.local/state are kept)"
  exit 0
fi

# ---------------------------------------------------------------- install
if [ "$BUILD" = 1 ]; then
  have go || { echo "go not found (use --no-build with an existing binary)" >&2; exit 1; }
  say "building $BIN"
  mkdir -p "$(dirname "$BIN")"
  (cd "$REPO" && run go build -o "$BIN" ./cmd/agents-teams)
fi

say "installing pi extension copy to $DATA/pi-extension"
install_dir "$REPO/pi-extension" "$DATA/pi-extension"
rm -rf "$DATA/pi-extension/test" "$DATA/pi-extension/node_modules"

if [ "$SERVICE" = 1 ]; then
  say "installing systemd user unit"
  mkdir -p "$UNIT_DIR"
  cp "$REPO/deploy/agents-teams.service" "$UNIT"
  if have systemctl; then
    run systemctl --user daemon-reload
    run systemctl --user enable --now agents-teams.service
    # pick up a rebuilt binary on re-runs
    try systemctl --user restart agents-teams.service
  else
    say "systemctl not found; start the broker manually: $BIN serve"
  fi
fi

if [ "$DO_CLAUDE" = 1 ]; then
  say "wiring Claude Code"
  if have claude; then
    if [ "$DRY" = 0 ] && claude mcp get agents-teams >/dev/null 2>&1; then
      say "claude MCP server already registered"
    else
      run claude mcp add --scope user agents-teams -- "$BIN" mcp
    fi
  else
    say "claude not found; skipped MCP registration"
  fi
  install_dir "$REPO/skills/claude/agents-teams" "$CLAUDE_SKILL"
  say "skill installed to $CLAUDE_SKILL"
fi

if [ "$DO_PI" = 1 ]; then
  say "wiring pi"
  if have pi; then
    if [ "$DRY" = 0 ] && pi list 2>/dev/null | grep -qF "$DATA/pi-extension"; then
      say "pi package already installed"
    else
      run pi install "$DATA/pi-extension"
    fi
  else
    say "pi not found; skipped extension install"
  fi
  install_dir "$REPO/skills/pi/agents-teams" "$PI_SKILL"
  say "skill installed to $PI_SKILL"
fi

if [ "$DO_OC" = 1 ]; then
  say "wiring opencode"
  if oc_has_mcp; then
    say "opencode MCP server already configured"
  elif have opencode; then
    oc_config_files | while read -r f; do backup "$f"; done
    run opencode mcp add --global agents-teams -- "$BIN" mcp
  else
    say "opencode not found; skipped MCP registration"
  fi
  mkdir -p "$OC_SKILL"
  cp "$REPO/skills/opencode/agents-teams.md" "$OC_SKILL/SKILL.md"
  say "skill installed to $OC_SKILL/SKILL.md"
fi

say "done. Broker: systemctl --user status agents-teams   Dashboard: $BIN dashboard"
