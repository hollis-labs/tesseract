package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hollis-labs/libs/core/util/apppaths"
	"github.com/hollis-labs/tesseract/internal/config"
	"github.com/hollis-labs/tesseract/internal/contextstore"
)

// hermeticLayout isolates the daemon's go-apppaths resolution into a per-test
// temp directory by pinning all four $XDG_*_HOME roots. Without this, a
// run()/runServe-based test would resolve the real
// ~/.local/state/tesseract/queue.db and collide with the live daemon and the
// per-agent MCP servers. CW-20260517-0066.
// TestMain points the go-secrets managed store at an empty directory so no test
// can read a developer's real file:// credentials.
func TestMain(m *testing.M) {
	if os.Getenv("TESSERACT_TEST_SUBSTRATE_STDIO") == "1" {
		os.Exit(run(context.Background(), []string{"mcp"}, os.Stdout, os.Stderr))
	}
	dir, err := os.MkdirTemp("", "tesseract-secrets-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("XDG_STATE_HOME", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func hermeticLayout(t *testing.T) paths.Layout {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	layout, err := config.ResolveLayout()
	if err != nil {
		t.Fatalf("resolve hermetic layout: %v", err)
	}
	return layout
}

func TestShutdownTelemetryUsesFreshBoundedContext(t *testing.T) {
	const timeout = 100 * time.Millisecond
	called := false
	err := shutdownTelemetry(func(ctx context.Context) error {
		called = true
		if err := ctx.Err(); err != nil {
			t.Fatalf("shutdown context starts canceled: %v", err)
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("shutdown context has no deadline")
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || remaining > timeout {
			t.Fatalf("shutdown deadline remaining = %s, want (0, %s]", remaining, timeout)
		}
		return nil
	}, timeout)
	if err != nil {
		t.Fatalf("shutdownTelemetry: %v", err)
	}
	if !called {
		t.Fatal("shutdown function was not called")
	}
}

func TestShutdownTelemetryHonorsTimeout(t *testing.T) {
	err := shutdownTelemetry(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdownTelemetry error = %v, want context deadline exceeded", err)
	}
}

func TestRunServeFlagValidationPath(t *testing.T) {
	hermeticLayout(t)

	stdout, err := os.CreateTemp(t.TempDir(), "stdout-*.log")
	if err != nil {
		t.Fatalf("create stdout temp: %v", err)
	}
	defer stdout.Close()
	stderr, err := os.CreateTemp(t.TempDir(), "stderr-*.log")
	if err != nil {
		t.Fatalf("create stderr temp: %v", err)
	}
	defer stderr.Close()

	code := run(context.Background(), []string{"serve", "--managed-auth", "--static-token", "x"}, stdout, stderr)
	if code == 0 {
		t.Fatalf("expected non-zero code for invalid args")
	}
	if _, err := stderr.Seek(0, 0); err != nil {
		t.Fatalf("seek stderr: %v", err)
	}
	data := &bytes.Buffer{}
	if _, err := data.ReadFrom(stderr); err != nil {
		t.Fatalf("read stderr: %v", err)
	}
	if data.Len() == 0 {
		t.Fatalf("expected stderr output for invalid args")
	}
}

func TestRunRejectsInvalidRetentionConfigBeforeOpeningStore(t *testing.T) {
	layout := hermeticLayout(t)
	if err := os.MkdirAll(layout.ConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(layout.ConfigDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("workspace:\n  retention:\n    purge_enabled: true\n    batch_size: null\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, err := os.CreateTemp(t.TempDir(), "stdout-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := os.CreateTemp(t.TempDir(), "stderr-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()

	if code := run(context.Background(), []string{"serve", "--addr", "127.0.0.1:0"}, stdout, stderr); code == 0 {
		t.Fatal("serve accepted explicitly invalid retention configuration")
	}
	if _, seekErr := stderr.Seek(0, 0); seekErr != nil {
		t.Fatal(seekErr)
	}
	message, err := io.ReadAll(stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(message, []byte(config.ErrWorkspaceRetentionConfig.Error())) {
		t.Fatalf("startup error = %q", message)
	}
	if _, statErr := os.Stat(layout.MainDB()); !os.IsNotExist(statErr) {
		t.Fatalf("invalid retention config opened the store: stat error=%v", statErr)
	}
}

func TestHasActiveAuthTokensFromMetadata(t *testing.T) {
	root := t.TempDir()
	s, err := contextstore.Open(context.Background(), contextstore.Config{
		RootDir:    root,
		RecordsDir: filepath.Join(root, "data", "records"),
		DBPath:     filepath.Join(root, "data", "index", "context.db"),
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	if ok, err := s.HasActiveAuthTokens(context.Background()); err != nil || ok {
		t.Fatalf("expected no active tokens, got ok=%v err=%v", ok, err)
	}
	token, _, err := s.IssueAuthToken(context.Background(), "admin", 0)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	if ok, err := s.HasActiveAuthTokens(context.Background()); err != nil || !ok {
		t.Fatalf("expected active token, got ok=%v err=%v", ok, err)
	}
	if err := s.RevokeAuthToken(context.Background(), token); err != nil {
		t.Fatalf("revoke token: %v", err)
	}
	if ok, err := s.HasActiveAuthTokens(context.Background()); err != nil || ok {
		t.Fatalf("expected no active tokens after revoke, got ok=%v err=%v", ok, err)
	}
}
