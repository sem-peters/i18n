package translations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
)

// Structured search only (DOM-012). ListCells returns the environment's
// translation grid — one cell per (namespace, key, locale) — with environment,
// namespace, locale, missing/empty state, exact-key, and key-prefix filters and
// deterministic cursor pagination. There is deliberately no arbitrary value
// substring or full-text search in v1.
//
// # Cell model and missing synthesis (DOM-009)
//
// The grid is the cross product of the environment-local key presences and the
// application's ordered locales. A cell whose (namespace, key, locale) has no
// translation_values row is MISSING (Present=false); a cell with a row is
// present, and an empty-string value is a present, intentional cell distinct
// from missing. Missing cells are synthesized at read time, never stored as
// shell rows, and no read path substitutes another locale or environment (no
// fallback).
//
// # Deterministic ordering and cursor pagination
//
// Cells are ordered by (namespace, key, locale), each ascending ASCII byte
// order — a total order, because the triple is unique per cell — computed in Go
// so both backends return byte-identical pages regardless of storage collation
// (the same read-then-sort convention the P2-006 ListKeys/ListValues methods
// establish). The cursor is an opaque base64url token encoding the last
// returned triple; the next page returns cells strictly greater than it
// (keyset pagination). Because the ordering is total and the cursor is a
// position in it, pagination under concurrent insertion neither duplicates nor
// skips an already-returned cell: a cell inserted before the cursor is not
// re-returned, and one inserted after it may appear in a later page (standard
// keyset semantics).
//
// # Consistency
//
// Content reads (keys and values) run inside ONE read-only transaction begun
// at sql.LevelRepeatableRead, so every statement in the transaction shares a
// single snapshot and the missing/empty determination for a page rests on one
// consistent content state. The two backends reach that single snapshot by
// different mechanisms (round-1 F3, round-2 coherence/perf minor): on
// PostgreSQL the explicit RepeatableRead isolation level is honored and pins
// the snapshot — a plain ReadOnly transaction there defaults to READ
// COMMITTED, where each statement sees a fresh snapshot, so the level is
// load-bearing. On SQLite the modernc.org/sqlite driver ignores
// TxOptions.Isolation entirely (its newTx reads only opts.ReadOnly and issues
// a plain "begin"), so the level is a no-op there and the single snapshot
// comes from the WAL journal mode the adapter enforces (PRAGMA journal_mode =
// WAL). The isolation level is therefore required for PostgreSQL correctness
// and harmless on SQLite.
//
// Structure reads (the ordered locale list and the namespace set) are read
// through on the pool immediately before the content snapshot; they change
// only on rare structure mutations, and a concurrent structure change
// mid-query is bounded and self-corrects on the next call (round-1 tests-m7
// pins this split). Pushing the cursor and limit into SQL keyset predicates
// and synthesizing missing cells set-based against application_languages is
// the documented scalability path, currently unscheduled (round-1 F5; no task
// owns it yet — see ADR-0030).

// CellState is the missing/empty state filter (DOM-012). The three
// non-empty values are mutually exclusive and exhaustive over a cell's value
// state: a cell is exactly one of missing (no row), empty (row, ""), or
// nonempty (row, non-""). (Round-1 ux-m5: the former CellStatePresent
// overloaded "present", which Cell.Present already uses for "has a row"
// including empty strings; it is renamed CellStateNonEmpty.)
type CellState string

const (
	// CellStateAll applies no state filter (every cell).
	CellStateAll CellState = ""
	// CellStateMissing matches cells with no value row (DOM-009 missing).
	CellStateMissing CellState = "missing"
	// CellStateEmpty matches cells whose present value is the empty string.
	CellStateEmpty CellState = "empty"
	// CellStateNonEmpty matches cells whose present value is non-empty (a
	// substantive translation is present).
	CellStateNonEmpty CellState = "nonempty"
)

// valid reports whether the state is one of the four filter values.
func (c CellState) valid() bool {
	switch c {
	case CellStateAll, CellStateMissing, CellStateEmpty, CellStateNonEmpty:
		return true
	default:
		return false
	}
}

// CellFilter is the structured search predicate (DOM-012). EnvironmentSlug is
// REQUIRED (the zero value is invalid — there is no environment-less search);
// the remaining fields are optional refinements whose zero value disables
// that filter. KeyExact and KeyPrefix are mutually exclusive. (Round-1 ux-m2:
// the doc previously claimed the zero value lists every cell, contradicting
// the required EnvironmentSlug.)
type CellFilter struct {
	EnvironmentSlug string    // required: the environment to search
	NamespaceSlug   string    // "" = every namespace in the environment
	Locale          string    // "" = every application locale
	KeyExact        string    // "" = no exact-key filter
	KeyPrefix       string    // "" = no key-prefix filter
	State           CellState // "" = all states
}

// Cell is one translation grid cell: the full (namespace, key, locale)
// identity plus its value state. Present=false means missing (no value row);
// Value and Version are meaningful only when Present is true.
type Cell struct {
	NamespaceSlug string
	Key           string
	Locale        string
	Present       bool
	Value         string // exact stored bytes when Present
	Version       int64  // per-value version when Present (DOM-011)
}

// CellPage is one deterministic page of cells. NextCursor is opaque and empty
// when no further page exists.
type CellPage struct {
	Cells      []Cell
	NextCursor string
}

const (
	// DefaultCellPageSize is used when limit is 0 (P2-009 round-1: exported so
	// the HTTP layer's query validation references the same bounds instead of
	// duplicating the magic numbers).
	DefaultCellPageSize = 100
	// MaxCellPageSize bounds one page so a single call cannot return an
	// unbounded result set.
	MaxCellPageSize = 1000
)

// cellCursor is the decoded pagination position: the last returned cell's
// identity triple plus the fingerprint of the query that produced it.
type cellCursor struct {
	Namespace   string `json:"namespace"`
	Key         string `json:"key"`
	Locale      string `json:"locale"`
	Fingerprint string `json:"fingerprint"`
}

// queryFingerprint binds a cursor to the exact query that produced it
// (round-1 ux-m6/quality-m4): a keyset position is only meaningful for the
// identical (application, filter) pair, so the token carries a short hash of
// that pair and ListCells rejects a cursor presented against a different
// query instead of silently paginating the wrong result set. The fingerprint
// is a length-prefixed concatenation (deterministic, no map-iteration or
// marshal dependence) hashed with SHA-256 and truncated to 16 hex chars.
func queryFingerprint(applicationSlug string, filter CellFilter) string {
	var b strings.Builder
	for _, part := range []string{
		applicationSlug,
		filter.EnvironmentSlug,
		filter.NamespaceSlug,
		filter.Locale,
		filter.KeyExact,
		filter.KeyPrefix,
		string(filter.State),
	} {
		fmt.Fprintf(&b, "%d:%s|", len(part), part)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

// encodeCursor renders the opaque pagination token.
func encodeCursor(cursor cellCursor) (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", fmt.Errorf("encode cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeCursor parses the opaque pagination token. A malformed cursor is a
// 400 invalid_argument, never a silent restart from the first page.
func decodeCursor(raw string) (cellCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return cellCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: %w", err))
	}
	var cursor cellCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil {
		return cellCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: %w", err))
	}
	if cursor.Namespace == "" || cursor.Key == "" || cursor.Locale == "" {
		return cellCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: incomplete position"))
	}
	return cursor, nil
}

// ValidateCellCursor checks one opaque pagination token for the list-cells
// query: an empty token is valid (no cursor), otherwise the token must decode
// to a complete position AND its fingerprint must match the exact
// (application, filter) query that produced it — a cursor presented against a
// different query is rejected rather than paginating the wrong result set
// from a meaningless position.
//
// P2-009 round-1 F2: exported so the HTTP layer validates the cursor
// grant-independently BEFORE the authorization gate — a malformed or
// query-mismatched cursor answers 400 for every caller, never a
// grant-dependent 403/404 that would leak which validation rule fired. The
// fingerprint is a pure function of the presented cursor and the public query
// parameters (no secret input), so pre-gate validation discloses nothing.
// ListCells re-validates identically as defense in depth.
func ValidateCellCursor(raw, applicationSlug string, filter CellFilter) error {
	if raw == "" {
		return nil
	}
	decoded, err := decodeCursor(raw)
	if err != nil {
		return err
	}
	if decoded.Fingerprint != queryFingerprint(applicationSlug, filter) {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("cursor does not match this query (application/filter fingerprint mismatch)"))
	}
	return nil
}

// compareCell orders two cells by (namespace, key, locale) ascending ASCII.
func compareCell(a, b Cell) int {
	if c := strings.Compare(a.NamespaceSlug, b.NamespaceSlug); c != 0 {
		return c
	}
	if c := strings.Compare(a.Key, b.Key); c != 0 {
		return c
	}
	return strings.Compare(a.Locale, b.Locale)
}

// cellAfterCursor reports whether cell sorts strictly after the cursor
// position (the keyset predicate).
func cellAfterCursor(cell Cell, cursor cellCursor) bool {
	return compareCell(cell, Cell{NamespaceSlug: cursor.Namespace, Key: cursor.Key, Locale: cursor.Locale}) > 0
}

// ListCells runs the structured search (DOM-012) under content.read
// authorization. When the filter names a namespace, authorization is checked
// at that namespace scope; otherwise it is checked at whole-environment scope
// (fail-closed: a namespace-scoped grant never satisfies a whole-environment
// requirement, AUTH-009). A filter naming a nonexistent environment, namespace,
// or locale returns that target's 404 sentinel (uniform, coherence-M2). The
// cursor is bound to the (application, filter) query that produced it; a cursor
// presented against a different query is a 400 (ux-m6).
func (s *Service) ListCells(ctx context.Context, actor Actor, applicationSlug string, filter CellFilter, cursor string, limit int) (CellPage, error) {
	if err := actor.Validate(); err != nil {
		return CellPage{}, err
	}
	if err := domain.ValidateSlug(filter.EnvironmentSlug); err != nil {
		return CellPage{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if filter.NamespaceSlug != "" {
		if err := domain.ValidateSlug(filter.NamespaceSlug); err != nil {
			return CellPage{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
		}
	}
	if filter.Locale != "" {
		if err := domain.ValidateLocale(filter.Locale); err != nil {
			return CellPage{}, newError(400, CodeInvalidArgument, fmt.Errorf("locale: %w", err))
		}
	}
	if filter.KeyExact != "" && filter.KeyPrefix != "" {
		return CellPage{}, newError(400, CodeInvalidArgument, fmt.Errorf("keyExact and keyPrefix are mutually exclusive"))
	}
	if filter.KeyExact != "" {
		if err := domain.ValidateTranslationKey(filter.KeyExact); err != nil {
			return CellPage{}, newError(400, CodeInvalidTranslationKey, fmt.Errorf("keyExact: %w", err))
		}
	}
	if filter.KeyPrefix != "" {
		// Round-1 ux-m7: report the offending prefix and the grammar so the
		// client can correct it, instead of a bare "invalid prefix". The
		// grammar is domain.ValidateTranslationKeyPrefix (moved from this
		// package's private pattern in P2-009 so the HTTP layer validates
		// the same grammar grant-independently).
		if err := domain.ValidateTranslationKeyPrefix(filter.KeyPrefix); err != nil {
			return CellPage{}, newError(400, CodeInvalidArgument, fmt.Errorf("keyPrefix: %w", err))
		}
	}
	if !filter.State.valid() {
		return CellPage{}, newError(400, CodeInvalidArgument, fmt.Errorf("state %q is not a valid cell state", filter.State))
	}
	switch {
	case limit == 0:
		limit = DefaultCellPageSize
	case limit < 0 || limit > MaxCellPageSize:
		return CellPage{}, newError(400, CodeInvalidArgument, fmt.Errorf("limit %d outside 0..%d", limit, MaxCellPageSize))
	}
	// Round-1 ux-m6/quality-m4: a cursor is bound to the exact (application,
	// filter) query that produced it. Recompute the fingerprint and reject a
	// cursor presented against a different query rather than paginating the
	// wrong result set from a meaningless position.
	//
	// P2-009 round-1 F2: the check lives in the exported ValidateCellCursor so
	// the HTTP layer can validate the cursor grant-independently BEFORE the
	// authorization gate (a malformed or query-mismatched cursor is a 400 for
	// every caller, never a grant-dependent 403/404); ListCells re-validates
	// identically here as defense in depth. The fingerprint is also recomputed
	// here for encoding the next page's cursor.
	fingerprint := queryFingerprint(applicationSlug, filter)
	var position *cellCursor
	if cursor != "" {
		if err := ValidateCellCursor(cursor, applicationSlug, filter); err != nil {
			return CellPage{}, err
		}
		decoded, err := decodeCursor(cursor)
		if err != nil {
			return CellPage{}, err // unreachable: ValidateCellCursor decoded it
		}
		position = &decoded
	}

	application, err := s.resolveApplication(ctx, applicationSlug)
	if err != nil {
		return CellPage{}, err
	}
	// Fail-closed scope: a namespace filter authorizes at that namespace; a
	// whole-environment search authorizes at whole-environment scope.
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, filter.EnvironmentSlug, filter.NamespaceSlug); err != nil {
		return CellPage{}, err
	}

	// Filter-target existence classification (round-1 coherence-M2): a filter
	// naming a nonexistent environment, namespace, or locale is a 404 with that
	// target's own sentinel — uniform across all three and consistent with the
	// GetKey/GetValue read paths — checked in the domain's deterministic
	// environment → namespace → locale order (the env/ns/key/locale addressing
	// path). (Previously environment→404 via the store but namespace/locale→
	// empty page, which was inconsistent.)
	if _, err := s.environments.Get(ctx, application.ID, filter.EnvironmentSlug); err != nil {
		status, code, _ := classifyDomainError(err)
		return CellPage{}, newError(status, code, err)
	}

	// Structure reads (read-through on the pool): the ordered locale list and
	// the namespace set define the grid dimensions. See the package doc for the
	// snapshot split between these structure reads and the content snapshot.
	namespaceSlugs, err := s.namespaces.NamespaceSlugs(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return CellPage{}, newError(status, code, err)
	}
	var selectedNamespaces []string
	if filter.NamespaceSlug != "" {
		if !namespaceSlugs.Contains(filter.NamespaceSlug) {
			return CellPage{}, newError(404, CodeNamespaceNotFound, fmt.Errorf("namespace %q", filter.NamespaceSlug))
		}
		selectedNamespaces = []string{filter.NamespaceSlug}
	} else {
		selectedNamespaces = namespaceSlugs.Slugs()
	}

	orderedLocales, err := s.languages.OrderedLocales(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return CellPage{}, newError(status, code, err)
	}
	var locales []string
	if filter.Locale != "" {
		if _, ok := orderedLocales.Position(filter.Locale); !ok {
			return CellPage{}, newError(404, CodeLanguageNotFound, fmt.Errorf("locale %q is not an application locale", filter.Locale))
		}
		locales = []string{filter.Locale}
	} else {
		locales = orderedLocales.Locales()
	}

	// Content reads inside one repeatable-read snapshot so the page's
	// missing/empty determination rests on a single consistent content state.
	cells, err := s.readCells(ctx, application.ID, filter, selectedNamespaces, locales)
	if err != nil {
		return CellPage{}, err
	}

	// Deterministic total ordering, computed in Go (backend-collation
	// independent).
	sortCells(cells)

	// Keyset pagination: drop every cell at or before the cursor position.
	// Round-1 F5/perf-m2: binary search over the sorted slice instead of a
	// linear scan, so locating the cursor position is O(log n) not O(n).
	if position != nil {
		start := sort.Search(len(cells), func(i int) bool { return cellAfterCursor(cells[i], *position) })
		cells = cells[start:]
	}
	// Round-1 ux-m1: always return a non-nil slice so an empty page encodes as
	// [] rather than null, consistently across every return path.
	if cells == nil {
		cells = []Cell{}
	}
	if len(cells) > limit {
		page := cells[:limit]
		next, err := encodeCursor(cellCursor{
			Namespace:   page[len(page)-1].NamespaceSlug,
			Key:         page[len(page)-1].Key,
			Locale:      page[len(page)-1].Locale,
			Fingerprint: fingerprint,
		})
		if err != nil {
			return CellPage{}, newError(500, CodeInternalError, err)
		}
		return CellPage{Cells: page, NextCursor: next}, nil
	}
	return CellPage{Cells: cells}, nil
}

// readCells builds the filtered cell set for one environment inside a single
// read-only snapshot transaction begun at sql.LevelRepeatableRead (round-1
// F3). The explicit isolation level is load-bearing on PostgreSQL, where a
// plain ReadOnly transaction defaults to READ COMMITTED and each statement
// would see a fresh snapshot. On SQLite the modernc.org/sqlite driver ignores
// TxOptions.Isolation (its newTx reads only opts.ReadOnly), so the level is a
// no-op there and the single snapshot is provided by the WAL journal mode the
// adapter enforces — the level is kept for PostgreSQL correctness and is
// harmless on SQLite (round-2 coherence/perf minor: an earlier comment
// overstated RepeatableRead as the snapshot mechanism on both backends).
// It composes the P2-006 ListKeys/ListValues primitives per selected namespace
// (respecting the domain package's translation-table ownership boundary — this
// package adds no SQL against the translation tables) and synthesizes missing
// cells across the supplied locales.
func (s *Service) readCells(ctx context.Context, applicationID string, filter CellFilter, namespaces, locales []string) ([]Cell, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("begin read snapshot: %w", err))
	}
	defer func() { _ = tx.Rollback() }()
	store := s.storeOn(tx)

	var cells []Cell
	for _, namespace := range namespaces {
		keys, err := store.ListKeys(ctx, applicationID, filter.EnvironmentSlug, namespace)
		if err != nil {
			status, code, _ := classifyDomainError(err)
			return nil, newError(status, code, err)
		}
		values, err := store.ListValues(ctx, applicationID, filter.EnvironmentSlug, namespace)
		if err != nil {
			status, code, _ := classifyDomainError(err)
			return nil, newError(status, code, err)
		}
		// Index the present values by (key, locale) for O(1) cell lookup.
		present := make(map[[2]string]domain.TranslationValue, len(values))
		for _, value := range values {
			present[[2]string{value.Key, value.Locale}] = value
		}
		for _, key := range keys {
			if !keyMatchesFilter(key.Key, filter) {
				continue
			}
			for _, locale := range locales {
				cell := Cell{NamespaceSlug: namespace, Key: key.Key, Locale: locale}
				if value, ok := present[[2]string{key.Key, locale}]; ok {
					cell.Present = true
					cell.Value = value.Value
					cell.Version = value.Version
				}
				if !cellMatchesState(cell, filter.State) {
					continue
				}
				cells = append(cells, cell)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("commit read snapshot: %w", err))
	}
	return cells, nil
}

// keyMatchesFilter applies the exact-key and key-prefix predicates.
func keyMatchesFilter(key string, filter CellFilter) bool {
	if filter.KeyExact != "" && key != filter.KeyExact {
		return false
	}
	if filter.KeyPrefix != "" && !strings.HasPrefix(key, filter.KeyPrefix) {
		return false
	}
	return true
}

// cellMatchesState applies the missing/empty state predicate (DOM-009).
func cellMatchesState(cell Cell, state CellState) bool {
	switch state {
	case CellStateAll:
		return true
	case CellStateMissing:
		return !cell.Present
	case CellStateEmpty:
		return cell.Present && cell.Value == ""
	case CellStateNonEmpty:
		return cell.Present && cell.Value != ""
	default:
		return false
	}
}

// sortCells orders the cell set by (namespace, key, locale) ascending ASCII.
func sortCells(cells []Cell) {
	sort.Slice(cells, func(i, j int) bool { return compareCell(cells[i], cells[j]) < 0 })
}
