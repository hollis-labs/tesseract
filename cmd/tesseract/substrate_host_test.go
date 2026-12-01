package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hollis-labs/tesseract/internal/contextstore"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSubstrateServeMigratedCorpusAndMCP(t *testing.T) {
	layout := hermeticLayout(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	source, err := contextstore.Open(ctx, contextstore.Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	for ns, payload := range map[string]string{
		"project/fixture/open": `{"marker":"available-fixture"}`,
		"user/fixture/closed":  `{"marker":"restricted-fixture"}`,
	} {
		_, err := source.AppendRecord(ctx, contextstore.AppendInput{
			Namespace: ns, Key: "test", Actor: "fixture", Payload: json.RawMessage(payload),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	snapshot := filepath.Join(t.TempDir(), "corpus-backup")
	if err := source.ExportBackup(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreCorpusBackup(ctx, snapshot, layout.MainDB(), filepath.Join(layout.StateDir(), "records")); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	const readCredential, unconfiguredCredential = "test-restricted-token", "test-no-grant-token"
	overlay := fmt.Sprintf(`
auth:
  api_keys:
    - id: reader
      hash: %x
      scopes: [tesseract.read, tesseract.mcp]
    - id: unconfigured
      hash: %x
      scopes: [tesseract.read, tesseract.mcp]
tesseract:
  principals:
    reader: ["project/fixture/*"]
`, sha256.Sum256([]byte(readCredential)), sha256.Sum256([]byte(unconfiguredCredential)))
	cfg := filepath.Join(t.TempDir(), "substrate.yaml")
	if err := os.WriteFile(cfg, []byte(overlay), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBSTRATE_CONFIG", cfg)
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"serve", "--addr", addr}, os.Stdout, os.Stderr)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("serve exited with code %d", code)
			}
		case <-time.After(5 * time.Second):
			t.Error("serve did not stop gracefully")
		}
	})

	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	for {
		res, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("serve did not reach readiness")
		case <-time.After(15 * time.Millisecond):
		}
	}

	request := func(route, token, body string, status int, want string) {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if method == http.MethodPost {
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != status || !strings.Contains(string(b), want) || strings.Contains(string(b), "restricted-fixture") {
			t.Fatalf("%s returned %d %s; want status %d and %q", route, res.StatusCode, b, status, want)
		}
	}
	open := "/v1/context/head?namespace=project/fixture/open&key=test"
	request(open, "", "", http.StatusUnauthorized, "auth_required")
	request(open, readCredential, "", http.StatusOK, "available-fixture")
	request(open, unconfiguredCredential, "", http.StatusForbidden, "insufficient_scope")
	request("/v1/context/head?namespace=user/fixture/closed&key=test", readCredential, "", http.StatusForbidden, "namespace_not_permitted")
	request("/mcp", readCredential, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, http.StatusOK, "tesseract_recall")
	mcpGet := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tesseract_get","arguments":{"domain":"context","namespace":"%s","key":"test"}}}`
	request("/mcp", readCredential, fmt.Sprintf(mcpGet, "project/fixture/open"), http.StatusOK, "project/fixture/open")
	request("/mcp", readCredential, fmt.Sprintf(mcpGet, "user/fixture/closed"), http.StatusOK, "namespace_not_permitted")
	request("/mcp", unconfiguredCredential, fmt.Sprintf(mcpGet, "project/fixture/open"), http.StatusOK, "insufficient_scope")
}

func TestSubstrateMCPRevalidatesRotatedFile(t *testing.T) {
	hermeticLayout(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	file := filepath.Join(dir, "credential")
	const initial, rotated = "fixture-initial", "fixture-rotated"
	rotate := func(value string) {
		t.Helper()
		replacement := filepath.Join(dir, "replacement")
		if err := os.WriteFile(replacement, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, file); err != nil {
			t.Fatal(err)
		}
	}
	rotate(initial)
	overlay := fmt.Sprintf(`
auth:
  api_keys:
    - id: initial
      hash: %x
      scopes: [tesseract.read, tesseract.mcp]
    - id: rotated
      hash: %x
      scopes: [tesseract.read]
mcp:
  stdio_token_file: %q
tesseract:
  principals:
    initial: ["project/fixture/*"]
    rotated: ["project/fixture/*"]
`, sha256.Sum256([]byte(initial)), sha256.Sum256([]byte(rotated)), file)
	cfg := filepath.Join(dir, "substrate.yaml")
	if err := os.WriteFile(cfg, []byte(overlay), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBSTRATE_CONFIG", cfg)

	child := exec.CommandContext(ctx, os.Args[0])
	child.Env = append(os.Environ(), "TESSERACT_TEST_SUBSTRATE_STDIO=1")
	child.Stderr = os.Stderr
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "rehearsal", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpsdk.CommandTransport{Command: child}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	call := func(wantCode string) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
			Name: "tesseract_skills", Arguments: map[string]any{},
		})
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError != (wantCode != "") || !strings.Contains(string(body), wantCode) {
			t.Fatalf("tool reply error=%t, want %q: %s", result.IsError, wantCode, body)
		}
	}
	call("")
	rotate(rotated)
	call("insufficient_scope")
	rotate("invalid")
	call("auth_required")
	rotate(initial)
	call("")
}
