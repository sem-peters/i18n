package domain

import "errors"

// Sentinel errors returned by the stores and descriptor constructors. Callers
// must be able to distinguish them with errors.Is; the HTTP layer maps them
// to stable contract error codes in later tasks.
var (
	// ErrInvalidSlug reports a slug outside the ADR-0006 grammar.
	ErrInvalidSlug = errors.New("domain: invalid slug")
	// ErrInvalidDisplayName reports an empty, over-long, or whitespace-padded
	// display name.
	ErrInvalidDisplayName = errors.New("domain: invalid display name")
	// ErrInvalidLocale reports a locale tag outside the ADR-0007 grammar.
	ErrInvalidLocale = errors.New("domain: invalid locale")
	// ErrInvalidScope reports an empty, over-long, or non-printable grant
	// scope string.
	ErrInvalidScope = errors.New("domain: invalid grant scope")
	// ErrInvalidDescriptor reports a descriptor construction rule violation
	// other than grammar (duplicates, missing default source, non-contiguous
	// linear order, and similar structural rules).
	ErrInvalidDescriptor = errors.New("domain: invalid descriptor")

	// ErrDuplicateApplicationSlug reports a create that would violate the
	// instance-unique applications.slug constraint (DOM-002).
	ErrDuplicateApplicationSlug = errors.New("domain: application slug already exists")
	// ErrApplicationNotFound reports a lookup or mutation that matched no
	// application.
	ErrApplicationNotFound = errors.New("domain: application not found")
	// ErrImmutableSlug reports an update that would change an application
	// slug. Slugs are immutable in v1 (DOM-002, ADR-0006) and the rule is
	// enforced at the persistence layer.
	ErrImmutableSlug = errors.New("domain: slug is immutable")

	// ErrUserNotFound reports an existing-user lookup that matched no
	// instance-wide user. It is identity-agnostic: local and OIDC accounts
	// are indistinguishable through the lookup port.
	ErrUserNotFound = errors.New("domain: user not found")
	// ErrDuplicateMembership reports an add that would violate the
	// (application_id, user_id) membership primary key (DOM-001).
	ErrDuplicateMembership = errors.New("domain: membership already exists")
	// ErrMembershipNotFound reports a removal that matched no membership.
	ErrMembershipNotFound = errors.New("domain: membership not found")

	// ErrDuplicateGrant reports a grant that would violate the
	// (application_id, user_id, scope) grant primary key.
	ErrDuplicateGrant = errors.New("domain: grant already exists")
	// ErrGrantNotFound reports a revocation that matched no grant.
	ErrGrantNotFound = errors.New("domain: grant not found")

	// ErrDuplicateRoleSlug reports a role create that would violate the
	// (application_id, slug) application_roles primary key (AUTH-004).
	ErrDuplicateRoleSlug = errors.New("domain: role slug already exists")
	// ErrRoleNotFound reports a role lookup or mutation that matched no role
	// in the application.
	ErrRoleNotFound = errors.New("domain: role not found")
	// ErrDuplicateRoleGrant reports a role grant that would violate the
	// (application_id, role_slug, scope) application_role_grants primary key.
	ErrDuplicateRoleGrant = errors.New("domain: role grant already exists")
	// ErrRoleGrantNotFound reports a role-grant removal that matched no row.
	ErrRoleGrantNotFound = errors.New("domain: role grant not found")
	// ErrDuplicateRoleAssignment reports an assignment that would violate the
	// (application_id, user_id, role_slug) application_role_assignments
	// primary key.
	ErrDuplicateRoleAssignment = errors.New("domain: role assignment already exists")
	// ErrRoleAssignmentNotFound reports an unassignment that matched no row.
	ErrRoleAssignmentNotFound = errors.New("domain: role assignment not found")
	// ErrUnknownRoleTemplate reports a creation template name outside the
	// Viewer/Translator/Maintainer/Owner set (AUTH-004).
	ErrUnknownRoleTemplate = errors.New("domain: unknown role template")

	// ErrAPIKeyNotFound reports an API-key lookup, mutation, or
	// authentication that matched no application-owned API key (AUTH-007,
	// AUTH-008). Authentication deliberately reports the same sentinel for an
	// unknown secret and for a well-formed secret matching no row, so a
	// presented secret never reveals whether a key exists.
	ErrAPIKeyNotFound = errors.New("domain: api key not found")
	// ErrAPIKeyDisabled reports an authentication or mutation against a
	// disabled API key (AUTH-008). A disabled key is temporarily inert; it
	// can be re-enabled.
	ErrAPIKeyDisabled = errors.New("domain: api key disabled")
	// ErrAPIKeyRevoked reports an authentication or mutation against a
	// revoked API key (AUTH-008). Revocation is permanent.
	ErrAPIKeyRevoked = errors.New("domain: api key revoked")
	// ErrAPIKeyExpired reports an authentication against an API key past its
	// optional expiration, or against a rotation-overlap previous secret past
	// its overlap window (AUTH-008).
	ErrAPIKeyExpired = errors.New("domain: api key expired")
	// ErrDuplicateAPIKeyGrant reports an API-key direct grant that would
	// violate the (application_id, api_key_id, scope) primary key (AUTH-004).
	ErrDuplicateAPIKeyGrant = errors.New("domain: api key grant already exists")
	// ErrAPIKeyGrantNotFound reports an API-key direct-grant revocation that
	// matched no row.
	ErrAPIKeyGrantNotFound = errors.New("domain: api key grant not found")
	// ErrDuplicateAPIKeyRoleAssignment reports an API-key role assignment
	// that would violate the (application_id, api_key_id, role_slug) primary
	// key (AUTH-004).
	ErrDuplicateAPIKeyRoleAssignment = errors.New("domain: api key role assignment already exists")
	// ErrAPIKeyRoleAssignmentNotFound reports an API-key role unassignment
	// that matched no row.
	ErrAPIKeyRoleAssignmentNotFound = errors.New("domain: api key role assignment not found")
	// ErrAPIKeyConcurrentRotation reports a rotation whose optimistic guard
	// found the row already changed by a concurrent rotation (P2-004 round-1
	// F2). The caller receives a conflict, never an orphaned secret.
	ErrAPIKeyConcurrentRotation = errors.New("domain: api key rotated concurrently")
	// ErrAPIKeyRotationOverlap reports a rotation attempted while a previous
	// secret is still inside its overlap window (P2-004 round-1 ux-m1). The
	// overlap window doubles as a rotation cooldown so no valid secret is cut
	// early; the caller must wait for the window to close.
	ErrAPIKeyRotationOverlap = errors.New("domain: api key rotation overlap still active")

	// ErrDuplicateLanguage reports an add that would violate the
	// (application_id, locale) application_languages primary key (DOM-004).
	ErrDuplicateLanguage = errors.New("domain: language already exists")
	// ErrLanguageNotFound reports a language mutation or lookup that matched
	// no row in the application's ordered locale list.
	ErrLanguageNotFound = errors.New("domain: language not found")
	// ErrLanguageNotInCatalog reports a non-custom language add of a locale
	// absent from the predefined catalog (ADR-0008). The HTTP layer maps it
	// to the contract error language_not_in_catalog in later tasks.
	ErrLanguageNotInCatalog = errors.New("domain: language not in catalog")
	// ErrLocaleUseCatalogEntry reports a custom language add of a locale that
	// exactly equals a predefined catalog entry (ADR-0007): clients must add
	// the catalog entry instead. The HTTP layer maps it to the contract error
	// locale_use_catalog_entry in later tasks.
	ErrLocaleUseCatalogEntry = errors.New("domain: locale matches a catalog entry; add the catalog entry instead")
	// ErrSourceLanguageProtected reports a removal of the application's
	// default source locale before a reassignment (DOM-004/DOM-010 basic
	// mechanic): the default source must be reassigned first. Confirmed
	// cascading removal with impact counts and confirmation belongs to
	// P1-010/DOM-010; the HTTP layer maps this to 409 resource_conflict in
	// later tasks.
	ErrSourceLanguageProtected = errors.New("domain: default source language is protected; reassign the default source first")
	// ErrNoLanguages reports an ordered-locales read of an application that
	// owns zero language rows. DOM-003 requires at least one language per
	// application, so the OrderedLocales descriptor cannot be built.
	ErrNoLanguages = errors.New("domain: application has no languages")

	// ErrDuplicateNamespaceSlug reports an add that would violate the
	// (application_id, slug) application_namespaces primary key (DOM-005).
	ErrDuplicateNamespaceSlug = errors.New("domain: namespace slug already exists")
	// ErrNamespaceNotFound reports a lookup or removal that matched no
	// application-owned namespace.
	ErrNamespaceNotFound = errors.New("domain: namespace not found")

	// ErrDuplicateEnvironmentSlug reports a create or insert that would
	// violate the (application_id, slug) environments primary key (DOM-006).
	ErrDuplicateEnvironmentSlug = errors.New("domain: environment slug already exists")
	// ErrEnvironmentNotFound reports a lookup, predecessor resolution, or
	// mutation that matched no environment in the application's linear order.
	ErrEnvironmentNotFound = errors.New("domain: environment not found")

	// ErrDeletionNotConfirmed reports a deletion attempt that did not carry
	// the caller's explicit confirmation of the reviewed impact (DOM-010).
	// P1-010 defines only the internal confirmation hook contract: the public
	// confirmation mechanism (routes, token format, expiry, incarnation
	// binding, and ABA prevention) is HELD and requires separate approval.
	// The HTTP layer maps this to a contract error in later tasks.
	ErrDeletionNotConfirmed = errors.New("domain: deletion requires explicit confirmation of the reviewed impact")

	// ErrInvalidTranslationKey reports a translation key outside the DOM-007
	// grammar: 1-255 characters, case-sensitive, matching
	// ^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$ with no trimming or
	// normalization (ADR-0006). The HTTP layer maps it to a contract error in
	// later tasks.
	ErrInvalidTranslationKey = errors.New("domain: invalid translation key")
	// ErrInvalidTranslationValue reports a translation value that is not
	// valid UTF-8 (DOM-008). Values are opaque exact UTF-8; invalid UTF-8 is
	// rejected rather than rewritten.
	ErrInvalidTranslationValue = errors.New("domain: invalid translation value (not valid UTF-8)")
	// ErrTranslationValueTooLarge reports a translation value exceeding the
	// DOM-013 per-value limit of 1 MiB of UTF-8.
	ErrTranslationValueTooLarge = errors.New("domain: translation value exceeds the 1 MiB limit")
	// ErrBulkUpsertLimitExceeded reports an atomic bulk upsert exceeding the
	// DOM-013 limits: 10,000 values or 32 MiB of decoded JSON, whichever is
	// reached first.
	ErrBulkUpsertLimitExceeded = errors.New("domain: bulk upsert exceeds the DOM-013 limits")
	// ErrTranslationKeyNotFound reports a key-presence lookup or removal that
	// matched no environment-local key row (DOM-007).
	ErrTranslationKeyNotFound = errors.New("domain: translation key not found")
	// ErrValueVersionConflict reports an optimistic-concurrency write whose
	// base value version does not match the stored per-value version
	// (DOM-011, RT-001 precursor). The HTTP layer maps it to 409
	// resource_conflict in later tasks (P2-008).
	ErrValueVersionConflict = errors.New("domain: value version conflict")
	// ErrInvalidBaseVersion reports an optimistic-concurrency write whose
	// base value version is not a valid version number at all (negative);
	// unlike ErrValueVersionConflict this is a malformed request, not a
	// stale-write race, so the HTTP layer maps it to a 400-class contract
	// error rather than 409 (P2-008).
	ErrInvalidBaseVersion = errors.New("domain: invalid base version")

	// ErrStorageUnavailable marks an infrastructure failure in the storage
	// layer: a driver error, a transaction begin/commit failure, or an
	// unparseable stored row. Domain sentinels are never wrapped with this
	// error.
	ErrStorageUnavailable = errors.New("domain: storage unavailable")
)

// isDomainSentinel reports whether err is one of the package's domain
// sentinel errors — an expected business-rule outcome — rather than an
// infrastructure failure.
func isDomainSentinel(err error) bool {
	return errors.Is(err, ErrInvalidSlug) ||
		errors.Is(err, ErrInvalidDisplayName) ||
		errors.Is(err, ErrInvalidLocale) ||
		errors.Is(err, ErrInvalidScope) ||
		errors.Is(err, ErrInvalidDescriptor) ||
		errors.Is(err, ErrDuplicateApplicationSlug) ||
		errors.Is(err, ErrApplicationNotFound) ||
		errors.Is(err, ErrImmutableSlug) ||
		errors.Is(err, ErrUserNotFound) ||
		errors.Is(err, ErrDuplicateMembership) ||
		errors.Is(err, ErrMembershipNotFound) ||
		errors.Is(err, ErrDuplicateGrant) ||
		errors.Is(err, ErrGrantNotFound) ||
		errors.Is(err, ErrDuplicateRoleSlug) ||
		errors.Is(err, ErrRoleNotFound) ||
		errors.Is(err, ErrDuplicateRoleGrant) ||
		errors.Is(err, ErrRoleGrantNotFound) ||
		errors.Is(err, ErrDuplicateRoleAssignment) ||
		errors.Is(err, ErrRoleAssignmentNotFound) ||
		errors.Is(err, ErrUnknownRoleTemplate) ||
		errors.Is(err, ErrAPIKeyNotFound) ||
		errors.Is(err, ErrAPIKeyDisabled) ||
		errors.Is(err, ErrAPIKeyRevoked) ||
		errors.Is(err, ErrAPIKeyExpired) ||
		errors.Is(err, ErrDuplicateAPIKeyGrant) ||
		errors.Is(err, ErrAPIKeyGrantNotFound) ||
		errors.Is(err, ErrDuplicateAPIKeyRoleAssignment) ||
		errors.Is(err, ErrAPIKeyRoleAssignmentNotFound) ||
		errors.Is(err, ErrAPIKeyConcurrentRotation) ||
		errors.Is(err, ErrAPIKeyRotationOverlap) ||
		errors.Is(err, ErrDuplicateLanguage) ||
		errors.Is(err, ErrLanguageNotFound) ||
		errors.Is(err, ErrLanguageNotInCatalog) ||
		errors.Is(err, ErrLocaleUseCatalogEntry) ||
		errors.Is(err, ErrSourceLanguageProtected) ||
		errors.Is(err, ErrNoLanguages) ||
		errors.Is(err, ErrDuplicateNamespaceSlug) ||
		errors.Is(err, ErrNamespaceNotFound) ||
		errors.Is(err, ErrDuplicateEnvironmentSlug) ||
		errors.Is(err, ErrEnvironmentNotFound) ||
		errors.Is(err, ErrDeletionNotConfirmed) ||
		errors.Is(err, ErrInvalidTranslationKey) ||
		errors.Is(err, ErrInvalidTranslationValue) ||
		errors.Is(err, ErrTranslationValueTooLarge) ||
		errors.Is(err, ErrBulkUpsertLimitExceeded) ||
		errors.Is(err, ErrTranslationKeyNotFound) ||
		errors.Is(err, ErrValueVersionConflict) ||
		errors.Is(err, ErrInvalidBaseVersion)
}
