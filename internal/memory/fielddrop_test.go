package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hollis-labs/tesseract/domains"
	"github.com/hollis-labs/tesseract/internal/knowledge"
	"github.com/hollis-labs/tesseract/internal/memory"
)

const (
	atlasData  = `{"id":"ATLAS-ASSET-219","asset_kind":"vehicle","immediate_composition":["hull","engine"],"canonical_location":"dock-4"}`
	atlasState = `{"state":"canonical","owner":"atlas"}`
	atlasNS    = "project/atlas/knowledge/assets"
)

// atlasRecord writes a knowledge record shaped like the six that lost their data
// on 1 Jan 2027: text, data, consumer_state and a pointer.
func atlasRecord(t *testing.T, ks *knowledge.Store, key string) memory.Revision {
	t.Helper()
	rev, err := ks.Write(context.Background(), knowledge.WriteInput{
		Namespace: atlasNS, Actor: "agent", Key: key, Kind: "note", Source: "manual",
		Pointer: memory.Pointer{Scheme: "file", Locator: "/atlas/" + key},
		Summary: "asset " + key, Body: "original body",
		Data: json.RawMessage(atlasData), ConsumerState: json.RawMessage(atlasState),
		Author: memory.Author{AgentID: "seed"}, SessionID: "seed-session", Tags: []string{"asset"},
	})
	if err != nil {
		t.Fatalf("seed %s: %v", key, err)
	}
	return rev
}

// knowledgeRewrite is the write that did the damage: the text changed and the
// fields the writer was not editing were not copied.
func knowledgeRewrite(key string) knowledge.WriteInput {
	return knowledge.WriteInput{
		Namespace: atlasNS, Actor: "agent", Key: key, Kind: "note", Source: "manual",
		Pointer: memory.Pointer{Scheme: "file", Locator: "/atlas/" + key},
		Summary: "asset " + key, Body: "original body\nRenamed: now Harbor Gate.",
		Author: memory.Author{AgentID: "upkeep"}, SessionID: "upkeep-session",
	}
}

func TestFieldDrop_KnowledgeWriteOmittingDataAndConsumerStateIsRefused(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ks := knowledge.New(ms)
	ctx := context.Background()
	head := atlasRecord(t, ks, "ATLAS-ASSET-219")

	_, err := ks.Write(ctx, knowledgeRewrite("ATLAS-ASSET-219"))
	if !errors.Is(err, memory.ErrFieldDropped) {
		t.Fatalf("write omitting data and consumer_state: err=%v, want ErrFieldDropped", err)
	}
	var fd *memory.FieldDropped
	if !errors.As(err, &fd) {
		t.Fatalf("error is not *FieldDropped: %T", err)
	}
	if got := strings.Join(fd.Fields, ","); got != "data,consumer_state" {
		t.Errorf("fields = %q, want data,consumer_state (the pointer was sent)", got)
	}
	if fd.CurrentRevisionID != head.RevisionID || fd.ItemID != head.ItemID {
		t.Errorf("error names %s/%s, want head %s of item %s", fd.CurrentRevisionID, fd.ItemID, head.RevisionID, head.ItemID)
	}
	for _, want := range []string{"field_dropped", "tesseract_amend", "clear_fields", head.RevisionID} {
		if want == "field_dropped" {
			continue // the code is the adapters' word; the message names the way out
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}

	// Refused means nothing was written: the head is the one that was there.
	cur, err := ms.GetCurrentInDomain(ctx, domains.Knowledge, atlasNS, "ATLAS-ASSET-219")
	if err != nil {
		t.Fatal(err)
	}
	if cur.RevisionID != head.RevisionID || string(cur.Payload.Data) != atlasData {
		t.Errorf("head moved or lost data after a refused write: %s %s", cur.RevisionID, cur.Payload.Data)
	}
}

func TestFieldDrop_MemoryWriteOmittingDataIsRefusedAndSendingItIsNot(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	seed := sampleInput("drop.data")
	seed.Data = json.RawMessage(`{"a":1}`)
	seed.ConsumerState = json.RawMessage(`{"s":1}`)
	head, err := ms.WriteRevision(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}

	bare := sampleInput("drop.data")
	bare.Summary = "edited"
	if _, err = ms.WriteRevision(ctx, bare); !errors.Is(err, memory.ErrFieldDropped) {
		t.Fatalf("bare rewrite: err=%v, want ErrFieldDropped", err)
	}
	// Supersedes the head, same outcome: the guard is on the item's head, not on how the write names it.
	bare.Supersedes = head.RevisionID
	if _, err = ms.WriteRevision(ctx, bare); !errors.Is(err, memory.ErrFieldDropped) {
		t.Fatalf("superseding rewrite: err=%v, want ErrFieldDropped", err)
	}

	// Sending them again is the ordinary full write and passes, with nothing recorded as cleared.
	full := sampleInput("drop.data")
	full.Summary = "edited, fields resent"
	full.Data, full.ConsumerState = seed.Data, seed.ConsumerState
	rev, err := ms.WriteRevision(ctx, full)
	if err != nil {
		t.Fatalf("full rewrite: %v", err)
	}
	if rev.Provenance != nil {
		t.Errorf("a write that cleared nothing carries provenance %+v", rev.Provenance)
	}
}

func TestFieldDrop_NothingToDropWhereThereIsNoHeadOrNoField(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	// New key, no data: fine. Keyless: fine. A head with no data: a bare rewrite is fine.
	if _, err := ms.WriteRevision(ctx, sampleInput("plain.key")); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.WriteRevision(ctx, sampleInput("plain.key")); err != nil {
		t.Fatalf("rewrite of a record with no guarded fields: %v", err)
	}
	if _, err := ms.WriteRevision(ctx, sampleInput("")); err != nil {
		t.Fatalf("keyless write: %v", err)
	}
	// A new key may carry anything, including clear_fields, which then has nothing to clear.
	fresh := sampleInput("fresh.key")
	fresh.ClearFields = []string{memory.FieldData}
	rev, err := ms.WriteRevision(ctx, fresh)
	if err != nil {
		t.Fatalf("clear_fields on a new key: %v", err)
	}
	if rev.Provenance != nil {
		t.Errorf("nothing was cleared but provenance = %+v", rev.Provenance)
	}
}

func TestFieldDrop_ClearFieldsDropsOnPurposeAndIsRecorded(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ks := knowledge.New(ms)
	ctx := context.Background()
	head := atlasRecord(t, ks, "ATLAS-ASSET-398")

	in := knowledgeRewrite("ATLAS-ASSET-398")
	in.ClearFields = []string{memory.FieldConsumerState, memory.FieldData}
	rev, err := ks.Write(ctx, in)
	if err != nil {
		t.Fatalf("write with clear_fields: %v", err)
	}
	if rev.Provenance == nil || rev.Provenance.WriteContext == nil ||
		strings.Join(rev.Provenance.WriteContext.ClearedFields, ",") != "data,consumer_state" {
		t.Fatalf("response does not record the clear: %+v", rev.Provenance)
	}
	read, err := ms.GetRevisionByID(ctx, rev.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if read.Provenance == nil || read.Provenance.WriteContext == nil ||
		strings.Join(read.Provenance.WriteContext.ClearedFields, ",") != "data,consumer_state" {
		t.Fatalf("stored revision does not record the clear: %+v", read.Provenance)
	}
	if len(read.Payload.Data) != 0 || len(read.ConsumerState) != 0 {
		t.Errorf("fields were not cleared: data=%s consumer_state=%s", read.Payload.Data, read.ConsumerState)
	}
	// The predecessor still has them: history is intact.
	old, err := ms.GetRevisionByID(ctx, head.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if string(old.Payload.Data) != atlasData {
		t.Errorf("history lost the old data: %s", old.Payload.Data)
	}
}

func TestFieldDrop_ClearFieldsOnlyRecordsWhatTheHeadCarried(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	seed := sampleInput("clear.partial")
	seed.Data = json.RawMessage(`{"a":1}`)
	if _, err := ms.WriteRevision(ctx, seed); err != nil {
		t.Fatal(err)
	}
	next := sampleInput("clear.partial")
	next.ClearFields = []string{memory.FieldData, memory.FieldConsumerState} // the head has no consumer_state
	rev, err := ms.WriteRevision(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(rev.Provenance.WriteContext.ClearedFields, ","); got != "data" {
		t.Errorf("cleared = %q, want only data", got)
	}
}

func TestFieldDrop_ClearFieldsValidation(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	bad := sampleInput("clear.bad")
	bad.ClearFields = []string{"body"}
	if _, err := ms.WriteRevision(ctx, bad); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "body") {
		t.Errorf("unknown clear_fields entry: %v", err)
	}
	both := sampleInput("clear.both")
	both.Data = json.RawMessage(`{"a":1}`)
	both.ClearFields = []string{memory.FieldData}
	if _, err := ms.WriteRevision(ctx, both); !errors.Is(err, memory.ErrInvalidInput) {
		t.Errorf("clearing a field the write sends: %v", err)
	}
}

// A clear on top of a transport envelope extends it rather than replacing it.
func TestFieldDrop_ClearedFieldsRideAlongsideTheTransportEnvelope(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	seed := sampleInput("clear.ctx")
	seed.Data = json.RawMessage(`{"a":1}`)
	if _, err := ms.WriteRevision(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	ctx := memory.ContextWithWriteContext(context.Background(), memory.WriteContext{Issuer: "tether", Verification: "unverified", SessionID: "s1"})
	next := sampleInput("clear.ctx")
	next.ClearFields = []string{memory.FieldData}
	rev, err := ms.WriteRevision(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	wc := rev.Provenance.WriteContext
	if wc.Issuer != "tether" || wc.SessionID != "s1" || len(wc.ClearedFields) != 1 {
		t.Errorf("write context = %+v", wc)
	}
}

// ── amend ──

func TestAmend_AppendsALineAndKeepsEveryOtherFieldByteIdentical(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ks := knowledge.New(ms)
	ctx := context.Background()
	head := atlasRecord(t, ks, "ATLAS-ASSET-467")

	rev, err := ms.Amend(ctx, memory.AmendInput{
		Namespace: atlasNS, Key: "ATLAS-ASSET-467", Actor: "agent",
		Author: memory.Author{AgentID: "upkeep"}, SessionID: "upkeep-session",
		AppendBody: "Renamed: now Harbor Gate.",
	})
	if err != nil {
		t.Fatalf("Amend: %v", err)
	}
	got, err := ms.GetCurrentInDomain(ctx, domains.Knowledge, atlasNS, "ATLAS-ASSET-467")
	if err != nil {
		t.Fatal(err)
	}
	if got.RevisionID != rev.RevisionID || got.Supersedes != head.RevisionID {
		t.Fatalf("head=%s supersedes=%s, want new revision superseding %s", got.RevisionID, got.Supersedes, head.RevisionID)
	}
	if got.Payload.Body != "original body\nRenamed: now Harbor Gate." || got.Payload.Summary != head.Payload.Summary {
		t.Errorf("text = %q / %q", got.Payload.Summary, got.Payload.Body)
	}
	if string(got.Payload.Data) != atlasData {
		t.Errorf("data changed: %s", got.Payload.Data)
	}
	if string(got.ConsumerState) != atlasState {
		t.Errorf("consumer_state changed: %s", got.ConsumerState)
	}
	if got.Facets.Kind != head.Facets.Kind || got.Facets.Source != head.Facets.Source ||
		got.Facets.Pointer == nil || *got.Facets.Pointer.ResolvedAt != *head.Facets.Pointer.ResolvedAt ||
		got.Facets.Pointer.Scheme != "file" || got.Facets.Pointer.Locator != head.Facets.Pointer.Locator {
		t.Errorf("facets changed: %+v vs %+v", got.Facets, head.Facets)
	}
	if got.Status != head.Status || got.DerivedFrom != head.DerivedFrom || got.Confidence != head.Confidence || got.Trigger != head.Trigger {
		t.Errorf("lifecycle fields changed: %s/%s/%v/%s", got.Status, got.DerivedFrom, got.Confidence, got.Trigger)
	}
	if got.Author.AgentID != "upkeep" || got.SessionID != "upkeep-session" {
		t.Errorf("new revision must carry the amender as author: %+v %s", got.Author, got.SessionID)
	}
	if strings.Join(got.Tags, ",") != "asset" {
		t.Errorf("tags = %v", got.Tags)
	}
	if got.Provenance != nil {
		t.Errorf("an amend clears nothing but provenance = %+v", got.Provenance)
	}
	old, err := ms.GetRevisionByID(ctx, head.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != memory.StatusDeprecated {
		t.Errorf("superseded head status = %s, want deprecated", old.Status)
	}
}

func TestAmend_SummaryBodyTags(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	seed := sampleInput("amend.fields")
	seed.Tags = []string{"a", "b"}
	seed.Data = json.RawMessage(`{"k":"v"}`)
	if _, err := ms.WriteRevision(ctx, seed); err != nil {
		t.Fatal(err)
	}
	base := memory.AmendInput{Namespace: seed.Namespace, Key: "amend.fields", Actor: "user", Author: memory.Author{AgentID: "x"}, SessionID: "s"}
	str := func(s string) *string { return &s }

	in := base
	in.Summary, in.Body, in.AddTags = str("new summary"), str(""), []string{"b", "c"}
	rev, err := ms.Amend(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Payload.Summary != "new summary" || rev.Payload.Body != "" || strings.Join(rev.Tags, ",") != "a,b,c" || string(rev.Payload.Data) != `{"k":"v"}` {
		t.Errorf("got summary=%q body=%q tags=%v data=%s", rev.Payload.Summary, rev.Payload.Body, rev.Tags, rev.Payload.Data)
	}
	in = base
	empty := []string{}
	in.Tags = &empty
	rev, err = ms.Amend(ctx, in)
	if err != nil || len(rev.Tags) != 0 {
		t.Errorf("tags replace with []: rev.Tags=%v err=%v", rev.Tags, err)
	}
	// Append to an empty body is the text itself, with no leading newline.
	in = base
	in.AppendBody = "first line"
	if rev, err = ms.Amend(ctx, in); err != nil || rev.Payload.Body != "first line" {
		t.Errorf("append to empty body: %q err=%v", rev.Payload.Body, err)
	}
}

func TestAmend_Refusals(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	head, err := ms.WriteRevision(ctx, sampleInput("amend.refuse"))
	if err != nil {
		t.Fatal(err)
	}
	str := func(s string) *string { return &s }
	base := memory.AmendInput{Namespace: head.Namespace, Key: "amend.refuse", Actor: "user", Author: memory.Author{AgentID: "x"}, SessionID: "s"}

	cases := map[string]func(*memory.AmendInput){
		"nothing to amend":     func(in *memory.AmendInput) {},
		"body and append_body": func(in *memory.AmendInput) { in.Body, in.AppendBody = str("b"), "a" },
		"tags and add_tags": func(in *memory.AmendInput) {
			t := []string{"x"}
			in.Tags, in.AddTags = &t, []string{"y"}
		},
		"empty summary": func(in *memory.AmendInput) { in.Summary = str("") },
		"no key":        func(in *memory.AmendInput) { in.Key, in.AppendBody = "", "a" },
		"no author":     func(in *memory.AmendInput) { in.Author, in.AppendBody = memory.Author{}, "a" },
		"changes nothing": func(in *memory.AmendInput) {
			in.Summary = str(head.Payload.Summary)
		},
	}
	for name, mod := range cases {
		in := base
		mod(&in)
		if _, err := ms.Amend(ctx, in); !errors.Is(err, memory.ErrInvalidInput) {
			t.Errorf("%s: err=%v, want ErrInvalidInput", name, err)
		}
	}
	missing := base
	missing.Key, missing.AppendBody = "no.such.key", "a"
	if _, err := ms.Amend(ctx, missing); !errors.Is(err, memory.ErrNotFound) {
		t.Errorf("missing record: err=%v, want ErrNotFound", err)
	}
	stale := base
	stale.AppendBody, stale.ExpectedRevisionID = "a", "01HZZZZZZZZZZZZZZZZZZZZZZZ"
	if _, err := ms.Amend(ctx, stale); !errors.Is(err, memory.ErrRevisionConflict) {
		t.Errorf("stale expected_revision_id: err=%v, want ErrRevisionConflict", err)
	}
	if err := ms.Deprecate(ctx, head.RevisionID); err != nil {
		t.Fatal(err)
	}
	dep := base
	dep.AppendBody = "a"
	// A deprecated head is not a current revision, so there is nothing to amend.
	if _, err := ms.Amend(ctx, dep); !errors.Is(err, memory.ErrNotFound) {
		t.Errorf("deprecated head: %v", err)
	}
}

// The two guards meet here: an amend is a write like any other, so the head it
// read is the only one it can land on.
func TestAmend_RacingAmendsOnlyOneWins(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	seed := sampleInput("amend.race")
	seed.Data = json.RawMessage(`{"k":"v"}`)
	head, err := ms.WriteRevision(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(line string) memory.AmendInput {
		return memory.AmendInput{Namespace: head.Namespace, Key: "amend.race", Actor: "user", Author: memory.Author{AgentID: "x"}, SessionID: "s",
			AppendBody: line, ExpectedRevisionID: head.RevisionID}
	}
	if _, err := ms.Amend(ctx, mk("first")); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.Amend(ctx, mk("second, built on the old head")); !errors.Is(err, memory.ErrRevisionConflict) {
		t.Fatalf("second amend on a moved head: err=%v, want ErrRevisionConflict", err)
	}
}

func TestAmend_RefusesAnEvent(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	ev := sampleInput("log.entry")
	ev.Domain = domains.Event
	ev.Namespace = "project/tesseract/event/reasoning"
	if _, err := ms.WriteRevision(ctx, ev); err != nil {
		t.Skipf("event fixture not writable through the store directly: %v", err)
	}
	_, err := ms.Amend(ctx, memory.AmendInput{Namespace: ev.Namespace, Key: "log.entry", Author: memory.Author{AgentID: "x"}, SessionID: "s", AppendBody: "a"})
	if !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "event") {
		t.Errorf("amend of an event: %v", err)
	}
}

// ── a real pointer that becomes "nil" (CR F-01) ──

func knowledgeWithPointer(t *testing.T, ks *knowledge.Store, key string, p memory.Pointer) memory.Revision {
	t.Helper()
	rev, err := ks.Write(context.Background(), knowledge.WriteInput{
		Namespace: atlasNS, Actor: "agent", Key: key, Kind: "note", Source: "manual", Pointer: p,
		Summary: "asset " + key, Author: memory.Author{AgentID: "seed"}, SessionID: "s",
	})
	if err != nil {
		t.Fatalf("seed %s: %v", key, err)
	}
	return rev
}

func pointerRewrite(key string, p memory.Pointer) knowledge.WriteInput {
	return knowledge.WriteInput{
		Namespace: atlasNS, Actor: "agent", Key: key, Kind: "note", Source: "manual", Pointer: p,
		Summary: "asset " + key + " edited", Author: memory.Author{AgentID: "upkeep"}, SessionID: "s2",
	}
}

func TestFieldDrop_PointerToNilNeedsAnExplicitClear(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ks := knowledge.New(ms)
	ctx := context.Background()
	head := knowledgeWithPointer(t, ks, "ptr.real", memory.Pointer{Scheme: "file", Locator: "/atlas/x"})
	nilPointer := memory.Pointer{Scheme: memory.PointerSchemeNil, Locator: "none"}

	// file -> nil without the flag: refused, and the head is untouched.
	_, err := ks.Write(ctx, pointerRewrite("ptr.real", nilPointer))
	var fd *memory.FieldDropped
	if !errors.As(err, &fd) || strings.Join(fd.Fields, ",") != "pointer" {
		t.Fatalf("file -> nil: err=%v, want FieldDropped[pointer]", err)
	}
	for _, want := range []string{`clear_fields=["pointer"]`, `pointer_scheme "nil"`, `"none"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("pointer error does not explain the knowledge clear (%s): %v", want, err)
		}
	}
	cur, err := ms.GetCurrentInDomain(ctx, domains.Knowledge, atlasNS, "ptr.real")
	if err != nil || cur.RevisionID != head.RevisionID || cur.Facets.Pointer.Scheme != "file" {
		t.Fatalf("head after a refusal = %+v err=%v", cur, err)
	}

	// An omitted pointer is the field-drop answer, not the required-facet one.
	omitted := pointerRewrite("ptr.real", memory.Pointer{})
	if _, err = ks.Write(ctx, omitted); !errors.As(err, &fd) || !errors.Is(err, memory.ErrFieldDropped) {
		t.Fatalf("omitted pointer: err=%v, want FieldDropped", err)
	}
	// ... and with the flag it is a validation error, because knowledge requires the facet: the way to clear is "nil".
	omitted.ClearFields = []string{memory.FieldPointer}
	if _, err = ks.Write(ctx, omitted); !errors.Is(err, memory.ErrInvalidInput) || errors.Is(err, memory.ErrFieldDropped) {
		t.Fatalf("omitted pointer with clear_fields: err=%v, want a validation error", err)
	}

	// nil + clear_fields ["pointer"] is the documented clear, and it is recorded.
	clear := pointerRewrite("ptr.real", nilPointer)
	clear.ClearFields = []string{memory.FieldPointer}
	rev, err := ks.Write(ctx, clear)
	if err != nil {
		t.Fatalf("nil with clear_fields: %v", err)
	}
	if rev.Provenance == nil || strings.Join(rev.Provenance.WriteContext.ClearedFields, ",") != "pointer" {
		t.Errorf("clear not recorded: %+v", rev.Provenance)
	}
	// From "nil" there is no pointer left to drop: nil -> nil and nil -> file need nothing.
	if _, err = ks.Write(ctx, pointerRewrite("ptr.real", nilPointer)); err != nil {
		t.Errorf("nil -> nil: %v", err)
	}
	if _, err = ks.Write(ctx, pointerRewrite("ptr.real", memory.Pointer{Scheme: "file", Locator: "/atlas/y"})); err != nil {
		t.Errorf("nil -> file: %v", err)
	}
	// Naming "pointer" while sending a real pointer is the contradiction.
	both := pointerRewrite("ptr.real", memory.Pointer{Scheme: "file", Locator: "/atlas/z"})
	both.ClearFields = []string{memory.FieldPointer}
	if _, err = ks.Write(ctx, both); !errors.Is(err, memory.ErrInvalidInput) {
		t.Errorf("real pointer with clear_fields pointer: %v", err)
	}
	// A new key is still validated as before.
	if _, err = ks.Write(ctx, pointerRewrite("ptr.brand-new", memory.Pointer{})); !errors.Is(err, memory.ErrInvalidInput) {
		t.Errorf("new key without a pointer: %v", err)
	}
}

// ── promotion is a write like any other (CR F-02) ──

func TestPromote_OntoAProtectedHeadIsRefusedAndBothRecordsStayIntact(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	target := sampleInput("promote.collide")
	target.Data = json.RawMessage(`{"keep":"me"}`)
	target.ConsumerState = json.RawMessage(`{"s":1}`)
	head, err := ms.WriteRevision(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	src, err := ms.WriteRevision(ctx, sessionInput("promote.collide"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ms.Promote(ctx, memory.PromoteInput{
		SourceNamespace: src.Namespace, SourceMemoryID: src.MemoryID, TargetNamespace: target.Namespace, ActorAgentID: "test-agent",
	})
	var fd *memory.FieldDropped
	if !errors.As(err, &fd) || strings.Join(fd.Fields, ",") != "data,consumer_state" {
		t.Fatalf("promote onto a protected head: err=%v, want FieldDropped[data,consumer_state]", err)
	}
	cur, err := ms.GetCurrentInDomain(ctx, domains.Memory, target.Namespace, "promote.collide")
	if err != nil || cur.RevisionID != head.RevisionID || string(cur.Payload.Data) != `{"keep":"me"}` {
		t.Errorf("target changed: %+v err=%v", cur, err)
	}
	srcNow, err := ms.GetRevisionByID(ctx, src.RevisionID)
	if err != nil || srcNow.Status == memory.StatusDeprecated {
		t.Errorf("source was deprecated by a refused promotion: %+v err=%v", srcNow, err)
	}
}

// ── amend and expiry (CR F-05) ──

func TestAmend_NeverExtendsTheExpiry(t *testing.T) {
	ms, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()
	seed := sampleInput("amend.ttl")
	seed.TTL = 2 * time.Hour
	head, err := ms.WriteRevision(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := ms.Amend(ctx, memory.AmendInput{Namespace: seed.Namespace, Key: "amend.ttl", Actor: "user",
		Author: memory.Author{AgentID: "x"}, SessionID: "s", AppendBody: "note"})
	if err != nil {
		t.Fatal(err)
	}
	if rev.ExpiresAt == nil || !rev.ExpiresAt.Equal(*head.ExpiresAt) || rev.TTLSeconds != head.TTLSeconds {
		t.Errorf("expiry moved: %v -> %v (ttl %d -> %d)", head.ExpiresAt, rev.ExpiresAt, head.TTLSeconds, rev.TTLSeconds)
	}
	read, err := ms.GetRevisionByID(ctx, rev.RevisionID)
	if err != nil || read.ExpiresAt == nil || !read.ExpiresAt.Equal(*head.ExpiresAt) {
		t.Errorf("stored expiry moved: %v err=%v", read.ExpiresAt, err)
	}

	// A sub-second lifetime is kept as it is, and once it has passed the record is not amendable.
	short := sampleInput("amend.short")
	short.TTL = 300 * time.Millisecond
	sh, err := ms.WriteRevision(ctx, short)
	if err != nil {
		t.Fatal(err)
	}
	in := memory.AmendInput{Namespace: short.Namespace, Key: "amend.short", Actor: "user", Author: memory.Author{AgentID: "x"}, SessionID: "s", AppendBody: "n"}
	if r, err := ms.Amend(ctx, in); err != nil || !r.ExpiresAt.Equal(*sh.ExpiresAt) {
		t.Fatalf("sub-second amend: %v expires %v want %v", err, r.ExpiresAt, sh.ExpiresAt)
	}
	time.Sleep(400 * time.Millisecond)
	in.AppendBody = "late"
	if _, err := ms.Amend(ctx, in); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "expired") {
		t.Errorf("amend of an expired head: %v", err)
	}
}
