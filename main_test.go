package main

import (
	"encoding/json"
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
	loadConfig()
	if cfg.MaxSandboxes != 4 {
		t.Fatalf("MaxSandboxes = %d, want 4", cfg.MaxSandboxes)
	}
}
