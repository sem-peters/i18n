package conformance

import (
	"encoding/json"
	"strings"
	"testing"
)

// rawCaseEvent builds one raw go test JSON event for ValidateRawCaseEvents.
func rawCaseEvent(t *testing.T, action, test string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"Action": action, "Test": test})
	if err != nil {
		t.Fatalf("marshal raw event: %v", err)
	}
	return raw
}

// teethSuite returns a minimal valid suite with two cases whose evidence names
// are distinct and stable. It is used to prove ValidateRawCaseEvents rejects
// incomplete, duplicate, unexpected, and other-backend case evidence.
func teethSuite(t *testing.T) Suite {
	t.Helper()
	noop := func(*testing.T, *Context) {}
	suite := Suite{
		Name: "teeth-suite",
		Cases: []Case{
			{Name: "alpha", Run: noop},
			{Name: "beta", Requirements: []string{"REQ-1"}, Run: noop},
		},
	}
	if err := suite.Validate(); err != nil {
		t.Fatalf("teeth suite must be valid: %v", err)
	}
	return suite
}

// completeRawEvents returns a full, exactly-once pass stream for the teeth
// suite on one backend: a run and a pass for every expected case.
func completeRawEvents(t *testing.T, rootTest, backend string, suite Suite) []json.RawMessage {
	t.Helper()
	var events []json.RawMessage
	for _, name := range suite.ExpectedCaseNames() {
		test := rootTest + "/" + backend + "/" + name
		events = append(events, rawCaseEvent(t, "run", test), rawCaseEvent(t, "pass", test))
	}
	return events
}

// Round-3 Tests minor 1: ValidateRawCaseEvents is the case-evidence gate wired
// into cmd/conformance and cmd/clisuite. These tests prove the gate itself has
// teeth — each evidence defect is rejected — so the enforcement cannot be
// silently weakened.
func TestValidateRawCaseEventsAcceptsCompleteExactlyOnceEvidence(t *testing.T) {
	suite := teethSuite(t)
	events := completeRawEvents(t, "RootTest", "sqlite", suite)
	if err := ValidateRawCaseEvents(events, "RootTest", "sqlite", suite); err != nil {
		t.Fatalf("complete exactly-once evidence rejected: %v", err)
	}
}

func TestValidateRawCaseEventsRejectsEvidenceDefects(t *testing.T) {
	suite := teethSuite(t)
	const rootTest = "RootTest"
	const backend = "sqlite"
	alpha := rootTest + "/" + backend + "/alpha"
	beta := rootTest + "/" + backend + "/beta[REQ-1]"

	cases := []struct {
		name       string
		mutate     func([]json.RawMessage) []json.RawMessage
		wantErrSub string
	}{
		{
			name: "missing case pass",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				// Drop beta's pass event entirely.
				out := events[:0]
				for _, e := range events {
					if strings.Contains(string(e), "beta[REQ-1]") && strings.Contains(string(e), `"pass"`) {
						continue
					}
					out = append(out, e)
				}
				return out
			},
			wantErrSub: "missing",
		},
		{
			name: "duplicate case pass",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				return append(events, rawCaseEvent(t, "pass", alpha))
			},
			wantErrSub: "duplicate case pass",
		},
		{
			name: "duplicate case start",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				return append(events, rawCaseEvent(t, "run", alpha))
			},
			wantErrSub: "duplicate case start",
		},
		{
			name: "unexpected case pass",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				return append(events, rawCaseEvent(t, "pass", rootTest+"/"+backend+"/gamma"))
			},
			wantErrSub: "unexpected case",
		},
		{
			name: "unexpected case start",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				return append(events, rawCaseEvent(t, "run", rootTest+"/"+backend+"/gamma"))
			},
			wantErrSub: "unexpected case",
		},
		{
			name: "other-backend evidence",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				return append(events, rawCaseEvent(t, "pass", rootTest+"/postgres/alpha"))
			},
			wantErrSub: "other-backend",
		},
		{
			name: "case fail terminal",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				return append(events, rawCaseEvent(t, "fail", alpha))
			},
			wantErrSub: "terminal action",
		},
		{
			name: "case skip terminal",
			mutate: func(events []json.RawMessage) []json.RawMessage {
				return append(events, rawCaseEvent(t, "skip", beta))
			},
			wantErrSub: "terminal action",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := tc.mutate(completeRawEvents(t, rootTest, backend, suite))
			err := ValidateRawCaseEvents(events, rootTest, backend, suite)
			if err == nil {
				t.Fatalf("%s: expected an error, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("%s: error %q does not contain %q", tc.name, err.Error(), tc.wantErrSub)
			}
		})
	}
}

func TestValidateRawCaseEventsRejectsMalformedInputs(t *testing.T) {
	suite := teethSuite(t)
	complete := completeRawEvents(t, "RootTest", "sqlite", suite)

	cases := []struct {
		name       string
		events     []json.RawMessage
		rootTest   string
		backend    string
		suite      Suite
		wantErrSub string
	}{
		{"empty root test", complete, "", "sqlite", suite, "invalid root test name"},
		{"root test containing slash", complete, "Root/Test", "sqlite", suite, "invalid root test name"},
		{"invalid backend", complete, "RootTest", "not-a-backend", suite, "parse evidence backend"},
		{"malformed raw event", []json.RawMessage{json.RawMessage(`{"Action":`)}, "RootTest", "sqlite", suite, "decode raw case event"},
		{"invalid suite (duplicate cases)", complete, "RootTest", "sqlite",
			Suite{Name: "dup", Cases: []Case{
				{Name: "alpha", Run: func(*testing.T, *Context) {}},
				{Name: "alpha", Run: func(*testing.T, *Context) {}},
			}}, "duplicate conformance case"},
		{"invalid suite (no cases)", complete, "RootTest", "sqlite",
			Suite{Name: "empty"}, "no cases"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRawCaseEvents(tc.events, tc.rootTest, tc.backend, tc.suite)
			if err == nil {
				t.Fatalf("%s: expected an error, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("%s: error %q does not contain %q", tc.name, err.Error(), tc.wantErrSub)
			}
		})
	}
}

// TestValidateRawCaseEventsAcceptsNestedSubtestEvidence proves that nested
// t.Run subtests inside a case — a legitimate Go testing pattern — are
// attributed to the enclosing case instead of being rejected as unexpected
// case evidence. The stream mirrors what go test -json emits when a case body
// calls t.Run, including deep nesting and sanitized subtest names.
func TestValidateRawCaseEventsAcceptsNestedSubtestEvidence(t *testing.T) {
	suite := teethSuite(t)
	const rootTest = "RootTest"
	const backend = "sqlite"
	alpha := rootTest + "/" + backend + "/alpha"
	beta := rootTest + "/" + backend + "/beta[REQ-1]"
	events := []json.RawMessage{
		rawCaseEvent(t, "run", alpha),
		rawCaseEvent(t, "run", alpha+"/present_value"),
		rawCaseEvent(t, "pass", alpha+"/present_value"),
		rawCaseEvent(t, "run", alpha+"/missing_key"),
		rawCaseEvent(t, "run", alpha+"/missing_key/leaf"),
		rawCaseEvent(t, "pass", alpha+"/missing_key/leaf"),
		rawCaseEvent(t, "pass", alpha+"/missing_key"),
		rawCaseEvent(t, "run", alpha+"/bad_slug"),
		rawCaseEvent(t, "pass", alpha+"/bad_slug"),
		rawCaseEvent(t, "pass", alpha),
		rawCaseEvent(t, "run", beta),
		rawCaseEvent(t, "pass", beta),
	}
	if err := ValidateRawCaseEvents(events, rootTest, backend, suite); err != nil {
		t.Fatalf("nested subtest evidence rejected: %v", err)
	}
}

// TestValidateRawCaseEventsRejectsNestedEvidenceDefects proves the nested
// subtest tolerance does not weaken evidence integrity: nested events never
// count toward exactly-once case evidence, never rescue a missing case pass,
// and are still bound to a registered case on the leg's backend.
func TestValidateRawCaseEventsRejectsNestedEvidenceDefects(t *testing.T) {
	suite := teethSuite(t)
	const rootTest = "RootTest"
	const backend = "sqlite"
	alpha := rootTest + "/" + backend + "/alpha"
	beta := rootTest + "/" + backend + "/beta[REQ-1]"

	cases := []struct {
		name       string
		events     []json.RawMessage
		wantErrSub string
	}{
		{
			name: "nested pass does not satisfy missing case pass",
			// alpha has a case-level run and nested subtest passes, but no
			// case-level pass: the case itself never completed.
			events: []json.RawMessage{
				rawCaseEvent(t, "run", alpha),
				rawCaseEvent(t, "run", alpha+"/present_value"),
				rawCaseEvent(t, "pass", alpha+"/present_value"),
				rawCaseEvent(t, "run", beta),
				rawCaseEvent(t, "pass", beta),
			},
			wantErrSub: "missing expected case evidence",
		},
		{
			name: "nested run under unregistered case",
			events: append(completeRawEvents(t, rootTest, backend, suite),
				rawCaseEvent(t, "run", rootTest+"/"+backend+"/gamma/sub")),
			wantErrSub: "unexpected case",
		},
		{
			name: "nested pass under unregistered case",
			events: append(completeRawEvents(t, rootTest, backend, suite),
				rawCaseEvent(t, "pass", rootTest+"/"+backend+"/gamma/sub")),
			wantErrSub: "unexpected case",
		},
		{
			name: "nested other-backend evidence",
			events: append(completeRawEvents(t, rootTest, backend, suite),
				rawCaseEvent(t, "pass", rootTest+"/postgres/alpha/sub")),
			wantErrSub: "other-backend",
		},
		{
			name: "nested fail terminal",
			events: append(completeRawEvents(t, rootTest, backend, suite),
				rawCaseEvent(t, "fail", alpha+"/sub")),
			wantErrSub: "terminal action",
		},
		{
			name: "nested skip terminal",
			events: append(completeRawEvents(t, rootTest, backend, suite),
				rawCaseEvent(t, "skip", alpha+"/sub")),
			wantErrSub: "terminal action",
		},
		{
			name: "duplicate case pass with nested events interleaved",
			events: []json.RawMessage{
				rawCaseEvent(t, "run", alpha),
				rawCaseEvent(t, "run", alpha+"/sub"),
				rawCaseEvent(t, "pass", alpha+"/sub"),
				rawCaseEvent(t, "pass", alpha),
				rawCaseEvent(t, "pass", alpha),
				rawCaseEvent(t, "run", beta),
				rawCaseEvent(t, "pass", beta),
			},
			wantErrSub: "duplicate case pass",
		},
		{
			name: "duplicate case start with nested events interleaved",
			events: []json.RawMessage{
				rawCaseEvent(t, "run", alpha),
				rawCaseEvent(t, "run", alpha+"/sub"),
				rawCaseEvent(t, "run", alpha),
				rawCaseEvent(t, "pass", alpha+"/sub"),
				rawCaseEvent(t, "pass", alpha),
				rawCaseEvent(t, "run", beta),
				rawCaseEvent(t, "pass", beta),
			},
			wantErrSub: "duplicate case start",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRawCaseEvents(tc.events, rootTest, backend, suite)
			if err == nil {
				t.Fatalf("%s: expected an error, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("%s: error %q does not contain %q", tc.name, err.Error(), tc.wantErrSub)
			}
		})
	}
}

// TestSplitRawCaseTest pins the case-path splitting contract: case evidence
// lives at exactly root/backend/case, deeper paths are nested subtests
// attributed to the first case segment, and non-case events are ignored.
func TestSplitRawCaseTest(t *testing.T) {
	cases := []struct {
		name     string
		testName string
		backend  string
		caseName string
		nested   bool
		ok       bool
	}{
		{name: "root only", testName: "RootTest", ok: false},
		{name: "backend only", testName: "RootTest/sqlite", ok: false},
		{name: "other root", testName: "OtherTest/sqlite/alpha", ok: false},
		{name: "empty backend", testName: "RootTest//alpha", ok: false},
		{name: "empty case", testName: "RootTest/sqlite/", ok: false},
		{name: "empty case segment", testName: "RootTest/sqlite//sub", ok: false},
		{name: "case level", testName: "RootTest/sqlite/alpha", backend: "sqlite", caseName: "alpha", ok: true},
		{name: "case level with requirements", testName: "RootTest/sqlite/beta[REQ-1]", backend: "sqlite", caseName: "beta[REQ-1]", ok: true},
		{name: "nested subtest", testName: "RootTest/sqlite/alpha/present_value", backend: "sqlite", caseName: "alpha", nested: true, ok: true},
		{name: "nested subtest with requirements", testName: "RootTest/sqlite/beta[REQ-1]/putTranslationKey", backend: "sqlite", caseName: "beta[REQ-1]", nested: true, ok: true},
		{name: "deeply nested subtest", testName: "RootTest/sqlite/alpha/outer/inner", backend: "sqlite", caseName: "alpha", nested: true, ok: true},
		{name: "sanitized subtest name", testName: "RootTest/sqlite/alpha/bad_slug", backend: "sqlite", caseName: "alpha", nested: true, ok: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend, caseName, nested, ok := splitRawCaseTest("RootTest", tc.testName)
			if ok != tc.ok || backend != tc.backend || caseName != tc.caseName || nested != tc.nested {
				t.Fatalf("splitRawCaseTest(%q) = (%q, %q, %t, %t), want (%q, %q, %t, %t)",
					tc.testName, backend, caseName, nested, ok, tc.backend, tc.caseName, tc.nested, tc.ok)
			}
		})
	}
}

// TestExpectedCaseNamesDerivedFromCases pins that ExpectedCaseNames is derived
// from Cases (not a side manifest), so the evidence manifest cannot go stale.
func TestExpectedCaseNamesDerivedFromCases(t *testing.T) {
	suite := teethSuite(t)
	names := suite.ExpectedCaseNames()
	if len(names) != len(suite.Cases) {
		t.Fatalf("ExpectedCaseNames returned %d names, want %d", len(names), len(suite.Cases))
	}
	for i, testCase := range suite.Cases {
		if names[i] != testCase.EvidenceName() {
			t.Fatalf("ExpectedCaseNames[%d] = %q, want EvidenceName %q", i, names[i], testCase.EvidenceName())
		}
	}
}
