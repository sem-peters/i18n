package applications

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// maxSummaryResourceIDBytes is the published resourceId maxLength of the
// mutation-result-v1 result and idempotent-replay-v1 summary objects
// (docs/contract/schemas/mutation-result-v1.schema.json,
// idempotent-replay-v1.schema.json). The application slug is bounded by the
// ADR-0006 grammar (≤32 bytes), so the readable form always fits; the
// boundResourceID compact form is retained as the single emission choke
// point exactly like internal/translations established (P2-009 round-1 F1).
const maxSummaryResourceIDBytes = 128

// boundResourceID keeps one summary resourceId within the published
// maxLength:128. The readable form is kept when it fits; longer identities
// collapse to the compact deterministic form
// "<resourceType>.<sha256 hex of the full identity>", which is stable across
// replays (the recorded summary is replayed byte-identical) and distinct for
// distinct identities (256-bit hash).
func boundResourceID(resourceType, full string) string {
	if len(full) <= maxSummaryResourceIDBytes {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	prefix := resourceType + "."
	hexFull := hex.EncodeToString(sum[:])
	if len(prefix)+len(hexFull) <= maxSummaryResourceIDBytes {
		return prefix + hexFull
	}
	// Defensive (P2-013 round-1 quality M5, round-2 quality M1): the
	// published resourceType pattern bounds the type to 64 bytes, so the
	// compact form always fits. Guard against a negative slice bound if a
	// future type ever exceeds the limit — fall back to the bare hash
	// (64 chars, always within the 128-byte limit) rather than panicking.
	// The round-1 guard sliced hexFull[:maxSummaryResourceIDBytes] which
	// itself panicked (hexFull is 64 chars, the limit is 128); the round-2
	// fix returns the bare hash.
	if len(prefix) >= maxSummaryResourceIDBytes {
		return hexFull
	}
	return prefix + hexFull[:maxSummaryResourceIDBytes-len(prefix)]
}

// buildSummary renders the bounded non-secret canonical result summary over
// the closed idempotent-replay-v1 field set {resourceType, resourceId,
// state}. The common-v1 changeCounts field names (createdKeys,
// modifiedValues, ...) are translation-grid-centric and do not describe
// application structure creation truthfully, so the object is omitted
// rather than emitting counts that could be false — the same rule
// internal/translations applies to operations without a truthful count
// signal (ADR-0036 section 6). revisionVector is omitted for the same
// reason P2-009 recorded: the closed common-v1 revisionVector requires a
// full contentRevision/structureRevision/exportStructureHash triple, and
// fabrication would put false data on the wire.
func buildSummary(resourceType, resourceID, state string) []byte {
	document := map[string]any{
		"resourceType": resourceType,
		"state":        state,
	}
	if resourceID != "" {
		document["resourceId"] = boundResourceID(resourceType, resourceID)
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		// The document is a fixed flat structure of strings, so a marshal
		// failure is a programmer error. Fall back to a hardcoded minimal
		// VALID canonical summary rather than ignoring a second error.
		return []byte(`{"resourceType":"application","state":"summary_error"}`)
	}
	return raw
}

// stores bundles the domain stores constructed over one handler
// transaction, so the full aggregate mutation and its completed idempotency
// record commit atomically (ADR-0011 section 4).
type stores struct {
	applications *domain.ApplicationStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	memberships  *domain.MembershipStore
}

// storesOver builds the domain stores over the ambient handler transaction.
// Every store joins the ambient transaction through the domain
// ambient-transaction pattern (storeTx detects the *sql.Tx handle), so the
// entire aggregate — application row, revision metadata, languages,
// namespaces, environments, membership, and grants — commits or rolls back
// as one unit with the completed idempotency record.
//
// The user lookup port bound into the GrantStore and MembershipStore reads
// through the ambient transaction (via Service.userByIDTx), NOT through the
// pool. A pool-backed read inside the DoTx handler would acquire a second
// pool connection and deadlock when the pool is exhausted (P2-013 round-1
// PERF MAJOR-1: with MaxOpenConns(1) the create blocks until the context
// deadline while the transaction holds the only connection, then returns
// 503 idempotency_recovery_required with the key poisoned).
func (s *Service) storesOver(tx *sql.Tx) stores {
	txUsers := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		return s.userByIDTx(ctx, tx, id)
	})
	grants := domain.NewGrantStore(tx, s.rebind, txUsers, s.storeOpts...)
	return stores{
		applications: domain.NewApplicationStore(tx, s.rebind, s.storeOpts...),
		languages:    domain.NewLanguageStore(tx, s.rebind, s.catalog, s.storeOpts...),
		namespaces:   domain.NewNamespaceStore(tx, s.rebind, s.storeOpts...),
		environments: domain.NewEnvironmentStore(tx, s.rebind, s.storeOpts...),
		memberships:  domain.NewMembershipStore(tx, s.rebind, grants, txUsers, s.storeOpts...),
	}
}

// Creation item caps (P2-013 round-1 PERF MAJOR-2a). The OpenAPI
// ApplicationCreate schema previously had NO maxItems on languages,
// namespaces, or environments — the only bound was the 1 MiB request body,
// so a ~19k-namespace body meant ~57k round-trips inside one held
// transaction. These caps bound the per-item work; they are mirrored as
// maxItems in the OpenAPI schema. The values accommodate every realistic
// application (the predefined catalog is far smaller than 64 locales) while
// bounding the worst-case aggregate cost.
const (
	// MaxCreateLanguages bounds the languages array of one creation request.
	MaxCreateLanguages = 64
	// MaxCreateNamespaces bounds the namespaces array of one creation request.
	MaxCreateNamespaces = 256
	// MaxCreateEnvironments bounds the environments array of one creation request.
	MaxCreateEnvironments = 256
)

// validateCommand performs the grant-independent request-shape validation
// of one creation command BEFORE the idempotency flow (ADR-0011 section 3:
// schema validation precedes the scoped lookup). A malformed request is a
// 400-class *Error and never reaches the idempotency primitive, so it never
// burns a ULID key. The HTTP layer repeats this validation before the
// authorization gate so every malformed-request 400 is grant-independent
// (ADR-0030 round-1 F1); this pass is defense in depth for non-HTTP
// callers.
func validateCommand(cmd CreateApplicationCommand) error {
	if err := domain.ValidateSlug(cmd.Slug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("application slug: %w", err))
	}
	if err := domain.ValidateDisplayName(cmd.DisplayName); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("display name: %w", err))
	}
	if len(cmd.Languages) == 0 {
		return newError(400, CodeInvalidArgument, fmt.Errorf("languages: %w", domain.ErrNoLanguages))
	}
	if len(cmd.Languages) > MaxCreateLanguages {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("languages: %d exceeds the %d-item limit", len(cmd.Languages), MaxCreateLanguages))
	}
	if len(cmd.Namespaces) > MaxCreateNamespaces {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("namespaces: %d exceeds the %d-item limit", len(cmd.Namespaces), MaxCreateNamespaces))
	}
	if len(cmd.Environments) > MaxCreateEnvironments {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("environments: %d exceeds the %d-item limit", len(cmd.Environments), MaxCreateEnvironments))
	}
	seenLocales := make(map[string]struct{}, len(cmd.Languages))
	for index, language := range cmd.Languages {
		if err := domain.ValidateLocale(language.Locale); err != nil {
			return newError(400, CodeInvalidArgument, fmt.Errorf("languages[%d]: %w", index, err))
		}
		if _, duplicate := seenLocales[language.Locale]; duplicate {
			return newError(400, CodeInvalidArgument,
				fmt.Errorf("languages[%d]: duplicate locale %q: %w", index, language.Locale, domain.ErrInvalidDescriptor))
		}
		seenLocales[language.Locale] = struct{}{}
	}
	if err := domain.ValidateLocale(cmd.SourceLocale); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("source locale: %w", err))
	}
	if _, ok := seenLocales[cmd.SourceLocale]; !ok {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("source locale %q is not in the language list: %w", cmd.SourceLocale, domain.ErrInvalidDescriptor))
	}
	seenNamespaces := make(map[string]struct{}, len(cmd.Namespaces))
	for index, namespace := range cmd.Namespaces {
		if err := domain.ValidateSlug(namespace.Slug); err != nil {
			return newError(400, CodeInvalidArgument, fmt.Errorf("namespaces[%d] slug: %w", index, err))
		}
		if err := domain.ValidateDisplayName(namespace.DisplayName); err != nil {
			return newError(400, CodeInvalidArgument, fmt.Errorf("namespaces[%d] display name: %w", index, err))
		}
		if _, duplicate := seenNamespaces[namespace.Slug]; duplicate {
			return newError(400, CodeInvalidArgument,
				fmt.Errorf("namespaces[%d]: duplicate slug %q: %w", index, namespace.Slug, domain.ErrInvalidDescriptor))
		}
		seenNamespaces[namespace.Slug] = struct{}{}
	}
	seenEnvironments := make(map[string]struct{}, len(cmd.Environments))
	for index, environment := range cmd.Environments {
		if err := domain.ValidateSlug(environment.Slug); err != nil {
			return newError(400, CodeInvalidArgument, fmt.Errorf("environments[%d] slug: %w", index, err))
		}
		if err := domain.ValidateDisplayName(environment.DisplayName); err != nil {
			return newError(400, CodeInvalidArgument, fmt.Errorf("environments[%d] display name: %w", index, err))
		}
		if _, duplicate := seenEnvironments[environment.Slug]; duplicate {
			return newError(400, CodeInvalidArgument,
				fmt.Errorf("environments[%d]: duplicate slug %q: %w", index, environment.Slug, domain.ErrInvalidDescriptor))
		}
		seenEnvironments[environment.Slug] = struct{}{}
	}
	return nil
}

// validateCatalog resolves every requested language against the ADR-0008
// catalog BEFORE the idempotency flow, so a non-catalog non-custom locale
// (language_not_in_catalog) and a custom tag exactly equal to a catalog
// entry (locale_use_catalog_entry) are 400-class rejections that never burn
// a ULID key. The LanguageStore re-validates identically inside the
// transaction (defense in depth).
func (s *Service) validateCatalog(cmd CreateApplicationCommand) error {
	for index, language := range cmd.Languages {
		if _, err := s.catalog.Resolve(language.Locale, language.Custom); err != nil {
			switch {
			case errors.Is(err, domain.ErrLanguageNotInCatalog):
				return newError(400, CodeLanguageNotInCatalog,
					fmt.Errorf("languages[%d]: %w", index, err))
			case errors.Is(err, domain.ErrLocaleUseCatalogEntry):
				return newError(400, CodeLocaleUseCatalogEntry,
					fmt.Errorf("languages[%d]: %w", index, err))
			default:
				return newError(400, CodeInvalidArgument, fmt.Errorf("languages[%d]: %w", index, err))
			}
		}
	}
	return nil
}

// createBody builds the canonical JSON body representation for the creation
// payload hash, so the API-008 payload hash changes when any request field
// changes (a reused key with a different payload is a 409 payload mismatch,
// never a silent re-creation).
func createBody(cmd CreateApplicationCommand, ownerUserID string) (idempotency.Body, error) {
	languages := make([]any, 0, len(cmd.Languages))
	for _, language := range cmd.Languages {
		languages = append(languages, map[string]any{
			"locale": language.Locale,
			"custom": language.Custom,
		})
	}
	namespaces := make([]any, 0, len(cmd.Namespaces))
	for _, namespace := range cmd.Namespaces {
		namespaces = append(namespaces, map[string]any{
			"slug":        namespace.Slug,
			"displayName": namespace.DisplayName,
		})
	}
	environments := make([]any, 0, len(cmd.Environments))
	for _, environment := range cmd.Environments {
		environments = append(environments, map[string]any{
			"slug":        environment.Slug,
			"displayName": environment.DisplayName,
		})
	}
	document := map[string]any{
		"slug":         cmd.Slug,
		"displayName":  cmd.DisplayName,
		"sourceLocale": cmd.SourceLocale,
		"languages":    languages,
		"namespaces":   namespaces,
		"environments": environments,
		"ownerUserId":  ownerUserID,
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		return idempotency.Body{}, fmt.Errorf("canonical create body: %w", err)
	}
	payloadHash, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		return idempotency.Body{}, err
	}
	return idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: payloadHash,
	}, nil
}

// CreateApplication creates one application with its full explicit aggregate
// in ONE transaction (DOM-003): the application row and revision metadata,
// every requested language with the default source, every requested
// namespace, every requested environment, and the initial Owner's membership
// plus full application-level grant set. No implicit resources are created.
//
// Authorization (AUTH-010, RD-002): only the instance-administrator marker
// satisfies application.create, decided by the engine BEFORE the idempotency
// primitive on every call — a marker revocation denies a replay immediately
// and authorization failures are never recorded. Application access
// administrators (access.manage holders) hold no instance powers and are
// denied; API-key subjects never hold instance powers.
//
// API-008: the creation executes through the shared idempotency primitive
// with the INSTANCE application-scope segment (the application does not
// exist yet, so no application-scoped uniqueness is possible — the same
// "instance" scope the identity logout flow uses). The same key and payload
// single-flight then replay the original status and bounded non-secret
// summary; the same key with a different payload returns 409; an expired key
// returns 410 without re-execution.
//
// A duplicate slug records a 409 known-failure outcome (replayed on retry);
// an unknown initial-owner user records a 404 known-failure outcome. Both
// are recorded only because the failing check fires BEFORE any content
// write: the user-existence lookup and the slug-existence pre-check are the
// FIRST steps inside the handler (before the application INSERT). A
// concurrent insert racing the slug pre-check fires the unique constraint
// inside the ambient transaction; that race rolls back and follows
// idempotency recovery on both backends (the transaction may be poisoned on
// PostgreSQL, SQLSTATE 25P02, so recording is not honest there) — see the
// step-1 comment. Any failure after the first content write is an
// infrastructure failure that rolls the transaction back and follows
// idempotency recovery — never a recorded outcome (the no-content-write
// invariant internal/translations documents for its own mutate functions,
// ADR-0011 section 4).
func (s *Service) CreateApplication(ctx context.Context, actor Actor, cmd CreateApplicationCommand) (CreateApplicationResult, error) {
	if err := actor.Validate(); err != nil {
		return CreateApplicationResult{}, err
	}
	if err := validateCommand(cmd); err != nil {
		return CreateApplicationResult{}, err
	}
	if err := s.validateCatalog(cmd); err != nil {
		return CreateApplicationResult{}, err
	}
	// The initial Owner defaults to the creator (DOM-003). The creator must
	// be a user subject: API-key subjects never hold instance powers
	// (AUTH-010), so the engine denies them before this point — but the
	// default-owner resolution requires a user ID either way, and an
	// api-key subject ID is not a user directory key.
	ownerUserID := cmd.InitialOwnerUserID
	if ownerUserID == "" {
		if actor.Subject.Kind != authz.SubjectUser {
			return CreateApplicationResult{}, newError(403, CodePermissionDenied,
				fmt.Errorf("action %q denied (api-key subjects cannot be initial owners)", authz.ActionCreateApplication))
		}
		ownerUserID = actor.Subject.ID
	}
	// Authorization BEFORE the idempotency primitive (ADR-0011 section 3).
	if err := s.authorizeInstance(ctx, actor, authz.ActionCreateApplication); err != nil {
		return CreateApplicationResult{}, err
	}
	body, err := createBody(cmd, ownerUserID)
	if err != nil {
		// The body document is a fixed shape built from already-validated
		// inputs, so a marshal/hash failure is a server-side
		// contract-construction bug, not client input: 500, not 400.
		return CreateApplicationResult{}, newError(500, CodeInternalError, fmt.Errorf("create body: %w", err))
	}
	payloadHash, err := idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        OperationCreateApplication,
		ApplicationScope: "instance",
		Target: idempotency.Target{
			Method: "POST",
			Route:  RouteApplications,
			Path:   map[string]string{},
		},
		Body: body,
	})
	if err != nil {
		return CreateApplicationResult{}, newError(500, CodeInternalError, fmt.Errorf("build payload hash: %w", err))
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        OperationCreateApplication,
		ApplicationScope: "instance",
	}, cmd.IdempotencyKey, payloadHash)
	if err != nil {
		return CreateApplicationResult{}, mapIdempotencyError(err)
	}

	resourceID := cmd.Slug
	// Summary states follow the P2-009 convention (ADR-0036 section 6): the
	// success state is the operation's success word ("created"); a recorded
	// failure's state carries the stable service-level failure code (the
	// same value the Failure.Code carries), so the recorded summary's state
	// and the replay envelope's failure.code agree at the service level
	// before the HTTP layer maps failure.code onto the contract registry.
	okSummary := buildSummary("application", resourceID, "created")
	conflictSummary := buildSummary("application", resourceID, CodeApplicationConflict)
	notFoundSummary := buildSummary("application", resourceID, CodeUserNotFound)

	var created domain.Application
	var structureRevision int64
	result, err := s.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		st := s.storesOver(tx)
		// 0. Verify the initial Owner exists BEFORE any content write, so
		//    a missing user records an honest 404 known-failure outcome
		//    (the no-content-write invariant: a recorded outcome commits
		//    the ambient transaction, which is only honest when the
		//    failing check made no content or revision write). The lookup
		//    reads through the AMBIENT TRANSACTION (via userByIDTx with
		//    the tx handle), not the pool — a pool-backed read here would
		//    acquire a second pool connection and deadlock when the pool
		//    is exhausted (P2-013 round-1 PERF MAJOR-1). The
		//    application_memberships foreign key remains the integrity
		//    backstop against a concurrent delete between this check and
		//    the membership insert. The completed-record lookup precedes
		//    this check (ADR-0011 section 3), so an own-commit retry
		//    replays the original outcome without re-checking user
		//    existence.
		if _, err := s.userByIDTx(txCtx, tx, ownerUserID); err != nil {
			if errors.Is(err, domain.ErrUserNotFound) {
				return idempotency.Outcome{
					Status:  404,
					Summary: notFoundSummary,
					Failure: &idempotency.Failure{Code: CodeUserNotFound},
				}, nil
			}
			return idempotency.Outcome{}, err
		}
		// 1. The application row + revision metadata. The slug-existence
		//    pre-check runs FIRST (a read inside the ambient transaction,
		//    before any content write), so the common duplicate-slug case
		//    records an honest 409 known-failure outcome. The pre-check is
		//    load-bearing for PostgreSQL: ApplicationStore.Create uses a
		//    plain INSERT (the P1-006 primitive predates the ADR-0031 §5
		//    ON CONFLICT DO NOTHING pattern the role/membership/grant
		//    stores use), and a raised unique violation aborts the ambient
		//    DoTx transaction (SQLSTATE 25P02), which would poison the
		//    completed-record write. A concurrent insert racing between
		//    the pre-check and the INSERT still fires the unique
		//    constraint; that race is returned as a non-nil error (roll
		//    back + idempotency recovery) on BOTH backends for consistent
		//    behavior, never as a recorded outcome — the transaction may
		//    be poisoned on PostgreSQL, so recording is not honest there.
		if _, err := st.applications.BySlug(txCtx, cmd.Slug); err == nil {
			return idempotency.Outcome{
				Status:  409,
				Summary: conflictSummary,
				Failure: &idempotency.Failure{Code: CodeApplicationConflict},
			}, nil
		} else if !errors.Is(err, domain.ErrApplicationNotFound) {
			return idempotency.Outcome{}, err
		}
		application, err := st.applications.Create(txCtx, cmd.Slug, cmd.DisplayName)
		if err != nil {
			// The pre-check above classified the common duplicate case; a
			// residual ErrDuplicateApplicationSlug is the concurrent-insert
			// race, which rolls back and follows recovery (see the
			// pre-check comment).
			return idempotency.Outcome{}, err
		}
		created = application
		// Per-item lock/count overhead (P2-013 round-1 PERF MAJOR-2c):
		// each languages.Add, namespaces.Add, and environments.Create call
		// takes the revision-row lock (a no-op UPDATE that serializes
		// concurrent mutators) and reads the current row count/MAX position
		// before inserting. In the creation context these reads are
		// redundant — the application row was INSERTed earlier in this same
		// transaction, so no concurrent mutator can exist, and positions are
		// known from request order (0, 1, 2, ...). They are retained because
		// the domain primitives are shared with the general-purpose mutation
		// endpoints (P2-009 translationapi, P2-011 namespaces, P2-012
		// environments) where concurrent modification IS possible and the
		// lock/count reads are load-bearing for correctness. Creating
		// creation-specific variants that skip these reads was considered
		// and deferred: the item caps (MaxCreateLanguages=64,
		// MaxCreateNamespaces=256, MaxCreateEnvironments=256) bound the
		// worst-case overhead, and the creation path is not the latency-
		// sensitive path (it runs once per application, not per translation
		// write). The redundant-RT eliminations that were safe without
		// domain-primitive changes are applied: batch grant INSERTs (9→1),
		// skipped requireApplication/requireUser in DesignateInitialOwnerVerified,
		// and derived final structure revision (no SELECT).
		// 2. Every explicitly requested language. The first language added
		//    becomes the default source automatically (P1-007); when the
		//    requested source locale is a later language, reassign it.
		for _, language := range cmd.Languages {
			if _, err := st.languages.Add(txCtx, application.ID, language.Locale, language.Custom); err != nil {
				return idempotency.Outcome{}, err
			}
		}
		if cmd.SourceLocale != cmd.Languages[0].Locale {
			if err := st.languages.SetDefaultSource(txCtx, application.ID, cmd.SourceLocale); err != nil {
				return idempotency.Outcome{}, err
			}
		}
		// 3. Every explicitly requested namespace (DOM-005).
		for _, namespace := range cmd.Namespaces {
			if _, err := st.namespaces.Add(txCtx, application.ID, namespace.Slug, namespace.DisplayName); err != nil {
				return idempotency.Outcome{}, err
			}
		}
		// 4. Every explicitly requested environment (DOM-006). Creation
		//    never copies values.
		for _, environment := range cmd.Environments {
			if _, err := st.environments.Create(txCtx, application.ID, environment.Slug, environment.DisplayName); err != nil {
				return idempotency.Outcome{}, err
			}
		}
		// 5. The initial Owner: membership + full application grant set in
		//    the same transaction (P1-006 DesignateInitialOwner). The user
		//    is already known to exist from step 0; the foreign key is the
		//    integrity backstop. Any residual error here is infrastructure
		//    (or a concurrent-delete race the FK caught), which rolls back
		//    and follows recovery — never a recorded outcome, because
		//    content writes preceded it. DesignateInitialOwnerVerified
		//    skips the redundant requireApplication/requireUser reads (both
		//    already verified inside this same transaction) and writes the
		//    nine grants as one multi-row INSERT (P2-013 round-1 PERF
		//    MAJOR-2b).
		if _, err := st.memberships.DesignateInitialOwnerVerified(txCtx, application.ID, ownerUserID); err != nil {
			return idempotency.Outcome{}, err
		}
		// The final structure revision is derived rather than read back
		// (P2-013 round-1 PERF MAJOR-2b): the creation aggregate runs inside
		// one ambient transaction with no concurrent mutators possible (the
		// application row was INSERTed earlier in this same transaction), so
		// every revision advance is known deterministically. Each
		// languages.Add, namespaces.Add, and environments.Create advances the
		// structure revision by exactly one; SetDefaultSource advances it by
		// one more when the requested source differs from the first language
		// (the first language is auto-default, so the reassignment always
		// changes the default and always advances). DesignateInitialOwner
		// does not advance the structure revision. The derived value equals
		// what applications.Revisions would return; the SELECT is eliminated.
		structureRevision = domain.InitialStructureRevision +
			int64(len(cmd.Languages)) +
			int64(len(cmd.Namespaces)) +
			int64(len(cmd.Environments))
		if cmd.SourceLocale != cmd.Languages[0].Locale {
			structureRevision++
		}
		return idempotency.Outcome{Status: 201, Summary: okSummary}, nil
	})
	if err != nil {
		return CreateApplicationResult{}, mapIdempotencyError(err)
	}

	// Audit evidence is emitted only for a committed first execution.
	// Replays never re-emit.
	if !result.Replayed && result.Status < 400 {
		grants := domain.FullApplicationGrantScopes()
		createdEvent := AuditEvent{
			Action:            ActionApplicationCreated,
			ActorType:         string(actor.Subject.Kind),
			ActorID:           actor.Subject.ID,
			ApplicationSlug:   cmd.Slug,
			StructureRevision: structureRevision,
			ChangeCounts: map[string]string{
				"languages":    fmt.Sprintf("%d", len(cmd.Languages)),
				"namespaces":   fmt.Sprintf("%d", len(cmd.Namespaces)),
				"environments": fmt.Sprintf("%d", len(cmd.Environments)),
			},
			IdempotencyKey: cmd.IdempotencyKey,
		}
		s.audit.RecordAudit(ctx, createdEvent)
		ownerEvent := AuditEvent{
			Action:            ActionInitialOwnerDesignated,
			ActorType:         string(actor.Subject.Kind),
			ActorID:           actor.Subject.ID,
			ApplicationSlug:   cmd.Slug,
			OwnerUserID:       ownerUserID,
			StructureRevision: structureRevision,
			ChangeCounts: map[string]string{
				"grants": fmt.Sprintf("%d", len(grants)),
			},
			IdempotencyKey: cmd.IdempotencyKey,
		}
		s.audit.RecordAudit(ctx, ownerEvent)
	}
	// Domain fields are populated ONLY on a committed first-execution
	// success. A replay returns the original status and bounded summary
	// without re-reading domain state (API-008 replays the original result,
	// never a re-execution), and a recorded failure committed no domain
	// state — so both fields are zero on replay and on failure (P2-013
	// round-1 quality M1: the fields were previously populated
	// unconditionally, violating the documented "zero on replay" contract).
	var resultApplication domain.Application
	var resultOwnerUserID string
	if !result.Replayed && result.Status < 400 {
		resultApplication = created
		resultOwnerUserID = ownerUserID
	}
	return CreateApplicationResult{
		Status:             result.Status,
		Summary:            result.Summary,
		Code:               result.Record.FailureCode,
		Replayed:           result.Replayed,
		Application:        resultApplication,
		InitialOwnerUserID: resultOwnerUserID,
		Record: MutationRecordMeta{
			IdempotencyKey:    result.Record.KeyText,
			PayloadHash:       result.PayloadHash,
			CompletedAt:       result.Record.CompletedAt,
			ExpiresAt:         result.Record.ExpiresAt,
			FailureRetryable:  result.Record.FailureRetryable,
			FailureRetryAfter: result.Record.FailureRetryAfter,
		},
	}, nil
}
