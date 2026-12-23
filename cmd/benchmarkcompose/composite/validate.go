package composite

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sempeters/i18n/scripts/build/summary"
)

const maxJSONEvidenceBytes = 64 << 20

type validator struct {
	config Config
	result ValidationResult

	rootAbsolute string
	rootReal     string
	rootReady    bool
	artifacts    map[string]*verifiedArtifact

	parent               map[string]any
	parentResult         ParentResult
	parentResultRaw      map[string]any
	parentStatus         string
	parentDeclaredPassed bool
	parentParsed         bool
	parentRequirements   []string

	runnerStatus        string
	storageStatus       string
	runnerRequirements  []string
	storageRequirements []string
	runnerEnvelope      map[string]any
	storageEnvelope     map[string]any
	runnerNative        map[string]any
	storageNative       map[string]any
	storageLegs         map[string]map[string]any
	storageBackends     map[string]map[string]any
}

func newValidator(config Config) *validator {
	return &validator{
		config: config,
		result: ValidationResult{
			SchemaVersion: ValidationSchemaVersion, Status: StatusNotEvaluated,
			EvidenceClass: EvidenceClass, AcceptanceScope: AcceptanceScope,
			PerformanceAcceptance: Check{
				ID: "performance_acceptance", Status: StatusNotEvaluated,
				Reason: "composite mechanics evidence never claims performance-target measurement or acceptance",
			},
			PerformanceTargetsMeasured: false,
			ReferenceEvidence:          false,
			ReferenceAcceptance: Check{
				ID: "reference_acceptance", Status: StatusNotEvaluated,
				Reason: "P0-006 mechanics only; synthetic runner evidence and real storage smoke are not reference acceptance",
			},
			Checks: []Check{}, Blockers: []Blocker{},
		},
		artifacts:       make(map[string]*verifiedArtifact),
		runnerStatus:    StatusNotEvaluated,
		storageStatus:   StatusNotEvaluated,
		storageLegs:     make(map[string]map[string]any),
		storageBackends: make(map[string]map[string]any),
	}
}

func (v *validator) run() ValidationResult {
	if strings.TrimSpace(v.config.SummaryPath) == "" || strings.TrimSpace(v.config.EvidenceRoot) == "" {
		v.addBlocker(StatusFail, "invalid_invocation", "config", "summary path and evidence root are required", nil, nil)
		return v.finish()
	}
	v.prepareRoot()
	v.parseParent()
	if v.parentResultRaw != nil {
		if v.parentResult.Runner.Path != "" {
			start := len(v.result.Blockers)
			v.validateRunnerChild(v.parentResult.Runner)
			v.runnerStatus = v.statusSince(start)
			v.addCheck("runner_evidence", v.runnerStatus, "native runner child, raw artifacts, and recomputed mechanics", nil)
		}
		if v.parentResult.Storage.Path != "" {
			start := len(v.result.Blockers)
			v.validateStorageChild(v.parentResult.Storage)
			v.storageStatus = v.statusSince(start)
			v.addCheck("storage_evidence", v.storageStatus, "separate real dual-backend storage child and raw mechanics", nil)
		}
		v.validateParentRequirements()
		v.validateParentBackends()
	}
	return v.finish()
}

func (v *validator) prepareRoot() {
	root := strings.TrimSpace(v.config.EvidenceRoot)
	absolute, err := filepath.Abs(root)
	if err != nil {
		v.addBlocker(StatusNotEvaluated, "evidence_root_invalid", "config.evidence_root", fmt.Sprintf("resolve evidence root: %v", err), nil, root)
		return
	}
	v.rootAbsolute = filepath.Clean(absolute)
	real, err := filepath.EvalSymlinks(v.rootAbsolute)
	if err != nil {
		status := StatusNotEvaluated
		code := "evidence_root_read_failed"
		if errors.Is(err, os.ErrNotExist) {
			code = "evidence_root_missing"
		}
		v.addBlocker(status, code, "config.evidence_root", fmt.Sprintf("resolve evidence root: %v", err), nil, root)
		return
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		v.addBlocker(StatusNotEvaluated, "evidence_root_not_directory", "config.evidence_root", "evidence root must be an existing directory", "directory", real)
		return
	}
	v.rootReal = filepath.Clean(real)
	v.rootReady = true
}

func (v *validator) parseParent() {
	data, err := readExplicitJSONFile(v.config.SummaryPath, maxJSONEvidenceBytes)
	if err != nil {
		v.addBlocker(StatusNotEvaluated, "summary_read_failed", "summary", err.Error(), nil, v.config.SummaryPath)
		return
	}
	root, err := decodeObject(data)
	if err != nil {
		v.addBlocker(StatusFail, "summary_json_invalid", "summary", fmt.Sprintf("parse parent summary: %v", err), nil, nil)
		return
	}
	v.parent = root
	v.parentParsed = true
	if _, err := summary.ValidateJSON(data); err != nil {
		v.addBlocker(StatusFail, "summary_schema_invalid", "summary", fmt.Sprintf("common envelope validation: %v", err), nil, nil)
	}
	v.expectString(root, "schemaVersion", "schemaVersion", summary.SchemaVersion, "wrong_schema_version")
	v.expectString(root, "kind", "kind", Kind, "wrong_kind")
	v.expectString(root, "suite", "suite", Suite, "wrong_suite")
	status, ok := v.requiredString(root, "status", "status")
	if ok {
		v.parentStatus = status
		v.parentDeclaredPassed = status == string(summary.StatusPassed)
		if !v.parentDeclaredPassed {
			blockerStatus := StatusNotEvaluated
			if status == string(summary.StatusFailed) || status == string(summary.StatusInvalidInvocation) {
				blockerStatus = StatusFail
			}
			v.addBlocker(blockerStatus, "parent_status_not_passed", "status", "parent common summary does not declare a mechanics pass", string(summary.StatusPassed), status)
		}
	}
	requirements, ok := v.requiredArray(root, "requirements", "requirements")
	if ok {
		v.parentRequirements = v.stringArray(requirements, "requirements")
	}
	rawResult, ok := v.requiredObject(root, "result", "result")
	if !ok {
		return
	}
	v.parentResultRaw = rawResult
	v.parentResult = v.parseParentResult(rawResult)
}

func (v *validator) parseParentResult(raw map[string]any) ParentResult {
	const prefix = "result"
	v.rejectUnknownFields(raw, prefix, []string{
		"schema_version", "kind", "suite", "evidence_class", "acceptance_scope",
		"performance_acceptance", "performance_targets_measured", "reference_evidence", "runner", "storage",
	})
	var result ParentResult
	result.SchemaVersion = v.expectStringValue(raw, "schema_version", field(prefix, "schema_version"), SchemaVersion, "wrong_schema_version")
	result.Kind = v.expectStringValue(raw, "kind", field(prefix, "kind"), Kind, "wrong_kind")
	result.Suite = v.expectStringValue(raw, "suite", field(prefix, "suite"), Suite, "wrong_suite")
	result.EvidenceClass = v.expectStringValue(raw, "evidence_class", field(prefix, "evidence_class"), EvidenceClass, "wrong_evidence_class")
	result.AcceptanceScope = v.expectStringValue(raw, "acceptance_scope", field(prefix, "acceptance_scope"), AcceptanceScope, "wrong_acceptance_scope")
	result.PerformanceAcceptance = v.expectStringValue(raw, "performance_acceptance", field(prefix, "performance_acceptance"), PerformanceScope, "performance_claim_forbidden")
	result.PerformanceTargetsMeasured = v.expectBoolValue(raw, "performance_targets_measured", field(prefix, "performance_targets_measured"), false, "performance_claim_forbidden")
	result.ReferenceEvidence = v.expectBoolValue(raw, "reference_evidence", field(prefix, "reference_evidence"), false, "reference_claim_forbidden")
	result.Runner = v.parseChildDescriptor(raw, "runner", prefix, Kind, RunnerSuite)
	result.Storage = v.parseChildDescriptor(raw, "storage", prefix, Kind, StorageSuite)
	return result
}

func (v *validator) parseChildDescriptor(parent map[string]any, key, prefix, expectedKind, expectedSuite string) ChildDescriptor {
	path := field(prefix, key)
	raw, ok := v.requiredObject(parent, key, path)
	if !ok {
		return ChildDescriptor{}
	}
	v.rejectUnknownFields(raw, path, []string{"path", "sha256", "kind", "suite"})
	var descriptor ChildDescriptor
	descriptor.Path = v.requiredStringValue(raw, "path", field(path, "path"))
	descriptor.SHA256 = v.requiredStringValue(raw, "sha256", field(path, "sha256"))
	descriptor.Kind = v.expectStringValue(raw, "kind", field(path, "kind"), expectedKind, "wrong_kind")
	descriptor.Suite = v.expectStringValue(raw, "suite", field(path, "suite"), expectedSuite, "wrong_suite")
	if descriptor.SHA256 != "" && !validSHA256(descriptor.SHA256) {
		v.addBlocker(StatusFail, "invalid_sha256", field(path, "sha256"), "child SHA-256 must be 64 lowercase hexadecimal characters", "64 lowercase hex characters", descriptor.SHA256)
	}
	return descriptor
}

func (v *validator) validateParentRequirements() {
	required := []string{"PERF-002", "PERF-003", "PERF-004", "PERF-005"}
	required = append(required, v.runnerRequirements...)
	required = append(required, v.storageRequirements...)
	missing := missingStrings(v.parentRequirements, required)
	if len(missing) != 0 {
		v.addBlocker(StatusNotEvaluated, "missing_requirements", "requirements", "parent requirements do not include the P0-006 and child requirement sets", []string{}, missing)
		v.addCheck("parent_requirements", StatusNotEvaluated, "required requirement IDs are missing", missing)
		return
	}
	v.addCheck("parent_requirements", StatusPass, "parent carries the core and referenced-child requirement IDs", v.parentRequirements)
}

func (v *validator) validateParentBackends() {
	raw, ok := v.requiredArray(v.parent, "backends", "backends")
	if !ok {
		return
	}
	seen := make(map[string]map[string]any)
	valid := true
	for index, value := range raw {
		path := indexField("backends", index)
		backend, ok := asObject(value)
		if !ok {
			v.addBlocker(StatusFail, "parent_backend_invalid", path, "parent backend entry must be an object", "object", value)
			valid = false
			continue
		}
		name := v.requiredStringValue(backend, "backend", field(path, "backend"))
		status := v.requiredStringValue(backend, "status", field(path, "status"))
		if name != "sqlite" && name != "postgres" {
			v.addBlocker(StatusFail, "wrong_backend", field(path, "backend"), "parent mechanics requires exact sqlite and postgres backends", "sqlite or postgres", name)
			valid = false
		}
		if _, duplicate := seen[name]; duplicate {
			v.addBlocker(StatusFail, "duplicate_backend", field(path, "backend"), "duplicate parent backend", nil, name)
			valid = false
		}
		seen[name] = backend
		if status != string(summary.StatusPassed) {
			v.addBlocker(StatusFail, "parent_backend_not_passed", field(path, "status"), "real storage parent backend is not passed", string(summary.StatusPassed), status)
			valid = false
		}
		result, ok := v.requiredObject(backend, "result", field(path, "result"))
		if ok {
			v.expectBool(result, "real_backend", field(path, "result.real_backend"), true, "synthetic_promoted")
			v.expectBool(result, "synthetic", field(path, "result.synthetic"), false, "synthetic_promoted")
		}
	}
	for _, name := range []string{"sqlite", "postgres"} {
		if _, present := seen[name]; !present {
			v.addBlocker(StatusNotEvaluated, "missing_backend", "backends", "parent is missing a real storage backend", name, nil)
			valid = false
		}
	}
	if len(seen) == 2 && len(v.storageBackends) == 2 {
		for _, name := range []string{"sqlite", "postgres"} {
			parentBackend := seen[name]
			storageBackend := v.storageBackends[name]
			if storageBackend == nil {
				valid = false
				continue
			}
			if parentBackend["status"] != storageBackend["status"] || !jsonEqual(parentBackend["result"], storageBackend["result"]) {
				v.addBlocker(StatusFail, "parent_backend_mismatch", backendField("backends", name), "parent backend result is not byte-semantically identical to the hashed storage child leg", storageBackend["result"], parentBackend["result"])
				valid = false
			}
		}
	}
	status := StatusPass
	reason := "parent real backend results match the separate storage child"
	if !valid {
		status = StatusFail
		reason = "parent backend identities or results are inconsistent"
	}
	v.addCheck("parent_backends", status, reason, nil)
}

func (v *validator) finish() ValidationResult {
	preliminary := v.statusSince(0)
	if v.parentParsed && v.parentDeclaredPassed && preliminary != StatusPass {
		v.addBlocker(StatusFail, "parent_pass_unsupported", "status", "parent declares passed but independent composite evidence does not support that pass", "independently supported mechanics pass", preliminary)
	}
	status := v.statusSince(0)
	if v.runnerStatus != StatusPass || v.storageStatus != StatusPass {
		if status == StatusPass {
			status = StatusNotEvaluated
		}
	}
	v.result.Status = status
	v.result.Valid = status == StatusPass
	v.result.P0006 = Check{
		ID: "p0_006_runner_and_storage_mechanics", Status: status,
		Reason: "pass requires the parent, native runner mechanics, and separate real dual-backend storage mechanics; no performance or reference acceptance is granted",
		Actual: map[string]any{"runner": v.runnerStatus, "storage": v.storageStatus, "parent_status": v.parentStatus},
	}
	v.deduplicateAndSort()
	return v.result
}

func (v *validator) deduplicateAndSort() {
	seen := make(map[string]struct{}, len(v.result.Blockers))
	blockers := v.result.Blockers[:0]
	for _, blocker := range v.result.Blockers {
		key := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%v\x00%v", blocker.Status, blocker.Code, blocker.Field, blocker.Message, blocker.Expected, blocker.Actual)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		blockers = append(blockers, blocker)
	}
	v.result.Blockers = blockers
	sort.SliceStable(v.result.Blockers, func(i, j int) bool {
		left, right := v.result.Blockers[i], v.result.Blockers[j]
		if left.Field != right.Field {
			return left.Field < right.Field
		}
		if left.Code != right.Code {
			return left.Code < right.Code
		}
		return left.Message < right.Message
	})
	sort.SliceStable(v.result.Checks, func(i, j int) bool { return v.result.Checks[i].ID < v.result.Checks[j].ID })
	if v.result.Blockers == nil {
		v.result.Blockers = []Blocker{}
	}
	if v.result.Checks == nil {
		v.result.Checks = []Check{}
	}
}

func (v *validator) statusSince(start int) string {
	status := StatusPass
	for _, blocker := range v.result.Blockers[start:] {
		switch blocker.Status {
		case StatusFail:
			return StatusFail
		case StatusNotEvaluated:
			status = StatusNotEvaluated
		}
	}
	return status
}

func (v *validator) addBlocker(status, code, path, message string, expected, actual any) {
	if status != StatusFail && status != StatusNotEvaluated {
		status = StatusFail
	}
	v.result.Blockers = append(v.result.Blockers, Blocker{
		Status: status, Code: code, Field: path, Message: message, Expected: expected, Actual: actual,
	})
}

func (v *validator) addFileBlocker(status, code, path, evidencePath, message string, expected, actual any) {
	v.addBlocker(status, code, path, message, expected, actual)
	if len(v.result.Blockers) != 0 {
		v.result.Blockers[len(v.result.Blockers)-1].EvidencePath = evidencePath
	}
}

func (v *validator) addCheck(id, status, reason string, actual any) {
	v.result.Checks = append(v.result.Checks, Check{ID: id, Status: status, Reason: reason, Actual: actual})
}

func (v *validator) requiredObject(parent map[string]any, key, path string) (map[string]any, bool) {
	value, exists := parent[key]
	if !exists || value == nil {
		v.addBlocker(StatusNotEvaluated, "field_missing", path, "required object is missing", "object", nil)
		return nil, false
	}
	object, ok := value.(map[string]any)
	if !ok {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be an object", "object", value)
		return nil, false
	}
	return object, true
}

func (v *validator) requiredArray(parent map[string]any, key, path string) ([]any, bool) {
	value, exists := parent[key]
	if !exists || value == nil {
		v.addBlocker(StatusNotEvaluated, "field_missing", path, "required array is missing", "array", nil)
		return nil, false
	}
	array, ok := value.([]any)
	if !ok {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be an array", "array", value)
		return nil, false
	}
	return array, true
}

func (v *validator) requiredString(parent map[string]any, key, path string) (string, bool) {
	value, exists := parent[key]
	if !exists || value == nil {
		v.addBlocker(StatusNotEvaluated, "field_missing", path, "required string is missing", "string", nil)
		return "", false
	}
	text, ok := value.(string)
	if !ok {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be a string", "string", value)
		return "", false
	}
	return text, true
}

func (v *validator) requiredStringValue(parent map[string]any, key, path string) string {
	value, _ := v.requiredString(parent, key, path)
	return value
}

func (v *validator) expectString(parent map[string]any, key, path, expected, code string) bool {
	return v.expectStringValue(parent, key, path, expected, code) == expected
}

func (v *validator) expectStringValue(parent map[string]any, key, path, expected, code string) string {
	actual, ok := v.requiredString(parent, key, path)
	if !ok {
		return ""
	}
	if actual != expected {
		v.addBlocker(StatusFail, code, path, "string identity does not match the required value", expected, actual)
	}
	return actual
}

func (v *validator) requiredBool(parent map[string]any, key, path string) (bool, bool) {
	value, exists := parent[key]
	if !exists || value == nil {
		v.addBlocker(StatusNotEvaluated, "field_missing", path, "required boolean is missing; false cannot be inferred", "boolean", nil)
		return false, false
	}
	boolean, ok := value.(bool)
	if !ok {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be a boolean", "boolean", value)
		return false, false
	}
	return boolean, true
}

func (v *validator) expectBool(parent map[string]any, key, path string, expected bool, code string) bool {
	return v.expectBoolValue(parent, key, path, expected, code) == expected
}

func (v *validator) expectBoolValue(parent map[string]any, key, path string, expected bool, code string) bool {
	actual, ok := v.requiredBool(parent, key, path)
	if !ok {
		return false
	}
	if actual != expected {
		v.addBlocker(StatusFail, code, path, "boolean identity does not match the required non-promoted value", expected, actual)
	}
	return actual
}

func (v *validator) requiredInt64(parent map[string]any, key, path string) (int64, bool) {
	value, exists := parent[key]
	if !exists || value == nil {
		v.addBlocker(StatusNotEvaluated, "field_missing", path, "required integer is missing; zero cannot be inferred", "integer", nil)
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be an integer", "integer", value)
		return 0, false
	}
	parsed, err := number.Int64()
	if err != nil {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be an integer", "integer", value)
		return 0, false
	}
	return parsed, true
}

func (v *validator) requiredUint64(parent map[string]any, key, path string) (uint64, bool) {
	value, exists := parent[key]
	if !exists || value == nil {
		v.addBlocker(StatusNotEvaluated, "field_missing", path, "required unsigned integer is missing; zero cannot be inferred", "unsigned integer", nil)
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be an unsigned integer", "unsigned integer", value)
		return 0, false
	}
	parsed, err := number.Int64()
	if err != nil || parsed < 0 {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be a nonnegative integer", "nonnegative integer", value)
		return 0, false
	}
	return uint64(parsed), true
}

func (v *validator) requiredTime(parent map[string]any, key, path string) (time.Time, bool) {
	text, ok := v.requiredString(parent, key, path)
	if !ok {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || parsed.IsZero() {
		v.addBlocker(StatusFail, "field_invalid", path, "required value must be a nonzero RFC3339 timestamp", "RFC3339 timestamp", text)
		return time.Time{}, false
	}
	return parsed, true
}

func (v *validator) rejectUnknownFields(object map[string]any, path string, allowed []string) {
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	for key := range object {
		if _, ok := set[key]; !ok {
			v.addBlocker(StatusFail, "unknown_field", field(path, key), "field is not part of the versioned composite contract", allowed, key)
		}
	}
}

func (v *validator) stringArray(array []any, path string) []string {
	result := make([]string, 0, len(array))
	for index, value := range array {
		text, ok := value.(string)
		if !ok {
			v.addBlocker(StatusFail, "field_invalid", indexField(path, index), "requirement ID must be a string", "string", value)
			continue
		}
		result = append(result, text)
	}
	return result
}

func missingStrings(actual, required []string) []string {
	set := make(map[string]struct{}, len(actual))
	for _, value := range actual {
		set[value] = struct{}{}
	}
	seen := make(map[string]struct{})
	var missing []string
	for _, value := range required {
		if _, present := set[value]; present {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		missing = append(missing, value)
	}
	sort.Strings(missing)
	return missing
}

func jsonEqual(left, right any) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}
