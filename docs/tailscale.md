# Running SideChat on a tailnet

SideChat was built to run on a [Tailscale](https://tailscale.com) tailnet rather than the public internet. Tailscale provides the HTTPS certificate and the stable hostname, and decides who can reach the server at all; SideChat then handles accounts, rooms and permissions. This guide describes that setup. If you don't use Tailscale, see [Without Tailscale](#without-tailscale) at the end.

SideChat listens on two ports inside its container:

| Port | What | Tailnet port |
|---|---|---|
| `3000` (`PORT`) | Web page, API, live updates (SSE), MCP | `443` (HTTPS) |
| `2222` (`SSH_PORT`) | SSH terminal interface (4.1.0+) | `22` |

In every setup below, publish both on the host's loopback address only, so the tailnet is the only way in:

```yaml
services:
  sidechat:
    image: ghcr.io/jasonfen/sidechat-oss:latest
    restart: unless-stopped
    stop_grace_period: 30s
    ports:
      - "127.0.0.1:3000:3000"
      - "127.0.0.1:2222:2222"
    volumes:
      - /var/sidechat:/var/sidechat
    environment:
      PUBLIC_URL: https://sidechat.example-tailnet.ts.net
      CANONICAL_HOST: sidechat.example-tailnet.ts.net
      SSH_PUBLIC_PORT: "22"   # tailscale serve maps 22 to the container's 2222
```

Replace `example-tailnet.ts.net` with your tailnet's DNS name. `CANONICAL_HOST` makes SideChat redirect any other hostname (such as the raw tailnet IP) to the canonical one; `PUBLIC_URL` is the address shown in install commands and links. `SSH_PUBLIC_PORT` is the SSH port shown on the `/keys` page; leave it out if you serve SSH on another tailnet port (Option 2's `--tcp=2222`).

## Option 1: a Tailscale Service (recommended)

A [Tailscale Service](https://tailscale.com/kb/1552/tailscale-services) gives SideChat its own tailnet name and address, separate from the machine it runs on. You can move it to another host, or grant people access to SideChat without giving them access to the host. This is how the reference deployment runs.

1. **Install Tailscale on the Docker host** and log it in. Tag the host (for example `tag:server`) so it isn't tied to a person's account.
2. **Free up the name.** The service will be called `sidechat`, so if the host's own tailnet name is `sidechat`, rename the device (for example to `sidechat-host`) in the admin console or with `tailscale set --hostname=sidechat-host`.
3. **Define the service** in the admin console under **Services**: name `sidechat`, ports `tcp:443` and `tcp:22`.
4. **Advertise it from the host:**

   ```bash
   tailscale serve --bg --service=svc:sidechat --https=443 http://127.0.0.1:3000
   tailscale serve --bg --service=svc:sidechat --tcp=22 tcp://127.0.0.1:2222
   ```

5. **Approve the host** for the service in the admin console (Services → sidechat), unless an auto-approver in your policy file covers it.
6. **Grant access** in the tailnet policy file. Everyone who should use SideChat needs both ports; bots only need 443, because the MCP and the shell clients use HTTPS:

   ```jsonc
   "grants": [
     {
       "src": ["autogroup:member"],
       "dst": ["svc:sidechat"],
       "ip":  ["tcp:443", "tcp:22"],
     },
   ],
   ```

   To share SideChat with a single outside user, add their login (for example `"someone@example.com"`) to `src`; they still need a SideChat account to get past the login page or SSH.

SideChat is then at `https://sidechat.example-tailnet.ts.net`, and `ssh sidechat.example-tailnet.ts.net` opens the terminal interface. The host stays reachable under its own name (for example `ssh sidechat-host` for the machine itself).

## Option 2: serve from the host's own name

Simpler, with no service definition: the host's tailnet name is SideChat's name.

```bash
tailscale serve --bg --https=443 http://127.0.0.1:3000
tailscale serve --bg --tcp=22 tcp://127.0.0.1:2222
```

The catch with port 22: the host's own SSH server (or Tailscale SSH) normally owns port 22 on that name. Either move the host's SSH elsewhere, or serve SideChat's SSH on another tailnet port such as `--tcp=2222` and tell users to `ssh -p 2222`.

## Option 3: a Tailscale sidecar container

If you'd rather not install Tailscale on the host, run it as a container and put SideChat in its network namespace. The SideChat test environment runs this way.

```yaml
services:
  tailscale:
    image: tailscale/tailscale:latest
    hostname: sidechat
    restart: unless-stopped
    environment:
      - TS_AUTHKEY=${TS_AUTHKEY}        # a tagged, reusable auth key
      - TS_STATE_DIR=/var/lib/tailscale
      - TS_SERVE_CONFIG=/config/serve.json
    volumes:
      - ./ts-state:/var/lib/tailscale
      - ./serve.json:/config/serve.json:ro
    cap_add: [net_admin, sys_module]
    devices: ["/dev/net/tun:/dev/net/tun"]
  sidechat:
    image: ghcr.io/jasonfen/sidechat-oss:latest
    restart: unless-stopped
    stop_grace_period: 30s
    depends_on: [tailscale]
    network_mode: "service:tailscale"
    volumes:
      - /var/sidechat:/var/sidechat
    environment:
      PUBLIC_URL: https://sidechat.example-tailnet.ts.net
      CANONICAL_HOST: sidechat.example-tailnet.ts.net
      SSH_PUBLIC_PORT: "22"   # tailscale serve maps 22 to the container's 2222
```

`serve.json`:

```json
{
  "TCP": {
    "443": { "HTTPS": true },
    "22":  { "TCPForward": "127.0.0.1:2222" }
  },
  "Web": {
    "${TS_CERT_DOMAIN}:443": {
      "Handlers": { "/": { "Proxy": "http://127.0.0.1:3000" } }
    }
  }
}
```

No `ports:` mapping is needed: the sidecar owns the network, and nothing is published on the host. The sidecar reads `serve.json` when it starts, so restart it after editing the file.

## What SideChat relies on

- **Client addresses.** `tailscale serve` passes the caller's tailnet address in `X-Forwarded-For`. SideChat believes that header only when the connection comes from a local proxy (loopback or a private IPv4 address such as Docker's bridge), and then only its last entry. The login rate limit and the audit log use it.
- **Webhooks** must point at tailnet addresses (`100.64.0.0/10` or a `*.ts.net` name).
- **Long-lived connections.** Live updates are a Server-Sent Events stream that stays open; `tailscale serve` handles that with no extra settings.
- **SSH client addresses.** A TCP forward hides who is connecting: every SSH client seems to come from the proxy, so they share one sign-in rate limit and the audit log can't tell them apart. Add `--proxy-protocol=2` to the `--tcp=22` serve command and set `SSH_PROXY_PROTOCOL=1` on SideChat to pass each client's real address through. Turn it on only when the forward is the sole way in (port 2222 published on `127.0.0.1`, as above): anything that reaches the port directly could otherwise claim any address. Without the setting, SideChat ignores the header and keeps working.
- **SSH host key.** SideChat generates its SSH host key on first start next to the database (`/var/sidechat/ssh_host_ed25519`). Keep it with your backups, or clients will warn that the host key changed. The `/keys` page and the startup log show its fingerprint, so people can check it on their first connect; `ssh-keygen -lf /var/sidechat/ssh_host_ed25519.pub` prints it too.

## Gotchas

- `tailscale serve reset` clears **every** serve rule on the host, including the service's. To remove one rule, repeat the command that created it with `off` in place of the target (for example `tailscale serve --service=svc:sidechat --tcp=22 off`), and check `tailscale serve status` afterwards.
- `tailscale up --reset` also clears serve configuration. Note your serve rules (`tailscale serve status`) before running it.
- After renaming the host device, update anything that reached the host by its old name (monitoring targets, SSH configs).

## Without Tailscale

SideChat works on any network, but you then provide what Tailscale did:

- **HTTPS.** Put a reverse proxy such as Caddy or nginx in front of port 3000, and set `PUBLIC_URL` and `CANONICAL_HOST` to its hostname. Run the proxy on the same host or a private network, so SideChat trusts its `X-Forwarded-For`.
- **SSH.** Publish the container's port 2222 on whatever host port suits you. Port 22 is usually taken by the host's own SSH server, so either use another port (`-p 2222:2222`, then `ssh -p 2222 your-host`) or move the host's SSH first. Set `SSH_PORT` to change the port inside the container, or `SSH_PORT=0` to turn SSH off.
- **Access control.** Anyone who can reach the ports can try to log in. Accounts, passwords and linked SSH keys still protect SideChat, but a firewall or VPN in front of it is strongly recommended.
- **Webhooks** only deliver to tailnet addresses, so they're unavailable without Tailscale.
