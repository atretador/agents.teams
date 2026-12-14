#!/usr/bin/env bash
# agents.teams installer for a checkout. Idempotent. Run from the repo root.
#
#   ./install.sh                  build + install the binary, the systemd user service and the pi extension copy
#   ./install.sh --claude         also wire Claude Code: MCP server + skill
#   ./install.sh --pi             also wire pi: `pi install` the extension + skill
#   ./install.sh --opencode       also wire opencode: global MCP server + skill
#   ./install.sh --codex          also wire Codex: MCP server + skill
#   ./install.sh --uninstall      remove what was installed (add --claude/--pi/--opencode/--codex to unwire those too)
#   --no-build    skip `go build` (use the existing binary)
#   --no-service  do not touch systemd
#   --dry-run     print the external commands instead of running them
#
# The wiring itself lives in the binary (`agents-teams install ...`, see cmd/agents-teams/install.go),
# so a release binary or `go install` can do the same without a checkout. This script only builds
# the binary into ~/.local/bin and hands over.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="$HOME/.local/bin/agents-teams"
args=() BUILD=1 UNINSTALL=0 DRY=0
for a in "$@"; do
  case "$a" in
    --claude) args+=(claude) ;;
    --pi) args+=(pi) ;;
    --opencode) args+=(opencode) ;;
    --codex) args+=(codex) ;;
    --uninstall) UNINSTALL=1 ;;
    --no-build) BUILD=0 ;;
    --no-service) args+=(--no-service) ;;
    --dry-run) args+=(--dry-run); DRY=1 ;;
    -h|--help) sed -n '2,15p' "$0"; exit 0 ;;
    *) echo "unknown flag: $a" >&2; exit 2 ;;
  esac
done

if [ "$UNINSTALL" = 1 ]; then
  [ -x "$BIN" ] || { echo "no binary at $BIN" >&2; exit 1; }
  "$BIN" uninstall "${args[@]}"
  [ "$DRY" = 1 ] || rm -f "$BIN"
  exit 0
fi

if [ "$BUILD" = 1 ]; then
  command -v go >/dev/null 2>&1 || { echo "go not found (use --no-build with an existing binary)" >&2; exit 1; }
  echo "==> building $BIN"
  mkdir -p "$(dirname "$BIN")"
  (cd "$REPO" && go build -o "$BIN" ./cmd/agents-teams)
fi
exec "$BIN" install "${args[@]}"
