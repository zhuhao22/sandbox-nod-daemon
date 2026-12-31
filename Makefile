.PHONY: test build-amd64 build-arm64 dist clean

VERSION ?= dev
LDFLAGS := -ldflags="-s -w"

test:
	go test ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o /tmp/sandbox-node-daemon-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o /tmp/sandbox-node-daemon-linux-arm64 .

build-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o sandbox-node-daemon .

build-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o sandbox-node-daemon .

dist: clean
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o dist/sandbox-node-daemon-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o dist/sandbox-node-daemon-linux-arm64 .

clean:
	rm -rf dist
