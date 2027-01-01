package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PromoteInput carries parameters for promoting a session-scoped memory
// revision into a user or project scope.
type PromoteInput struct {
	SourceNamespace string // must be a session-scoped namespace
	SourceMemoryID  string
	TargetNamespace string // user or project scope
	ActorAgentID    string
	ActorVersion    string
}

// ValidatePromoteInput checks namespace shape before resolving a source identity.
// Surfaces use it before authorization so denied and missing IDs share errors.
func ValidatePromoteInput(in PromoteInput) error {
	// Validate source namespace must be session-scoped.
	srcNS, parseErr := ParseNamespace(in.SourceNamespace)
	if parseErr != nil {
		return fmt.Errorf("%w: invalid source namespace: %w", ErrInvalidInput, parseErr)
	}
	if srcNS.Scope != ScopeSession {
		return fmt.Errorf("%w: source namespace must be session-scoped, got scope %d", ErrInvalidInput, srcNS.Scope)
	}

	// Validate target namespace must be user or project scope.
	tgtNS, parseErr := ParseNamespace(in.TargetNamespace)
	if parseErr != nil {
		return fmt.Errorf("%w: invalid target namespace: %w", ErrInvalidInput, parseErr)
	}
	if tgtNS.Scope != ScopeUser && tgtNS.Scope != ScopeProject {
		return fmt.Errorf("%w: target namespace must be user or project scope, got scope %d", ErrInvalidInput, tgtNS.Scope)
	}

	// Promote preserves the namespace {type} segment across scopes
	// (CW-20260519-0031). A session memory of type `decisions` can only be
	// promoted into the same `decisions` sub-namespace under user/project
	// scope. Cross-type promotion would be a semantically different
	// operation (re-classification), not a scope change.
	if srcNS.Type != tgtNS.Type {
		return fmt.Errorf("%w: type segment must match across scopes; source type %q, target type %q",
			ErrInvalidInput, srcNS.Type, tgtNS.Type)
	}

	return nil
}

// Promote moves a session-scoped memory to user/project scope with key-based
// deduplication. It returns the new promoted revision in the target namespace.
func (s *Store) Promote(ctx context.Context, in PromoteInput) (Revision, error) {
	if err := ValidatePromoteInput(in); err != nil {
		return Revision{}, err
	}

	// Load source memory state and current revision.
	state, err := s.GetState(ctx, in.SourceMemoryID)
	if err != nil {
		return Revision{}, fmt.Errorf("load source memory state: %w", err)
	}

	// Verify that the memory_id belongs to the source namespace.
	if state.Namespace != in.SourceNamespace {
		return Revision{}, fmt.Errorf("%w: memory_id %s does not belong to namespace %s (belongs to %s)",
			ErrInvalidInput, in.SourceMemoryID, in.SourceNamespace, state.Namespace)
	}

	if state.CurrentRevision == "" {
		return Revision{}, fmt.Errorf("%w: source memory %s has no current revision", ErrNotFound, in.SourceMemoryID)
	}

	srcRev, err := s.GetRevisionByID(ctx, state.CurrentRevision)
	if err != nil {
		return Revision{}, fmt.Errorf("load source revision: %w", err)
	}

	// Build the WriteInput for the target namespace.
	writeIn := WriteInput{
		// Carried from the source revision rather than set to a constant.
		// Promote is a SCOPE change, so the domain is a property of what is
		// being moved, not of the operation doing the moving.
		Domain:      srcRev.Domain,
		Namespace:   in.TargetNamespace,
		Actor:       "user",
		MemoryKey:   srcRev.MemoryKey,
		Author:      Author{AgentID: in.ActorAgentID, AgentVersion: in.ActorVersion},
		Trigger:     TriggerPromotion,
		SessionID:   srcRev.SessionID,
		DerivedFrom: srcRev.DerivedFrom,
		Confidence:  srcRev.Confidence,
		Tags:        srcRev.Tags,
		TTL:         0, // TTL not carried over on promotion
		Status:      StatusReviewed,
		// Promotion replaces the target with the source snapshot by design, so the
		// field-drop guard does not apply to it (see WriteInput.AllowFieldDrop).
		AllowFieldDrop: true,
		Summary:        srcRev.Payload.Summary,
		Body:           srcRev.Payload.Body,
		Data:           srcRev.Payload.Data,
		DataSchemaHash: srcRev.Payload.DataSchemaHash,
	}

	// If keyed and same key exists in target, set supersedes to that revision.
	if srcRev.MemoryKey != "" {
		existing, getCurErr := s.GetCurrent(ctx, in.TargetNamespace, srcRev.MemoryKey)
		if getCurErr == nil {
			writeIn.Supersedes = existing.RevisionID
		} else if !errors.Is(getCurErr, ErrNotFound) {
			return Revision{}, fmt.Errorf("check target namespace for key %s: %w", srcRev.MemoryKey, getCurErr)
		}
	}

	// Write the promoted revision, deprecate the source and record the audit
	// events in ONE transaction: a promote is either entirely visible or not at
	// all, and its three audit events (target write, source deprecate, umbrella
	// promote) commit with it (CW-20261016-0140). Before this the write and the
	// deprecation were separate transactions and a failure between them left a
	// promoted copy with a live source.
	if err := s.EnsureNamespaceRegistered(ctx, writeIn.Namespace); err != nil {
		return Revision{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Revision{}, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	promoted, err := s.WriteRevisionInTx(ctx, tx, writeIn)
	if err != nil {
		return Revision{}, fmt.Errorf("write promoted revision: %w", err)
	}
	writeAudited := s.AuditRevisionInTx(ctx, tx, promoted, writeIn)

	if depErr := s.DeprecateInTx(ctx, tx, srcRev.RevisionID); depErr != nil {
		return Revision{}, fmt.Errorf("deprecate source revision: %w", depErr)
	}
	depAudited := s.AuditDeprecateInTx(ctx, tx, srcRev.RevisionID, srcRev.MemoryID)

	// Umbrella promote event. The nested write and deprecate emit their own
	// events, so callers see three events per promote.
	key := promoted.MemoryKey
	if key == "" {
		key = promoted.MemoryID
	}
	umbrellaAudited := false
	if sink := s.txAuditSink(); sink != nil {
		_ = sink.EmitRevisionTx(ctx, tx, string(promoted.Domain), auditOpPromote, in.ActorAgentID, promoted.Namespace, key, promoted.RevisionID, revisionItemID(promoted), nil)
		umbrellaAudited = true
	}

	if err := tx.Commit(); err != nil {
		return Revision{}, fmt.Errorf("commit: %w", err)
	}

	s.finishRevisionWrite(ctx, promoted, writeIn, writeAudited)
	if s.auditSink != nil && !depAudited {
		srcKey := srcRev.MemoryKey
		if srcKey == "" {
			srcKey = srcRev.MemoryID
		}
		_ = s.auditSink.EmitRevision(ctx, string(srcRev.Domain), auditOpDeprecate, "system", state.Namespace, srcKey, srcRev.RevisionID, nil)
	}
	if s.auditSink != nil && !umbrellaAudited {
		_ = s.auditSink.EmitRevision(ctx, string(promoted.Domain), auditOpPromote, in.ActorAgentID, promoted.Namespace, key, promoted.RevisionID, nil)
	}

	return promoted, nil
}

// Deprecate marks a revision as deprecated without writing a replacement.
// DeprecateInTx deprecates a revision and recomputes the parent memory_state.current_revision
// within the caller's transaction.
func (s *Store) DeprecateInTx(ctx context.Context, tx *sql.Tx, revisionID string) error {
	// Load the revision's memory_id and current status.
	var memoryID string
	var status Status
	row := tx.QueryRowContext(ctx,
		`SELECT memory_id, status FROM memory_revisions WHERE revision_id = ?`,
		revisionID,
	)
	scanErr := row.Scan(&memoryID, &status)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: revision_id %s", ErrNotFound, revisionID)
		}
		return fmt.Errorf("scan revision: %w", scanErr)
	}

	// Idempotent no-op if already deprecated.
	if status == StatusDeprecated {
		return nil
	}

	// Deprecate via the one authorized status mutation in write.go.
	if depErr := deprecateRevisionTx(ctx, tx, revisionID); depErr != nil {
		return fmt.Errorf("deprecate revision: %w", depErr)
	}

	// Recompute memory_state.current_revision: find next non-deprecated revision.
	var nextRevision sql.NullString
	nextRow := tx.QueryRowContext(ctx, `
SELECT revision_id FROM memory_revisions
WHERE memory_id = ? AND status != ? AND revision_id != ?
ORDER BY created_at DESC, revision_id DESC
LIMIT 1`,
		memoryID, string(StatusDeprecated), revisionID,
	)
	scanErr = nextRow.Scan(&nextRevision)
	if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return fmt.Errorf("scan next revision: %w", scanErr)
	}
	// If sql.ErrNoRows, nextRevision stays as sql.NullString{} (NULL).

	// Update memory_state.current_revision (NULL if no non-deprecated revision remains).
	_, err := tx.ExecContext(ctx,
		`UPDATE memory_state SET current_revision = ? WHERE memory_id = ?`,
		nextRevision, memoryID,
	)
	if err != nil {
		return fmt.Errorf("update current_revision: %w", err)
	}
	return nil
}

// AuditDeprecateInTx records the memory.deprecate audit event for revisionID
// inside the caller's transaction, after DeprecateInTx. It reports whether the
// event was recorded in the transaction (false when the sink is not
// transaction-aware or the item cannot be read; the caller then keeps the
// post-commit emit). memoryID may be empty, in which case it is looked up.
func (s *Store) AuditDeprecateInTx(ctx context.Context, tx *sql.Tx, revisionID, memoryID string) bool {
	sink := s.txAuditSink()
	if sink == nil {
		return false
	}
	if memoryID == "" {
		_ = tx.QueryRowContext(ctx, `SELECT memory_id FROM memory_revisions WHERE revision_id = ?`, revisionID).Scan(&memoryID)
	}
	var domain, namespace string
	var key sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT domain, namespace, memory_key FROM memory_state WHERE memory_id = ?`, memoryID).Scan(&domain, &namespace, &key); err != nil {
		return false
	}
	k := key.String
	if k == "" {
		k = memoryID
	}
	_ = sink.EmitRevisionTx(ctx, tx, domain, auditOpDeprecate, "system", namespace, k, revisionID, memoryID, nil)
	return true
}

// Deprecate marks a revision as deprecated.
// If the deprecated revision was the current revision, memory_state.current_revision
// is updated to the next non-deprecated revision, or NULL if none remains.
// The operation is idempotent: deprecating an already-deprecated revision is a no-op.
func (s *Store) Deprecate(ctx context.Context, revisionID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var memoryID string
	_ = tx.QueryRowContext(ctx, `SELECT memory_id FROM memory_revisions WHERE revision_id = ?`, revisionID).Scan(&memoryID)

	if err := s.DeprecateInTx(ctx, tx, revisionID); err != nil {
		return err
	}

	auditedInTx := s.AuditDeprecateInTx(ctx, tx, revisionID, memoryID)

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	if s.auditSink != nil && !auditedInTx {
		// Namespace/key not directly available on this signature — reload
		// memory_state for observability. If that read fails, skip the emit
		// rather than fail Deprecate (emit is best-effort observability).
		if state, stErr := s.GetState(ctx, memoryID); stErr == nil {
			key := state.MemoryKey
			if key == "" {
				key = memoryID
			}
			_ = s.auditSink.EmitRevision(ctx, string(state.Domain), auditOpDeprecate, "system", state.Namespace, key, revisionID, nil)
		}
	}

	return nil
}
