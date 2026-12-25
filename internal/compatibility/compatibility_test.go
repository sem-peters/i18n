package compatibility

import "testing"

func TestParseStringRoundTrip(t *testing.T) {
	for _, text := range []string{"1.0.0", "1.1.0", "2.3.4", "0.0.0"} {
		version, err := Parse(text)
		if err != nil {
			t.Fatalf("Parse(%q): %v", text, err)
		}
		if version.String() != text {
			t.Errorf("Parse(%q).String() = %q", text, version.String())
		}
	}
	for _, bad := range []string{"", "1.2", "1.2.3.4", "a.b.c", "1.-2.3", "1.2.x"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", bad)
		}
	}
}

func TestCompatibleMatrix(t *testing.T) {
	current := Current
	previous := PreviousMinor
	if current.Major != previous.Major {
		t.Fatal("Current and PreviousMinor must share the major for the within-major matrix")
	}
	for _, pair := range CertificationPairs() {
		if !Compatible(pair.Client, pair.Server) {
			t.Errorf("pair %s (%s -> %s) is not compatible", pair.Name, pair.Client, pair.Server)
		}
	}
	if Compatible(Version{Major: 2, Minor: 0, Patch: 0}, current) {
		t.Error("cross-major client (2.0.0 -> 1.x) must be incompatible")
	}
	if Compatible(current, Version{Major: 2, Minor: 0, Patch: 0}) {
		t.Error("cross-major server (1.x -> 2.0.0) must be incompatible")
	}
	if Compatible(Version{}, current) {
		t.Error("zero client version must be incompatible")
	}
	if len(CertificationPairs()) != 4 {
		t.Errorf("CertificationPairs = %d pairs, want 4", len(CertificationPairs()))
	}
}

func TestStableContractNonEmpty(t *testing.T) {
	if len(StableContract) == 0 {
		t.Fatal("StableContract must name the frozen /v1 elements")
	}
	seen := map[string]bool{}
	for _, element := range StableContract {
		if element == "" {
			t.Fatal("StableContract contains an empty element")
		}
		if seen[element] {
			t.Errorf("StableContract repeats %q", element)
		}
		seen[element] = true
	}
}
