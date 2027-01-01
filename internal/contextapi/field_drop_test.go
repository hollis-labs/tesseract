package contextapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func atlasBody(key string, extra map[string]any) map[string]any {
	body := guardKnowledgeBody(key, map[string]any{
		"namespace":      "user/chrispian/knowledge/assets",
		"body":           "original body",
		"data":           map[string]any{"id": key, "asset_kind": "vehicle", "immediate_composition": []string{"hull"}},
		"consumer_state": map[string]any{"state": "canonical"},
	})
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func TestKnowledgeWrite_OmittingDataAnswers409FieldDropped(t *testing.T) {
	srv := newKnowledgeTestServer(t)
	status, first := guardPost(t, srv, "/v1/knowledge/write", atlasBody("ATLAS-ASSET-471", nil))
	if status != http.StatusOK {
		t.Fatalf("seed: %d %v", status, first)
	}
	head, _ := first["revision_id"].(string)

	bare := atlasBody("ATLAS-ASSET-471", map[string]any{"body": "original body\nRenamed."})
	delete(bare, "data")
	delete(bare, "consumer_state")
	status, refused := guardPost(t, srv, "/v1/knowledge/write", bare)
	if status != http.StatusConflict || refused["code"] != "field_dropped" {
		t.Fatalf("status=%d code=%v, want 409 field_dropped; body=%v", status, refused["code"], refused)
	}
	details, _ := refused["details"].(map[string]any)
	fields, _ := json.Marshal(details["fields"])
	if string(fields) != `["data","consumer_state"]` || details["current_revision_id"] != head {
		t.Errorf("details = %v, want fields [data consumer_state] on head %s", details, head)
	}
	if msg, _ := refused["message"].(string); !strings.Contains(msg, "clear_fields") || !strings.Contains(msg, "tesseract_amend") {
		t.Errorf("message does not teach the way out: %v", msg)
	}

	// The head is untouched by the refusal.
	if code, again := guardPost(t, srv, "/v1/knowledge/write", atlasBody("ATLAS-ASSET-471", map[string]any{"expected_revision_id": head})); code != http.StatusOK {
		t.Errorf("head moved after a refused write: %d %v", code, again)
	}

	// Clearing on purpose works and is recorded.
	bare["clear_fields"] = []string{"data", "consumer_state"}
	status, cleared := guardPost(t, srv, "/v1/knowledge/write", bare)
	if status != http.StatusOK {
		t.Fatalf("clear_fields write: %d %v", status, cleared)
	}
	wc, _ := cleared["provenance"].(map[string]any)["write_context"].(map[string]any)
	got, _ := json.Marshal(wc["cleared_fields"])
	if string(got) != `["data","consumer_state"]` {
		t.Errorf("cleared_fields = %s", got)
	}
	if payload, _ := cleared["payload"].(map[string]any); payload["data"] != nil {
		t.Errorf("data survived the clear: %v", payload["data"])
	}

	// Naming a field the request also sends is a 400.
	both := atlasBody("ATLAS-ASSET-471", map[string]any{"clear_fields": []string{"data"}})
	if status, res := guardPost(t, srv, "/v1/knowledge/write", both); status != http.StatusBadRequest || res["code"] != "validation_error" {
		t.Errorf("clear_fields naming a sent field: %d %v", status, res)
	}
}

func TestMemoryWrite_OmittingConsumerStateAnswers409FieldDropped(t *testing.T) {
	srv := newMemoryTestServer(t)
	body := func(extra map[string]any) map[string]any {
		m := map[string]any{
			"namespace": "user/chrispian/memory/notes", "actor": "user", "memory_key": "drop.http.memory",
			"author": map[string]any{"agent_id": "claude"}, "trigger": "explicit",
			"session_id": "s", "derived_from": "user", "confidence": 0.9, "summary": "s",
			"data": map[string]any{"k": "v"}, "consumer_state": map[string]any{"s": 1},
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	if status, first := guardPost(t, srv, "/v1/memory/write", body(nil)); status != http.StatusOK {
		t.Fatalf("seed: %d %v", status, first)
	}
	bare := body(map[string]any{"summary": "edited"})
	delete(bare, "consumer_state")
	status, refused := guardPost(t, srv, "/v1/memory/write", bare)
	if status != http.StatusConflict || refused["code"] != "field_dropped" {
		t.Fatalf("status=%d code=%v; body=%v", status, refused["code"], refused)
	}
	details, _ := refused["details"].(map[string]any)
	if fields, _ := json.Marshal(details["fields"]); string(fields) != `["consumer_state"]` {
		t.Errorf("fields = %s", fields)
	}
	bare["clear_fields"] = []string{"consumer_state"}
	if status, res := guardPost(t, srv, "/v1/memory/write", bare); status != http.StatusOK {
		t.Errorf("clear_fields: %d %v", status, res)
	}
}

func TestMemoryAmend_OverHTTP(t *testing.T) {
	srv := newKnowledgeTestServer(t)
	status, first := guardPost(t, srv, "/v1/knowledge/write", atlasBody("ATLAS-ASSET-472", nil))
	if status != http.StatusOK {
		t.Fatalf("seed: %d %v", status, first)
	}
	head, _ := first["revision_id"].(string)
	wantData, _ := json.Marshal(first["payload"].(map[string]any)["data"])

	amend := func(extra map[string]any) (int, map[string]any) {
		body := map[string]any{
			"namespace": "user/chrispian/knowledge/assets", "actor": "user", "key": "ATLAS-ASSET-472",
			"author": map[string]any{"agent_id": "upkeep"}, "session_id": "upkeep-session",
		}
		for k, v := range extra {
			body[k] = v
		}
		return guardPost(t, srv, "/v1/memory/amend", body)
	}

	status, out := amend(map[string]any{"append_body": "Renamed: now Harbor Gate.", "add_tags": []string{"renamed"}})
	if status != http.StatusOK {
		t.Fatalf("amend: %d %v", status, out)
	}
	payload := out["payload"].(map[string]any)
	gotData, _ := json.Marshal(payload["data"])
	if string(gotData) != string(wantData) {
		t.Errorf("data not byte-identical: %s vs %s", gotData, wantData)
	}
	if payload["body"] != "original body\nRenamed: now Harbor Gate." || out["supersedes"] != head {
		t.Errorf("body=%q supersedes=%v", payload["body"], out["supersedes"])
	}
	if cs, _ := json.Marshal(out["consumer_state"]); string(cs) != `{"state":"canonical"}` {
		t.Errorf("consumer_state = %s", cs)
	}
	if tags, _ := json.Marshal(out["tags"]); string(tags) != `["renamed"]` {
		t.Errorf("tags = %s", tags)
	}

	if status, res := amend(map[string]any{"append_body": "x", "expected_revision_id": head}); status != http.StatusConflict || res["code"] != "revision_conflict" {
		t.Errorf("stale head: %d %v", status, res)
	}
	if status, res := amend(map[string]any{}); status != http.StatusBadRequest || res["code"] != "validation_error" {
		t.Errorf("nothing to amend: %d %v", status, res)
	}
	if status, res := amend(map[string]any{"key": "no.such", "append_body": "x"}); status != http.StatusNotFound || res["code"] != "not_found" {
		t.Errorf("missing record: %d %v", status, res)
	}
}

func pointerBody(key, scheme, locator string, extra map[string]any) map[string]any {
	b := guardKnowledgeBody(key, map[string]any{"summary": "edited " + key})
	if scheme == "" {
		delete(b, "pointer")
	} else {
		b["pointer"] = map[string]any{"scheme": scheme, "locator": locator}
	}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// A real pointer that would become "nil" or vanish needs an explicit clear, and
// the refusal leaves the head alone (CR F-01).
func TestKnowledgeWrite_PointerToNilOrOmittedAnswers409(t *testing.T) {
	srv := newKnowledgeTestServer(t)
	status, first := guardPost(t, srv, "/v1/knowledge/write", pointerBody("ptr.http", "file", "/atlas/x", map[string]any{"summary": "seed"}))
	if status != http.StatusOK {
		t.Fatalf("seed: %d %v", status, first)
	}
	head, _ := first["revision_id"].(string)

	for name, body := range map[string]map[string]any{
		"nil replacement": pointerBody("ptr.http", "nil", "none", nil),
		"omitted pointer": pointerBody("ptr.http", "", "", nil),
	} {
		code, res := guardPost(t, srv, "/v1/knowledge/write", body)
		if code != http.StatusConflict || res["code"] != "field_dropped" {
			t.Fatalf("%s: status=%d code=%v, want 409 field_dropped; %v", name, code, res["code"], res)
		}
		details, _ := res["details"].(map[string]any)
		if f, _ := json.Marshal(details["fields"]); string(f) != `["pointer"]` || details["current_revision_id"] != head {
			t.Errorf("%s: details = %v", name, details)
		}
	}
	// Omitting the pointer with the flag is still a validation error: the facet is required; the clear is "nil".
	if code, res := guardPost(t, srv, "/v1/knowledge/write", pointerBody("ptr.http", "", "", map[string]any{"clear_fields": []string{"pointer"}})); code != http.StatusBadRequest || res["code"] != "validation_error" {
		t.Errorf("omitted + clear: %d %v", code, res)
	}
	// The head did not move: writing against it as the expected head still works, and then nil + the flag clears.
	code, cleared := guardPost(t, srv, "/v1/knowledge/write", pointerBody("ptr.http", "nil", "none", map[string]any{"clear_fields": []string{"pointer"}, "expected_revision_id": head}))
	if code != http.StatusOK {
		t.Fatalf("nil + clear_fields: %d %v", code, cleared)
	}
	wc, _ := cleared["provenance"].(map[string]any)["write_context"].(map[string]any)
	if got, _ := json.Marshal(wc["cleared_fields"]); string(got) != `["pointer"]` {
		t.Errorf("cleared_fields = %s", got)
	}
}

// Promotion onto a key whose head carries data or consumer_state is refused, and
// neither record changes (CR F-02).
func TestMemoryPromote_OntoAProtectedHeadAnswers409(t *testing.T) {
	srv := newMemoryTestServer(t)
	mk := func(ns string, extra map[string]any) map[string]any {
		m := map[string]any{
			"namespace": ns, "actor": "user", "memory_key": "promote.collide",
			"author": map[string]any{"agent_id": "claude"}, "trigger": "explicit",
			"session_id": "s", "derived_from": "user", "confidence": 0.9, "summary": "note",
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	status, target := guardPost(t, srv, "/v1/memory/write", mk("user/chrispian/memory/notes", map[string]any{"data": map[string]any{"keep": "me"}, "consumer_state": map[string]any{"s": 1}}))
	if status != http.StatusOK {
		t.Fatalf("target: %d %v", status, target)
	}
	status, src := guardPost(t, srv, "/v1/memory/write", mk("user/chrispian/session/sess123/memory/notes", nil))
	if status != http.StatusOK {
		t.Fatalf("source: %d %v", status, src)
	}
	code, res := guardPost(t, srv, "/v1/memory/promote", map[string]any{
		"source_namespace": "user/chrispian/session/sess123/memory/notes", "source_memory_id": src["memory_id"],
		"target_namespace": "user/chrispian/memory/notes", "actor_agent_id": "claude",
	})
	if code != http.StatusConflict || res["code"] != "field_dropped" {
		t.Fatalf("promote: status=%d code=%v; %v", code, res["code"], res)
	}
	// The target's head is still the revision written first.
	req := httptest.NewRequest(http.MethodGet, "/v1/memory/current?namespace=user/chrispian/memory/notes&key=promote.collide", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	var cur map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &cur)
	if cur["revision_id"] != target["revision_id"] || cur["consumer_state"] == nil {
		t.Errorf("target changed: %v", cur)
	}
}
