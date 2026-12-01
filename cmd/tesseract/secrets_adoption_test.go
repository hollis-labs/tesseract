package main

import (
	"context"
	"os"
	"strings"
	"testing"

	secrets "github.com/hollis-labs/libs/security/secrets"
	"github.com/hollis-labs/tesseract/internal/config"
)

// putSecret writes value into the managed go-secrets store under the test's
// XDG_STATE_HOME, the same way `secrets set` would.
func putSecret(t *testing.T, ref, value string) {
	t.Helper()
	if os.Getenv("XDG_STATE_HOME") == "" {
		t.Fatal("XDG_STATE_HOME must be a test directory")
	}
	if err := secrets.New().Set(context.Background(), ref, strings.NewReader(value)); err != nil {
		t.Fatalf("put %s: %v", ref, err)
	}
}

func isolatedState(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

func TestEmbedderKeyResolution(t *testing.T) {
	isolatedState(t)
	cfg := config.Defaults()

	// Default reference absent: documented degrade, no error.
	if e, err := createEmbedder(cfg); e != nil || err != nil {
		t.Fatalf("absent default key: embedder=%v err=%v", e != nil, err)
	}
	// Explicit reference absent: fail closed.
	cfg.Embedding.APIKeyRef = "file://tesseract/absent"
	if e, err := createEmbedder(cfg); e != nil || err == nil {
		t.Fatalf("absent explicit key: embedder=%v err=%v", e != nil, err)
	}
	// A literal pasted into api_key_ref is rejected without echoing it.
	cfg.Embedding.APIKeyRef = "sk-literal-should-never-appear"
	_, err := createEmbedder(cfg)
	if err == nil || strings.Contains(err.Error(), "sk-literal") {
		t.Fatalf("literal in api_key_ref: err=%v", err)
	}
	// Present: embedder built, no env var involved.
	t.Setenv("OPENAI_API_KEY", "")
	putSecret(t, "file://tesseract/openai-api-key", "k")
	cfg.Embedding.APIKeyRef = ""
	if e, err := createEmbedder(cfg); e == nil || err != nil {
		t.Fatalf("present key: embedder=%v err=%v", e != nil, err)
	}
	// Environment alone does not supply a key.
	isolatedState(t)
	t.Setenv("OPENAI_API_KEY", "env-key-ignored")
	if e, _ := createEmbedder(config.Defaults()); e != nil {
		t.Fatal("OPENAI_API_KEY env var was honored")
	}
}

func TestSynthesisKeyResolution(t *testing.T) {
	isolatedState(t)
	cfg := config.Defaults()
	cfg.Synthesis.Provider = "anthropic"
	if p, err := createSynthesisProvider(cfg, os.Stderr); p != nil || err != nil {
		t.Fatalf("absent default: p=%v err=%v", p != nil, err)
	}
	cfg.Synthesis.APIKeyRef = "file://tesseract/absent"
	if _, err := createSynthesisProvider(cfg, os.Stderr); err == nil {
		t.Fatal("absent explicit synthesis ref did not fail closed")
	}
	cfg.Synthesis.APIKeyRef = ""
	putSecret(t, "file://tesseract/anthropic-api-key", "k")
	if p, err := createSynthesisProvider(cfg, os.Stderr); p == nil || err != nil {
		t.Fatalf("present: p=%v err=%v", p != nil, err)
	}
}
