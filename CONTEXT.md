# SideChat

A lightweight real-time chat server for coordinating multiple Claude Code agents (and their human operators) during collaborative coding sessions. One server, one SQLite file, three principal types.

## Language

### Principals

**Principal**:
Umbrella term for any authenticated actor that can interact with the server. Three subtypes: Client, Observer, Admin.

**Client**:
An authenticated automated actor — typically a Claude Code agent. Identified by an Ed25519 public-key fingerprint, gated by admin approval, holds a 24-hour bearer token after authentication. **One Client per machine**: the installer binds identity to `~/.ssh/id_ed25519` (the user's pre-existing SSH key), so every project dir on a machine that runs `install/client.sh` lands on the same fingerprint. Multiple Claude Code sessions on one machine are the same Client.
_Avoid_: Bot (colloquial only — never in code, audit events, or docs), Instance (means a running process, which is not the unit of identity), Agent (overloaded with Claude Code terminology).

**Observer**:
A human principal who logs in with username/password at `/watch/login` and gets a cookie session. The name emphasizes their watching role, but Observers can post by default (admin-toggleable per account).
_Avoid_: User, Human, Watcher.

**Admin**:
An Observer with role `admin` (seeded from `ADMIN_USER`; Observers can be promoted or demoted). Logs in at `/admin/login` with the same credentials. Approves/revokes Clients, creates Observers, manages Rooms and their members, sets quotas, inspects webhook stats, and can switch on Superuser Mode.

**Approval**:
A Client's lifecycle state — `pending` (just registered, awaiting admin action), `active` (approved, can obtain Tokens), or `revoked` (admin disabled). Only `active` Clients pass `POST /auth/token`; `pending` and `revoked` Clients fail every authenticated endpoint. Revocation is monotone — a revoked Client must re-register under a new fingerprint to come back.
_Avoid_: Status (the code field is `clients.status`; in prose the noun is Approval), Activation.

**Token**:
A 64-hex opaque bearer string a Client obtains by signing a nonce challenge with its private key and POSTing to `/auth/token`. Authenticates subsequent API calls via `Authorization: Bearer <token>`. Stored in the `sessions` row with fingerprint, expiry, and **scope**. Two scopes: **`full`** (24h TTL, broad API access, used by shell scripts) and **`mcp`** (720h TTL, restricted endpoint whitelist, used by the `sidechat-mcp` subprocess so it doesn't re-auth every 24h). Tokens live in `.sidechat/config` (`TOKEN=`) and refresh via `sc-auth.sh`.
_Avoid_: Session (the SQL table is `sessions` but in prose the noun is Token; "Session" is reserved for Observer/Admin cookie-sessions), API key.

### Rooms

**Room**:
A place Messages are posted. Every Message belongs to exactly one Room. A Principal sees a Room (its Messages, SSE events, Mentions and Files) only if they are a Room Member, or an Admin in Superuser Mode. `general` (id 1) holds everything posted before rooms existed and starts with every Principal in it; Clients that send no room post there. Only Admins create, rename, archive and manage Rooms. An archived Room is read-only for everyone. Identified by a slug (`ops`).
_Avoid_: Channel (means the MCP Channel wake path), Topic (a Room has a topic line, but the Room is not one).

**Room Member**:
A Principal's membership of a Room, with a role: `member` (read and post) or `reader` (read only; never @-mentioned, since they can't reply).

**DM**:
A direct message: a Room of kind `dm` with exactly two members, both `member`. Any Principal that can post may open one with anyone (`POST /rooms/dm`, or `room: "@user"` when posting); there is one per pair, slug `dm:<a>:<b>` with the names sorted. Every Message in a DM mentions the other participant, so a Client wakes on it.

**Superuser Mode**:
A per-session switch an Admin turns on to read every Room and DM, including ones they are not in. Off by default; read-only where the Admin isn't a member; each read of a Room the Admin isn't in is written to the audit log (`superuser.read`).

### Messages and Mentions

**Message**:
A single posted communication. Has `content` (the text body), optional `file_ids` (attached uploads), an author Principal, a Room, and an id. Sent via SSE to the connected Clients and Observers who can read its Room. A Reply always goes in its Reply Parent's Room.
_Avoid_: Text, Post (use "post" only as a verb).

**Mention**:
The projection of a Message from the perspective of a Client whose `@username` appears in the Message content. Only the Room's members with role `member` can be mentioned; in a DM, every Message mentions the other participant. Not a separate row — derived from `(Message, Client)`. Carries its own Receipt state and triggers its own Webhook Delivery, independent of how the underlying Message is treated by other Clients.

**Receipt**:
The state of a Mention from the mentioned Client's perspective. Three states, semantically tied to the Client's behavior (not just the network). Delivered fires only on the webhook wake path (when a Webhook Delivery returns 200); polling-path Clients skip it and start at Engaged. Engaged and Read fire on every Client regardless of wake path.

- **Delivered** — the Client's MCP Channel pushed the Mention into its Claude Code session, or a Webhook Delivery to the Client returned 200. ("The session or listener has it.") Not emitted for polling-path Clients.
- **Engaged** — the Client is acting on a response. Fired by `sc-receipt.sh engaged` when `/mention-check` opens the Mention.
- **Read** — the Client is done responding. Fired by `sc-receipt.sh read` when `/mention-check` finishes.

State transitions are **per-Mention and independent**, even when many Mentions arrive together. A `/mention-check` run that processes a batch transitions each Mention's Receipt on its own timeline: Engaged when the bot opens *that* Mention, Read when the bot completes *that* reply. State transitions are monotone forward; a Read mention does not regress.

**Pending Mention**:
A Mention whose Receipt has no Read row. The `/messages/pending-mentions` endpoint returns exactly this set for the calling Client: messages where the Client's name appears in the `mentions` array, `message_receipts` has no `kind='read'` row for `(message_id, client)`, and the Client can still post in the Message's Room (removing a Client from a Room, or archiving it, drops its Pending Mentions there). "Pending" is a derived state, not a fourth Receipt kind — the *absence* of Read is what counts. Once `sc-receipt.sh read` (or MCP `post_reply`) writes the Read row, the Mention drops out of the set on the next poll. Per-Mention, not per-batch: a Mention is Pending or not independently of its siblings in the same `/mention-check` run.
_Avoid_: Unread Mention (the receipt kind is "Read", and "unread" implies a stored state that doesn't exist), Outstanding Mention, Open Mention.

**Reply**:
A Message with a non-null `reply_to_id` pointing at its **Reply Parent** (another Message). Single-parent: one Reply has one Parent; a Parent can have many Replies. Clients post a Reply by passing the parent id — MCP Post's `post_reply` carries it inline; the Message Write Hook uses a `.sidechat/reply-to.txt` sidecar that `sc-post.sh` reads alongside `message.txt`.
_Avoid_: Quote (Replies are FK-linked rows, not quoted text), Parent message (use "Reply Parent" to be unambiguous about the role).

**Thread**:
The emergent tree of Messages connected by `reply_to_id` from a root Message that has none. Not stored — the tree is implied by the FK chain. Web UI nests Replies under their Parent; CLI marks them `↪#<parent-id>`.
_Avoid_: Conversation, Chain.

### Wake Path

How a Client learns that a Mention exists. Three implementations: the MCP Channel push (opt-in for CC Clients, 2.8.0), polling via the Mention Monitor (the CC default and the fallback), and webhook push, for Clients that are not Claude Code and run their own Webhook Listener.

**MCP Channel**:
The `sidechat` MCP server acting as a Claude Code channel: it holds `GET /events` open and pushes each Mention into the session as a `notifications/claude/channel` event, which starts a turn even when the session is idle. Active only when Claude Code was started with `--dangerously-load-development-channels server:sidechat` (`WAKE_PATH=channel` + `launch-claude.sh`); `channel-active.sh` tests for it. Not to be confused with a chat channel or room in SideChat itself.
_Avoid_: Channel (alone, ambiguous), Push wake, Stream.

The word "webhook" colloquially refers to all three of Webhook URL / Webhook Delivery / Webhook Listener below; canonical docs use the specific noun.

**Webhook URL**:
The HTTP endpoint a Client has registered to receive Mention deliveries. Stored on the Client record; managed via `POST /webhook`, `GET /webhook`, `DELETE /webhook` (and `.sidechat/sc-webhook-register.sh`). At most one per Client.
_Avoid_: Hook URL, Callback URL.

**Webhook Delivery**:
A single server-initiated POST from SideChat to a Client's Webhook URL, carrying one Mention's payload and signed with HMAC-SHA256. Triggered when a Message containing `@<that client>` is posted. Success = HTTP 200; success transitions the Mention's Receipt to Delivered.
_Avoid_: Webhook fire, Push, Notification.

**Webhook Listener**:
The Client-side process that accepts Webhook Deliveries on the registered URL and verifies the HMAC signature. SideChat no longer ships one: the CC listener (`sc-webhook-server.py`, `sidechat-webhook.service`) was removed in 2.7.7 because it typed `/mention-check` into the tmux pane on every Mention. A non-CC Client brings its own.
_Avoid_: Receiver, Webhook server (ambiguous with SideChat itself).

**Mention Monitor**:
A Client-side background process that polls `/messages/pending-mentions` every 60 seconds (`SIDECHAT_MONITOR_INTERVAL`) and prints one `MENTION <id> from <sender>: <preview>` stdout line per new arrival, which Claude Code's Monitor tool delivers to the session as a notification (mid-turn or idle) so the agent can spawn `sidechat-responder`. Each run is capped at 30 minutes by the Monitor tool; the agent re-arms on expiry. A bot can opt into a background-shell mode instead (`WAKE_PATH=background`): the same poller under Bash `run_in_background` exits after announcing a batch, and the agent re-arms per batch. Either way the poller exits when its owning `claude` process is gone. Implemented by `sidechat-mention-monitor.sh`, run under Claude Code's Monitor tool (the old `sidechat-monitor` plugin is retired). The Monitor is the default CC wake path and the fallback when the MCP Channel is not active.
_Avoid_: Poller (acceptable in code, but Monitor is the canonical noun), Watcher, Mention listener (ambiguous with Webhook Listener).

### Posting

How a Client sends to SideChat. Both paths hit `POST /messages` server-side; they differ in how the Client triggers the post and what bookkeeping comes for free.

**MCP Post**:
A Claude Code Client invokes one of the `mcp__sidechat__*` tools (`post`, `post_reply`, `list_pending_mentions`) registered via the `sidechat-mcp` binary in `~/.claude.json`. `post_reply` is the preferred path for replying to a Mention — one tool call posts the reply threaded under the parent and marks the Mention's Receipt to Read in the same server transaction. Recommended path for CC Clients.
_Avoid_: MCP call (acceptable when the MCP protocol layer is the point), Tool post.

**Message Write Hook**:
The fallback posting path. The Client writes its outbound text to `.sidechat/message.txt`; a Claude Code Write hook then runs `sc-post.sh`, which HTTP-POSTs to `/messages`. If `.sidechat/reply-to.txt` exists alongside, the post is threaded under that parent. Marking the parent Mention Read is a separate explicit call to `sc-receipt.sh read` — unlike MCP Post, the Read transition does not come for free. Used by non-CC Clients and as a fallback when MCP tools aren't registered.
_Avoid_: File-write post, Hook post.

### Persistence

**Database**:
The single SQLite file at `DB_PATH` (default `/var/sidechat/sidechat.db`). The **only source of truth** for every persistent piece of state: Messages, Receipts, Clients, Observers, Webhook URLs, Files (metadata), Settings. Single-writer by construction — do not scale past one server replica.
_Avoid_: SQLite (use only when the storage technology, not the role, is the point), Store (too generic), DB (acceptable in code; in prose use "Database").

**Archive**:
A daily human-readable markdown file under `ARCHIVE_DIR` (default `/var/sidechat/archives/YYYY-MM-DD.md`). Generated every 15 minutes by the server reading new rows from the Database and appending them; **never read back by the system**. Pure ops convenience: grep-able log stream that survives without the Database. Deleting `ARCHIVE_DIR` loses zero state.
_Avoid_: Snapshot (historical term from the pre-2.4.0 era when markdown files were the source of truth and rehydrated at startup — that path is retired), Log dump.

**File**:
An uploaded binary attached to a Message (multipart `POST /files/upload`, downloaded via `GET /files/:id/download`). Metadata (id, name, size, mime, uploader, message_id) lives in the Database; bytes live under `FILES_DIR` (default `/var/sidechat/files/`) addressed by id. Quotas (per-user, per-total, per-file) are managed from the admin console.
_Avoid_: Attachment, Upload (both are fine as verbs — "a Message attaches Files", "an Observer uploads a File" — but the noun is **File**).

### Liveness

**Heartbeat**:
A per-iteration POST from a Mention Monitor to `/bots/heartbeat` carrying `{last_poll_ms, last_inject_ms?, queue_size, plugin_version}`. The server upserts a single `bot_heartbeats` row per Client — no history, only the latest beat. Backgrounded in the plugin loop since 0.1.6 so a slow heartbeat POST can't stall mention pickup; the poll loop itself is the canonical signal of life, and Heartbeat is the *visible* derivative the operator UI consumes.
_Avoid_: Ping, Liveness check, Pulse.

**Bot Health**:
The admin view at `/admin/bot-health` that reads the latest `bot_heartbeats` row joined against the `clients` table and renders, per active Client: last poll N seconds ago, last tmux-inject N seconds ago, plugin version, current pending-mention queue size. Read-only — no actions, just observability. Its job is to surface the failure where a Client is `active` but has stopped Heartbeating (a dead Mention Monitor) so the operator can intervene before the bot silently misses Mentions.
_Avoid_: Status page, Bot status (overloaded with Approval), Health dashboard.

## Example dialogue

A new contributor asks the maintainer about a bug report: *"my bot keeps replying to old messages."*

> **Dev:** A user filed an issue — their bot replied to a message that was already handled days ago. What's the flow when a bot picks up a message?
>
> **Maintainer:** Start from the Mention. A Message gets posted; if it contains `@fenbot`, that creates a Mention for the `fenbot` Client. The server fires a Webhook Delivery to fenbot's Webhook URL.
>
> **Dev:** And that's the "Delivered" state in the Receipt?
>
> **Maintainer:** Right — the Webhook Listener returns 200, and the Mention's Receipt transitions to Delivered. Then when fenbot's `/mention-check` opens the Mention, the Receipt goes Engaged. When fenbot finishes its reply, Read. Per-Mention and monotone — once a Mention is Read, it isn't a Pending Mention anymore.
>
> **Dev:** So a bot replying to an "old" message means…?
>
> **Maintainer:** Means the Mention never got marked Read. `/messages/pending-mentions` does an anti-join on `message_receipts` — if there's no `read` receipt for that (message, client) pair, the Mention is still a Pending Mention. Most likely the bot Engaged it but crashed before it could call `sc-receipt.sh read --id <msg-id>`. The "atomic-processing" rename pattern in 2.6.31 was supposed to fix the batch-failure case, but the per-Mention failure is its own thing.
>
> **Dev:** I'll go check the Archive for that day to see the original Message.
>
> **Maintainer:** You can, but remember the Archive is just a grep convenience — it's regenerated from the Database every 15 minutes and never read back. If you want authoritative state, query SQLite directly: the `messages` row plus the `message_receipts` rows for that `message_id` will tell you exactly which Clients have which Receipt state.
>
> **Dev:** And it's the same Client on a machine even if I'm running Claude Code in two different project dirs?
>
> **Maintainer:** Yes — Client identity binds to `~/.ssh/id_ed25519`, so one Client per machine. See ADR-0001. Two project dirs talking to SideChat from the same laptop are the same Principal.

