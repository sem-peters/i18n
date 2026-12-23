package domain

import (
	"context"
	"errors"
	"fmt"
)

// This file implements the deletion primitives of implementation plan P1-010
// (requirements DOM-010, OPS-004), consuming the P1-006 shared pure
// descriptors and the P1-007/P1-008/P1-009 consumer ports.
//
// Scope (structure-only, virtual-empty): P1-010 delivers six reusable
// primitives and deliberately claims nothing more.
//
//  1. Impact counting (DeletionImpactProjector): the structure-only /
//     virtual-empty projection impact count of one deletion target, computed
//     over the real consumer ports (environment order, ordered locales,
//     namespace slugs) plus the DOM-011 structure revision. The projector
//     reads ONLY those structure ports and no translation tables, so the
//     Keys, PresentValues, and MissingValues counts are always zero here —
//     integrated translation-aware impact counting belongs to P7-006, which
//     composes the P2-006 translation storage primitives. Missing cells are
//     synthesized at read/export time and never stored.
//  2. Environment removal with re-linking (EnvironmentRemover): the P1-009
//     EnvironmentStore.Remove primitive exposed as a reusable port — removal
//     closes the linear-order position gap without copying anything.
//  3. Source-language protection (LanguageRemover +
//     CheckSourceLanguageProtection): the P1-007 LanguageStore.Remove
//     protection exposed as a reusable port and a pure evaluator — the
//     default source locale cannot be removed until it is reassigned.
//  4. Namespace removal (NamespaceRemover): the P1-008
//     NamespaceStore.Remove primitive exposed as a reusable port.
//  5. Internal confirmation hook contract (DeletionConfirmationHook): a
//     contract only. Generic deletion routes, the public confirmation token
//     format, incarnation bindings, and ABA prevention are all HELD and
//     require separate approval (see
//     docs/contract/fixtures/deletion/confirmation-hold-v1.json); none of
//     them is defined or implemented here.
//  6. Audit-hook contract (DeletionAuditHook): the deletion audit event
//     contract (OPS-004). No durable audit append happens here; durable
//     emission integrates with P1-005's AuditAppender in P7-006.
//
// The removal-port family is intentionally incomplete: there is no
// ApplicationRemover port, because whole-application deletion orchestration
// (cascade across memberships, grants, and structure) belongs to P7-006, not
// to these structure-only primitives.
//
// This file runs NO SQL of its own: every read goes through the consumer
// ports and every mutation through the owning store's port, so the
// structure-table ownership rules of P1-007/P1-008/P1-009 are preserved and
// no aggregate orchestration (P2-013) or integrated cascade (P7-006) is
// introduced. The package performs no authorization decision and exposes no
// public endpoint: public DELETE activation belongs to P7-006 after the
// applicable phase gates and a separately approved route-specific
// confirmation contract.

// DeletionTargetKind identifies the kind of structure resource one deletion
// targets (DOM-010). P1-010 supports exactly the four structure resource
// kinds that have production rows today. A translation-key target is
// deliberately absent: translation key/value semantics belong to P2-006 and
// the environment-local delete route to P2-007.
type DeletionTargetKind string

const (
	// DeletionTargetApplication targets one whole application. Application
	// deletion cascades to its contents through the production DDL foreign
	// keys (DOM-010).
	DeletionTargetApplication DeletionTargetKind = "application"
	// DeletionTargetEnvironment targets one environment in the application's
	// linear order. Environment deletion removes only that environment and
	// re-links the linear order without copying (DOM-010).
	DeletionTargetEnvironment DeletionTargetKind = "environment"
	// DeletionTargetNamespace targets one application-owned namespace.
	// Namespace deletion cascades across every current environment through
	// the virtual projection; no per-environment rows exist to remove.
	DeletionTargetNamespace DeletionTargetKind = "namespace"
	// DeletionTargetLanguage targets one application-owned language.
	// Language deletion cascades across every current environment through
	// the virtual projection, and the default source locale is protected
	// until it is reassigned (DOM-010).
	DeletionTargetLanguage DeletionTargetKind = "language"
)

// DeletionTarget identifies one structure-only deletion target. Exactly the
// fields for the target's kind are set; the others must be empty, so a target
// value can never be ambiguous. Construct targets through the validating
// constructors (NewApplicationDeletionTarget and friends) or validate with
// Validate before use.
type DeletionTarget struct {
	// Kind is the target resource kind.
	Kind DeletionTargetKind
	// ApplicationID is the owning application's stable storage identity. It
	// is set for every target kind.
	ApplicationID string
	// EnvironmentSlug is set only for DeletionTargetEnvironment.
	EnvironmentSlug string
	// NamespaceSlug is set only for DeletionTargetNamespace.
	NamespaceSlug string
	// Locale is set only for DeletionTargetLanguage.
	Locale string
}

// NewApplicationDeletionTarget builds a validated application deletion
// target. The application ID must be non-empty. Like its siblings, it returns
// the zero DeletionTarget alongside any error, so a failed construction can
// never be mistaken for a usable target.
func NewApplicationDeletionTarget(applicationID string) (DeletionTarget, error) {
	target := DeletionTarget{Kind: DeletionTargetApplication, ApplicationID: applicationID}
	if err := target.Validate(); err != nil {
		return DeletionTarget{}, err
	}
	return target, nil
}

// NewEnvironmentDeletionTarget builds a validated environment deletion
// target. The slug must satisfy the ADR-0006 grammar.
func NewEnvironmentDeletionTarget(applicationID, slug string) (DeletionTarget, error) {
	target := DeletionTarget{Kind: DeletionTargetEnvironment, ApplicationID: applicationID, EnvironmentSlug: slug}
	if err := target.Validate(); err != nil {
		return DeletionTarget{}, err
	}
	return target, nil
}

// NewNamespaceDeletionTarget builds a validated namespace deletion target.
// The slug must satisfy the ADR-0006 grammar.
func NewNamespaceDeletionTarget(applicationID, slug string) (DeletionTarget, error) {
	target := DeletionTarget{Kind: DeletionTargetNamespace, ApplicationID: applicationID, NamespaceSlug: slug}
	if err := target.Validate(); err != nil {
		return DeletionTarget{}, err
	}
	return target, nil
}

// NewLanguageDeletionTarget builds a validated language deletion target. The
// locale must satisfy the ADR-0007 grammar.
func NewLanguageDeletionTarget(applicationID, locale string) (DeletionTarget, error) {
	target := DeletionTarget{Kind: DeletionTargetLanguage, ApplicationID: applicationID, Locale: locale}
	if err := target.Validate(); err != nil {
		return DeletionTarget{}, err
	}
	return target, nil
}

// Validate checks the target shape: a known kind, a non-empty application ID,
// exactly the kind's own selector field set, and that field's grammar. It is
// a pure function: no database row is read or written.
func (t DeletionTarget) Validate() error {
	if t.ApplicationID == "" {
		return fmt.Errorf("%w: deletion target: application ID must not be empty", ErrInvalidDescriptor)
	}
	switch t.Kind {
	case DeletionTargetApplication:
		if t.EnvironmentSlug != "" || t.NamespaceSlug != "" || t.Locale != "" {
			return fmt.Errorf("%w: deletion target: application target carries no environment, namespace, or locale selector", ErrInvalidDescriptor)
		}
		return nil
	case DeletionTargetEnvironment:
		if t.NamespaceSlug != "" || t.Locale != "" {
			return fmt.Errorf("%w: deletion target: environment target carries no namespace or locale selector", ErrInvalidDescriptor)
		}
		if err := ValidateSlug(t.EnvironmentSlug); err != nil {
			return fmt.Errorf("deletion target environment: %w", err)
		}
		return nil
	case DeletionTargetNamespace:
		if t.EnvironmentSlug != "" || t.Locale != "" {
			return fmt.Errorf("%w: deletion target: namespace target carries no environment or locale selector", ErrInvalidDescriptor)
		}
		if err := ValidateSlug(t.NamespaceSlug); err != nil {
			return fmt.Errorf("deletion target namespace: %w", err)
		}
		return nil
	case DeletionTargetLanguage:
		if t.EnvironmentSlug != "" || t.NamespaceSlug != "" {
			return fmt.Errorf("%w: deletion target: language target carries no environment or namespace selector", ErrInvalidDescriptor)
		}
		if err := ValidateLocale(t.Locale); err != nil {
			return fmt.Errorf("deletion target language: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("%w: deletion target: unknown kind %q", ErrInvalidDescriptor, t.Kind)
	}
}

// DeletionImpactCounts is the structure-only / virtual-empty projection
// impact count of one deletion (DOM-010). Every field counts production ROWS
// that the deletion would remove; the virtual projection itself stores
// nothing, so the translation counts are always zero in P1-010.
//
// Access-data impact (memberships, roles, API keys, and grant revocation) is
// deliberately NOT counted here: grant-revocation rules belong to the
// integrated cascade acceptance of P7-006, and P1-010 claims no integrated
// cascade.
type DeletionImpactCounts struct {
	// Applications is 1 for an application target and 0 otherwise.
	Applications int
	// Environments is the number of environment rows removed: 1 for an
	// environment target, the application's full environment count for an
	// application target, and 0 otherwise. Namespace and language deletions
	// remove no environment rows; their cascade across environments is
	// virtual (no per-environment rows exist).
	Environments int
	// Namespaces is the number of application-owned namespace rows removed:
	// 1 for a namespace target, the application's full namespace count for an
	// application target, and 0 otherwise.
	Namespaces int
	// Languages is the number of application-owned language rows removed:
	// 1 for a language target, the application's full language count for an
	// application target, and 0 otherwise.
	Languages int
	// Keys is the number of translation-key rows removed. It is always 0 in
	// P1-010: translation key storage arrives with P2-006 and no key rows
	// exist, so the projection is virtual-empty.
	Keys int
	// PresentValues is the number of present translation-value rows removed.
	// It is always 0 in P1-010 (P2-006 scope).
	PresentValues int
	// MissingValues is the number of stored missing-value rows removed. It is
	// always 0 in P1-010: missing cells are synthesized at read/export time
	// and never stored, so no missing-value rows exist to remove.
	MissingValues int
}

// DeletionImpact is the computed structure-only / virtual-empty impact of
// one deletion target: the validated target, its impact counts, and the
// application's current DOM-011 structure revision.
type DeletionImpact struct {
	// Target is the validated deletion target the impact was computed for.
	Target DeletionTarget
	// Counts is the structure-only / virtual-empty impact count.
	Counts DeletionImpactCounts
	// StructureRevision is the application's current DOM-011 structure
	// revision at computation time. It is read-only impact metadata that
	// later clients may use for their own optimistic-concurrency checks;
	// P1-010 defines no confirmation binding, incarnation binding, or ABA
	// prevention over it (all HELD).
	//
	// Freshness caveat (P1-010 review round 1, UX minor#6): this revision is
	// NOT a confirmation-freshness bound. It is a point-in-time read that can
	// be stale the moment it is returned, and P1-010 defines no mechanism
	// that re-validates it at apply time. P7-006 must not over-rely on it as
	// proof that a reviewed impact is still current; any future confirmation
	// freshness/ABA design requires its own separately approved revision
	// domain and revalidation contract.
	StructureRevision int64
}

// DeletionImpactProjector computes structure-only / virtual-empty projection
// impact counts for deletion targets (DOM-010). It consumes the same real
// consumer ports as the P1-009 StructureProjector — the EnvironmentPort,
// LanguagePort, and NamespacePort wired to the real P1-007/P1-008/P1-009
// stores by the caller — plus a StructureRevisionSource for the DOM-011
// structure revision. The projector runs no SQL of its own and holds no
// database handle.
//
// The projector is read-only: computing an impact creates no rows of any
// kind, increments no revision, and performs no authorization decision. It is
// safe for concurrent use (it holds no mutable state).
type DeletionImpactProjector struct {
	environments EnvironmentPort
	languages    LanguagePort
	namespaces   NamespacePort
	revisions    StructureRevisionSource
}

// NewDeletionImpactProjector builds the impact projector over the three real
// consumer ports and the structure-revision source. The revision source is
// typically adapted from ApplicationStore.Revisions:
//
//	source := func(ctx context.Context, id string) (int64, error) {
//		revisions, err := applications.Revisions(ctx, id)
//		return revisions.StructureRevision, err
//	}
//
// It panics on nil required dependencies, which are programmer errors.
func NewDeletionImpactProjector(environments EnvironmentPort, languages LanguagePort, namespaces NamespacePort, revisions StructureRevisionSource) *DeletionImpactProjector {
	if environments == nil {
		panic("domain: NewDeletionImpactProjector requires an environment port")
	}
	if languages == nil {
		panic("domain: NewDeletionImpactProjector requires a language port")
	}
	if namespaces == nil {
		panic("domain: NewDeletionImpactProjector requires a namespace port")
	}
	if revisions == nil {
		panic("domain: NewDeletionImpactProjector requires a structure revision source")
	}
	return &DeletionImpactProjector{
		environments: environments,
		languages:    languages,
		namespaces:   namespaces,
		revisions:    revisions,
	}
}

// Impact computes the structure-only / virtual-empty projection impact count
// for one deletion target (DOM-010). The target is validated first; an
// invalid target returns ErrInvalidDescriptor (or the grammar sentinel).
//
// Per target kind, Impact reads only what the count needs through the ports
// and verifies the target exists:
//   - application: counts the application (1) plus its full current
//     environment, namespace, and language rows;
//   - environment: verifies the slug is in the current linear order
//     (ErrEnvironmentNotFound otherwise) and counts 1 environment row;
//   - namespace: verifies the slug is in the current namespace set
//     (ErrNamespaceNotFound otherwise) and counts 1 namespace row;
//   - language: verifies the locale is in the current ordered locale list
//     (ErrLanguageNotFound otherwise), applies the source-language
//     protection (ErrSourceLanguageProtected when the locale is the default
//     source), and counts 1 language row.
//
// Keys, PresentValues, and MissingValues are always 0: the projection reads
// only the structure consumer ports and no translation tables, so it remains
// structure-only even though P2-006 translation storage now exists —
// translation-aware impact counting is P7-006's integrated acceptance. An
// unknown application returns ErrApplicationNotFound from the revision
// source. Impact creates no rows and increments no revision.
//
// Query discipline (P1-010 review round 1, M1): the structure-revision read
// is the FIRST read and doubles as the application-existence proof — the
// revision row is created atomically with its application (P1-006), so the
// real store adapter returns ErrApplicationNotFound for an unknown
// application. The locale and namespace reads therefore use the same
// unexported skip-check paths (orderedLocalesForExistingApplication,
// namespaceSlugsForExistingApplication) that P1-009 review round 1 (F2)
// introduced for StructureProjector, eliminating the redundant
// requireApplication round-trip the public port methods would otherwise
// perform. An application target costs 4 queries (revision, environment
// order, namespaces, locales) instead of 6; a namespace or language target
// costs 2 instead of 3. Foreign port implementations that do not satisfy the
// unexported skip-check interfaces fall back to the public methods, which
// re-check existence harmlessly, so correctness never depends on the
// optimization.
func (p *DeletionImpactProjector) Impact(ctx context.Context, target DeletionTarget) (DeletionImpact, error) {
	if err := target.Validate(); err != nil {
		return DeletionImpact{}, err
	}
	// The revision read doubles as the application-existence check: the
	// revision row is created atomically with its application (P1-006), so an
	// unknown application returns ErrApplicationNotFound here. Because this
	// read proves existence, the locale and namespace reads below use the
	// skip-check paths (review M1).
	revision, err := p.revisions(ctx, target.ApplicationID)
	if err != nil {
		return DeletionImpact{}, err
	}
	impact := DeletionImpact{Target: target, StructureRevision: revision}
	switch target.Kind {
	case DeletionTargetApplication:
		order, err := p.environments.EnvironmentOrder(ctx, target.ApplicationID)
		if err != nil {
			return DeletionImpact{}, err
		}
		namespaces, err := p.readNamespaces(ctx, target.ApplicationID)
		if err != nil {
			return DeletionImpact{}, err
		}
		languageCount, err := p.languageCount(ctx, target.ApplicationID)
		if err != nil {
			return DeletionImpact{}, err
		}
		impact.Counts = DeletionImpactCounts{
			Applications: 1,
			Environments: order.Len(),
			Namespaces:   namespaces.Len(),
			Languages:    languageCount,
		}
	case DeletionTargetEnvironment:
		order, err := p.environments.EnvironmentOrder(ctx, target.ApplicationID)
		if err != nil {
			return DeletionImpact{}, err
		}
		if _, ok := order.BySlug(target.EnvironmentSlug); !ok {
			return DeletionImpact{}, fmt.Errorf("%w: application %q slug %q", ErrEnvironmentNotFound, target.ApplicationID, target.EnvironmentSlug)
		}
		impact.Counts.Environments = 1
	case DeletionTargetNamespace:
		namespaces, err := p.readNamespaces(ctx, target.ApplicationID)
		if err != nil {
			return DeletionImpact{}, err
		}
		if !namespaces.Contains(target.NamespaceSlug) {
			return DeletionImpact{}, fmt.Errorf("%w: application %q slug %q", ErrNamespaceNotFound, target.ApplicationID, target.NamespaceSlug)
		}
		impact.Counts.Namespaces = 1
	case DeletionTargetLanguage:
		locales, err := p.readLocales(ctx, target.ApplicationID)
		if errors.Is(err, ErrNoLanguages) {
			// An application with zero language rows cannot contain the
			// target locale.
			return DeletionImpact{}, fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, target.ApplicationID, target.Locale)
		}
		if err != nil {
			return DeletionImpact{}, err
		}
		if _, ok := locales.Position(target.Locale); !ok {
			return DeletionImpact{}, fmt.Errorf("%w: application %q locale %q", ErrLanguageNotFound, target.ApplicationID, target.Locale)
		}
		if err := CheckSourceLanguageProtection(locales, target.Locale); err != nil {
			return DeletionImpact{}, err
		}
		impact.Counts.Languages = 1
	default:
		// target.Validate rejects unknown kinds before any read, so this is
		// defensive only: a kind added without a corresponding case must fail
		// loudly rather than silently report a zero impact.
		return DeletionImpact{}, fmt.Errorf("%w: deletion target: unhandled kind %q", ErrInvalidDescriptor, target.Kind)
	}
	return impact, nil
}

// languageCount returns the application's current application-owned language
// row count for impact counting. Unlike the OrderedLocales descriptor (which
// requires at least one locale and exactly one default source, DOM-003), the
// impact count honestly reports zero for an application that owns no
// language rows yet: ErrNoLanguages maps to a count of 0, and any other error
// is returned unchanged.
//
// The read uses the skip-check path (review M1): existence was proven by the
// revision read, so no redundant requireApplication round-trip runs.
//
// COUNT(*) consideration (review round 1, perf m1): a dedicated COUNT(*)
// query would avoid constructing the OrderedLocales descriptor, but this
// projector deliberately runs no SQL of its own and reaches the structure
// tables only through the consumer ports (preserving the P1-007/P1-008 table
// ownership rules and the port-based composition the skip-check paths rely
// on). A COUNT(*) would require either embedding SQL here — violating that
// ownership — or widening the LanguagePort contract with a count method.
// At the reference shape the skip-check read is a single indexed query plus
// in-Go descriptor validation over a handful of rows, so the descriptor read
// is retained; the language target needs the full descriptor anyway (for
// Position and the default-source check).
func (p *DeletionImpactProjector) languageCount(ctx context.Context, applicationID string) (int, error) {
	locales, err := p.readLocales(ctx, applicationID)
	if errors.Is(err, ErrNoLanguages) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return locales.Len(), nil
}

// readLocales reads the ordered locale list through the language port,
// skipping the redundant existence check when the store offers the internal
// skip-check path (existence was proven by the revision read in Impact — the
// same P1-009 review round 1, F2 pattern StructureProjector uses). Foreign
// port implementations do not satisfy the unexported interface and fall back
// to the public OrderedLocales method, which re-checks existence harmlessly.
func (p *DeletionImpactProjector) readLocales(ctx context.Context, applicationID string) (OrderedLocales, error) {
	if port, ok := p.languages.(existingApplicationLanguages); ok {
		return port.orderedLocalesForExistingApplication(ctx, applicationID)
	}
	return p.languages.OrderedLocales(ctx, applicationID)
}

// readNamespaces reads the namespace slugs through the namespace port,
// skipping the redundant existence check when the store offers the internal
// skip-check path (existence was proven by the revision read in Impact). See
// readLocales for the fallback contract.
func (p *DeletionImpactProjector) readNamespaces(ctx context.Context, applicationID string) (NamespaceSlugs, error) {
	if port, ok := p.namespaces.(existingApplicationNamespaces); ok {
		return port.namespaceSlugsForExistingApplication(ctx, applicationID)
	}
	return p.namespaces.NamespaceSlugs(ctx, applicationID)
}

// EnvironmentRemover is the reusable environment removal primitive
// (DOM-010): it removes one environment row and re-links the application's
// linear order by closing the position gap — every environment above the
// removed position shifts down by exactly one, preserving relative order —
// without copying anything, and increments the application structure revision
// atomically with the row change (DOM-006, DOM-011). The name matches the
// LanguageRemover/NamespaceRemover family; the re-linking semantics are the
// distinguishing behavior documented here.
//
// The P1-009 EnvironmentStore.Remove implements this port; the compile-time
// assertion below pins that. Later clients (P7-006) compose the primitive
// with the impact count and the confirmation/audit hooks; P1-010 defines no
// orchestration of its own.
type EnvironmentRemover interface {
	// Remove deletes one environment row and re-links the linear order. A
	// missing environment returns ErrEnvironmentNotFound and writes nothing;
	// an unknown application returns ErrApplicationNotFound.
	Remove(ctx context.Context, applicationID, slug string) error
}

// Compile-time proof that the P1-009 EnvironmentStore satisfies the reusable
// EnvironmentRemover primitive.
var _ EnvironmentRemover = (*EnvironmentStore)(nil)

// LanguageRemover is the reusable language removal primitive (DOM-010): it
// removes one application-owned language row, renumbers the remaining rows to
// contiguous positions preserving their relative order, and increments the
// application structure revision atomically (DOM-004, DOM-011). The default
// source locale is protected: removing it returns ErrSourceLanguageProtected
// until the default source is reassigned.
//
// The P1-007 LanguageStore.Remove implements this port; the compile-time
// assertion below pins that. Confirmed cascading removal (impact counts,
// explicit confirmation, cascade across environments, audit event) is
// composed by later clients; P1-010 defines no orchestration of its own.
type LanguageRemover interface {
	// Remove deletes one application-owned language row. The default source
	// locale returns ErrSourceLanguageProtected; a missing locale returns
	// ErrLanguageNotFound; an unknown application returns
	// ErrApplicationNotFound.
	Remove(ctx context.Context, applicationID, locale string) error
}

// Compile-time proof that the P1-007 LanguageStore satisfies the reusable
// LanguageRemover primitive.
var _ LanguageRemover = (*LanguageStore)(nil)

// NamespaceRemover is the reusable namespace removal primitive (DOM-010): it
// removes one application-owned namespace row and increments the application
// structure revision atomically (DOM-005, DOM-011). The namespace
// automatically disappears from every current environment's virtual
// projection; no per-environment rows exist to cascade into.
//
// The P1-008 NamespaceStore.Remove implements this port; the compile-time
// assertion below pins that.
type NamespaceRemover interface {
	// Remove deletes one application-owned namespace row. A missing
	// namespace returns ErrNamespaceNotFound; an unknown application returns
	// ErrApplicationNotFound.
	Remove(ctx context.Context, applicationID, slug string) error
}

// Compile-time proof that the P1-008 NamespaceStore satisfies the reusable
// NamespaceRemover primitive.
var _ NamespaceRemover = (*NamespaceStore)(nil)

// The removal-port family above is intentionally incomplete: there is no
// ApplicationRemover port. ApplicationStore deliberately exposes no Remove
// method, because whole-application deletion orchestration — cascading across
// the application's memberships, grants, languages, namespaces, and
// environments in one confirmed transaction — belongs to P7-006, not to these
// structure-only primitives. Later clients compose the per-resource removers
// above; P1-010 defines no application-removal orchestration of its own.

// CheckSourceLanguageProtection evaluates the DOM-010 source-language
// protection over an ordered-locales descriptor: the application's default
// source locale cannot be removed until the default source is reassigned
// with SetDefaultSource. It returns ErrSourceLanguageProtected when locale is
// the default source and nil otherwise. Because the default source is always
// one of the listed locales, the last remaining language is necessarily the
// default source and is protected by the same rule, so an application can
// never be left without a language.
//
// It is a pure function: no database row is read or written.
// LanguageStore.Remove enforces the same rule transactionally under the
// revision-row lock; this evaluator lets later clients apply the protection
// to a descriptor they already hold (for example during impact computation)
// without a store round-trip.
func CheckSourceLanguageProtection(locales OrderedLocales, locale string) error {
	if locales.DefaultSource() == locale {
		return fmt.Errorf("%w: application locale %q", ErrSourceLanguageProtected, locale)
	}
	return nil
}

// DeletionConfirmationRequest is one internal confirmation evaluation for a
// deletion (DOM-010): the target, the exact impact the caller reviewed, and
// the caller's explicit confirmation of THAT impact.
//
// This is an internal contract value, not a public API parameter. The public
// confirmation mechanism is HELD (docs/contract/fixtures/deletion/
// confirmation-hold-v1.json): a bare boolean confirm=true query parameter is
// NOT an approved confirmation mechanism, and no public token format, expiry,
// incarnation binding, or ABA prevention is defined here.
//
// Freshness caveat (review UX minor#6): the reviewed impact's
// StructureRevision is NOT a confirmation-freshness bound and this contract
// defines no apply-time revalidation of it. P7-006 must not treat a matching
// structure revision as proof that the reviewed impact is still current; any
// future freshness/ABA design needs its own separately approved revision
// domain and revalidation contract.
type DeletionConfirmationRequest struct {
	// Target is the deletion target the caller intends to delete.
	Target DeletionTarget
	// Impact is the exact impact the caller reviewed and is confirming. The
	// hook contract binds the confirmation to this reviewed impact value.
	Impact DeletionImpact
	// Confirmed records the caller's explicit confirmation of the reviewed
	// impact. It is an internal contract field only; how a public client
	// expresses confirmation is HELD and requires separate approval.
	Confirmed bool
}

// Validate checks the request shape: the target is valid and the reviewed
// impact is for the same target. It is a pure function.
func (r DeletionConfirmationRequest) Validate() error {
	if err := r.Target.Validate(); err != nil {
		return err
	}
	if r.Impact.Target != r.Target {
		return fmt.Errorf("%w: deletion confirmation: reviewed impact target does not match the deletion target", ErrInvalidDescriptor)
	}
	return nil
}

// DeletionConfirmationHook is the INTERNAL deletion confirmation hook
// contract of P1-010 (DOM-010). It is a contract only: implementations are
// supplied by later tasks, and P1-010 activates no public route, token, or
// handler.
//
// HELD — explicitly NOT defined or implemented here, each requiring separate
// approval per docs/contract/fixtures/deletion/confirmation-hold-v1.json:
//   - generic deletion routes (prepare/apply endpoints);
//   - the public confirmation token format and its storage;
//   - incarnation bindings;
//   - ABA prevention.
//
// The hook receives the caller's explicit confirmation together with the
// exact reviewed impact, so a confirmation always refers to a concrete
// computed impact rather than to a bare boolean.
type DeletionConfirmationHook interface {
	// Confirm evaluates the caller's explicit confirmation for one deletion
	// against the reviewed impact. It returns nil when the confirmation is
	// accepted and a domain error (for example ErrDeletionNotConfirmed) when
	// it is rejected. Confirm performs no mutation and no durable write.
	Confirm(ctx context.Context, request DeletionConfirmationRequest) error
}

// DeletionConfirmationHookFunc adapts a function to the
// DeletionConfirmationHook contract.
type DeletionConfirmationHookFunc func(ctx context.Context, request DeletionConfirmationRequest) error

// Confirm implements DeletionConfirmationHook.
func (f DeletionConfirmationHookFunc) Confirm(ctx context.Context, request DeletionConfirmationRequest) error {
	return f(ctx, request)
}

// RequireExplicitDeletionConfirmation returns the minimal internal
// confirmation hook: it accepts only a well-formed request whose Confirmed
// flag is set, and rejects everything else with ErrDeletionNotConfirmed (or
// the validation error for a malformed request).
//
// This reference hook defines NO token format, NO expiry, NO incarnation
// binding, and NO ABA prevention — all HELD. It exists so the internal
// contract is executable and testable in P1-010; the public confirmation
// mechanism belongs to P7-006 under a separately approved contract.
func RequireExplicitDeletionConfirmation() DeletionConfirmationHook {
	return DeletionConfirmationHookFunc(func(_ context.Context, request DeletionConfirmationRequest) error {
		if err := request.Validate(); err != nil {
			return err
		}
		if !request.Confirmed {
			return fmt.Errorf("%w: target %s", ErrDeletionNotConfirmed, request.Target.Kind)
		}
		return nil
	})
}

// Deletion audit action names (OPS-004), following the package's dotted
// action convention (for example "identity.login.succeeded"). P1-010 defines
// the contract values only; no durable append happens here.
const (
	// DeletionAuditActionPrepared records a successful impact preparation for
	// a deletion.
	DeletionAuditActionPrepared = "deletion.prepared"
	// DeletionAuditActionApplied records a successful atomic deletion commit.
	DeletionAuditActionApplied = "deletion.applied"
	// DeletionAuditActionRejected records an authenticated, target-resolved
	// deletion attempt that reached deletion domain evaluation after impact
	// computation and was then rejected.
	DeletionAuditActionRejected = "deletion.rejected"
)

// DeletionRejectReason is the stable, enumerated reason code recorded on a
// DeletionAuditActionRejected event (OPS-004). The v1 set is closed: it
// covers exactly the rejections the P1-010 primitives can produce, and
// DeletionAuditEvent.Validate rejects a reason outside the set. Later tasks
// extend the set deliberately rather than emitting ad-hoc strings, so audit
// consumers can rely on a stable vocabulary. These are internal domain
// reasons only — they are not the HELD public confirmation error codes.
type DeletionRejectReason string

const (
	// DeletionRejectReasonNotConfirmed records a deletion attempt that did
	// not carry the caller's explicit confirmation of the reviewed impact
	// (ErrDeletionNotConfirmed).
	DeletionRejectReasonNotConfirmed DeletionRejectReason = "not_confirmed"
	// DeletionRejectReasonSourceLanguageProtected records a rejection of a
	// default-source language removal before the source is reassigned
	// (ErrSourceLanguageProtected).
	DeletionRejectReasonSourceLanguageProtected DeletionRejectReason = "source_language_protected"
	// DeletionRejectReasonTargetNotFound records a rejection because the
	// deletion target no longer exists (the ErrApplicationNotFound,
	// ErrEnvironmentNotFound, ErrNamespaceNotFound, and ErrLanguageNotFound
	// sentinels).
	DeletionRejectReasonTargetNotFound DeletionRejectReason = "target_not_found"
)

// valid reports whether the reason is one of the enumerated v1 values.
func (r DeletionRejectReason) valid() bool {
	switch r {
	case DeletionRejectReasonNotConfirmed,
		DeletionRejectReasonSourceLanguageProtected,
		DeletionRejectReasonTargetNotFound:
		return true
	default:
		return false
	}
}

// DeletionAuditEvent is one deletion audit event contract value (OPS-004).
// It carries the actor, the target, the reviewed impact counts, the DOM-011
// structure revision, and — for rejections — a stable reason code. It never
// carries old/new translation value history (OPS-004 prohibits indefinite
// value history) and never carries a raw confirmation token.
//
// This is a contract value only. P1-010 performs no durable audit append;
// durable emission integrates with P1-005's AuditAppender in P7-006.
type DeletionAuditEvent struct {
	// Action is one of the DeletionAuditAction* constants.
	Action string
	// Target is the deletion target the event concerns.
	Target DeletionTarget
	// Counts is the reviewed structure-only / virtual-empty impact count.
	Counts DeletionImpactCounts
	// StructureRevision is the application's DOM-011 structure revision at
	// evaluation time.
	StructureRevision int64
	// ActorID is the stable actor identifier (OPS-004 requires actors). It is
	// required for every deletion event.
	ActorID string
	// RequestID is an optional non-secret request identifier for correlation.
	RequestID string
	// ReasonCode is the stable, enumerated rejection reason (one of the
	// DeletionRejectReason* constants). It is required for
	// DeletionAuditActionRejected and must be empty for the other actions.
	ReasonCode DeletionRejectReason
}

// Validate checks the event contract: a known action, a valid target, a
// non-negative structure revision and counts, a non-empty actor, and an
// enumerated reason code exactly when the action is a rejection. It is a pure
// function.
func (e DeletionAuditEvent) Validate() error {
	switch e.Action {
	case DeletionAuditActionPrepared, DeletionAuditActionApplied:
		if e.ReasonCode != "" {
			return fmt.Errorf("%w: deletion audit event %q carries no reason code", ErrInvalidDescriptor, e.Action)
		}
	case DeletionAuditActionRejected:
		if e.ReasonCode == "" {
			return fmt.Errorf("%w: deletion audit event %q requires a reason code", ErrInvalidDescriptor, e.Action)
		}
		if !e.ReasonCode.valid() {
			return fmt.Errorf("%w: deletion audit event %q has unknown reason code %q", ErrInvalidDescriptor, e.Action, e.ReasonCode)
		}
	default:
		return fmt.Errorf("%w: deletion audit event: unknown action %q", ErrInvalidDescriptor, e.Action)
	}
	if err := e.Target.Validate(); err != nil {
		return err
	}
	if e.ActorID == "" {
		return fmt.Errorf("%w: deletion audit event: actor ID is required", ErrInvalidDescriptor)
	}
	if e.StructureRevision < 0 {
		return fmt.Errorf("%w: deletion audit event: negative structure revision %d", ErrInvalidDescriptor, e.StructureRevision)
	}
	// The labels are singular count names, deliberately not storage identifiers.
	for _, count := range []struct {
		name  string
		value int
	}{
		{"application", e.Counts.Applications},
		{"environment", e.Counts.Environments},
		{"namespace", e.Counts.Namespaces},
		{"language", e.Counts.Languages},
		{"key", e.Counts.Keys},
		{"present value", e.Counts.PresentValues},
		{"missing value", e.Counts.MissingValues},
	} {
		if count.value < 0 {
			return fmt.Errorf("%w: deletion audit event: negative %s count %d", ErrInvalidDescriptor, count.name, count.value)
		}
	}
	return nil
}

// DeletionAuditHook is the audit-hook contract for deletion events (OPS-004).
// P1-010 defines the contract only: implementations are supplied by later
// tasks, and NO durable audit append happens here. Durable emission integrates
// with P1-005's AuditAppender in P7-006; large cascades write one parent
// event with counts, never millions of child rows.
type DeletionAuditHook interface {
	// RecordDeletionEvent records one deletion audit event. The event must
	// satisfy DeletionAuditEvent.Validate. The hook contract performs no
	// mutation of domain rows.
	RecordDeletionEvent(ctx context.Context, event DeletionAuditEvent) error
}

// DeletionAuditHookFunc adapts a function to the DeletionAuditHook contract.
type DeletionAuditHookFunc func(ctx context.Context, event DeletionAuditEvent) error

// RecordDeletionEvent implements DeletionAuditHook.
func (f DeletionAuditHookFunc) RecordDeletionEvent(ctx context.Context, event DeletionAuditEvent) error {
	return f(ctx, event)
}
