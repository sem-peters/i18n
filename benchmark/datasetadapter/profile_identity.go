package datasetadapter

import (
	"fmt"
	"strings"

	"github.com/sempeters/i18n/benchmark/dataset"
)

const (
	// NormativeProfileSHA256 is the final atomic profile approved by the API owner.
	NormativeProfileSHA256 = "1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34"
	// NormativeOperationDigest covers the serialized normative first 1,000 operations.
	NormativeOperationDigest      = "2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc"
	NormativeProfileVersion       = "2026-12-22"
	NormativeProfileSchemaVersion = 1
	NormativeProfileSource        = "docs/contract/benchmark-profile-v1.json"
)

// NormativeProfileMetadata is the complete profile identity expected from the
// dataset owner. Seed identity remains the full validation.Seed string.
var NormativeProfileMetadata = dataset.ProfileMetadata{
	Kind: dataset.ProfileKind, SchemaVersion: NormativeProfileSchemaVersion, ProfileVersion: NormativeProfileVersion,
}

// NormativeProfileIdentityError reports any mismatch among the full seed,
// profile metadata, and final atomic profile digest. It never substitutes a
// seed hex encoding or an earlier profile hash.
func NormativeProfileIdentityError(seed string, profile dataset.ProfileMetadata, profileSHA256 string) error {
	var mismatches []string
	if seed != ProfileSeed {
		mismatches = append(mismatches, fmt.Sprintf("seed %q does not match %q", seed, ProfileSeed))
	}
	if profile != NormativeProfileMetadata {
		mismatches = append(mismatches, fmt.Sprintf("profile %+v does not match %+v", profile, NormativeProfileMetadata))
	}
	if profileSHA256 != NormativeProfileSHA256 {
		mismatches = append(mismatches, fmt.Sprintf("profile SHA-256 %q does not match %q", profileSHA256, NormativeProfileSHA256))
	}
	if len(mismatches) != 0 {
		return fmt.Errorf("datasetadapter: normative profile identity mismatch: %s", strings.Join(mismatches, "; "))
	}
	return nil
}
