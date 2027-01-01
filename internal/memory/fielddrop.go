package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// The field-drop guard (CW-20270101-0236).
//
// A write appends a WHOLE revision. Nothing is merged from the head: a field the
// writer does not send is a field the new revision does not have, and reads of
// the item then show the new revision. That is correct for a writer that means
// to replace the record and destructive for one that meant to change its text,
// which is what happened on 1 Jan 2027, when an upkeep run added a rename note
// to six canonical Atlas records and each new revision kept the text but lost
// `data` and `consumer_state`.
//
// So a write onto an item that already has a head refuses to drop three fields
// the head carries: data, consumer_state and the pointer facet. They are the
// ones a consumer stores structured facts in, and the ones a text edit has no
// reason to touch. The refusal is ErrFieldDropped. Sending the field keeps it;
// naming it in WriteInput.ClearFields drops it on purpose, and the revision
// records that it did (WriteContext.ClearedFields). Amend is the edit path that
// carries every other field over, so an edit never has to think about any of it.
//
// The guard is checked in the write's own transaction, against the head that
// transaction sees, beside the opt-in CreateOnly and ExpectedRevisionID guards.
// Unlike them it is not opt-in: the point is to stop a writer that does not know
// to ask.

// ErrFieldDropped is returned when a write onto an existing item omits a field
// its current revision carries and did not name it in ClearFields.
var ErrFieldDropped = errors.New("memory field dropped")

// The fields the guard protects and ClearFields may name.
const (
	FieldData          = "data"
	FieldConsumerState = "consumer_state"
	FieldPointer       = "pointer"
)

// GuardedFields lists the names ClearFields accepts, in the order errors report
// them.
var GuardedFields = []string{FieldData, FieldConsumerState, FieldPointer}

// FieldDropped is what a refused write returns. It wraps ErrFieldDropped, so
// errors.Is selects on the kind, and carries what the write would have lost and
// the head it would have lost it from.
type FieldDropped struct {
	Namespace string
	Key       string
	ItemID    string
	// CurrentRevisionID is the head the omitted fields were found on.
	CurrentRevisionID string
	// Fields are the omitted, carried fields, in GuardedFields order.
	Fields []string
}

func (d *FieldDropped) Unwrap() error { return ErrFieldDropped }

// Error is written for a caller that has one turn to recover from it: it names
// the fields, the head they are on and the three ways out.
func (d *FieldDropped) Error() string {
	list := strings.Join(d.Fields, ", ")
	pointerNote := ""
	for _, f := range d.Fields {
		if f == FieldPointer {
			pointerNote = " To clear a knowledge pointer, pass clear_fields=[\"pointer\"] together with pointer_scheme \"nil\" and a locator such as \"none\" (knowledge requires the pointer facet, so clearing it by omitting it is refused; HTTP: pointer {\"scheme\":\"nil\",\"locator\":\"none\"})."
		}
	}
	return fmt.Sprintf("%s: this write omits %s, which the current revision %s of namespace %q key %q carries, and a write replaces the whole revision, so they would be lost. "+
		"To change the text or tags of an existing record use tesseract_amend: it carries every other field over. "+
		"To keep the fields, send them again with this write. "+
		"To remove them on purpose, pass clear_fields=[%s] (recorded in the new revision).%s",
		ErrFieldDropped, list, d.CurrentRevisionID, d.Namespace, d.Key, quoteList(d.Fields), pointerNote)
}

// Details is the structured form, for surfaces whose error envelope has
// somewhere to put it.
func (d *FieldDropped) Details() map[string]any {
	return map[string]any{
		"namespace": d.Namespace, "key": d.Key, "item_id": d.ItemID,
		"current_revision_id": d.CurrentRevisionID, "fields": d.Fields,
	}
}

func quoteList(fields []string) string {
	q := make([]string, len(fields))
	for i, f := range fields {
		q[i] = fmt.Sprintf("%q", f)
	}
	return strings.Join(q, ",")
}

// validateClearFields checks the names ClearFields carries. A name the write
// also supplies is a contradiction, refused rather than resolved in either
// direction: the caller either wants the field or does not.
func validateClearFields(in WriteInput) error {
	for _, f := range in.ClearFields {
		switch f {
		case FieldData:
			if len(in.Data) > 0 {
				return fmt.Errorf("%w: clear_fields names %q but the write also sends it", ErrInvalidInput, f)
			}
		case FieldConsumerState:
			if len(in.ConsumerState) > 0 {
				return fmt.Errorf("%w: clear_fields names %q but the write also sends it", ErrInvalidInput, f)
			}
		case FieldPointer:
			if pointerSent(in.Facets.Pointer) {
				return fmt.Errorf("%w: clear_fields names %q but the write also sends it", ErrInvalidInput, f)
			}
		default:
			return fmt.Errorf("%w: unknown clear_fields entry %q (valid: %s)", ErrInvalidInput, f, strings.Join(GuardedFields, ", "))
		}
	}
	return nil
}

// pointerSent reports whether a write carries a real pointer. Scheme "nil" is
// how a knowledge entry says it points at nothing, so it is the absence of a
// pointer, not one: a rewrite from a file pointer to "nil" drops a pointer and
// needs clear_fields like any other drop, and "nil" alongside clear_fields
// ["pointer"] is how a knowledge entry clears one (the facet itself is required
// there, so omitting it cannot be).
func pointerSent(p *Pointer) bool {
	return p != nil && realPointer(p.Scheme, p.Locator)
}

func realPointer(scheme, locator string) bool {
	return scheme != PointerSchemeNil && (scheme != "" || locator != "")
}

// PointerSchemeNil is the scheme that declares a knowledge entry has no external
// source.
const PointerSchemeNil = "nil"

// fieldDropBeforeValidation lets an omitted field win over a validation error
// about it. A knowledge write that leaves out the pointer fails the required
// facet check, but for a key that already has a head the useful answer is the
// field-drop one, which names the head and the ways out. It returns the
// *FieldDropped when that is the case and the original error otherwise; it never
// turns a validation error into success.
func (s *Store) fieldDropBeforeValidation(ctx context.Context, q queryRower, in WriteInput, validationErr error) error {
	if !errors.Is(validationErr, ErrInvalidInput) || in.MemoryKey == "" || in.Namespace == "" {
		return validationErr
	}
	var id, head string
	err := q.QueryRowContext(ctx, `SELECT memory_id, COALESCE(current_revision, '') FROM memory_state WHERE namespace = ? AND memory_key = ?`,
		in.Namespace, in.MemoryKey).Scan(&id, &head)
	if err != nil || head == "" {
		return validationErr
	}
	if _, dropErr := checkFieldDrop(ctx, q, in, resolvedItem{ID: id, CurrentRevisionID: head}); dropErr != nil {
		var fd *FieldDropped
		if errors.As(dropErr, &fd) {
			return dropErr
		}
	}
	return validationErr
}

// checkFieldDrop compares the write with the head the transaction sees. It
// returns the fields the write deliberately clears (named in ClearFields AND
// present on the head; what the revision records), or a *FieldDropped when it
// omits a carried field it did not name. An item with no head, or one this
// write just created, has nothing to drop.
func checkFieldDrop(ctx context.Context, tx queryRower, in WriteInput, item resolvedItem) ([]string, error) {
	if item.Created || item.CurrentRevisionID == "" {
		return nil, nil
	}
	var data, consumerState, scheme, locator sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT payload_data, consumer_state, facet_pointer_scheme, facet_pointer_locator FROM memory_revisions WHERE revision_id = ?`,
		item.CurrentRevisionID).Scan(&data, &consumerState, &scheme, &locator)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read head for field-drop guard: %w", err)
	}
	cleared := map[string]bool{}
	for _, f := range in.ClearFields {
		cleared[f] = true
	}
	var dropped, clearing []string
	consider := func(name string, headHas, writeHas bool) {
		if !headHas || writeHas {
			return
		}
		if cleared[name] {
			clearing = append(clearing, name)
			return
		}
		dropped = append(dropped, name)
	}
	consider(FieldData, data.Valid && data.String != "", len(in.Data) > 0)
	consider(FieldConsumerState, consumerState.Valid && consumerState.String != "", len(in.ConsumerState) > 0)
	consider(FieldPointer, realPointer(scheme.String, locator.String), pointerSent(in.Facets.Pointer))
	if len(dropped) > 0 {
		return nil, &FieldDropped{
			Namespace: in.Namespace, Key: in.MemoryKey, ItemID: item.ID,
			CurrentRevisionID: item.CurrentRevisionID, Fields: dropped,
		}
	}
	sort.SliceStable(clearing, func(i, j int) bool { return fieldRank(clearing[i]) < fieldRank(clearing[j]) })
	return clearing, nil
}

func fieldRank(name string) int {
	for i, f := range GuardedFields {
		if f == name {
			return i
		}
	}
	return len(GuardedFields)
}
