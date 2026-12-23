package translations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
)

// P3-004 per-locale nested JSON convenience exports (API-007).
//
// The canonical export formats (P3-001/P3-002/P3-003) are lossless and
// round-trip-safe: every key carries every declared locale with explicit
// missing (null) versus present-empty ("") state and per-value revisions.
// This file adds the CONVENIENCE counterpart API-007 also requires: a
// per-locale nested JSON projection for runtime integration (i18next,
// react-intl, and similar loaders that fetch one JSON document per locale).
//
// Format contract (the ways this format deliberately differs from canonical):
//
//   - ONE locale per export. The locale is a path segment on the dedicated
//     routes (RouteLocaleExport, RouteNamespaceLocaleExport), never a query
//     parameter or Accept-header parameter, so the closed-query contract and
//     the canonical content negotiation are untouched.
//   - Nested structure. Dotted keys become nested objects: key "a.b.c" with
//     value "v" renders as {"a":{"b":{"c":"v"}}}. At the environment scope the
//     namespace slugs are the top-level objects (avoiding cross-namespace key
//     collisions); at the namespace scope the keys are top-level.
//   - Missing values are OMITTED, never null. A key with no value in the
//     requested locale does not appear at all; a namespace with no present
//     values in the requested locale does not appear at all.
//   - Empty strings are PRESERVED: a present empty value renders as "".
//   - Unicode is emitted as raw UTF-8 through the canonical codec's Marshal
//     (no \uXXXX escaping, no normalization).
//
// Documented limitations (ADR-0047):
//
//   - NOT round-trip-safe. Nested objects cannot be flattened back to the
//     original dotted keys unambiguously: {"a":{"b":"v"}} could have come
//     from key "a.b" or from a literal key "a" with a structured value.
//     Canonical imports (API-006) never accept this format.
//   - Dotted-key ambiguity. When one key is a dotted prefix of another
//     (e.g. "a" and "a.b" both present in the same locale), the nested
//     structure cannot represent both; the collision resolves
//     deterministically (the deeper path wins, see setLocalePath) but the
//     result is lossy. Keys with consecutive dots ("a..b") produce empty
//     path segments, which are valid JSON object names but cannot be
//     round-tripped either.
//   - No revisions, no missing-state, no cross-locale context: the format
//     carries only present string values for one locale. Consumers needing
//     revisions or missing-versus-empty distinction must use the canonical
//     formats.

// Canonical route templates for the P3-004 per-locale convenience exports
// (API-007). They follow the same conventions as the P3-001 Route* constants
// in export.go: the matched OpenAPI route, lowerCamelCase placeholder names,
// and direct use as net/http ServeMux patterns so the mounted route and the
// published route are the same string.
const (
	// RouteLocaleExport exports one locale's nested JSON projection across
	// every namespace of the environment (OpenAPI operationId
	// exportEnvironmentLocale). Namespace slugs are the top-level objects.
	RouteLocaleExport = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/locales/{locale}/export"
	// RouteNamespaceLocaleExport exports one locale's nested JSON projection
	// of a single namespace (OpenAPI operationId exportNamespaceLocale).
	// Keys are the top-level objects.
	RouteNamespaceLocaleExport = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/locales/{locale}/export"
)

// Operation IDs for the P3-004 per-locale convenience export reads (ADR-0010
// grammar: camelCase, matching the OpenAPI operationIds). Reads never touch
// the API-008 primitive, so these name only the OpenAPI read operations.
const (
	// OperationExportEnvironmentLocale is the per-locale environment export read.
	OperationExportEnvironmentLocale = "exportEnvironmentLocale"
	// OperationExportNamespaceLocale is the per-locale namespace export read.
	OperationExportNamespaceLocale = "exportNamespaceLocale"
)

// ExportFormatLocaleJSON is the per-locale nested JSON convenience
// representation (application/json). The format name is the canonical ETag
// algorithm-v1 format input reserved for this purpose in
// canonical.ComputeETag (ADR-0046 section 4), so the locale export computes
// its validator through the same algorithm without an ETag change.
const ExportFormatLocaleJSON ExportFormat = "locale-json"

// LocaleJSONMediaType is the exact response Content-Type for the per-locale
// convenience format. It is the plain application/json media type — the whole
// point of the convenience format is that runtime loaders can consume it
// without vendor-media-type parsing.
const LocaleJSONMediaType = "application/json"

// validateLocaleExportCommand runs the grant-independent input validation for
// a per-locale convenience export (P3-004): the shared export validation plus
// the ADR-0007 locale tag check. Validation runs before authorization so
// malformed input answers 400 for every caller (ADR-0030 round-1 F1).
func validateLocaleExportCommand(actor Actor, cmd ExportCommand, locale string) error {
	if err := validateExportCommand(actor, cmd); err != nil {
		return err
	}
	if err := domain.ValidateLocale(locale); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("locale: %w", err))
	}
	return nil
}

// ExportLocaleSnapshotFile reads one atomic revisioned snapshot through the
// SAME consistent-read core as the canonical exports
// (readValidatedExportSnapshot in export.go), projects it onto a single
// locale's nested JSON convenience representation, and materializes the
// result into a bounded, access-controlled temporary file — the identical
// disk-backed pattern as ExportSnapshotFile (P3-002, API-003).
//
// Authorization, existence classification, atomicity, and snapshot validation
// are IDENTICAL to the canonical exports: the read core authorizes
// content.read at the declared scope fail-closed, reads the revision vector
// and all content rows inside one repeatable-read transaction, and validates
// the assembled snapshot before any projection runs. The projection
// (assembleLocaleJSON) is pure computation over the validated snapshot after
// the read transaction has committed, so a slow client never holds a database
// snapshot.
//
// The requested locale must be one of the application's declared locales; an
// undeclared locale answers 400 validation_failed (the convenience format
// never silently falls back to another locale — DOM-009). A declared locale
// with zero present values exports an empty object {}.
//
// The returned MaterializedSnapshot carries the SAME revision vector as the
// canonical export of the same scope (the vector describes the underlying
// snapshot, not the projection) and an exact-byte ETag computed with the
// reserved "locale-json" format input. Ownership of the temporary file
// transfers to the caller, which MUST call Cleanup on every path.
func (s *Service) ExportLocaleSnapshotFile(ctx context.Context, actor Actor, cmd ExportCommand, locale string) (*MaterializedSnapshot, error) {
	if err := validateLocaleExportCommand(actor, cmd, locale); err != nil {
		return nil, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.EnvironmentSlug, cmd.NamespaceSlug); err != nil {
		return nil, err
	}

	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	vector, err := s.readExportVectorTx(ctx, tx, application, cmd)
	if err != nil {
		return nil, err
	}
	// The requested locale must be declared on the application; the
	// convenience format never falls back to another locale (DOM-009).
	declared := false
	for _, l := range vector.locales {
		if l == locale {
			declared = true
			break
		}
	}
	if !declared {
		return nil, newError(400, CodeInvalidArgument, fmt.Errorf("locale %q is not declared on the application", locale))
	}

	var namespaceFilter []string
	if cmd.NamespaceSlug != "" {
		namespaceFilter = []string{cmd.NamespaceSlug}
	}
	store := s.storeOn(tx)
	keys, err := store.ListSnapshotKeys(ctx, application.ID, cmd.EnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return nil, newError(status, code, err)
	}
	values, err := store.ListSnapshotValues(ctx, application.ID, cmd.EnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return nil, newError(status, code, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("commit export snapshot: %w", err))
	}

	// Assembly and projection run AFTER the commit: pure computation on the
	// consistently-read rows, holding no database snapshot.
	snapshot, err := assembleExportSnapshot(application, cmd, vector, keys, values)
	if err != nil {
		return nil, err
	}
	if err := canonical.ValidateSnapshot(snapshot); err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("validate export snapshot: %w", err))
	}
	return s.materializeLocaleSnapshot(snapshot, locale)
}

// assembleLocaleJSON projects one validated canonical snapshot onto a single
// locale's nested JSON convenience representation and returns the exact
// response bytes.
//
// At the environment scope (snapshot.Namespace == nil) the top-level objects
// are the namespace slugs, so identical key names in different namespaces
// never collide. At the namespace scope the top-level objects are the
// translation keys themselves. Within each namespace, dotted keys split into
// nested objects (setLocalePath). Only values PRESENT in the requested locale
// are emitted — missing values are omitted entirely, and a namespace with no
// present values in the locale is omitted entirely. Present empty strings
// render as "".
//
// The result is encoded with canonical.Marshal, which emits raw UTF-8 (no
// \uXXXX escaping, no Unicode normalization) and sorts object names by UTF-16
// code units, so the output bytes are deterministic across backends.
func assembleLocaleJSON(snapshot canonical.Snapshot, locale string) ([]byte, error) {
	root := canonical.Object{}
	if snapshot.Namespace != nil {
		// Namespace scope: keys are top-level. The snapshot carries exactly
		// one namespace (the declared scope).
		for _, namespace := range snapshot.Namespaces {
			for _, key := range namespace.Keys {
				value, ok := key.Values[locale]
				if !ok || !value.Present {
					continue // missing values are omitted, never null
				}
				setLocalePath(root, strings.Split(key.Key, "."), value.Text)
			}
		}
	} else {
		// Environment scope: namespace slugs are the top-level objects.
		for _, namespace := range snapshot.Namespaces {
			namespaceNode := canonical.Object{}
			for _, key := range namespace.Keys {
				value, ok := key.Values[locale]
				if !ok || !value.Present {
					continue
				}
				setLocalePath(namespaceNode, strings.Split(key.Key, "."), value.Text)
			}
			if len(namespaceNode) > 0 {
				// Namespaces with no present values in this locale are
				// omitted entirely.
				root[namespace.Slug] = namespaceNode
			}
		}
	}
	return canonical.Marshal(root)
}

// setLocalePath sets one value at a dotted-key path inside a nested node,
// creating intermediate objects as needed. Keys arrive in ASCII sort order
// from the snapshot assembly, so a key that is a dotted prefix of another
// (e.g. "a" before "a.b") is always processed FIRST.
//
// Collision rule (documented limitation, ADR-0047): the DEEPER path wins.
// When a descent must pass through a node that currently holds a leaf string
// (because a shallower key was processed earlier), the leaf is replaced by an
// object. When the final segment already holds an object (because a deeper
// key was processed earlier — only possible with consecutive-dot empty
// segments, since ASCII order otherwise guarantees shallower-first), the
// object is replaced by the leaf string. Both cases are lossy and
// irreversible: the convenience format is not round-trip-safe.
func setLocalePath(node canonical.Object, segments []string, value string) {
	current := node
	for i, segment := range segments {
		last := i == len(segments)-1
		if last {
			current[segment] = value
			return
		}
		next, ok := current[segment]
		if !ok {
			child := canonical.Object{}
			current[segment] = child
			current = child
			continue
		}
		child, ok := next.(canonical.Object)
		if !ok {
			// Collision: a shallower key already set a leaf string here.
			// The deeper path wins — replace the leaf with an object.
			child = canonical.Object{}
			current[segment] = child
		}
		current = child
	}
}

// materializeLocaleSnapshot writes one locale's nested JSON projection to a
// fresh bounded temporary file, hashing the exact bytes as they are written
// to compute the representation hash for the ETag. It mirrors
// materializeSnapshot (export_file.go) for the locale-json format: the same
// bounded file, the same seal-and-hash discipline, the same ownership
// transfer. The ETag uses the reserved "locale-json" format input
// (canonical.ComputeETag) over the SAME revision vector the canonical export
// of this scope carries — the vector describes the underlying snapshot, and
// the representation hash covers the locale-specific projection bytes.
func (s *Service) materializeLocaleSnapshot(snapshot canonical.Snapshot, locale string) (*MaterializedSnapshot, error) {
	body, err := assembleLocaleJSON(snapshot, locale)
	if err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("marshal locale export: %w", err))
	}

	file, err := s.snapshotFiles.Create()
	if err != nil {
		return nil, materializeError(err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = file.Cleanup()
		}
	}()

	hash := sha256.New()
	if _, err := file.Write(body); err != nil {
		return nil, materializeError(err)
	}
	if _, err := hash.Write(body); err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("hash locale export: %w", err))
	}
	if err := file.Seal(); err != nil {
		return nil, materializeError(err)
	}

	etag, err := canonical.ComputeETag(canonical.ETagInput{
		ExportSchemaVersion: 1,
		Target: canonical.ETagTarget{
			Application: snapshot.Target.Application,
			Environment: snapshot.Target.Environment,
			Namespace:   snapshot.Namespace,
		},
		Format:               string(ExportFormatLocaleJSON),
		ContentRevision:      snapshot.RevisionVector.ContentRevision,
		ExportStructureHash:  snapshot.RevisionVector.ExportStructureHash,
		RepresentationSHA256: "sha256:" + hex.EncodeToString(hash.Sum(nil)),
	})
	if err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("compute locale export etag: %w", err))
	}

	keep = true
	return &MaterializedSnapshot{
		Vector:    snapshot.RevisionVector,
		ETag:      etag,
		Format:    ExportFormatLocaleJSON,
		Size:      file.Size(),
		Target:    snapshot.Target,
		Namespace: snapshot.Namespace,
		file:      file,
	}, nil
}
