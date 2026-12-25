package compatibility

import (
	"fmt"
	"strconv"
	"strings"
)

// Version is one release-train version of the CLI or server. The /v1 HTTP
// contract and the versioned CLI JSON output are stable WITHIN one major:
// breaking changes require a new major (OPS-002, API-001, CLT-004).
type Version struct {
	Major int
	Minor int
	Patch int
}

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// Parse reads a "major.minor.patch" version.
func Parse(text string) (Version, error) {
	parts := strings.Split(strings.TrimSpace(text), ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("compatibility: version %q is not major.minor.patch", text)
	}
	var version Version
	for i, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return Version{}, fmt.Errorf("compatibility: version %q has an invalid component %q", text, part)
		}
		switch i {
		case 0:
			version.Major = value
		case 1:
			version.Minor = value
		case 2:
			version.Patch = value
		}
	}
	return version, nil
}

// Release-train constants. They are bumped when a release is cut; the
// version_compatibility suite certifies the pair matrix below on every run.
// No prior release artifact exists in this repository yet, so the previous
// minor is realized in the suite as the frozen stable-contract subset (the
// raw stable-contract client and the minimal-envelope server shim), which is
// exactly what a previous minor within the major can rely on.
var (
	Current       = Version{Major: 1, Minor: 1, Patch: 0}
	PreviousMinor = Version{Major: 1, Minor: 0, Patch: 0}
)

// Compatible reports whether a client at version client may operate against
// a server at version server: both must share the major, because /v1 and the
// versioned CLI JSON output are frozen within a major and only a new major
// may break them.
func Compatible(client, server Version) bool {
	return client.Major == server.Major && client.Major > 0
}

// Pair is one CLI/server version pair the release certification covers.
type Pair struct {
	Name   string
	Client Version
	Server Version
}

// CertificationPairs returns the within-major pair matrix P8-005 certifies:
// current and previous minor on each side, in every combination.
func CertificationPairs() []Pair {
	return []Pair{
		{Name: "current_client_current_server", Client: Current, Server: Current},
		{Name: "previous_minor_client_current_server", Client: PreviousMinor, Server: Current},
		{Name: "current_client_previous_minor_server", Client: Current, Server: PreviousMinor},
		{Name: "previous_minor_client_previous_minor_server", Client: PreviousMinor, Server: PreviousMinor},
	}
}

// StableContract lists the frozen /v1 contract elements every within-major
// pair relies on. The version_compatibility suite asserts the real server
// honors each element for the previous-minor client and that the current
// client keeps working when the server emits only this frozen subset.
// Additions within a major MUST be optional; this list never shrinks within
// a major.
var StableContract = []string{
	"path prefix /v1/applications/{app}/environments/{env}/namespaces/{ns}/keys/{key}/values/{locale}",
	"Authorization: Bearer <api-key>",
	"Accept: application/vnd.i18n.canonical+json; schema=1",
	"Content-Type: application/json for mutation bodies",
	"Idempotency-Key request header carrying one canonical ULID (API-008)",
	"Idempotency-Replayed: true response header marking a replay",
	"mutation-result envelope: schemaVersion=1, kind=mutation-result",
	"idempotent-replay envelope: schemaVersion=1, kind=idempotent-replay, originalStatus",
	"error envelope: schemaVersion=1, kind=error, error.code with media type application/vnd.i18n.error+json",
	"409 idempotency_payload_mismatch for one key with a different payload",
	"410 idempotency_key_expired at the retention boundary with no re-execution",
}
