package domain

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
)

// This file implements the language and source-locale primitives of
// implementation plan P1-007 (requirements DOM-004, DOM-011, TR-002),
// consuming the P1-006 shared pure descriptors and implementing the P1-006
// LanguagePort consumer declaration over the application_languages table
// created by production migration 0004.
//
// Languages belong to the application and form its ordered locale list with
// a default source locale (DOM-004). Only application-owned language rows are
// persisted. There are deliberately NO environment_languages rows, no
// physical missing-value shell rows, and no empty-shell key rows: language
// availability in an environment is the virtual projection synthesized at
// read time from the application-owned rows, so language addition changes
// subsequent virtual-only projections without environment-shell writes.
//
// The predefined language catalog (ADR-0008) is the normative versioned
// document docs/contract/language-catalog-v1.json mapped to Google Translate
// codes. The domain package stays standard-library only (ADR-0002), so the
// composition root loads the catalog bytes and passes them to
// ParseLanguageCatalog; the parsed catalog is constructor-injected into
// LanguageStore exactly like the clock and ID generator. Custom languages are
// allowed but always carry a null Google mapping, autoTranslationSupported
// false, and a visible warning (DOM-004, ADR-0007); a custom tag exactly
// equal to a catalog locale is rejected with ErrLocaleUseCatalogEntry, and a
// non-custom tag absent from the catalog is rejected with
// ErrLanguageNotInCatalog. Mappings are never derived by stripping region,
// script, or private-use subtags.
//
// Structure-revision effects (DOM-011): every ordered-locale-list change
// (add, remove, reorder) increments the application structure revision
// atomically with the row change and changes the export-structure hash of
// every export whose declared locale list changed, because the published
// canonical.ExportStructureHash input is exactly the ordered locale list
// plus the namespace set; a default-source-only change increments the
// structure revision without changing that hash, because the default source
// is not part of the hash input. The store itself never computes export
// hashes — export time belongs to P3-001 — and the domain package stays
// standard-library only (ADR-0002); the hash-semantics goldens live in the
// package tests, which exercise the published canonical algorithm over the
// OrderedLocales descriptor this store returns.
//
// Concurrency discipline (review round 1, F1): every mutator's FIRST
// statement inside its transaction is lockApplicationRevisionRowTx, which takes the
// application_revisions row lock before any language-row read. Concurrent
// mutators on one application therefore serialize on both backends
// (PostgreSQL row lock; SQLite WAL write lock) and always observe the latest
// committed state — no stale-read interleaving, no double default source, no
// double delete, no position gaps. The structure revision increments only on
// the actual-change path, as the last statement; no-op reorders and
// same-source reassignments increment nothing. languages_concurrency_test.go
// proves the discipline with barrier-synchronized goroutine pairs on both
// backends.
//
// The store performs no authorization decision and exposes no public
// endpoint: language administration enforcement belongs to P2-001/P2-014.
// Remove is the basic application-owned row removal with the source-language
// protection check (the default source must be reassigned first);
// confirmed cascading removal — impact counts, explicit confirmation,
// cascade across environments, audit event — belongs to P1-010/DOM-010 with
// integrated acceptance in P7-006, and no translation-value cascade is
// implemented here (P2-006 scope).

// Language catalog contract constants (ADR-0008,
// docs/contract/schemas/language-catalog-v1.schema.json).
const (
	// LanguageCatalogSchemaVersion is the only catalog schema version v1
	// accepts.
	LanguageCatalogSchemaVersion = 1
	// LanguageCatalogKind is the normative catalog document kind.
	LanguageCatalogKind = "language-catalog"
	// MaxGoogleTranslateCodeBytes bounds one Google Translate code, matching
	// the contract schema maxLength of 95.
	MaxGoogleTranslateCodeBytes = 95
)

// catalogVersionPattern is the contract schema pattern for catalogVersion
// (a calendar date, YYYY-MM-DD).
var catalogVersionPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// CatalogEntry is one predefined language catalog entry (ADR-0008): the
// stable application locale identifier, its catalog display name, and the
// Google Translate code sent to the provider. The two identifiers may differ
// for an explicit alias, such as application locale nb mapping to Google no.
type CatalogEntry struct {
	Locale              string
	DisplayName         string
	GoogleTranslateCode string
}

// LanguageCatalog is the parsed and validated predefined language catalog
// (ADR-0008). It is an immutable value after construction: ParseLanguageCatalog
// validates the complete document, and the accessors return copies.
type LanguageCatalog struct {
	catalogVersion string
	provider       string
	model          string
	source         string
	entries        []CatalogEntry
	byLocale       map[string]int
}

// catalogDocument is the wire shape of the normative catalog JSON document.
// Decoding is strict: unknown fields are rejected so the entry shape stays
// exactly locale/displayName/googleTranslateCode (ADR-0008).
type catalogDocument struct {
	SchemaVersion  int                    `json:"schemaVersion"`
	Kind           string                 `json:"kind"`
	CatalogVersion string                 `json:"catalogVersion"`
	Provider       string                 `json:"provider"`
	Model          string                 `json:"model"`
	Source         string                 `json:"source"`
	Languages      []catalogEntryDocument `json:"languages"`
}

// catalogEntryDocument is the wire shape of one catalog entry.
type catalogEntryDocument struct {
	Locale              string `json:"locale"`
	DisplayName         string `json:"displayName"`
	GoogleTranslateCode string `json:"googleTranslateCode"`
}

// ParseLanguageCatalog parses and validates the normative predefined language
// catalog document (ADR-0008). It rejects: unsupported schema versions or
// document kinds, unknown fields, a malformed catalog version, empty
// provider/model/source, an empty language list, locale tags outside the
// ADR-0007 grammar, invalid display names, empty or over-long Google codes,
// and duplicate locales. A parse failure is a deployment/contract error (the
// catalog is a static versioned artifact, not user input), so the returned
// errors are plain descriptive errors rather than domain sentinels.
func ParseLanguageCatalog(data []byte) (*LanguageCatalog, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var document catalogDocument
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("domain: parse language catalog: %w", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return nil, fmt.Errorf("domain: parse language catalog: %w", err)
	}
	if document.SchemaVersion != LanguageCatalogSchemaVersion {
		return nil, fmt.Errorf("domain: language catalog schemaVersion = %d, want %d", document.SchemaVersion, LanguageCatalogSchemaVersion)
	}
	if document.Kind != LanguageCatalogKind {
		return nil, fmt.Errorf("domain: language catalog kind = %q, want %q", document.Kind, LanguageCatalogKind)
	}
	if !catalogVersionPattern.MatchString(document.CatalogVersion) {
		return nil, fmt.Errorf("domain: language catalog catalogVersion = %q, want YYYY-MM-DD", document.CatalogVersion)
	}
	// The provider and model are schema consts (review round 1, minor): the
	// v1 catalog is Google NMT only. Checks run in a fixed order so the
	// reported error is deterministic when several fields are invalid.
	if document.Provider != "google" {
		return nil, fmt.Errorf("domain: language catalog provider = %q, want %q", document.Provider, "google")
	}
	if document.Model != "nmt" {
		return nil, fmt.Errorf("domain: language catalog model = %q, want %q", document.Model, "nmt")
	}
	if strings.TrimSpace(document.Source) == "" {
		return nil, errors.New("domain: language catalog source must not be empty")
	}
	if len(document.Languages) == 0 {
		return nil, errors.New("domain: language catalog must contain at least one language")
	}
	catalog := &LanguageCatalog{
		catalogVersion: document.CatalogVersion,
		provider:       document.Provider,
		model:          document.Model,
		source:         document.Source,
		byLocale:       make(map[string]int, len(document.Languages)),
	}
	for index, entry := range document.Languages {
		if err := ValidateLocale(entry.Locale); err != nil {
			return nil, fmt.Errorf("domain: language catalog entry %d: %w", index, err)
		}
		if err := ValidateDisplayName(entry.DisplayName); err != nil {
			return nil, fmt.Errorf("domain: language catalog entry %d (%q): %w", index, entry.Locale, err)
		}
		if entry.GoogleTranslateCode == "" {
			return nil, fmt.Errorf("domain: language catalog entry %d (%q): googleTranslateCode must not be empty", index, entry.Locale)
		}
		if len(entry.GoogleTranslateCode) > MaxGoogleTranslateCodeBytes {
			return nil, fmt.Errorf("domain: language catalog entry %d (%q): googleTranslateCode length %d exceeds %d bytes",
				index, entry.Locale, len(entry.GoogleTranslateCode), MaxGoogleTranslateCodeBytes)
		}
		if strings.TrimSpace(entry.GoogleTranslateCode) != entry.GoogleTranslateCode {
			return nil, fmt.Errorf("domain: language catalog entry %d (%q): googleTranslateCode has leading or trailing whitespace", index, entry.Locale)
		}
		if _, duplicate := catalog.byLocale[entry.Locale]; duplicate {
			return nil, fmt.Errorf("domain: language catalog duplicate locale %q", entry.Locale)
		}
		catalog.byLocale[entry.Locale] = len(catalog.entries)
		catalog.entries = append(catalog.entries, CatalogEntry{
			Locale:              entry.Locale,
			DisplayName:         entry.DisplayName,
			GoogleTranslateCode: entry.GoogleTranslateCode,
		})
	}
	return catalog, nil
}

// ensureJSONEOF rejects trailing non-whitespace data after the first JSON
// value, so a catalog document is exactly one JSON value.
func ensureJSONEOF(decoder *json.Decoder) error {
	var trailing any
	err := decoder.Decode(&trailing)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("trailing data after catalog document: %w", err)
	}
	return errors.New("trailing data after catalog document")
}

// Version returns the catalog version (for example "2026-12-21").
func (c *LanguageCatalog) Version() string { return c.catalogVersion }

// Provider returns the catalog's provider identity (for example "google").
func (c *LanguageCatalog) Provider() string { return c.provider }

// Model returns the catalog's provider model identity (for example "nmt").
func (c *LanguageCatalog) Model() string { return c.model }

// Source returns the catalog's published source URL.
func (c *LanguageCatalog) Source() string { return c.source }

// Len returns the number of catalog entries.
func (c *LanguageCatalog) Len() int { return len(c.entries) }

// Entries returns the catalog entries in catalog order. The returned slice is
// a copy.
func (c *LanguageCatalog) Entries() []CatalogEntry {
	return append([]CatalogEntry(nil), c.entries...)
}

// Lookup returns the catalog entry for this exact locale tag. Lookup is
// exact: no mapping is ever derived by stripping region, script, or
// private-use subtags (ADR-0007, ADR-0008).
func (c *LanguageCatalog) Lookup(locale string) (CatalogEntry, bool) {
	index, ok := c.byLocale[locale]
	if !ok {
		return CatalogEntry{}, false
	}
	return c.entries[index], true
}

// LanguageResolution is the catalog resolution of one requested language
// addition (DOM-004, ADR-0007, ADR-0008): whether the language is custom, the
// immutable catalog-versioned mapping snapshot persisted with the row, the
// auto-translation eligibility, and the visible warning for unmapped
// languages.
type LanguageResolution struct {
	Locale                   string
	Custom                   bool
	CatalogVersion           string
	GoogleTranslateCode      string
	AutoTranslationSupported bool
	Warning                  string
}

// Resolve resolves one requested language addition against the catalog. The
// locale must satisfy the ADR-0007 grammar (ErrInvalidLocale). A custom tag
// exactly equal to a catalog locale is rejected with
// ErrLocaleUseCatalogEntry; a non-custom tag absent from the catalog is
// rejected with ErrLanguageNotInCatalog. Any other custom tag resolves with a
// null mapping, auto-translation unsupported, and a visible warning; a
// catalog tag resolves with the entry's immutable mapping snapshot. Resolve
// is a pure function: no database row is read or written.
func (c *LanguageCatalog) Resolve(locale string, custom bool) (LanguageResolution, error) {
	if err := ValidateLocale(locale); err != nil {
		return LanguageResolution{}, err
	}
	entry, inCatalog := c.Lookup(locale)
	if custom {
		if inCatalog {
			return LanguageResolution{}, fmt.Errorf("%w: %q", ErrLocaleUseCatalogEntry, locale)
		}
		return LanguageResolution{
			Locale:                   locale,
			Custom:                   true,
			AutoTranslationSupported: false,
			Warning:                  CustomLanguageWarning(locale),
		}, nil
	}
	if !inCatalog {
		return LanguageResolution{}, fmt.Errorf("%w: %q", ErrLanguageNotInCatalog, locale)
	}
	return LanguageResolution{
		Locale:                   locale,
		Custom:                   false,
		CatalogVersion:           c.catalogVersion,
		GoogleTranslateCode:      entry.GoogleTranslateCode,
		AutoTranslationSupported: true,
	}, nil
}

// CustomLanguageWarning returns the visible warning text for an unmapped
// custom locale (DOM-004: mark custom or otherwise unmapped languages as
// unsupported for auto-translation and show a warning). The text is
// deterministic for a given locale so API responses and logs are stable.
func CustomLanguageWarning(locale string) string {
	return fmt.Sprintf("locale %q is a custom language with no Google Translate mapping; auto-translation is unsupported and values must be translated manually", locale)
}

// Language is one application_languages row: the owning application, the
// immutable locale identity, the explicit order position, the default-source
// marker, and the immutable catalog-versioned mapping snapshot captured at
// add time (DOM-004, ADR-0008 point 6).
//
// The production schema (migration 0004, the sole schema source per ADR-0019)
// carries no per-application language display-name column: predefined display
// names resolve from the catalog entry, and custom display-name persistence
// is a later schema/API concern outside P1-007. catalog_entry stores the
// catalog version the row was added from (NULL for custom languages) and
// google_translate_code stores the mapped code snapshot (NULL for unmapped
// custom languages), so existing applications retain their mapping snapshot
// across catalog rebases.
type Language struct {
	ApplicationID       string
	Locale              string
	Position            int
	IsDefaultSource     bool
	Custom              bool
	CatalogVersion      string
	GoogleTranslateCode string
	CreatedAt           time.Time
}

// AutoTranslationSupported reports whether the language has a Google
// Translate mapping and is therefore eligible in principle for
// auto-translation (DOM-004, TR-002), subject to the later provider and
// authorization rules.
func (l Language) AutoTranslationSupported() bool {
	return !l.Custom && l.GoogleTranslateCode != ""
}

// Warning returns the visible warning text for an unmapped language, or ""
// for mapped catalog languages (DOM-004).
func (l Language) Warning() string {
	if l.AutoTranslationSupported() {
		return ""
	}
	return CustomLanguageWarning(l.Locale)
}

// LanguageStore is the application-owned language repository over the
// application_languages table. It implements the P1-006 LanguagePort consumer
// declaration. The zero value is not usable; construct one with
// NewLanguageStore.
//
// The store performs no authorization decision: language administration
// enforcement belongs to P2-001/P2-014, and this store is an internal
// primitive with no public endpoint.
type LanguageStore struct {
	db      DBTX
	rebind  Rebinder
	catalog *LanguageCatalog
	now     func() time.Time
	hooks   TxHooks
}

// Compile-time proof that LanguageStore satisfies the P1-006 LanguagePort
// consumer declaration.
var _ LanguagePort = (*LanguageStore)(nil)

// NewLanguageStore builds the repository over db for the backend placeholder
// style described by rebind. catalog is the parsed predefined language
// catalog (ADR-0008) used to resolve additions; it is constructor-injected
// like every other dependency. db may be a *sql.DB, *contract.Handle, or
// *sql.Tx; atomic operations use the ambient-transaction pattern described in
// the package documentation. It panics on nil required dependencies, which
// are programmer errors.
func NewLanguageStore(db DBTX, rebind Rebinder, catalog *LanguageCatalog, options ...StoreOption) *LanguageStore {
	if db == nil {
		panic("domain: NewLanguageStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewLanguageStore requires a rebinder")
	}
	if catalog == nil {
		panic("domain: NewLanguageStore requires a language catalog")
	}
	cfg := newStoreConfig(options)
	return &LanguageStore{db: db, rebind: rebind, catalog: catalog, now: cfg.now, hooks: cfg.hooks}
}

// OrderedLocales implements the P1-006 LanguagePort: it returns the
// application's ordered locale list with its default source locale as the
// shared pure descriptor. An unknown application returns
// ErrApplicationNotFound; an application with zero language rows returns
// ErrNoLanguages (DOM-003 requires at least one language, so the descriptor
// cannot be built). Persisted state that violates the descriptor invariants
// (for example not exactly one default source) is reported as a storage
// integrity failure, not a domain rule violation.
func (s *LanguageStore) OrderedLocales(ctx context.Context, applicationID string) (OrderedLocales, error) {
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return OrderedLocales{}, err
	}
	return s.orderedLocalesForExistingApplication(ctx, applicationID)
}

// orderedLocalesForExistingApplication is the internal read path
// StructureProjector uses after the environment-port read has verified
// application existence: it skips the redundant requireApplication
// round-trip so one integrated projection performs one existence check
// instead of three (P1-009 review round 1, F2). It is deliberately NOT part
// of the LanguagePort declaration — foreign port implementations simply do
// not satisfy the projector's internal assertion and fall back to the public
// OrderedLocales method, which re-checks existence harmlessly. An application
// with zero language rows returns ErrNoLanguages (DOM-003 requires at least
// one language, so the descriptor cannot be built). Persisted state that
// violates the descriptor invariants (for example not exactly one default
// source) is reported as a storage integrity failure, not a domain rule
// violation.
func (s *LanguageStore) orderedLocalesForExistingApplication(ctx context.Context, applicationID string) (OrderedLocales, error) {
	return orderedLocalesForExistingApplicationOn(ctx, s.db, s.rebind, applicationID)
}

// OrderedLocalesOn reads the application's ordered locale list (DOM-004
// display/export order) on any DBTX — a pool handle or a caller's ambient
// transaction — in ONE query, with no application-existence re-check, so one
// read can share a single snapshot with other reads. The P3-001 export
// snapshot uses it to read the locale list inside the same repeatable-read
// transaction as the structure revision, content revision, and content rows,
// which a pool-bound store cannot do. The read path never consults the
// ADR-0008 catalog (only Add resolves catalog entries), so the helper
// deliberately needs no catalog-bound LanguageStore; the SQL stays in this
// owning file (the P1-006 table-ownership boundary asserted by
// TestNoAggregateOrchestration).
//
// Skip-check contract (P3-001 round-1 MAJOR-2): the caller MUST have proven
// application existence on the same handle — the export proves it through the
// application_revisions read earlier in the same transaction, so re-proving
// it here would be a pure-waste round trip (the same existing-application
// pattern as orderedLocalesForExistingApplication). A missing application
// reads as ErrNoLanguages rather than ErrApplicationNotFound; callers that
// have not proven existence should use LanguageStore.OrderedLocales. An
// application with zero language rows returns ErrNoLanguages; persisted state
// that violates the descriptor invariants is reported as a storage integrity
// failure, exactly like OrderedLocales.
func OrderedLocalesOn(ctx context.Context, db DBTX, rebind Rebinder, applicationID string) (OrderedLocales, error) {
	return orderedLocalesForExistingApplicationOn(ctx, db, rebind, applicationID)
}

// orderedLocalesForExistingApplicationOn is the package-level form of
// orderedLocalesForExistingApplication: the caller has already verified
// application existence on the same handle.
func orderedLocalesForExistingApplicationOn(ctx context.Context, db DBTX, rebind Rebinder, applicationID string) (OrderedLocales, error) {
	languages, err := readLanguagesOn(ctx, db, rebind, applicationID)
	if err != nil {
		return OrderedLocales{}, err
	}
	return orderedLocalesFromRows(applicationID, languages)
}

// orderedLocalesFromRows builds the ordered-locales descriptor from language
// rows read in ascending position order, enforcing the DOM-003 invariants (at
// least one locale, exactly one default source).
func orderedLocalesFromRows(applicationID string, languages []Language) (OrderedLocales, error) {
	if len(languages) == 0 {
		return OrderedLocales{}, fmt.Errorf("%w: application %q", ErrNoLanguages, applicationID)
	}
	locales := make([]string, 0, len(languages))
	defaultSource := ""
	defaultCount := 0
	for _, language := range languages {
		locales = append(locales, language.Locale)
		if language.IsDefaultSource {
			defaultSource = language.Locale
			defaultCount++
		}
	}
	if defaultCount != 1 {
		return OrderedLocales{}, storageError("read ordered locales",
			fmt.Errorf("application %q has %d default source rows, want exactly 1", applicationID, defaultCount))
	}
	descriptor, err := NewOrderedLocales(locales, defaultSource)
	if err != nil {
		// Rows were validated at Add time, so a construction failure here
		// means corrupted storage rather than a domain rule violation.
		return OrderedLocales{}, storageError("read ordered locales", err)
	}
	return descriptor, nil
}

// ListForApplication returns every application-owned language row ordered by
// ascending position (the application's display/export order). An unknown
// application returns ErrApplicationNotFound; an application with no
// languages returns an empty list.
func (s *LanguageStore) ListForApplication(ctx context.Context, applicationID string) ([]Language, error) {
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return nil, err
	}
	return s.readLanguages(ctx, s.db, applicationID)
}

// DefaultSourceLocalesForApplications returns each listed application's
// default source locale in one set-based read, keyed by application ID (P2-014
// round-1 MAJOR-4: collapses the per-application OrderedLocales round-trips of
// the cross-application listing). It reads only the columns needed to identify
// the default source and applies the same DOM-003 invariant as
// orderedLocalesForExistingApplication: an application with zero language rows
// returns ErrNoLanguages, and a default-source count other than exactly one is
// a storage integrity failure — the whole read fails rather than emitting a
// false empty source locale (round-1 UX m5). DOM-003 is enforced at
// application creation (internal/applications requires at least one language),
// so either case means corrupted storage, not a valid state. Callers pass
// known-existing application IDs, so the requireApplication existence check
// the single-application path performs is not repeated here. An empty input
// returns an empty map and reads nothing.
func (s *LanguageStore) DefaultSourceLocalesForApplications(ctx context.Context, applicationIDs []string) (map[string]string, error) {
	result := make(map[string]string, len(applicationIDs))
	for _, chunk := range chunkSlice(applicationIDs, bulkReadChunk) {
		var query strings.Builder
		query.WriteString("SELECT application_id, locale, is_default_source FROM application_languages WHERE application_id IN (")
		args := make([]any, 0, len(chunk))
		for index, id := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("?")
			args = append(args, id)
		}
		query.WriteString(")")
		rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(query.String()), args...)
		if err != nil {
			return nil, storageError("read default source locales batch", err)
		}
		// Accumulate per-application row and default-source counts so the
		// exactly-one-default invariant is enforced across the whole chunk
		// (each application ID appears in exactly one chunk).
		type accumulator struct {
			rowCount      int
			defaultCount  int
			defaultLocale string
		}
		acc := make(map[string]*accumulator)
		for rows.Next() {
			var (
				applicationID string
				locale        string
				defaultRaw    any
			)
			if err := rows.Scan(&applicationID, &locale, &defaultRaw); err != nil {
				_ = rows.Close()
				return nil, storageError("read default source locales batch", err)
			}
			isDefault, err := scanBoolColumn(defaultRaw)
			if err != nil {
				_ = rows.Close()
				return nil, storageError("read default source locales batch", err)
			}
			a := acc[applicationID]
			if a == nil {
				a = &accumulator{}
				acc[applicationID] = a
			}
			a.rowCount++
			if isDefault {
				a.defaultCount++
				a.defaultLocale = locale
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, storageError("read default source locales batch", err)
		}
		_ = rows.Close()
		for _, id := range chunk {
			a := acc[id]
			if a == nil || a.rowCount == 0 {
				return nil, fmt.Errorf("%w: application %q", ErrNoLanguages, id)
			}
			if a.defaultCount != 1 {
				return nil, storageError("read default source locales batch",
					fmt.Errorf("application %q has %d default source rows, want exactly 1", id, a.defaultCount))
			}
			result[id] = a.defaultLocale
		}
	}
	return result, nil
}

// Add inserts one application-owned language row at the end of the ordered
// locale list and increments the application structure revision in the same
// transaction (DOM-004, DOM-011). The locale must satisfy the ADR-0007
// grammar and is resolved against the catalog: a custom tag exactly equal to
// a catalog locale returns ErrLocaleUseCatalogEntry, a non-custom tag absent
// from the catalog returns ErrLanguageNotInCatalog, and any other custom tag
// is persisted with a null mapping snapshot and a visible warning. A duplicate
// locale returns ErrDuplicateLanguage and writes nothing, including no
// revision increment. An unknown application returns ErrApplicationNotFound.
//
// The first language added to an application becomes its default source
// (DOM-003 requires a default source locale); later additions append at the
// next position and leave the default source unchanged. Add creates no
// per-environment rows of any kind: the new language automatically exists in
// every current and future environment through the virtual projection, so
// language addition changes subsequent projections without environment-shell
// writes.
func (s *LanguageStore) Add(ctx context.Context, applicationID, locale string, custom bool) (Language, error) {
	resolution, err := s.catalog.Resolve(locale, custom)
	if err != nil {
		return Language{}, err
	}
	now := s.now()
	language := Language{
		ApplicationID:       applicationID,
		Locale:              locale,
		Custom:              resolution.Custom,
		CatalogVersion:      resolution.CatalogVersion,
		GoogleTranslateCode: resolution.GoogleTranslateCode,
		CreatedAt:           now,
	}
	err = storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1): concurrent
		// mutators serialize here on both backends, so the position read below
		// observes every previously committed row. The lock doubles as the
		// application-existence backstop (review F4).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		var (
			count  int
			maxPos sql.NullInt64
		)
		if err := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT COUNT(*), MAX(position) FROM application_languages WHERE application_id = ?"),
			applicationID).Scan(&count, &maxPos); err != nil {
			return err
		}
		position := 0
		if maxPos.Valid {
			position = int(maxPos.Int64) + 1
		}
		language.Position = position
		language.IsDefaultSource = count == 0
		var catalogEntry, googleCode any
		if !resolution.Custom {
			catalogEntry = resolution.CatalogVersion
			googleCode = resolution.GoogleTranslateCode
		}
		_, err = tx.ExecContext(txCtx, s.rebind.Rebind(
			"INSERT INTO application_languages (application_id, locale, position, is_default_source, catalog_entry, google_translate_code, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)"),
			applicationID, locale, position, language.IsDefaultSource, catalogEntry, googleCode,
			formatTimestamp(now))
		if isUniqueViolation(err) {
			// No pre-INSERT duplicate read (review F6): position allocation is
			// serialized by the revision-row lock taken above, so the
			// (application_id, locale) primary key is the only realistic unique
			// path (the same reasoning isUniqueViolation documents for the
			// other stores). The failed insert rolls back the lock write and
			// any increment with the rest of the transaction.
			return fmt.Errorf("%w: application %q locale %q", ErrDuplicateLanguage, applicationID, locale)
		}
		if err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, now)
	})
	if err != nil {
		return Language{}, markStorage("add language", err)
	}
	return language, nil
}

// Remove deletes one application-owned language row and increments the
// application structure revision in the same transaction (DOM-004, DOM-011).
// The default source locale is protected: removing it returns
// ErrSourceLanguageProtected until the default source is reassigned with
// SetDefaultSource (DOM-010 basic mechanic). Because the default source is
// always one of the listed locales, the last remaining language is
// necessarily the default source and is protected by the same rule, so an
// application can never be left without a language. A missing locale returns
// ErrLanguageNotFound and writes nothing, including no revision increment.
//
// This is the basic removal only: confirmed cascading deletion — impact
// counts, explicit confirmation, cascade across every environment, grant
// revocation, and the audit event — belongs to P1-010/DOM-010 with
// integrated acceptance in P7-006. No environment_languages rows exist to
// cascade into, and translation-value cascades belong to P2-006/P1-010.
// Remaining rows are renumbered to contiguous positions preserving their
// relative order.
func (s *LanguageStore) Remove(ctx context.Context, applicationID, locale string) error {
	if err := ValidateLocale(locale); err != nil {
		return err
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before any
		// language-row read, so a concurrent mutator's committed state is
		// always observed.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		var (
			position   int64
			defaultRaw any
		)
		err := tx.QueryRowContext(txCtx, s.rebind.Rebind(
			"SELECT position, is_default_source FROM application_languages WHERE application_id = ? AND locale = ?"),
			applicationID, locale).Scan(&position, &defaultRaw)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, applicationID, locale)
		}
		if err != nil {
			return err
		}
		isDefault, err := scanBoolColumn(defaultRaw)
		if err != nil {
			return err
		}
		if isDefault {
			return fmt.Errorf("%w: application %q locale %q", ErrSourceLanguageProtected, applicationID, locale)
		}
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM application_languages WHERE application_id = ? AND locale = ?"),
			applicationID, locale)
		if err != nil {
			return err
		}
		// Review F1: check RowsAffected so a concurrent deletion observed
		// under the lock can never be reported as a second successful remove.
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, applicationID, locale)
		}
		if err := s.closePositionGapTx(txCtx, tx, applicationID, int(position)); err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, s.now())
	})
	if err != nil {
		return markStorage("remove language", err)
	}
	return nil
}

// Reorder sets the explicit application locale order and increments the
// application structure revision in the same transaction (DOM-004, DOM-011).
// The supplied list must name every current locale exactly once — reorder
// changes order only, never membership: a duplicate returns
// ErrInvalidDescriptor, a locale outside the application returns
// ErrLanguageNotFound, and a list that omits a current locale returns
// ErrInvalidDescriptor. An identical order is an actual-change no-op and
// increments nothing. An unknown application returns ErrApplicationNotFound.
func (s *LanguageStore) Reorder(ctx context.Context, applicationID string, orderedLocales []string) error {
	for index, locale := range orderedLocales {
		if err := ValidateLocale(locale); err != nil {
			return fmt.Errorf("reorder locales[%d]: %w", index, err)
		}
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before any
		// language-row read.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		languages, err := s.readLanguages(txCtx, tx, applicationID)
		if err != nil {
			return err
		}
		current := make(map[string]int, len(languages))
		currentOrder := make([]string, 0, len(languages))
		for index, language := range languages {
			current[language.Locale] = index
			currentOrder = append(currentOrder, language.Locale)
		}
		if len(orderedLocales) != len(languages) {
			return fmt.Errorf("%w: reorder must name every current locale exactly once: application %q has %d languages, got %d",
				ErrInvalidDescriptor, applicationID, len(languages), len(orderedLocales))
		}
		seen := make(map[string]struct{}, len(orderedLocales))
		for _, locale := range orderedLocales {
			if _, duplicate := seen[locale]; duplicate {
				return fmt.Errorf("%w: reorder: duplicate locale %q", ErrInvalidDescriptor, locale)
			}
			seen[locale] = struct{}{}
			if _, ok := current[locale]; !ok {
				return fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, applicationID, locale)
			}
		}
		identical := true
		for index, locale := range orderedLocales {
			if currentOrder[index] != locale {
				identical = false
				break
			}
		}
		if identical {
			// Actual-change rule: an identical order changes nothing,
			// including the structure revision.
			return nil
		}
		if err := s.applyOrderTx(txCtx, tx, applicationID, orderedLocales); err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, s.now())
	})
	if err != nil {
		return markStorage("reorder languages", err)
	}
	return nil
}

// SetDefaultSource reassigns the application's default source locale and
// increments the application structure revision in the same transaction
// (DOM-004, DOM-011, TR-002). The locale must already be in the application's
// ordered list (ErrLanguageNotFound otherwise). Reassigning the current
// default source is an actual-change no-op and increments nothing.
// Default-source-only changes increment the structure revision WITHOUT
// changing the export-structure hash: the published
// canonical.ExportStructureHash input is exactly the ordered locale list
// plus the namespace set, which this operation does not modify. An unknown
// application returns ErrApplicationNotFound.
func (s *LanguageStore) SetDefaultSource(ctx context.Context, applicationID, locale string) error {
	if err := ValidateLocale(locale); err != nil {
		return err
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before any
		// language-row read: the existence and no-op checks below always
		// observe the latest committed state, so a concurrent Remove or
		// reassignment can never leave zero or two default sources.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		languages, err := s.readLanguages(txCtx, tx, applicationID)
		if err != nil {
			return err
		}
		targetFound := false
		targetIsDefault := false
		for _, language := range languages {
			if language.Locale == locale {
				targetFound = true
				targetIsDefault = language.IsDefaultSource
			}
		}
		if !targetFound {
			return fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, applicationID, locale)
		}
		if targetIsDefault {
			// Actual-change rule: reassigning the current default source
			// changes nothing, including the structure revision.
			return nil
		}
		// Review F5: one statement sets the target flag and clears every
		// other row atomically — PostgreSQL BOOLEAN and SQLite checked
		// INTEGER 0/1 both evaluate (locale = ?) to the column's type.
		if _, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"UPDATE application_languages SET is_default_source = (locale = ?) WHERE application_id = ?"),
			locale, applicationID); err != nil {
			return err
		}
		return s.advanceStructureRevisionTx(txCtx, tx, applicationID, s.now())
	})
	if err != nil {
		return markStorage("set default source", err)
	}
	return nil
}

// requireApplication returns ErrApplicationNotFound unless the application
// exists. It is used only by the read paths (OrderedLocales,
// ListForApplication), which take no revision-row lock and must distinguish
// an unknown application from an application with zero languages. The
// mutators do not call it: their first statement is lockApplicationRevisionRowTx, whose
// zero-rows-affected result is the transactional existence backstop (review
// F4), eliminating the pre-transaction round-trip and its TOCTOU window.
func (s *LanguageStore) requireApplication(ctx context.Context, applicationID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM applications WHERE id = ?"), applicationID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrApplicationNotFound
	}
	if err != nil {
		return storageError("check application exists", err)
	}
	return nil
}

// requireLanguageRow reports ErrLanguageNotFound unless the application-owned
// language with this locale exists in the application's ordered locale list.
// It is a package-level helper so the P2-006 translation store can classify a
// value write for an unknown locale precisely (values exist only for the
// application's languages, DOM-004) without running SQL against the
// application_languages table outside its owning file (the P1-006
// table-ownership boundary asserted by TestNoAggregateOrchestration). It runs
// on any DBTX — the store's pool for read paths or a caller's ambient
// transaction for mutators, where the revision-row lock already serializes
// concurrent structure mutators.
func requireLanguageRow(ctx context.Context, db DBTX, rebind Rebinder, applicationID, locale string) error {
	var one int
	err := db.QueryRowContext(ctx, rebind.Rebind(
		"SELECT 1 FROM application_languages WHERE application_id = ? AND locale = ?"), applicationID, locale).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, applicationID, locale)
	}
	if err != nil {
		return storageError("check language exists", err)
	}
	return nil
}

// requireLanguageRowsTx is the set-based form of requireLanguageRow (P2-006
// review round 2, F1): chunked SELECTs with an IN list validate every locale
// in one round trip per chunk instead of one query per locale, and the first
// missing locale in ascending order is classified with the same sentinel and
// message format as requireLanguageRow, so bulk callers keep the deterministic
// sentinel ordering the single-row path guarantees. The SQL against
// application_languages stays in this owning file, preserving the
// table-ownership boundary.
func requireLanguageRowsTx(ctx context.Context, db DBTX, rebind Rebinder, applicationID string, locales []string) error {
	if len(locales) == 0 {
		return nil
	}
	ordered := append([]string(nil), locales...)
	sort.Strings(ordered)
	present := make(map[string]struct{}, len(ordered))
	// Plain single-column IN lists at the shared set-based read bound: very
	// large IN lists can hit PostgreSQL's parser stack depth limit
	// (SQLSTATE 54001). bulkReadChunk is declared in translations.go with
	// the other set-based statement budgets (review round 3, m3).
	for _, chunk := range chunkSlice(ordered, bulkReadChunk) {
		var query strings.Builder
		query.WriteString("SELECT locale FROM application_languages WHERE application_id = ? AND locale IN (")
		args := make([]any, 0, 1+len(chunk))
		args = append(args, applicationID)
		for index, locale := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("?")
			args = append(args, locale)
		}
		query.WriteString(")")
		rows, err := db.QueryContext(ctx, rebind.Rebind(query.String()), args...)
		if err != nil {
			return storageError("check languages exist", err)
		}
		for rows.Next() {
			var locale string
			if err := rows.Scan(&locale); err != nil {
				_ = rows.Close()
				return storageError("check languages exist", err)
			}
			present[locale] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return storageError("check languages exist", err)
		}
		_ = rows.Close()
	}
	for _, locale := range ordered {
		if _, ok := present[locale]; !ok {
			return fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, applicationID, locale)
		}
	}
	return nil
}

// readLanguages reads the application's language rows ordered by ascending
// position from the given handle (the store's database or a caller's
// transaction).
func (s *LanguageStore) readLanguages(ctx context.Context, db DBTX, applicationID string) ([]Language, error) {
	return readLanguagesOn(ctx, db, s.rebind, applicationID)
}

// readLanguagesOn is the package-level form of readLanguages, running on any
// DBTX with an explicit rebinder so package-level readers (OrderedLocalesOn)
// share exactly one SQL text with the store methods.
func readLanguagesOn(ctx context.Context, db DBTX, rebind Rebinder, applicationID string) ([]Language, error) {
	rows, err := db.QueryContext(ctx, rebind.Rebind(
		"SELECT application_id, locale, position, is_default_source, catalog_entry, google_translate_code, created_at FROM application_languages WHERE application_id = ? ORDER BY position ASC"),
		applicationID)
	if err != nil {
		return nil, storageError("list languages for application", err)
	}
	defer func() { _ = rows.Close() }()
	var languages []Language
	for rows.Next() {
		language, err := scanLanguage(rows)
		if err != nil {
			return nil, storageError("list languages for application", err)
		}
		languages = append(languages, language)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list languages for application", err)
	}
	return languages, nil
}

// Language mutators take the application_revisions row lock as their
// FIRST in-transaction statement through the package-level
// lockApplicationRevisionRowTx (applications.go owns the application_revisions
// table and the canonical lock documentation).

// closePositionGapTx closes the gap left by deleting the row at
// removedPosition: every row above the gap shifts down by exactly one,
// preserving relative order and restoring the contiguous 0..n-1 invariant.
// It runs as two set-based statements (review F2) instead of per-row UPDATEs:
// phase 1 parks every row above the gap at a temporary negative position
// (an injective map into negative values, so the UNIQUE (application_id,
// position) constraint cannot collide mid-statement), and phase 2 shifts the
// parked rows down by one (sources are all negative, targets all
// non-negative and distinct, so no mid-statement collision is possible on
// either backend). When the removed row was last, both statements match zero
// rows and the positions are already contiguous.
func (s *LanguageStore) closePositionGapTx(ctx context.Context, tx DBTX, applicationID string, removedPosition int) error {
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE application_languages SET position = -(position + 1) WHERE application_id = ? AND position > ?"),
		applicationID, removedPosition); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE application_languages SET position = -position - 2 WHERE application_id = ? AND position < 0"),
		applicationID); err != nil {
		return err
	}
	return nil
}

// applyOrderTx rewrites positions so the rows follow the supplied order in
// two set-based statements (review F2) instead of 2N per-row UPDATEs: phase 1
// parks every row of the application at a temporary negative position, and
// phase 2 maps each locale to its final position with one CASE statement.
// After phase 1 every source position is negative while every target is a
// distinct non-negative index, so the UNIQUE (application_id, position)
// constraint cannot collide mid-statement on either backend. Every supplied
// locale must already exist; callers validate the permutation before invoking
// this helper. A row no WHEN clause matches would set position to NULL and
// fail the NOT NULL constraint, rolling back loudly instead of corrupting
// silently.
func (s *LanguageStore) applyOrderTx(ctx context.Context, tx DBTX, applicationID string, orderedLocales []string) error {
	if len(orderedLocales) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE application_languages SET position = -(position + 1) WHERE application_id = ?"),
		applicationID); err != nil {
		return err
	}
	var query strings.Builder
	query.WriteString("UPDATE application_languages SET position = CASE locale")
	args := make([]any, 0, 2*len(orderedLocales)+1)
	for index, locale := range orderedLocales {
		// CAST pins the parameter type: without it PostgreSQL infers the
		// THEN parameters as text and rejects the integer assignment
		// (SQLSTATE 42804). CAST(? AS INTEGER) is valid on both backends.
		query.WriteString(" WHEN ? THEN CAST(? AS INTEGER)")
		args = append(args, locale, index)
	}
	query.WriteString(" END WHERE application_id = ?")
	args = append(args, applicationID)
	if _, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...); err != nil {
		return err
	}
	return nil
}

// advanceStructureRevisionTx increments the application structure revision
// inside the caller's transaction (DOM-011: ordered-locale-list and
// default-source changes increment structureRevision, atomically with the row
// change so a committed change and its revision increment can never diverge).
// A missing revision row means the application does not exist, because the
// row is created atomically with its application (P1-006); this is the
// transactional backstop behind requireApplication.
func (s *LanguageStore) advanceStructureRevisionTx(ctx context.Context, tx DBTX, applicationID string, now time.Time) error {
	result, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE application_revisions SET structure_revision = structure_revision + 1, updated_at = ? WHERE application_id = ?"),
		formatTimestamp(now), applicationID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrApplicationNotFound
	}
	return nil
}

// scanLanguage reads one application_languages row from a single-row query or
// a rows iterator, normalizing the backend boolean and nullable-column
// representations (SQLite checked INTEGER 0/1 versus PostgreSQL BOOLEAN;
// NULL catalog_entry/google_translate_code for custom languages).
func scanLanguage(row interface{ Scan(...any) error }) (Language, error) {
	var (
		language     Language
		position     int64
		defaultRaw   any
		catalogEntry sql.NullString
		googleCode   sql.NullString
		createdAt    string
	)
	if err := row.Scan(&language.ApplicationID, &language.Locale, &position, &defaultRaw, &catalogEntry, &googleCode, &createdAt); err != nil {
		return Language{}, err
	}
	isDefault, err := scanBoolColumn(defaultRaw)
	if err != nil {
		return Language{}, err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return Language{}, fmt.Errorf("domain: parse created_at: %w", err)
	}
	language.Position = int(position)
	language.IsDefaultSource = isDefault
	language.Custom = !catalogEntry.Valid
	language.CatalogVersion = catalogEntry.String
	language.GoogleTranslateCode = googleCode.String
	language.CreatedAt = created
	return language, nil
}

// scanBoolColumn normalizes the backend boolean column representations:
// PostgreSQL BOOLEAN scans as bool, SQLite checked INTEGER 0/1 scans as
// int64 (the same convention the identity package uses for its boolean
// columns).
func scanBoolColumn(raw any) (bool, error) {
	switch value := raw.(type) {
	case bool:
		return value, nil
	case int64:
		return value != 0, nil
	default:
		return false, fmt.Errorf("domain: boolean column scanned as %T", raw)
	}
}
