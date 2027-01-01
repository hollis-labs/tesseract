---
name: knowledge
description: The knowledge domain - write the body as the artifact, the pointer as a convenience. kind/source/pointer facets, pointer health, when to use knowledge vs. memory.
scope_hint: memory:read
related: [facets-and-kinds, memory]
---

# Knowledge domain

**Knowledge is content you go *to*** — addressed by key, read whole, expected to stay true. Canonical project definitions, ADRs, playbooks, investigation dossiers, templates, doc or package references. Memory is content that comes *to you*, surfaced by recall while you work nearby; workspace is active working state.

Whether the content came from outside Tesseract does not decide this — most knowledge here is agent-authored, and `pointer_scheme: "nil"` is the first-class way to say there is nothing to link to. **The full statement, including where the rule stops applying, is in `tesseract_skills start-here`; it is stated once, there.** If you are about to reason from a one-line version of it, read that section first.

## Write the body as the artifact; the pointer is a convenience

**The body is the durable half of a knowledge entry. The pointer is the half that rots.**

A path or URL is a claim about a machine at a moment. Files move, repos are reorganized, directory trees are retired, hosts go away. When that happens the entry does not announce it — an agent following the pointer just fails, with no way to have known in advance. The summary and body, by contrast, are inside Tesseract and last as long as the store does.

So write the entry as though the pointer will stop working, because eventually it will:

- Put **what you actually learned** in `body` — the API shape, the decision, the gotcha, the thing you would have to re-derive. Not "see the file".
- Treat `pointer_locator` as a **convenience** for getting back to the original, not as the content.
- An entry whose body is a stub and whose pointer is dead carries nothing. That is the failure mode this guidance exists to prevent.

### `pointer_scheme: nil` is a first-class pattern

When the content has no external source — the knowledge is what you wrote, and there is nothing to link to — use `pointer_scheme: "nil"`. This is **a normal, correct way to write knowledge**, not a fallback for when you cannot find a path.

Use it whenever the body is the artifact. It is honest, it never rots, and it reads as `not_applicable` in pointer health rather than sitting in the pile of entries nobody has verified.

Reach for a real `file:` or `https:` pointer when the external thing genuinely is the artifact (a package you do not control, a spec, a repo) — and still write a body worth reading on its own.

## When to use knowledge

- A project's single source of truth — paths, configs, roadmap, canonical architecture.
- Reusable templates, guidelines, playbooks, or codified processes (handoff templates, boot-prompt templates).
- A dossier from a completed investigation or a formal Architecture Decision Record (ADR).
- Recording that a library exists and what it does; cataloging a document's location and summary.

The thread through those: someone will come back for it **deliberately**, knowing it exists.

## When NOT to use knowledge

- **Active working state and drafts.** Ephemeral drafts, scratchpads, working handoffs, and session plans belong in `workspace_write` (`project/{slug}/workspace/...`). File-based authoring is reserved for artifacts that are inherently files (repro scripts, binary traces, committed repository docs).
- **Content nobody would know to ask for.** A decision and its rationale, a limitation, a deferred follow-up, feedback, an outcome, what a session learned. Recall is how those get found — `memory_write`.
- **Generic records.** Use `context_write`.

Note what is *not* on that list: authorship. "Agent-authored content with no external source — use `memory_write`" is what this section said until 2026-09-10, and it was false for `investigation` and `project_canonical`, populated kinds that agents write with nothing external to point at. If you meet that sentence somewhere still, it is stale.

## Namespace rule

A knowledge namespace MUST have shape `{scope}/{id}/knowledge[/...]`, where `{scope}` is one of `user`, `project`, `app`, `org`, `session` or `system` (CW-20260912-0078). The segment after the scope head must literally be the word `knowledge` — that head is `{scope}/{id}`, except for `system`, which is a singleton and takes no id, so its shape is `system/knowledge/...`. Examples:

- Valid: `project/tesseract/knowledge`, `project/tesseract/knowledge/framework`, `system/knowledge/templates`, `app/ingester/knowledge/obsidian/work`.
- Invalid: `user/alice/memory/knowledge` (`knowledge` not 3rd segment), `knowledge/user/alice` (missing scope prefix).

## Required fields on knowledge_write

From the `knowledge_write` MCP declaration:

- `namespace` (required; must satisfy the shape above)
- `kind` (required) - facet, **closed vocabulary**: `boot_prompt`, `doc`, `handoff`, `investigation`, `mcp_server`, `note`, `package`, `playbook`, `pointer`, `project_canonical`, `session_close`, `wiki_page`. Anything else is rejected with an error naming the allowed set — and the tool's own `kind` description is rendered from the enforced vocabulary, so trust that over this list if they ever disagree. See `tesseract_skills facets-and-kinds` for what each means and how to request an addition.
- `source` (required) - facet, conventional (not validated): `filesystem`, `obsidian`, `nil`, `web`, `manual`, ...
- `pointer_scheme` (required) - `file`, `http`, `https`, `obsidian`, `nil`, ...
- `pointer_locator` (required) - scheme-specific address.
- `summary` (required) - short summary; feeds embeddings.
- `author_agent_id` (required)
- `session_id` (required)

Optional: `key` (logical slug), `workstream_id` (opaque exact association), `pointer_resolved_at` (RFC3339; defaults to now), `body`, `author_version`, `tags`, `ttl_seconds`, `confidence` (defaults to `0.9`), `supersedes`, `status` and `derived_from` (see below), `create_only` and `expected_revision_id` (the opt-in guards, below), `data`, `data_schema_hash`, `consumer_state`.

`workstream_id` follows the shared revision rule: omission preserves an existing
item's association, an explicit empty string clears it, and exact filtering is
available through `tesseract_recall`. A valid Tether metadata envelope is recorded
separately as the revision's unverified `provenance.write_context` receipt.

**`data`** carries the entry's own fields as a JSON object — stored verbatim, never interpreted, not indexed and not searched. The contract, the `consumer_state` distinction and the limits of "verbatim" are stated once in `tesseract_skills memory`; they are identical here and are not repeated.

All three HTTP write routes take top-level `summary`, `body`, `data` and `data_schema_hash`, while keeping `author` and `pointer` structured. All three MCP tools use `data` and `data_schema_hash`. The retired MCP `payload_data` and `payload_data_schema_hash` names are refused with migration guidance, even alongside the new fields. HTTP memory writes now refuse the old `payload` object. Read responses remain nested under `payload` in every domain.

`pointer_resolved_at` is **your assertion at write time**, not a verification — nothing checks the pointer on the write path, by design, because a pointer that is unreachable now may be reachable in an hour. Whether a pointer actually resolves is answered by pointer health, below.

Every knowledge write is stamped `Domain=knowledge` and `trigger=manual`. Both are fixed: `manual` is honest, since nothing ingests knowledge automatically, and it is not a ranking weight.

`status` and `derived_from` are yours to choose, and both are **recall ranking weights** — a value is a claim that moves the entry up or down what a later session reads, so choose it rather than leave it to chance. `status` is `draft`, `reviewed` or `canonical` (default `canonical`); write `draft` for something not yet settled, and it ranks below a canonical entry. `derived_from` is `user`, `feedback`, `project`, `reference` or `observation` (default `reference`); choose it by what caused the entry to exist, not by what it is about — a `session_close` records what its author observed, while a `doc` or `pointer` is a `reference`. The values are defined in `tesseract_skills memory`.

Left out, they are `canonical` and `reference`, which is exactly what every knowledge write was stamped before you could choose, so a writer that says nothing ranks as it always did. Two consequences. Knowledge written before this could be chosen carries `reference` on every row regardless of content, and was not backfilled. And on a newer row, `reference` means either "the writer chose it" or "the writer said nothing" — the row cannot tell you which.

**To edit an existing entry, use `tesseract_amend`** (summary, body, tags; every other field, including `data`, `consumer_state` and the pointer, is carried over). Writing an existing key with `knowledge_write` replaces the whole revision, and a write that omits `data`, `consumer_state` or the pointer the current revision carries is refused with `field_dropped`; `clear_fields` drops one on purpose. Both are stated in *Editing a record* and *Fields a write may not silently drop* in `tesseract_skills revisions`.

Writing against the current head, or refusing a key that already exists, is a pair of opt-in guards, `expected_revision_id` and `create_only`. They are stated once, in *Guarded writes* in `tesseract_skills revisions`, and are identical here and on `memory_write`.

## Example

The body carries what you learned; the entry stays useful with no external source to point at. This is the MCP shape — every field flat, `tags` a JSON-encoded string when you pass it.

```json
{
  "namespace": "project/tesseract/knowledge/framework",
  "key": "framework.go-providers",
  "kind": "package",
  "source": "manual",
  "pointer_scheme": "nil",
  "pointer_locator": "framework/go-providers",
  "summary": "go-providers: multi-provider AI adapter (Anthropic, OpenAI, Ollama, ...)",
  "body": "Exports provider.Embedder and provider.Completer, both single-method interfaces. Consumers wire it with a replace-directive in go.mod rather than a version tag. Embedder returns a struct, not a bare slice, so a caller reads .Embedding.",
  "author_agent_id": "indexer",
  "session_id": "indexer:2026-04-15"
}
```

`pointer_locator` is still required when the scheme is `nil` — give it a stable identifier for the thing (a slug, a module path), not a filesystem path. It is a label, and nothing tries to resolve it.

### The same entry over HTTP

`POST /v1/knowledge/write` writes the same revision, but **it does not take the shape above.** `pointer` and `author` are nested objects there, and `tags` is a real array. Copying MCP-only argument names into this route is a `400` naming the expected HTTP fields. See `tesseract_skills start-here` for `$TESSERACT_URL` / `$TESSERACT_TOKEN`.

```bash
curl -sS -X POST "$TESSERACT_URL/v1/knowledge/write" \
  -H "Authorization: Bearer $TESSERACT_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "namespace": "project/tesseract/knowledge/framework",
    "key": "framework.go-providers",
    "kind": "package",
    "source": "manual",
    "pointer": {"scheme": "nil", "locator": "framework/go-providers"},
    "summary": "go-providers: multi-provider AI adapter (Anthropic, OpenAI, Ollama, ...)",
    "body": "Exports provider.Embedder and provider.Completer, both single-method interfaces.",
    "author": {"agent_id": "indexer", "agent_version": ""},
    "session_id": "indexer:2026-04-15",
    "tags": ["go", "embeddings"]
  }'
```

The mapping, for every field whose name or shape changes between the two:

| MCP argument | HTTP field |
|---|---|
| `pointer_scheme`, `pointer_locator`, `pointer_resolved_at` | `pointer: {scheme, locator, resolved_at}` |
| `author_agent_id`, `author_version` | `author: {agent_id, agent_version}` |
| `tags` (JSON-encoded string) | `tags` (JSON array) |
| `summary`, `body` | top-level on both; all HTTP write routes use this flat content shape |

Everything else — `namespace`, `key`, `kind`, `source`, `session_id`, `ttl_seconds`, `confidence`, `supersedes`, `status`, `derived_from`, `create_only`, `expected_revision_id` — carries across unchanged.

When the external artifact genuinely is the point, use a real scheme — and **verify the path exists before you write it**. A pointer is only ever as good as the moment it was written:

```json
{
  "pointer_scheme": "https",
  "pointer_locator": "https://github.com/hollis-labs/tesseract",
  "source": "web"
}
```

## Reading

- `tesseract_get item_id=<item_id>` returns the current revision without repeating domain, namespace, or key. The legacy `domain="knowledge"` + namespace + key selector remains supported and domain-filtered.
- `tesseract_history item_id=<item_id>` returns the full chain newest first. The legacy keyed selector remains supported.
- For search across memory + knowledge, use `tesseract_recall` with `facet_kinds` / `facet_sources` filters. See `tesseract_skills facets-and-kinds`.

## Pointer health

Every knowledge result from `tesseract_recall` carries a `pointer_health` object under `payload_mode` `summary` and `full`. It is **not** carried under `keys`, which stays identity-only.

`pointer_health.status` is one of:

| status | means |
|---|---|
| `resolved` | a resolver reached the target and saw it |
| `unresolvable` | a resolver got a **definitive negative** — the file is not there, or an origin answered 404/410 |
| `unverifiable` | the resolver **could not tell**: a timeout, a 403, a rate limit, or a scheme nothing in this build can check. **Not evidence the pointer is dead.** |
| `unchecked` | the pointer names something external and **nobody has looked yet** |
| `not_applicable` | scheme `nil` — the record declares it has no external source |

Two readings that matter:

- **The field being absent means the revision has no pointer facet at all.** It never means "healthy".
- **`unchecked` is not `resolved`.** A pointer nobody has verified is exactly that, and it is the largest group on a store where the verification job has not swept everything.

`pointer_health.last_resolved_at` is the discriminator for `unverifiable`: a pointer that resolved yesterday and times out today is a blip, while one that has never resolved is a different problem. `pointer_health.detail` names the specific reason (`http_403`, `timeout`, `unsupported_scheme:conduit`, `not_found`).

### Finding suspect entries by query

Pass `pointer_health` to `tesseract_recall` as a JSON array of statuses. The filter is applied in SQL **before** `limit`, so this enumerates the set rather than sampling whatever ranked well:

```json
{
  "namespaces": ["project/tesseract/knowledge/*"],
  "pointer_health": ["unresolvable"],
  "limit": 200
}
```

Use `["unresolvable"]` for entries whose pointer is confirmed gone — those need their body checked, or a rewrite to `nil`. That rewrite drops a real pointer, so it must carry `clear_fields: ["pointer"]` together with `pointer_scheme: "nil"` and a locator such as `none`; without the flag the write is refused with `field_dropped` (*Fields a write may not silently drop*, `tesseract_skills revisions`). If the link is dead and only the text needs a note, `tesseract_amend` leaves the pointer as it is. Use `["unchecked"]` to see what has never been swept.

### Recording verification

Verification is a **CLI operation**, never part of a write. `tesseract verify-pointers` resolves pointers and appends what it observed to a verification log keyed by revision; it is dry-run by default and opens the store read-only unless `--apply` is passed. Network schemes are opt-in via `--schemes`.

The authored revision is never rewritten by this: `pointer_resolved_at` stays the author's write-time assertion, and the observation log is the authority for what actually resolved.

## Confidence default

Knowledge `confidence` defaults to `0.9` when omitted. Memory requires an explicit value. Override per-call if you want a lower confidence.
