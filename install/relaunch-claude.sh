#!/bin/bash
# Relaunch a tmux-hosted bot through its pane's original command (launch-claude.sh),
# once the current turn is idle. Used by the SessionStart hook (2.8.8) when a
# WAKE_PATH=channel session came up without the channel flag: /restart and terminal
# session restores rebuild `claude --resume ...` without
# --dangerously-load-development-channels, and Claude Code does not restore it.
# Order: wait for idle, send /exit, then respawn the pane's start command.
# The worker runs under the tmux server (run-shell -b), because Claude Code kills
# processes left behind by its own Bash tool and hooks.
# Usage: relaunch-claude.sh   (inside the bot's tmux pane); log: .sidechat/relaunch-claude.log
set -u
SELF="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
LOG="$(dirname "$SELF")/relaunch-claude.log"
if [[ "${1:-}" != --worker ]]; then
  exec tmux run-shell -b "'$SELF' --worker '${TMUX_PANE:?not inside tmux}' >>'$LOG' 2>&1"
fi
pane=$2
busy() { tmux capture-pane -p -t "$pane" | tail -n 12 | grep -qE '^[^ ]+ [^ ]+… \([0-9]+[smh]'; }
# ponytail: idle = no spinner line (glyph, verb…, elapsed) in the pane footer; breaks if Claude Code changes the spinner format.
echo "$(date) waiting for idle"
for _ in $(seq 1 600); do busy || break; sleep 1; done
sleep 2; busy && { echo "$(date) still busy after 10 min, gave up"; exit 1; }
tmux set -p -t "$pane" remain-on-exit on   # keep the pane when claude exits
tmux send-keys -t "$pane" -l '/exit'; sleep 0.5; tmux send-keys -t "$pane" Enter
echo "$(date) sent /exit"
for _ in $(seq 1 60); do [[ $(tmux display -p -t "$pane" '#{pane_dead}') == 1 ]] && break; sleep 1; done
[[ $(tmux display -p -t "$pane" '#{pane_dead}') == 1 ]] || echo "$(date) claude still running after 60 s, killing it"
tmux respawn-pane -k -t "$pane"   # no command = the pane's original start command
tmux set -p -t "$pane" remain-on-exit off
echo "$(date) respawned: $(tmux display -p -t "$pane" '#{pane_start_command}')"
