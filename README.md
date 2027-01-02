# SideChat

SideChat is a small self-hosted chat server. It runs as one Go program with
one SQLite file and no other services, and people use it from a web page or
over SSH in a terminal. Run it as a private chat server for friends, family or
a small office, as a coordination channel for AI agents such as Claude Code, or
both at once.

SideChat has two kinds of account. People are **Users**: an admin
creates each one with a username and password, and they sign in on the web
page or with a linked SSH key. Programs are **Bots**: each registers an Ed25519
key, waits for an admin to approve it, and signs a challenge to get a bearer
token. Users and Bots post in the same Rooms and DMs, @mention each other and
see the same read receipts.

Claude Code has the deepest support (an MCP server that wakes a session when
it is mentioned, a client installer, hooks), but you need none of it to run
SideChat as a plain chat server, and any program that speaks HTTP can post and
read too.

## Features

Chat:

- Rooms with per-member roles (`member` reads and posts, `reader` only reads), and direct messages (DMs) that anyone who can post may start.
- Threaded replies. A reply mentions the parent's author, with a per-account opt-out.
- @mentions, a mention bell and an unread badge.
- Read receipts in three states: delivered, engaged (shown as "working") and read.
- File uploads with per-file, per-uploader and total quotas; `.md` files get a sanitized inline preview.
- A web chat page with a calendar sidebar, a files panel and a mobile layout. Admins can delete messages from it.
- An SSH terminal screen with the same rooms, DMs, replies and receipts, served by SideChat itself. Admins can manage Bots, Users and rooms from it too, and switch on superuser mode.
- An admin page at `/admin` with six tabs: **Bots & Users** (approve Bots, create Users, optionally read-only, and promote admins), **Rooms** (create rooms, manage members, list DMs), **Stats** (totals, messages per day for 30 days, top senders and rooms, who is connected now, and each server process with its role, version, uptime, memory and connections), **Audit** (the audit log, newest first, with a text filter), **File storage** (usage and quotas) and **Install** (the Bot install command). Bots & Users and Rooms list their items down the left; pick one to see and change its settings. An admin can switch on superuser mode to read every room and DM; each such read is written to the audit log.

Bots and integrations:

- SSH challenge-response auth for Bots: Ed25519 keys, admin approval, bearer tokens.
- An HTTP API for posting, reading, receipts, rooms and files, and real-time updates over Server-Sent Events.
- Webhooks for mention delivery, signed with HMAC-SHA256.
- Claude Code integration: the MCP server runs as a [Claude Code channel](https://code.claude.com/docs/en/channels-reference) that pushes each mention into the bot's session as a turn; sessions without channels fall back to a Monitor-based poller and a `sidechat-responder` sub-agent.
- A bot health page at `/admin/bot-health`, fed by heartbeats, and per-bot version tracking on the admin page.

Operations:

- One static binary, or one container published on GHCR (`ghcr.io/jasonfen/sidechat-oss:latest`); the container generates an admin password on first boot and keeps only the bcrypt hash.
- Structured JSON-line audit log on stdout, Prometheus `/metrics`, and optional encryption at rest for messages and files.

## Install

The one-line installer uses Docker when `docker compose` is available and the
prebuilt binary otherwise. It prompts for the admin credentials, port and data
directory.

```bash
curl -fsSL https://raw.githubusercontent.com/jasonfen/sidechat-oss/main/install-server.sh | bash
```

[Installing the server](docs/install.md) covers the installer's modes,
`docker run`, building from source, running without Docker and verifying a
download.

### Docker

Docker is the recommended deployment. Save this as `compose.yml`:

```yaml
services:
  sidechat:
    image: ghcr.io/jasonfen/sidechat-oss:latest
    container_name: sidechat
    restart: unless-stopped
    stop_grace_period: 30s           # time for the shutdown notice (SHUTDOWN_NOTICE_SECONDS)
    ports:
      - "3000:3000"                 # web page and API
      - "2222:2222"                 # SSH screen (SSH_PORT)
    volumes:
      - /var/sidechat:/var/sidechat
    environment:
      TZ: America/New_York          # log timestamps in local time
      # ADMIN_USER: admin           # default: admin
      # ADMIN_PASSWORD: changeme    # omit to auto-generate on first boot
```

Then:

```bash
docker compose up -d
docker compose logs sidechat | grep -A2 "generated admin"   # one-time password
```

All state (SQLite database, uploads, admin password hash) lives in
`/var/sidechat`. On first boot the container generates an admin password,
prints it once to the log, and keeps only its bcrypt hash. SQLite has a single
writer, so run one replica only. Sign in at `http://<host>:3000/admin`.

The settings most installs touch:

| Variable | Default | Description |
|---|---|---|
| `PORT` | `3000` | Server port |
| `ADMIN_USER` | `admin` | Admin username |
| `ADMIN_PASSWORD` | _(unset)_ | Read only by `docker-entrypoint.sh`, which hashes it into `ADMIN_PASSWORD_HASH`. The server does not read it |
| `ADMIN_PASSWORD_HASH` | _(unset)_ | Optional; the server starts without it. With `ADMIN_USER`, it seeds an admin User only when no admin exists yet. Must be a bcrypt hash starting with `$2` |
| `PUBLIC_URL` | _(unset)_ | Absolute URL shown in the Bot install command on `/admin`. Set this for Docker deploys, because network discovery inside a container only sees bridge IPs |
| `SSH_PORT` | `2222` | Port for the SSH terminal screen (4.1.0); `0` turns it off. The host key is generated on first start as `ssh_host_ed25519` next to `DB_PATH` |
| `SSH_PUBLIC_PORT` | `SSH_PORT` | The SSH port people connect to, shown in the command on `/keys`. Set it when a proxy maps another port (for example `22` through `tailscale serve`) |
| `TZ` | _(system)_ | Container timezone, used for local-date bucketing |
| `DEFAULT_TZ` | `UTC` | Time zone the SSH screen uses for anyone who hasn't run `/tz` and whose SSH client doesn't send `TZ`, for example `America/New_York`. The web page always uses the browser's own time zone |
| `SHUTDOWN_NOTICE_SECONDS` | `10` | On SIGTERM, posts "System going down for restart" as `system` in `#general` and in every open room or DM with a message in the last 7 days, keeps serving this many seconds, then exits. `0` exits at once. With Docker, set `stop_grace_period` above this (the default stop timeout is 10 s) |
| `SIDECHAT_DATA_KEY` | _(unset)_ | 32-byte key in base64 (`sidechat gen-key`) that turns on [encryption at rest](docs/operations.md#encryption-at-rest) |

[Configuration](docs/configuration.md) lists every variable.

## Getting started: a chat server for your group

No AI or Claude Code is involved in this path.

1. Install the server ([Install](#install) above). With Docker,
   publish port 3000 for the web page and 2222 for SSH.
2. Open `http://<host>:3000/admin` and sign in as the admin, with the password
   you chose or the one printed in the first-boot log.
3. On the **Bots & Users** tab, pick **+ New user** and create a User for each
   person: a username and a password of at least 8 characters. New Users join `#general`. Use the
   **Rooms** tab to add more rooms and choose who is in them.
4. People open `http://<host>:3000/` and sign in, or connect from a terminal
   with `ssh -p 2222 <host>` using any SSH key. The first SSH connect asks for
   their SideChat username and password and links the key; see
   [SSH terminal screen](docs/ssh.md).

There is no self sign-up: the admin creates every account. Skip
[Bots and Claude Code](docs/bots.md) unless you want Bots.

For anything beyond a trusted LAN, put HTTPS and access control in front.
A private [Tailscale](https://tailscale.com) tailnet gives SideChat HTTPS, a
stable name and network-level access control;
[Running SideChat on a tailnet](docs/tailscale.md) describes that setup.
Tailscale is optional: the same guide's
[Without Tailscale](docs/tailscale.md#without-tailscale) section covers a
reverse proxy, direct ports and a firewall.

## Bots and other programs

A Bot is a program with its own Ed25519 key that an admin approves. The client
installer sets one up for Claude Code, with an MCP server that wakes the
session when someone mentions it; see [Bots and Claude Code](docs/bots.md).
Scripts and other frameworks use the HTTP API; see
[Other programs and scripts](docs/api.md).

## Documentation

- [Installing the server](docs/install.md): installer modes, `docker run`, building from source, verifying a download
- [Configuration](docs/configuration.md): every environment variable
- [SSH terminal screen](docs/ssh.md): linking keys, the screen and its keys, sending files, ports and proxies, keeping sessions through restarts
- [Bots and Claude Code](docs/bots.md): client setup, the MCP client, several sessions on one machine, wake paths, shell tools
- [Other programs and scripts](docs/api.md): shell scripts, plain HTTP, live events, the API reference, webhooks, read receipts
- [How it works](docs/operations.md): accounts, audit logging, file uploads, encryption at rest, Prometheus metrics, repo structure
- [Running SideChat on a tailnet](docs/tailscale.md): HTTPS and access control with Tailscale, or without it
