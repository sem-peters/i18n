package structure

import (
	"context"
	"errors"
	"fmt"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// Structure mutation commands. Every command carries the application the HTTP
// layer resolved through the reqscope gate (AuthorizeApplication for
// mutations), the operation-specific fields, and the API-008 idempotency key.
// The service re-authorizes the action against the resolved application as
// defense in depth before the idempotency primitive (ADR-0011 section 3).

// CreateEnvironmentCommand creates one environment appended to the linear
// order (DOM-006). Creation never copies values; the new environment starts
// with zero keys and zero value rows.
type CreateEnvironmentCommand struct {
	Application    domain.Application
	Slug           string
	DisplayName    string
	IdempotencyKey string
}

// UpdateEnvironmentCommand changes one environment's mutable display name
// (DOM-002). Slugs are immutable; display-name changes never advance the
// structure revision (DOM-011, ADR-0017).
type UpdateEnvironmentCommand struct {
	Application    domain.Application
	Slug           string
	DisplayName    string
	IdempotencyKey string
}

// ReorderEnvironmentsCommand sets the complete linear environment order
// (DOM-006, DOM-011). It changes future immediate-predecessor resolution and
// increments the structure revision, leaving exportStructureHash unchanged.
type ReorderEnvironmentsCommand struct {
	Application    domain.Application
	OrderedSlugs   []string
	IdempotencyKey string
}

// CreateNamespaceCommand creates one application-owned namespace (DOM-005)
// that automatically exists in every current and future environment.
type CreateNamespaceCommand struct {
	Application    domain.Application
	Slug           string
	DisplayName    string
	IdempotencyKey string
}

// UpdateNamespaceCommand changes one namespace's mutable display name
// (DOM-002).
type UpdateNamespaceCommand struct {
	Application    domain.Application
	Slug           string
	DisplayName    string
	IdempotencyKey string
}

// AddLanguageCommand adds one language to the ordered locale list (DOM-004).
// The locale is resolved against the ADR-0008 catalog when Custom is false;
// a custom locale carries a null mapping and an auto-translation warning.
type AddLanguageCommand struct {
	Application    domain.Application
	Locale         string
	Custom         bool
	IdempotencyKey string
}

// ReorderLanguagesCommand sets the complete ordered locale list (DOM-004,
// DOM-011). It changes display/export order and increments the structure
// revision.
type ReorderLanguagesCommand struct {
	Application    domain.Application
	OrderedLocales []string
	IdempotencyKey string
}

// SetSourceLocaleCommand reassigns the application default source locale
// (DOM-004). It increments the structure revision without changing
// exportStructureHash.
type SetSourceLocaleCommand struct {
	Application    domain.Application
	Locale         string
	IdempotencyKey string
}

// UpdateApplicationCommand changes one application's mutable display name
// (DOM-002). The slug is immutable.
type UpdateApplicationCommand struct {
	Application    domain.Application
	DisplayName    string
	IdempotencyKey string
}

// CreateEnvironment appends one environment to the application's linear order
// (DOM-006) with zero keys and values, advancing the structure revision in the
// same transaction. Authorization: application.manage (AUTH-003 "Manage
// application/environments").
func (s *Service) CreateEnvironment(ctx context.Context, actor Actor, cmd CreateEnvironmentCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if err := domain.ValidateSlug(cmd.Slug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment slug: %w", err))
	}
	if err := domain.ValidateDisplayName(cmd.DisplayName); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("display name: %w", err))
	}
	body, err := canonicalBody(map[string]any{"slug": cmd.Slug, "displayName": cmd.DisplayName})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("environment", cmd.Slug, "created")
	conflictSummary := buildSummary("environment", cmd.Slug, CodeResourceConflict)
	spec := mutationSpec{
		operation:      OperationCreateEnvironment,
		method:         "POST",
		route:          RouteEnvironments,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug},
		body:           body,
		action:         authz.ActionApplicationManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		// Duplicate pre-check (the no-content-write invariant): a READ inside
		// the ambient transaction classifies the common duplicate-slug case as
		// an honest recorded 409. EnvironmentStore.Create uses a plain INSERT,
		// so a concurrent insert racing this pre-check fires the unique
		// constraint inside Create; that race returns a non-nil error (roll
		// back + idempotency recovery) on BOTH backends, never a recorded
		// outcome, because the transaction may be poisoned on PostgreSQL
		// (SQLSTATE 25P02) — the same rule P2-013 applied to application
		// creation.
		if _, err := st.environments.Get(txCtx, applicationID, cmd.Slug); err == nil {
			return idempotency.Outcome{Status: 409, Summary: conflictSummary, Failure: &idempotency.Failure{Code: CodeResourceConflict}}, nil, nil
		} else if !errors.Is(err, domain.ErrEnvironmentNotFound) {
			return idempotency.Outcome{}, nil, err
		}
		if _, err := st.environments.Create(txCtx, applicationID, cmd.Slug, cmd.DisplayName); err != nil {
			return idempotency.Outcome{}, nil, err
		}
		return idempotency.Outcome{Status: 201, Summary: okSummary}, &AuditEvent{
			Action:          ActionEnvironmentCreated,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ResourceSlug:    cmd.Slug,
		}, nil
	})
}

// UpdateEnvironment changes one environment's display name. Authorization:
// application.manage.
func (s *Service) UpdateEnvironment(ctx context.Context, actor Actor, cmd UpdateEnvironmentCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if err := domain.ValidateSlug(cmd.Slug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment slug: %w", err))
	}
	if err := domain.ValidateDisplayName(cmd.DisplayName); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("display name: %w", err))
	}
	body, err := canonicalBody(map[string]any{"slug": cmd.Slug, "displayName": cmd.DisplayName})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("environment", cmd.Slug, "updated")
	spec := mutationSpec{
		operation:      OperationUpdateEnvironment,
		method:         "PATCH",
		route:          RouteEnvironment,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug, "environmentSlug": cmd.Slug},
		body:           body,
		action:         authz.ActionApplicationManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		// UpdateDisplayName reads the row first and raises
		// ErrEnvironmentNotFound BEFORE any content write, so the not-found
		// case is an honest recorded 404 through fail() (the no-content-write
		// invariant holds: only the no-op revision-row lock and a read
		// precede the error).
		if _, err := st.environments.UpdateDisplayName(txCtx, applicationID, cmd.Slug, cmd.DisplayName); err != nil {
			return fail(err, "environment", cmd.Slug)
		}
		return idempotency.Outcome{Status: 200, Summary: okSummary}, &AuditEvent{
			Action:          ActionEnvironmentUpdated,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ResourceSlug:    cmd.Slug,
		}, nil
	})
}

// ReorderEnvironments sets the complete linear environment order. Authorization:
// application.manage.
func (s *Service) ReorderEnvironments(ctx context.Context, actor Actor, cmd ReorderEnvironmentsCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if len(cmd.OrderedSlugs) == 0 {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environmentSlugs: %w", domain.ErrInvalidDescriptor))
	}
	seen := make(map[string]struct{}, len(cmd.OrderedSlugs))
	for index, slug := range cmd.OrderedSlugs {
		if err := domain.ValidateSlug(slug); err != nil {
			return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environmentSlugs[%d]: %w", index, err))
		}
		if _, duplicate := seen[slug]; duplicate {
			return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environmentSlugs[%d]: duplicate slug %q: %w", index, slug, domain.ErrInvalidDescriptor))
		}
		seen[slug] = struct{}{}
	}
	body, err := canonicalBody(map[string]any{"environmentSlugs": cmd.OrderedSlugs})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("environment", "", "reordered")
	spec := mutationSpec{
		operation:      OperationReorderEnvironments,
		method:         "PUT",
		route:          RouteEnvironmentOrder,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug},
		body:           body,
		action:         authz.ActionApplicationManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		// Reorder validates the requested set against the current order
		// (count, duplicates, membership) after the revision-row lock and a
		// read but BEFORE applyOrderTx, the first content write — so its
		// ErrInvalidDescriptor / ErrEnvironmentNotFound rejections are honest
		// recorded outcomes through fail().
		if err := st.environments.Reorder(txCtx, applicationID, cmd.OrderedSlugs); err != nil {
			return fail(err, "environment", "")
		}
		return idempotency.Outcome{Status: 200, Summary: okSummary}, &AuditEvent{
			Action:          ActionEnvironmentsReordered,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ChangeCounts:    map[string]string{"environments": fmt.Sprintf("%d", len(cmd.OrderedSlugs))},
		}, nil
	})
}

// CreateNamespace creates one application-owned namespace (DOM-005).
// Authorization: structure.manage (AUTH-003 "Manage namespaces/languages").
func (s *Service) CreateNamespace(ctx context.Context, actor Actor, cmd CreateNamespaceCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if err := domain.ValidateSlug(cmd.Slug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace slug: %w", err))
	}
	if err := domain.ValidateDisplayName(cmd.DisplayName); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("display name: %w", err))
	}
	body, err := canonicalBody(map[string]any{"slug": cmd.Slug, "displayName": cmd.DisplayName})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("namespace", cmd.Slug, "created")
	conflictSummary := buildSummary("namespace", cmd.Slug, CodeResourceConflict)
	spec := mutationSpec{
		operation:      OperationCreateNamespace,
		method:         "POST",
		route:          RouteNamespaces,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug},
		body:           body,
		action:         authz.ActionStructureManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		// Duplicate pre-check (no-content-write invariant), exactly like
		// CreateEnvironment: NamespaceStore.Add uses a plain INSERT, so the
		// common duplicate is classified by this read and any racing insert
		// rolls back + follows recovery rather than recording a poisoned
		// outcome.
		if _, err := st.namespaces.Get(txCtx, applicationID, cmd.Slug); err == nil {
			return idempotency.Outcome{Status: 409, Summary: conflictSummary, Failure: &idempotency.Failure{Code: CodeResourceConflict}}, nil, nil
		} else if !errors.Is(err, domain.ErrNamespaceNotFound) {
			return idempotency.Outcome{}, nil, err
		}
		if _, err := st.namespaces.Add(txCtx, applicationID, cmd.Slug, cmd.DisplayName); err != nil {
			return idempotency.Outcome{}, nil, err
		}
		return idempotency.Outcome{Status: 201, Summary: okSummary}, &AuditEvent{
			Action:          ActionNamespaceCreated,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ResourceSlug:    cmd.Slug,
		}, nil
	})
}

// UpdateNamespace changes one namespace's display name. Authorization:
// structure.manage.
func (s *Service) UpdateNamespace(ctx context.Context, actor Actor, cmd UpdateNamespaceCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if err := domain.ValidateSlug(cmd.Slug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace slug: %w", err))
	}
	if err := domain.ValidateDisplayName(cmd.DisplayName); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("display name: %w", err))
	}
	body, err := canonicalBody(map[string]any{"slug": cmd.Slug, "displayName": cmd.DisplayName})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("namespace", cmd.Slug, "updated")
	spec := mutationSpec{
		operation:      OperationUpdateNamespace,
		method:         "PATCH",
		route:          RouteNamespace,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug, "namespaceSlug": cmd.Slug},
		body:           body,
		action:         authz.ActionStructureManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		if _, err := st.namespaces.UpdateDisplayName(txCtx, applicationID, cmd.Slug, cmd.DisplayName); err != nil {
			return fail(err, "namespace", cmd.Slug)
		}
		return idempotency.Outcome{Status: 200, Summary: okSummary}, &AuditEvent{
			Action:          ActionNamespaceUpdated,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ResourceSlug:    cmd.Slug,
		}, nil
	})
}

// AddLanguage adds one language to the ordered locale list (DOM-004).
// Authorization: structure.manage. Catalog resolution (language_not_in_catalog,
// locale_use_catalog_entry) runs BEFORE the idempotency primitive, so those
// 400-class rejections never burn a ULID key — the same ordering P2-013
// applied to application creation.
func (s *Service) AddLanguage(ctx context.Context, actor Actor, cmd AddLanguageCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if err := domain.ValidateLocale(cmd.Locale); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("locale: %w", err))
	}
	// Catalog resolution precedes the idempotency flow (ADR-0011 section 3:
	// schema/validation precedes the scoped lookup). The LanguageStore
	// re-validates identically inside the transaction (defense in depth).
	if _, err := s.catalog.Resolve(cmd.Locale, cmd.Custom); err != nil {
		switch {
		case errors.Is(err, domain.ErrLanguageNotInCatalog):
			return MutationResult{}, newError(400, CodeLanguageNotInCatalog, err)
		case errors.Is(err, domain.ErrLocaleUseCatalogEntry):
			return MutationResult{}, newError(400, CodeLocaleUseCatalogEntry, err)
		default:
			return MutationResult{}, newError(400, CodeInvalidArgument, err)
		}
	}
	body, err := canonicalBody(map[string]any{"locale": cmd.Locale, "custom": cmd.Custom})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("language", cmd.Locale, "added")
	conflictSummary := buildSummary("language", cmd.Locale, CodeResourceConflict)
	spec := mutationSpec{
		operation:      OperationAddLanguage,
		method:         "POST",
		route:          RouteLanguages,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug},
		body:           body,
		action:         authz.ActionStructureManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		// Duplicate pre-check (no-content-write invariant): LanguageStore.Add
		// uses a plain INSERT, so the common duplicate-locale case is
		// classified by this read and any racing insert rolls back + follows
		// recovery rather than recording a poisoned outcome.
		languages, err := st.languages.ListForApplication(txCtx, applicationID)
		if err != nil {
			return idempotency.Outcome{}, nil, err
		}
		for _, language := range languages {
			if language.Locale == cmd.Locale {
				return idempotency.Outcome{Status: 409, Summary: conflictSummary, Failure: &idempotency.Failure{Code: CodeResourceConflict}}, nil, nil
			}
		}
		if _, err := st.languages.Add(txCtx, applicationID, cmd.Locale, cmd.Custom); err != nil {
			return idempotency.Outcome{}, nil, err
		}
		return idempotency.Outcome{Status: 201, Summary: okSummary}, &AuditEvent{
			Action:          ActionLanguageAdded,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ResourceSlug:    cmd.Locale,
		}, nil
	})
}

// ReorderLanguages sets the complete ordered locale list (DOM-004).
// Authorization: structure.manage.
func (s *Service) ReorderLanguages(ctx context.Context, actor Actor, cmd ReorderLanguagesCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if len(cmd.OrderedLocales) == 0 {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("locales: %w", domain.ErrInvalidDescriptor))
	}
	seen := make(map[string]struct{}, len(cmd.OrderedLocales))
	for index, locale := range cmd.OrderedLocales {
		if err := domain.ValidateLocale(locale); err != nil {
			return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("locales[%d]: %w", index, err))
		}
		if _, duplicate := seen[locale]; duplicate {
			return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("locales[%d]: duplicate locale %q: %w", index, locale, domain.ErrInvalidDescriptor))
		}
		seen[locale] = struct{}{}
	}
	body, err := canonicalBody(map[string]any{"locales": cmd.OrderedLocales})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("language", "", "reordered")
	spec := mutationSpec{
		operation:      OperationReorderLanguages,
		method:         "PUT",
		route:          RouteLanguageOrder,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug},
		body:           body,
		action:         authz.ActionStructureManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		if err := st.languages.Reorder(txCtx, applicationID, cmd.OrderedLocales); err != nil {
			return fail(err, "language", "")
		}
		return idempotency.Outcome{Status: 200, Summary: okSummary}, &AuditEvent{
			Action:          ActionLanguagesReordered,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ChangeCounts:    map[string]string{"languages": fmt.Sprintf("%d", len(cmd.OrderedLocales))},
		}, nil
	})
}

// SetSourceLocale reassigns the application default source locale (DOM-004).
// Authorization: structure.manage.
func (s *Service) SetSourceLocale(ctx context.Context, actor Actor, cmd SetSourceLocaleCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if err := domain.ValidateLocale(cmd.Locale); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("locale: %w", err))
	}
	body, err := canonicalBody(map[string]any{"locale": cmd.Locale})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("language", cmd.Locale, "source-set")
	spec := mutationSpec{
		operation:      OperationSetSourceLocale,
		method:         "PUT",
		route:          RouteSourceLocale,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug},
		body:           body,
		action:         authz.ActionStructureManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		// SetDefaultSource reads the language list and raises
		// ErrLanguageNotFound BEFORE any content write, so the not-found case
		// is an honest recorded 404 through fail().
		if err := st.languages.SetDefaultSource(txCtx, applicationID, cmd.Locale); err != nil {
			return fail(err, "language", cmd.Locale)
		}
		return idempotency.Outcome{Status: 200, Summary: okSummary}, &AuditEvent{
			Action:          ActionSourceLocaleSet,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ResourceSlug:    cmd.Locale,
		}, nil
	})
}

// UpdateApplication changes one application's display name (DOM-002).
// Authorization: application.manage (AUTH-003 "Manage application/environments").
func (s *Service) UpdateApplication(ctx context.Context, actor Actor, cmd UpdateApplicationCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	if err := domain.ValidateDisplayName(cmd.DisplayName); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("display name: %w", err))
	}
	body, err := canonicalBody(map[string]any{"displayName": cmd.DisplayName})
	if err != nil {
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	okSummary := buildSummary("application", cmd.Application.Slug, "updated")
	spec := mutationSpec{
		operation:      OperationUpdateApplication,
		method:         "PATCH",
		route:          RouteApplication,
		path:           map[string]string{"applicationSlug": cmd.Application.Slug},
		body:           body,
		action:         authz.ActionApplicationManage,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, cmd.Application, spec, func(txCtx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error) {
		// UpdateDisplayName reads the row first (ByID) and raises
		// ErrApplicationNotFound BEFORE any content write, so the not-found
		// case is an honest recorded 404 through fail().
		if _, err := st.applications.UpdateDisplayName(txCtx, applicationID, cmd.DisplayName); err != nil {
			return fail(err, "application", cmd.Application.Slug)
		}
		return idempotency.Outcome{Status: 200, Summary: okSummary}, &AuditEvent{
			Action:          ActionApplicationUpdated,
			ActorType:       string(actor.Subject.Kind),
			ActorID:         actor.Subject.ID,
			ApplicationSlug: cmd.Application.Slug,
			ResourceSlug:    cmd.Application.Slug,
		}, nil
	})
}
