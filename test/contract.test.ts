// Black-box HTTP/SSE contract for the SideChat server, so a port (Go) can be
// checked against what today's Bun server does. Talks to a subprocess only:
// no imports from server.ts, no DB reads. Accounts are made through the API
// (env-seeded admin, POST /admin/observers, bot /register + approve).
// Rooms, DMs and superuser mode are covered by test/rooms.test.ts.
//
// Run: bun test test/contract.test.ts
// Another server: SIDECHAT_SERVER_CMD="./sidechat-go" bun test test/contract.test.ts
// (split on spaces, run from the repo root, same env vars as server.ts).
//
// `// NOTE:` marks behaviour pinned as-is that looks like a bug.
import { test, expect, describe, beforeAll, afterAll } from "bun:test";
import { mkdtempSync, mkdirSync, rmSync, readFileSync, readdirSync, existsSync } from "fs";
import { tmpdir, networkInterfaces } from "os";
import { join } from "path";
import { createHash, createHmac } from "crypto";

const ROOT = join(import.meta.dir, "..");
// Default is `bun server.ts`, using the bun running this test so it needn't be on PATH.
const CMD = process.env.SIDECHAT_SERVER_CMD ? process.env.SIDECHAT_SERVER_CMD.split(" ") : [process.execPath, "server.ts"];
const dir = mkdtempSync(join(tmpdir(), "sidechat-contract-"));
const ADMIN_PW = "boss-password-1";
const NONCE_TTL = 2; // seconds; short so the expiry case is quick

// --- server process ---

type Server = { base: string; stop: () => Promise<void>; log: () => string };
async function startServer(name: string, extra: Record<string, string> = {}): Promise<Server> {
  const d = join(dir, name);
  const port = 20000 + Math.floor(Math.random() * 20000);
  const env: Record<string, string | undefined> = {
    ...process.env,
    DB_PATH: join(d, "sidechat.db"), FILES_DIR: join(d, "files"), ARCHIVE_DIR: join(d, "archives"),
    PORT: String(port), ADMIN_USER: "boss",
    SSH_PORT: String(20000 + Math.floor(Math.random() * 20000)), // the Go server's SSH screen (4.1.0)
    ADMIN_PASSWORD_HASH: await Bun.password.hash(ADMIN_PW, { algorithm: "bcrypt", cost: 4 }),
    CANONICAL_HOST: "", PUBLIC_URL: "http://sidechat.test", METRICS_TOKEN: "", LOG_VERBOSE: "",
    NONCE_TTL_SECONDS: String(NONCE_TTL), SHUTDOWN_NOTICE_SECONDS: "0",
    ...extra,
  };
  delete env.INSTALL_DIR; // default: <repo>/install
  mkdirSync(d, { recursive: true });
  let log = "";
  const proc = Bun.spawn(CMD, { cwd: ROOT, env, stdout: "pipe", stderr: "pipe" });
  (async () => { for await (const ch of proc.stdout as any) log += new TextDecoder().decode(ch); })();
  (async () => { for await (const ch of proc.stderr as any) log += new TextDecoder().decode(ch); })();
  const base = `http://127.0.0.1:${port}`;
  for (let i = 0; i < 100; i++) {
    try { if ((await fetch(`${base}/health`)).ok) return { base, stop: async () => { proc.kill(); await proc.exited; }, log: () => log }; } catch {}
    await Bun.sleep(100);
  }
  proc.kill();
  throw new Error("server did not start:\n" + log);
}

let S: Server;
let BASE = "";

// --- helpers ---

// The auth rate limit is keyed on X-Forwarded-For, so each auth call gets its
// own address unless a test is about the limit itself.
let ipN = 0;
const freshIp = () => `10.77.${Math.floor(ipN / 250)}.${(ipN++ % 250) + 1}`;

const JSONH = { "Content-Type": "application/json" };
const bearer = (tok: string) => ({ Authorization: `Bearer ${tok}`, ...JSONH });
const cookie = (tok: string) => ({ Cookie: `observer_session=${tok}`, ...JSONH });
function call(method: string, path: string, headers: Record<string, string> = {}, body?: any): Promise<Response> {
  return fetch(`${BASE}${path}`, {
    method, headers, redirect: "manual",
    body: body === undefined ? undefined : typeof body === "string" || body instanceof FormData ? body : JSON.stringify(body),
  });
}
const json = async (r: Response) => (await r.json()) as any;
const keys = (o: any) => Object.keys(o).sort();
function cookiesOf(r: Response): Record<string, string> {
  const out: Record<string, string> = {};
  for (const sc of r.headers.getSetCookie()) {
    const kv = sc.split(";")[0];
    const i = kv.indexOf("=");
    out[kv.slice(0, i)] = kv.slice(i + 1);
  }
  return out;
}
const setCookieLine = (r: Response, name: string) => r.headers.getSetCookie().find(s => s.startsWith(name + "="));
async function waitFor<T>(fn: () => T | Promise<T>, ms = 3000): Promise<NonNullable<T>> {
  const end = Date.now() + ms;
  for (;;) {
    const v = await fn();
    if (v) return v as NonNullable<T>;
    if (Date.now() > end) throw new Error("timed out waiting");
    await Bun.sleep(25);
  }
}

// GET the login page for its CSRF cookie, then POST the form the way the page does.
async function login(kind: "watch" | "admin", username: string, password: string, ip = freshIp(), extra: Record<string, string> = {}) {
  const page = await fetch(`${BASE}/${kind}/login`, { headers: { "X-Forwarded-For": ip, ...extra }, redirect: "manual" });
  const csrf = cookiesOf(page).csrf_token;
  return call("POST", `/${kind}/login`, { ...JSONH, Cookie: `csrf_token=${csrf}`, "X-CSRF-Token": csrf, "X-Forwarded-For": ip, ...extra }, { username, password });
}
async function session(kind: "watch" | "admin", username: string, password: string): Promise<string> {
  const r = await login(kind, username, password);
  expect(r.status).toBe(200);
  return cookiesOf(r).observer_session;
}

let ADMIN = ""; // boss's admin session token
const admin = (method: string, path: string, body?: any) => call(method, path, cookie(ADMIN), body);

async function createUser(username: string, extra: Record<string, any> = {}) {
  const pw = `${username}-password`;
  const r = await admin("POST", "/admin/observers", { username, password: pw, confirm_password: pw, ...extra });
  expect(r.status).toBe(201);
  const body = await json(r);
  return { id: body.id as number, username, pw, token: await session("watch", username, pw), created: body };
}

// --- bots ---

type Bot = { name: string; pub: string; fp: string; sign: (nonce: string, ns?: string) => Promise<string>; token: string };
const sshString = (b: Uint8Array) => { const len = Buffer.alloc(4); len.writeUInt32BE(b.length); return Buffer.concat([len, Buffer.from(b)]); };

// A key file made by ssh-keygen, signing with `ssh-keygen -Y sign` (SSHSIG), as sc-auth.sh does.
function sshKeyBot(name: string): Bot {
  const key = join(dir, `key-${name}`);
  Bun.spawnSync(["ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", name, "-f", key]);
  const pub = readFileSync(`${key}.pub`, "utf8").trim();
  const raw = Buffer.from(pub.split(" ")[1], "base64").subarray(-32);
  return {
    name, pub, token: "",
    fp: createHash("sha256").update(raw).digest("hex"),
    sign: async (nonce, ns = "sidechat") => {
      const r = Bun.spawnSync(["ssh-keygen", "-Y", "sign", "-f", key, "-n", ns], { stdin: new TextEncoder().encode(nonce) });
      return r.stdout.toString().split("\n").filter(l => l && !l.startsWith("-----")).join("");
    },
  };
}

// A WebCrypto key, signing the nonce bytes directly (raw 64-byte Ed25519).
async function rawKeyBot(name: string): Promise<Bot> {
  const kp = (await crypto.subtle.generateKey({ name: "Ed25519" } as any, true, ["sign", "verify"])) as CryptoKeyPair;
  const raw = new Uint8Array(await crypto.subtle.exportKey("raw", kp.publicKey));
  const blob = Buffer.concat([sshString(new TextEncoder().encode("ssh-ed25519")), sshString(raw)]);
  return {
    name, token: "",
    pub: `ssh-ed25519 ${blob.toString("base64")} ${name}`,
    fp: createHash("sha256").update(raw).digest("hex"),
    sign: async (nonce) => Buffer.from(await crypto.subtle.sign("Ed25519" as any, kp.privateKey, new TextEncoder().encode(nonce))).toString("base64"),
  };
}

const register = (b: Bot) => call("POST", "/register", { ...JSONH, "X-Forwarded-For": freshIp() }, { name: b.name, public_key: b.pub });
const challenge = (fp: string, ip = freshIp()) => call("GET", `/auth/challenge?fingerprint=${fp}`, { "X-Forwarded-For": ip });
async function nonceFor(b: Bot): Promise<string> {
  const r = await challenge(b.fp);
  expect(r.status).toBe(200);
  return (await json(r)).nonce;
}
const tokenReq = (b: Bot, nonce: string, signature: string, query = "", headers: Record<string, string> = {}) =>
  call("POST", `/auth/token${query}`, { ...JSONH, "X-Forwarded-For": freshIp(), ...headers }, { fingerprint: b.fp, nonce, signature });
async function mint(b: Bot, scope?: "mcp"): Promise<string> {
  const nonce = await nonceFor(b);
  const r = await tokenReq(b, nonce, await b.sign(nonce), scope ? `?scope=${scope}` : "");
  expect(r.status).toBe(200);
  return (await json(r)).token;
}
async function enroll(b: Bot): Promise<Bot> {
  expect((await register(b)).status).toBe(201);
  expect((await admin("POST", `/admin/clients/${b.fp}/approve`)).status).toBe(200);
  b.token = await mint(b);
  return b;
}

const post = async (tok: string, body: any, as: "bot" | "user" = "bot") => call("POST", "/message", as === "bot" ? bearer(tok) : cookie(tok), body);
async function postOk(tok: string, body: any, as: "bot" | "user" = "bot") {
  const r = await post(tok, body, as);
  expect(r.status).toBe(201);
  return json(r);
}
const messages = async (tok: string, q = "") => (await json(await call("GET", `/messages${q}`, bearer(tok)))).messages as any[];
const msgById = async (tok: string, id: number) => (await messages(tok, "?lookback_hours=1")).find(m => m.id === id);
const pendingIds = async (tok: string) => ((await json(await call("GET", "/messages/pending-mentions", bearer(tok)))).messages as any[]).map(m => m.id);

// --- SSE ---

type Ev = { event: string; data: any };
async function sse(path: string, headers: Record<string, string> = {}) {
  const ctl = new AbortController();
  const res = await fetch(`${BASE}${path}`, { headers, signal: ctl.signal });
  const events: Ev[] = [];
  let pump: Promise<void> = Promise.resolve();
  if (res.ok && res.body) {
    const reader = res.body.getReader();
    const dec = new TextDecoder();
    let buf = "";
    pump = (async () => {
      try {
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += dec.decode(value, { stream: true });
          let i;
          while ((i = buf.indexOf("\n\n")) >= 0) {
            const block = buf.slice(0, i); buf = buf.slice(i + 2);
            const data = block.match(/^data: ?(.*)$/m)?.[1] ?? "";
            let parsed: any = data;
            try { parsed = JSON.parse(data); } catch {}
            events.push({ event: block.match(/^event: ?(.*)$/m)?.[1] ?? "message", data: parsed });
          }
        }
      } catch {}
    })();
  }
  return {
    res, events,
    wait: (pred: (e: Ev) => boolean, ms = 3000) => waitFor(() => events.find(pred), ms),
    close: async () => { ctl.abort(); await pump; },
  };
}

// --- shared principals ---

let botA: Bot, botB: Bot;       // SSHSIG-signed and raw-signed bots
let alice: Awaited<ReturnType<typeof createUser>>;
let quiet: Awaited<ReturnType<typeof createUser>>; // can_post false

beforeAll(async () => {
  S = await startServer("main");
  BASE = S.base;
  ADMIN = await session("admin", "boss", ADMIN_PW);
  botA = await enroll(sshKeyBot("botA"));
  botB = await enroll(await rawKeyBot("botB"));
  alice = await createUser("alice");
  quiet = await createUser("quiet", { can_post: false });
}, 30000);
afterAll(async () => { await S?.stop(); rmSync(dir, { recursive: true, force: true }); });

// ============================================================ bot auth

describe("bot auth", () => {
  test("register validates name and key", async () => {
    const b = sshKeyBot("val");
    const reg = (body: any) => call("POST", "/register", JSONH, body);
    for (const name of ["", "has space", "x".repeat(65), "semi;colon"]) {
      expect((await reg({ name, public_key: b.pub })).status).toBe(400);
    }
    expect((await reg({ name: "val", public_key: "ssh-rsa AAAAB3NzaC1yc2E val" })).status).toBe(400);
    const bad = await reg({ name: "val", public_key: "ssh-ed25519 AAAA val" });
    expect(bad.status).toBe(400);
    expect(keys(await json(bad))).toEqual(["error"]);
  });

  test("register → pending → approve → challenge → token (SSHSIG)", async () => {
    const b = sshKeyBot("lifecycle.bot_1");
    const r = await register(b);
    expect(r.status).toBe(201);
    const body = await json(r);
    expect(keys(body)).toEqual(["fingerprint", "message", "status"]);
    expect(body.status).toBe("pending");
    expect(body.fingerprint).toBe(b.fp); // sha256(raw 32-byte key), hex
    expect(body.fingerprint).toMatch(/^[0-9a-f]{64}$/);

    // Registering again while pending: 200, no message.
    const again = await register(b);
    expect(again.status).toBe(200);
    expect(await json(again)).toEqual({ status: "pending", fingerprint: b.fp });

    // Pending bots can't get a challenge.
    const ch = await challenge(b.fp);
    expect(ch.status).toBe(403);
    expect(await json(ch)).toEqual({ error: "Client not approved" });

    const data = await json(await admin("GET", "/admin/data"));
    const row = data.clients.pending.find((c: any) => c.fingerprint === b.fp);
    expect(keys(row)).toEqual(["approved_at", "auto_mention_replies_to_me", "can_post", "fingerprint", "id", "last_ip", "last_known_version",
      "last_seen", "name", "registered_at", "source_ip", "status", "webhook_url"]);

    const ap = await admin("POST", `/admin/clients/${b.fp}/approve`);
    expect(ap.status).toBe(200);
    expect(await json(ap)).toEqual({ status: "approved" });
    expect((await register(b)).status).toBe(409); // active: "Already registered"

    const chOk = await challenge(b.fp);
    expect(chOk.status).toBe(200);
    const cb = await json(chOk);
    expect(keys(cb)).toEqual(["expires_in", "nonce"]);
    expect(cb.nonce).toMatch(/^[0-9a-f]{64}$/);
    expect(cb.expires_in).toBe(NONCE_TTL);

    const t = await tokenReq(b, cb.nonce, await b.sign(cb.nonce), "", { "X-SideChat-Client-Version": "9.9.9" });
    expect(t.status).toBe(200);
    const tb = await json(t);
    expect(keys(tb)).toEqual(["expires_at", "scope", "token"]);
    expect(tb.scope).toBe("full");
    expect(tb.token).toMatch(/^[0-9a-f]{64}$/);
    const ttl = Date.parse(tb.expires_at) - Date.now();
    expect(ttl).toBeGreaterThan(23.9 * 3600e3); // SESSION_TTL_HOURS default 24
    expect(ttl).toBeLessThan(24.1 * 3600e3);
    expect((await call("GET", "/messages", bearer(tb.token))).status).toBe(200);

    // The version header lands on the bot's admin record; a new bot joins general.
    const after = await json(await admin("GET", "/admin/data"));
    expect(after.clients.active.find((c: any) => c.fingerprint === b.fp).last_known_version).toBe("9.9.9");
    expect((await json(await call("GET", "/users?room=general", bearer(tb.token)))).users).toContain("lifecycle.bot_1");
  });

  test("raw Ed25519 signatures are accepted too", async () => {
    expect(botB.token).toMatch(/^[0-9a-f]{64}$/);
    expect((await call("GET", "/messages", bearer(botB.token))).status).toBe(200);
  });

  test("wrong key, reused nonce, expired nonce, unknown fingerprint", async () => {
    const other = sshKeyBot("intruder");
    let nonce = await nonceFor(botA);
    const wrong = await tokenReq(botA, nonce, await other.sign(nonce));
    expect(wrong.status).toBe(401);
    expect(await json(wrong)).toEqual({ error: "Signature verification failed" });
    expect((await tokenReq(botA, nonce, "not base64 at all")).status).toBe(401);

    // A failed signature doesn't burn the nonce; a successful one does.
    const ok = await tokenReq(botA, nonce, await botA.sign(nonce));
    expect(ok.status).toBe(200);
    const reused = await tokenReq(botA, nonce, await botA.sign(nonce));
    expect(reused.status).toBe(401);
    expect(await json(reused)).toEqual({ error: "Invalid or expired nonce" });

    // A nonce is bound to the fingerprint it was issued for.
    nonce = await nonceFor(botB);
    expect((await tokenReq(botA, nonce, await botA.sign(nonce))).status).toBe(401);

    nonce = await nonceFor(botA);
    await Bun.sleep(NONCE_TTL * 1000 + 200);
    const expired = await tokenReq(botA, nonce, await botA.sign(nonce));
    expect(expired.status).toBe(401);
    expect(await json(expired)).toEqual({ error: "Invalid or expired nonce" });

    const unknown = await challenge("0".repeat(64));
    expect(unknown.status).toBe(404);
    expect(await json(unknown)).toEqual({ error: "Client not found" });
    expect((await call("GET", "/auth/challenge", { "X-Forwarded-For": freshIp() })).status).toBe(400);
    const notJson = await call("POST", "/auth/token", { "Content-Type": "text/plain", "X-Forwarded-For": freshIp() }, "x");
    expect(notJson.status).toBe(415);
    const badJson = await call("POST", "/auth/token", { ...JSONH, "X-Forwarded-For": freshIp() }, "{");
    expect(badJson.status).toBe(400);
  }, 15000);

  test("SSHSIG signatures must use the sidechat namespace", async () => {
    const nonce = await nonceFor(botA);
    const git = await tokenReq(botA, nonce, await botA.sign(nonce, "git"));
    expect(git.status).toBe(401);
    expect(await json(git)).toEqual({ error: "Signature verification failed" });
    expect((await tokenReq(botA, nonce, await botA.sign(nonce))).status).toBe(200);
  });

  test("revoked bots lose their tokens and can't re-auth or re-register", async () => {
    const b = await enroll(sshKeyBot("doomed"));
    const nonce = await nonceFor(b); // fetched before the revoke
    const rv = await admin("POST", `/admin/clients/${b.fp}/revoke`);
    expect(rv.status).toBe(200);
    expect(await json(rv)).toEqual({ status: "revoked" });
    const gone = await call("GET", "/messages/pending-mentions", bearer(b.token));
    expect(gone.status).toBe(401);
    expect(await json(gone)).toEqual({ error: "Invalid or expired session" });
    expect((await call("GET", "/messages", bearer(b.token))).status).toBe(401);
    expect((await post(b.token, { content: "still here?" })).status).toBe(401);
    const tk = await tokenReq(b, nonce, await b.sign(nonce));
    expect(tk.status).toBe(403);
    expect(await json(tk)).toEqual({ error: "Client not approved" });
    expect((await challenge(b.fp)).status).toBe(403);
    expect((await json(await admin("GET", "/admin/data"))).clients.revoked.some((c: any) => c.fingerprint === b.fp)).toBe(true);

    // Revocation is monotone: the key can't come back, only a new one.
    const re = await call("POST", "/register", JSONH, { name: "doomed-again", public_key: b.pub });
    expect(re.status).toBe(403);
    expect(await json(re)).toEqual({ error: "This key was revoked. Register with a new key." });
    expect((await json(await admin("GET", "/admin/data"))).clients.revoked.find((c: any) => c.fingerprint === b.fp).name).toBe("doomed");
  });

  test("reject deletes a pending bot; lifecycle calls on unknown fingerprints are 404", async () => {
    const b = sshKeyBot("rejected");
    expect((await register(b)).status).toBe(201);
    const rj = await admin("POST", `/admin/clients/${b.fp}/reject`);
    expect(await json(rj)).toEqual({ status: "rejected" });
    expect((await challenge(b.fp)).status).toBe(404);
    for (const act of ["approve", "reject", "revoke", "clear-webhook"]) {
      expect((await admin("POST", `/admin/clients/${"f".repeat(64)}/${act}`)).status).toBe(404);
    }
    // Approving a bot that isn't pending is refused.
    expect((await admin("POST", `/admin/clients/${botA.fp}/approve`)).status).toBe(409);
    expect((await admin("POST", `/admin/clients/${"f".repeat(64)}/reply-mention`)).status).toBe(404);
  });

  test("register with a non-JSON body", async () => {
    expect((await call("POST", "/register", JSONH, "{nope")).status).toBe(400);
    // Bodies are capped at 1 MiB, before anything is parsed.
    const big = JSON.stringify({ name: "x", public_key: "a".repeat(1100 * 1024) });
    expect((await call("POST", "/register", JSONH, big)).status).toBe(400);
  });

  test("mcp-scope tokens: shape, allowed and refused endpoints", async () => {
    const nonce = await nonceFor(botA);
    const r = await tokenReq(botA, nonce, await botA.sign(nonce), "?scope=mcp");
    const body = await json(r);
    expect(keys(body)).toEqual(["cap_at", "expires_at", "scope", "token"]);
    expect(body.scope).toBe("mcp");
    expect(Date.parse(body.expires_at) - Date.now()).toBeGreaterThan(719 * 3600e3); // 720h default
    expect(Date.parse(body.cap_at) - Date.now()).toBeGreaterThan(4319 * 3600e3);   // 4320h default
    const H = bearer(body.token);

    const posted = await call("POST", "/message", H, { content: "from an mcp token @botB" });
    expect(posted.status).toBe(201);
    const id = (await json(posted)).id;
    const allowed: Array<[string, string, any?]> = [
      ["GET", "/messages"], ["GET", "/messages/pending-mentions"], ["POST", `/messages/${id}/read`],
      ["POST", `/messages/${id}/engaged`], ["POST", `/messages/${id}/delivered`], ["GET", "/users"], ["GET", "/rooms"],
      ["POST", "/rooms/dm", { with: "alice" }], ["GET", "/version"], ["GET", "/health"],
    ];
    for (const [m, p, b] of allowed) expect([m, p, (await call(m, p, H, b)).status]).toEqual([m, p, 200]);
    const hb = await call("POST", "/bots/heartbeat", H, { last_poll_ms: Date.now() });
    expect(keys(await json(hb))).toEqual(["cap_at", "expires_at", "status"]);
    const ev = await sse("/events", { Authorization: `Bearer ${body.token}` });
    expect(ev.res.status).toBe(200);
    await ev.close();

    const refused: Array<[string, string, any?]> = [
      ["GET", "/messages/all"], ["GET", `/messages/${id}/replies`], ["GET", "/dates"], ["GET", "/files-list"],
      ["GET", "/files/storage"], ["POST", "/files/create", { filename: "a.txt", content: "x", mime_type: "text/plain" }],
      ["GET", "/webhook"], ["POST", "/webhook", { url: "http://100.64.0.1/" }], ["DELETE", "/webhook"],
    ];
    for (const [m, p, b] of refused) {
      const res = await call(m, p, H, b);
      expect([m, p, res.status]).toEqual([m, p, 403]);
      expect(await json(res)).toEqual({ error: "Token scope does not permit this endpoint" });
    }
    // Admin routes only look at the cookie, so a bearer of any scope is just
    // unauthenticated there: a redirect, not 403.
    const adm = await call("GET", "/admin/data", H);
    expect(adm.status).toBe(302);
    expect(adm.headers.get("location")).toBe("/admin/login");
  });

  test("bearer token is also accepted as ?token=", async () => {
    expect((await call("GET", `/messages?token=${botA.token}`)).status).toBe(200);
    expect((await call("GET", `/messages/pending-mentions?token=${botA.token}`)).status).toBe(200);
    expect((await call("GET", "/messages", { Authorization: "Bearer nope" })).status).toBe(401);
    expect((await call("GET", "/messages")).status).toBe(401);
    expect(await json(await call("GET", "/messages"))).toEqual({ error: "Unauthorized" });
  });
});

// ============================================================ user / admin sessions

describe("user and admin sessions", () => {
  test("watch login: CSRF, bad password, unknown user, success cookie", async () => {
    const page = await fetch(`${BASE}/watch/login`, { redirect: "manual" });
    expect(page.status).toBe(200);
    expect(page.headers.get("content-type")).toMatch(/^text\/html/);
    const csrfLine = setCookieLine(page, "csrf_token")!;
    expect(csrfLine).toMatch(/^csrf_token=[0-9a-f]{64}; Max-Age=14400; Path=\/; HttpOnly; SameSite=Lax$/);
    const csrf = cookiesOf(page).csrf_token;
    expect(await page.text()).toContain(`<meta name="csrf" content="${csrf}">`);

    const noCsrf = await call("POST", "/watch/login", { ...JSONH, "X-Forwarded-For": freshIp() }, { username: "alice", password: alice.pw });
    expect(noCsrf.status).toBe(403);
    expect(await json(noCsrf)).toEqual({ error: "CSRF verification failed" });
    const mismatch = await call("POST", "/watch/login", { ...JSONH, Cookie: `csrf_token=${csrf}`, "X-CSRF-Token": "f".repeat(64) }, { username: "alice", password: alice.pw });
    expect(mismatch.status).toBe(403);

    const [bad, unknown] = await Promise.all([login("watch", "alice", "wrong-password"), login("watch", "nobody", "whatever-pw")]);
    expect(bad.status).toBe(401);
    expect(await json(bad)).toEqual({ error: "Invalid credentials" });
    expect(unknown.status).toBe(401);
    expect(await json(unknown)).toEqual({ error: "Invalid credentials" });

    const ok = await login("watch", "alice", alice.pw);
    expect(ok.status).toBe(200);
    expect(await json(ok)).toEqual({ ok: true });
    expect(setCookieLine(ok, "observer_session")).toMatch(/^observer_session=[0-9a-f]{64}; Path=\/; HttpOnly; SameSite=Strict$/);
    // Behind a TLS proxy the cookies are Secure.
    const tls = await login("watch", "alice", alice.pw, freshIp(), { "X-Forwarded-Proto": "https" });
    expect(setCookieLine(tls, "observer_session")).toContain("; Secure");

    // A logged-in user visiting the login page is sent to the chat.
    const again = await call("GET", "/watch/login", { Cookie: `observer_session=${alice.token}` });
    expect(again.status).toBe(302);
    expect(again.headers.get("location")).toBe("/");
    const nonJson = await call("POST", "/watch/login", { "Content-Type": "text/plain", Cookie: `csrf_token=${csrf}`, "X-CSRF-Token": csrf, "X-Forwarded-For": freshIp() }, "x");
    expect(nonJson.status).toBe(415);
  });

  test("watch logout ends the session", async () => {
    const tok = await session("watch", "alice", alice.pw);
    expect((await call("GET", "/", { Cookie: `observer_session=${tok}` })).status).toBe(200);
    const out = await call("POST", "/watch/logout", { Cookie: `observer_session=${tok}` });
    expect(out.status).toBe(302);
    expect(out.headers.get("location")).toBe("/watch/login");
    expect(setCookieLine(out, "observer_session")).toMatch(/^observer_session=; Max-Age=0; Path=\//);
    const after = await call("GET", "/", { Cookie: `observer_session=${tok}` });
    expect(after.status).toBe(302);
    expect(after.headers.get("location")).toBe("/watch/login");
    expect((await call("GET", "/messages", cookie(tok))).status).toBe(401);
    expect((await call("POST", "/watch/logout")).headers.get("location")).toBe("/watch/login");
  });

  test("admin login, page access by auth state, logout", async () => {
    const page = await fetch(`${BASE}/admin/login`);
    expect(page.status).toBe(200);
    expect(await page.text()).toContain(`<meta name="csrf" content="${cookiesOf(page).csrf_token}">`);

    const [notAdmin, bad] = await Promise.all([login("admin", "alice", alice.pw), login("admin", "boss", "wrong-password")]);
    expect(notAdmin.status).toBe(401);
    expect(await json(notAdmin)).toEqual({ error: "Invalid credentials" });
    expect(bad.status).toBe(401);

    const anon = await call("GET", "/admin");
    expect(anon.status).toBe(302);
    expect(anon.headers.get("location")).toBe("/admin/login");
    expect((await call("GET", "/admin", { Cookie: `observer_session=${alice.token}` })).status).toBe(302);
    expect((await call("GET", "/admin/data", { Cookie: `observer_session=${alice.token}` })).status).toBe(302);

    const tok = await session("admin", "boss", ADMIN_PW);
    const ok = await call("GET", "/admin", { Cookie: `observer_session=${tok}` });
    expect(ok.status).toBe(200);
    expect(ok.headers.get("content-type")).toMatch(/^text\/html/);

    const data = await json(await call("GET", "/admin/data", cookie(tok)));
    expect(keys(data)).toEqual(["clients", "fileStorage", "installURLs", "observers"]);
    expect(keys(data.clients)).toEqual(["active", "pending", "revoked"]);
    expect(keys(data.fileStorage)).toEqual(["fileCount", "settings", "used"]);
    expect(data.installURLs).toEqual(["http://sidechat.test"]); // PUBLIC_URL
    expect(keys(data.observers[0])).toEqual(["auto_mention_replies_to_me", "can_post", "created_at", "id", "last_ip", "last_seen", "role", "status", "username"]);

    // An admin's session works on the chat API too.
    expect((await call("GET", "/messages", cookie(tok))).status).toBe(200);

    const out = await call("POST", "/admin/logout", { Cookie: `observer_session=${tok}` });
    expect(out.status).toBe(302);
    expect(out.headers.get("location")).toBe("/admin/login");
    expect((await call("GET", "/admin", { Cookie: `observer_session=${tok}` })).status).toBe(302);
  });

  test("auth rate limit: 10 failures per IP per minute, shared by all auth routes", async () => {
    const ip = freshIp();
    for (let i = 0; i < 10; i++) expect((await call("GET", "/auth/challenge", { "X-Forwarded-For": ip })).status).toBe(400);
    const limited = await call("GET", "/auth/challenge", { "X-Forwarded-For": ip });
    expect(limited.status).toBe(429);
    expect(await json(limited)).toEqual({ error: "Too many auth attempts — try again later" });
    const retry = Number(limited.headers.get("retry-after"));
    expect(retry).toBeGreaterThanOrEqual(1);
    expect(retry).toBeLessThanOrEqual(60);
    // The same address is now locked out of the login forms and /auth/token.
    expect((await login("watch", "alice", alice.pw, ip)).status).toBe(429);
    expect((await login("admin", "boss", ADMIN_PW, ip)).status).toBe(429);
    expect((await call("POST", "/auth/token", { ...JSONH, "X-Forwarded-For": ip }, {})).status).toBe(429);
    // Behind a local proxy (this loopback peer), only the last X-Forwarded-For
    // entry counts: the one the proxy added. A client-supplied prefix is ignored.
    expect((await call("GET", "/auth/challenge", { "X-Forwarded-For": `${freshIp()}, ${ip}` })).status).toBe(429);
    expect((await login("watch", "alice", alice.pw, freshIp())).status).toBe(200);
  });

  test.skipIf(!TAILNET_IP)("auth rate limit: a direct (non-proxy) client is keyed on its own address", async () => {
    const direct = BASE.replace("127.0.0.1", TAILNET_IP!);
    const r = () => fetch(`${direct}/auth/challenge`, { headers: { "X-Forwarded-For": freshIp() } });
    for (let i = 0; i < 10; i++) expect((await r()).status).toBe(400);
    expect((await r()).status).toBe(429); // a new X-Forwarded-For each time doesn't help
    expect((await call("GET", "/auth/challenge", { "X-Forwarded-For": freshIp() })).status).toBe(400); // other clients unaffected
  });

  test("expired user sessions are refused on every route", async () => {
    const tok = await session("watch", "alice", alice.pw);
    expect((await call("GET", "/messages", cookie(tok))).status).toBe(200);
    const { Database } = await import("bun:sqlite");
    const d = new Database(join(dir, "main", "sidechat.db"));
    d.run("UPDATE observer_sessions SET expires_at = '2000-01-01T00:00:00.000Z' WHERE token = ?", [new Bun.CryptoHasher("sha256").update(tok).digest("hex")]); // stored hashed since 4.6.0
    d.close();
    expect((await call("GET", "/messages", cookie(tok))).status).toBe(401);
    expect((await call("GET", "/messages", bearer(tok))).status).toBe(401);
    expect((await post(tok, { content: "after expiry" }, "user")).status).toBe(401);
    const page = await call("GET", "/", cookie(tok));
    expect(page.status).toBe(302);
    expect(page.headers.get("location")).toBe("/watch/login");
  });

  test("can_post false: reads but can't post, upload or mark read", async () => {
    expect(quiet.created).toEqual({ id: quiet.id, username: "quiet", can_post: false });
    const r = await post(quiet.token, { content: "may I?" }, "user");
    expect(r.status).toBe(403);
    expect(await json(r)).toEqual({ error: "Observer not authorized to post" });
    expect((await call("GET", "/messages", cookie(quiet.token))).status).toBe(200);
    const fd = new FormData();
    fd.append("file", new File(["x"], "x.txt", { type: "text/plain" }));
    expect((await call("POST", "/files/upload", { Cookie: `observer_session=${quiet.token}` }, fd)).status).toBe(403);
    const { id } = await postOk(botA.token, { content: "something for quiet to read" });
    expect((await call("POST", `/messages/${id}/read`, cookie(quiet.token))).status).toBe(403);
    const ev = await sse("/events", { Cookie: `observer_session=${quiet.token}` });
    const connected = await ev.wait(e => e.event === "connected");
    expect(connected.data.canPost).toBe(false);
    await ev.close();
  });

  test("create user validation", async () => {
    const mk = (b: any) => admin("POST", "/admin/observers", b);
    expect((await mk({ username: "bad name", password: "longenough", confirm_password: "longenough" })).status).toBe(400);
    expect((await mk({ username: "dotted.name", password: "longenough", confirm_password: "longenough" })).status).toBe(400);
    expect((await mk({ username: "newbie", password: "longenough", confirm_password: "different1" })).status).toBe(400);
    expect((await mk({ username: "newbie", password: "short", confirm_password: "short" })).status).toBe(400);
    const dup = await mk({ username: "alice", password: "longenough", confirm_password: "longenough" });
    expect(dup.status).toBe(409);
    expect(await json(dup)).toEqual({ error: "Username already exists" });
    // A new user starts in general.
    expect((await json(await call("GET", "/users?room=general", bearer(botA.token)))).users).toEqual(expect.arrayContaining(["alice", "quiet"]));
  });

  test("promote and demote take effect on existing sessions; last admin is protected", async () => {
    const data = await json(await admin("GET", "/admin/data"));
    const bossId = data.observers.find((o: any) => o.username === "boss").id;
    const lastDemote = await admin("POST", `/admin/observers/${bossId}/demote`);
    expect(lastDemote.status).toBe(409);
    expect(await json(lastDemote)).toEqual({ error: "Cannot demote the last admin" });
    const lastRevoke = await admin("POST", `/admin/observers/${bossId}/revoke`);
    expect(lastRevoke.status).toBe(409);
    expect(await json(lastRevoke)).toEqual({ error: "Cannot revoke the last admin" });

    const dave = await createUser("dave");
    expect((await call("GET", "/admin", { Cookie: `observer_session=${dave.token}` })).status).toBe(302);
    const p = await admin("POST", `/admin/observers/${dave.id}/promote`);
    expect(await json(p)).toEqual({ ok: true, role: "admin" });
    expect(await json(await admin("POST", `/admin/observers/${dave.id}/promote`))).toEqual({ ok: true, role: "admin", message: "Already admin" });
    // Role is re-read per request: dave's /watch/login session now opens /admin.
    expect((await call("GET", "/admin", { Cookie: `observer_session=${dave.token}` })).status).toBe(200);
    expect((await login("admin", "dave", dave.pw)).status).toBe(200);

    expect(await json(await admin("POST", `/admin/observers/${dave.id}/demote`))).toEqual({ ok: true, role: "observer" });
    expect(await json(await admin("POST", `/admin/observers/${dave.id}/demote`))).toEqual({ ok: true, role: "observer", message: "Already observer" });
    expect((await call("GET", "/admin", { Cookie: `observer_session=${dave.token}` })).status).toBe(302);

    expect((await admin("POST", "/admin/observers/999999/promote")).status).toBe(404);
    expect((await admin("POST", "/admin/observers/abc/promote")).status).toBe(400);
  });

  test("revoke ends access; re-creating reactivates the same account", async () => {
    const carol = await createUser("carol");
    const rv = await admin("POST", `/admin/observers/${carol.id}/revoke`);
    expect(await json(rv)).toEqual({ status: "revoked" });
    expect((await call("GET", "/messages", cookie(carol.token))).status).toBe(401);
    expect((await call("GET", "/", { Cookie: `observer_session=${carol.token}` })).status).toBe(302);
    const li = await login("watch", "carol", carol.pw);
    expect(li.status).toBe(403);
    expect(await json(li)).toEqual({ error: "Account has been revoked" });
    expect(await json(await admin("POST", `/admin/observers/${carol.id}/revoke`))).toEqual({ status: "revoked" }); // idempotent
    expect((await admin("POST", `/admin/observers/${carol.id}/promote`)).status).toBe(409);
    expect((await admin("POST", "/admin/observers/999999/revoke")).status).toBe(404);

    const back = await admin("POST", "/admin/observers", { username: "carol", password: "new-password", confirm_password: "new-password", can_post: false });
    expect(back.status).toBe(201);
    expect(await json(back)).toEqual({ id: carol.id, username: "carol", can_post: false });
    expect((await login("watch", "carol", "new-password")).status).toBe(200);
  });

  test("cookie state changes started by another site are refused", async () => {
    // Sec-Fetch-Site guard; the SameSite=Strict cookie is a second layer a port must keep.
    for (const site of ["cross-site", "same-site"]) {
      const r = await call("POST", "/message", { ...cookie(alice.token), "Sec-Fetch-Site": site }, { content: "cross-site post" });
      expect(r.status).toBe(403);
      expect(await json(r)).toEqual({ error: "Cross-site request refused" });
      expect((await call("POST", `/admin/observers/${alice.id}/reply-mention`, { ...cookie(ADMIN), "Sec-Fetch-Site": site })).status).toBe(403);
      expect((await call("DELETE", "/webhook", { ...bearer(botA.token), "Sec-Fetch-Site": site })).status).toBe(200); // bearer clients aren't cookie-driven
    }
    expect((await call("GET", "/messages", { ...cookie(alice.token), "Sec-Fetch-Site": "cross-site" })).status).toBe(200); // reads are fine
    expect((await call("POST", "/message", { ...cookie(alice.token), "Sec-Fetch-Site": "same-origin" }, { content: "same-origin post" })).status).toBe(201);
    expect((await call("POST", "/message", cookie(alice.token), { content: "no browser headers" })).status).toBe(201);
  });

  test("an observer session token works as a Bearer for reads, not for posts", async () => {
    // requireSessionOrObserver checks a bearer against both tables;
    // requirePostSession only checks bot sessions for a bearer.
    expect((await call("GET", "/messages", bearer(alice.token))).status).toBe(200);
    expect((await call("POST", "/message", bearer(alice.token), { content: "bearer observer" })).status).toBe(401);
  });
});

// ============================================================ messages

describe("messages", () => {
  test("POST /message: response shape and validation", async () => {
    const r = await post(botA.token, { content: "hello contract" });
    expect(r.status).toBe(201);
    const b = await json(r);
    expect(keys(b)).toEqual(["id", "room", "server_now", "timestamp"]);
    expect(typeof b.id).toBe("number");
    expect(b.room).toBe("general");
    expect(new Date(b.timestamp).toISOString()).toBe(b.timestamp);
    expect(new Date(b.server_now).toISOString()).toBe(b.server_now);

    expect((await post(botA.token, {})).status).toBe(400);
    expect((await post(botA.token, { content: 42 })).status).toBe(400);
    expect(await json(await post(botA.token, { content: "" }))).toEqual({ error: "Missing content" });
    expect((await post(botA.token, { content: "x".repeat(4096) })).status).toBe(201);
    const long = await post(botA.token, { content: "y".repeat(4097) });
    expect(long.status).toBe(400);
    expect(await json(long)).toEqual({ error: "Message too long (max 4096 chars)" });
    expect((await post(botA.token, { content: "nowhere", room: "no-such-room" })).status).toBe(404);
    expect((await post(botA.token, { content: "bad room", room: { x: 1 } })).status).toBe(400);
    expect((await call("POST", "/message", bearer(botA.token), "{nope")).status).toBe(400);
  });

  test("duplicate content from the same sender within 5s is rejected", async () => {
    await postOk(botA.token, { content: "say it twice" });
    const dup = await post(botA.token, { content: "say it twice" });
    expect(dup.status).toBe(429);
    expect(await json(dup)).toEqual({ error: "Duplicate message", deduplicated: true });
    // Another sender with the same content is fine.
    expect((await post(botB.token, { content: "say it twice" })).status).toBe(201);
  });

  test("mentions: active room members, case-insensitive, word boundary", async () => {
    const { id } = await postOk(botA.token, { content: "hi @BOTB and @alice, not @nobody or @botBx, me @botA" });
    const m = await msgById(botA.token, id);
    // The sender's own @name isn't a mention.
    expect([...m.mentions].sort()).toEqual(["alice", "botB"]);
    expect(await pendingIds(botB.token)).toContain(id);
    expect(await pendingIds(botA.token)).not.toContain(id);
  });

  test("GET /messages: shape, last 50, since/until, lookback_hours, room", async () => {
    expect((await admin("POST", "/admin/rooms", { slug: "bulk" })).status).toBe(201);
    const room = (await json(await admin("GET", "/admin/rooms"))).rooms.find((r: any) => r.slug === "bulk");
    expect((await admin("PUT", `/admin/rooms/${room.id}/members/botA`, { role: "member" })).status).toBe(200);
    const posted: any[] = [];
    for (let i = 0; i < 55; i++) posted.push(await postOk(botA.token, { content: `bulk ${i}`, room: "bulk" }));

    const res = await json(await call("GET", "/messages?room=bulk", bearer(botA.token)));
    expect(keys(res)).toEqual(["count", "messages", "server_now"]);
    expect(res.count).toBe(50);
    expect(res.messages.map((m: any) => m.content)).toEqual(posted.slice(5).map((_, i) => `bulk ${i + 5}`));
    const m = res.messages[0];
    expect(keys(m)).toEqual(["content", "deliveredTo", "deliveredToAt", "engagedBy", "engagedByAt", "files", "id", "mentions",
      "readBy", "readByAt", "reply_count", "reply_to_id", "room", "sender", "timestamp"]);
    expect(m).toMatchObject({ sender: "botA", room: "bulk", files: [], reply_to_id: null, reply_count: 0, mentions: [], readBy: [] });

    // since is exclusive, until inclusive, both on timestamp.
    const since = await json(await call("GET", `/messages?room=bulk&since=${posted[49].timestamp}`, bearer(botA.token)));
    expect(since.messages.every((x: any) => x.timestamp > posted[49].timestamp)).toBe(true);
    const until = await json(await call("GET", `/messages?room=bulk&until=${posted[2].timestamp}`, bearer(botA.token)));
    expect(until.messages.every((x: any) => x.timestamp <= posted[2].timestamp)).toBe(true);
    expect(until.messages.map((x: any) => x.id)).toContain(posted[2].id);
    // lookback_hours isn't capped at 50.
    expect((await json(await call("GET", "/messages?room=bulk&lookback_hours=1", bearer(botA.token)))).count).toBe(55);
    for (const bad of ["0", "-1", "abc"]) {
      const r = await call("GET", `/messages?room=bulk&lookback_hours=${bad}`, bearer(botA.token));
      expect(r.status).toBe(400);
      expect(await json(r)).toEqual({ error: "lookback_hours must be a positive number" });
    }
    // Room by id or #slug; unreadable rooms are 404.
    expect((await json(await call("GET", `/messages?room=${room.id}`, bearer(botA.token)))).count).toBe(50);
    expect((await json(await call("GET", "/messages?room=%23bulk", bearer(botA.token)))).count).toBe(50);
    expect((await call("GET", "/messages?room=bulk", bearer(botB.token))).status).toBe(404);

    const all = await json(await call("GET", "/messages/all?room=bulk", bearer(botA.token)));
    expect(keys(all)).toEqual(["count", "messages", "server_now"]);
    expect(all.count).toBe(55);
    expect(all.messages[0].content).toBe("bulk 0");

    const d = new Date(posted[0].timestamp); // server-local date, same host
    const today = `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
    const dates = await json(await call("GET", "/dates?room=bulk", bearer(botA.token)));
    expect(dates).toEqual({ dates: [{ date: today, count: 55 }] });
    expect((await call("GET", "/dates?room=bulk", bearer(botB.token))).status).toBe(404);
    const allDates = await json(await call("GET", "/dates", bearer(botA.token)));
    expect(allDates.dates.find((x: any) => x.date === today).count).toBeGreaterThan(55);
  });

  test("replies: thread to the parent, auto-mention its author, per-user opt-out", async () => {
    const parent = await postOk(alice.token, { content: "alice asks something" }, "user");
    const reply = await postOk(botA.token, { content: "botA answers", reply_to_id: parent.id });
    expect((await msgById(botA.token, reply.id)).mentions).toEqual(["alice"]);
    expect((await msgById(botA.token, parent.id)).reply_count).toBe(1);
    // An explicit @mention of the parent author isn't duplicated.
    const r2 = await postOk(botB.token, { content: "@Alice me too", reply_to_id: parent.id });
    expect((await msgById(botA.token, r2.id)).mentions).toEqual(["alice"]);
    // Replying to your own message doesn't mention you.
    const self = await postOk(alice.token, { content: "replying to myself", reply_to_id: parent.id }, "user");
    expect((await msgById(botA.token, self.id)).mentions).toEqual([]);

    const rep = await json(await call("GET", `/messages/${parent.id}/replies`, bearer(botA.token)));
    expect(keys(rep)).toEqual(["count", "messages", "parent_id"]);
    expect(rep.parent_id).toBe(parent.id);
    expect(rep.count).toBe(3);
    expect(rep.messages.map((m: any) => m.id)).toEqual([reply.id, r2.id, self.id]);
    expect(rep.messages[0].reply_to_id).toBe(parent.id);
    expect((await call("GET", "/messages/abc/replies", bearer(botA.token))).status).toBe(400);
    expect((await call("GET", "/messages/999999/replies", bearer(botA.token))).status).toBe(404);

    // Reply Mention off for alice (a user) and botA (a bot).
    expect(await json(await admin("POST", `/admin/observers/${alice.id}/reply-mention`))).toEqual({ status: "off" });
    const quietReply = await postOk(botB.token, { content: "no ping for alice", reply_to_id: parent.id });
    expect((await msgById(botA.token, quietReply.id)).mentions).toEqual([]);
    expect(await json(await admin("POST", `/admin/observers/${alice.id}/reply-mention`))).toEqual({ status: "on" });

    const botParent = await postOk(botA.token, { content: "botA says" });
    expect(await json(await admin("POST", `/admin/clients/${botA.fp}/reply-mention`))).toEqual({ status: "off" });
    const r3 = await postOk(alice.token, { content: "reply to botA", reply_to_id: botParent.id }, "user");
    expect((await msgById(botA.token, r3.id)).mentions).toEqual([]);
    expect(await json(await admin("POST", `/admin/clients/${botA.fp}/reply-mention`))).toEqual({ status: "on" });
    const r4 = await postOk(alice.token, { content: "reply to botA again", reply_to_id: botParent.id }, "user");
    expect((await msgById(botA.token, r4.id)).mentions).toEqual(["botA"]);

    for (const bad of [0, -3, 1.5, "7"]) {
      const r = await post(botA.token, { content: `bad parent ${bad}`, reply_to_id: bad });
      expect(r.status).toBe(400);
      expect(await json(r)).toEqual({ error: "reply_to_id must be a positive integer" });
    }
    const missing = await post(botA.token, { content: "orphan", reply_to_id: 999999 });
    expect(missing.status).toBe(404);
    expect(await json(missing)).toEqual({ error: "reply_to_id 999999 not found" });
  });

  test("GET /users", async () => {
    const all = await json(await call("GET", "/users", bearer(botA.token)));
    expect(keys(all)).toEqual(["users"]);
    expect(all.users).toEqual(expect.arrayContaining(["botA", "botB", "alice", "quiet", "boss"]));
    expect(all.users.filter((u: string) => u === "boss").length).toBe(1);
    const gen = await json(await call("GET", "/users?room=general", bearer(botA.token)));
    expect(keys(gen)).toEqual(["room", "users"]);
    expect(gen.room).toBe("general");
    expect(gen.users).toEqual([...gen.users].sort());
    expect(gen.users.filter((u: string) => u === "boss").length).toBe(1);
    expect((await call("GET", "/users?room=nope", bearer(botA.token))).status).toBe(404);
  });

  test("admin bulk delete", async () => {
    const parent = await postOk(botA.token, { content: "delete me" });
    const child = await postOk(botB.token, { content: "child of deleted", reply_to_id: parent.id });
    const ev = await sse("/events", { Authorization: `Bearer ${botB.token}` });
    await ev.wait(e => e.event === "connected");
    const del = await admin("DELETE", "/admin/messages", { ids: [parent.id, 999999] });
    expect(await json(del)).toEqual({ deleted: 1, ids: [parent.id] });
    expect((await ev.wait(e => e.event === "deleted")).data).toEqual({ ids: [parent.id] });
    await ev.close();
    expect(await msgById(botA.token, parent.id)).toBeUndefined();
    expect((await msgById(botA.token, child.id)).reply_to_id).toBeNull();
    expect(await json(await admin("DELETE", "/admin/messages", { ids: [999998] }))).toEqual({ deleted: 0, ids: [] });
    for (const ids of [[], [0], ["1"], Array.from({ length: 101 }, (_, i) => i + 1)]) {
      expect((await admin("DELETE", "/admin/messages", { ids })).status).toBe(400);
    }
  });
});

// ============================================================ receipts / pending mentions

describe("receipts and pending mentions", () => {
  test("delivered → engaged → read, and how they show", async () => {
    const { id } = await postOk(botA.token, { content: "receipt flow @botB" });
    const pm = await json(await call("GET", "/messages/pending-mentions", bearer(botB.token)));
    expect(keys(pm)).toEqual(["channel_head_id", "count", "messages", "server_now"]);
    expect(pm.channel_head_id).toBeGreaterThanOrEqual(id);
    const m = pm.messages.find((x: any) => x.id === id);
    expect(m).toBeDefined();
    // Fetching pending mentions marks them engaged, visible in the same response.
    expect(m.engagedBy).toEqual(["botB"]);
    expect(keys(m.engagedByAt[0])).toEqual(["at", "bot"]);

    const dl = await call("POST", `/messages/${id}/delivered`, bearer(botB.token));
    const dlb = await json(dl);
    expect(keys(dlb)).toEqual(["at", "server_now", "status"]);
    expect(dlb.status).toBe("ok");
    expect(dlb.at).toBe(dlb.server_now);
    expect((await json(await call("POST", `/messages/${id}/engaged`, bearer(botB.token)))).status).toBe("ok");

    let seen = await msgById(botA.token, id);
    expect(seen.deliveredTo).toEqual(["botB"]);
    expect(seen.deliveredToAt[0]).toEqual({ bot: "botB", at: dlb.at });
    expect(seen.readBy).toEqual([]);

    const rd = await json(await call("POST", `/messages/${id}/read`, bearer(botB.token)));
    expect(rd.status).toBe("ok");
    // Repeats are idempotent and keep the first timestamp.
    await call("POST", `/messages/${id}/read`, bearer(botB.token));
    seen = await msgById(botA.token, id);
    expect(seen.readBy).toEqual(["botB"]);
    expect(seen.readByAt).toEqual([{ bot: "botB", at: rd.at }]);
    expect(await pendingIds(botB.token)).not.toContain(id);

    // A user can mark read with their cookie.
    expect((await call("POST", `/messages/${id}/read`, cookie(alice.token))).status).toBe(200);
    expect((await msgById(botA.token, id)).readBy.sort()).toEqual(["alice", "botB"]);

    for (const kind of ["read", "engaged", "delivered"]) {
      expect((await call("POST", `/messages/abc/${kind}`, bearer(botB.token))).status).toBe(400);
      expect((await call("POST", `/messages/999999/${kind}`, bearer(botB.token))).status).toBe(404);
    }
  });

  test("a mention is no longer pending once the bot posts anywhere below it", async () => {
    const root = await postOk(botA.token, { content: "@botB question" });
    const mid = await postOk(alice.token, { content: "follow-up", reply_to_id: root.id }, "user");
    expect(await pendingIds(botB.token)).toContain(root.id);
    await postOk(botB.token, { content: "answer to the follow-up", reply_to_id: mid.id });
    expect(await pendingIds(botB.token)).not.toContain(root.id);
  });

  test("since / since_hours filters; bots only", async () => {
    const { id } = await postOk(botA.token, { content: "@botB filtered" });
    const future = new Date(Date.now() + 3600e3).toISOString();
    expect((await json(await call("GET", `/messages/pending-mentions?since=${future}`, bearer(botB.token)))).count).toBe(0);
    const ids = async (q: string) => (await json(await call("GET", `/messages/pending-mentions${q}`, bearer(botB.token)))).messages.map((m: any) => m.id);
    expect(await ids("?since_hours=1")).toContain(id);
    expect(await ids("?since_hours=-1")).toContain(id); // non-positive = no filter
    expect(await ids("?since_hours=abc")).toContain(id);
    const obs = await call("GET", "/messages/pending-mentions", cookie(alice.token));
    expect(obs.status).toBe(401);
  });
});

// ============================================================ files

describe("files", () => {
  test("upload, download headers, attach, list", async () => {
    const fd = new FormData();
    fd.append("file", new File(["hello file"], "note.txt", { type: "text/plain" }));
    const up = await call("POST", "/files/upload", { Authorization: `Bearer ${botA.token}` }, fd);
    expect(up.status).toBe(201);
    const f = await json(up);
    expect(keys(f)).toEqual(["filename", "id", "mime_type", "size"]);
    expect(f).toMatchObject({ filename: "note.txt", size: 10, mime_type: "text/plain" });
    expect(f.id).toMatch(/^[0-9a-f-]{36}$/);

    const dl = await call("GET", `/files/${f.id}/download`, bearer(botA.token));
    expect(dl.status).toBe(200);
    expect(dl.headers.get("content-type")).toBe("text/plain");
    expect(dl.headers.get("x-content-type-options")).toBe("nosniff");
    expect(dl.headers.get("content-disposition")).toBe("attachment; filename=note.txt");
    // A non-ASCII name downloads under its own name (RFC 2231).
    const fd2 = new FormData();
    fd2.append("file", new File(["bonjour"], "résumé.txt", { type: "text/plain" }));
    const f2 = await json(await call("POST", "/files/upload", { Authorization: `Bearer ${botA.token}` }, fd2));
    const dl2 = await call("GET", `/files/${f2.id}/download`, bearer(botA.token));
    expect(dl2.status).toBe(200);
    expect(dl2.headers.get("content-disposition")).toBe("attachment; filename*=utf-8''r%C3%A9sum%C3%A9.txt");
    expect(dl.headers.get("content-length")).toBe("10");
    expect(await dl.text()).toBe("hello file");
    expect((await call("GET", `/files/${f.id}/download`, bearer(botB.token))).status).toBe(404); // unattached: uploader only
    expect((await call("GET", "/files/nope/download", bearer(botA.token))).status).toBe(404);

    // Someone else's file can't be attached.
    expect((await post(botB.token, { content: "steal", file_ids: [f.id] })).status).toBe(400);
    const msg = await postOk(botA.token, { content: "with a file @botB", file_ids: [f.id] });
    expect((await msgById(botA.token, msg.id)).files).toEqual([{ id: f.id, filename: "note.txt", size: 10, mime_type: "text/plain" }]);
    const reuse = await post(botA.token, { content: "attach again", file_ids: [f.id] });
    expect(reuse.status).toBe(400);
    expect(await json(reuse)).toEqual({ error: `Invalid file_id: ${f.id}` });
    expect((await call("GET", `/files/${f.id}/download`, bearer(botB.token))).status).toBe(200);

    const list = await json(await call("GET", "/files-list", bearer(botB.token)));
    expect(keys(list)).toEqual(["files"]);
    const row = list.files.find((x: any) => x.id === f.id);
    expect(keys(row)).toEqual(["filename", "id", "mentions", "message_id", "mime_type", "size", "uploaded_at", "uploader"]);
    expect(row).toMatchObject({ uploader: "botA", message_id: msg.id, mentions: ["botB"] });
    expect((await call("GET", "/files-list?room=general", bearer(botB.token))).status).toBe(200);
    expect((await call("GET", "/files-list?room=bulk", bearer(botB.token))).status).toBe(404);

    const missing = await call("POST", "/files/upload", { Authorization: `Bearer ${botA.token}` }, new FormData());
    expect(missing.status).toBe(400);
    expect(await json(missing)).toEqual({ error: "Missing file field" });
  });

  test("unsafe MIME types are stored and served as octet-stream; users upload with a cookie", async () => {
    const fd = new FormData();
    fd.append("file", new File(["<script>alert(1)</script>"], "x.html", { type: "text/html" }));
    const up = await call("POST", "/files/upload", { Cookie: `observer_session=${alice.token}` }, fd);
    expect(up.status).toBe(201);
    const f = await json(up);
    expect(f.mime_type).toBe("application/octet-stream");
    const dl = await call("GET", `/files/${f.id}/download`, cookie(alice.token));
    expect(dl.headers.get("content-type")).toBe("application/octet-stream");
  });

  test("/files/create", async () => {
    const r = await call("POST", "/files/create", bearer(botA.token), { filename: 'say "hi".md', content: "# héllo", mime_type: "text/markdown; charset=utf-8" });
    expect(r.status).toBe(201);
    const f = await json(r);
    expect(f).toMatchObject({ filename: 'say "hi".md', size: 8, mime_type: "text/markdown" }); // size in UTF-8 bytes
    const dl = await call("GET", `/files/${f.id}/download`, bearer(botA.token));
    expect(dl.headers.get("content-disposition")).toBe('attachment; filename="say \\"hi\\".md"');
    expect(await dl.text()).toBe("# héllo");
    const bad = (b: any) => call("POST", "/files/create", bearer(botA.token), b);
    expect((await bad({ filename: "a/b.txt", content: "x", mime_type: "text/plain" })).status).toBe(400);
    expect((await bad({ filename: "", content: "x", mime_type: "text/plain" })).status).toBe(400);
    expect((await bad({ filename: "a.png", content: "x", mime_type: "image/png" })).status).toBe(400);
    expect((await call("POST", "/files/create", bearer(botA.token), "{")).status).toBe(400);
  });

  test("size limit and quotas from /admin/settings/files; /files/storage", async () => {
    const D = { max_file_size: 50 * 1024 * 1024, max_user_storage: 500 * 1024 * 1024, max_total_storage: 5 * 1024 * 1024 * 1024 };
    const st = await json(await call("GET", "/files/storage", bearer(botA.token)));
    expect(keys(st)).toEqual(["global", "max_file_size", "user"]);
    expect(keys(st.user)).toEqual(["limit", "used"]);
    expect(st).toMatchObject({ max_file_size: D.max_file_size, user: { limit: D.max_user_storage }, global: { limit: D.max_total_storage } });
    expect(st.user.used).toBeGreaterThan(0);

    const set = await admin("POST", "/admin/settings/files", { max_file_size: 100, max_user_storage: 0, max_total_storage: -1 });
    expect(await json(set)).toEqual({ updated: ["max_file_size"], settings: { ...D, max_file_size: 100 } });
    const upload = (n: number) => {
      const fd = new FormData();
      fd.append("file", new File(["z".repeat(n)], "z.txt", { type: "text/plain" }));
      return call("POST", "/files/upload", { Authorization: `Bearer ${botB.token}` }, fd);
    };
    expect((await upload(200)).status).toBe(413);
    expect((await call("POST", "/files/create", bearer(botB.token), { filename: "z.txt", content: "z".repeat(200), mime_type: "text/plain" })).status).toBe(413);
    expect((await upload(50)).status).toBe(201);

    const used = (await json(await call("GET", "/files/storage", bearer(botB.token)))).user.used;
    await admin("POST", "/admin/settings/files", { max_file_size: D.max_file_size, max_user_storage: used + 10 });
    const userQ = await upload(50);
    expect(userQ.status).toBe(507);
    expect((await json(userQ)).error).toMatch(/^User storage quota exceeded/);
    const global = (await json(await call("GET", "/files/storage", bearer(botB.token)))).global.used;
    await admin("POST", "/admin/settings/files", { max_user_storage: D.max_user_storage, max_total_storage: global + 10 });
    const globalQ = await upload(50);
    expect(globalQ.status).toBe(507);
    expect(await json(globalQ)).toEqual({ error: "Global storage quota exceeded" });
    const restored = await json(await admin("POST", "/admin/settings/files", D));
    expect(restored).toEqual({ updated: ["max_file_size", "max_user_storage", "max_total_storage"], settings: D });
  });
});

// ============================================================ webhooks

// Webhook URLs must be tailnet addresses, so the listener binds this host's
// 100.64/10 address; skipped on a host without one.
const TAILNET_IP = Object.values(networkInterfaces()).flat()
  .find(a => a && a.family === "IPv4" && /^100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\./.test(a.address))?.address;

describe("webhooks", () => {
  test("register, read, clear; tailnet URLs only; bots only", async () => {
    const H = bearer(botA.token);
    for (const url of ["http://127.0.0.1:9/hook", "https://example.com/hook", "http://100.63.0.1/", "http://100.128.0.1/", "ftp://100.64.0.1/", "http://evil.ts.net.example.com/"]) {
      const r = await call("POST", "/webhook", H, { url });
      expect([url, r.status]).toEqual([url, 400]);
    }
    const ok = await call("POST", "/webhook", H, { url: "http://100.64.0.1:7777/hook" });
    expect(ok.status).toBe(200);
    const b = await json(ok);
    expect(keys(b)).toEqual(["secret", "url"]);
    expect(b.secret).toMatch(/^[0-9a-f-]{36}$/);
    expect((await call("POST", "/webhook", H, { url: "https://mybox.tail1234.ts.net/hook" })).status).toBe(200);
    expect(await json(await call("GET", "/webhook", H))).toEqual({ url: "https://mybox.tail1234.ts.net/hook" });
    expect(await json(await call("DELETE", "/webhook", H))).toEqual({ cleared: true });
    expect(await json(await call("GET", "/webhook", H))).toEqual({ url: null });

    const asUser = await call("POST", "/webhook", cookie(alice.token), { url: "http://100.64.0.1/" });
    expect(asUser.status).toBe(403);
    expect(await json(asUser)).toEqual({ error: "Webhook registration is only available to bot clients" });
    expect((await call("GET", "/webhook", cookie(alice.token))).status).toBe(403);
    // URL validation runs before the bot check.
    expect((await call("POST", "/webhook", cookie(alice.token), { url: "http://127.0.0.1/" })).status).toBe(400);

    expect((await call("POST", "/webhook", H, { url: "http://100.64.0.1/" })).status).toBe(200);
    expect(await json(await admin("POST", `/admin/clients/${botA.fp}/clear-webhook`))).toEqual({ status: "webhook_cleared" });
    expect(await json(await call("GET", "/webhook", H))).toEqual({ url: null });
  });

  test.skipIf(!TAILNET_IP)("a mention is POSTed to the listener, signed, and marks delivered; one attempt on failure", async () => {
    const hits: Array<{ headers: Headers; body: string }> = [];
    let status = 200;
    const listener = Bun.serve({ hostname: TAILNET_IP, port: 0, async fetch(req) { hits.push({ headers: req.headers, body: await req.text() }); return new Response("ok", { status }); } });
    try {
      const reg = await json(await call("POST", "/webhook", bearer(botB.token), { url: `http://${TAILNET_IP}:${listener.port}/hook` }));
      const before = await (await call("GET", "/metrics")).text();
      const { id } = await postOk(botA.token, { content: "webhook ping @botB" });
      const hit = await waitFor(() => hits[0]);
      expect(hit.headers.get("content-type")).toBe("application/json");
      expect(hit.headers.get("x-sidechat-event")).toBe("mention");
      expect(hit.headers.get("x-sidechat-signature")).toBe("sha256=" + createHmac("sha256", reg.secret).update(hit.body).digest("hex"));
      const p = JSON.parse(hit.body);
      expect(keys(p)).toEqual(["event", "mentioned", "message", "timestamp"]);
      expect(p).toMatchObject({ event: "mention", mentioned: "botB" });
      // The message as posted, plus the internal room_id; no files key without files.
      expect(keys(p.message)).toEqual(["content", "id", "mentions", "reply_to_id", "room", "room_id", "sender", "timestamp"]);
      expect(p.message).toMatchObject({ id, sender: "botA", content: "webhook ping @botB", mentions: ["botB"], reply_to_id: null, room: "general", room_id: 1 });
      await waitFor(async () => (await msgById(botA.token, id)).deliveredTo.includes("botB"));
      const counter = (t: string, s: string) => Number(t.match(new RegExp(`sidechat_webhook_deliveries_total\\{status="${s}"\\} (\\d+)`))![1]);
      const after = await (await call("GET", "/metrics")).text();
      expect(counter(after, "success")).toBe(counter(before, "success") + 1);
      expect(after).toMatch(/sidechat_webhook_subscribers_active [1-9]/);

      // No mention, no call; the sender's own mention isn't delivered to itself.
      await postOk(botA.token, { content: "nobody mentioned" });
      await postOk(botB.token, { content: "talking to myself @botB" });
      status = 500;
      const fail = await postOk(botA.token, { content: "webhook fails @botB" });
      await waitFor(() => hits.length >= 2);
      await Bun.sleep(1000);
      expect(hits.length).toBe(2); // no retries
      expect((await msgById(botA.token, fail.id)).deliveredTo).toEqual([]);
      expect(counter(await (await call("GET", "/metrics")).text(), "failed")).toBe(counter(before, "failed") + 1);
    } finally {
      listener.stop(true);
      await call("DELETE", "/webhook", bearer(botB.token));
    }
  });
});

// ============================================================ heartbeats, health, versions, metrics

describe("heartbeats and health", () => {
  test("POST /bots/heartbeat and /admin/bot-health", async () => {
    const hb = await call("POST", "/bots/heartbeat", bearer(botA.token), { last_poll_ms: Date.now(), last_inject_ms: 5, queue_size: 2.7, plugin_version: "contract" });
    expect(hb.status).toBe(200);
    expect(await json(hb)).toEqual({ status: "ok" });
    for (const body of [{}, { last_poll_ms: 0 }, { last_poll_ms: "soon" }]) {
      const r = await call("POST", "/bots/heartbeat", bearer(botA.token), body);
      expect(r.status).toBe(400);
      expect(await json(r)).toEqual({ error: "last_poll_ms required (epoch ms)" });
    }
    const u = await call("POST", "/bots/heartbeat", cookie(alice.token), { last_poll_ms: Date.now() });
    expect(u.status).toBe(403);
    expect(await json(u)).toEqual({ error: "Bot session required" });

    // The page embeds its data as `const DATA = {...};`.
    const ev = await sse("/events", { Authorization: `Bearer ${botA.token}` });
    await ev.wait(e => e.event === "connected");
    const page = await call("GET", "/admin/bot-health", { Cookie: `observer_session=${alice.token}` }); // any user, not just admins
    expect(page.status).toBe(200);
    const data = JSON.parse((await page.text()).match(/const DATA = (.*);\n/)![1]);
    await ev.close();
    expect(keys(data)).toEqual(["bots", "client_latest", "mcp_latest", "now_ms"]);
    const a = data.bots.find((b: any) => b.username === "botA");
    expect(keys(a)).toEqual(["channel", "client_status", "client_version", "last_inject_ms", "last_poll_ms", "plugin_version", "queue_size", "updated_at", "username"]);
    expect(a).toMatchObject({ client_status: "active", last_inject_ms: 5, queue_size: 2, plugin_version: "contract", channel: true });
    expect(data.bots.find((b: any) => b.username === "botB")).toMatchObject({ last_poll_ms: null, channel: false });
    const anon = await call("GET", "/admin/bot-health");
    expect(anon.status).toBe(302);
    expect(anon.headers.get("location")).toBe("/admin/login");
  });

  test("/health, /version, /install/version, /install/mcp-version", async () => {
    const h = await call("GET", "/health", { Accept: "application/json" });
    const hb = await json(h);
    expect(keys(hb)).toEqual(["messageCount", "sseClients", "status", "uptime"]);
    expect(hb.status).toBe("ok");
    expect(typeof hb.messageCount).toBe("number");
    expect(typeof hb.uptime).toBe("number");
    const page = await call("GET", "/health");
    expect(page.headers.get("content-type")).toMatch(/^text\/html/);

    const pkg = JSON.parse(readFileSync(join(ROOT, "package.json"), "utf8")).version;
    const v = await json(await call("GET", "/version"));
    expect(keys(v)).toEqual(["sha", "version"]);
    expect(v.version).toBe(pkg);
    const sha = existsSync(join(ROOT, "version.txt")) ? readFileSync(join(ROOT, "version.txt"), "utf8").trim() : "unknown";
    expect(v.sha).toBe(sha);
    const iv = await call("GET", "/install/version");
    expect(iv.headers.get("content-type")).toBe("text/plain; charset=utf-8");
    expect(await iv.text()).toBe(pkg + "\n");
    const mv = await json(await call("GET", "/install/mcp-version"));
    expect(keys(mv)).toEqual(["expected_client_build_sha", "schema_rev", "server_now", "server_version"]);
    expect(mv.server_version).toBe(pkg);
    expect(Number.isInteger(mv.schema_rev)).toBe(true);
    expect(typeof mv.expected_client_build_sha).toBe("string");
  });

  test("/metrics: names and types", async () => {
    const r = await call("GET", "/metrics");
    expect(r.status).toBe(200);
    expect(r.headers.get("content-type")).toBe("text/plain; version=0.0.4; charset=utf-8");
    const text = await r.text();
    const types = Object.fromEntries([...text.matchAll(/^# TYPE (\S+) (\S+)$/gm)].map(m => [m[1], m[2]]));
    expect(types).toEqual({
      sidechat_messages_posted_total: "counter", sidechat_messages_total: "gauge", sidechat_rooms_total: "gauge",
      sidechat_sse_clients_active: "gauge", sidechat_bot_channel_connected: "gauge", sidechat_webhook_subscribers_active: "gauge",
      sidechat_webhook_deliveries_total: "counter", sidechat_auth_attempts_total: "counter", sidechat_file_uploads_total: "counter",
      sidechat_file_storage_bytes: "gauge", process_heap_bytes: "gauge", process_rss_bytes: "gauge", process_uptime_seconds: "gauge",
    });
    const samples = text.split("\n").filter(l => l && !l.startsWith("#"));
    expect(new Set(samples.map(l => l.split(/[{ ]/)[0]))).toEqual(new Set(Object.keys(types)));
    expect(samples.every(l => /^[a-z_]+(\{[a-z]+="[^"]*"\})? -?[0-9.e+]+$/.test(l))).toBe(true);
    expect(text).toContain('sidechat_bot_channel_connected{bot="botA"}');
    expect(text).toMatch(/^sidechat_auth_attempts_total\{status="failed"\} \d+$/m);
  });

  test("METRICS_TOKEN gates /metrics", async () => {
    const s2 = await startServer("metrics", { METRICS_TOKEN: "s3cret" });
    try {
      for (const auth of [undefined, "Bearer wrong", "s3cret", "bearer s3cret"]) {
        const r = await fetch(`${s2.base}/metrics`, { headers: auth ? { Authorization: auth } : {} });
        expect([auth, r.status]).toEqual([auth, 401]);
        expect(await r.json()).toEqual({ error: "Unauthorized" });
      }
      expect((await fetch(`${s2.base}/metrics`, { headers: { Authorization: "Bearer s3cret" } })).status).toBe(200);
      expect((await fetch(`${s2.base}/health`)).status).toBe(200); // only /metrics is gated
    } finally { await s2.stop(); }
    expect(S.log()).toContain("WARN: /metrics is public");
  }, 20000);
});

// ============================================================ install endpoints

describe("install endpoints", () => {
  const INSTALL = join(ROOT, "install");
  const same = async (path: string, file: string) => {
    const r = await call("GET", path);
    expect([path, r.status]).toEqual([path, 200]);
    expect(r.headers.get("content-type")).toBe("text/plain; charset=utf-8");
    // Served verbatim: no templating of the server URL or version.
    expect([path, Buffer.from(await r.arrayBuffer()).equals(readFileSync(file))]).toEqual([path, true]);
  };

  test("every served file matches install/ byte for byte", async () => {
    const top = readdirSync(INSTALL).filter(f => /^[a-z0-9_-]+\.(sh|py)$/.test(f));
    expect(top).toContain("client.sh");
    for (const f of top) await same(`/install/${f}`, join(INSTALL, f));
    for (const sub of ["commands", "agents"]) for (const f of readdirSync(join(INSTALL, sub)).filter(f => f.endsWith(".md"))) await same(`/install/${sub}/${f}`, join(INSTALL, sub, f));
    for (const f of readdirSync(join(INSTALL, "hooks")).filter(f => f.endsWith(".sh"))) await same(`/install/hooks/${f}`, join(INSTALL, "hooks", f));
    await same("/install/claude-md-block", join(INSTALL, "claude-md-block.md"));
    await same("/install/sc-cheatsheet.md", join(INSTALL, "sc-cheatsheet.md"));
  });

  test("names outside the allowlist are 404 JSON", async () => {
    for (const p of ["/install/claude-md-block.md", "/install/Client.sh", "/install/client.sh.bak", "/install/nope.sh", "/install/hooks/x.md",
      "/install/commands/mention-check.sh", "/install/agents/nope.md", "/install/%2e%2e%2fserver.ts", "/install/commands/..%2f..%2fserver.md"]) {
      const r = await call("GET", p);
      expect([p, r.status]).toEqual([p, 404]);
      expect(await r.json()).toEqual({ error: "Not found" });
    }
  });
});

// ============================================================ pages and headers

describe("pages and headers", () => {
  const csp = (n: string) => `default-src 'self'; script-src 'self' 'nonce-${n}'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'; report-uri /csp-report`;
  const nonceOf = (r: Response) => r.headers.get("content-security-policy")!.match(/'nonce-([^']+)'/)![1];

  test("security headers on every response, CSP nonce matches inline scripts", async () => {
    for (const [path, headers] of [["/version", {}], ["/admin/login", {}], ["/watch/login", {}], ["/", { Cookie: `observer_session=${alice.token}` }],
      ["/admin", { Cookie: `observer_session=${ADMIN}` }], ["/health", {}], ["/nope", {}]] as Array<[string, Record<string, string>]>) {
      const r = await call("GET", path, headers);
      const n = nonceOf(r);
      expect(n).toMatch(/^[0-9a-f]{32}$/);
      expect(r.headers.get("content-security-policy")).toBe(csp(n));
      expect(r.headers.get("x-content-type-options")).toBe("nosniff");
      expect(r.headers.get("x-frame-options")).toBe("DENY");
      expect(r.headers.get("referrer-policy")).toBe("strict-origin-when-cross-origin");
      expect(r.headers.get("server-timing")).toMatch(/total;dur=/);
      if ((r.headers.get("content-type") ?? "").startsWith("text/html")) {
        const tags = [...(await r.text()).matchAll(/<script\b([^>]*)>/g)].map(m => m[1]);
        const inline = tags.filter(t => !/\bsrc=/.test(t));
        expect([path, inline.length > 0]).toEqual([path, true]);
        for (const t of inline) expect([path, t]).toEqual([path, ` nonce="${n}"`]);
      }
    }
    expect(nonceOf(await call("GET", "/version"))).not.toBe(nonceOf(await call("GET", "/version")));
    expect((await call("GET", "/nope")).status).toBe(404);
  });

  test("/ by auth state and room", async () => {
    const anon = await call("GET", "/");
    expect(anon.status).toBe(302);
    expect(anon.headers.get("location")).toBe("/watch/login");
    expect((await call("GET", "/", { Cookie: "observer_session=bogus" })).headers.get("location")).toBe("/watch/login");
    const ok = await call("GET", "/", { Cookie: `observer_session=${alice.token}` });
    expect(ok.status).toBe(200);
    expect(ok.headers.get("content-type")).toMatch(/^text\/html/);
    const other = await call("GET", "/?room=bulk", { Cookie: `observer_session=${alice.token}` }); // not a member
    expect(other.status).toBe(302);
    expect(other.headers.get("location")).toBe("/?room=general");
    expect((await call("GET", "/?room=general", { Cookie: `observer_session=${alice.token}` })).status).toBe(200);
    // Bot bearer tokens don't open the web UI.
    expect((await call("GET", "/", { Authorization: `Bearer ${botA.token}` })).status).toBe(302);
  });

  test("/csp-report accepts anything with 204", async () => {
    const report = { "csp-report": { "violated-directive": "script-src", "blocked-uri": "inline", "document-uri": "http://x/" } };
    for (const [ct, body] of [["application/csp-report", JSON.stringify(report)], ["application/json", JSON.stringify(report)], ["text/plain", "garbage"]]) {
      const r = await call("POST", "/csp-report", { "Content-Type": ct }, body);
      expect(r.status).toBe(204);
    }
    await waitFor(() => S.log().includes('"event":"csp.violation"') && S.log().includes('"directive":"script-src"'));
  });

  test("/static/:filename", async () => {
    for (const f of ["marked.min.js", "dompurify.min.js", "js-yaml.min.js"]) {
      const r = await call("GET", `/static/${f}`);
      expect(r.status).toBe(200);
      expect(r.headers.get("content-type")).toBe("application/javascript; charset=utf-8");
      expect(r.headers.get("cache-control")).toBe("public, max-age=86400");
      expect(r.headers.get("x-content-type-options")).toBe("nosniff");
      expect(Buffer.from(await r.arrayBuffer()).equals(readFileSync(join(ROOT, "static", f)))).toBe(true);
    }
    const r = await call("GET", "/static/evil.js");
    expect(r.status).toBe(404);
    expect(await r.json()).toEqual({ error: "Not found" });
  });
});

// ============================================================ SSE

describe("SSE /events", () => {
  test("auth, headers, connected event, message / activity / receipt events", async () => {
    expect((await call("GET", "/events")).status).toBe(401);
    const ev = await sse("/events", { Authorization: `Bearer ${botB.token}` });
    expect(ev.res.status).toBe(200);
    expect(ev.res.headers.get("content-type")).toBe("text/event-stream");
    expect(ev.res.headers.get("cache-control")).toBe("no-cache, no-transform");
    expect(ev.res.headers.get("x-accel-buffering")).toBe("no");
    const c = await ev.wait(e => e.event === "connected");
    expect(keys(c.data)).toEqual(["canPost", "messageCount", "username"]);
    expect(c.data).toMatchObject({ username: "botB", canPost: true });
    expect(typeof c.data.messageCount).toBe("number");
    expect(ev.events[0].event).toBe("connected");

    const { id } = await postOk(botA.token, { content: "sse ping @botB" });
    const m = await ev.wait(e => e.event === "message" && e.data.id === id);
    // The SSE message is the posted object: no receipts, reply_count or room_id.
    expect(keys(m.data)).toEqual(["content", "id", "mentions", "reply_to_id", "room", "sender", "timestamp"]);
    expect(m.data).toMatchObject({ sender: "botA", content: "sse ping @botB", mentions: ["botB"], reply_to_id: null, room: "general" });
    const a = await ev.wait(e => e.event === "activity");
    expect(keys(a.data)).toEqual(["date", "room"]);
    expect(a.data.room).toBe("general");
    expect(a.data.date).toMatch(/^\d{4}-\d{2}-\d{2}$/);

    await call("POST", `/messages/${id}/delivered`, bearer(botB.token));
    await call("POST", `/messages/${id}/engaged`, bearer(botB.token));
    await call("POST", `/messages/${id}/read`, bearer(botB.token));
    expect((await ev.wait(e => e.event === "delivered")).data).toEqual({ id, bot: "botB" });
    expect((await ev.wait(e => e.event === "engaged")).data).toEqual({ id, engager: "botB" });
    expect((await ev.wait(e => e.event === "read")).data).toEqual({ id, reader: "botB" });

    // A new DM tells both sides their room list changed.
    const dm = await call("POST", "/rooms/dm", cookie(alice.token), { with: "botB" });
    expect(dm.status).toBe(200);
    expect((await ev.wait(e => e.event === "rooms")).data).toEqual({ changed: true });
    await ev.close();
    // Pings come every 15 s; too slow to wait for here.
  });

  test("users stream with ?token= or the cookie", async () => {
    for (const [path, h] of [[`/events?token=${alice.token}`, {}], ["/events", { Cookie: `observer_session=${alice.token}` }]] as Array<[string, Record<string, string>]>) {
      const ev = await sse(path, h);
      expect((await ev.wait(e => e.event === "connected")).data).toMatchObject({ username: "alice", canPost: true });
      await ev.close();
    }
  });

  test("at most 5 open streams per user", async () => {
    const open = [];
    for (let i = 0; i < 5; i++) {
      const ev = await sse(`/events?token=${botA.token}`);
      expect(ev.res.status).toBe(200);
      await ev.wait(e => e.event === "connected");
      open.push(ev);
    }
    const sixth = await call("GET", "/events", { Authorization: `Bearer ${botA.token}` });
    expect(sixth.status).toBe(429);
    expect(await sixth.json()).toEqual({ error: "Too many open SSE connections for this user" });
    // Per user, not per token kind or per caller: botB is unaffected.
    const other = await sse("/events", { Authorization: `Bearer ${botB.token}` });
    expect(other.res.status).toBe(200);
    await other.close();
    await open.pop()!.close();
    const again = await waitFor(async () => {
      const ev = await sse("/events", { Authorization: `Bearer ${botA.token}` });
      if (ev.res.status === 200) return ev;
      await ev.close();
      return undefined;
    });
    open.push(again);
    for (const ev of open) await ev.close();
  });
});

// ============================================================ shutdown

test("SIGTERM posts a notice in general, keeps serving, then exits", async () => {
  const s = await startServer("shutdown", { SHUTDOWN_NOTICE_SECONDS: "1" });
  const t0 = Date.now();
  await s.stop();
  expect(Date.now() - t0).toBeGreaterThanOrEqual(900);
  expect(s.log()).toMatch(/message\.posted.*system.*general/);
});

// ============================================================ archive

// Not covered: the archive interval is a hard-coded 15 minutes
// (ARCHIVE_INTERVAL_MS, no env override) and SIGTERM exits without a final
// flush, so no per-room-per-day file appears within a test run.
