package domain

import (
	"fmt"
	"regexp"
	"strings"
)

// Slug grammar bounds from ADR-0006: 1-32 ASCII characters inclusive. The
// normative validation rule is ^[a-z0-9]+(?:-[a-z0-9]+)*$; the machine-
// readable pattern is docs/contract/schemas/common-v1.schema.json under
// $defs.slug, and TestSlugPatternMatchesContractSchema pins both together.
const (
	// MinSlugLength is the shortest valid slug in bytes.
	MinSlugLength = 1
	// MaxSlugLength is the longest valid slug in bytes.
	MaxSlugLength = 32

	// maxDisplayNameBytes bounds mutable display names, matching the identity
	// package's user display-name bound so directory and application rows
	// stay well-formed under one convention.
	maxDisplayNameBytes = 200
)

// slugPattern is the ADR-0006 normative slug grammar. Only lowercase ASCII
// letters, digits, and single separating hyphens are allowed; a slug starts
// and ends with a letter or digit.
var slugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// ValidateSlug validates one application, environment, or namespace slug
// against the ADR-0006 grammar. The value is used exactly as supplied: no
// trimming, case folding, Unicode normalization, or silent rewrite is
// performed, and validation happens before canonical hashing and persistence.
func ValidateSlug(slug string) error {
	if len(slug) < MinSlugLength || len(slug) > MaxSlugLength {
		return fmt.Errorf("%w: length %d outside %d-%d bytes", ErrInvalidSlug, len(slug), MinSlugLength, MaxSlugLength)
	}
	if !slugPattern.MatchString(slug) {
		return fmt.Errorf("%w: %q does not match %s", ErrInvalidSlug, slug, slugPattern)
	}
	return nil
}

// ValidSlug reports whether slug satisfies the ADR-0006 grammar.
func ValidSlug(slug string) bool {
	return ValidateSlug(slug) == nil
}

// ValidateDisplayName validates a mutable display name: 1-200 bytes of exact
// UTF-8 with no leading or trailing whitespace. Display names are separate
// mutable data (DOM-002); unlike slugs they may contain any Unicode text.
// The value is never trimmed or rewritten.
func ValidateDisplayName(displayName string) error {
	if displayName == "" {
		return fmt.Errorf("%w: must not be empty", ErrInvalidDisplayName)
	}
	if len(displayName) > maxDisplayNameBytes {
		return fmt.Errorf("%w: length %d exceeds %d bytes", ErrInvalidDisplayName, len(displayName), maxDisplayNameBytes)
	}
	if strings.TrimSpace(displayName) != displayName {
		return fmt.Errorf("%w: leading or trailing whitespace is not allowed", ErrInvalidDisplayName)
	}
	return nil
}
