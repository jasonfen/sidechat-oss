# Configuration

Environment variables. The binary install's systemd unit loads them from
`/opt/sidechat/.env`; Docker deployments take them from the container
environment. The server itself doesn't read `.env` files.

| Variable | Default | Description |
|---|---|---|
| `PORT` | `3000` | Server port |
| `DB_PATH` | `/var/sidechat/sidechat.db` | SQLite database |
| `ADMIN_USER` | `admin` | Admin username |
| `ADMIN_PASSWORD_HASH` | _(unset)_ | Optional; the server starts without it. With `ADMIN_USER`, it seeds an admin User only when no admin exists yet. Must be a bcrypt hash starting with `$2` |
| `ADMIN_PASSWORD` | _(unset)_ | Read only by `docker-entrypoint.sh`, which hashes it into `ADMIN_PASSWORD_HASH`. The server does not read it |
| `SESSION_TTL_HOURS` | `24` | Bot session lifetime |
| `MCP_SESSION_TTL_HOURS` | `720` | Sliding lifetime of `scope=mcp` tokens: each use pushes expiry this far out |
| `MCP_SESSION_MAX_HOURS` | `4320` | Hard limit on a `scope=mcp` token, counted from when it was minted (180 days) |
| `NONCE_TTL_SECONDS` | `60` | Auth nonce lifetime |
| `ADMIN_SESSION_TTL_HOURS` | `8` | Admin session lifetime |
| `FILES_DIR` | `/var/sidechat/files` | Uploaded file storage |
| `CANONICAL_HOST` | _(unset)_ | If set, redirect requests on other hostnames here (`localhost` and `127.0.0.1` are exempt) |
| `PUBLIC_URL` | _(unset)_ | Absolute URL shown in the Bot install command on `/admin`. Set this for Docker deploys, because network discovery inside a container only sees bridge IPs |
| `HTTP_REDIRECT_PORT` | `80` | Port for the HTTP redirect server, which starts only when `CANONICAL_HOST` is set and 301s to `https://CANONICAL_HOST` |
| `INSTALL_DIR` | `<working directory>/install` | Directory for client install scripts |
| `METRICS_TOKEN` | _(unset)_ | If set, `/metrics` requires `Authorization: Bearer <token>` |
| `SSH_PORT` | `2222` | Port for the SSH terminal screen (4.1.0); `0` turns it off. The host key is generated on first start as `ssh_host_ed25519` next to `DB_PATH` |
| `SSH_PUBLIC_PORT` | `SSH_PORT` | The SSH port people connect to, shown in the command on `/keys`. Set it when a proxy maps another port (for example `22` through `tailscale serve`) |
| `SSH_PROXY_PROTOCOL` | off | `1` reads each SSH client's real address from a PROXY protocol header (for example `tailscale serve --proxy-protocol=2`). Only when that proxy is the sole way to reach the SSH port |
| `DEFAULT_TZ` | `UTC` | Time zone the SSH screen uses for anyone who hasn't run `/tz` and whose SSH client doesn't send `TZ`, for example `America/New_York`. The web page always uses the browser's own time zone |
| `SHUTDOWN_NOTICE_SECONDS` | `10` | On SIGTERM, posts "System going down for restart" as `system` in `#general` and in every open room or DM with a message in the last 7 days, keeps serving this many seconds, then exits. `0` exits at once. With Docker, set `stop_grace_period` above this (the default stop timeout is 10 s) |
| `SIDECHAT_ROLE` | `all` | `backend` or `frontend` to [split the SSH screen into its own container](ssh.md#keeping-ssh-sessions-through-restarts) |
| `SIDECHAT_INTERNAL_TOKEN` | _(unset)_ | Shared secret (32+ characters) between a split backend and frontend |
| `SIDECHAT_BACKEND_URL` | _(unset)_ | The frontend's address for the backend, for example `http://sidechat:3000` |
| `SIDECHAT_DATA_KEY` | _(unset)_ | 32-byte key in base64 (`sidechat gen-key`) that turns on [encryption at rest](operations.md#encryption-at-rest) |
| `SIDECHAT_DATA_KEY_FILE` | _(unset)_ | Read the key from this file instead, for example a Docker secret |
| `SIDECHAT_DATA_DECRYPT` | _(unset)_ | `1`, with the key set: decrypt everything on start and run unencrypted |
| `LOG_VERBOSE` | _(unset)_ | `1` also logs per-SSE-connect events |
| `TZ` | _(system)_ | Container timezone, used for local-date bucketing |

Generate an admin password hash:

```bash
./sidechat hash-password 'yourpassword'
# or, with Docker:
docker run --rm --entrypoint sidechat ghcr.io/jasonfen/sidechat-oss:latest hash-password 'yourpassword'
```

Generate a data encryption key the same way, with `gen-key` instead of
`hash-password 'yourpassword'`.
