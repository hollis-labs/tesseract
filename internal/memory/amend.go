package memory

import (
	"context"
	"fmt"
	"time"

	"github.com/hollis-labs/tesseract/domains"
)

// Amend is the safe way to edit an existing record (CW-20270101-0236).
//
// A write replaces the whole revision, so an editor that sends only the text it
// changed loses everything else the record carries; the field-drop guard now
// refuses that, and Amend is what to use instead. It reads the head, applies a
// change to the summary, body or tags, and writes the result with every other
// field carried over from the head (data, data schema hash, consumer_state, the
// kind/source/pointer facets, status, derived_from, confidence, trigger and the
// absolute expiry, which an amend never extends). The write supersedes the head and is pinned to it with
// ExpectedRevisionID, so an amend built on a head someone else has since moved
// fails with ErrRevisionConflict rather than overwriting their change.
//
// The author and session on the new revision are the amender's, not the head's:
// the history says who made this edit.

// AmendInput names the record and the change. At least one of Summary, Body,
// AppendBody, Tags and AddTags must be set.
type AmendInput struct {
	Namespace string
	Key       string
	Actor     string
	ClientID  string
	Author    Author
	SessionID string

	// Summary replaces the summary. Nil keeps it.
	Summary *string
	// Body replaces the body. Nil keeps it. Mutually exclusive with AppendBody.
	Body *string
	// AppendBody is added after the existing body on a new line. It is how a
	// note (a rename, a stale marker) goes onto a record without restating it.
	AppendBody string
	// Tags replaces the tag list (a non-nil empty slice clears it). Nil keeps it.
	// Mutually exclusive with AddTags.
	Tags *[]string
	// AddTags adds tags the record does not already have.
	AddTags []string

	// ExpectedRevisionID, when set, must be the current head; otherwise the amend
	// is built on the head it read and pinned to that.
	ExpectedRevisionID string
}

// Amend applies in to the head of (namespace, key) and returns the new revision.
// Event entries are an append-only log and cannot be amended.
func (s *Store) Amend(ctx context.Context, in AmendInput) (Revision, error) {
	if in.Namespace == "" || in.Key == "" {
		return Revision{}, fmt.Errorf("%w: namespace and key are required: amend edits an existing keyed record", ErrInvalidInput)
	}
	if in.Author.AgentID == "" || in.SessionID == "" {
		return Revision{}, fmt.Errorf("%w: author agent id and session_id are required", ErrInvalidInput)
	}
	if in.Summary == nil && in.Body == nil && in.AppendBody == "" && in.Tags == nil && len(in.AddTags) == 0 {
		return Revision{}, fmt.Errorf("%w: nothing to amend: set at least one of summary, body, append_body, tags, add_tags", ErrInvalidInput)
	}
	if in.Body != nil && in.AppendBody != "" {
		return Revision{}, fmt.Errorf("%w: body and append_body cannot be combined", ErrInvalidInput)
	}
	if in.Tags != nil && len(in.AddTags) > 0 {
		return Revision{}, fmt.Errorf("%w: tags and add_tags cannot be combined", ErrInvalidInput)
	}
	if in.Summary != nil && *in.Summary == "" {
		return Revision{}, fmt.Errorf("%w: summary cannot be emptied", ErrInvalidInput)
	}

	head, err := s.getCurrent(ctx, in.Namespace, in.Key)
	if err != nil {
		return Revision{}, err
	}
	switch {
	case head.Domain == domains.Event:
		return Revision{}, fmt.Errorf("%w: %s/%s is an event entry; events are an append-only log and cannot be amended", ErrInvalidInput, in.Namespace, in.Key)
	case head.Status == StatusDeprecated:
		return Revision{}, fmt.Errorf("%w: the current revision %s of %s/%s is deprecated; write a new revision instead of amending it", ErrInvalidInput, head.RevisionID, in.Namespace, in.Key)
	}
	expected := head.RevisionID
	if in.ExpectedRevisionID != "" {
		expected = in.ExpectedRevisionID
	}

	summary, body, tags := head.Payload.Summary, head.Payload.Body, head.Tags
	if in.Summary != nil {
		summary = *in.Summary
	}
	switch {
	case in.Body != nil:
		body = *in.Body
	case in.AppendBody != "" && body != "":
		body = body + "\n" + in.AppendBody
	case in.AppendBody != "":
		body = in.AppendBody
	}
	switch {
	case in.Tags != nil:
		tags = append([]string{}, *in.Tags...)
	case len(in.AddTags) > 0:
		tags = addTags(head.Tags, in.AddTags)
	}
	if summary == head.Payload.Summary && body == head.Payload.Body && sameTags(tags, head.Tags) {
		return Revision{}, fmt.Errorf("%w: amend changes nothing: the current revision %s already has this summary, body and tags", ErrInvalidInput, head.RevisionID)
	}

	// An amend keeps the head's own expiry and never extends it. A head that has
	// already expired is not something to edit back to life.
	if head.ExpiresAt != nil && !head.ExpiresAt.After(time.Now()) {
		return Revision{}, fmt.Errorf("%w: the current revision %s of %s/%s expired at %s; write a new revision instead of amending it",
			ErrInvalidInput, head.RevisionID, in.Namespace, in.Key, head.ExpiresAt.UTC().Format(time.RFC3339))
	}
	write := WriteInput{
		Domain: head.Domain, Namespace: in.Namespace, Actor: in.Actor, ClientID: in.ClientID, MemoryKey: in.Key,
		Supersedes: head.RevisionID, ExpectedRevisionID: expected,
		Status: head.Status, Author: in.Author, Trigger: head.Trigger, SessionID: in.SessionID,
		DerivedFrom: head.DerivedFrom, Confidence: head.Confidence, Tags: tags, TTL: time.Duration(head.TTLSeconds) * time.Second, ExpiresAt: head.ExpiresAt,
		Summary: summary, Body: body,
		// Everything below is the head's, byte for byte: this is the point of amend.
		Data: head.Payload.Data, DataSchemaHash: head.Payload.DataSchemaHash,
		ConsumerState: head.ConsumerState, Facets: head.Facets,
	}
	return s.WriteRevision(ctx, write)
}

func addTags(have, add []string) []string {
	out := append([]string{}, have...)
	seen := map[string]bool{}
	for _, t := range out {
		seen[t] = true
	}
	for _, t := range add {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func sameTags(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
