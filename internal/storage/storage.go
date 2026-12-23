package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// ErrPostgreSQLUnavailable identifies a connection or server availability
// failure. It remains an alias of the contract sentinel so errors.Is continues
// to work for callers using either package.
var ErrPostgreSQLUnavailable = contract.ErrPostgreSQLUnavailable

// ErrOpenerRequired reports that a caller used the compatibility entry point
// without selecting an adapter at its composition root.
var ErrOpenerRequired = errors.New("storage opener required")

// Config and Handle are aliases, not wrappers, so existing repositories retain
// their original types and fields without importing a concrete driver.
type Config = contract.Config
type Handle = contract.Handle
type CleanupFunc = contract.CleanupFunc

// Opener is the explicit adapter-selection boundary. Implementations are
// provided by internal/storage/sqlite and internal/storage/postgres; this
// package deliberately has no dependency on either implementation.
type Opener interface {
	Open(context.Context, Config) (*Handle, error)
	OpenIsolated(context.Context, Config) (*Handle, error)
}

// OpenerFuncs adapts functions to Opener for composition roots and tests.
type OpenerFuncs struct {
	OpenFunc         func(context.Context, Config) (*Handle, error)
	OpenIsolatedFunc func(context.Context, Config) (*Handle, error)
}

func (f OpenerFuncs) Open(ctx context.Context, cfg Config) (*Handle, error) {
	if f.OpenFunc == nil {
		return nil, ErrOpenerRequired
	}
	return f.OpenFunc(ctx, cfg)
}

func (f OpenerFuncs) OpenIsolated(ctx context.Context, cfg Config) (*Handle, error) {
	if f.OpenIsolatedFunc == nil {
		return nil, ErrOpenerRequired
	}
	return f.OpenIsolatedFunc(ctx, cfg)
}

// Open connects through the supplied adapter. The variadic form preserves the
// old call shape for source compatibility, but an opener is mandatory at
// runtime; adapter selection must happen at the composition root.
func Open(ctx context.Context, cfg Config, openers ...Opener) (*Handle, error) {
	opener, err := oneOpener(openers)
	if err != nil {
		return nil, err
	}
	return opener.Open(ctx, cfg)
}

// OpenIsolated creates a private database or schema through the supplied
// adapter. SQLite owns only directories it creates; PostgreSQL owns only
// schemas it creates. The caller remains responsible for supplied targets.
func OpenIsolated(ctx context.Context, cfg Config, openers ...Opener) (*Handle, error) {
	opener, err := oneOpener(openers)
	if err != nil {
		return nil, err
	}
	return opener.OpenIsolated(ctx, cfg)
}

func oneOpener(openers []Opener) (Opener, error) {
	if len(openers) != 1 || openers[0] == nil {
		return nil, fmt.Errorf("%w: inject exactly one SQLite or PostgreSQL opener", ErrOpenerRequired)
	}
	return openers[0], nil
}
