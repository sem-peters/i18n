package config

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestErrorUnwrapChain_ReviewRound3 covers Error.Unwrap: configuration errors
// wrapped by callers (for example cmd/server's "load configuration: %w") must
// remain traversable with errors.As/errors.Is so tooling can still match on
// the stable code and key.
func TestErrorUnwrapChain_ReviewRound3(t *testing.T) {
	_, loadErr := loadForTest(t, "I18N_DATABASE__DRIVER=mysql")
	requireErrorCode(t, loadErr, CodeInvalidValue)

	// Callers wrap configuration errors with context, as cmd/server does.
	wrapped := fmt.Errorf("load configuration: %w", loadErr)
	doubleWrapped := fmt.Errorf("server stopped: %w", wrapped)

	var configErr *Error
	if !errors.As(doubleWrapped, &configErr) {
		t.Fatal("errors.As did not traverse the wrap chain to *Error")
	}
	if configErr.Code != CodeInvalidValue {
		t.Errorf("code through wrap chain = %q, want %q", configErr.Code, CodeInvalidValue)
	}
	if configErr.Key != "database.driver" {
		t.Errorf("key through wrap chain = %q, want database.driver", configErr.Key)
	}
	if !errors.Is(doubleWrapped, configErr) {
		t.Error("errors.Is did not match the wrapped *Error")
	}
	if !errors.Is(doubleWrapped, configErr.Err) {
		t.Error("errors.Is did not reach the underlying cause through Unwrap")
	}
	if !strings.Contains(doubleWrapped.Error(), "load configuration") {
		t.Errorf("wrapped message lost caller context: %q", doubleWrapped.Error())
	}

	// The sentinel cause itself stays matchable.
	sentinel := errors.New("sentinel cause")
	inner := &Error{Code: CodeSecretFile, Key: "database.dsn", Err: sentinel}
	if !errors.Is(fmt.Errorf("outer: %w", inner), sentinel) {
		t.Error("errors.Is did not reach a sentinel cause through Error.Unwrap")
	}
}
