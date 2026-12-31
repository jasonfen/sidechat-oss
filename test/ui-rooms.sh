#!/bin/bash
# Browser test of the chat page's rooms UI against a throwaway server.
# Needs Playwright with Chromium, kept outside the repo:
#   mkdir -p $PW_DIR && cd $PW_DIR && bun add playwright@1 &&
#   PLAYWRIGHT_BROWSERS_PATH=$PW_DIR/browsers bunx playwright install chromium-headless-shell
# Set PW_LIBS to a folder of unpacked shared libraries if Chromium can't find
# system ones (ldd shows which are missing).
# Usage: PW_DIR=/path/to/pw bash test/ui-rooms.sh
set -e
: "${PW_DIR:?set PW_DIR to the Playwright install}"
REPO=$(cd "$(dirname "$0")/.." && pwd)
D=$(mktemp -d); trap 'kill $SPID 2>/dev/null; rm -rf "$D"' EXIT
P=$((20000 + RANDOM)); export UI_BASE=http://127.0.0.1:$P
E="DB_PATH=$D/db FILES_DIR=$D/f PORT=$P SSH_PORT=$((20000 + RANDOM)) ADMIN_USER=boss SHUTDOWN_NOTICE_SECONDS=0"
boot(){ (cd "$REPO" && exec env $E ${SIDECHAT_SERVER_CMD:-bun server.ts} > "$D/log" 2>&1) & SPID=$!; for i in $(seq 60); do curl -s -m1 -o /dev/null "$UI_BASE/health" && return; sleep 0.2; done; echo "server did not start"; cat "$D/log"; exit 1; }
boot; kill $SPID; wait $SPID 2>/dev/null || true
python3 - "$D/db" <<'PY'
import sqlite3,sys
d=sqlite3.connect(sys.argv[1]); n='2026-12-28T00:00:00Z'; far='2099-01-01T00:00:00Z'
d.execute("INSERT INTO clients (name,public_key,fingerprint,status,registered_at) VALUES ('bot1','pk1','fp1','active',?)",(n,))
d.execute("INSERT INTO sessions (token,fingerprint,expires_at,created_at) VALUES ('tok-bot1','fp1',?,?)",(far,n))
for u,r in (('obs','observer'),('boss','admin')):
    d.execute("INSERT INTO observers (username,password_hash,created_at,role) VALUES (?,?,?,?)",(u,'x',n,r))
    d.execute("INSERT INTO observer_sessions (token,observer_id,created_at,expires_at) VALUES (?,(SELECT id FROM observers WHERE username=?),?,?)",('tok-'+u,u,n,far))
d.execute("DELETE FROM room_members"); d.execute("DELETE FROM rooms"); d.execute("DELETE FROM settings WHERE key IN ('migration_markers.rooms_v2_9_0','migration_markers.token_hash_v4_6_0')")  # raw tokens: the next boot hashes them
d.commit()
PY
boot
LD_LIBRARY_PATH=${PW_LIBS:-} PLAYWRIGHT_BROWSERS_PATH=$PW_DIR/browsers NODE_PATH=$PW_DIR/node_modules timeout 120 node "$REPO/test/ui-rooms.mjs"
