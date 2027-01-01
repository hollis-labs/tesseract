package mcpadapter

import (
	"context"
	"errors"

	"github.com/hollis-labs/tesseract/internal/contextpolicy"
	"github.com/hollis-labs/tesseract/internal/memory"
)

// registerAmendTool registers tesseract_amend, the safe edit path
// (CW-20270101-0236). It is cross-domain like tesseract_deprecate: the domain is
// the existing record's, so there is no argument for it.
func (a *Adapter) registerAmendTool(s *toolRegistrar) {
	a.addTool(s, gomcpTool("tesseract_amend",
		"**Edit an existing memory or knowledge record** without disturbing anything you did not name. **This is how to change a record that already exists**; `memory_write` and `knowledge_write` replace the whole revision.\n"+
			"• **What it does:** reads the current revision of `(namespace, key)`, applies your change to its summary, body or tags, and writes a new revision that supersedes it with every other field carried over unchanged: `data`, `data_schema_hash`, `consumer_state`, kind, source, pointer, status, derived_from, confidence and trigger. It is pinned to the head it read (`expected_revision_id`), so an edit built on a stale read fails with `revision_conflict` instead of overwriting someone else's change.\n"+
			"• **Kind of content:** the new revision, as `memory_write` returns it.\n"+
			"• **Scope:** `memory:write`.\n"+
			"• **Use this when:** adding a note (`append_body`), fixing a summary or body, changing tags on a record that has structured `data` or `consumer_state`, or any edit where you do not intend to restate the record.\n"+
			"• **Don't use this for:** creating a record (`memory_write`, `knowledge_write`), changing `data`, `consumer_state` or the pointer (write the record yourself with the new value, or pass `clear_fields` to remove one), or event entries (an append-only log; amend refuses them).\n"+
			"• **Errors:** `validation_error` (nothing to change, or the change is already there), `not_found`, `revision_conflict` (the head moved; re-read and retry), `namespace_not_permitted`.\n"+
			"• **Deeper:** `tesseract_skills revisions`.",
		inputSchema(
			strProp("namespace", "Namespace of the existing record (memory or knowledge).", true),
			strProp("key", "Key of the existing record. Amend edits a keyed item; for a keyless one, write a new revision.", true),
			strProp("summary", "Replacement summary. Omit to keep it. Cannot be empty.", false),
			strProp("body", "Replacement body. Omit to keep it; send an empty string to empty it. Cannot be combined with append_body.", false),
			strProp("append_body", "Text to add after the existing body, on a new line. The way a rename or stale note goes onto a record. Cannot be combined with body.", false),
			strProp("tags", "JSON array of string tags that REPLACES the tag list. Omit to keep them. Cannot be combined with add_tags.", false),
			strProp("add_tags", "JSON array of string tags to add to the existing ones. Cannot be combined with tags.", false),
			strProp("author_agent_id", "Agent ID of the editor; recorded as the new revision's author.", true),
			strProp("author_version", "Agent version string", false),
			strProp("session_id", "Session identifier", true),
			strProp("expected_revision_id", "Optional: the head you read. Defaults to the head amend reads itself; pass it when the edit was decided from an earlier read and must not land on anything newer.", false),
			strProp("actor", "Actor asserting the write (default: agent). Writing to user/ namespaces requires actor=user.", false),
		),
		toolAnnotations{},
		a.handleTesseractAmend,
	))
}

// optStringArg reports whether the caller sent the argument at all, because an
// amend must tell "leave the body alone" from "empty the body".
func optStringArg(req map[string]any, key string) *string {
	raw, ok := req[key]
	if !ok || raw == nil {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil
	}
	return &s
}

func (a *Adapter) handleTesseractAmend(ctx context.Context, req map[string]any) (any, error) {
	if denied := a.requireNamespace(ctx, argString(req, "namespace", "")); denied != nil {
		return denied, nil
	}
	if res, _ := a.checkScope(ctx, "memory:write"); res != nil {
		return res, nil
	}
	tags, tagsSet, err := parseStringArrayArg(req, "tags")
	if err != nil {
		return toolError(codeValidationError, "tags "+err.Error()), nil //nolint:nilerr // MCP tool pattern
	}
	addTags, _, err := parseStringArrayArg(req, "add_tags")
	if err != nil {
		return toolError(codeValidationError, "add_tags "+err.Error()), nil //nolint:nilerr // MCP tool pattern
	}
	actor := argString(req, "actor", "")
	if actor == "" {
		actor = "agent"
	}
	ns := argString(req, "namespace", "")
	if policyErr := a.policy().CanWrite("", actor, ns); policyErr != nil {
		return toolError(codeNamespaceNotPermitted, policyErr.Error()), nil
	}
	in := memory.AmendInput{
		Namespace: ns, Key: argString(req, "key", ""), Actor: actor,
		Author: memory.Author{
			AgentID:      argString(req, "author_agent_id", ""),
			AgentVersion: argString(req, "author_version", ""),
		},
		SessionID:          argString(req, "session_id", ""),
		Summary:            optStringArg(req, "summary"),
		Body:               optStringArg(req, "body"),
		AppendBody:         argString(req, "append_body", ""),
		AddTags:            addTags,
		ExpectedRevisionID: argString(req, "expected_revision_id", ""),
	}
	if tagsSet {
		if tags == nil {
			tags = []string{}
		}
		in.Tags = &tags
	}
	rev, err := a.MemoryStore.Amend(ctx, in)
	if err != nil {
		var spv *contextpolicy.ScopePolicyViolation
		if errors.As(err, &spv) {
			return toolError(codeNamespaceNotPermitted, err.Error()), nil
		}
		if res, ok := writeGuardToolError(err); ok {
			return res, nil
		}
		if errors.Is(err, memory.ErrNotFound) {
			return toolError(codeNotFound, err.Error()), nil
		}
		if errors.Is(err, memory.ErrInvalidInput) {
			return toolError(codeValidationError, err.Error()), nil
		}
		return nil, err
	}
	return toolJSON(rev), nil
}
