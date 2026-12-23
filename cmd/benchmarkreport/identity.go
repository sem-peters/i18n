package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

type normativeIdentityField struct {
	key  string
	want any
}

func normativeIdentityFieldProblems(object map[string]any, prefix string, fields []normativeIdentityField) (missing, failed []string) {
	for _, field := range fields {
		value, exists := object[field.key]
		path := prefix + field.key
		if !exists || value == nil {
			missing = append(missing, path)
			continue
		}
		if !reflect.DeepEqual(value, field.want) {
			failed = append(failed, fmt.Sprintf("%s does not match the controlling identity", path))
		}
	}
	return missing, failed
}

func appendNormativeIdentityCheck(result *adapterResult, id string, missing, failed []string) {
	check := acceptanceCheck{ID: id, Status: "pass", Reason: "controlling profile, hash, and operation identity verified"}
	if len(missing) != 0 {
		check.Status = "not_evaluated"
		check.Reason = "missing controlling identity evidence: " + strings.Join(missing, ", ")
	}
	if len(failed) != 0 {
		check.Status = "fail"
		check.Reason = "invalid controlling identity evidence: " + strings.Join(failed, ", ")
	}
	if len(missing) != 0 || len(failed) != 0 {
		check.Actual = map[string]any{"missing": missing, "invalid": failed}
	}
	result.Checks = append(result.Checks, check)
}

func normativeOperationEvidenceChecks(root map[string]any, result *adapterResult) (failed, missing bool) {
	checks := []struct {
		id     string
		key    string
		fields []normativeIdentityField
	}{
		{
			id: "normative_independent_profile_identity", key: "independent_profile",
			fields: []normativeIdentityField{
				{key: "profile_schema_version", want: json.Number("1")},
				{key: "profile_version", want: normativeProfileVersion},
				{key: "profile_sha256", want: normativeProfileSHA256},
				{key: "operation_digest", want: normativeOperationDigest},
				{key: "profile_seed", want: normativeProfileSeed},
			},
		},
		{
			id: "normative_write_coverage_identity", key: "write_sequence_coverage",
			fields: []normativeIdentityField{
				{key: "profile_sha256", want: normativeProfileSHA256},
				{key: "operation_digest", want: normativeOperationDigest},
			},
		},
	}
	for _, check := range checks {
		object, ok := objectValue(root, check.key)
		if !ok {
			appendNormativeIdentityCheck(result, check.id, []string{check.key}, nil)
			missing = true
			continue
		}
		fieldMissing, fieldFailed := normativeIdentityFieldProblems(object, check.key+".", check.fields)
		appendNormativeIdentityCheck(result, check.id, fieldMissing, fieldFailed)
		missing = missing || len(fieldMissing) != 0
		failed = failed || len(fieldFailed) != 0
	}
	return failed, missing
}

func normativeProfileOperationProblems(profile map[string]any) (missing, failed []string) {
	digest, lines, bytes := recomputeNormativeOperationDigest()
	if digest != normativeOperationDigest || lines != normativeOperationLineCount || bytes != normativeOperationByteCount {
		failed = append(failed, fmt.Sprintf("independent first-1000 serialization has lines=%d bytes=%d sha256=%s", lines, bytes, digest))
	}

	sustained, ok := objectValue(profile, "sustainedLoad")
	if !ok {
		return missing, append(failed, "sustainedLoad is required")
	}
	superblock, ok := objectValue(sustained, "superblock")
	if !ok {
		return missing, append(failed, "sustainedLoad.superblock is required")
	}
	first1000, ok := objectValue(superblock, "normativeFirst1000")
	if !ok {
		return missing, append(failed, "sustainedLoad.superblock.normativeFirst1000 is required")
	}
	prefix := "sustainedLoad.superblock.normativeFirst1000."
	for _, field := range []struct {
		key  string
		want int64
	}{
		{key: "lineCount", want: normativeOperationLineCount},
		{key: "byteCount", want: normativeOperationByteCount},
	} {
		value, exists := first1000[field.key]
		if !exists {
			missing = append(missing, prefix+field.key)
			continue
		}
		actual, ok := intValue(first1000, field.key)
		if !ok || actual != field.want {
			failed = append(failed, fmt.Sprintf("%s%s does not match the controlling count (actual %v)", prefix, field.key, value))
		}
	}
	declaredDigest, exists := first1000["sha256"]
	if !exists {
		missing = append(missing, prefix+"sha256")
	} else if declaredDigest != normativeOperationDigestPrefix+normativeOperationDigest {
		failed = append(failed, prefix+"sha256 does not match the independently recomputed controlling digest")
	}
	return missing, failed
}

const normativeOperationDigestPrefix = "sha256:"

func recomputeNormativeOperationDigest() (digest string, lines, bytes int) {
	var serialized strings.Builder
	serialized.Grow(normativeOperationByteCount)
	for subjectRequest := 0; subjectRequest < 100; subjectRequest++ {
		operation := "singleValueWrite"
		switch {
		case subjectRequest <= 94:
			operation = "canonicalNamespaceRead"
		case subjectRequest <= 98:
			operation = "metadataRead"
		}
		for subject := 0; subject < 10; subject++ {
			globalOrdinal := subjectRequest*10 + subject
			_, _ = fmt.Fprintf(&serialized, "%d,%d,%s\n", globalOrdinal, subject, operation)
		}
	}
	data := []byte(serialized.String())
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), strings.Count(serialized.String(), "\n"), len(data)
}
