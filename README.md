# sandbox-node-daemon

## Build

Requirements: Go 1.23 or newer and Docker Engine 20.10 or newer.

Build for one architecture:

```sh
go mod download
make build-amd64
# or
make build-arm64
```

Build and test both supported Linux architectures:

```sh
make test
make dist
```

The resulting binaries are written to `dist/sandbox-node-daemon-linux-amd64`
and `dist/sandbox-node-daemon-linux-arm64`.

## Run with systemd

### One-command installer

Download and verify the installer from the release, then run it:

```sh
curl -fLO https://github.com/zhuhao22/sandbox-nod-daemon/releases/download/v0.1.0/deploy.sh
curl -fLO https://github.com/zhuhao22/sandbox-nod-daemon/releases/download/v0.1.0/SHA256SUMS
grep ' deploy.sh$' SHA256SUMS | sha256sum -c -
sudo ./deploy.sh
```

If `sandbox-node-daemon-linux-amd64` or `sandbox-node-daemon-linux-arm64` (for
the host architecture) and `sandbox-node-daemon.service` are in the same
directory as `deploy.sh`, it uses those local files and skips GitHub
downloads. Otherwise, it downloads the selected release binary and service
unit and verifies the binary's SHA-256 checksum.

The installer also pulls and digest-pins the agent image, generates a 32-byte
node token, and installs/enables the hardened systemd service. It prompts for
the node/master URLs and requires acknowledgement that agents get host Docker
socket access. For non-loopback listeners it also prompts for an existing
TLS certificate and key. The script backs up existing service configuration
before replacing it. To use another published build, run
`sudo RELEASE_VERSION=vX.Y.Z ./deploy.sh`.

The installer requires a running systemd host, Docker Engine 20.10+, curl,
OpenSSL, and sha256sum. The TLS certificate must be valid for the advertised
hostname and trusted by the control plane.

### Manual installation

Install the binary and create a dedicated service account:

```sh
sudo install -m 0755 dist/sandbox-node-daemon-linux-amd64 /usr/local/bin/sandbox-node-daemon
sudo useradd --system --no-create-home --shell /usr/sbin/nologin sandbox-node
sudo usermod -aG docker sandbox-node
sudo install -d -m 0750 -o root -g sandbox-node /etc/sandbox-node-daemon
```

For ARM64, use `dist/sandbox-node-daemon-linux-arm64` instead. Membership in
the `docker` group grants root-equivalent access to the host. The agent still
receives the Docker socket to create workflow containers; therefore, builds
running on this node must be trusted. These restrictions reduce the daemon and
agent container attack surface but cannot make untrusted builds safe. Use
disposable VMs or a sandboxed runtime for untrusted workloads.

Create `/etc/sandbox-node-daemon/node.env` and set values appropriate for your
node and master. At minimum, configure a unique node ID and a strong shared
`REGISTER_TOKEN`:

```sh
sudo tee /etc/sandbox-node-daemon/node.env >/dev/null <<'EOF'
NODE_ID=node-01
NODE_NAME=sandbox-node-01
NODE_LISTEN_ADDR=0.0.0.0:9090
NODE_ADVERTISE_URL=https://node-01.example.com:9090
MASTER_URL=https://master.example.com
REGISTER_TOKEN=replace-with-at-least-32-random-characters
MAX_SANDBOXES=4
AGENT_IMAGE=woodpeckerci/woodpecker-agent@sha256:replace-with-64-character-image-digest
ALLOW_AGENT_DOCKER_SOCKET=true
TLS_CERT_FILE=/etc/sandbox-node-daemon/tls.crt
TLS_KEY_FILE=/etc/sandbox-node-daemon/tls.key
# Optional: require client certificates issued by this CA for inbound API calls.
# CLIENT_CA_FILE=/etc/sandbox-node-daemon/client-ca.pem
EOF
sudo chown root:sandbox-node /etc/sandbox-node-daemon/node.env
sudo chmod 0640 /etc/sandbox-node-daemon/node.env
```

Use a 32-byte-or-longer secret (for example, `openssl rand -hex 32`) and replace
the agent image placeholder with its immutable digest. To obtain the current
digest, pull the desired agent version and inspect its `RepoDigests`; use the
multi-platform manifest digest if the node fleet includes both AMD64 and ARM64.
Install the TLS certificate and private key at the configured paths, readable
by the `sandbox-node` group, with the private key kept non-world-readable.
The daemon refuses to start without a token and digest-pinned agent image, and
requires TLS when listening on a non-loopback address. Use HTTPS for
non-loopback master and advertised URLs.
If all `MAX_SANDBOXES` slots are occupied, or the daemon is at its concurrent
request limit, it returns HTTP 503 with a `Retry-After: 5` header. The control
plane should retry after that delay; a capacity response means the build was
not started.
For mutual TLS on the inbound API, install the control-plane client CA and set
`CLIENT_CA_FILE`; the daemon will then require and verify client certificates
in addition to the node token.
`ALLOW_AGENT_DOCKER_SOCKET=true` is an explicit acknowledgement that build
agents can control the host Docker daemon (effectively root access).
Restrict inbound access to port 9090 to the control plane with a host or
network firewall. Docker bridge networks do not block outbound access by
themselves; apply host-level egress rules to limit build access to internal
services and cloud metadata endpoints.

Install the included hardened unit at
`/etc/systemd/system/sandbox-node-daemon.service`:

```sh
sudo install -m 0644 sandbox-node-daemon.service /etc/systemd/system/sandbox-node-daemon.service
```

Enable and start the service:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now sandbox-node-daemon
sudo systemctl status sandbox-node-daemon
sudo journalctl -u sandbox-node-daemon -f
```
