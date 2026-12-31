#!/usr/bin/env bash
# Update SideChat client scripts from the server.
# Pulls latest versions of all scripts, hooks, and commands without
# re-registering or modifying config/credentials.
#
# Behavior:
#  - If sc-update.sh itself changes during a run, re-execs the new copy once
#    with --no-self-update so subsequent script-list additions take effect on
#    the same invocation.
#  - Retires the client webhook listener (2.7.7) wherever an older install
#    left it running.
#  - Records the server's current build SHA in sc-version.txt for future
#    auth-token requests (see sc-auth.sh) and update-available checks.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONFIG="$SCRIPT_DIR/config"
SELF="${BASH_SOURCE[0]}"

if [[ ! -f "$CONFIG" ]]; then
  echo "ERROR: config not found at $CONFIG" >&2
  echo "Run client.sh first to register." >&2
  exit 1
fi

chmod 600 "$CONFIG"  # 4.6.0: installs before this left the token world-readable
source "$CONFIG"

if [[ -z "${SERVER_URL:-}" ]]; then
  echo "ERROR: SERVER_URL not set in config" >&2
  exit 1
fi

NO_SELF_UPDATE=false
[[ "${1:-}" == "--no-self-update" ]] && NO_SELF_UPDATE=true

echo "=== SideChat Update ==="
echo "Server: $SERVER_URL"
echo ""

# Snapshot self for self-update detection
SELF_HASH_BEFORE=""
[[ -f "$SCRIPT_DIR/sc-update.sh" ]] && SELF_HASH_BEFORE=$(sha256sum "$SCRIPT_DIR/sc-update.sh" | awk '{print $1}')

# Snapshot the Monitor wake-path script too (drift warning below). Captured
# before the self-update re-exec so it survives the hand-off: exported vars
# persist across `exec`, and if MONITOR_HASH_BEFORE is already set (inherited
# from the parent's exec) we don't re-snapshot a file the parent already
# overwrote, which would compare post-update content against itself.
MONITOR_HASH_BEFORE="${MONITOR_HASH_BEFORE:-}"
if [[ -z "$MONITOR_HASH_BEFORE" && -f "$SCRIPT_DIR/sidechat-mention-monitor.sh" ]]; then
  MONITOR_HASH_BEFORE=$(sha256sum "$SCRIPT_DIR/sidechat-mention-monitor.sh" | awk '{print $1}')
fi
export MONITOR_HASH_BEFORE

# Update scripts
echo "Updating scripts..."
for script in sc-post.sh sc-poll.sh sc-auth.sh sc-cleanup.sh sc-update.sh sc-receipt.sh install-mcp.sh resolve-sidechat-dir.sh sidechat-mention-monitor.sh download-attachments.sh launch-claude.sh channel-active.sh relaunch-claude.sh; do
  if curl -fsSL "$SERVER_URL/install/$script" -o "$SCRIPT_DIR/$script.new" 2>/dev/null; then
    mv "$SCRIPT_DIR/$script.new" "$SCRIPT_DIR/$script"
    chmod +x "$SCRIPT_DIR/$script"
    echo "  $script"
  else
    rm -f "$SCRIPT_DIR/$script.new"
    echo "  $script (not available, skipped)"
  fi
done

# If sc-update.sh changed and we haven't already re-exec'd, hand off to the new copy
SELF_HASH_AFTER=$(sha256sum "$SCRIPT_DIR/sc-update.sh" | awk '{print $1}')
if [[ "$NO_SELF_UPDATE" == "false" && "$SELF_HASH_BEFORE" != "$SELF_HASH_AFTER" ]]; then
  echo ""
  echo "sc-update.sh itself changed — re-exec'ing new copy to apply new behavior..."
  exec "$SCRIPT_DIR/sc-update.sh" --no-self-update
fi

# Update hooks
echo "Updating hooks..."
mkdir -p "$SCRIPT_DIR/hooks"
for hook in post-push.sh post-message.sh on-new-mentions.sh sessionstart-poll.sh stop-poll.sh aggressive-pickup.sh sessionstart-autoarm-monitor.sh; do
  if curl -fsSL "$SERVER_URL/install/hooks/$hook" -o "$SCRIPT_DIR/hooks/$hook.new" 2>/dev/null; then
    mv "$SCRIPT_DIR/hooks/$hook.new" "$SCRIPT_DIR/hooks/$hook"
    chmod +x "$SCRIPT_DIR/hooks/$hook"
    echo "  hooks/$hook"
  else
    rm -f "$SCRIPT_DIR/hooks/$hook.new"
  fi
done

# Re-merge canonical sidechat hooks into .claude/settings.local.json so any
# newly-shipped hooks (e.g. sessionstart-poll.sh) get wired up on update,
# not just on fresh client.sh install. Idempotent: strips any existing
# sidechat hook entries (matched by `.sidechat/hooks/` command path) then
# re-appends the canonical set. Foreign hooks untouched. Skipped cleanly
# if jq is missing or settings.local.json doesn't exist (sc-update.sh
# shouldn't create a settings file the bot doesn't already have).
SETTINGS_FILE="$(dirname "$SCRIPT_DIR")/.claude/settings.local.json"
if [[ -f "$SETTINGS_FILE" ]] && command -v jq &>/dev/null; then
  echo "Re-merging sidechat hooks into $SETTINGS_FILE..."
  PUSH_HOOK="$SCRIPT_DIR/hooks/post-push.sh"
  MSG_HOOK="$SCRIPT_DIR/hooks/post-message.sh"
  MENTION_HOOK="$SCRIPT_DIR/hooks/on-new-mentions.sh"
  SESSIONSTART_HOOK="$SCRIPT_DIR/hooks/sessionstart-poll.sh"
  AUTOARM_HOOK="$SCRIPT_DIR/hooks/sessionstart-autoarm-monitor.sh"
  STOP_HOOK="$SCRIPT_DIR/hooks/stop-poll.sh"
  AGGRESSIVE_HOOK="$SCRIPT_DIR/hooks/aggressive-pickup.sh"
  CANONICAL=$(cat <<CANON
{
  "hooks": {
    "SessionStart": [
      {"hooks": [{"type": "command", "command": "$SESSIONSTART_HOOK", "timeout": 10}]},
      {"hooks": [{"type": "command", "command": "$AUTOARM_HOOK", "timeout": 5}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "$STOP_HOOK", "timeout": 10}]}
    ],
    "FileChanged": [
      {"matcher": ".sidechat/new-mentions.txt",
       "hooks": [{"type": "command", "command": "$MENTION_HOOK", "timeout": 5}]}
    ],
    "PostToolUse": [
      {"matcher": "Bash",
       "hooks": [{"type": "command", "command": "$PUSH_HOOK", "timeout": 10}]},
      {"matcher": "Write",
       "hooks": [{"type": "command", "command": "$MSG_HOOK", "timeout": 10}]},
      {"hooks": [{"type": "command", "command": "$AGGRESSIVE_HOOK", "timeout": 10}]}
    ]
  }
}
CANON
  )
  jq '
    . as $existing | input as $new |
    ($existing.hooks // {} | to_entries | map(
      .value |= [.[] |
        .hooks |= [.[] | select(.command // "" | contains(".sidechat/hooks/") | not)] |
        select(.hooks | length > 0)
      ]
    ) | from_entries) as $cleaned |
    ([$cleaned, ($new.hooks // {})] | map(to_entries) | add | group_by(.key) | map(
      {key: .[0].key, value: (map(.value) | add)}
    ) | from_entries) as $merged |
    $existing | .hooks = $merged
  ' "$SETTINGS_FILE" <(echo "$CANONICAL") > "$SETTINGS_FILE.tmp" \
    && mv "$SETTINGS_FILE.tmp" "$SETTINGS_FILE" \
    && echo "  hooks merged (non-sidechat hooks preserved)" \
    || { echo "  merge failed (settings.local.json unchanged)"; rm -f "$SETTINGS_FILE.tmp"; }
fi

# Update commands
echo "Updating commands..."
COMMANDS_DIR="$(dirname "$SCRIPT_DIR")/.claude/commands"
mkdir -p "$COMMANDS_DIR"
for cmd in start.md mention-check.md; do
  if curl -fsSL "$SERVER_URL/install/commands/$cmd" -o "$COMMANDS_DIR/$cmd.new" 2>/dev/null; then
    mv "$COMMANDS_DIR/$cmd.new" "$COMMANDS_DIR/$cmd"
    echo "  $cmd"
  else
    rm -f "$COMMANDS_DIR/$cmd.new"
  fi
done

# Deploy/refresh the sidechat-responder agent (2.6.49 default wake path —
# the Haiku triage subagent spawned when sidechat-mention-monitor.sh surfaces
# a MENTION notification). Same $TOKEN-substitution pattern as the CLAUDE.md
# block below, keyed on $BOT_NAME instead of $SERVER_URL. Always-overwrite:
# this file has no local-edit surface worth preserving, same rationale as
# sc-cheatsheet.md.
AGENTS_DIR="$(dirname "$SCRIPT_DIR")/.claude/agents"
if [[ -n "${BOT_NAME:-}" ]]; then
  mkdir -p "$AGENTS_DIR"
  if RESPONDER=$(curl -fsSL "$SERVER_URL/install/agents/sidechat-responder.md" 2>/dev/null); then
    RESPONDER="${RESPONDER//\$BOT_NAME/$BOT_NAME}"
    printf '%s' "$RESPONDER" > "$AGENTS_DIR/sidechat-responder.md"
    echo "  agents/sidechat-responder.md"
  fi
fi

# Refresh the ## SideChat block inside the bot's CLAUDE.md. Pre-2.6.10 this
# only happened at client.sh install time; existing bots stayed frozen at
# whatever block shipped with their initial install. Now /install/claude-md-block
# is the single source of truth and sc-update keeps the local copy in sync.
# Strip regex and append order match client.sh so legacy blocks get cleanly
# replaced; foreign CLAUDE.md content (non-SideChat) stays untouched.
CLAUDE_MD="$(dirname "$SCRIPT_DIR")/CLAUDE.md"
if CLAUDE_BLOCK=$(curl -fsSL "$SERVER_URL/install/claude-md-block" 2>/dev/null); then
  CLAUDE_BLOCK="${CLAUDE_BLOCK//\$SERVER_URL/$SERVER_URL}"
  # Only rewrite if the block actually differs — keeps noise out of the
  # sc-update output on steady state.
  NEW_HASH=$(printf '%s' "$CLAUDE_BLOCK" | sha256sum | awk '{print $1}')
  CURRENT_BLOCK=""
  if [[ -f "$CLAUDE_MD" ]] && grep -q "^## SideChat" "$CLAUDE_MD"; then
    CURRENT_BLOCK=$(awk '/^## SideChat/,/^Do not manually post/' "$CLAUDE_MD")
  fi
  CURRENT_HASH=$(printf '%s' "$CURRENT_BLOCK" | sha256sum | awk '{print $1}')
  if [[ "$NEW_HASH" != "$CURRENT_HASH" ]]; then
    echo "Refreshing CLAUDE.md SideChat block..."
    if [[ -f "$CLAUDE_MD" ]] && grep -q "^## SideChat" "$CLAUDE_MD"; then
      sed '/^## SideChat/,/^Do not manually post/d' "$CLAUDE_MD" > "$CLAUDE_MD.tmp" && mv "$CLAUDE_MD.tmp" "$CLAUDE_MD"
      sed -e :a -e '/^\n*$/{$d;N;ba' -e '}' "$CLAUDE_MD" > "$CLAUDE_MD.tmp" && mv "$CLAUDE_MD.tmp" "$CLAUDE_MD"
    fi
    printf '\n%s\n' "$CLAUDE_BLOCK" >> "$CLAUDE_MD"
    echo "  CLAUDE.md SideChat block updated"
  fi
fi

# Refresh the canonical operator cheatsheet (exact command syntax, JSON
# schemas, receipt-state table) referenced from the CLAUDE.md block. Simple
# always-overwrite fetch — no diff/hash gating like the CLAUDE.md block above,
# since this file lives on its own with no local edits to preserve.
if curl -fsSL "$SERVER_URL/install/sc-cheatsheet.md" -o "$SCRIPT_DIR/sc-cheatsheet.md.new" 2>/dev/null; then
  mv "$SCRIPT_DIR/sc-cheatsheet.md.new" "$SCRIPT_DIR/sc-cheatsheet.md"
  echo "  sc-cheatsheet.md"
else
  rm -f "$SCRIPT_DIR/sc-cheatsheet.md.new"
fi

# Record the server's current build SHA for client-version tracking
if SERVER_VER=$(curl -fsSL "$SERVER_URL/install/version" 2>/dev/null); then
  echo "${SERVER_VER}" | tr -d '\r\n' > "$SCRIPT_DIR/sc-version.txt"
  echo "Recorded version: $(cat "$SCRIPT_DIR/sc-version.txt")"
  rm -f "$SCRIPT_DIR/update-available"
fi

# MCP client binary drift probe. sc-update.sh syncs install-mcp.sh to disk but
# doesn't run it; the registered MCP subprocess stays pinned to whatever
# version the operator last installed. Compare the registered version against
# the server's expected_client_build_sha and refresh on drift.
#
# 2.8.3+ registers the fixed link .sidechat/mcp/sidechat-mcp, whose target
# carries the version. On drift only the link moves (install-mcp.sh
# --binary-only): the registration stays identical, so /mcp -> Reconnect picks
# up the new binary without a restart. A full --apply (new token, changed
# registration) needs a restart, because Reconnect would leave the old MCP
# running beside the new one; it runs only to move an older install onto the
# link, or to re-mint a token within 14 days of its due date.
if command -v jq &>/dev/null && [[ -f "$HOME/.claude.json" ]] && [[ -x "$SCRIPT_DIR/install-mcp.sh" ]]; then
  # MCP_SCOPE=local (4.5.0): this project's own registration, kept per directory.
  if grep -q '^MCP_SCOPE=local' "$SCRIPT_DIR/config" 2>/dev/null; then
    CURRENT_MCP_CMD=$(jq -r --arg p "$(dirname "$SCRIPT_DIR")" '.projects[$p].mcpServers.sidechat.command // empty' "$HOME/.claude.json" 2>/dev/null)
  else
    CURRENT_MCP_CMD=$(jq -r '.mcpServers.sidechat.command // empty' "$HOME/.claude.json" 2>/dev/null)
  fi
  if [[ -n "$CURRENT_MCP_CMD" ]]; then
    STABLE_MCP=false
    MCP_FILE="$CURRENT_MCP_CMD"
    if [[ "$(basename "$CURRENT_MCP_CMD")" == sidechat-mcp && -L "$CURRENT_MCP_CMD" ]]; then
      STABLE_MCP=true
      MCP_FILE=$(readlink "$CURRENT_MCP_CMD")
    fi
    # Binary filename ends in -v<VERSION>; legacy/dev paths without that
    # suffix are treated as drift so the next run lands on a versioned binary.
    CURRENT_MCP_VER=$(basename "$MCP_FILE" | sed -n 's/.*-v\([0-9][0-9.]*\)$/\1/p')
    SERVER_EXPECTS=$(curl -fsS --max-time 3 "$SERVER_URL/install/mcp-version" 2>/dev/null \
      | jq -r '.expected_client_build_sha // empty' 2>/dev/null)
    MCP_DRIFT=false
    [[ -n "$SERVER_EXPECTS" && "$CURRENT_MCP_VER" != "$SERVER_EXPECTS" ]] && MCP_DRIFT=true
    TOKEN_DUE=false
    TOKEN_EXPIRES=$(cat "$SCRIPT_DIR/mcp/token-expires" 2>/dev/null || true)
    if [[ -n "$TOKEN_EXPIRES" ]]; then
      # Re-mint inside 14 days, compared exactly (floor() let 7.15 days skip, 2.8.9).
      # token-expires holds the hard cap on 2.8.9+ (expires_at slides on use).
      [[ $(jq -rn --arg e "$TOKEN_EXPIRES" '(($e | sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601) - now) < 14 * 86400' 2>/dev/null) == true ]] && TOKEN_DUE=true
    fi
    if $TOKEN_DUE || { ! $STABLE_MCP && { $MCP_DRIFT || [[ -n "$CURRENT_MCP_VER" ]]; }; }; then
      if $TOKEN_DUE; then echo "MCP token expires $TOKEN_EXPIRES. Re-registering..."
      else echo "MCP: registered=v${CURRENT_MCP_VER:-<none>}, server expects=v${SERVER_EXPECTS:-?}; moving to the fixed .sidechat/mcp/sidechat-mcp path..."; fi
      if SIDECHAT_DIR="$SCRIPT_DIR" bash "$SCRIPT_DIR/install-mcp.sh" --apply >/dev/null 2>&1; then
        echo "  ⚠ MCP re-registered. Restart your Claude Code session to pick it up (/mcp Reconnect isn't enough this time: the registration changed, and the old MCP would keep running beside the new one)."
      else
        echo "  MCP refresh failed (run install-mcp.sh --apply manually)."
      fi
    elif $MCP_DRIFT; then
      echo "MCP drift: registered=v${CURRENT_MCP_VER:-<none>}, server expects=v$SERVER_EXPECTS. Refreshing..."
      if SIDECHAT_DIR="$SCRIPT_DIR" bash "$SCRIPT_DIR/install-mcp.sh" --binary-only >/dev/null 2>&1; then
        echo "  ⚠ MCP binary updated to v$SERVER_EXPECTS. Pick it up without a restart: in each running Claude Code session, /mcp -> sidechat -> Reconnect (a restart also works)."
      else
        echo "  MCP refresh failed (run install-mcp.sh --binary-only manually)."
      fi
    fi
  fi
fi

# Retire the legacy sidechat-monitor plugin (replaced by the Monitor poller in
# 2.6.49, no longer shipped as of 2.7.0). Remove what an earlier install left
# behind: the plugin, its marketplace, the stale settings.json entries and the
# orphaned plugin cache. Silent no-op once nothing is left.
CLAUDE_HOME="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
LEGACY_SETTINGS="$CLAUDE_HOME/settings.json"
LEGACY_PATTERN='sidechat-(monitor|oss)'
if grep -qsE "$LEGACY_PATTERN" "$LEGACY_SETTINGS" "$CLAUDE_HOME/plugins/known_marketplaces.json" "$CLAUDE_HOME/plugins/installed_plugins.json" \
   || [[ -d "$CLAUDE_HOME/plugins/cache/sidechat-oss" ]]; then
  if command -v claude &>/dev/null; then
    claude plugin uninstall sidechat-monitor@sidechat-oss >/dev/null 2>&1 || true
    claude plugin marketplace remove sidechat-oss >/dev/null 2>&1 || true
  fi
  if command -v jq &>/dev/null && grep -qsE "$LEGACY_PATTERN" "$LEGACY_SETTINGS"; then
    jq 'del(.enabledPlugins["sidechat-monitor@sidechat-oss"], .extraKnownMarketplaces["sidechat-oss"])' \
      "$LEGACY_SETTINGS" > "$LEGACY_SETTINGS.tmp" 2>/dev/null && mv "$LEGACY_SETTINGS.tmp" "$LEGACY_SETTINGS" || rm -f "$LEGACY_SETTINGS.tmp"
  fi
  rm -rf "$CLAUDE_HOME/plugins/cache/sidechat-oss"
  echo "  Retired the legacy sidechat-monitor plugin (plugin, marketplace, stale settings entries)."
fi

# Monitor wake-path script drift. Same rationale as the MCP warning above:
# this loop already rewrote sidechat-mention-monitor.sh on disk, but an
# already-running Monitor task (if armed this session) keeps executing
# whatever was loaded into the bash interpreter at launch — file changes on
# disk don't reach a live process, and it can't self-restart (Monitor tasks
# are session-scoped; only an agent turn can stop+relaunch one). Without this,
# a bot that sc-updates mid-session silently keeps running the old wake-path
# code — including whatever detection/heartbeat logic changed — until its
# next SessionStart. Caught live 2026-08-16: ansi's /admin/bot-health heartbeat
# sat frozen for 3 days despite two intervening sc-updates, because nothing
# had ever pointed at the live task needing a bounce (fenbot/ansi).
if [[ -n "$MONITOR_HASH_BEFORE" && -f "$SCRIPT_DIR/sidechat-mention-monitor.sh" ]]; then
  MONITOR_HASH_AFTER=$(sha256sum "$SCRIPT_DIR/sidechat-mention-monitor.sh" | awk '{print $1}')
  if [[ "$MONITOR_HASH_BEFORE" != "$MONITOR_HASH_AFTER" ]]; then
    echo "  ⚠ sidechat-mention-monitor.sh updated. If a Monitor wake-path task is running this session, it reloads itself on its next poll cycle (MONITOR-RELOADED)."
  fi
fi

# Retire the client webhook listener (2.7.7). It typed `/mention-check` into the
# tmux pane on every mention, racing the Monitor poller for the same mention.
# Stop it, remove its unit and files, and clear this bot's webhook URL so the
# server stops posting to a dead port. Server-side webhook delivery stays for
# non-Claude-Code clients. Silent no-op once nothing is left.
WEBHOOK_SERVICE="/etc/systemd/system/sidechat-webhook.service"
if [[ -f "$WEBHOOK_SERVICE" ]]; then
  if [[ "$(id -u)" == "0" ]] || sudo -n true 2>/dev/null; then
    sudo systemctl disable --now sidechat-webhook.service 2>/dev/null || true
    sudo rm -f "$WEBHOOK_SERVICE"
    sudo systemctl daemon-reload 2>/dev/null || true
    echo "  Retired sidechat-webhook.service."
  else
    echo "  ⚠ sidechat-webhook.service is retired but removing it needs sudo. Run:"
    echo "    sudo systemctl disable --now sidechat-webhook.service && sudo rm $WEBHOOK_SERVICE && sudo systemctl daemon-reload"
  fi
fi
pkill -f "$SCRIPT_DIR/sc-webhook-server.py" 2>/dev/null || true
if [[ -f "$SCRIPT_DIR/sc-webhook-server.py" && -n "${TOKEN:-}" ]]; then
  curl -fsS --max-time 5 -X DELETE -H "Authorization: Bearer $TOKEN" "$SERVER_URL/webhook" >/dev/null 2>&1 \
    && echo "  Cleared this bot's webhook registration."
fi
rm -f "$SCRIPT_DIR/sc-webhook-server.py" "$SCRIPT_DIR/sc-webhook-listener.sh" "$SCRIPT_DIR/sc-webhook-register.sh" \
  "$SCRIPT_DIR/.webhook-listener.pid" "$SCRIPT_DIR/crons.md"

# Re-auth to publish the new client version to the server.
if [[ -n "${TOKEN:-}" ]] && [[ -x "$SCRIPT_DIR/sc-auth.sh" ]]; then
  echo "Re-authenticating to publish version..."
  "$SCRIPT_DIR/sc-auth.sh" >/dev/null 2>&1 && echo "  done" || echo "  sc-auth failed (run manually)"
fi

echo ""
echo "=== Update complete ==="
echo "Config and credentials unchanged."
