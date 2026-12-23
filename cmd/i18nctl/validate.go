package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Client-side grammar validation for i18nctl (round-1 Spec minor m6 /
// Coherence minor 2). These validators are faithful mirrors of the server's
// internal/domain validators (ADR-0006 slug, ADR-0007 locale, DOM-007 key,
// DOM-008/013 value), reproduced here because ADR-0002 prohibits the CLI from
// importing internal/ server packages. The CLI cannot import the server's
// copies, so byte-identical behavior is maintained by mirroring the grammar
// and pinning it with tests; a malformed input fails client-side with a usage
// error (exit 2) exactly when the server would answer a grant-independent
// 400 validation_failed.

const (
	// Slug grammar bounds (ADR-0006, internal/domain/slug.go).
	minSlugLength = 1
	maxSlugLength = 32

	// Translation-key grammar bounds (DOM-007, internal/domain/translations.go).
	minTranslationKeyLength = 1
	maxTranslationKeyLength = 255

	// Locale grammar bounds (ADR-0007, internal/domain/descriptors.go).
	minLocaleLength = 2
	maxLocaleLength = 95

	// MaxTranslationValueBytes is the DOM-013 per-value cap: 1 MiB of UTF-8
	// (internal/domain/translations.go). Raw stdin read by --value-stdin IS
	// the value (no JSON framing), so the client bound is exactly this limit
	// (round-1 UX minor 6: the former 1 MiB + 64 KiB slack is removed).
	MaxTranslationValueBytes = 1 << 20 // 1,048,576 bytes
)

var (
	// slugPattern is the ADR-0006 normative slug grammar.
	slugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

	// translationKeyPattern is the DOM-007 key grammar.
	translationKeyPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$`)

	// translationKeyPrefixPattern is the DOM-012 key-prefix grammar: it must
	// start like a key but may end on a separator.
	translationKeyPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$`)

	// localePattern is the ADR-0007 base regular expression for the canonical
	// ASCII-only BCP-47 subset.
	localePattern = regexp.MustCompile(`^(?:[a-z]{2,3}(?:-[A-Z][a-z]{3})?(?:-(?:[A-Z]{2}|[0-9]{3}))?(?:-(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3}))*(?:-x(?:-[a-z0-9]{1,8})+)?|x(?:-[a-z0-9]{1,8})+)$`)

	// localeVariantPattern identifies variant subtags for the duplicate-variant
	// semantic check (mirrors internal/domain/descriptors.go).
	localeVariantPattern = regexp.MustCompile(`^(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3})$`)
)

// validateSlug mirrors internal/domain.ValidateSlug (ADR-0006).
func validateSlug(flag, value string) error {
	if len(value) < minSlugLength || len(value) > maxSlugLength {
		return fmt.Errorf("invalid --%s %q: length %d outside %d-%d bytes", flag, value, len(value), minSlugLength, maxSlugLength)
	}
	if !slugPattern.MatchString(value) {
		return fmt.Errorf("invalid --%s %q: does not match the ADR-0006 slug grammar", flag, value)
	}
	return nil
}

// validateTranslationKey mirrors internal/domain.ValidateTranslationKey (DOM-007).
func validateTranslationKey(value string) error {
	if len(value) < minTranslationKeyLength || len(value) > maxTranslationKeyLength {
		return fmt.Errorf("invalid --key: length %d outside %d-%d bytes", len(value), minTranslationKeyLength, maxTranslationKeyLength)
	}
	if !translationKeyPattern.MatchString(value) {
		return fmt.Errorf("invalid --key %q: does not match the DOM-007 key grammar", value)
	}
	return nil
}

// validateTranslationKeyPrefix mirrors internal/domain.ValidateTranslationKeyPrefix (DOM-012).
func validateTranslationKeyPrefix(value string) error {
	if len(value) < minTranslationKeyLength || len(value) > maxTranslationKeyLength {
		return fmt.Errorf("invalid --key-prefix: length %d outside %d-%d bytes", len(value), minTranslationKeyLength, maxTranslationKeyLength)
	}
	if !translationKeyPrefixPattern.MatchString(value) {
		return fmt.Errorf("invalid --key-prefix %q: does not match the DOM-012 prefix grammar", value)
	}
	return nil
}

// validateLocale mirrors internal/domain.ValidateLocale (ADR-0007), including
// the semantic rules: total length 2-95 bytes, the base grammar, rejection of
// the undefined tag "und", and unique variant subtags (private-use subtags
// after "x" are never variants).
func validateLocale(value string) error {
	if len(value) < minLocaleLength || len(value) > maxLocaleLength {
		return fmt.Errorf("invalid --locale %q: length %d outside %d-%d bytes", value, len(value), minLocaleLength, maxLocaleLength)
	}
	if !localePattern.MatchString(value) {
		return fmt.Errorf("invalid --locale %q: does not match the ADR-0007 grammar", value)
	}
	subtags := strings.Split(value, "-")
	if subtags[0] == "und" {
		return fmt.Errorf("invalid --locale %q: is the undefined tag", value)
	}
	inPrivateUse := subtags[0] == "x"
	seenVariants := make(map[string]struct{})
	for _, subtag := range subtags[1:] {
		if subtag == "x" {
			inPrivateUse = true
			continue
		}
		if inPrivateUse {
			continue
		}
		if localeVariantPattern.MatchString(subtag) {
			if _, duplicate := seenVariants[subtag]; duplicate {
				return fmt.Errorf("invalid --locale %q: duplicate variant subtag %q", value, subtag)
			}
			seenVariants[subtag] = struct{}{}
		}
	}
	return nil
}

// validateTranslationValue mirrors the DOM-008/DOM-013 value rules:
// valid UTF-8 and at most MaxTranslationValueBytes. The empty string is valid
// (an intentional present value, distinct from missing, DOM-009).
func validateTranslationValue(value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("the value is not valid UTF-8")
	}
	if len(value) > MaxTranslationValueBytes {
		return fmt.Errorf("the value exceeds the %d-byte limit", MaxTranslationValueBytes)
	}
	return nil
}
