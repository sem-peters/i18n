package domain

import "context"

// This file declares the consumer-owned port interfaces for P1-007
// (languages), P1-008 (namespaces), and P1-009 (environments). P1-006 owns
// the declarations and the pure descriptors they exchange; the behavioral
// implementations arrive in those later tasks. Declaring the ports here keeps
// consumers (for example the P1-008 virtual projector, which must consume
// only P1-006 descriptors plus synthetic locale input and not P1-007
// service/files) decoupled from the implementations.
//
// All ports are keyed by application ID — the stable storage identity — and
// return the shared pure descriptors, which are virtual-only and create no
// environment_languages/environment_namespaces rows, physical missing-value
// shell rows, or empty-shell key rows. Unknown applications must return
// ErrApplicationNotFound.

// LanguagePort is the consumer-owned port declaration for P1-007
// (application-owned languages, DOM-004). It exposes the application's
// ordered locale list with its default source locale as a pure descriptor.
// P1-007 implements it over the application_languages table; P1-008 and
// P1-009 consume it for virtual-only projections.
type LanguagePort interface {
	// OrderedLocales returns the application's ordered locale list and
	// default source locale.
	OrderedLocales(ctx context.Context, applicationID string) (OrderedLocales, error)
}

// NamespacePort is the consumer-owned port declaration for P1-008
// (application-owned namespaces, DOM-005). It exposes the application's
// namespace slugs as a pure ASCII-sorted descriptor. P1-008 implements it
// over the application_namespaces table.
type NamespacePort interface {
	// NamespaceSlugs returns the application's namespace slugs sorted
	// ascending by ASCII byte order.
	NamespaceSlugs(ctx context.Context, applicationID string) (NamespaceSlugs, error)
}

// EnvironmentPort is the consumer-owned port declaration for P1-009 (linear
// environments, DOM-006). It exposes the application's environment identity
// and linear order as a pure descriptor, including immediate-predecessor
// resolution. P1-009 implements it over the environments table.
type EnvironmentPort interface {
	// EnvironmentOrder returns the application's linear environment order.
	EnvironmentOrder(ctx context.Context, applicationID string) (EnvironmentLinearOrder, error)
}
