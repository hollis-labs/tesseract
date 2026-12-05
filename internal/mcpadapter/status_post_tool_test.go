package mcpadapter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	gomcpserver "github.com/hollis-labs/libs/mcp/plugin-mcp/go-mcp/server"
	auth "github.com/hollis-labs/libs/security/auth"
)

// The whole declaration (as tools/list serves it) must stay under 1 KB: agy
// drops tools whose schema is over ~2.2 KB, and this tool exists for agy.
func TestStatusPostDeclarationIsSmall(t *testing.T) {
	a, _ := newEventAdapter(t)
	srv := gomcpserver.NewServer("test", "0.0.0")
	a.RegisterAllTools(srv)
	def, ok := toolDef(srv, "status_post")
	if !ok {
		t.Fatal("status_post not registered")
	}
	b, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("status_post declaration: %d bytes", len(b))
	if len(b) >= 1024 {
		t.Fatalf("status_post declaration is %d bytes, want < 1024: %s", len(b), b)
	}
	schema, _ := json.Marshal(def.InputSchema)
	for _, want := range []string{`"workstream_id"`, `"slice"`, `"summary"`, `"body"`, `"next_check"`, `"needs-input"`} {
		if !strings.Contains(string(schema), want) {
			t.Fatalf("schema lacks %s: %s", want, schema)
		}
	}
}

// status_post writes exactly what `ov post` writes, so the post shows in `ov feed`.
func TestStatusPostWritesTheOvShape(t *testing.T) {
	a, _ := newEventAdapter(t)
	a.CallerAgentID = "Agy-Seat_1"
	out := callEventTool(t, a.handleStatusPost, map[string]any{
		"workstream_id": "overnight-20261205", "slice": "agy-check", "state": "needs-input",
		"summary": "need a decision", "next_check": "08:30Z",
	})
	if strings.Contains(out, `"code":`) {
		t.Fatalf("status_post failed: %s", out)
	}
	list := callEventTool(t, a.handleEventList, map[string]any{
		"namespaces": `["project/"]`, "workstream_id": "overnight-20261205", "payload_mode": "full",
	})
	var page struct {
		Entries []struct {
			Namespace string         `json:"namespace"`
			Payload   map[string]any `json:"payload"`
			State     map[string]any `json:"consumer_state"`
			Author    any            `json:"author_agent_id"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(list), &page); err != nil {
		t.Fatalf("decode %s: %v", list, err)
	}
	if len(page.Entries) != 1 {
		t.Fatalf("want 1 entry, got %s", list)
	}
	e := page.Entries[0]
	if e.Namespace != "project/agy-seat-1/event/status" {
		t.Fatalf("namespace = %q", e.Namespace)
	}
	cs := e.State // ov reads payload.consumer_state, else the entry consumer_state
	if pcs, ok := e.Payload["consumer_state"].(map[string]any); ok {
		cs = pcs
	}
	want := map[string]string{"channel": "status", "slice": "agy-check", "state": "needs-input", "subject_urn": "workstream:overnight-20261205", "next_check": "08:30Z"}
	for k, v := range want {
		if cs[k] != v {
			t.Fatalf("consumer_state[%s] = %v, want %s (payload %v)", k, cs[k], v, e.Payload)
		}
	}
	if e.Payload["summary"] != "need a decision" || e.Payload["body"] != "need a decision" {
		t.Fatalf("summary/body: %v", e.Payload)
	}
}

func TestStatusPostAuthorIsTheCaller(t *testing.T) {
	a, _ := newEventAdapter(t)
	ctx := context.Background()
	if got := a.statusAuthor(ctx); got != "event" {
		t.Fatalf("managed token label: got %q", got)
	}
	a.CallerAgentID = "orchestrator"
	if got := a.statusAuthor(ctx); got != "orchestrator" {
		t.Fatalf("launcher agent id wins over the token label: got %q", got)
	}
	warden := auth.WithPrincipal(ctx, auth.Principal{Verified: true, ID: "agent:agent-system/worker-surface"})
	if got := a.statusAuthor(warden); got != "worker-surface" {
		t.Fatalf("a verified Warden agent wins: got %q", got)
	}
	tether := auth.WithPrincipal(ctx, auth.Principal{Verified: true, ID: "msg://agent/a1"})
	if got := a.statusAuthor(tether); got != "a1" {
		t.Fatalf("a verified Tether agent wins: got %q", got)
	}
	unverified := auth.WithPrincipal(ctx, auth.Principal{ID: "agent:agent-system/spoof"})
	if got := a.statusAuthor(unverified); got != "orchestrator" {
		t.Fatalf("an unverified principal is ignored: got %q", got)
	}
}

func TestStatusPostRejectsBadInput(t *testing.T) {
	a, _ := newEventAdapter(t)
	for name, args := range map[string]map[string]any{
		"bad state":     {"workstream_id": "w", "slice": "s", "state": "finished", "summary": "x"},
		"no slice":      {"workstream_id": "w", "slice": "", "state": "done", "summary": "x"},
		"no workstream": {"workstream_id": " ", "slice": "s", "state": "done", "summary": "x"},
	} {
		if out := callEventTool(t, a.handleStatusPost, args); !strings.Contains(out, "validation") {
			t.Fatalf("%s: want a validation error, got %s", name, out)
		}
	}
}
