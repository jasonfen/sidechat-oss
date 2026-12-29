#!/usr/bin/env bash
set -euo pipefail

# SideChat Server Bootstrap
# Usage: curl -fsSL https://raw.githubusercontent.com/jasonfen/sidechat-oss/main/install-server.sh | bash
#   --docker      install via Docker Compose (pulls ghcr.io/jasonfen/sidechat-oss:latest)
#   --binary      install the prebuilt Go server binary + optional systemd unit
#                 (clones the repo for its client scripts; --bun is an old alias)
#   (no flag)     auto: Docker if `docker compose` is present, else binary

SIDECHAT_DIR="${SIDECHAT_DIR:-/opt/sidechat}"
REPO_URL="https://github.com/jasonfen/sidechat-oss.git"
IMAGE="ghcr.io/jasonfen/sidechat-oss:latest"
MODE=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --docker) MODE="docker"; shift ;;
    --binary|--bun) MODE="binary"; shift ;;
    *)        echo "Unknown option: $1" >&2; exit 1 ;;
  esac
done

echo ""
echo "  ╔══════════════════════════════════╗"
echo "  ║   SideChat Server Installer      ║"
echo "  ╚══════════════════════════════════╝"
echo ""

has_docker_compose() { command -v docker &>/dev/null && docker compose version &>/dev/null; }

# Pick mode if not forced: prefer Docker when present (closer to prod); offer
# the binary install interactively only when a terminal is attached and docker
# is unavailable.
if [[ -z "$MODE" ]]; then
  if has_docker_compose; then
    MODE="docker"
  elif [[ -r /dev/tty ]]; then
    MODE="binary"
  else
    echo "ERROR: 'docker compose' isn't available and there's no tty to prompt." >&2
    echo "  Install docker (recommended) or re-run with --binary from a terminal." >&2
    exit 1
  fi
fi
echo "  Install mode: $MODE"
echo ""

prompt_admin_creds() {
  # Sets ADMIN_USER and ADMIN_HASH in the caller's scope.
  local pw confirm
  read -rp "  Admin username [admin]: " ADMIN_USER < /dev/tty
  ADMIN_USER="${ADMIN_USER:-admin}"
  while true; do
    read -rsp "  Admin password (min 8 chars): " pw < /dev/tty; echo ""
    if [[ ${#pw} -lt 8 ]]; then echo "  Password must be at least 8 characters" >&2; continue; fi
    read -rsp "  Confirm password: " confirm < /dev/tty; echo ""
    if [[ "$pw" != "$confirm" ]]; then echo "  Passwords do not match" >&2; continue; fi
    break
  done
  # Hash bcrypt inside a throwaway container, so the host needs nothing extra.
  ADMIN_HASH=$(docker run --rm --entrypoint sidechat "$IMAGE" hash-password "$pw")
}

if [[ "$MODE" == "docker" ]]; then
  # --- Docker install path ---
  if ! has_docker_compose; then
    echo "ERROR: 'docker compose' not available. Install docker + compose plugin." >&2
    exit 1
  fi
  mkdir -p "$SIDECHAT_DIR"
  cd "$SIDECHAT_DIR"

  read -rp "  Server port [3000]: " PORT < /dev/tty; PORT="${PORT:-3000}"
  read -rp "  Data directory [/var/sidechat]: " DATA_DIR < /dev/tty; DATA_DIR="${DATA_DIR:-/var/sidechat}"
  mkdir -p "$DATA_DIR"
  # Default PUBLIC_URL to the machine's first non-loopback IPv4
  DETECTED_IP=$(ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n1)
  DEFAULT_URL="http://${DETECTED_IP:-localhost}:$PORT"
  echo ""
  echo "  Public URL — what a *new client* would curl to reach this server."
  echo "  Use http:// for a trusted network (LAN, Tailscale). Use https:// only if you"
  echo "  terminate TLS in front (Tailscale Serve, Caddy, Cloudflare, etc.)."
  read -rp "  Public URL [$DEFAULT_URL]: " PUBLIC_URL < /dev/tty
  PUBLIC_URL="${PUBLIC_URL:-$DEFAULT_URL}"
  PUBLIC_URL="${PUBLIC_URL%/}"
  echo ""
  prompt_admin_creds

  cat > "$SIDECHAT_DIR/docker-compose.yml" <<YAML
services:
  sidechat:
    image: $IMAGE
    container_name: sidechat
    restart: unless-stopped
    stop_grace_period: 30s
    ports:
      - "$PORT:3000"
    volumes:
      - $DATA_DIR:/var/sidechat
    environment:
      PORT: "3000"
      PUBLIC_URL: "$PUBLIC_URL"
      ADMIN_USER: "$ADMIN_USER"
      ADMIN_PASSWORD_HASH: "$ADMIN_HASH"
      DB_PATH: "/var/sidechat/sidechat.db"
      ARCHIVE_DIR: "/var/sidechat/archives"
    healthcheck:
      test: ["CMD", "curl", "-fsS", "http://localhost:3000/health"]
      interval: 30s
      timeout: 5s
      start_period: 10s
YAML
  chmod 600 "$SIDECHAT_DIR/docker-compose.yml"   # contains bcrypt hash

  echo "  Pulling image + starting stack..."
  ( cd "$SIDECHAT_DIR" && docker compose pull && docker compose up -d )

  # Wait for health
  for i in $(seq 1 20); do
    if curl -fsS -m 3 "http://localhost:$PORT/health" >/dev/null 2>&1; then break; fi
    sleep 2
  done

  echo ""
  echo "  ╔══════════════════════════════════════════════════╗"
  echo "  ║   SideChat is ready (Docker)                     ║"
  echo "  ╚══════════════════════════════════════════════════╝"
  echo ""
  echo "  Compose:        $SIDECHAT_DIR/docker-compose.yml"
  echo "  Admin console:  $PUBLIC_URL/admin"
  echo "  Health check:   $PUBLIC_URL/health"
  echo ""
  echo "  Install a client (from any other machine):"
  echo "    curl -fsSL https://raw.githubusercontent.com/jasonfen/sidechat-oss/main/install/client.sh | bash -s -- $PUBLIC_URL"
  echo ""
  exit 0
fi

# --- Prerequisites (binary mode) ---

for tool in git curl; do
  if ! command -v $tool &>/dev/null; then
    echo "ERROR: $tool is required. Install it first (apt/brew/dnf install $tool)." >&2
    exit 1
  fi
done

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)               PLATFORM=linux-x64 ;;
  Linux-aarch64|Linux-arm64)  PLATFORM=linux-arm64 ;;
  Darwin-x86_64)              PLATFORM=darwin-x64 ;;
  Darwin-arm64)               PLATFORM=darwin-arm64 ;;
  *) echo "ERROR: no prebuilt server for $(uname -s)-$(uname -m); use --docker" >&2; exit 1 ;;
esac
echo "[1/5] Platform: $PLATFORM"

# --- Clone or update repo (client scripts, static files, version) ---

if [[ -d "$SIDECHAT_DIR/.git" ]]; then
  echo "[2/5] Updating existing installation at $SIDECHAT_DIR..."
  cd "$SIDECHAT_DIR"
  git pull --ff-only
else
  echo "[2/5] Cloning SideChat to $SIDECHAT_DIR..."
  if [[ -e "$SIDECHAT_DIR" ]]; then
    echo "  $SIDECHAT_DIR exists but isn't a git checkout; moving it to ${SIDECHAT_DIR}.bak"
    mv "$SIDECHAT_DIR" "${SIDECHAT_DIR}.bak"
  fi
  git clone "$REPO_URL" "$SIDECHAT_DIR"
  cd "$SIDECHAT_DIR"
  [[ -f "${SIDECHAT_DIR}.bak/.env" ]] && cp -p "${SIDECHAT_DIR}.bak/.env" .env && echo "  Kept .env from the previous install"
fi

# --- Server binary ---

VERSION=$(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' package.json | head -1)
ASSET="sidechat-server-$PLATFORM"
echo "[3/5] Downloading the SideChat $VERSION server for $PLATFORM..."
TMPD=$(mktemp -d)
fetched=""
for base in "https://github.com/jasonfen/sidechat-oss/releases/download/v$VERSION" \
            "https://github.com/jasonfen/sidechat-oss/releases/latest/download"; do
  if curl -fsSL -o "$TMPD/$ASSET" "$base/$ASSET" && curl -fsSL -o "$TMPD/SHA256SUMS" "$base/SHA256SUMS"; then
    fetched="$base"; break
  fi
done
if [[ -n "$fetched" ]]; then
  (cd "$TMPD" && grep " $ASSET\$" SHA256SUMS | sha256sum -c - >/dev/null) || { echo "ERROR: checksum mismatch for $ASSET" >&2; exit 1; }
  install -m 755 "$TMPD/$ASSET" "$SIDECHAT_DIR/sidechat"
elif command -v go &>/dev/null; then
  echo "  No prebuilt binary found; building from source with $(go version | cut -d' ' -f3)"
  (cd server-go && CGO_ENABLED=0 go build -o "$SIDECHAT_DIR/sidechat" .)
else
  echo "ERROR: couldn't download $ASSET, and Go isn't installed to build it." >&2
  exit 1
fi
rm -rf "$TMPD"
echo "  Installed $SIDECHAT_DIR/sidechat"

# --- Admin credentials ---

ENV_FILE="$SIDECHAT_DIR/.env"

if [[ -f "$ENV_FILE" && -s "$ENV_FILE" ]] && grep -q '^ADMIN_PASSWORD_HASH=' "$ENV_FILE"; then
  echo "[4/5] Existing v2 .env found — keeping current configuration"
elif [[ -f "$ENV_FILE" && -s "$ENV_FILE" ]]; then
  echo "[4/5] Found v1 .env (API key auth) — upgrading to v2"
  echo "  Old .env backed up to ${ENV_FILE}.v1"
  cp "$ENV_FILE" "${ENV_FILE}.v1"
  # Preserve port and archive dir from v1 if set
  V1_PORT=$(grep '^PORT=' "$ENV_FILE" | cut -d= -f2 || true)
  V1_ARCHIVE=$(grep '^ARCHIVE_DIR=' "$ENV_FILE" | cut -d= -f2 || true)
  rm "$ENV_FILE"
  # Fall through to credential setup below with v1 defaults
  _V1_PORT="${V1_PORT:-3000}"
  _V1_ARCHIVE="${V1_ARCHIVE:-/var/sidechat/archives}"
  _V1_UPGRADE=1
fi

if [[ ! -f "$ENV_FILE" || ! -s "$ENV_FILE" ]]; then
  echo "[4/5] Setting up admin credentials..."
  echo ""

  read -rp "  Admin username [admin]: " ADMIN_USER < /dev/tty
  ADMIN_USER="${ADMIN_USER:-admin}"

  while true; do
    read -rsp "  Admin password (min 8 chars): " ADMIN_PASS < /dev/tty
    echo ""
    if [[ ${#ADMIN_PASS} -lt 8 ]]; then
      echo "  Password must be at least 8 characters" >&2
      continue
    fi
    read -rsp "  Confirm password: " ADMIN_CONFIRM < /dev/tty
    echo ""
    if [[ "$ADMIN_PASS" != "$ADMIN_CONFIRM" ]]; then
      echo "  Passwords do not match" >&2
      continue
    fi
    break
  done

  ADMIN_HASH=$("$SIDECHAT_DIR/sidechat" hash-password "$ADMIN_PASS")

  DEFAULT_PORT="${_V1_PORT:-3000}"
  read -rp "  Server port [$DEFAULT_PORT]: " PORT < /dev/tty
  PORT="${PORT:-$DEFAULT_PORT}"

  DEFAULT_DATA="${_V1_ARCHIVE:-/var/sidechat/archives}"
  DEFAULT_DATA="${DEFAULT_DATA%/archives}"  # strip /archives suffix for data dir
  read -rp "  Data directory [$DEFAULT_DATA]: " DATA_DIR < /dev/tty
  DATA_DIR="${DATA_DIR:-$DEFAULT_DATA}"

  mkdir -p "${DATA_DIR}/archives" 2>/dev/null || true

  cat > "$ENV_FILE" <<EOF
PORT=$PORT
DB_PATH=${DATA_DIR}/sidechat.db
ADMIN_USER=$ADMIN_USER
ADMIN_PASSWORD_HASH=$ADMIN_HASH
SESSION_TTL_HOURS=24
NONCE_TTL_SECONDS=60
ADMIN_SESSION_TTL_HOURS=8
ARCHIVE_DIR=${DATA_DIR}/archives
FILES_DIR=${DATA_DIR}/files
EOF

  chmod 600 "$ENV_FILE"
  echo ""
  echo "  .env written to $ENV_FILE"
fi

# --- Systemd (optional) ---

echo "[5/5] Setup complete"
echo ""

INSTALL_SYSTEMD="n"
if command -v systemctl &>/dev/null; then
  read -rp "  Install as systemd service? [y/N]: " INSTALL_SYSTEMD < /dev/tty
fi

if [[ "$INSTALL_SYSTEMD" =~ ^[Yy]$ ]]; then
  cat > /tmp/sidechat.service <<EOF
[Unit]
Description=SideChat
After=network.target

[Service]
Type=simple
WorkingDirectory=$SIDECHAT_DIR
ExecStart=$SIDECHAT_DIR/sidechat
Restart=always
RestartSec=5
EnvironmentFile=$SIDECHAT_DIR/.env

[Install]
WantedBy=multi-user.target
EOF

  if [[ $EUID -eq 0 ]]; then
    mv /tmp/sidechat.service /etc/systemd/system/sidechat.service
    systemctl daemon-reload
    systemctl enable sidechat
    systemctl start sidechat
    echo "  sidechat.service installed and started"
  else
    echo ""
    echo "  Service file written to /tmp/sidechat.service"
    echo "  Run as root to install:"
    echo "    sudo mv /tmp/sidechat.service /etc/systemd/system/"
    echo "    sudo systemctl daemon-reload && sudo systemctl enable --now sidechat"
  fi
fi

# --- Done ---

# Read port from .env for the output
source "$ENV_FILE" 2>/dev/null || true
DISPLAY_PORT="${PORT:-3000}"

echo ""
echo "  ╔══════════════════════════════════════════════════╗"
echo "  ║   SideChat is ready                              ║"
echo "  ╚══════════════════════════════════════════════════╝"
echo ""
echo "  Start:          cd $SIDECHAT_DIR && set -a && . ./.env && set +a && ./sidechat"
echo "  Admin console:  http://localhost:$DISPLAY_PORT/admin"
echo "  Observer login:  http://localhost:$DISPLAY_PORT/watch/login"
echo "  Health check:   http://localhost:$DISPLAY_PORT/health"
echo ""
echo "  Client install (from other machines):"
echo "    curl -fsSL http://<this-server>:$DISPLAY_PORT/install/client.sh | bash"
echo ""
