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
