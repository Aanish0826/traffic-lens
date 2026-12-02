package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestValidateStartupAuth(t *testing.T) {
	t.Run("refuses empty key without insecure-dev", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger("info", &buf)
		if err := validateStartupAuth("", false, logger); err == nil {
			t.Fatal("expected startup refusal when admin key is empty and insecure-dev is false")
		}
	})

	t.Run("allows empty key with insecure-dev and logs loud warning", func(t *testing.T) {
		var buf bytes.Buffer
		logger := newLogger("info", &buf)
		if err := validateStartupAuth("", true, logger); err != nil {
			t.Fatalf("unexpected error with insecure-dev: %v", err)
		}
		if !strings.Contains(buf.String(), "INSECURE DEV MODE") {
			t.Fatalf("expected loud insecure dev warning, got: %s", buf.String())
		}
	})

	t.Run("allows non-empty key without logging it", func(t *testing.T) {
		const secret = "very-secret-key-value"
		var buf bytes.Buffer
		logger := newLogger("debug", &buf)
		if err := validateStartupAuth(secret, false, logger); err != nil {
			t.Fatalf("unexpected error with valid key: %v", err)
		}
		if strings.Contains(buf.String(), secret) {
			t.Fatalf("admin key appeared in log output: %s", buf.String())
		}
	})
}
