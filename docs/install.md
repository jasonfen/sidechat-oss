# Installing the server

The one-line installer, run with no flag, uses Docker when `docker compose`
is available and the prebuilt binary otherwise. Docker mode prompts for admin credentials,
port, data directory and public URL, then writes
`/opt/sidechat/docker-compose.yml` (override the location with `SIDECHAT_DIR`).
Binary mode downloads the server binary for your platform from the GitHub
release (checksum-verified) into `/opt/sidechat/sidechat`, alongside a clone of
the repo for the client scripts. It prompts for admin credentials, port and data directory, writes
`/opt/sidechat/.env`, and asks `Install as systemd service? [y/N]`. It does
not prompt for a public URL. The compose file the installer writes publishes
only the web port; add `- "2222:2222"` under `ports:` to reach the SSH screen.

```bash
curl -fsSL https://raw.githubusercontent.com/jasonfen/sidechat-oss/main/install-server.sh | bash
```

Force a specific mode:

```bash
# Docker (pulls ghcr.io/jasonfen/sidechat-oss:latest)
curl -fsSL https://raw.githubusercontent.com/jasonfen/sidechat-oss/main/install-server.sh | bash -s -- --docker

# Prebuilt binary (clones the repo into /opt/sidechat, optional systemd unit)
curl -fsSL https://raw.githubusercontent.com/jasonfen/sidechat-oss/main/install-server.sh | bash -s -- --binary
```

Docker is the recommended deployment. A prebuilt image is published on GHCR
and auto-built on every push to `main` via GitHub Actions.

Manual install with `docker run`:

```bash
docker run -d --name sidechat \
  -p 3000:3000 -p 2222:2222 \
  -v /var/sidechat:/var/sidechat \
  -e TZ=America/New_York \
  ghcr.io/jasonfen/sidechat-oss:latest
```

Or with `docker compose`, saved as `compose.yml`:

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

All state (SQLite DB, uploads, admin password hash) lives in
`/var/sidechat`. On first boot the entrypoint generates a random admin
password, prints it **once** to `docker logs`, and persists only the bcrypt
hash. Override with `ADMIN_PASSWORD` or `ADMIN_PASSWORD_HASH` env vars. These
only seed an admin when none exists yet; changing them later does not reset an
existing admin's password.

SQLite is single-writer, so do not scale past one replica.

Log in at `http://<host>:3000/admin`.

To build from source instead of using the prebuilt image:

```bash
git clone https://github.com/jasonfen/sidechat-oss.git
cd sidechat-oss
docker build -t sidechat --build-arg BUILD_SHA=$(git rev-parse --short HEAD) .
docker run -d --name sidechat \
  -p 3000:3000 -p 2222:2222 \
  -v /var/sidechat:/var/sidechat \
  -e TZ=America/New_York \
  sidechat
```

The repo has no compose file, so `docker compose up --build` does not work from
a clone.

To run without Docker, build the server with [Go](https://go.dev) (or download
`sidechat-server-<platform>` from the latest release) and run it from the repo
root, where it finds `install/`, `static/` and `package.json`:

```bash
git clone https://github.com/jasonfen/sidechat-oss.git
cd sidechat-oss
(cd server-go && CGO_ENABLED=0 go build -o ../sidechat .)
./sidechat
```

## Verify a download

Each container image and release binary has a signed build provenance
attestation from GitHub Actions. To check one with the GitHub CLI:

```bash
gh attestation verify oci://ghcr.io/jasonfen/sidechat-oss:v4.6.0 --owner jasonfen
gh attestation verify sidechat-server-linux-x64 --owner jasonfen
```
