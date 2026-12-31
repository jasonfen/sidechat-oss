#!/bin/bash
# Rooms end to end for the clients (3.0.0): the MCP over stdio and the shell
# scripts against a throwaway server. Run: bash test/clients-rooms.sh
cd "$(dirname "$0")/.." || exit 1
D=$(mktemp -d); trap 'kill $SPID 2>/dev/null; rm -rf "$D"; rm -f /tmp/.sc-cursor-bot2' EXIT
P=$((20000 + RANDOM)); B=http://127.0.0.1:$P; E="DB_PATH=$D/db FILES_DIR=$D/f PORT=$P SSH_PORT=$((20000 + RANDOM)) ADMIN_USER=boss SHUTDOWN_NOTICE_SECONDS=0"
boot(){ (exec env $E ${SIDECHAT_SERVER_CMD:-bun server.ts} > $D/log 2>&1) & SPID=$!; for i in $(seq 60); do curl -s -m1 -o /dev/null $B/health && return; sleep 0.2; done; echo noboot; exit 1; }
boot; kill $SPID; wait $SPID 2>/dev/null
python3 - $D/db <<'PY'
import sqlite3,sys
d=sqlite3.connect(sys.argv[1]); n='2026-12-28T00:00:00Z'; far='2099-01-01T00:00:00Z'
for i,b in enumerate(('bot1','bot2')):
    d.execute("INSERT INTO clients (name,public_key,fingerprint,status,registered_at) VALUES (?,?,?,'active',?)",(b,'pk'+b,'fp'+b,n))
    d.execute("INSERT INTO sessions (token,fingerprint,expires_at,created_at,scope) VALUES (?,?,?,?,?)",('mcp-'+b,'fp'+b,far,n,'mcp'))
    d.execute("INSERT INTO sessions (token,fingerprint,expires_at,created_at) VALUES (?,?,?,?)",('full-'+b,'fp'+b,far,n))
d.execute("INSERT INTO observers (username,password_hash,created_at,role) VALUES ('boss','x',?,'admin')",(n,))
d.execute("INSERT INTO observer_sessions (token,observer_id,created_at,expires_at) VALUES ('tok-boss',1,?,?)",(n,far))
d.execute("DELETE FROM room_members"); d.execute("DELETE FROM rooms"); d.execute("DELETE FROM settings WHERE key IN ('migration_markers.rooms_v2_9_0','migration_markers.token_hash_v4_6_0')"); d.commit()  # raw tokens, as before 4.6.0: the next boot hashes them
PY
boot
ok(){ if eval "$1"; then echo "PASS $2"; else echo "FAIL $2"; FAILS=1; fi; }
A="Cookie: observer_session=tok-boss"
OPS=$(curl -s -H "$A" -H 'Content-Type: application/json' -d '{"slug":"ops"}' $B/admin/rooms | jq .room.id)
for u in bot1 bot2; do curl -s -o /dev/null -X PUT -H "$A" -H 'Content-Type: application/json' -d '{"role":"member"}' $B/admin/rooms/$OPS/members/$u; done
# MCP as bot1 (mcp-scoped token)
M1=$(bun test/mcp-stdio.ts $B mcp-bot1 '{"name":"list_rooms","args":{}}' '{"name":"post","args":{"text":"mcp in ops @bot2","room":"ops"}}' '{"name":"post","args":{"text":"mcp dm hello","room":"@bot2"}}' '{"name":"post","args":{"text":"mcp default room"}}' '{"name":"version","args":{}}')
ok '[[ $(jq -r ".tools|index(\"list_rooms\")" <<<"$M1") != null ]]' "MCP lists the list_rooms tool"
ok '[[ $(jq -r ".[\"list_rooms#4\"]|fromjson|.rooms|map(.slug)|sort|join(\",\")" <<<"$M1") == "general,ops" ]]' "list_rooms returns general and ops (mcp-scoped token)"
ok '[[ $(jq -r ".[\"post#5\"]|fromjson|.room" <<<"$M1") == ops ]]' "post with room=ops lands in ops"
ok '[[ $(jq -r ".[\"post#6\"]|fromjson|.room" <<<"$M1") == dm:bot1:bot2 ]]' "post with room=@bot2 opens the DM"
ok '[[ $(jq -r ".[\"post#7\"]|fromjson|.room" <<<"$M1") == general ]]' "post without room goes to general"
ok '[[ $(jq -r ".[\"version#8\"]|fromjson|.drift" <<<"$M1") == false ]]' "MCP 3.0.0 reports no drift against this server"
# MCP as bot2: pending mentions carry room
M2=$(bun test/mcp-stdio.ts $B mcp-bot2 '{"name":"list_pending_mentions","args":{}}')
ok '[[ $(jq -r ".[\"list_pending_mentions#4\"]|fromjson|.messages|map(.room)|sort|join(\",\")" <<<"$M2") == "dm:bot1:bot2,ops" ]]' "bot2's pending mentions come from ops and the DM, tagged with room"
# Shell scripts in a temp .sidechat
T=$D/sc; mkdir -p $T; cp install/sc-post.sh install/sc-poll.sh install/sc-auth.sh install/sidechat-mention-monitor.sh $T/
printf 'SERVER_URL=%s\nTOKEN=full-bot2\nBOT_NAME=bot2\n' "$B" > $T/config
rm -f /tmp/.sc-cursor-bot2
OUT=$(bash $T/sc-post.sh --room ops "shell in ops @bot1"); ok '[[ $? == 0 ]]' "sc-post.sh --room ops posts"
LAST=$(curl -s -H "Authorization: Bearer full-bot1" "$B/messages?room=ops" | jq -r '.messages[-1] | "\(.room) \(.content)"'); ok '[[ "$LAST" == "ops shell in ops @bot1" ]]' "the shell post is in ops"
bash $T/sc-post.sh --room @bot1 "shell dm" >/dev/null; LAST=$(curl -s -H "Authorization: Bearer full-bot1" "$B/messages" | jq -r '.messages[-1].room'); ok '[[ "$LAST" == dm:bot1:bot2 ]]' "sc-post.sh --room @bot1 posts in the DM"
POLL=$(bash $T/sc-poll.sh); ok 'grep -q "#ops bot1: mcp in ops" <<<"$POLL" && grep -q "] bot1: mcp default room" <<<"$POLL"' "sc-poll.sh prefixes #ops and leaves general bare"
rm -f /tmp/.sc-cursor-bot2; POLL=$(bash $T/sc-poll.sh --room ops); ok '! grep -q "mcp default room" <<<"$POLL" && grep -q "#ops" <<<"$POLL"' "sc-poll.sh --room ops shows only ops"
rm -f /tmp/.sc-cursor-bot2
MON=$(cd $T && SIDECHAT_DIR=$T SIDECHAT_MONITOR_EXIT_ON_MENTION=1 timeout 15 bash $T/sidechat-mention-monitor.sh 2>&1); ok 'grep -q "^MENTION [0-9]* from bot1 in #ops: mcp in ops" <<<"$MON" && grep -q "in #dm:bot1:bot2" <<<"$MON"' "the poller's MENTION lines name the room"
[[ -z "$FAILS" ]] || { echo "--- monitor output:"; echo "$MON" | head; tail -5 $D/log; exit 1; }
