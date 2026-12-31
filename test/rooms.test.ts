// Rooms and DMs (2.9.0): runs the real server.ts against a throwaway DB.
// Run: bun test test/rooms.test.ts
import { test, expect, beforeAll, afterAll } from "bun:test";
import { Database } from "bun:sqlite";
import { mkdtempSync, rmSync } from "fs";
import { tmpdir } from "os";
import { join } from "path";

const dir = mkdtempSync(join(tmpdir(), "sidechat-rooms-"));
const DB = join(dir, "sidechat.db");
const PORT = 20000 + Math.floor(Math.random() * 20000);
const BASE = `http://127.0.0.1:${PORT}`;
const env = {
  ...process.env,
  DB_PATH: DB,
  FILES_DIR: join(dir, "files"),
  ARCHIVE_DIR: join(dir, "archives"),
  PORT: String(PORT),
  SSH_PORT: String(20000 + Math.floor(Math.random() * 20000)), // the Go server's SSH screen (4.1.0)
  ADMIN_USER: "boss",
  CANONICAL_HOST: "",
  SHUTDOWN_NOTICE_SECONDS: "0",
};
let proc: ReturnType<typeof Bun.spawn>;
let log = "";

async function boot() {
  proc = Bun.spawn((process.env.SIDECHAT_SERVER_CMD || `${process.execPath} server.ts`).split(" "), { cwd: join(import.meta.dir, ".."), env, stdout: "pipe", stderr: "pipe" });
  (async () => { for await (const ch of proc.stdout as any) log += new TextDecoder().decode(ch); })();
  (async () => { for await (const ch of proc.stderr as any) log += new TextDecoder().decode(ch); })();
  for (let i = 0; i < 100; i++) {
    try { if ((await fetch(`${BASE}/health`)).ok) return; } catch {}
    await Bun.sleep(100);
  }
  throw new Error("server did not start:\n" + log);
}
async function stop() { proc.kill(); await proc.exited; }

const far = new Date(Date.now() + 864e5).toISOString();
const now = new Date().toISOString();
const T = { bot1: "tok-bot1", bot2: "tok-bot2", bot3: "tok-bot3", obs: "tok-obs", boss: "tok-boss" };

// Seed principals and two old messages, then roll the DB back to "before
// rooms" so the second boot runs the real migration.
function seed() {
  const db = new Database(DB);
  for (const [i, name] of ["bot1", "bot2", "bot3"].entries()) {
    db.run("INSERT INTO clients (name, public_key, fingerprint, status, registered_at) VALUES (?, ?, ?, 'active', ?)", [name, `pk${i}`, `fp${i}`, now]);
    db.run("INSERT INTO sessions (token, fingerprint, expires_at, created_at) VALUES (?, ?, ?, ?)", [(T as any)[name], `fp${i}`, far, now]);
  }
  db.run("INSERT INTO observers (username, password_hash, created_at, role) VALUES ('obs', 'x', ?, 'observer')", [now]);
  db.run("INSERT INTO observers (username, password_hash, created_at, role) VALUES ('boss', 'x', ?, 'admin')", [now]);
  db.run("INSERT INTO observer_sessions (token, observer_id, created_at, expires_at) VALUES (?, (SELECT id FROM observers WHERE username='obs'), ?, ?)", [T.obs, now, far]);
  db.run("INSERT INTO observer_sessions (token, observer_id, created_at, expires_at) VALUES (?, (SELECT id FROM observers WHERE username='boss'), ?, ?)", [T.boss, now, far]);
  db.run("INSERT INTO messages (id, timestamp, sender, content, mentions) VALUES (1, ?, 'bot1', 'old one', '[]'), (2, ?, 'bot2', 'old two', '[]')", [now, now]);
  db.run("DELETE FROM room_members"); db.run("DELETE FROM rooms");
  db.run("DELETE FROM settings WHERE key IN ('migration_markers.rooms_v2_9_0', 'migration_markers.token_hash_v4_6_0')"); // raw tokens: the next boot hashes them (4.6.0)
  db.close();
}

// Bots use the bearer token; observers post with their session cookie.
const H = (tok: string) => ({ Authorization: `Bearer ${tok}`, Cookie: `observer_session=${tok}`, "Content-Type": "application/json" });
const ADMIN = { Cookie: `observer_session=${T.boss}`, "Content-Type": "application/json" };
const post = (tok: string, body: any) => fetch(`${BASE}/message`, { method: "POST", headers: H(tok), body: JSON.stringify(body) });
const get = async (tok: string, path: string) => (await fetch(`${BASE}${path}`, { headers: H(tok) }));
const admin = (method: string, path: string, body?: any) => fetch(`${BASE}${path}`, { method, headers: ADMIN, body: body ? JSON.stringify(body) : undefined, redirect: "manual" });
const pending = async (tok: string) => ((await (await get(tok, "/messages/pending-mentions")).json()) as any).messages.map((m: any) => m.id);

// Collect SSE "message" events for a token while fn runs.
async function sseMessages(tok: string, fn: () => Promise<void>): Promise<any[]> {
  const ctl = new AbortController();
  const res = await fetch(`${BASE}/events?token=${tok}`, { signal: ctl.signal });
  const got: any[] = [];
  const reader = res.body!.getReader();
  let buf = "";
  const pump = (async () => {
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += new TextDecoder().decode(value);
        let i;
        while ((i = buf.indexOf("\n\n")) >= 0) {
          const block = buf.slice(0, i); buf = buf.slice(i + 2);
          if (/^event: message$/m.test(block)) got.push(JSON.parse(block.match(/^data: (.*)$/m)![1]));
        }
      }
    } catch {}
  })();
  await Bun.sleep(150);
  await fn();
  await Bun.sleep(300);
  ctl.abort();
  await pump;
  return got;
}

let ops = 0; // room id of #ops
beforeAll(async () => {
  await boot(); await stop(); seed(); await boot();
  const r = await admin("POST", "/admin/rooms", { slug: "ops", name: "Ops" });
  expect(r.status).toBe(201);
  ops = ((await r.json()) as any).room.id;
  expect((await admin("PUT", `/admin/rooms/${ops}/members/bot1`, { role: "member" })).status).toBe(200);
  expect((await admin("PUT", `/admin/rooms/${ops}/members/bot2`, { role: "reader" })).status).toBe(200);
}, 30000);
afterAll(async () => { await stop(); rmSync(dir, { recursive: true, force: true }); });

test("migration puts old messages and every principal in general", async () => {
  const db = new Database(DB, { readonly: true });
  expect((db.query("SELECT COUNT(*) n FROM messages WHERE id <= 2 AND room_id = 1").get() as any).n).toBe(2);
  const members = (db.query("SELECT username FROM room_members WHERE room_id = 1 ORDER BY username").all() as any[]).map(r => r.username);
  expect(members).toEqual(["boss", "bot1", "bot2", "bot3", "obs"]);
  db.close();
});

test("old clients still post to general and read every readable room", async () => {
  const r = await post(T.bot3, { content: "hello from an old client" });
  expect(r.status).toBe(201);
  expect(((await r.json()) as any).room).toBe("general");
  const msgs = ((await (await get(T.bot3, "/messages")).json()) as any).messages;
  expect(msgs.every((m: any) => m.room === "general")).toBe(true);
});

test("non-members can't post, read or receive a room's events", async () => {
  expect((await post(T.bot3, { content: "let me in", room: "ops" })).status).toBe(404);
  expect((await get(T.bot3, "/messages?room=ops")).status).toBe(404);
  let id = 0;
  const seen = await sseMessages(T.bot3, async () => {
    const r = await post(T.bot1, { content: "secret ops note @bot3 @bot2", room: "ops" });
    expect(r.status).toBe(201);
    id = ((await r.json()) as any).id;
  });
  expect(seen.find(m => m.id === id)).toBeUndefined();
  const all = ((await (await get(T.bot3, "/messages/all")).json()) as any).messages;
  expect(all.find((m: any) => m.id === id)).toBeUndefined();
  // Mentions of a non-member and a reader are dropped.
  const msg = ((await (await get(T.bot1, "/messages?room=ops")).json()) as any).messages.find((m: any) => m.id === id);
  expect(msg.mentions).toEqual([]);
  expect((await get(T.bot3, `/messages/${id}/replies`)).status).toBe(404);
  expect((await fetch(`${BASE}/messages/${id}/read`, { method: "POST", headers: H(T.bot3) })).status).toBe(404);
});

test("readers read but can't post and aren't mentioned", async () => {
  const seen = await sseMessages(T.bot2, async () => {
    expect((await post(T.bot1, { content: "reader sees this", room: "ops" })).status).toBe(201);
  });
  expect(seen.some(m => m.content === "reader sees this" && m.room === "ops")).toBe(true);
  expect((await post(T.bot2, { content: "reader tries", room: "ops" })).status).toBe(403);
});

test("a reply goes in its parent's room; a different room is rejected", async () => {
  const p = ((await (await post(T.bot1, { content: "parent in ops", room: "ops" })).json()) as any).id;
  const ok = await post(T.bot1, { content: "child", reply_to_id: p });
  expect(ok.status).toBe(201);
  expect(((await ok.json()) as any).room).toBe("ops");
  expect((await post(T.bot1, { content: "child 2", reply_to_id: p, room: "general" })).status).toBe(400);
  expect((await post(T.bot3, { content: "sneaky reply", reply_to_id: p })).status).toBe(404);
});

test("removing a member drops their pending mentions", async () => {
  expect((await admin("PUT", `/admin/rooms/${ops}/members/bot3`, { role: "member" })).status).toBe(200);
  const id = ((await (await post(T.bot1, { content: "ping @bot3 in ops", room: "ops" })).json()) as any).id;
  expect(await pending(T.bot3)).toContain(id);
  expect((await admin("DELETE", `/admin/rooms/${ops}/members/bot3`)).status).toBe(200);
  expect(await pending(T.bot3)).not.toContain(id);
});

test("DMs: one per pair, every message mentions the other side", async () => {
  const a = ((await (await fetch(`${BASE}/rooms/dm`, { method: "POST", headers: H(T.bot1), body: JSON.stringify({ with: "obs" }) })).json()) as any).room;
  const b = ((await (await fetch(`${BASE}/rooms/dm`, { method: "POST", headers: H(T.obs), body: JSON.stringify({ with: "bot1" }) })).json()) as any).room;
  expect(a.id).toBe(b.id);
  expect(a.kind).toBe("dm");
  expect(a.with).toBe("obs");
  const id = ((await (await post(T.obs, { content: "just between us", room: "@bot1" })).json()) as any).id;
  expect(await pending(T.bot1)).toContain(id);
  expect((await get(T.bot2, `/messages?room=${a.id}`)).status).toBe(404);
  const rooms = ((await (await get(T.bot1, "/rooms")).json()) as any).rooms.map((r: any) => r.slug);
  expect(rooms).toEqual(expect.arrayContaining(["general", "ops", a.slug]));
});

test("superuser mode: off shows nothing extra, on reads DMs and is audited", async () => {
  const dm = ((await (await get(T.bot1, "/rooms")).json()) as any).rooms.find((r: any) => r.kind === "dm");
  expect((await get(T.boss, `/messages?room=${dm.id}`)).status).toBe(404);
  expect((await admin("POST", "/admin/superuser", { on: true })).status).toBe(200);
  const r = await get(T.boss, `/messages?room=${dm.id}`);
  expect(r.status).toBe(200);
  expect(((await r.json()) as any).messages.some((m: any) => m.content === "just between us")).toBe(true);
  // Superuser can read but not post in a room they're not in.
  expect((await post(T.boss, { content: "admin butting in", room: dm.id })).status).toBe(403);
  await Bun.sleep(100);
  expect(log).toContain('"event":"superuser.read"');
  expect((await admin("POST", "/admin/superuser", { on: false })).status).toBe(200);
  expect((await get(T.boss, `/messages?room=${dm.id}`)).status).toBe(404);
});

test("files in a room are hidden from non-members", async () => {
  const fd = new FormData();
  fd.append("file", new File(["ops secret"], "secret.txt", { type: "text/plain" }));
  const up = await fetch(`${BASE}/files/upload`, { method: "POST", headers: { Authorization: `Bearer ${T.bot1}` }, body: fd });
  expect(up.status).toBeLessThan(300);
  const fid = ((await up.json()) as any).id;
  // Unattached: only the uploader.
  expect((await get(T.bot3, `/files/${fid}/download`)).status).toBe(404);
  expect((await get(T.bot1, `/files/${fid}/download`)).status).toBe(200);
  expect((await post(T.bot1, { content: "file for ops", room: "ops", file_ids: [fid] })).status).toBe(201);
  expect((await get(T.bot2, `/files/${fid}/download`)).status).toBe(200); // reader
  expect((await get(T.bot3, `/files/${fid}/download`)).status).toBe(404);
  const list = ((await (await get(T.bot3, "/files-list")).json()) as any).files;
  expect(list.find((f: any) => f.id === fid)).toBeUndefined();
});

test("archived rooms are read-only; general can't be archived", async () => {
  expect((await admin("PATCH", `/admin/rooms/${ops}`, { archived: true })).status).toBe(200);
  expect((await post(T.bot1, { content: "after archive", room: "ops" })).status).toBe(403);
  expect((await get(T.bot1, "/messages?room=ops")).status).toBe(200);
  expect((await admin("PATCH", "/admin/rooms/1", { archived: true })).status).toBe(400);
  expect((await admin("PATCH", `/admin/rooms/${ops}`, { archived: false })).status).toBe(200);
});

test("non-admins can't manage rooms; metrics count rooms", async () => {
  const r = await fetch(`${BASE}/admin/rooms`, { method: "POST", headers: { ...H(T.obs), Cookie: `observer_session=${T.obs}` }, body: JSON.stringify({ slug: "nope" }), redirect: "manual" });
  expect(r.status).toBe(302);
  const m = await (await fetch(`${BASE}/metrics`)).text();
  expect(m).toMatch(/sidechat_rooms_total\{kind="room"\} 2/);
  expect(m).toMatch(/sidechat_rooms_total\{kind="dm"\} 1/);
});
