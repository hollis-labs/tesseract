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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hollis-labs/tesseract/internal/contextstore"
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
