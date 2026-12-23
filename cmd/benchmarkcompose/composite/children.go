package composite

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/sempeters/i18n/scripts/build/summary"
)

// This file intentionally wires only child integrity and identity in the first
// compile increment. Raw metric stages remain explicit non-pass blockers until
// their independent recomputers are added; no producer boolean can fill them.
func (v *validator) validateRunnerChild(descriptor ChildDescriptor) {
	envelope, native, requirements, ok := v.loadChild(descriptor, "runner", RunnerSuite)
	if !ok {
		return
	}
	v.runnerEnvelope = envelope
	v.runnerNative = native
	v.runnerRequirements = requirements
	v.addBlocker(StatusNotEvaluated, "runner_raw_metrics_pending", "result.runner", "independent runner raw-artifact and metric recomputation is not wired in this compile increment", "independent raw metric validation", "not_evaluated")
}

func (v *validator) validateStorageChild(descriptor ChildDescriptor) {
	envelope, native, requirements, ok := v.loadChild(descriptor, "storage", StorageSuite)
	if !ok {
		return
	}
	v.storageEnvelope = envelope
	v.storageNative = native
	v.storageRequirements = requirements
	v.addBlocker(StatusNotEvaluated, "storage_raw_metrics_pending", "result.storage", "independent real dual-backend storage raw-mechanics recomputation is not wired in this compile increment", "independent real storage mechanics validation", "not_evaluated")
}

func (v *validator) loadChild(descriptor ChildDescriptor, role, expectedSuite string) (map[string]any, map[string]any, []string, errorBoolean) {
	path := field("result", role)
	if descriptor.Kind != Kind {
		v.addBlocker(StatusFail, "wrong_kind", field(path, "kind"), "child kind does not match the composite contract", Kind, descriptor.Kind)
		return nil, nil, nil, false
	}
	if descriptor.Suite != expectedSuite {
		v.addBlocker(StatusFail, "wrong_suite", field(path, "suite"), "child suite does not match the composite contract", expectedSuite, descriptor.Suite)
		return nil, nil, nil, false
	}
	if !validSHA256(descriptor.SHA256) {
		v.addBlocker(StatusFail, "invalid_sha256", field(path, "sha256"), "child SHA-256 must be 64 lowercase hexadecimal characters", "64 lowercase hex characters", descriptor.SHA256)
		return nil, nil, nil, false
	}
	if !v.rootReady {
		return nil, nil, nil, false
	}
	resolved, err := v.resolveExistingFile(descriptor.Path)
	if err != nil {
		var pathErr *evidencePathError
		if errors.As(err, &pathErr) {
			code := "child_read_failed"
			if len(pathErr.code) > len("artifact_") {
				code = "child_" + pathErr.code[len("artifact_"):]
			}
			v.addFileBlocker(pathErr.status, code, field(path, "path"), descriptor.Path, pathErr.Error(), "regular child summary inside evidence root", descriptor.Path)
		} else {
			v.addFileBlocker(StatusNotEvaluated, "child_read_failed", field(path, "path"), descriptor.Path, err.Error(), nil, nil)
		}
		return nil, nil, nil, false
	}
	actualSHA, actualBytes, err := hashRegularFile(resolved.absolutePath)
	if err != nil {
		v.addFileBlocker(StatusNotEvaluated, "child_read_failed", field(path, "path"), resolved.relativePath, err.Error(), nil, nil)
		return nil, nil, nil, false
	}
	if actualSHA != descriptor.SHA256 {
		v.addFileBlocker(StatusFail, "child_sha256_mismatch", field(path, "sha256"), resolved.relativePath, "child summary content does not match its descriptor (stale or tampered evidence)", descriptor.SHA256, actualSHA)
		return nil, nil, nil, false
	}
	data, err := readExplicitJSONFile(resolved.absolutePath, maxJSONEvidenceBytes)
	if err != nil {
		v.addFileBlocker(StatusNotEvaluated, "child_read_failed", field(path, "path"), resolved.relativePath, err.Error(), nil, nil)
		return nil, nil, nil, false
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != actualSHA || int64(len(data)) != actualBytes {
		v.addFileBlocker(StatusFail, "child_changed_during_validation", field(path, "path"), resolved.relativePath, "child summary changed after its initial hash verification", actualSHA, hex.EncodeToString(digest[:]))
		return nil, nil, nil, false
	}
	envelope, err := decodeObject(data)
	if err != nil {
		v.addFileBlocker(StatusFail, "child_json_invalid", path, resolved.relativePath, fmt.Sprintf("parse child summary: %v", err), nil, nil)
		return nil, nil, nil, false
	}
	if _, err := summary.ValidateJSON(data); err != nil {
		v.addFileBlocker(StatusFail, "child_schema_invalid", path, resolved.relativePath, fmt.Sprintf("common envelope validation: %v", err), nil, nil)
		return nil, nil, nil, false
	}
	v.expectString(envelope, "schemaVersion", field(path, "schemaVersion"), summary.SchemaVersion, "wrong_schema_version")
	v.expectString(envelope, "kind", field(path, "kind"), Kind, "wrong_kind")
	v.expectString(envelope, "suite", field(path, "suite"), expectedSuite, "wrong_suite")
	requirements := []string{}
	if rawRequirements, ok := v.requiredArray(envelope, "requirements", field(path, "requirements")); ok {
		requirements = v.stringArray(rawRequirements, field(path, "requirements"))
	}
	result, ok := v.requiredObject(envelope, "result", field(path, "result"))
	if !ok {
		return nil, nil, nil, false
	}
	native := result
	if role == "runner" {
		native, ok = v.requiredObject(result, "native_report", field(path, "result.native_report"))
		if !ok {
			return nil, nil, nil, false
		}
	} else if nested, present := result["native_report"]; present {
		native, ok = asObject(nested)
		if !ok {
			v.addBlocker(StatusFail, "field_invalid", field(path, "result.native_report"), "native storage report must be an object", "object", nested)
			return nil, nil, nil, false
		}
	}
	return envelope, native, requirements, true
}

// errorBoolean keeps the loader's four return values readable at call sites
// without confusing an evidence result with a Go error. All failures are
// already represented as precise validation blockers.
type errorBoolean = bool
