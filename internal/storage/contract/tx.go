package contract

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// TxHooks contains transaction boundaries useful for failure injection. Every
// method may return an error. BeforeCommit and rollback hooks run while the
// transaction can still be rolled back; AfterCommit runs after a successful
// commit and therefore cannot honestly report a rollback.
type TxHooks interface {
	BeforeBegin(context.Context) error
	AfterBegin(context.Context) error
	BeforeCommit(context.Context) error
	AfterCommit(context.Context) error
	BeforeRollback(context.Context) error
	AfterRollback(context.Context) error
}

// TxHookFuncs adapts functions to TxHooks. Nil functions are no-ops.
type TxHookFuncs struct {
	BeforeBeginFunc    func(context.Context) error
	AfterBeginFunc     func(context.Context) error
	BeforeCommitFunc   func(context.Context) error
	AfterCommitFunc    func(context.Context) error
	BeforeRollbackFunc func(context.Context) error
	AfterRollbackFunc  func(context.Context) error
}

func (f TxHookFuncs) BeforeBegin(ctx context.Context) error {
	if f.BeforeBeginFunc != nil {
		return f.BeforeBeginFunc(ctx)
	}
	return nil
}
func (f TxHookFuncs) AfterBegin(ctx context.Context) error {
	if f.AfterBeginFunc != nil {
		return f.AfterBeginFunc(ctx)
	}
	return nil
}
func (f TxHookFuncs) BeforeCommit(ctx context.Context) error {
	if f.BeforeCommitFunc != nil {
		return f.BeforeCommitFunc(ctx)
	}
	return nil
}
func (f TxHookFuncs) AfterCommit(ctx context.Context) error {
	if f.AfterCommitFunc != nil {
		return f.AfterCommitFunc(ctx)
	}
	return nil
}
func (f TxHookFuncs) BeforeRollback(ctx context.Context) error {
	if f.BeforeRollbackFunc != nil {
		return f.BeforeRollbackFunc(ctx)
	}
	return nil
}
func (f TxHookFuncs) AfterRollback(ctx context.Context) error {
	if f.AfterRollbackFunc != nil {
		return f.AfterRollbackFunc(ctx)
	}
	return nil
}

// TxOptions controls BeginTx and optional boundary hooks.
type TxOptions struct {
	Isolation sql.IsolationLevel
	ReadOnly  bool
	Hooks     TxHooks
}

// Beginner is implemented by *sql.DB and Handle. It keeps transaction startup
// behind a small interface while callbacks still use database/sql's *sql.Tx.
type Beginner interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

// CommitOutcomeUnknown reports that Commit returned an error after the server
// may have accepted the transaction. The outcome must be reconciled against
// durable state before any retry; rolling back or retrying blindly can duplicate
// or lose a committed operation.
type CommitOutcomeUnknown struct {
	Err error
}

func (e *CommitOutcomeUnknown) Error() string {
	return fmt.Sprintf("commit outcome unknown; reconcile durable state before retry: %v", e.Err)
}
func (e *CommitOutcomeUnknown) Unwrap() error { return e.Err }

// RequiresReconciliation makes the retry precondition explicit to callers.
func (e *CommitOutcomeUnknown) RequiresReconciliation() bool { return true }

// Retryable is false until the caller has reconciled the durable outcome.
func (e *CommitOutcomeUnknown) Retryable() bool { return false }

// PostCommitError reports an AfterCommit hook failure. CommitCompleted is true
// so callers must not attempt to compensate by rolling back or retrying blindly.
type PostCommitError struct {
	Err             error
	CommitCompleted bool
}

func (e *PostCommitError) Error() string {
	return fmt.Sprintf("post-commit hook failed (commit completed=%t): %v", e.CommitCompleted, e.Err)
}
func (e *PostCommitError) Unwrap() error { return e.Err }

// WithTx executes fn in one transaction. Callback, begin, and before-commit
// failures roll back. A panic also rolls back before propagating. AfterCommit
// failures are returned as *PostCommitError with CommitCompleted=true.
func WithTx(ctx context.Context, db Beginner, options TxOptions, fn func(context.Context, *sql.Tx) error) (returnErr error) {
	if db == nil {
		return fmt.Errorf("with transaction: nil beginner")
	}
	if fn == nil {
		return fmt.Errorf("with transaction: nil callback")
	}
	hooks := options.Hooks
	if hooks != nil {
		if err := hooks.BeforeBegin(ctx); err != nil {
			return fmt.Errorf("before begin: %w", err)
		}
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: options.Isolation, ReadOnly: options.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	committed := false
	commitOutcomeUnknown := false
	defer func() {
		if committed || commitOutcomeUnknown {
			return
		}
		if hooks != nil {
			returnErr = errors.Join(returnErr, wrapHookError("before rollback", hooks.BeforeRollback(ctx)))
		}
		returnErr = errors.Join(returnErr, wrapHookError("rollback", tx.Rollback()))
		if hooks != nil {
			returnErr = errors.Join(returnErr, wrapHookError("after rollback", hooks.AfterRollback(ctx)))
		}
	}()
	if hooks != nil {
		if err := hooks.AfterBegin(ctx); err != nil {
			return fmt.Errorf("after begin: %w", err)
		}
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if hooks != nil {
		if err := hooks.BeforeCommit(ctx); err != nil {
			return fmt.Errorf("before commit: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		commitOutcomeUnknown = true
		return &CommitOutcomeUnknown{Err: fmt.Errorf("commit transaction: %w", err)}
	}
	committed = true
	if hooks != nil {
		if err := hooks.AfterCommit(ctx); err != nil {
			return &PostCommitError{Err: err, CommitCompleted: true}
		}
	}
	return nil
}

// WithTx is the Handle convenience form of the package-level helper.
func (h *Handle) WithTx(ctx context.Context, options TxOptions, fn func(context.Context, *sql.Tx) error) error {
	if h == nil {
		return fmt.Errorf("with transaction: nil handle")
	}
	return WithTx(ctx, h, options, fn)
}

func wrapHookError(stage string, err error) error {
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return fmt.Errorf("%s: %w", stage, err)
}
