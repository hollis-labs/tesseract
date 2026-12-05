package mcpadapter

import (
	"context"
	"strings"

	auth "github.com/hollis-labs/libs/security/auth"
	"github.com/oklog/ulid/v2"
)

// status_post is a slim status-channel write for clients that drop large tool
// schemas (agy drops anything over ~2.2 KB, event_write among them). Its whole
// declaration stays under 1 KB (TestStatusPostDeclarationIsSmall). It writes
// exactly what the `ov post` helper writes, through event_write's handler (same
// namespace and scope checks):
//
//	namespace project/<author>/event/status, session_id session-ov-<author>,
//	author_agent_id <author>, consumer_state {channel: status, slice, state,
//	subject_urn: workstream:<workstream_id>, next_check?}
//
// The author is the caller, never an argument: the agent of a verified Warden
// or Tether agent JWT, else the launcher-set agent id (Adapter.CallerAgentID,
// from TESSERACT_AGENT_ID or FLEET_NAME), else the managed token's label.

// statusStates is the closed state vocabulary of the status channel.
var statusStates = []string{"active", "done", "blocked", "needs-input", "paused"}

func (a *Adapter) registerStatusPostTool(s *toolRegistrar) {
	states := make([]any, len(statusStates))
	for i, v := range statusStates {
		states[i] = v
	}
	stateProp := propDef{name: "state", required: true, schema: map[string]any{"type": "string", "enum": states}}
	a.addTool(s, gomcpTool("status_post",
		"Post a status transition to the workstream status channel (what `ov feed` shows). Author is the caller.",
		inputSchema(
			strProp("workstream_id", "e.g. overnight-20261205", true),
			strProp("slice", "work item name", true),
			stateProp,
			strProp("summary", "one line", true),
			strProp("body", "", false),
			strProp("next_check", "when you look again", false),
		),
		toolAnnotations{},
		a.handleStatusPost,
	))
}

func (a *Adapter) handleStatusPost(ctx context.Context, req map[string]any) (any, error) {
	author := a.statusAuthor(ctx)
	if author == "" {
		return toolError(codeValidationError, "cannot tell who the caller is: use an agent token or set TESSERACT_AGENT_ID for tesseract mcp"), nil
	}
	ws := strings.TrimSpace(argString(req, "workstream_id", ""))
	slice := strings.TrimSpace(argString(req, "slice", ""))
	state := strings.TrimSpace(argString(req, "state", ""))
	summary := strings.TrimSpace(argString(req, "summary", ""))
	if ws == "" || slice == "" || summary == "" {
		return toolError(codeValidationError, "workstream_id, slice and summary are required"), nil
	}
	known := false
	for _, v := range statusStates {
		known = known || v == state
	}
	if !known {
		return toolError(codeValidationError, "state must be one of "+strings.Join(statusStates, "|")), nil
	}
	if len(summary) > 300 {
		summary = summary[:300]
	}
	body := argString(req, "body", "")
	if strings.TrimSpace(body) == "" {
		body = summary
	}
	cs := map[string]any{"channel": "status", "slice": slice, "state": state, "subject_urn": "workstream:" + ws}
	if nc := strings.TrimSpace(argString(req, "next_check", "")); nc != "" {
		cs["next_check"] = nc
	}
	return a.handleEventWrite(ctx, map[string]any{
		"namespace":       "project/" + author + "/event/status",
		"session_id":      "session-ov-" + author,
		"workstream_id":   ws,
		"author_agent_id": author,
		"summary":         summary,
		"body":            body,
		"consumer_state":  cs,
		"idempotency_key": ulid.Make().String(),
	})
}

// statusAuthor is the caller as a namespace segment, or "" when unknown.
func (a *Adapter) statusAuthor(ctx context.Context) string {
	if p, ok := auth.FromContext(ctx); ok && p.Verified {
		if id := agentFromSubject(p.ID); id != "" {
			return slugAgent(id)
		}
	}
	if id := slugAgent(a.CallerAgentID); id != "" {
		return id
	}
	if p, ok := auth.FromContext(ctx); ok && p.Verified && p.Display != "" {
		return slugAgent(p.Display)
	}
	if claims, ok := a.loadClaims(ctx); ok {
		return slugAgent(firstNonEmptyStr(claims.Label, claims.ClientID))
	}
	return ""
}

// agentFromSubject is the agent name in a Warden ("agent:<org>/<name>") or
// Tether ("msg://agent/<name>") agent subject, else "".
func agentFromSubject(sub string) string {
	for _, pre := range []string{"agent:", "msg://agent/"} {
		if rest, ok := strings.CutPrefix(sub, pre); ok {
			if i := strings.LastIndex(rest, "/"); i >= 0 {
				rest = rest[i+1:]
			}
			return rest
		}
	}
	return ""
}

// slugAgent lowercases s and replaces anything outside [a-z0-9-] with '-', so
// it is one namespace segment.
func slugAgent(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func firstNonEmptyStr(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
