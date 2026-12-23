package idempotency

import (
	"errors"
	"fmt"
	"testing"
)

// TestResultErr proves the Result.Err() convenience helper (P2-003 round-1
// review, ux minor 2): a recorded failure outcome (status >= 400 with a
// failure code) yields a non-nil *Error carrying the registered status and
// code, so callers can handle the recorded-rejection channel uniformly with
// the error-returning channels; successful and code-less results yield nil.
func TestResultErr(t *testing.T) {
	// A recorded failure (for example a duplicate-grant conflict or a
	// last-owner rejection) produces a non-nil *Error.
	recorded := Result{
		Status: 409,
		Record: Record{OriginalStatus: 409, FailureCode: "resource_conflict", FailureRetryable: false},
	}
	err := recorded.Err()
	var contractErr *Error
	if !errors.As(err, &contractErr) {
		t.Fatalf("recorded failure Err() = %v, want *Error", err)
	}
	if contractErr.Status != 409 || contractErr.Code != "resource_conflict" {
		t.Errorf("recorded failure Err() = %d %s, want 409 resource_conflict", contractErr.Status, contractErr.Code)
	}

	// A recorded 404 maps likewise.
	notFound := Result{Status: 404, Record: Record{OriginalStatus: 404, FailureCode: "resource_not_found"}}
	if err := notFound.Err(); err == nil {
		t.Errorf("recorded 404 Err() = nil, want non-nil")
	} else {
		var nf *Error
		if !errors.As(err, &nf) || nf.Status != 404 || nf.Code != "resource_not_found" {
			t.Errorf("recorded 404 Err() = %v, want 404 resource_not_found", err)
		}
	}

	// A successful outcome yields nil.
	ok := Result{Status: 200, Record: Record{OriginalStatus: 200}}
	if err := ok.Err(); err != nil {
		t.Errorf("success Err() = %v, want nil", err)
	}
	created := Result{Status: 201, Record: Record{OriginalStatus: 201}}
	if err := created.Err(); err != nil {
		t.Errorf("created Err() = %v, want nil", err)
	}

	// A result with no recorded failure code yields nil even at >= 400 (the
	// zero Result a caller gets alongside a surfaced error).
	var zero Result
	if err := zero.Err(); err != nil {
		t.Errorf("zero Result Err() = %v, want nil", err)
	}
}

// ExampleResult_Err shows the intended caller pattern (P2-003 R2, ux minor 1:
// the doc carries a verified usage example). A recorded failure outcome
// returns a nil error from Do/DoTx, so callers use Err() to handle every
// rejection channel uniformly instead of checking result.Status by hand.
func ExampleResult_Err() {
	// A recorded failure (here a duplicate-grant conflict): Do/DoTx returned
	// a nil error, but Err() surfaces the registered status and code.
	recorded := Result{Status: 409, Record: Record{OriginalStatus: 409, FailureCode: "resource_conflict"}}
	var contractErr *Error
	if errors.As(recorded.Err(), &contractErr) {
		fmt.Println(contractErr.Status, contractErr.Code)
	}

	// A successful outcome yields nil, so err != nil means "rejected".
	ok := Result{Status: 200, Record: Record{OriginalStatus: 200}}
	fmt.Println(ok.Err() == nil)
	// Output:
	// 409 resource_conflict
	// true
}
