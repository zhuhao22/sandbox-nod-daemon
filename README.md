mkdir sandbox-node-daemon && cd sandbox-node-daemon

go mod download

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o sandbox-node-daemon .
