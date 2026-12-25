package main

import (
	"fmt"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/observability"
)

// newMetricsHandler builds the protected Prometheus metrics endpoint
// (P8-006, OPS-003) over the composition root's registry and engine. The
// handler itself lives in internal/observability so conformance suites can
// exercise the full authenticated flow; this wrapper keeps the cmd/server
// construction error context.
func newMetricsHandler(registry *observability.Registry, engine *authz.Engine) (*observability.MetricsHandler, error) {
	handler, err := observability.NewMetricsHandler(registry, engine)
	if err != nil {
		return nil, fmt.Errorf("construct metrics handler: %w", err)
	}
	return handler, nil
}
