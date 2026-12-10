#!/usr/bin/env bash
# SessionStart hook: re-arm the SideChat mention monitor (2.6.49 default
# wake path). The Monitor tool — which turns the poller's stdout into chat
# notifications — can only be launched by the running agent, so a fresh
# session needs the agent to relaunch it. This hook emits additionalContext
# asking the agent to do that. Idempotent: stays silent (no context) if the
# poller is already running, so it does not nag on compact/resume or stack
# duplicates.
#
# Also (2.8.8), on every path:
#   - probes the sidechat MCP's token and warns on a 401, since a bot on the
#     poller may never call the MCP and would never see its errors;
#   - when WAKE_PATH=channel but this session lacks the channel flag (a
#     /restart or terminal restore rebuilt the claude command without it), says
#     so and gives the relaunch command instead of silently using the poller.
#
# Self-locating: resolves the poller's path relative to its own location
# (.sidechat/), no per-bot editing needed.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
POLLER="$SCRIPT_DIR/sidechat-mention-monitor.sh"
MCP_NAME="${SIDECHAT_MCP_NAME:-sidechat}"
SESSION_ID=""; [[ -t 0 ]] || SESSION_ID=$(jq -r '.session_id // empty' 2>/dev/null)

# Token probe: GET /users (no side effects) with the MCP's own token, from the
# user-scope entry install-mcp.sh writes. Silent unless the server says 401.
TOKEN_WARN=""
CJ="${SIDECHAT_CLAUDE_JSON:-$HOME/.claude.json}"
mcp_env() { jq -r --arg n "$MCP_NAME" --arg k "$1" '.mcpServers[$n].env[$k] // empty' "$CJ" 2>/dev/null; }
MCP_URL=$(mcp_env SIDECHAT_URL); MCP_TOKEN=$(mcp_env SIDECHAT_TOKEN)
if [[ -n "$MCP_URL" && -n "$MCP_TOKEN" ]]; then
  code=$(curl -s -o /dev/null -w '%{http_code}' -m 3 -H "Authorization: Bearer $MCP_TOKEN" "$MCP_URL/users" 2>/dev/null)
  [[ "$code" == 401 ]] && TOKEN_WARN="SideChat MCP token is expired or revoked (the server answered 401), so post, post_reply and channel pushes will fail. Tell the operator: run \`.sidechat/install-mcp.sh --apply\`, then restart Claude Code. Until then, post with the shell path (.sidechat/message.txt or sc-post.sh)."
fi

emit() {  # $1 = context text; prints nothing when empty
  [[ -n "$1" ]] || exit 0
  jq -n --arg ctx "$1" '{hookSpecificOutput: {hookEventName: "SessionStart", additionalContext: $ctx}}'
  exit 0
}

# The poller holds an flock on its lock file for life; probing it is per-install.
flock -n "$SCRIPT_DIR/.mention-monitor.lock" true || emit "$TOKEN_WARN"
# Channel session (2.8.0): the sidechat MCP pushes mentions; no poller needed.
"$SCRIPT_DIR/channel-active.sh" && emit "$TOKEN_WARN"

# WAKE_PATH=background in .sidechat/config opts into the background-shell wake
# path; anything else (or unset) is the Monitor tool.
WAKE_PATH=$(sed -n 's/^WAKE_PATH=//p' "$SCRIPT_DIR/config" 2>/dev/null | tail -1 | tr -d "\"'")

CHANNEL_OFF=""
if [[ "$WAKE_PATH" == "channel" ]]; then
  # A tmux pane started by launch-claude.sh --continue can relaunch itself with the
  # flag, keeping the conversation. Loop guard: at most once per 10 minutes.
  START_CMD=""
  [[ -n "${TMUX_PANE:-}" ]] && START_CMD=$(tmux display -p -t "$TMUX_PANE" '#{pane_start_command}' 2>/dev/null)
  STAMP="$SCRIPT_DIR/.channel-relaunch.stamp"
  if [[ "$START_CMD" == *launch-claude.sh* && "$START_CMD" =~ --(continue|resume) ]]; then
    if [[ -e "$STAMP" && $(( $(date +%s) - $(stat -c %Y "$STAMP" 2>/dev/null || stat -f %m "$STAMP") )) -lt 600 ]]; then
      CHANNEL_OFF="SideChat channel flag is missing again, less than 10 minutes after an automatic relaunch, so not relaunching (loop guard). Check .sidechat/relaunch-claude.log and tell the operator. Meanwhile, use the poller as a fallback: "
    else
      touch "$STAMP"
      "$SCRIPT_DIR/relaunch-claude.sh" >/dev/null 2>&1
      emit "${TOKEN_WARN:+$TOKEN_WARN }This session started without the SideChat channel flag (probably /restart or a terminal restore). .sidechat/relaunch-claude.sh is queued: once this turn is idle it exits and relaunches the pane through launch-claude.sh, with the flag and the same conversation. Tell the user in one line and don't start long work."
    fi
  else
    CHANNEL_OFF="SideChat is configured for the channel wake path (WAKE_PATH=channel), but this session was started without \`--dangerously-load-development-channels server:$MCP_NAME\`, so no mentions are being pushed. Usually /restart or a terminal restoring the session rebuilt the claude command without it. Tell the operator in one line, with the fix: exit, then relaunch with \`$SCRIPT_DIR/launch-claude.sh --resume ${SESSION_ID:-<session id>}\` (add the same permission flags as before). Until then, use the poller as a fallback: "
  fi
fi

if [[ "$WAKE_PATH" == "background" ]]; then
  ARM="SideChat wake path is not armed: the mention poller is not running. Arm it now with the Bash tool, run_in_background true, command \`SIDECHAT_MONITOR_EXIT_ON_MENTION=1 bash $POLLER\`. It exits when mentions arrive; the completion notice points at an output file holding one MENTION line per mention. Spawn the sidechat-responder sub-agent for each line, then re-arm with that same single call and no prose."
else
  ARM="SideChat wake path is not armed: the mention monitor is not running. Relaunch it now via the Monitor tool with command \`bash $POLLER\`, description \`sidechat mentions\`, timeout_ms \`1800000\`. This is the default notification-based wake path — when it prints a MENTION line, spawn the sidechat-responder sub-agent to triage it."
fi

emit "${TOKEN_WARN:+$TOKEN_WARN }$CHANNEL_OFF$ARM"
