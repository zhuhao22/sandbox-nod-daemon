# sandbox-node-daemon

## Build

Requirements: Go 1.23 or newer.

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

Install the binary and create a dedicated service account:

```sh
sudo install -m 0755 dist/sandbox-node-daemon-linux-amd64 /usr/local/bin/sandbox-node-daemon
sudo useradd --system --no-create-home --shell /usr/sbin/nologin sandbox-node
sudo usermod -aG docker sandbox-node
sudo install -d -m 0750 -o root -g sandbox-node /etc/sandbox-node-daemon
```

For ARM64, use `dist/sandbox-node-daemon-linux-arm64` instead. Membership in
the `docker` group grants root-equivalent access to the host.

Create `/etc/sandbox-node-daemon/node.env` and set values appropriate for your
node and master. At minimum, configure a unique node ID and a strong shared
`REGISTER_TOKEN`:

```sh
sudo tee /etc/sandbox-node-daemon/node.env >/dev/null <<'EOF'
NODE_ID=node-01
NODE_NAME=sandbox-node-01
NODE_LISTEN_ADDR=0.0.0.0:9090
NODE_ADVERTISE_URL=http://node-01.example.com:9090
MASTER_URL=http://master.example.com
REGISTER_TOKEN=replace-with-a-long-random-secret
MAX_SANDBOXES=4
EOF
sudo chown root:sandbox-node /etc/sandbox-node-daemon/node.env
sudo chmod 0640 /etc/sandbox-node-daemon/node.env
```

Create `/etc/systemd/system/sandbox-node-daemon.service`:

```ini
[Unit]
Description=Sandbox Node Daemon
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
User=sandbox-node
SupplementaryGroups=docker
EnvironmentFile=/etc/sandbox-node-daemon/node.env
ExecStart=/usr/local/bin/sandbox-node-daemon
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=multi-user.target
```

Enable and start the service:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now sandbox-node-daemon
sudo systemctl status sandbox-node-daemon
sudo journalctl -u sandbox-node-daemon -f
```
