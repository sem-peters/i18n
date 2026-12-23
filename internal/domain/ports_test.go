package domain

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// stubLanguagePort is a P1-007-shaped stub used to prove the consumer port
// declaration is implementable and exchanges the shared pure descriptors.
type stubLanguagePort struct {
	locales OrderedLocales
	err     error
}

func (s stubLanguagePort) OrderedLocales(ctx context.Context, applicationID string) (OrderedLocales, error) {
	return s.locales, s.err
}

// stubNamespacePort is a P1-008-shaped stub.
type stubNamespacePort struct {
	slugs NamespaceSlugs
	err   error
}

func (s stubNamespacePort) NamespaceSlugs(ctx context.Context, applicationID string) (NamespaceSlugs, error) {
	return s.slugs, s.err
}

// stubEnvironmentPort is a P1-009-shaped stub.
type stubEnvironmentPort struct {
	order EnvironmentLinearOrder
	err   error
}

func (s stubEnvironmentPort) EnvironmentOrder(ctx context.Context, applicationID string) (EnvironmentLinearOrder, error) {
	return s.order, s.err
}

// Compile-time proof that the stubs satisfy the consumer port declarations.
var (
	_ LanguagePort    = stubLanguagePort{}
	_ NamespacePort   = stubNamespacePort{}
	_ EnvironmentPort = stubEnvironmentPort{}
)

// TestConsumerPortDeclarations pins the port method sets: each declaration
// exposes exactly the descriptor exchange P1-007/P1-008/P1-009 need, so the
// ports cannot silently grow implementation semantics into P1-006.
func TestConsumerPortDeclarations(t *testing.T) {
	t.Parallel()
	for name, port := range map[string]any{
		"LanguagePort":    stubLanguagePort{},
		"NamespacePort":   stubNamespacePort{},
		"EnvironmentPort": stubEnvironmentPort{},
	} {
		portType := reflect.TypeOf(port)
		if portType.NumMethod() != 1 {
			t.Errorf("%s has %d methods, want exactly 1 descriptor exchange", name, portType.NumMethod())
		}
	}
	languageType := reflect.TypeOf((*LanguagePort)(nil)).Elem()
	if languageType.NumMethod() != 1 || languageType.Method(0).Name != "OrderedLocales" {
		t.Errorf("LanguagePort methods = %v, want exactly OrderedLocales", languageType)
	}
	namespaceType := reflect.TypeOf((*NamespacePort)(nil)).Elem()
	if namespaceType.NumMethod() != 1 || namespaceType.Method(0).Name != "NamespaceSlugs" {
		t.Errorf("NamespacePort methods = %v, want exactly NamespaceSlugs", namespaceType)
	}
	environmentType := reflect.TypeOf((*EnvironmentPort)(nil)).Elem()
	if environmentType.NumMethod() != 1 || environmentType.Method(0).Name != "EnvironmentOrder" {
		t.Errorf("EnvironmentPort methods = %v, want exactly EnvironmentOrder", environmentType)
	}
}

// TestConsumerPortGolden is the shared-descriptor and consumer-port golden:
// the three ports plus environment-local key input assemble the virtual-only
// projection input that P1-008/P1-009 consume — environment identity +
// application ordered locales + application namespaces sorted ASCII by slug +
// only environment-local keys supplied as input — with no database involved.
func TestConsumerPortGolden(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	applicationID := "01JZZZ000000000000000000001"

	locales, err := NewOrderedLocales([]string{"en", "de", "pt-BR"}, "en")
	if err != nil {
		t.Fatalf("NewOrderedLocales: %v", err)
	}
	namespaces, err := NewNamespaceSlugs([]string{"billing", "app", "a-1"})
	if err != nil {
		t.Fatalf("NewNamespaceSlugs: %v", err)
	}
	order, err := NewEnvironmentLinearOrder([]EnvironmentIdentity{
		{Slug: "dev", DisplayName: "Development", Position: 0},
		{Slug: "prod", DisplayName: "Production", Position: 1},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentLinearOrder: %v", err)
	}
	keys, err := NewEnvironmentKeyInputs([]EnvironmentLocalKeyInput{
		{EnvironmentSlug: "dev", NamespaceSlug: "app", Key: "hello"},
		{EnvironmentSlug: "dev", NamespaceSlug: "billing", Key: "invoice.title"},
	})
	if err != nil {
		t.Fatalf("NewEnvironmentKeyInputs: %v", err)
	}

	language := stubLanguagePort{locales: locales}
	namespace := stubNamespacePort{slugs: namespaces}
	environment := stubEnvironmentPort{order: order}

	gotLocales, err := language.OrderedLocales(ctx, applicationID)
	if err != nil {
		t.Fatalf("LanguagePort.OrderedLocales: %v", err)
	}
	gotNamespaces, err := namespace.NamespaceSlugs(ctx, applicationID)
	if err != nil {
		t.Fatalf("NamespacePort.NamespaceSlugs: %v", err)
	}
	gotOrder, err := environment.EnvironmentOrder(ctx, applicationID)
	if err != nil {
		t.Fatalf("EnvironmentPort.EnvironmentOrder: %v", err)
	}

	// Golden: the assembled projection input for the "dev" environment.
	environmentIdentity, ok := gotOrder.BySlug("dev")
	if !ok {
		t.Fatal("dev environment missing from the order descriptor")
	}
	input := projectionInput{
		Environment: environmentIdentity,
		Locales:     gotLocales,
		Namespaces:  gotNamespaces,
		Keys:        keys,
	}
	if input.Environment.Slug != "dev" || input.Environment.Position != 0 {
		t.Errorf("environment identity = %+v", input.Environment)
	}
	if got := input.Locales.Locales(); !reflect.DeepEqual(got, []string{"en", "de", "pt-BR"}) {
		t.Errorf("ordered locales = %v, want application order preserved", got)
	}
	if input.Locales.DefaultSource() != "en" {
		t.Errorf("default source = %q, want en", input.Locales.DefaultSource())
	}
	// Namespaces are ASCII-sorted by slug regardless of input order.
	if got := input.Namespaces.Slugs(); !reflect.DeepEqual(got, []string{"a-1", "app", "billing"}) {
		t.Errorf("namespace slugs = %v, want ASCII-sorted [a-1 app billing]", got)
	}
	// Only the environment-local keys supplied as input appear, in input
	// order, and only for their own environment.
	devKeys := input.Keys.ForEnvironment("dev")
	if len(devKeys) != 2 || devKeys[0].Key != "hello" || devKeys[1].Key != "invoice.title" {
		t.Errorf("dev keys = %+v, want the two supplied inputs in order", devKeys)
	}
	if prodKeys := input.Keys.ForEnvironment("prod"); len(prodKeys) != 0 {
		t.Errorf("prod keys = %+v, want none supplied", prodKeys)
	}
	// Predecessor resolution comes from the same order descriptor.
	if _, ok := gotOrder.Predecessor("dev"); ok {
		t.Error("dev has a predecessor, want none (first environment)")
	}
	if predecessor, ok := gotOrder.Predecessor("prod"); !ok || predecessor.Slug != "dev" {
		t.Errorf("prod predecessor = %+v, %t, want dev", predecessor, ok)
	}
}

// TestConsumerPortErrorPropagation proves port errors propagate unchanged so
// consumers can map ErrApplicationNotFound honestly.
func TestConsumerPortErrorPropagation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	language := stubLanguagePort{err: ErrApplicationNotFound}
	if _, err := language.OrderedLocales(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("LanguagePort error = %v, want ErrApplicationNotFound", err)
	}
	namespace := stubNamespacePort{err: ErrApplicationNotFound}
	if _, err := namespace.NamespaceSlugs(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("NamespacePort error = %v, want ErrApplicationNotFound", err)
	}
	environment := stubEnvironmentPort{err: ErrApplicationNotFound}
	if _, err := environment.EnvironmentOrder(ctx, "01MISSING000000000000000001"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("EnvironmentPort error = %v, want ErrApplicationNotFound", err)
	}
}
