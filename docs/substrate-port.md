# Tesseract Substrate port and cutover

The port branch serves the existing corpus on Substrate. Use `tesseract serve` for HTTP and Streamable HTTP MCP, or `tesseract mcp --token-file <file>` for stdio. The service mounts JSON under `/v1/`, MCP under `/mcp`, and Substrate readiness at `/healthz`. The JSON API's own readiness route remains `/v1/health/readiness`.

The existing SQLite schema, record files, domain stores, rankers, MCP registration, and HTTP dispatcher are reused. Substrate owns the listener, MCP transports, authentication, identity and the namespace-grant policy evaluation. Its database module owns the separate identity database. The old UI isn't served from the port. The branch can be built and rehearsed independently of the currently deployed binary.

## Build

Check out the reviewed commit and use the Go toolchain declared in `go.mod`.

```sh
GOFLAGS=-trimpath make build VERSION="$(git rev-parse HEAD)"
shasum -a 256 ./tesseract
```

The binary is `./tesseract`. Record its checksum and build platform with the reviewed Git revision.

## Configuration

Set `SUBSTRATE_CONFIG` to a private YAML file. Use `httphost.addr` or `serve --addr` to configure the listener. The default listener is loopback on port 8089. Keep existing TLS termination in the reverse proxy. The listener speaks HTTP. The Tesseract API retains the redacted request log mode by default when `--request-logs` is enabled. Use `mcp.allowed_hosts` for the authorities clients send to a proxied MCP listener. Existing application settings for embedding, synthesis, types and workspace retention remain under the resolved Tesseract configuration directory. `tesseract path` prints the resolved data, config and state paths.

Authentication and policy default to enforce. Keep `auth.mode: enforce` for a corpus deployment. The framework's permissive and off modes relax its coarse scope checks, while the protected corpus handlers still require a verified identity and a configured ceiling. MCP stdio with auth off does not establish a verified process credential, so protected tools refuse calls. Create the first local owner using `tesseract substrate identity setup`, or set the auth module's external issuer, audience and JWKS configuration. Static service API keys configured in the auth module are identified by their configured IDs; the configured value is a SHA-256 hash. Local identity signs keys and stores its own users, sessions and API keys in `identity.db` under the Tesseract state directory by default. Preserve that database and the signing key together after enrolling clients. Do not point the identity DB at the corpus DB.

Assign each verified principal's ID a namespace ceiling in `tesseract.principals`. A principal with no configured ceiling cannot use a protected corpus route or tool. An illustrative overlay is:

```yaml
auth:
  mode: enforce
policy:
  mode: enforce
tesseract:
  principals:
    example-reader: ["project/example/*"]
```

A trailing `/*` grants descendants. An unrestricted ceiling requires an explicit `"*"` entry. Assign distinct principal IDs across trusted credential sources. The auth guard requires scopes separately from the namespace ceiling. For example, a read-only MCP client needs `tesseract.mcp` and `tesseract.read`. Write, promote, maintenance and administration use their own scopes. The token file passed to stdio must be owned by the running user, mode 0600, and a regular file. The stdio process verifies the file at startup and revalidates it on each tool call. Launchers can rotate a credential by atomically replacing the file.

Legacy store-managed tokens remain archived in the corpus for rollback. Issue replacements through the selected identity provider and map their principal IDs before switching those clients. Existing external JWT clients can retain the configured issuer if their audience, scopes and principal IDs match the new settings. The retired token administration routes return 410. The existing corpus API contract remains in [HTTP API](SPECS/API.md), and the MCP tools retain the registrations checked by `tests/parity`.

## Rehearse on copies

1. Resolve the old and new layouts using the respective binaries. Set fresh XDG config, data, cache and state roots on the destination. Keep the corpus, queue, config, type registry and credentials under owner-only permissions. Set the destination listener to a free loopback address.
2. Use the old v2 whole-store backup format. It snapshots the SQLite DB with `VACUUM INTO` and includes the append-only record payload files with a checksum manifest. The source must be an approved backup or a consistent isolated copy. Re-export an isolated copy with `tesseract context backup export --out <bundle>` if needed. Back up `queue.db` separately with `VACUUM INTO` so pending jobs and outbox state are retained. Securely match the required provider credentials and both configuration files in the new layout.
3. Verify the source with `tesseract context backup verify --in <bundle>`. In the fresh layout, create owner-only parent directories for the database, records and queue targets. Leave the records directory and both database files absent. Import while stopped:

   ```sh
   tesseract substrate migrate-from --from "$CORPUS_SNAPSHOT" --to "$DEST_CORPUS_DB" --records "$DEST_RECORDS"
   tesseract substrate migrate-from --from "$QUEUE_SNAPSHOT" --to "$DEST_QUEUE_DB"
   ```

   Set `DEST_CORPUS_DB` to the main database path and `DEST_RECORDS` to the records path printed by `tesseract path`. The queue goes in the Tesseract state directory. The corpus import verifies the manifest and payloads, uses the store's transactional restore, and refuses existing destination paths. The queue import verifies both queue tables and SQLite integrity, then prints the copied SHA-256. Compare the printed hash to both files before starting a worker.
4. Compare record and table counts, hashes, and scoped and unrestricted results with the source snapshot. Retain the verification output. Run `make test` and `make e2e-local`, then compare a set of known IDs, timeline queries, recall rankings, touches, and denied user-namespace requests against a legacy binary on a second copy. Test both HTTP and the launcher transport, and verify the provider-backed paths against test credentials if those features are enabled.
5. Take the rehearsal evidence, credential/namespace mapping, and rollback decision to the operator for review before the production migration. The automated test exercises migration of a synthetic corpus and successful/denied reads on the new transport. Rehearse the actual operational data separately.

## Switch and rollback

Inventory clients before the window. This includes the MCP gateway and child adapter launch definitions for every agent session, direct stdio sessions, Basalisk consumers, Surface readers, and any CLI, automation, or developer scripts using managed tokens or the old listener. Preserve their old credentials and configuration for the rollback window. Rehearse an authorized and an out-of-ceiling request per client class.

Quiesce legacy writers, including scheduler jobs and standalone stdio children, then take the final verified backups. Repeat the import into a fresh destination. Start the new service on an isolated listener before repointing readers, and allow one corpus writer/embedding worker set at any point. Switch clients to the new issuer credentials and selected transport. Check readiness, scoped retrieval, queue progress, and audit output. Record the target commit and the artifact checksum.

Before the new writer admits traffic, rollback consists of stopping the candidate, restoring the old routes/launchers/credentials, and restarting the previous build against the preserved old store. Once writes are admitted on the new copy, stop both writers and reconcile those writes before switching back. Keep both data roots and backup manifests until the operator verifies reconciliation. Never overwrite either store as an automatic rollback step.

## Surface work

A separate Surface desk app should use views under `modules/tesseract/web` and registry components for browsing, recall, review and editing. Coordinate with the Surface designer once the backend contract is stable. Publish the complete OpenAPI contract and generated Go client against the resulting API before switching handwritten consumers, as tracked in CW-20261120-0188.
