package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildIDPattern(t *testing.T) {
	valid := []string{"123", "build-123", "build_123", "build.123"}
	for _, value := range valid {
		if !buildIDPattern.MatchString(value) {
			t.Errorf("expected %q to be valid", value)
		}
	}

	invalid := []string{"", "../bad", "build/id", " build", strings.Repeat("a", 65)}
	for _, value := range invalid {
		if buildIDPattern.MatchString(value) {
			t.Errorf("expected %q to be invalid", value)
		}
	}
}

func TestWriteJSONError(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSONError(rec, http.StatusBadRequest, `bad "request"`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if payload["error"] != `bad "request"` {
		t.Fatalf("error = %q", payload["error"])
	}
}

func TestLoadConfigRejectsInvalidMaxSandboxes(t *testing.T) {
	t.Setenv("MAX_SANDBOXES", "0")
	t.Setenv("REGISTER_TOKEN", strings.Repeat("x", 32))
	t.Setenv("AGENT_IMAGE", testPinnedImage)
	t.Setenv("ALLOW_AGENT_DOCKER_SOCKET", "true")
	if err := loadConfig(); err == nil || !strings.Contains(err.Error(), "MAX_SANDBOXES") {
		t.Fatalf("loadConfig() error = %v, want MAX_SANDBOXES validation error", err)
	}
}

func TestWriteCapacityUnavailable(t *testing.T) {
	rec := httptest.NewRecorder()
	writeCapacityUnavailable(rec)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if got := rec.Header().Get("Retry-After"); got != retryAfterSeconds {
		t.Fatalf("Retry-After = %q, want %q", got, retryAfterSeconds)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if payload["error"] != "maximum sandbox capacity reached" {
		t.Fatalf("error = %q", payload["error"])
	}
}

func TestLimitMiddlewareReturnsRetryAfterWhenBusy(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	handler := limitMiddleware(slots, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler should not run while all request slots are occupied")
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sandbox/spawn", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if got := rec.Header().Get("Retry-After"); got != retryAfterSeconds {
		t.Fatalf("Retry-After = %q, want %q", got, retryAfterSeconds)
	}
}

const testPinnedImage = "woodpeckerci/woodpecker-agent@sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func validTestConfig() Config {
	return Config{
		NodeID:                 "test-node",
		NodeName:               "test-node",
		ListenAddr:             "127.0.0.1:9090",
		DockerSocket:           "/var/run/docker.sock",
		AdvertiseURL:           "http://127.0.0.1:9090",
		MasterURL:              "http://127.0.0.1:80",
		RegisterToken:          strings.Repeat("x", 32),
		MaxSandboxes:           4,
		AgentImage:             testPinnedImage,
		AllowAgentDockerSocket: true,
	}
}

func TestValidateConfigRequiresTokenAndPinnedImage(t *testing.T) {
	cfg := validTestConfig()
	cfg.RegisterToken = ""
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "REGISTER_TOKEN") {
		t.Fatalf("validateConfig() error = %v, want token requirement", err)
	}

	cfg = validTestConfig()
	cfg.AgentImage = "woodpeckerci/woodpecker-agent:latest"
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("validateConfig() error = %v, want immutable digest requirement", err)
	}
}

func TestValidateConfigRequiresTLSForNonLoopbackListener(t *testing.T) {
	cfg := validTestConfig()
	cfg.ListenAddr = "0.0.0.0:9090"
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "TLS_CERT_FILE") {
		t.Fatalf("validateConfig() error = %v, want TLS requirement", err)
	}
	cfg.TLSCertFile = "/etc/daemon/tls.crt"
	cfg.TLSKeyFile = "/etc/daemon/tls.key"
	cfg.AdvertiseURL = "https://node.example.test:9090"
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("validateConfig() error = %v", err)
	}
}

func TestValidateConfigRequiresServerTLSForClientCA(t *testing.T) {
	cfg := validTestConfig()
	cfg.ClientCAFile = "/etc/daemon/client-ca.pem"
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "CLIENT_CA_FILE") {
		t.Fatalf("validateConfig() error = %v, want TLS requirement for client CA", err)
	}
}

func TestSelectDockerAPIVersionEnforces20_10Baseline(t *testing.T) {
	tests := []struct {
		server, minimum, want string
		wantErr               bool
	}{
		{"1.41", "1.12", "1.41", false},
		{"1.43", "1.42", "1.42", false},
		{"1.40", "1.12", "", true},
		{"1.41", "1.42", "", true},
		{"1.41junk", "1.12", "", true},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("server-%s-min-%s", test.server, test.minimum), func(t *testing.T) {
			got, err := selectDockerAPIVersion(test.server, test.minimum, minDockerAPIVersion)
			if (err != nil) != test.wantErr {
				t.Fatalf("selectDockerAPIVersion() error = %v, wantErr %t", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("selectDockerAPIVersion() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSupportsDockerEngineVersion(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{"19.03.15", false},
		{"20.9.0", false},
		{"20.10.0", true},
		{"25.0.3", true},
		{"20.10-rc1", false},
		{"unknown", false},
	}
	for _, test := range tests {
		if got := supportsDockerEngineVersion(test.version); got != test.want {
			t.Errorf("supportsDockerEngineVersion(%q) = %t, want %t", test.version, got, test.want)
		}
	}
}

func TestAuthMiddlewareRejectsMissingTokenWhenUnset(t *testing.T) {
	original := cfg
	cfg.RegisterToken = ""
	defer func() { cfg = original }()

	called := false
	handler := authMiddleware(func(http.ResponseWriter, *http.Request) { called = true })
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sandbox/spawn", nil))
	if rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("status = %d, called = %t; want unauthorized and handler not called", rec.Code, called)
	}
}

func TestSpawnRejectsInvalidContentTypeAndOversizedBody(t *testing.T) {
	rec := httptest.NewRecorder()
	handleSpawn(rec, httptest.NewRequest(http.MethodPost, "/sandbox/spawn", strings.NewReader(`{}`)))
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnsupportedMediaType)
	}

	req := httptest.NewRequest(http.MethodPost, "/sandbox/spawn", strings.NewReader(`{"build_id":"x","padding":"`+strings.Repeat("x", maxRequestBody)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handleSpawn(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
}
