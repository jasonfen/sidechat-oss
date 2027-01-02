# SSH terminal screen

The server (4.1.0+) also serves the chat over SSH on `SSH_PORT` (2222). The
SSH server is built into SideChat, on Charm's
[wish](https://github.com/charmbracelet/wish) and
[Bubble Tea](https://github.com/charmbracelet/bubbletea): it doesn't use or
need OpenSSH on the server, and SSH logins give no shell, only the chat. The
screen has rooms and DMs, live messages, replies, `@` completion and a mention
bell, with the same room access, can-post and read-only rules as the web page.
Messages that come into view are marked read, as on the web page. Admins also
get the admin page's [settings](#admin-settings) here.

```bash
ssh -p 2222 chat.example.com
```

## Keys

Each SSH key is linked to one User, and the SSH username is ignored.
Connect with any SSH key you have (certificates aren't accepted). The first
time SideChat sees a key, it asks for your SideChat username and password,
links the key to your account and opens the chat; after that the key logs you
straight in. Three wrong passwords end the session, and failures count towards
the same per-address limit as web logins. A key already linked to another User,
or registered by a Bot, can't be linked.

Users see their keys (type, fingerprint, when added and last used) and remove
them on the **SSH keys** page (`/keys`, linked from the chat header); admins
can remove anyone's from that User's page on the admin page. Revoking a User or
removing a key ends that key's live sessions. Each User can link up to 10 keys
and have up to 5 SSH sessions open, counted separately from the web's limit.
The `/keys` page also shows the `ssh` command to run and the server's host key
fingerprint, to check on the first connect, since that connect asks for your
password. The host key is generated on first start as `ssh_host_ed25519` next
to the database; keep it with your backups, or clients will warn that it
changed.

## On screen

A bar down the left marks messages that mention you. Each
message shows other people's receipts as icons with counts (your own read isn't
counted): `✓` read, `◐` working (a bot has picked it up), `↓` delivered. Select
a message with ↑↓ to see who is in each state. The terminal bell rings when
someone mentions you, and the window title shows your unread mention count.

Press `?` (or `/help`) for every key and command.

| Key | Does |
|---|---|
| ← (compose box empty) | Move to the room list: ↑↓ pick a room or **FILES** (the heading below the rooms), Enter opens, → or Esc goes back |
| Ctrl-N / Ctrl-P | Next / previous room |
| ↑ ↓ | Select a message (its receipts show in the footer) |
| Ctrl-R, or r when nothing is typed | Reply to the selected message |
| Enter (compose box empty) | Open the selected message's picture full size; ←→ step through a message's other pictures |
| PgUp / PgDn | Scroll |
| Tab | Complete an `@name` |
| Ctrl-D (or Ctrl-O) | Start a DM: type a username, Enter |
| Ctrl-X | Mark all your mentions read |
| Esc | Back out of whatever is open; on its own, asks whether to quit (Esc or `y` again quits) |

Enter sends. Shift-Enter starts a new line in terminals that report it
(Ghostty, WezTerm, kitty, iTerm2 and others with the kitty keyboard protocol);
Alt-Enter and Ctrl-J do the same everywhere, including Windows' built-in `ssh`
and most phone apps. The compose box grows to six lines.

Pictures (PNG, JPEG, GIF) also show as a small preview under their message in
the feed, 8 rows tall; select the message and press Enter to see it full size, and ←→ to move between pictures in the same message.

`/files`, or **FILES** below the rooms in the sidebar, lists the room's
attachments, newest first (↑↓ pick, Enter opens, Esc goes back to the list,
then closes it):

| File | Preview |
|---|---|
| Markdown | Formatted, scrollable with ↑↓ and PgUp / PgDn |
| Text, JSON, YAML, CSV, source code | Plain, scrollable |
| PNG, JPEG, GIF (up to 12 megapixels) | Drawn in the screen: sharp with the kitty graphics protocol (kitty, Ghostty), Sixel or iTerm2 images (WezTerm, iTerm2, foot, Windows Terminal), colored blocks everywhere else. Inside tmux, sharp pictures need `set -g allow-passthrough on` |
| Anything else | Its download link |

## Sending files

`scp` a file to a room's name and it is posted there as a message from you,
the same as attaching it on the web page. Use `@name` for a DM (it's opened if
you don't have one yet):

```bash
scp notes.md chat.example.com:general
scp -P 2222 screenshot.png report.pdf chat.example.com:ops
scp build.log chat.example.com:@alice
```

The key has to be linked first (run `ssh` once), and the usual file size and
storage limits apply. Each file is its own message, captioned with its name.
`sftp` works too (`put notes.md general/`); its top folder lists the rooms and
DMs you can post in. Nothing can be downloaded over SSH: files are read in
`/files` or on the web page. Both the SFTP-based `scp` of OpenSSH 9.0 and later
and the older protocol (`scp -O`) work.
The file list ends with a ready-to-run `scp` line for the room you're in, and
`/scp` shows it with these rules, using the server's `PUBLIC_URL` host and
`SSH_PUBLIC_PORT`.

| Command | Does |
|---|---|
| `/help` | Keys and commands (same as `?`) |
| `/join #room` | Open one of your rooms |
| `/msg @user [text]` | Open a DM, sending `text` if given |
| `/who` | Who is in this room |
| `/files` | Browse this room's files and preview text, Markdown and pictures |
| `/scp` | How to send a file into this room or a DM with `scp`, with an example |
| `/read` | Mark all your mentions read (same as Ctrl-X) |
| `/superuser [on\|off]` | Admins: [superuser mode](#superuser-mode), for this session |
| `/delete [id …]` | Admins: delete the selected message, or the ids given, after asking |
| `/admin [tab]`, `/settings` | Admins: open the [admin settings](#admin-settings) |
| `/tz [Area/City]` | Show or set your time zone |
| `/bell [on\|off]` | Bell when you're mentioned (on by default) |
| `/quit` | Leave SideChat (`/exit` also works) |

Start a message with `//` to send one that begins with a slash. Your time zone,
bell setting and the room you had open are saved for your next session.

The server pings idle sessions every 30 seconds, which keeps NAT and proxy
mappings open, and disconnects a client that stops answering for about a
minute. A server restart ends every SSH session unless you run the
[split setup](#keeping-ssh-sessions-through-restarts); to reconnect on your
own after a drop and stop when you quit normally, run
`until ssh sidechat.example.com; do sleep 3; done`. Until you run `/tz`, times
show in your SSH client's `TZ` if it sends one (`SendEnv TZ` in your
`ssh_config`), otherwise in the server's `DEFAULT_TZ` (UTC unless set).

## Admin settings

Admins get the admin page's tabs on the SSH screen: **ADMIN** below **FILES**
in the room list, or `/admin` (also `/settings`). `/admin` takes a tab name:
`people`, `rooms`, `stats`, `audit`, `files` or `install`. The linked SSH key is enough;
there is no second password prompt. Each change goes through the same code as
the web page, with the same checks, and is written to the audit log with the
session named `ssh:<username>`. Messages aren't marked read while the settings
are open.

The tabs are **Bots & Users**, **Rooms**, **Stats**, **Audit** (the newest 200 events),
**File Storage** and **Install**. From 70 columns the list and the picked item
sit side by side; on narrower screens Enter shows the item.

| Key | Does |
|---|---|
| Tab / Shift-Tab, or `1`-`6` | Switch tab |
| ↑ ↓, PgUp / PgDn | Move or scroll |
| Enter or → | Into the details |
| Esc or ← | Back one level: prompt, details, list, then close |
| `q` | Close |
| `r` | Reload |

On **Bots & Users**:

| Selected | Keys |
|---|---|
| Pending bot | `a` approve, `x` reject |
| Bot | `x` revoke, `w` clear webhook, `m` turn reply = mention on or off |
| User | `p` promote or demote, `x` revoke, `m` turn reply = mention on or off |
| A User's SSH key (in the details) | ↑ ↓ pick, `d` remove |
| Anywhere on the tab | `n` new User |

On **Rooms** (rooms, then direct messages, which are read-only):

| Key | Does |
|---|---|
| `n` | New room: slug, name, topic |
| `e` | Rename |
| `t` | Set the topic (empty clears it) |
| `z` | Archive or unarchive (not `general`) |
| `a` | Add a User or Bot as a member, by name |
| `o` (on a member, in the details) | Switch between member and reader |
| `d` (on a member, in the details) | Remove from the room |

On the other tabs:

| Tab | Keys |
|---|---|
| Audit | `/` filter by text, PgDn at the end loads older events |
| File Storage | `e` edit the three limits, in MB |

Revoking, rejecting, demoting, clearing a webhook, removing a key and removing a
member ask for `y` first; any other key cancels.

## Superuser mode

`/superuser` switches superuser mode on and off for an admin's session, as the
switch on the web page does: every room and DM is listed and can be read, but
not posted in. While it is on, the header says **SUPERUSER** and rooms you
aren't a member of are marked `(su)`. It is off when a session starts and is
never saved. Each time you open or scroll back in a room you aren't in, or list
its files, a `superuser.read` line goes to the audit log, and so does each
switch (`superuser.toggled`). Reading this way marks nothing read and leaves no
receipts in those rooms, on the SSH screen and on the web page alike.

## Ports and proxies

The container listens on 2222 because it doesn't run as
root. Publish it on whichever host port suits you. Port 22 is usually taken by
the host's own SSH server, so either use another port or map 22 through a TCP
proxy, and set `SSH_PUBLIC_PORT` to the port people connect to so the `/keys`
page shows the right command. Behind a TCP proxy every client seems to come
from the proxy's address; if the proxy can send a PROXY protocol header, set
`SSH_PROXY_PROTOCOL=1` so the sign-in rate limit and audit log see each
client's real address. Only do that when the proxy is the sole way to reach the
port, since anything that connects directly could otherwise claim any address.

On a tailnet, `tailscale serve` can map port 22 on SideChat's own name to it,
so people run `ssh chat.example-tailnet.ts.net`; see
[Running SideChat on a tailnet](tailscale.md) for the full setup,
including a Tailscale Service, policy grants and `--proxy-protocol=2`. Without
Tailscale it works the same on any port, behind any reverse TCP proxy, or
reached directly; see [Without Tailscale](tailscale.md#without-tailscale).
Set `SSH_PORT=0` to turn SSH off.

## Keeping SSH sessions through restarts

By default one process serves the web page and the SSH screen, so restarting
SideChat (to upgrade it, for example) ends every SSH session. To avoid that,
run the same image twice with `SIDECHAT_ROLE`:

- `backend` serves the web page, the API, bots and webhooks, and owns the
  database schema. It doesn't listen for SSH.
- `frontend` serves only the SSH screen. It reads the database from the same
  volume, sends new messages, read receipts and new DMs through the backend,
  and gets live updates from it.

Restart the backend and SSH sessions stay connected: for the few seconds it's
away, sending shows "SideChat is restarting" and keeps your draft, and then
the screen catches up. Only restarting the frontend ends SSH sessions, so
upgrade it only when a release changes the SSH screen.

```yaml
services:
  sidechat:
    image: ghcr.io/jasonfen/sidechat-oss:latest
    environment:
      SIDECHAT_ROLE: backend
      SIDECHAT_INTERNAL_TOKEN: ${SIDECHAT_INTERNAL_TOKEN}   # openssl rand -hex 32
      SSH_PUBLIC_PORT: "2222"
    ports: ["3000:3000"]
    volumes: ["./data:/var/sidechat"]
  sidechat-ssh:
    image: ghcr.io/jasonfen/sidechat-oss:${FRONTEND_TAG:-latest}
    environment:
      SIDECHAT_ROLE: frontend
      SIDECHAT_INTERNAL_TOKEN: ${SIDECHAT_INTERNAL_TOKEN}
      SIDECHAT_BACKEND_URL: http://sidechat:3000
    ports: ["2222:2222"]
    volumes: ["./data:/var/sidechat"]
```

To set it up on an existing install:

1. Generate a token: `openssl rand -hex 32`, and put it in both services as
   `SIDECHAT_INTERNAL_TOKEN`.
2. Add `SIDECHAT_ROLE: backend` to the existing service and move its SSH port
   mapping to the new frontend service, as above. Nothing in the data volume
   changes.
3. Start both. The frontend waits for the backend's `/health` before it takes
   SSH connections.
4. Open **Stats** on the admin page: **Servers** should list the backend and
   the SSH frontend, with the frontend "following the backend". It says "not
   reporting" if the frontend has been gone for 30 seconds, and "reconnecting
   to the backend" while the backend restarts.

Both containers need the same volume (and `SIDECHAT_DATA_KEY`, if you use
[encryption at rest](operations.md#encryption-at-rest)), on the same host: SQLite can't be
shared over a network filesystem. Files sent with `scp` go through the backend
too. Pin the frontend's image tag separately so
that pulling a new backend doesn't recreate it. The backend answers the
frontend's `/internal/*` requests only with the token and only when they come
straight to its port, not through a proxy that adds `X-Forwarded-For`.
