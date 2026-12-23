package storage

import (
	"context"
	"database/sql"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// The transaction contracts are aliases so existing failure-injection hooks,
// options, and error checks retain their identity across the adapter split.
type TxHooks = contract.TxHooks
type TxHookFuncs = contract.TxHookFuncs
type TxOptions = contract.TxOptions
type Beginner = contract.Beginner
type CommitOutcomeUnknown = contract.CommitOutcomeUnknown
type PostCommitError = contract.PostCommitError

// WithTx executes fn in one transaction using the shared transaction contract.
func WithTx(ctx context.Context, db Beginner, options TxOptions, fn func(context.Context, *sql.Tx) error) error {
	return contract.WithTx(ctx, db, options, fn)
}
