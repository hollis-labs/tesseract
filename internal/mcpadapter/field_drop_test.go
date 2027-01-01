package mcpadapter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	gomcpserver "github.com/hollis-labs/libs/mcp/plugin-mcp/go-mcp/server"
	"github.com/hollis-labs/tesseract/internal/knowledge"
)

const atlasNS = "project/atlas/knowledge/assets"

func atlasArgs(key string, extra map[string]any) map[string]any {
	args := map[string]any{
		"namespace": atlasNS, "key": key, "kind": "note", "source": "manual",
		"pointer_scheme": "file", "pointer_locator": "/atlas/" + key,
		"summary": "asset " + key, "body": "original body",
		"data":            `{"id":"` + key + `","asset_kind":"vehicle"}`,
		"consumer_state":  `{"state":"canonical"}`,
		"author_agent_id": "seed", "session_id": "seed-session",
	}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func TestWriteToolsDeclareClearFieldsAndAmendIsRegistered(t *testing.T) {
	a := newMemoryAdapter(t, "memory:write")
	a.KnowledgeStore = knowledge.New(a.MemoryStore)
	srv := gomcpserver.NewServer("test", "0.0.0")
	a.RegisterAllTools(srv)
	for _, tool := range []string{"memory_write", "knowledge_write", "tesseract_amend"} {
		def, ok := toolDef(srv, tool)
		if !ok {
			t.Fatalf("%s not registered", tool)
		}
		raw, _ := json.Marshal(def.InputSchema)
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		want := "clear_fields"
		if tool == "tesseract_amend" {
			want = "append_body"
		}
		if _, ok := schema.Properties[want]; !ok {
			t.Errorf("%s does not declare %q", tool, want)
		}
		for _, r := range schema.Required {
			if r == "clear_fields" || r == "append_body" {
				t.Errorf("%s requires %q; it is optional", tool, r)
			}
		}
	}
}

func TestKnowledgeWrite_OmittingDataIsRefusedAsFieldDroppedAndClearFieldsDropsIt(t *testing.T) {
	a := newMemoryAdapter(t, "memory:write")
	a.KnowledgeStore = knowledge.New(a.MemoryStore)
	call := func(args map[string]any) map[string]any {
		t.Helper()
		res, err := a.handleKnowledgeWrite(context.Background(), args)
		if err != nil {
			t.Fatalf("handleKnowledgeWrite: %v", err)
		}
		return parseResult(t, res)
	}
	first := call(atlasArgs("ATLAS-ASSET-219", nil))
	head, _ := first["revision_id"].(string)
	if head == "" {
		t.Fatalf("seed failed: %v", first)
	}

	bare := atlasArgs("ATLAS-ASSET-219", map[string]any{"body": "original body\nRenamed."})
	delete(bare, "data")
	delete(bare, "consumer_state")
	refused := call(bare)
	if refused["code"] != string(codeFieldDropped) {
		t.Fatalf("code = %v, want %s; body=%v", refused["code"], codeFieldDropped, refused)
	}
	msg, _ := refused["message"].(string)
	for _, want := range []string{"data", "consumer_state", head, "tesseract_amend", "clear_fields"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q: %s", want, msg)
		}
	}

	bare["clear_fields"] = `["data","consumer_state"]`
	cleared := call(bare)
	if cleared["code"] != nil {
		t.Fatalf("clear_fields write refused: %v", cleared)
	}
	wc, _ := cleared["provenance"].(map[string]any)["write_context"].(map[string]any)
	got, _ := json.Marshal(wc["cleared_fields"])
	if string(got) != `["data","consumer_state"]` {
		t.Errorf("cleared_fields = %s", got)
	}
	// A native array is accepted like every other array argument here.
	bad := atlasArgs("ATLAS-ASSET-219", map[string]any{"clear_fields": []any{"body"}})
	delete(bad, "data")
	if res := call(bad); res["code"] != string(codeValidationError) {
		t.Errorf("unknown clear_fields entry: %v", res)
	}
}

func TestMemoryWrite_OmittingDataIsRefusedAsFieldDropped(t *testing.T) {
	a := newMemoryAdapter(t, "memory:write")
	call := func(args map[string]any) map[string]any {
		t.Helper()
		res, err := a.handleMemoryWrite(context.Background(), args)
		if err != nil {
			t.Fatalf("handleMemoryWrite: %v", err)
		}
		return parseResult(t, res)
	}
	args := func(extra map[string]any) map[string]any {
		m := map[string]any{
			"namespace": "project/atlas/memory/notes", "memory_key": "drop.me", "actor": "agent",
			"author_agent_id": "a", "trigger": "explicit", "session_id": "s", "derived_from": "project",
			"confidence": 0.9, "payload_summary": "s", "data": `{"k":"v"}`,
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	if res := call(args(nil)); res["revision_id"] == nil {
		t.Fatalf("seed: %v", res)
	}
	bare := args(map[string]any{"payload_summary": "edited"})
	delete(bare, "data")
	if res := call(bare); res["code"] != string(codeFieldDropped) {
		t.Fatalf("code = %v, want field_dropped; %v", res["code"], res)
	}
	bare["clear_fields"] = []any{"data"}
	if res := call(bare); res["code"] != nil {
		t.Fatalf("clear_fields write refused: %v", res)
	}
}

func TestTesseractAmend_AddsALineAndKeepsDataByteIdentical(t *testing.T) {
	a := newMemoryAdapter(t, "memory:write")
	a.KnowledgeStore = knowledge.New(a.MemoryStore)
	write := func(args map[string]any) map[string]any {
		res, err := a.handleKnowledgeWrite(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		return parseResult(t, res)
	}
	amend := func(args map[string]any) map[string]any {
		res, err := a.handleTesseractAmend(context.Background(), args)
		if err != nil {
			t.Fatalf("handleTesseractAmend: %v", err)
		}
		return parseResult(t, res)
	}
	first := write(atlasArgs("ATLAS-ASSET-398", nil))
	head, _ := first["revision_id"].(string)
	payload, _ := first["payload"].(map[string]any)
	wantData, _ := json.Marshal(payload["data"])

	out := amend(map[string]any{
		"namespace": atlasNS, "key": "ATLAS-ASSET-398", "append_body": "Renamed: now Harbor Gate.",
		"author_agent_id": "upkeep", "session_id": "upkeep-session",
	})
	if out["code"] != nil {
		t.Fatalf("amend refused: %v", out)
	}
	if out["supersedes"] != head {
		t.Errorf("supersedes = %v, want %s", out["supersedes"], head)
	}
	np, _ := out["payload"].(map[string]any)
	if np["body"] != "original body\nRenamed: now Harbor Gate." {
		t.Errorf("body = %q", np["body"])
	}
	gotData, _ := json.Marshal(np["data"])
	if string(gotData) != string(wantData) {
		t.Errorf("data not byte-identical: %s vs %s", gotData, wantData)
	}
	cs, _ := json.Marshal(out["consumer_state"])
	if string(cs) != `{"state":"canonical"}` {
		t.Errorf("consumer_state = %s", cs)
	}
	if facets, _ := out["facets"].(map[string]any); facets["kind"] != "note" {
		t.Errorf("facets = %v", facets)
	}

	// Errors carry their own codes.
	if r := amend(map[string]any{"namespace": atlasNS, "key": "no.such", "append_body": "x", "author_agent_id": "u", "session_id": "s"}); r["code"] != string(codeNotFound) {
		t.Errorf("missing record: %v", r)
	}
	if r := amend(map[string]any{"namespace": atlasNS, "key": "ATLAS-ASSET-398", "author_agent_id": "u", "session_id": "s"}); r["code"] != string(codeValidationError) {
		t.Errorf("nothing to amend: %v", r)
	}
	if r := amend(map[string]any{"namespace": atlasNS, "key": "ATLAS-ASSET-398", "append_body": "x", "expected_revision_id": head, "author_agent_id": "u", "session_id": "s"}); r["code"] != string(codeRevisionConflict) {
		t.Errorf("stale head: %v", r)
	}
	if r := amend(map[string]any{"namespace": atlasNS, "key": "ATLAS-ASSET-398", "tags": `["a","b"]`, "author_agent_id": "u", "session_id": "s"}); r["code"] != nil {
		t.Errorf("tags replace: %v", r)
	}
}

func TestKnowledgeWrite_PointerToNilOrOmittedIsFieldDroppedOverMCP(t *testing.T) {
	a := newMemoryAdapter(t, "memory:write")
	a.KnowledgeStore = knowledge.New(a.MemoryStore)
	call := func(args map[string]any) map[string]any {
		t.Helper()
		res, err := a.handleKnowledgeWrite(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		return parseResult(t, res)
	}
	plain := func(scheme, locator string, extra map[string]any) map[string]any {
		args := atlasArgs("ptr.mcp", map[string]any{"pointer_scheme": scheme, "pointer_locator": locator, "summary": "edited"})
		delete(args, "data")
		delete(args, "consumer_state")
		for k, v := range extra {
			args[k] = v
		}
		return args
	}
	seed := call(plain("file", "/atlas/x", nil))
	head, _ := seed["revision_id"].(string)
	if head == "" {
		t.Fatalf("seed: %v", seed)
	}
	if r := call(plain("nil", "none", nil)); r["code"] != string(codeFieldDropped) {
		t.Fatalf("file -> nil: %v", r)
	}
	omitted := plain("", "", nil)
	delete(omitted, "pointer_scheme")
	delete(omitted, "pointer_locator")
	if r := call(omitted); r["code"] != string(codeFieldDropped) {
		t.Fatalf("omitted pointer: %v", r)
	}
	omitted["clear_fields"] = `["pointer"]`
	if r := call(omitted); r["code"] != string(codeValidationError) {
		t.Fatalf("omitted pointer with the flag: %v", r)
	}
	ok := call(plain("nil", "none", map[string]any{"clear_fields": `["pointer"]`, "expected_revision_id": head}))
	if ok["code"] != nil {
		t.Fatalf("nil + clear_fields: %v", ok)
	}
	wc, _ := ok["provenance"].(map[string]any)["write_context"].(map[string]any)
	if got, _ := json.Marshal(wc["cleared_fields"]); string(got) != `["pointer"]` {
		t.Errorf("cleared_fields = %s", got)
	}
}

func TestMemoryPromote_OntoAProtectedHeadIsFieldDroppedOverMCP(t *testing.T) {
	a := newMemoryAdapter(t, "memory:write")
	write := func(ns string, extra map[string]any) map[string]any {
		args := map[string]any{
			"namespace": ns, "memory_key": "promote.collide", "actor": "user", "author_agent_id": "a", "trigger": "explicit",
			"session_id": "s", "derived_from": "user", "confidence": 0.9, "payload_summary": "note",
		}
		for k, v := range extra {
			args[k] = v
		}
		res, err := a.handleMemoryWrite(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		return parseResult(t, res)
	}
	target := write("user/chrispian/memory/notes", map[string]any{"data": `{"keep":"me"}`})
	src := write("user/chrispian/session/sess123/memory/notes", nil)
	res, err := a.handleMemoryPromote(context.Background(), map[string]any{
		"source_namespace": "user/chrispian/session/sess123/memory/notes", "source_memory_id": src["memory_id"],
		"target_namespace": "user/chrispian/memory/notes", "actor_agent_id": "a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := parseResult(t, res); got["code"] != string(codeFieldDropped) {
		t.Fatalf("promote: %v", got)
	}
	cur, err := a.MemoryStore.GetCurrent(context.Background(), "user/chrispian/memory/notes", "promote.collide")
	if err != nil || cur.RevisionID != target["revision_id"] {
		t.Errorf("target changed: %+v err=%v", cur, err)
	}
}
