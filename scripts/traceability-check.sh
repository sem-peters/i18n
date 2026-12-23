#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=scripts/phase-gate/common.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/phase-gate/common.sh"

# Preserve a parent gate's identity before common.sh creates the nested run's
# local identity. Both validators and the retained identity must use one ID.
caller_run_id="${GATE_RUN_ID:-${I18N_RUN_ID:-${I18N_PHASE_GATE_RUN_ID:-}}}"
gate_init traceability-check traceability-check
if [[ -n "$caller_run_id" ]]; then
  if ! node -e 'process.exit(/^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$/.test(process.argv[1]) ? 0 : 1)' "$caller_run_id"; then
    gate_finish failed invalid_run_identity "caller run identity is invalid; expected 8-128 characters using letters, digits, dot, underscore, colon, or hyphen" 2 "" "" ""
  fi
  gate_run_id="$caller_run_id"
  export GATE_RUN_ID="$gate_run_id"
  if declare -F gate_write_run_identity >/dev/null; then
    gate_write_run_identity
  fi
  printf 'caller run identity retained: %s\n' "$gate_run_id" >&2
fi
run_id="$gate_run_id"

plan_file="${I18N_PLAN_FILE:-$gate_root_dir/docs/implementation-plan.md}"
spec_file="${I18N_SPEC_FILE:-$gate_root_dir/docs/specification.md}"
addendum_file="${I18N_ADDENDUM_FILE:-$gate_root_dir/docs/implementation-plan-addendum.md}"
catalog_file="${I18N_REQUIREMENT_CATALOG_FILE:-$gate_root_dir/scripts/build/summary/requirements-catalog.json}"
adr_dir="${I18N_ADR_DIR:-$gate_root_dir/docs/adr}"
profile_file="${I18N_PROFILE_FILE:-$gate_root_dir/docs/contract/benchmark-profile-v1.json}"
revision_file="${I18N_PROFILE_REVISION_FILE:-$gate_root_dir/docs/contract/fixtures/benchmark/profile-revision-v1.json}"
validator="${I18N_PLAN_VALIDATOR:-${I18N_VALIDATOR:-$gate_root_dir/docs/validate-plan-traceability.js}}"
verification_file="${I18N_VERIFICATION_FILE:-$gate_root_dir/docs/plan-traceability-verification.md}"
negative_evidence_file="${I18N_NEGATIVE_EVIDENCE_FILE:-$gate_root_dir/scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json}"
test_harness_file="${I18N_TRACEABILITY_TEST_HARNESS:-$gate_root_dir/scripts/phase-gate/tests/traceability-validation-test.cjs}"
task_evidence_file="${I18N_TASK_EVIDENCE_FILE:-${I18N_PHASE_GATE_EVIDENCE_MANIFEST:-}}"
task_evidence_dir="${I18N_TASK_EVIDENCE_DIR:-${I18N_PHASE_GATE_TASK_EVIDENCE_DIR:-}}"

# Resolve the overridden paths without changing the user's files.
plan_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$plan_file")"
spec_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$spec_file")"
addendum_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$addendum_file")"
catalog_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$catalog_file")"
adr_dir="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$adr_dir")"
profile_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$profile_file")"
revision_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$revision_file")"
validator="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$validator")"
verification_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$verification_file")"
negative_evidence_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$negative_evidence_file")"
test_harness_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$test_harness_file")"
if [[ -n "$task_evidence_file" ]]; then
  task_evidence_file="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$task_evidence_file")"
fi
if [[ -n "$task_evidence_dir" ]]; then
  task_evidence_dir="$(node -e 'console.log(require("path").resolve(process.argv[1]))' "$task_evidence_dir")"
fi

validator_stdout="$gate_evidence_dir/logs/plan-validator.stdout.json"
validator_stderr="$gate_evidence_dir/logs/plan-validator.stderr.log"
analysis_file="$gate_evidence_dir/plan-analysis.json"
analysis_stderr="$gate_evidence_dir/logs/plan-analysis.stderr.log"
operation_file="$gate_artifact_dir/normative-first-1000.csv"
validator_exit=3
analysis_exit=3
validator_invoked=0

validator_args=(
  --plan "$plan_file" --spec "$spec_file" --addendum "$addendum_file"
  --adr-dir "$adr_dir" --verification "$verification_file"
  --negative-evidence "$negative_evidence_file"
)
if [[ -n "$task_evidence_file" ]]; then
  validator_args+=(--task-evidence "$task_evidence_file")
fi
if [[ -n "$task_evidence_dir" ]]; then
  validator_args+=(--task-evidence-dir "$task_evidence_dir")
fi
if [[ -n "$run_id" ]]; then
  validator_args+=(--run-id "$run_id")
fi
printf '%s\n' "$validator" > "$gate_evidence_dir/validator-path.txt"
{
  printf 'node'
  printf ' %q' "$validator" "${validator_args[@]}"
  printf '\n'
} > "$gate_evidence_dir/logs/plan-validator.command.txt"
chmod 600 "$gate_evidence_dir/validator-path.txt" "$gate_evidence_dir/logs/plan-validator.command.txt"

if [[ -f "$validator" ]]; then
  validator_invoked=1
  set +e
  node "$validator" "${validator_args[@]}" > "$validator_stdout" 2> "$validator_stderr"
  validator_exit=$?
  set -e
else
  printf '{"status":"FAIL","errors":[{"code":"validator-not-implemented","message":"plan validator is absent: %s"}]}\n' "$validator" > "$validator_stdout"
  printf 'plan validator is absent: %s\n' "$validator" > "$validator_stderr"
fi
printf '%s\n' "$validator_exit" > "$gate_evidence_dir/logs/plan-validator.exit-code"
chmod 600 "$validator_stdout" "$validator_stderr" "$gate_evidence_dir/logs/plan-validator.exit-code"

set +e
GATE_ROOT_DIR="$gate_root_dir" GATE_PLAN_FILE="$plan_file" GATE_SPEC_FILE="$spec_file" \
GATE_ADDENDUM_FILE="$addendum_file" GATE_CATALOG_FILE="$catalog_file" \
GATE_ADR_DIR="$adr_dir" GATE_PROFILE_FILE="$profile_file" GATE_PROFILE_REVISION_FILE="$revision_file" \
GATE_VALIDATOR_FILE="$validator" GATE_WRAPPER_FILE="$gate_root_dir/scripts/traceability-check.sh" \
GATE_TEST_HARNESS_FILE="$test_harness_file" GATE_VERIFICATION_FILE="$verification_file" \
GATE_NEGATIVE_EVIDENCE_FILE="$negative_evidence_file" GATE_RUN_ID="$run_id" \
GATE_OPERATION_OUTPUT="$operation_file" GATE_TASK_EVIDENCE_FILE="$task_evidence_file" \
GATE_TASK_EVIDENCE_DIR="$task_evidence_dir" \
  node "$gate_root_dir/scripts/phase-gate/verification-lib.cjs" traceability \
  > "$analysis_file" 2> "$analysis_stderr"
analysis_exit=$?
set -e
printf '%s\n' "$analysis_exit" > "$gate_evidence_dir/logs/plan-analysis.exit-code"
chmod 600 "$analysis_file" "$analysis_stderr" "$gate_evidence_dir/logs/plan-analysis.exit-code" "$operation_file" 2>/dev/null || true

manifest_file="$gate_evidence_dir/traceability-check-evidence-manifest.json"
result_file="$gate_evidence_dir/traceability-result.json"
assessment_file="$gate_evidence_dir/validator-assessment.json"

# Assess the plan owner's result independently; a zero process exit alone is
# not accepted as a PASS.  This also retains a machine-readable coordination
# record when the owner's replacement is still being edited.
set +e
GATE_VALIDATOR_EXIT="$validator_exit" GATE_ANALYSIS_EXIT="$analysis_exit" \
GATE_VALIDATOR_INVOKED="$validator_invoked" GATE_VALIDATOR_STDOUT="$validator_stdout" \
GATE_ANALYSIS_FILE="$analysis_file" GATE_ASSESSMENT_FILE="$assessment_file" \
  node <<'NODE' > "$gate_evidence_dir/logs/validator-assessment.stdout.json" 2> "$gate_evidence_dir/logs/validator-assessment.stderr.log"
const fs = require('fs');
const errors = [];
let validator = null;
let analysis = null;
try { validator = JSON.parse(fs.readFileSync(process.env.GATE_VALIDATOR_STDOUT, 'utf8')); }
catch (error) { errors.push({code: 'invalid-plan-validator-output', message: error.message}); }
try { analysis = JSON.parse(fs.readFileSync(process.env.GATE_ANALYSIS_FILE, 'utf8')); }
catch (error) { errors.push({code: 'invalid-plan-analysis-output', message: error.message}); }
const validatorExit = Number(process.env.GATE_VALIDATOR_EXIT);
const analysisExit = Number(process.env.GATE_ANALYSIS_EXIT);
if (process.env.GATE_VALIDATOR_INVOKED !== '1') errors.push({code: 'validator-not-implemented', message: 'the plan owner validator was not invoked because it is absent'});
else if (validatorExit !== 0) errors.push({code: 'plan-validator-failed', message: `plan validator exited ${validatorExit}`});
if (validator) {
  if (validator.status !== 'PASS') errors.push({code: 'plan-validator-status', message: `plan validator status is ${validator.status || 'missing'}, want PASS`});
  for (const [field, expected, code, label] of [
    ['taskCount', 102, 'plan-validator-task-count', 'tasks'],
    ['requirementCount', 78, 'plan-validator-requirement-count', 'requirements'],
    ['dependencyEdgeCount', 244, 'plan-validator-dependency-edge-count', 'DEP edges'],
  ]) {
    if (validator[field] !== expected) errors.push({code, message: `plan validator reported ${validator[field]} ${label}, want ${expected}`});
  }
  if ((Object.prototype.hasOwnProperty.call(validator, 'errorCount') && validator.errorCount !== 0) || (Array.isArray(validator.errors) && validator.errors.length !== 0)) errors.push({code: 'plan-validator-errors', message: 'plan validator reported errors'});
  if ((Object.prototype.hasOwnProperty.call(validator, 'adrCatalogIssueCount') && validator.adrCatalogIssueCount !== 0) || (Array.isArray(validator.adrCatalogIssues) && validator.adrCatalogIssues.length !== 0)) errors.push({code: 'plan-validator-adr-catalog', message: 'plan validator reported ADR catalog issues'});
  if ((Object.prototype.hasOwnProperty.call(validator, 'cycleCount') && validator.cycleCount !== 0) || (Array.isArray(validator.cycles) && validator.cycles.length !== 0)) errors.push({code: 'plan-validator-cycle', message: 'plan validator reported a dependency cycle'});
  if ((Object.prototype.hasOwnProperty.call(validator, 'semanticRulingIssueCount') && validator.semanticRulingIssueCount !== 0) || (Array.isArray(validator.semanticRulingIssues) && validator.semanticRulingIssues.length !== 0)) errors.push({code: 'plan-validator-semantic-ruling', message: 'plan validator reported semantic ruling issues'});
}
if (analysis) {
  for (const [actual, expected, code, label] of [
    [analysis.plan && analysis.plan.taskCount, 102, 'supplemental-task-count', 'tasks'],
    [analysis.plan && analysis.plan.dependencyEdgeCount, 244, 'supplemental-dependency-edge-count', 'DEP edges'],
    [analysis.specification && analysis.specification.requirementCount, 78, 'supplemental-requirement-count', 'requirements'],
  ]) {
    if (actual !== expected) errors.push({code, message: `supplemental analysis reported ${actual} ${label}, want ${expected}`});
  }
  if (analysis.coverage && Array.isArray(analysis.coverage.uncovered) && analysis.coverage.uncovered.length > 0) errors.push({code: 'supplemental-direct-coverage', message: `direct REQ coverage is missing: ${analysis.coverage.uncovered.join(',')}`});
  if (!analysis.verification || analysis.verification.status !== 'PASS') errors.push({code: 'verification-evidence-required', message: 'supplemental analysis did not validate current repository verification and negative evidence'});
  if (validator) {
    if (!validator.taskEvidence || !analysis.taskEvidence) {
      errors.push({code: 'validator-analysis-evidence-interface-missing', message: 'both validators must record the task evidence file, directory, and run identity'});
    } else {
      for (const [mainKey, supplementalKey] of [['evidenceFile', 'evidenceFile'], ['evidenceDirectory', 'evidenceDirectory'], ['runId', 'runId']]) {
        if (validator.taskEvidence[mainKey] !== analysis.taskEvidence[supplementalKey]) errors.push({code: 'validator-analysis-evidence-interface-mismatch', message: `task evidence ${mainKey} differs between main and supplemental validators`, main: validator.taskEvidence[mainKey], supplemental: analysis.taskEvidence[supplementalKey]});
      }
    }
    if (JSON.stringify(validator.checkedTaskIds || []) !== JSON.stringify(analysis.plan && analysis.plan.checkedTaskIds || [])) errors.push({code: 'validator-analysis-checked-task-mismatch', message: 'main and supplemental validators evaluated different checked-task IDs'});
  }
  if (validator) {
    if (!validator.inputHashes || !analysis.plan || !analysis.specification) {
      errors.push({code: 'validator-analysis-input-hashes-missing', message: 'both validators must record current plan/specification hashes'});
    } else if (validator.inputHashes.planSha256 !== analysis.plan.sha256 || validator.inputHashes.specificationSha256 !== analysis.specification.sha256 || validator.inputHashes.addendumSha256 !== (analysis.verification && analysis.verification.addendumSha256)) {
      errors.push({code: 'validator-analysis-input-hash-mismatch', message: 'validator and supplemental analysis reviewed different plan/specification/addendum bytes'});
    }
  }
}
if (analysisExit !== 0 || !analysis || analysis.ok !== true) errors.push({code: 'supplemental-traceability-failed', message: `supplemental traceability analysis exited ${analysisExit}`});
const result = {ok: errors.length === 0, validatorExit, analysisExit, errors, validatorStatus: validator && validator.status || null, analysisOK: analysis && analysis.ok === true};
fs.writeFileSync(process.env.GATE_ASSESSMENT_FILE, JSON.stringify(result, null, 2) + '\n', {mode: 0o600});
console.log(JSON.stringify(result, null, 2));
NODE
assessment_exit=$?
set -e
chmod 600 "$assessment_file" "$gate_evidence_dir/logs/validator-assessment.stdout.json" "$gate_evidence_dir/logs/validator-assessment.stderr.log" 2>/dev/null || true
if [[ "$assessment_exit" -ne 0 ]]; then
  printf '{"ok":false,"errors":[{"code":"assessment-failed","message":"validator assessment could not be completed"}]}\n' > "$assessment_file"
  chmod 600 "$assessment_file"
fi

# Build the retained manifest and the result object.  The manifest hash is
# computed only after the manifest is complete, so the envelope can bind to it
# without a circular self-hash.
set +e
GATE_MANIFEST_FILE="$manifest_file" GATE_RESULT_FILE="$result_file" \
GATE_ASSESSMENT_FILE="$assessment_file" GATE_ANALYSIS_FILE="$analysis_file" \
GATE_VALIDATOR_STDOUT="$validator_stdout" GATE_VALIDATOR_STDERR="$validator_stderr" \
GATE_ANALYSIS_STDERR="$analysis_stderr" GATE_OPERATION_FILE="$operation_file" \
GATE_VALIDATOR_EXIT="$validator_exit" GATE_ANALYSIS_EXIT="$analysis_exit" \
GATE_VALIDATOR_INVOKED="$validator_invoked" GATE_VALIDATOR_COMMAND="$gate_evidence_dir/logs/plan-validator.command.txt" \
GATE_VERIFICATION_FILE="$verification_file" GATE_NEGATIVE_EVIDENCE_FILE="$negative_evidence_file" \
GATE_TASK_EVIDENCE_FILE="$task_evidence_file" GATE_TASK_EVIDENCE_DIR="$task_evidence_dir" GATE_RUN_ID="$run_id" \
  node <<'NODE' > "$gate_evidence_dir/logs/manifest-assembly.stdout.log" 2> "$gate_evidence_dir/logs/manifest-assembly.stderr.log"
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const read = (file) => JSON.parse(fs.readFileSync(file, 'utf8'));
const hash = (file) => crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');
const evidence = (file, role) => ({path: path.resolve(file), role, bytes: fs.statSync(file).size, sha256: hash(file)});
const assessment = read(process.env.GATE_ASSESSMENT_FILE);
const analysis = read(process.env.GATE_ANALYSIS_FILE);
let validator = null;
let validatorError = null;
try { validator = read(process.env.GATE_VALIDATOR_STDOUT); } catch (error) { validatorError = error.message; }
const errors = [...(assessment.errors || []), ...(analysis.errors || [])];
if (validatorError) errors.push({code: 'invalid-plan-validator-output', message: validatorError});
const ok = assessment.ok === true && analysis.ok === true && analysis.verification && analysis.verification.status === 'PASS' && Number(process.env.GATE_VALIDATOR_EXIT) === 0 && Number(process.env.GATE_ANALYSIS_EXIT) === 0 && validator && validator.status === 'PASS';
const status = ok ? 'passed' : 'failed';
const exitCode = ok ? 0 : (process.env.GATE_VALIDATOR_INVOKED === '1' ? 1 : 3);
const artifacts = [];
for (const [file, role] of [
  [process.env.GATE_VALIDATOR_STDOUT, 'plan-validator-stdout'],
  [process.env.GATE_VALIDATOR_STDERR, 'plan-validator-stderr'],
  [process.env.GATE_ANALYSIS_FILE, 'supplemental-analysis'],
  [process.env.GATE_ANALYSIS_STDERR, 'supplemental-analysis-stderr'],
  [process.env.GATE_ASSESSMENT_FILE, 'validator-assessment'],
  [process.env.GATE_OPERATION_FILE, 'normative-first-1000'],
  [process.env.GATE_VERIFICATION_FILE, 'verification-report'],
  [process.env.GATE_NEGATIVE_EVIDENCE_FILE, 'retained-negative-evidence'],
  [process.env.GATE_TASK_EVIDENCE_FILE, 'checked-task-evidence-manifest'],
]) {
  if (file && fs.existsSync(file)) artifacts.push(evidence(file, role));
}
if (process.env.GATE_TASK_EVIDENCE_DIR && fs.existsSync(process.env.GATE_TASK_EVIDENCE_DIR)) {
  for (const name of fs.readdirSync(process.env.GATE_TASK_EVIDENCE_DIR).filter((entry) => entry.endsWith('.json')).sort()) {
    artifacts.push(evidence(path.join(process.env.GATE_TASK_EVIDENCE_DIR, name), 'checked-task-evidence'));
  }
}
const manifest = {
  schemaVersion: 'i18n.verification-evidence.v1', kind: 'traceability-check', suite: 'traceability-check',
  status, exitCode, createdAt: new Date().toISOString(), validatorInvoked: process.env.GATE_VALIDATOR_INVOKED === '1',
  validator: {commandFile: path.resolve(process.env.GATE_VALIDATOR_COMMAND), exitCode: Number(process.env.GATE_VALIDATOR_EXIT), result: validator},
  analysisExitCode: Number(process.env.GATE_ANALYSIS_EXIT), analysis,
  specificationRequirementCount: analysis.specification && analysis.specification.requirementCount || 0,
  taskCount: analysis.plan && analysis.plan.taskCount || 0,
  dependencyEdgeCount: analysis.plan && analysis.plan.dependencyEdgeCount || 0,
  checkedTaskIds: analysis.plan && analysis.plan.checkedTaskIds || [],
  taskEvidence: validator && validator.taskEvidence || null,
  runId: process.env.GATE_RUN_ID || null,
  verification: analysis.verification || null,
  profile: analysis.profile || null, artifacts, blockers: errors,
  coordination: ok ? 'plan validator and supplemental checks passed; this is static traceability evidence only; checked-task acceptance requires the separate strict task/suite evidence interface' : 'plan validator or supplemental checks did not pass; no plan ownership or task completion is claimed',
};
fs.writeFileSync(process.env.GATE_MANIFEST_FILE, JSON.stringify(manifest, null, 2) + '\n', {mode: 0o600});
const manifestHash = hash(process.env.GATE_MANIFEST_FILE);
const result = {
  schemaVersion: 'i18n.traceability-result.v1', status, acceptanceStatus: ok ? 'passed' : 'blocked',
  requirementCount: manifest.specificationRequirementCount,
  taskCount: manifest.taskCount, dependencyEdgeCount: manifest.dependencyEdgeCount,
  checkedTaskIds: manifest.checkedTaskIds, runId: manifest.runId,
  validatorExitCode: Number(process.env.GATE_VALIDATOR_EXIT),
  analysisExitCode: Number(process.env.GATE_ANALYSIS_EXIT), blockers: errors,
  verificationPath: process.env.GATE_VERIFICATION_FILE ? path.resolve(process.env.GATE_VERIFICATION_FILE) : null,
  verificationSha256: analysis.verification && analysis.verification.verificationSha256 || null,
  negativeEvidencePath: process.env.GATE_NEGATIVE_EVIDENCE_FILE ? path.resolve(process.env.GATE_NEGATIVE_EVIDENCE_FILE) : null,
  negativeEvidenceSha256: analysis.verification && analysis.verification.negativeEvidenceSha256 || null,
  evidenceManifestPath: path.resolve(process.env.GATE_MANIFEST_FILE), evidenceManifestSha256: manifestHash,
  manifestPath: path.resolve(process.env.GATE_MANIFEST_FILE), manifestSha256: manifestHash,
  profileSha256: analysis.profile && analysis.profile.profileSha256 || null,
  operationSha256: analysis.profile && analysis.profile.operation && analysis.profile.operation.sha256 || null,
};
fs.writeFileSync(process.env.GATE_RESULT_FILE, JSON.stringify(result, null, 2) + '\n', {mode: 0o600});
fs.writeFileSync(process.env.GATE_MANIFEST_FILE + '.status', JSON.stringify({status, exitCode, manifestSha256: manifestHash}) + '\n', {mode: 0o600});
NODE
assembly_exit=$?
set -e
chmod 600 "$manifest_file" "$result_file" "$gate_evidence_dir/logs/manifest-assembly.stdout.log" "$gate_evidence_dir/logs/manifest-assembly.stderr.log" 2>/dev/null || true
if [[ "$assembly_exit" -ne 0 || ! -s "$manifest_file" || ! -s "$result_file" ]]; then
  cat "$gate_evidence_dir/logs/manifest-assembly.stderr.log" >&2 || true
  printf '{"schemaVersion":"i18n.verification-evidence.v1","kind":"traceability-check","suite":"traceability-check","status":"failed","exitCode":1,"blockers":[{"code":"manifest-assembly-failed","message":"could not assemble retained traceability evidence"}]}\n' > "$manifest_file"
  printf '{"schemaVersion":"i18n.traceability-result.v1","status":"failed","evidenceManifestPath":"%s","blockers":[{"code":"manifest-assembly-failed","message":"could not assemble retained traceability evidence"}]}\n' "$manifest_file" > "$result_file"
  chmod 600 "$manifest_file" "$result_file"
  gate_finish failed manifest_assembly_failed "could not assemble retained traceability evidence; raw validator and analysis logs are retained in $gate_evidence_dir" 1 "$result_file" "" ""
fi

status="$(node -e 'const r=require(process.argv[1]); process.stdout.write(r.status)' "$result_file")"
exit_code="$(node -e 'const r=require(process.argv[1]); process.stdout.write(r.status === "passed" ? "0" : (r.validatorExitCode === 3 ? "3" : "1"))' "$result_file")"
if [[ "$status" == passed ]]; then
  message="traceability static checks passed; retained evidence manifest is bound in the result"
  code=""
else
  message="traceability checks did not pass; see retained manifest and blocker list in $manifest_file"
  code="traceability_failed"
fi
requirements="$(node -e 'const fs=require("fs"); const a=JSON.parse(fs.readFileSync(process.argv[1],"utf8")); const c=JSON.parse(fs.readFileSync(process.argv[2],"utf8")); const known=new Set(Array.isArray(c.requirements)?c.requirements:[]); const ids=[...new Set(a.specification&&Array.isArray(a.specification.requirementIds)?a.specification.requirementIds:[])].filter((id)=>known.has(id)); process.stdout.write(ids.length===78?ids.join(","):"")' "$analysis_file" "$catalog_file" 2>/dev/null || true)"
# A failed result may use acceptanceStatus=blocked; passed results use the
# explicit passing metadata required by the common summary policy.
if [[ "$status" == passed ]]; then
  node -e 'const fs=require("fs"); const p=process.argv[1]; const r=JSON.parse(fs.readFileSync(p)); r.acceptance_status="passed"; r.acceptance_eligible=true; delete r.acceptanceStatus; fs.writeFileSync(p,JSON.stringify(r,null,2)+"\n",{mode:0o600});' "$result_file"
  chmod 600 "$result_file"
fi

gate_finish "$status" "$code" "$message" "$exit_code" "$result_file" "" "$requirements"
