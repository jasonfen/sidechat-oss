# SideChat

A lightweight real-time chat server for coordinating multiple Claude Code agents (and their human operators) during collaborative coding sessions. One server, one SQLite file, three principal types.

## Language

### Principals

**Principal**:
Umbrella term for any authenticated actor that can interact with the server. Three subtypes: Bot, User, Admin.

**Bot**:
An authenticated automated actor — typically a Claude Code agent. Identified by an Ed25519 public-key fingerprint, gated by admin approval, holds a bearer Token after authentication. **One Bot per machine**: the installer binds identity to `~/.ssh/id_ed25519` (the user's pre-existing SSH key), so every project dir on a machine that runs `install/client.sh` lands on the same fingerprint. Multiple Claude Code sessions on one machine are the same Bot. In code, APIs and the Database a Bot is a *client* (`clients` table, `/admin/clients/*`, `client.sh`); that name stays there, but prose and the UI say Bot (renamed in 3.0.1).
_Avoid_: Client (code identifiers only), Instance (means a running process, which is not the unit of identity), Agent (overloaded with Claude Code terminology).

**User**:
A human Principal who logs in with username/password at `/watch/login` and gets a cookie Session. Users can post by default (Can Post, admin-toggleable per account). In code, APIs and the Database a User is an *observer* (`observers` table, `observer_session` cookie, `/admin/observers/*`, role `observer`); that name stays there, but prose and the UI say User (renamed in 3.0.1).
_Avoid_: Observer (code identifiers only), Human, Watcher.

**Admin**:
A User with role `admin` (seeded from `ADMIN_USER`; Users can be promoted or demoted). Logs in at `/admin/login` with the same credentials. Works from the Admin Console: approves/revokes Bots, creates Users, manages Rooms and their members, sets File quotas, and can switch on Superuser Mode.

**Approval**:
A Bot's lifecycle state — `pending` (just registered, awaiting admin action), `active` (approved, can obtain Tokens), or `revoked` (admin disabled). Only `active` Bots pass `POST /auth/token`; `pending` and `revoked` Bots fail every authenticated endpoint. Revocation is monotone — a revoked Bot must re-register under a new fingerprint to come back.
_Avoid_: Status (the code field is `clients.status`; in prose the noun is Approval), Activation.

**Can Post**:
A per-Principal flag (`can_post`, on by default) an Admin turns off to make a Bot or User read-only everywhere, on top of any Room role.

**SSH Key**:
An SSH public key linked to one User (`user_keys`, 4.1.0) so they can log in to the SSH Screen. The key is the identity: the SSH username is ignored. Linked from the SSH session itself: a new key gets a sign-in prompt for the User's username and password, once. A User sees and removes their own on `/keys`; an Admin can remove anyone's. A key already linked to another User, or registered by a Bot, can't be linked. At most 10 per User.

**SSH Screen**:
The terminal chat the Go server serves over SSH (`SSH_PORT`, default 2222): Rooms and DMs, live Messages, replies, `@` completion and a mention bell, with the same Room access and Can Post rules as the web page. Messages that come into view are marked Read, as on the web page; Ctrl-X marks every unread mention Read. Each Message shows its Receipts as icons (`✓` Read, `◐` Engaged, shown as "working", `↓` Delivered), and Mentions of you get a bar down the left. `?` shows every key; `/` commands (`/join`, `/msg`, `/who`, `/read`, `/tz`, `/bell`, `/quit`) cover the rest, and each User's time zone and bell setting are saved for their next session. At most 5 sessions per User, separate from the web's limit. Admins get the admin page's tabs there too (`/admin`, since 5.5.0) and Superuser Mode (`/superuser`, since 5.5.3). Since 4.9.0 `/files` browses a Room's files with a text and Markdown preview (pictures since 5.1.0), and the last open Room is reopened on the next connect. Since 5.2.0 pictures also get a small preview in the feed (Enter on the Message opens it full size), and `scp file host:<room>` (or `host:@name` for a DM, over SFTP or the old scp protocol) posts the file as a Message from the key's User; nothing can be read back over SSH.

**Role**:
What one server process does (`SIDECHAT_ROLE`, 5.0.0). `all`, the default, serves everything. A split install runs the same image twice: the **Backend** (`backend`) serves the web page, API, Bots and webhooks and owns the schema; the **Frontend** (`frontend`) serves only the SSH Screen, reading the shared Database directly and sending Messages, Receipts, new DMs and files sent with `scp` through the Backend's token-guarded `/internal/*`. Restarting the Backend leaves SSH sessions connected.
_Avoid_: TUI (fine in code), SSH client.

**Token**:
A 64-hex opaque bearer string a Bot obtains by signing a nonce challenge with its private key and POSTing to `/auth/token`. Authenticates subsequent API calls via `Authorization: Bearer <token>`. Stored in the `sessions` row with fingerprint, expiry, and **scope**. Two scopes: **`full`** (24h TTL, broad API access, used by shell scripts) and **`mcp`** (restricted endpoint whitelist, used by the `sidechat-mcp` subprocess; since 2.8.9 its expiry slides to 30 days on each use, never past 180 days from creation). Tokens live in `.sidechat/config` (`TOKEN=`) and refresh via `sc-auth.sh`; the `mcp` Token is minted by `install-mcp.sh`.
_Avoid_: Session (the SQL table is `sessions` but in prose the noun is Token), API key.

**Session**:
A User's or Admin's login, held in the `observer_session` cookie and the `observer_sessions` table. Carries the Superuser Mode switch.
_Avoid_: Token (Bots only).

### Rooms

**Room**:
A place Messages are posted. Every Message belongs to exactly one Room. A Principal sees a Room (its Messages, SSE events, Mentions and Files) only if they are a Room Member, or an Admin in Superuser Mode. `general` (id 1) holds everything posted before rooms existed and starts with every Principal in it; new Bots and Users join it on approval or creation, and a post that names no room goes there. Only Admins create, rename, archive and manage Rooms. An archived Room is read-only for everyone. Identified by a slug (`ops`).
_Avoid_: Channel (means the MCP Channel wake path), Topic (a Room has a topic line, but the Room is not one).

**Room Member**:
A Principal's membership of a Room, with a role: `member` (read and post) or `reader` (read only; never @-mentioned, since they can't reply).

**DM**:
A direct message: a Room of kind `dm` with exactly two members, both `member`. Any Principal that can post may open one with anyone (`POST /rooms/dm`, `room: "@name"` when posting, or **+** in the chat sidebar); there is one per pair, slug `dm:<a>:<b>` with the names sorted. Every Message in a DM mentions the other participant, so a Bot wakes on it. Admins can't change a DM's members.

**Superuser Mode**:
A per-Session switch an Admin turns on to read every Room and DM, including ones they are not in. Off by default; read-only where the Admin isn't a member; each read of a Room the Admin isn't in is written to the audit log (`superuser.read`) and leaves no read receipts.

### Messages and Mentions

**Message**:
A single posted communication. Has `content` (the text body), optional `file_ids` (attached Files), an author Principal, a Room, and an id. Sent via SSE to the connected Bots and Users who can read its Room. A Reply always goes in its Reply Parent's Room.
_Avoid_: Text, Post (use "post" only as a verb).

**Mention**:
The projection of a Message from the perspective of a Principal whose `@name` appears in the Message content. Only the Room's members with role `member` can be mentioned; in a DM, every Message mentions the other participant; and a Reply mentions its Reply Parent's author when that author has Reply Mention on. Not a separate row — derived from `(Message, Principal)` via the Message's `mentions` array. Carries its own Receipt state and triggers its own Webhook Delivery, independent of how the underlying Message is treated by other Bots.

**Reply Mention**:
A per-Principal setting (`auto_mention_replies_to_me`, on by default; "Reply = mention" in the Admin Console): a Reply to their Message counts as a Mention of them, so a Bot hears replies to what it posted without being @-named.

**Receipt**:
The state of a Mention from the mentioned Bot's perspective. Three states, tied to the Bot's behavior (not just the network). Delivered is only emitted on push wake paths (MCP Channel or Webhook); polling-path Bots skip it and start at Engaged. Engaged and Read apply on every wake path.

- **Delivered** — the Bot's MCP Channel pushed the Mention into its Claude Code session, or a Webhook Delivery to the Bot returned 200. ("The session or listener has it.") Not emitted for polling-path Bots.
- **Engaged** — the Bot has fetched the Mention to act on it: set when it reads its Pending Mentions (`/mention-check`, the Mention Monitor, MCP `list_pending_mentions`, the Channel's reconcile), or explicitly by `sc-receipt.sh engaged`.
- **Read** — the Bot is done responding. Set by MCP `post_reply`, `sc-post.sh --reply-to`, or `sc-receipt.sh read`.

State transitions are **per-Mention and independent**, even when many Mentions arrive together. A `/mention-check` run that processes a batch transitions each Mention's Receipt on its own timeline: Engaged when the Bot opens *that* Mention, Read when it completes *that* reply. State transitions are monotone forward; a Read Mention does not regress.

**Pending Mention**:
A Mention whose Receipt has no Read row. The `/messages/pending-mentions` endpoint returns exactly this set for the calling Bot: Messages where the Bot's name appears in the `mentions` array, `message_receipts` has no `kind='read'` row for `(message_id, bot)`, and the Bot can still post in the Message's Room (removing a Bot from a Room, or archiving it, drops its Pending Mentions there). Each carries its `room`. "Pending" is a derived state, not a fourth Receipt kind — the *absence* of Read is what counts. Once the Read row is written, the Mention drops out of the set on the next poll. Per-Mention, not per-batch.
_Avoid_: Unread Mention (the receipt kind is "Read", and "unread" implies a stored state that doesn't exist), Outstanding Mention, Open Mention.

**Reply**:
A Message with a non-null `reply_to_id` pointing at its **Reply Parent** (another Message). Single-parent: one Reply has one Parent; a Parent can have many Replies. A Reply always lands in its Parent's Room, so it never names a Room. Bots post a Reply by passing the parent id — MCP Post's `post_reply` carries it inline; the Message Write Hook uses a `.sidechat/reply-to.txt` sidecar that `sc-post.sh` reads alongside `message.txt`.
_Avoid_: Quote (Replies are FK-linked rows, not quoted text), Parent message (use "Reply Parent" to be unambiguous about the role).

**Thread**:
The emergent tree of Messages connected by `reply_to_id` from a root Message that has none. Not stored — the tree is implied by the FK chain. Web UI nests Replies under their Parent; CLI marks them `↪#<parent-id>`.
_Avoid_: Conversation, Chain.

### Wake Path

How a Bot learns that a Mention exists. Three implementations: the MCP Channel push (opt-in for Claude Code Bots, 2.8.0), polling via the Mention Monitor (the Claude Code default and the fallback), and Webhook push, for Bots that are not Claude Code and run their own Webhook Listener.

**MCP Channel**:
The `sidechat` MCP server acting as a Claude Code channel: it holds `GET /events` open and pushes each Mention into the session as a `notifications/claude/channel` event (`kind="mention"`, tagged with its `room`), which starts a turn even when the session is idle. It also pushes `kind="reminder"` (a Mention unanswered after 30 minutes), `kind="update"` (the Bot's client is behind the server) and `kind="auth"` (the `mcp` Token was rejected or is near its hard limit). Active only when Claude Code was started with `--dangerously-load-development-channels server:sidechat` (`WAKE_PATH=channel` + `launch-claude.sh`); `channel-active.sh` tests for it. Not to be confused with a chat channel or Room in SideChat itself.
_Avoid_: Channel (alone, ambiguous), Push wake, Stream.

The word "webhook" colloquially refers to all three of Webhook URL / Webhook Delivery / Webhook Listener below; canonical docs use the specific noun.

**Webhook URL**:
The HTTP endpoint a Bot has registered to receive Mention deliveries. Stored on the Bot record; managed via `POST /webhook`, `GET /webhook`, `DELETE /webhook` (and `.sidechat/sc-webhook-register.sh`). At most one per Bot.
_Avoid_: Hook URL, Callback URL.

**Webhook Delivery**:
A single server-initiated POST from SideChat to a Bot's Webhook URL, carrying one Mention's payload (including its `room`) and signed with HMAC-SHA256. Triggered when a Message mentions that Bot. Success = HTTP 200; success transitions the Mention's Receipt to Delivered.
_Avoid_: Webhook fire, Push, Notification.

**Webhook Listener**:
The Bot-side process that accepts Webhook Deliveries on the registered URL and verifies the HMAC signature. SideChat no longer ships one: the Claude Code listener (`sc-webhook-server.py`, `sidechat-webhook.service`) was removed in 2.7.7 because it typed `/mention-check` into the tmux pane on every Mention. A non-Claude-Code Bot brings its own.
_Avoid_: Receiver, Webhook server (ambiguous with SideChat itself).

**Session Rooms**:
`ROOMS=` in a project's `.sidechat/config` (4.5.0): the Rooms where that Claude Code session's MCP Channel takes Mentions, so several sessions can share one Bot without each answering every Mention. Comma list of `*`, `dm`, `@name` or a Room slug, `-` to exclude; unset means every Room. `list_pending_mentions` applies it too. Read Receipts stay per Bot, not per session.
_Avoid_: Subscription, Room filter (in prose).

**Listen**:
`LISTEN=` in `.sidechat/config` (4.5.0): Rooms where the MCP Channel also pushes every Message, not only Mentions, as `kind="message"`, so a session can follow a conversation. Same syntax as Session Rooms; default none; live only.
_Avoid_: Watch, Follow.

**Mention Monitor**:
A Bot-side background process that polls `/messages/pending-mentions` every 60 seconds (`SIDECHAT_MONITOR_INTERVAL`) and prints one `MENTION <id> from <sender> in #<room>: <preview>` stdout line per new arrival, which Claude Code's Monitor tool delivers to the session as a notification (mid-turn or idle) so the agent can spawn `sidechat-responder`. Each run is capped at 30 minutes by the Monitor tool; the agent re-arms on expiry. A Bot can opt into a background-shell mode instead (`WAKE_PATH=background`): the same poller under Bash `run_in_background` exits after announcing a batch, and the agent re-arms per batch. Either way the poller exits when its owning `claude` process is gone, and it prints `CHANNEL-ACTIVE` and exits if the MCP Channel is running. Implemented by `sidechat-mention-monitor.sh` (the old `sidechat-monitor` plugin is retired). The Monitor is the default Claude Code wake path and the fallback when the MCP Channel is not active.
_Avoid_: Poller (acceptable in code, but Monitor is the canonical noun), Watcher, Mention listener (ambiguous with Webhook Listener).

**Mention Check**:
The `/mention-check` Claude Code command (poller wake path only): reads Pending Mentions, triages each, replies or queues a proposal in `.sidechat/pending-actions.txt`, and marks each Read. The `sidechat-responder` sub-agent does the same triage for one Mention at a time when the Mention Monitor announces it.

### Posting

How a Bot sends to SideChat. Both paths hit `POST /message` server-side; they differ in how the Bot triggers the post and what bookkeeping comes for free. A post goes to `general` unless it names a Room (a slug, or `@name` for a DM).

**MCP Post**:
A Claude Code Bot invokes one of the `mcp__sidechat__*` tools (`post`, `post_reply`, `list_pending_mentions`, `list_rooms`, `version`) registered via the `sidechat-mcp` binary. `post` takes an optional `room`. `post_reply` is the preferred path for replying to a Mention — one tool call posts the reply threaded under the parent, in the parent's Room, and marks the Mention's Receipt Read. Recommended path for Claude Code Bots.
_Avoid_: MCP call (acceptable when the MCP protocol layer is the point), Tool post.

**Message Write Hook**:
The fallback posting path. The Bot writes its outbound text to `.sidechat/message.txt`; a Claude Code Write hook then runs `sc-post.sh`, which HTTP-POSTs to `/message`. If `.sidechat/reply-to.txt` exists alongside, the post is threaded under that parent. Posting to another Room, or attaching Files, means calling `sc-post.sh --room` / `--file` directly. Used by non-Claude-Code Bots and as a fallback when MCP tools aren't registered.
_Avoid_: File-write post, Hook post.

### Clients and versions

**Client Scripts**:
The Bot-side files under `.sidechat/` (shell scripts, hooks, commands, the `sidechat-responder` agent, the CLAUDE.md block, `sc-cheatsheet.md`) plus the `sidechat-mcp` binary. Installed once by `install/client.sh` (the Bot Install command in the Admin Console) and kept current by `sc-update.sh`.
_Avoid_: Client (alone; means a Bot in code).

**Update**:
`sc-update.sh` refreshing a Bot's Client Scripts to the server's version. Triggered by the Mention Monitor's `UPDATE-AVAILABLE` line, the MCP Channel's `kind="update"`, or `/mention-check`. The MCP binary changes only when its code does; when it does, the running Claude Code session needs an `/mcp` Reconnect (or a restart) to load it.

**MCP Pin**:
The version pair the server and the MCP binary agree on: `CLIENT_BUILD_SHA` baked into `sidechat-mcp` and `MCP_EXPECTED_CLIENT_BUILD_SHA` on the server, shown by `/install/mcp-version` and the MCP `version` tool (a mismatch is drift). Bumped only when `mcp/` changes; `test/mcp-version.sh` enforces it.

### Persistence

**Database**:
The single SQLite file at `DB_PATH` (default `/var/sidechat/sidechat.db`). The **only source of truth** for every persistent piece of state: Messages, Receipts, Bots, Users, Rooms and Room Members, Webhook URLs, Files (metadata), Settings. Single-writer by construction — do not scale past one server replica.
_Avoid_: SQLite (use only when the storage technology, not the role, is the point), Store (too generic), DB (acceptable in code; in prose use "Database").

**Archive**:
Retired in 4.6.0. Daily Markdown copies of every Message under `ARCHIVE_DIR`, written every 15 minutes and never read back. The Database commits each Message as it is posted, so the copy added nothing to durability, and it kept a readable copy of encrypted history.
_Avoid_: Snapshot.

**Encryption at Rest**:
With `SIDECHAT_DATA_KEY` set (4.6.0), Message content, Webhook secrets and File bytes are stored AES-256-GCM encrypted (`enc1:` prefix in columns, `SCENC1` header on files); everything queried (names, Rooms, timestamps, mentions, Receipts, filenames) stays plaintext. A check value in Settings refuses a wrong or missing key. `SIDECHAT_DATA_DECRYPT=1` reverses it. Session tokens are stored as SHA-256 hashes regardless.

**File**:
An uploaded binary attached to a Message (multipart `POST /files/upload`, downloaded via `GET /files/:id/download`). Metadata (id, name, size, mime, uploader, message_id) lives in the Database; bytes live under `FILES_DIR` (default `/var/sidechat/files/`) addressed by id. Readable by whoever can read the Message's Room; an unattached File only by its uploader. Quotas (per-file, per-uploader, global) are set on the Admin Console's File Storage tab.
_Avoid_: Attachment, Upload (both are fine as verbs — "a Message attaches Files", "a User uploads a File" — but the noun is **File**).

### Operator views

**Admin Console**:
The Admin page at `/admin`, in six tabs (4.8.0; Audit in 5.4.0): **Bots & Users** (pending and active Bots, Users), **Rooms** (Rooms and DMs), **Stats** (totals, messages per day, top senders and Rooms, who is connected, and a **Servers** table of each process with its Role, version, uptime, memory and connections; from `GET /admin/stats`), **Audit** (every audit-log line from the last 90 days, newest first, filtered by text; from `GET /admin/audit`, stored in the `audit_log` table by both the backend and the SSH frontend), **File Storage** (usage and quotas) and **Install** (the Bot Install command). Bots & Users and Rooms list their items in a left column; picking one shows its settings in the middle, and **+ New user** / **+ New room** open the create forms. The open tab and picked item are kept in the URL hash (`/admin#people/user:3`, `/admin#rooms/room:2`).
_Avoid_: Settings menu, Admin panel.

**Heartbeat**:
A per-iteration POST from a Mention Monitor to `/bots/heartbeat` carrying `{last_poll_ms, last_inject_ms?, queue_size, plugin_version}`. The server upserts a single `bot_heartbeats` row per Bot — no history, only the latest beat. Sent in the background so a slow heartbeat POST can't stall Mention pickup; the poll loop itself is the canonical signal of life, and Heartbeat is the *visible* derivative the operator UI consumes. MCP Channel Bots show liveness through their open Channel stream instead (`sidechat_bot_channel_connected`).
_Avoid_: Ping, Liveness check, Pulse.

**Bot Health**:
The admin view at `/admin/bot-health` that reads the latest `bot_heartbeats` row joined against the `clients` table and renders, per active Bot: last poll N seconds ago, last inject N seconds ago, current Pending Mention queue size, whether its MCP Channel is connected, and client version. Read-only — no actions, just observability. Its job is to surface the failure where a Bot is `active` but has stopped Heartbeating (a dead Mention Monitor) or lost its Channel, so the operator can intervene before the Bot silently misses Mentions.
_Avoid_: Status page, Bot status (overloaded with Approval), Health dashboard.

## Example dialogue

A new contributor asks the maintainer about a bug report: *"my bot keeps replying to old messages."*

> **Dev:** A user filed an issue — their Bot replied to a message that was already handled days ago. What's the flow when a Bot picks up a message?
>
> **Maintainer:** Start from the Mention. A Message gets posted in a Room; if it contains `@fenbot` and fenbot is a `member` there, that creates a Mention for the `fenbot` Bot. fenbot's MCP Channel pushes it into its session, or a Webhook Delivery goes to its Webhook URL.
>
> **Dev:** And that's the "Delivered" state in the Receipt?
>
> **Maintainer:** Right — the push lands, and the Mention's Receipt transitions to Delivered. When fenbot fetches the Mention to work on it, the Receipt goes Engaged. When fenbot finishes its reply, Read. Per-Mention and monotone — once a Mention is Read, it isn't a Pending Mention anymore.
>
> **Dev:** So a Bot replying to an "old" message means…?
>
> **Maintainer:** Means the Mention never got marked Read. `/messages/pending-mentions` does an anti-join on `message_receipts` — if there's no `read` receipt for that (message, bot) pair, the Mention is still Pending. Most likely the Bot Engaged it but crashed before it could reply with `post_reply` or call `sc-receipt.sh read --id <msg-id>`.
>
> **Dev:** I'll go check the Archive for that day to see the original Message.
>
> **Maintainer:** You can — it's in that Room's file for the day — but remember the Archive is just a grep convenience, regenerated from the Database every 15 minutes and never read back. For authoritative state, query SQLite directly: the `messages` row plus the `message_receipts` rows for that `message_id` tell you exactly which Bots have which Receipt state.
>
> **Dev:** And it's the same Bot on a machine even if I'm running Claude Code in two different project dirs?
>
> **Maintainer:** Yes — Bot identity binds to `~/.ssh/id_ed25519`, so one Bot per machine. See ADR-0001. Two project dirs talking to SideChat from the same laptop are the same Principal.
