#!/usr/bin/env node
'use strict';

// Fail-closed aggregation for Phase 0.  Envelopes and backend flags are
// claims to check, not proof.  Only run-bound, identity-validated records with
// independent execution/identity artifacts can contribute to a passed gate.
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');

const SUITE_SPECS = [
  {name: 'fast-tests', kind: 'direct', selector: 'fast-tests', className: 'direct', execution: 'direct', command: ['make', 'test'], interfacePath: 'make test', directPolicy: 'command-output-v1', outputPattern: '(?:ok|PASS|passed)', allowEmptyOutput: false, forbiddenPattern: '(?:^|\\n)FAIL|suite_not_implemented'},
  {name: 'lint', kind: 'direct', selector: 'lint', className: 'direct', execution: 'direct', command: ['make', 'lint'], interfacePath: 'make lint', directPolicy: 'command-output-v1', outputPattern: '', allowEmptyOutput: true, forbiddenPattern: 'command not found|tool is missing'},
  {name: 'license', kind: 'direct', selector: 'license', className: 'direct', execution: 'direct', command: ['make', 'license'], interfacePath: 'make license', directPolicy: 'command-output-v1', outputPattern: '', allowEmptyOutput: true, forbiddenPattern: 'command not found|tool is missing|disallowed'},
  {name: 'adr-section14', kind: 'direct', selector: 'adr-section14', className: 'direct', execution: 'direct', command: ['adr_section14_probe'], interfacePath: 'ADR section-14 reviewed evidence', directPolicy: 'command-output-v1', outputPattern: '"status"\\s*:\\s*"passed"', allowEmptyOutput: false, forbiddenPattern: 'not_evaluated|not_implemented'},
  {name: 'conformance-harness', kind: 'conformance', selector: 'harness_smoke', className: 'conformance', execution: 'script', scriptPath: 'scripts/conformance/harness_smoke.sh', command: [], interfacePath: 'scripts/conformance/harness_smoke.sh'},
  {name: 'benchmark-dataset', kind: 'benchmark', selector: 'dataset_validation', className: 'benchmark-dataset', execution: 'script', scriptPath: 'scripts/benchmark/dataset_validation.sh', command: [], interfacePath: 'scripts/benchmark/dataset_validation.sh'},
  {name: 'benchmark-smoke', kind: 'benchmark', selector: 'benchmark_smoke', className: 'benchmark-storage', execution: 'script', scriptPath: 'scripts/benchmark/benchmark_smoke.sh', command: [], interfacePath: 'scripts/benchmark/benchmark_smoke.sh'},
  {name: 'benchmark-runner-composition', kind: 'benchmark', selector: 'runner_composition', className: 'benchmark-composition', execution: 'script', scriptPath: 'scripts/benchmark/runner_composition.sh', command: [], interfacePath: 'scripts/benchmark/runner_composition.sh'},
  {name: 'contract', kind: 'direct', selector: 'contract', className: 'direct', execution: 'direct', command: ['bash', 'docs/contract/tests/run.sh'], interfacePath: 'docs/contract/tests/run.sh', directPolicy: 'command-output-v1', outputPattern: '(?:PASS|ok)', allowEmptyOutput: false, forbiddenPattern: '(?:^|\\n)not ok|suite_not_implemented'},
  {name: 'spectral', kind: 'direct', selector: 'spectral', className: 'direct', execution: 'direct', command: ['bash', 'scripts/phase-gate/spectral-check.sh'], interfacePath: 'scripts/phase-gate/spectral-check.sh', directPolicy: 'command-output-v1', outputPattern: '\\[\\]', allowEmptyOutput: false, forbiddenPattern: '"severity"|parser|invalid-ref'},
  {name: 'architecture', kind: 'direct', selector: 'architecture', className: 'direct', execution: 'direct', command: ['make', 'test-architecture'], interfacePath: 'make test-architecture', directPolicy: 'command-output-v1', outputPattern: '(?:ok\\s+github.com/sempeters/i18n/tests/architecture|PASS)', allowEmptyOutput: false, forbiddenPattern: 'architecture tests are not present|no architecture pass is claimed'},
  {name: 'release-matrix', kind: 'direct', selector: 'release-matrix', className: 'direct', execution: 'direct', command: ['bash', 'scripts/phase-gate/release-matrix-check.sh'], interfacePath: 'scripts/phase-gate/release-matrix-check.sh', directPolicy: 'command-output-v1', outputPattern: 'release matrix: valid', allowEmptyOutput: false, forbiddenPattern: 'error:|unsupported|invalid release matrix'},
  {name: 'e2e-entry-smoke', kind: 'e2e', selector: 'entry_smoke', className: 'workflow', execution: 'script', scriptPath: 'scripts/e2e/entry_smoke.sh', command: [], interfacePath: 'scripts/e2e/entry_smoke.sh'},
  {name: 'security-entry-smoke', kind: 'security', selector: 'entry_smoke', className: 'workflow', execution: 'script', scriptPath: 'scripts/security/entry_smoke.sh', command: [], interfacePath: 'scripts/security/entry_smoke.sh'},
  {name: 'restore-sqlite', kind: 'restore-drill', selector: 'sqlite', className: 'restore', execution: 'script', scriptPath: 'scripts/restore-drill/sqlite.sh', command: [], interfacePath: 'scripts/restore-drill/sqlite.sh'},
  {name: 'restore-postgres', kind: 'restore-drill', selector: 'postgres', className: 'restore', execution: 'script', scriptPath: 'scripts/restore-drill/postgres.sh', command: [], interfacePath: 'scripts/restore-drill/postgres.sh'},
  {name: 'traceability', kind: 'traceability-check', selector: 'traceability-check', className: 'traceability', execution: 'script', scriptPath: 'scripts/traceability-check.sh', command: [], interfacePath: 'scripts/traceability-check.sh'},
];
const SPEC_BY_NAME = new Map(SUITE_SPECS.map((spec) => [spec.name, spec]));

function issue(state, code, message, details = {}) {
  return {state, code, message, ...details};
}
function failed(code, message, details = {}) { return issue('failed', code, message, details); }
function notEvaluated(code, message, details = {}) { return issue('not_evaluated', code, message, details); }
function notImplemented(code, message, details = {}) { return issue('not_implemented', code, message, details); }
function object(value) { return value !== null && typeof value === 'object' && !Array.isArray(value); }
function meaningful(value) {
  if (value === null || value === undefined || value === false || value === 0) return false;
  if (typeof value === 'string') return value.trim().length > 0;
  if (Array.isArray(value)) return value.length > 0;
  if (object(value)) return Object.keys(value).length > 0;
  return true;
}
function hashFile(file) { return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex'); }
function readJSON(file) { return JSON.parse(fs.readFileSync(file, 'utf8')); }
function writeJSON(file, value) { fs.writeFileSync(file, JSON.stringify(value, null, 2) + '\n', {mode: 0o600}); }
function hashText(value) { return crypto.createHash('sha256').update(value).digest('hex'); }
function normalizeHash(value) { return String(value || '').replace(/^sha256:/, '').toLowerCase(); }
function validHash(value) { return /^[0-9a-f]{64}$/.test(normalizeHash(value)); }
function canonical(value) {
  if (Array.isArray(value)) return value.map(canonical);
  if (object(value)) return Object.fromEntries(Object.keys(value).sort().map((key) => [key, canonical(value[key])]));
  return value;
}
function sameJSON(left, right) { return JSON.stringify(canonical(left)) === JSON.stringify(canonical(right)); }
function fileEvidence(file, role = 'artifact') {
  const absolute = path.resolve(file);
  const stat = fs.lstatSync(absolute);
  if (stat.isSymbolicLink() || !stat.isFile()) throw new Error(`${absolute} is not a regular non-symlink file`);
  const data = fs.readFileSync(absolute);
  if (stat.size !== data.length) throw new Error(`${absolute} changed while being hashed`);
  return {path: absolute, role, bytes: data.length, sha256: hashText(data), text: data.toString('utf8')};
}
function syntheticIdentity(value, key = '') {
  if (value === null || value === undefined) return false;
  if (key === 'synthetic' && value === true) return true;
  if (key === 'real_backend' && value === false) return true;
  if (typeof value === 'string') return /synthetic-|not-a-backend-benchmark|in-process-not-reference|constructed\s+valid\s+reference\s+adapter\s+fixture/i.test(value);
  if (Array.isArray(value)) return value.some((child) => syntheticIdentity(child));
  if (object(value)) return Object.entries(value).some(([childKey, child]) => syntheticIdentity(child, childKey));
  return false;
}
function mechanicsOnly(value) {
  if (!object(value)) return false;
  const scope = String(value.acceptance_scope || value.acceptanceScope || '').toLowerCase();
  const status = String(value.acceptance_status || value.acceptanceStatus || '').toLowerCase();
  return scope.includes('mechanics') || status.startsWith('mechanics_') || value.mechanics_only === true;
}
function forbiddenProvenance(value) {
  if (typeof value === 'string') return /constructed\s+(?:valid\s+)?(?:reference\s+)?(?:adapter\s+)?fixture|not\s+a\s+new\s+(?:benchmark\s+)?execution|in-process-not-reference|synthetic-smoke-double/i.test(value);
  if (Array.isArray(value)) return value.some(forbiddenProvenance);
  if (object(value)) return Object.values(value).some(forbiddenProvenance);
  return false;
}

function derivePhaseTaskIds(planText, phase = 0) {
  const ids = [];
  const pattern = new RegExp(`^- \\[([ xX])\\] \\*\\*(P${Number(phase)}-\\d+)\\s+(?:—|–|-)`, 'gm');
  for (const match of planText.matchAll(pattern)) ids.push(match[2]);
  return ids;
}

function taskRegistry(planPath, phase, runId) {
  const text = fs.readFileSync(planPath, 'utf8');
  const taskIds = derivePhaseTaskIds(text, phase);
  return {schemaVersion: 'i18n.phase-task-registry.v1', phase: Number(phase), runId,
    planPath: path.resolve(planPath), planSha256: hashText(text), taskIds, createdAt: new Date().toISOString()};
}

function validateTaskRegistry(registry, planPath, meta, runId) {
  const issues = [];
  if (!object(registry) || Number(registry.phase) !== 0 || registry.runId !== runId) issues.push(failed('phase-task-registry-identity', 'phase task registry is not bound to phase 0 and the fresh run'));
  if (!object(registry) || !Array.isArray(registry.taskIds) || registry.taskIds.length !== 8 || new Set(registry.taskIds).size !== 8 || registry.taskIds.some((id) => !/^P0-\d+$/.test(id))) {
    issues.push(failed('phase-task-registry-count', 'plan must supply exactly eight unique Phase 0 task IDs'));
  }
  if (!object(registry) || registry.planSha256 !== hashFile(planPath)) issues.push(failed('phase-task-registry-plan-hash', 'phase task registry does not match the current plan bytes'));
  if (!object(meta) || !sameJSON(meta.taskIds, registry && registry.taskIds) || meta.planSha256 !== (registry && registry.planSha256)) issues.push(failed('phase-task-registry-meta-mismatch', 'inspection metadata and plan task registry disagree'));
  return issues;
}

function validateInspection(inspection, inspectionPath, meta, runId, inspectionExit, expectedTaskIds, registryIssues = []) {
  const issues = [...registryIssues];
  if (Number(inspectionExit) !== 0) issues.push(failed('inspection-exit-nonzero', `inspection exited ${inspectionExit}; zero is required`));
  if (!runId || !object(meta) || meta.runId !== runId) issues.push(failed('inspection-run-identity-mismatch', 'inspection is not bound to the fresh gate run identity'));
  if (!object(meta) || meta.inspectionSha256 !== hashFile(inspectionPath)) issues.push(failed('inspection-hash-mismatch', 'inspection metadata does not match the retained inspection bytes'));
  if (!object(meta) || Number(meta.exitCode) !== Number(inspectionExit)) issues.push(failed('inspection-exit-metadata-mismatch', 'inspection exit code and metadata disagree'));
  if (!object(inspection) || inspection.ok !== true) issues.push(failed('inspection-not-ok', 'inspection.ok must be true for an eligible gate'));
  if (!object(inspection) || Number(inspection.phase) !== 0) issues.push(failed('inspection-wrong-phase', 'inspection phase must be 0'));
  if (object(inspection) && Array.isArray(inspection.blockers) && inspection.blockers.length !== 0) issues.push(failed('inspection-blockers-present', 'inspection contains unresolved blockers'));
  const tasks = object(inspection) && Array.isArray(inspection.tasks) ? inspection.tasks : [];
  const expected = Array.isArray(expectedTaskIds) ? expectedTaskIds : [];
  if (expected.length !== 8 || new Set(expected).size !== expected.length) issues.push(failed('inspection-task-registry-missing', 'a plan-derived set of exactly eight unique task IDs is required'));
  if (object(meta) && !sameJSON(meta.taskIds, expected)) issues.push(failed('inspection-task-metadata-mismatch', 'inspection metadata task IDs do not match the plan registry'));
  if (tasks.length !== expected.length) issues.push(failed('inspection-task-count', `inspection has ${tasks.length} P0 tasks, want ${expected.length}`));
  const ids = tasks.map((task) => task && task.task);
  for (const id of expected) {
    const matches = tasks.filter((task) => task && task.task === id);
    if (matches.length !== 1) {
      issues.push(failed('inspection-task-identity', `inspection must contain exactly one ${id}`));
      continue;
    }
    const task = matches[0];
    if (task.present !== true || task.checked !== true || task.evidencePresent !== true) {
      issues.push(failed('inspection-task-not-checked', `${id} is not checked with evidence present`, {task: id}));
    }
  }
  if (new Set(ids).size !== ids.length) issues.push(failed('inspection-duplicate-task', 'inspection contains duplicate task identities'));
  return {ok: issues.length === 0, issues, checkedTaskIds: expected.filter((id) => ids.includes(id))};
}

function validateRecordIdentity(record, spec, envelope, validatedEnvelope, meta, runId) {
  const issues = [];
  if (!object(record) || record.name !== spec.name) issues.push(failed('wrong-record-name', `record.name must be ${spec.name}`));
  if (!object(record) || record.kind !== spec.kind || record.selector !== spec.selector) issues.push(failed('wrong-record-identity', `${spec.name}: record kind/selector does not match ${spec.kind}/${spec.selector}`));
  if (!object(record) || record.runId !== runId) issues.push(failed('wrong-record-run', `${spec.name}: record is not bound to the fresh run`));
  if (!object(meta) || meta.runId !== runId || meta.name !== spec.name || meta.kind !== spec.kind || meta.selector !== spec.selector) {
    issues.push(failed('wrong-validation-identity', `${spec.name}: validation metadata identity/run mismatch`));
  }
  if (!object(record) || Number(record.validationExit) !== 0 || !object(meta) || Number(meta.validationExit) !== 0) {
    issues.push(failed('summary-not-validated', `${spec.name}: existing validated summary and validationExit=0 are required`));
  }
  if (!object(envelope) || envelope.schemaVersion !== 'i18n.verification-result.v1' || envelope.kind !== spec.kind || envelope.suite !== spec.selector) {
    issues.push(failed('wrong-envelope-identity', `${spec.name}: source envelope kind/suite/schema identity mismatch`));
  }
  if (!sameJSON(envelope, validatedEnvelope)) issues.push(failed('validated-summary-mismatch', `${spec.name}: validated summary differs from the raw source envelope`));
  if (object(meta) && object(record)) {
    if (meta.summaryPath !== record.summaryPath || meta.validatedSummaryPath !== record.validatedSummaryPath) issues.push(failed('validation-path-mismatch', `${spec.name}: validation metadata paths do not match the record`));
    try {
      if (meta.summarySha256 !== hashFile(record.summaryPath)) issues.push(failed('summary-hash-mismatch', `${spec.name}: raw summary hash mismatch`));
      if (meta.validatedSummarySha256 !== hashFile(record.validatedSummaryPath)) issues.push(failed('validated-summary-hash-mismatch', `${spec.name}: validated summary hash mismatch`));
    } catch (error) {
      issues.push(failed('summary-evidence-missing', `${spec.name}: ${error.message}`));
    }
  }
  if (object(record) && object(envelope)) {
    if (Number(record.exitCode) === 0 && envelope.status !== 'passed') issues.push(failed('zero-exit-not-passed', `${spec.name}: zero exit has non-passed status ${envelope.status}`));
    if (Number(record.exitCode) !== 0 && envelope.status === 'passed') issues.push(failed('nonzero-exit-passed', `${spec.name}: nonzero exit has passed status`));
  }
  return issues;
}

function artifactEntries(result, envelopeResult, backend) {
  const entries = [];
  const add = (value) => {
    if (Array.isArray(value)) for (const child of value) if (object(child)) entries.push(child);
    else if (object(value)) entries.push(value);
  };
  if (object(result)) {
    for (const key of ['artifacts', 'raw_artifacts', 'rawArtifacts', 'evidence_artifacts', 'evidenceArtifacts']) add(result[key]);
    add(result.artifact);
    if (object(result.identity)) for (const key of ['artifacts', 'raw_artifacts']) add(result.identity[key]);
  }
  if (object(envelopeResult) && Array.isArray(envelopeResult.artifacts)) {
    for (const entry of envelopeResult.artifacts) {
      if (!object(entry)) continue;
      if (entry.backend === backend || (typeof entry.path === 'string' && path.basename(entry.path).startsWith(`${backend}-`))) entries.push(entry);
    }
  }
  return entries;
}

function verifyArtifact(entry, record, backend, used) {
  const issues = [];
  if (!object(entry) || typeof (entry.resolved_path || entry.resolvedPath || entry.path) !== 'string') {
    return {issues: [failed('invalid-raw-artifact', 'raw artifact must be an object with a path')]};
  }
  const declaredPath = entry.resolved_path || entry.resolvedPath || entry.path;
  const candidates = path.isAbsolute(declaredPath) ? [declaredPath] : [record.evidenceDir, record.summaryPath ? path.dirname(record.summaryPath) : '', record.rootDir].filter(Boolean).map((base) => path.resolve(base, declaredPath));
  const existing = candidates.find((candidate) => fs.existsSync(candidate));
  if (!existing) return {issues: [failed('raw-artifact-missing', `raw artifact is missing: ${declaredPath}`, {backend})]};
  let evidence;
  try { evidence = fileEvidence(existing, String(entry.role || 'raw')); } catch (error) { return {issues: [failed('raw-artifact-invalid', error.message, {backend})]}; }
  if (!validHash(entry.sha256 || entry.sha256Hex || entry.hash)) issues.push(failed('raw-artifact-hash-required', `raw artifact lacks a SHA-256: ${existing}`, {backend}));
  else if (normalizeHash(entry.sha256 || entry.sha256Hex || entry.hash) !== evidence.sha256) issues.push(failed('raw-artifact-hash-mismatch', `raw artifact hash mismatch: ${existing}`, {backend}));
  if (!Number.isInteger(entry.bytes) || entry.bytes <= 0) issues.push(failed('raw-artifact-bytes-required', `raw artifact lacks a positive byte count: ${existing}`, {backend}));
  else if (entry.bytes !== evidence.bytes) issues.push(failed('raw-artifact-size-mismatch', `raw artifact byte count mismatch: ${existing}`, {backend}));
  if (backend && entry.backend && entry.backend !== backend) issues.push(failed('raw-artifact-backend-mismatch', `raw artifact backend ${entry.backend} does not match ${backend}`, {backend}));
  const pathOwner = used.paths.get(evidence.path);
  const hashOwner = used.hashes.get(evidence.sha256);
  if (pathOwner || hashOwner) issues.push(failed('duplicate-backend-artifact', `raw artifact is duplicated or reused across backend legs: ${existing}`, {backend, previousBackend: pathOwner || hashOwner}));
  used.paths.set(evidence.path, backend);
  used.hashes.set(evidence.sha256, backend);
  return {issues, evidence: {...evidence, declaredPath, backend}};
}

function artifactObjects(text) {
  const values = [];
  try {
    const parsed = JSON.parse(text);
    values.push(parsed);
  } catch (_) {
    for (const line of text.split(/\r?\n/)) {
      if (!line.trim()) continue;
      try { values.push(JSON.parse(line)); } catch (_) { /* text evidence is checked separately */ }
    }
  }
  const objects = [];
  const visit = (value) => {
    if (Array.isArray(value)) for (const child of value) visit(child);
    else if (object(value)) {
      objects.push(value);
      for (const child of Object.values(value)) if (object(child) || Array.isArray(child)) visit(child);
    }
  };
  for (const value of values) visit(value);
  return objects;
}
function backendText(text, backend) {
  return backend === 'sqlite' ? /\bsqlite\b/i.test(text) : /\bpostgres(?:ql)?\b/i.test(text);
}
function executionProof(evidence, backend) {
  const text = evidence.text;
  if (!backendText(text, backend)) return false;
  const objects = artifactObjects(text);
  for (const value of objects) {
    if (value.backend && value.backend !== backend) continue;
    if (value.Action === 'pass' && typeof value.Test === 'string' && value.Test.includes(backend)) return true;
    if (value.ok === true && (value.operation || value.sequence !== undefined || value.duration_ns !== undefined || value.items !== undefined)) return true;
    if (value.status === 'passed' && (value.operation || value.name || value.suite || value.execution)) return true;
  }
  return /(?:Action["']?\s*[:=]\s*["']pass|\"ok\"\s*:\s*true|\bPASS\b|\bpassed\b)/i.test(text) && /(?:operation|TestConformanceSuite|sequence|duration|execution)/i.test(text);
}
function identityProof(evidence, backend, legResult) {
  const text = evidence.text;
  if (!backendText(text, backend)) return false;
  const query = backend === 'sqlite' ? /sqlite_version\s*\(\s*\)/i : /SHOW\s+server_version/i;
  if (!query.test(text)) return false;
  const identity = object(legResult.identity) ? legResult.identity : {};
  const version = legResult.version || legResult.server_version || identity.version || identity.server_version;
  if (typeof version !== 'string' || !version.trim() || !text.includes(version)) return false;
  return legResult.identity_verified === true || identity.verified === true || identity.identity_verified === true;
}

function validateConformanceEvents(events, backend) {
  const issues = [];
  if (!Array.isArray(events) || events.length === 0) return [failed('conformance-events-missing', `${backend}: raw root/backend/case execution events are required`)];
  if (events.some((event) => !object(event) || Object.keys(event).length === 0)) issues.push(failed('conformance-events-empty', `${backend}: empty execution event objects are not evidence`));
  const root = 'TestConformanceSuite';
  const prefix = `${root}/${backend}`;
  const has = (action, test, prefixMatch = false) => events.some((event) => object(event) && event.Action === action && typeof event.Test === 'string' && (prefixMatch ? event.Test.startsWith(test) && event.Test.length > test.length : event.Test === test));
  for (const [label, test, prefixMatch] of [['root', root, false], ['backend', prefix, false], ['case', `${prefix}/`, true]]) {
    if (!has('run', test, prefixMatch) || !has('pass', test, prefixMatch)) issues.push(failed('conformance-event-level-missing', `${backend}: missing ${label} run/pass execution events`));
  }
  if (events.some((event) => object(event) && (event.Action === 'fail' || event.Action === 'skip'))) issues.push(failed('conformance-event-not-passed', `${backend}: failed or skipped execution events are not passing evidence`));
  return issues;
}

function validateBackendLeg(leg, envelope, record, used) {
  const issues = [];
  const backend = leg && leg.backend;
  if (backend !== 'sqlite' && backend !== 'postgres') return {issues: [failed('invalid-backend-identity', `unsupported backend ${backend}`)], execution: [], identity: []};
  if (!leg || leg.status !== 'passed' || !object(leg.result) || !meaningful(leg.result)) return {issues: [failed('backend-leg-not-passed', `${backend}: a meaningful passed leg is required`)], execution: [], identity: []};
  const result = leg.result;
  if (syntheticIdentity(result)) issues.push(failed('synthetic-backend-attestation', `${backend}: synthetic or non-real identity metadata is forbidden`));
  if (result.real_backend !== true) issues.push(failed('real-backend-flag-missing', `${backend}: real_backend=true is required in addition to independent proof`));
  if (result.identity_verified !== true && !(object(result.identity) && (result.identity.verified === true || result.identity.identity_verified === true))) {
    issues.push(failed('backend-identity-not-verified', `${backend}: independently verified backend identity is required`));
  }
  const version = result.version || result.server_version || (object(result.identity) && (result.identity.version || result.identity.server_version));
  if (typeof version !== 'string' || !version.trim()) issues.push(failed('backend-version-missing', `${backend}: backend server version is required`));
  const entries = artifactEntries(result, envelope.result, backend);
  if (entries.length === 0) issues.push(failed('raw-artifacts-missing', `${backend}: raw hashed execution and identity artifacts are required`));
  const verified = [];
  for (const entry of entries) {
    const resultArtifact = verifyArtifact(entry, record, backend, used);
    issues.push(...resultArtifact.issues);
    if (resultArtifact.evidence) verified.push(resultArtifact.evidence);
  }
  const execution = verified.filter((evidence) => executionProof(evidence, backend));
  const identity = verified.filter((evidence) => identityProof(evidence, backend, result));
  if (execution.length === 0) issues.push(failed('backend-execution-proof-missing', `${backend}: backend-specific raw execution evidence is required`));
  if (identity.length === 0) issues.push(failed('backend-identity-proof-missing', `${backend}: hashed sqlite_version() or SHOW server_version identity evidence is required`));
  if (envelope.kind === 'conformance') issues.push(...validateConformanceEvents(result.events, backend));
  else if (result.events !== undefined) {
    if (!Array.isArray(result.events) || result.events.length === 0 || result.events.some((event) => !object(event) || Object.keys(event).length === 0)) {
      issues.push(failed('backend-events-empty', `${backend}: execution events must be nonempty objects`));
    }
  }
  return {issues, execution, identity, version, backend};
}

function validateDualLegs(envelope, record, used) {
  const issues = [];
  const legs = Array.isArray(envelope.backends) ? envelope.backends : [];
  if (legs.length !== 2 || !legs.some((leg) => leg && leg.backend === 'sqlite') || !legs.some((leg) => leg && leg.backend === 'postgres')) {
    issues.push(failed('exact-dual-backends-required', `${record.name}: exactly one sqlite and one postgres leg are required`));
  }
  const verified = {};
  for (const backend of ['sqlite', 'postgres']) {
    const matches = legs.filter((leg) => leg && leg.backend === backend);
    if (matches.length !== 1) {
      if (matches.length > 1) issues.push(failed('duplicate-backend-leg', `${record.name}: duplicate ${backend} legs`));
      continue;
    }
    const result = validateBackendLeg(matches[0], envelope, record, used);
    issues.push(...result.issues);
    verified[backend] = result;
  }
  return {issues, verified};
}

function validateRunnerComposition(envelope, record, used) {
  const result = envelope.result;
  const issues = [];
  if (!object(result) || mechanicsOnly(result) || forbiddenProvenance(result)) {
    return [notEvaluated('p0-006-runner-composition-not-evaluated', `${record.name}: sustained, cold-export, memory, and large-operation runner composition has not been evaluated; storage mechanics alone are insufficient`)];
  }
  const composition = result.composition || result.runner_composition || result.runnerComposition || result.runners;
  if (!object(composition)) return [notEvaluated('p0-006-runner-composition-not-evaluated', `${record.name}: no composed sustained/cold-export/memory/large-operation evidence was supplied`)];
  const required = {
    sustained: ['sustained', 'sustained_load', 'sustainedLoad'],
    cold_export: ['cold_export', 'coldExport', 'cold'],
    memory: ['memory', 'memory_pressure', 'memoryPressure'],
    large_operation: ['large_operation', 'largeOperation', 'large_operations', 'largeOperations'],
  };
  for (const [label, keys] of Object.entries(required)) {
    const component = keys.map((key) => composition[key]).find(object);
    const componentStatus = component ? String(component.status || component.acceptance_status || '').toLowerCase() : '';
    const componentPassed = component && (['passed', 'valid', 'measured'].includes(componentStatus) || (!componentStatus && (component.valid === true || component.passed === true)));
    if (!componentPassed || syntheticIdentity(component) || mechanicsOnly(component) || forbiddenProvenance(component)) {
      issues.push(notEvaluated('p0-006-runner-component-not-evaluated', `${record.name}: ${label} runner evidence is missing, synthetic, or not passing`, {component: label}));
      continue;
    }
    const entries = artifactEntries(component, null, null);
    if (entries.length === 0) {
      issues.push(notEvaluated('p0-006-runner-artifacts-not-evaluated', `${record.name}: ${label} has no raw hashed runner artifacts`, {component: label}));
      continue;
    }
    for (const entry of entries) {
      const verified = verifyArtifact(entry, record, null, used);
      issues.push(...verified.issues);
      if (verified.evidence && !new RegExp(label.replace('_', '[-_]'), 'i').test(verified.evidence.text)) {
        issues.push(failed('runner-artifact-identity-mismatch', `${record.name}: ${label} artifact does not identify ${label}`, {component: label}));
      }
    }
  }
  if (result.performance_status !== 'measured' && result.performance_targets_measured !== true) issues.push(notEvaluated('performance-not-measured', `${record.name}: composed runner performance is not measured`));
  if (result.acceptance_eligible !== true || result.observed_run !== true) issues.push(notEvaluated('composition-observation-not-evaluated', `${record.name}: explicit observed-run and acceptance-eligible composition evidence is required`));
  return issues;
}

function validateProductReadView(envelope, record, used) {
  const result = envelope.result;
  const issues = [];
  if (!object(result) || forbiddenProvenance(result) || syntheticIdentity(result)) return [failed('product-read-view-provenance-invalid', `${record.name}: constructed, synthetic, or self-attested product evidence is forbidden`)];
  const readView = result.sustained_read_view || result.sustainedReadView || result.read_view || result.readView;
  if (result.acceptance_eligible !== true) issues.push(notEvaluated('dataset-acceptance-not-eligible', `${record.name}: explicit acceptance-eligible dataset evidence is required`));
  if (result.performance_status !== 'measured') issues.push(notEvaluated('dataset-performance-not-measured', `${record.name}: measured dataset performance evidence is required`));
  if (result.reference_evidence !== true) issues.push(notEvaluated('dataset-reference-not-evaluated', `${record.name}: explicit reference evidence is required`));
  if (result.product_schema_status !== 'confirmed' && result.productSchemaStatus !== 'confirmed') issues.push(notEvaluated('product-schema-not-evaluated', `${record.name}: confirmed product CJSON schema evidence is required`));
  if (!object(readView)) {
    issues.push(notEvaluated('product-read-view-not-evaluated', `${record.name}: actual product read-view evidence is missing`));
    return issues;
  }
  const product = readView.product_cjsonv1 || readView.productCJSONv1 || {};
  if (readView.product_api_schema_confirmed !== true && readView.product_canonical_confirmed !== true) issues.push(notEvaluated('product-read-view-not-confirmed', `${record.name}: product canonical read-view confirmation is missing`));
  if (readView.cjson_v1_compliant !== true || readView.product_canonical_json !== true || (readView.read_view_confirmed !== true && product.read_view_confirmed !== true)) {
    issues.push(notEvaluated('product-cjson-read-view-not-evaluated', `${record.name}: actual CJSONv1/product read-view validation is not confirmed`));
  }
  const streamedResponse = readView.actual_streamed_response === true || readView.streamed_response === true || result.actual_streamed_product_response === true;
  if (!streamedResponse) {
    issues.push(notEvaluated('product-streamed-response-not-evaluated', `${record.name}: independent actual streamed product-response evidence is required`));
  }
  if (result.observed_run !== true && !(object(result.execution) && result.execution.observed === true) && !(object(result.provenance) && result.provenance.observed_run === true)) {
    issues.push(notEvaluated('product-observed-run-not-evaluated', `${record.name}: observed-run provenance is required; constructed fixtures are insufficient`));
  }
  const schemaEntry = result.product_canonical_schema || readView.product_api_schema_evidence || readView.product_canonical_schema_evidence;
  if (object(schemaEntry) && schemaEntry.path) {
    const verified = verifyArtifact(schemaEntry, record, null, used);
    issues.push(...verified.issues);
    if (verified.evidence) {
      try {
        const schema = JSON.parse(verified.evidence.text);
        if (!object(schema) || (!schema.$schema && !schema.properties)) issues.push(failed('product-schema-invalid', `${record.name}: product evidence is not a recognizable JSON Schema`));
      } catch (error) { issues.push(failed('product-schema-invalid', `${record.name}: ${error.message}`)); }
    }
  } else issues.push(notEvaluated('product-schema-artifact-not-evaluated', `${record.name}: hashed product schema artifact is required`));
  return issues;
}

function validateTraceability(envelope, record, used) {
  const issues = [];
  if (Array.isArray(envelope.backends) && envelope.backends.length !== 0) issues.push(failed('traceability-backend-legs-forbidden', 'traceability evidence must not contain database backend legs'));
  const result = envelope.result;
  if (!object(result) || !meaningful(result)) return [failed('traceability-manifest-missing', 'meaningful traceability manifest result is required')];
  const manifestPath = result.evidenceManifestPath || result.manifestPath;
  const manifestHash = result.evidenceManifestSha256 || result.manifestSha256;
  if (!manifestPath || !validHash(manifestHash)) return [failed('traceability-manifest-identity-missing', 'traceability manifest path and SHA-256 are required')];
  const verified = verifyArtifact({path: manifestPath, resolved_path: manifestPath, bytes: fs.existsSync(manifestPath) ? fs.statSync(manifestPath).size : 0, sha256: manifestHash, role: 'traceability-manifest'}, record, null, used);
  issues.push(...verified.issues);
  if (!verified.evidence) return issues;
  let manifest;
  try { manifest = JSON.parse(verified.evidence.text); } catch (error) { return [...issues, failed('traceability-manifest-invalid', error.message)]; }
  if (manifest.kind !== 'traceability-check' || manifest.suite !== 'traceability-check' || manifest.status !== 'passed' || Number(manifest.exitCode) !== 0 || Number(manifest.analysisExitCode) !== 0 || !object(manifest.validator) || Number(manifest.validator.exitCode) !== 0 || Number(manifest.specificationRequirementCount) !== 78) {
    issues.push(failed('traceability-manifest-not-passed', 'retained traceability manifest does not contain a complete static pass'));
  }
  return issues;
}

function validateWorkflow(envelope, record, spec, used) {
  const issues = [];
  const result = envelope.result;
  if (!object(result) || !meaningful(result) || syntheticIdentity(result) || mechanicsOnly(result) || forbiddenProvenance(result)) {
    issues.push(failed('workflow-evidence-invalid', `${record.name}: meaningful non-synthetic observed workflow evidence is required`));
    return issues;
  }
  if (result.execution !== 'ran' && result.observed_run !== true && !(object(result.execution) && result.execution.observed === true)) {
    issues.push(notEvaluated('workflow-not-observed', `${record.name}: observed execution evidence is required`));
  }
  const entries = artifactEntries(result, null, null);
  if (entries.length === 0) issues.push(notEvaluated('workflow-artifacts-missing', `${record.name}: raw hashed workflow output is required`));
  for (const entry of entries) {
    const verified = verifyArtifact(entry, record, null, used);
    issues.push(...verified.issues);
    if (verified.evidence && !verified.evidence.text.includes(spec.selector) && !verified.evidence.text.includes(spec.name)) {
      issues.push(failed('workflow-artifact-identity-mismatch', `${record.name}: workflow artifact does not bind ${spec.selector}/${spec.name}`));
    }
  }
  if (spec.className === 'restore') {
    const legs = Array.isArray(envelope.backends) ? envelope.backends : [];
    if (legs.length !== 1 || !legs[0] || legs[0].backend !== spec.selector) issues.push(failed('restore-backend-identity', `${record.name}: exactly one ${spec.selector} restore leg is required`));
    else issues.push(...validateBackendLeg(legs[0], envelope, record, used).issues);
  }
  return issues;
}

function publicLeg(leg) {
  return {backend: leg && leg.backend, status: leg && leg.status, error: leg && leg.error || null, resultPresent: meaningful(leg && leg.result)};
}
function outputEvidence(record) {
  const result = {};
  for (const key of ['stdoutPath', 'stderrPath', 'summaryPath', 'validatedSummaryPath', 'directEvidencePath', 'validationMetaPath']) {
    const file = record[key];
    result[key] = file || null;
    result[key.replace('Path', 'Sha256')] = null;
    if (file && fs.existsSync(file)) {
      try { result[key.replace('Path', 'Sha256')] = hashFile(file); } catch (_) { /* recorded as missing below */ }
    }
  }
  return result;
}

function validateDirectRecord(record, spec, runId) {
  const issues = [];
  if (!object(record) || record.kind !== 'direct' || record.name !== spec.name || record.selector !== spec.selector || record.runId !== runId) {
    return [failed('wrong-direct-record-identity', `${spec.name}: direct record identity/run mismatch`)];
  }
  if (record.directPolicy !== spec.directPolicy || record.outputPattern !== (spec.outputPattern || '') || Boolean(record.allowEmptyOutput) !== Boolean(spec.allowEmptyOutput) || record.forbiddenPattern !== (spec.forbiddenPattern || '')) {
    issues.push(failed('direct-policy-mismatch', `${spec.name}: record and registry direct-evidence policies differ`));
  }
  let meta;
  let evidence;
  try {
    meta = readJSON(record.validationMetaPath);
    evidence = readJSON(record.directEvidencePath);
  } catch (error) {
    return [...issues, failed('direct-evidence-missing', `${spec.name}: fresh direct-evidence sidecar and metadata are required: ${error.message}`)];
  }
  if (!object(meta) || meta.runId !== runId || meta.name !== spec.name || meta.kind !== 'direct' || meta.selector !== spec.selector || meta.directEvidencePath !== record.directEvidencePath || Number(meta.validationExit) !== -1) {
    issues.push(failed('direct-metadata-mismatch', `${spec.name}: direct validation metadata is not bound to this record and run`));
  }
  if (!object(evidence) || evidence.schemaVersion !== 'i18n.direct-command-evidence.v1' || evidence.fresh !== true || evidence.runId !== runId || evidence.name !== spec.name || evidence.kind !== 'direct' || evidence.selector !== spec.selector || evidence.command !== record.command || Number(evidence.exitCode) !== Number(record.exitCode) || evidence.directPolicy !== record.directPolicy) {
    issues.push(failed('direct-evidence-identity-mismatch', `${spec.name}: direct sidecar identity/command/run mismatch`));
  }
  const outputText = [];
  for (const key of ['stdout', 'stderr']) {
    const pathKey = `${key}Path`;
    const hashKey = `${key}Sha256`;
    const file = record[pathKey];
    if (!file || !fs.existsSync(file)) {
      issues.push(failed('direct-output-missing', `${spec.name}: retained ${key} is missing`));
      continue;
    }
    const actualHash = hashFile(file);
    if (evidence[hashKey] !== actualHash || meta[hashKey] !== actualHash) issues.push(failed('direct-output-hash-mismatch', `${spec.name}: retained ${key} hash does not match its fresh sidecar`));
    outputText.push(fs.readFileSync(file, 'utf8'));
  }
  if (Number(record.exitCode) !== 0 || Number(evidence.exitCode) !== 0) issues.push(failed('direct-command-failed', `${spec.name}: direct command exited ${record.exitCode}`));
  const text = outputText.join('\n');
  if (!spec.allowEmptyOutput && !text.trim()) issues.push(failed('direct-output-empty', `${spec.name}: successful direct evidence requires nonempty output`));
  if (spec.outputPattern) {
    let matches = false;
    try { matches = new RegExp(spec.outputPattern, 'i').test(text); } catch (error) { issues.push(failed('direct-registry-pattern-invalid', `${spec.name}: ${error.message}`)); }
    if (!matches) issues.push(notImplemented('direct-output-not-passing', `${spec.name}: output does not contain the registry-required passing evidence marker`));
  }
  const forbidden = [spec.forbiddenPattern, 'architecture tests are not present|no architecture pass is claimed|suite_not_implemented|command not found'].filter(Boolean);
  for (const pattern of forbidden) {
    try {
      if (new RegExp(pattern, 'i').test(text)) {
        const code = spec.name === 'architecture' ? 'architecture-evidence-not-implemented' : 'direct-output-not-passing';
        issues.push(notImplemented(code, `${spec.name}: output contains an explicit not-implemented or failed marker; exit zero is not acceptance evidence`));
      }
    } catch (error) { issues.push(failed('direct-registry-pattern-invalid', `${spec.name}: ${error.message}`)); }
  }
  return issues;
}

function aggregate(options) {
  const runId = options.runId;
  const inspectionExit = Number(options.inspectionExit);
  const aggregateExit = Number(options.aggregateExit || 0);
  const blockers = [];
  const registryIssues = options.taskRegistry && options.planPath ? validateTaskRegistry(options.taskRegistry, options.planPath, options.inspectionMeta, runId) : [failed('phase-task-registry-missing', 'a fresh plan-derived phase task registry is required')];
  const inspectionCheck = validateInspection(options.inspection, options.inspectionPath, options.inspectionMeta, runId, inspectionExit, options.taskRegistry && options.taskRegistry.taskIds, registryIssues);
  blockers.push(...inspectionCheck.issues);
  if (aggregateExit !== 0) blockers.push(failed('aggregate-exit-nonzero', `aggregation input exit ${aggregateExit} is a failure`));
  const records = [];
  const used = {paths: new Map(), hashes: new Map()};
  let verifiedConformance = null;
  for (const spec of SUITE_SPECS) {
    const recordPath = path.join(options.suiteDir, spec.name, 'suite-record.json');
    if (!fs.existsSync(recordPath)) {
      blockers.push(notImplemented('required-check-not-implemented', `${spec.name}: required evidence interface is missing; expected ${spec.interfacePath}`, {suite: spec.name, interfacePath: spec.interfacePath}));
      continue;
    }
    let record;
    try { record = readJSON(recordPath); } catch (error) {
      blockers.push(failed('invalid-suite-record', `${spec.name}: ${error.message}`, {suite: spec.name}));
      continue;
    }
    const projection = {name: spec.name, kind: record.kind, selector: record.selector, exitCode: record.exitCode, validationExit: record.validationExit, status: 'not_evaluated', error: null, backends: [], ...outputEvidence(record)};
    records.push(projection);
    if (record.runId !== runId) blockers.push(failed('wrong-record-run', `${spec.name}: stale or forged record run identity`, {suite: spec.name}));
    if (record.kind === 'not_implemented') {
      projection.status = 'not_implemented';
      blockers.push(notImplemented(record.errorCode || 'required-check-not-implemented', record.errorMessage || `${spec.name}: required check is not implemented`, {suite: spec.name, interfacePath: spec.interfacePath}));
      continue;
    }
    if (record.kind === 'direct' || spec.className === 'direct') {
      if (record.kind !== 'direct' || spec.className !== 'direct') {
        projection.status = 'failed';
        blockers.push(failed('direct-backend-bypass', `${spec.name}: direct records cannot replace validated backend/workflow evidence`, {suite: spec.name}));
        continue;
      }
      const directIssues = validateDirectRecord(record, spec, runId);
      projection.status = directIssues.length === 0 ? 'passed' : Number(record.exitCode) === 0 ? 'not_evaluated' : 'failed';
      blockers.push(...directIssues.map((item) => ({...item, suite: spec.name})));
      continue;
    }
    if (record.kind !== spec.kind || record.selector !== spec.selector || record.name !== spec.name) {
      blockers.push(failed('wrong-record-identity', `${spec.name}: record name/kind/selector mismatch`, {suite: spec.name}));
      continue;
    }
    let envelope;
    let validatedEnvelope;
    let meta;
    try {
      envelope = readJSON(record.summaryPath);
      validatedEnvelope = readJSON(record.validatedSummaryPath);
      meta = readJSON(record.validationMetaPath);
    } catch (error) {
      blockers.push(failed('summary-evidence-missing', `${spec.name}: raw summary, validated summary, and validation metadata must exist: ${error.message}`, {suite: spec.name}));
      continue;
    }
    projection.status = envelope.status;
    projection.error = envelope.error || null;
    if (Array.isArray(envelope.backends)) projection.backends = envelope.backends.map(publicLeg);
    const identityIssues = validateRecordIdentity(record, spec, envelope, validatedEnvelope, meta, runId);
    blockers.push(...identityIssues.map((item) => ({...item, suite: spec.name})));
    if (identityIssues.length > 0) continue;
    if (Number(record.exitCode) !== 0 || envelope.status !== 'passed') {
      const state = envelope.status === 'not_implemented' ? 'not_implemented' : 'failed';
      blockers.push(issue(state, 'suite-not-passed', `${spec.name}: exit ${record.exitCode}, status ${envelope.status}${envelope.error ? ` (${envelope.error.code}: ${envelope.error.message})` : ''}`, {suite: spec.name}));
      continue;
    }
    if (spec.className === 'conformance') {
      const dual = validateDualLegs(envelope, record, used);
      blockers.push(...dual.issues.map((item) => ({...item, suite: spec.name})));
      verifiedConformance = {record, envelope, dual};
    } else if (spec.className === 'benchmark-dataset') {
      blockers.push(...validateProductReadView(envelope, record, used).map((item) => ({...item, suite: spec.name})));
      const dual = validateDualLegs(envelope, record, used);
      blockers.push(...dual.issues.map((item) => ({...item, suite: spec.name})));
    } else if (spec.className === 'benchmark-storage') {
      // Storage mechanics may be real and useful, but can never satisfy P0-006
      // sustained/cold/memory/large-operation composition by themselves.
      const compositionIssues = validateRunnerComposition(envelope, record, used);
      blockers.push(...compositionIssues.map((item) => ({...item, suite: spec.name})));
      const dual = validateDualLegs(envelope, record, used);
      blockers.push(...dual.issues.map((item) => ({...item, suite: spec.name})));
    } else if (spec.className === 'benchmark-composition') {
      blockers.push(...validateRunnerComposition(envelope, record, used).map((item) => ({...item, suite: spec.name})));
      const dual = validateDualLegs(envelope, record, used);
      blockers.push(...dual.issues.map((item) => ({...item, suite: spec.name})));
    } else if (spec.className === 'traceability') {
      blockers.push(...validateTraceability(envelope, record, used).map((item) => ({...item, suite: spec.name})));
    } else if (spec.className === 'workflow' || spec.className === 'restore') {
      blockers.push(...validateWorkflow(envelope, record, spec, used).map((item) => ({...item, suite: spec.name})));
    } else {
      blockers.push(failed('unsupported-suite-class', `${spec.name}: no validated evidence policy exists for ${spec.className}`, {suite: spec.name}));
    }
  }
  let backends = [];
  if (blockers.length === 0 && verifiedConformance && verifiedConformance.dual.issues.length === 0) {
    for (const backend of ['sqlite', 'postgres']) {
      const verified = verifiedConformance.dual.verified[backend];
      if (!verified || verified.issues.length > 0) {
        blockers.push(failed('real-dual-backend-required', `conformance-harness: independently verified ${backend} evidence is missing`));
        continue;
      }
      const sourceLeg = verifiedConformance.envelope.backends.find((leg) => leg.backend === backend);
      // Do not mint real_backend/execution flags.  Preserve only the verified
      // source identity and hashes of the independent proof artifacts.
      backends.push({backend, status: 'passed', result: {
        source: {name: 'conformance-harness', kind: 'conformance', selector: 'harness_smoke', summaryPath: path.resolve(verifiedConformance.record.summaryPath), summarySha256: hashFile(verifiedConformance.record.summaryPath), legResultSha256: hashText(JSON.stringify(sourceLeg.result))},
        executionArtifacts: verified.execution.map((item) => ({path: item.path, sha256: item.sha256, bytes: item.bytes})),
        identityArtifacts: verified.identity.map((item) => ({path: item.path, sha256: item.sha256, bytes: item.bytes})),
        backendVersion: verified.version,
      }});
    }
  }
  const ok = blockers.length === 0 && backends.length === 2 && inspectionCheck.ok && inspectionExit === 0 && aggregateExit === 0;
  const result = {schemaVersion: 'i18n.phase-gate-aggregation.v1', phase: 0, runId, ok, status: ok ? 'passed' : 'failed', inspectionExit, aggregateExit, inspection: options.inspection, suites: records, blockers, backends};
  return {result, backends: ok ? backends : [], exitCode: ok ? 0 : 1};
}

function discoverEvidenceDir(summaryPath) {
  const parent = path.dirname(summaryPath);
  const sibling = path.join(parent, 'evidence');
  if (fs.existsSync(sibling) && fs.statSync(sibling).isDirectory()) {
    const children = fs.readdirSync(sibling).filter((name) => fs.statSync(path.join(sibling, name)).isDirectory()).sort();
    if (children.length > 0) return path.join(sibling, children[children.length - 1]);
  }
  return parent;
}

function validMechanicsDual(envelope, summaryPath, evidenceDir) {
  const issues = [];
  const legs = Array.isArray(envelope.backends) ? envelope.backends : [];
  if (legs.length !== 2 || !legs.some((leg) => leg && leg.backend === 'sqlite') || !legs.some((leg) => leg && leg.backend === 'postgres')) {
    return [failed('storage-mechanics-dual-missing', 'storage mechanics requires exactly one sqlite and one postgres leg')];
  }
  const used = {paths: new Map(), hashes: new Map()};
  const record = {summaryPath, evidenceDir: evidenceDir || discoverEvidenceDir(summaryPath), rootDir: path.dirname(summaryPath)};
  for (const backend of ['sqlite', 'postgres']) {
    const leg = legs.find((candidate) => candidate && candidate.backend === backend);
    if (!leg || leg.status !== 'passed' || !object(leg.result) || leg.result.real_backend !== true || leg.result.identity_verified !== true || leg.result.synthetic !== false || typeof leg.result.version !== 'string' || !leg.result.version) {
      issues.push(failed('storage-mechanics-identity-missing', `${backend}: real verified mechanics identity is incomplete`));
      continue;
    }
    const entries = artifactEntries(leg.result, envelope.result, backend);
    if (entries.length === 0) issues.push(failed('storage-mechanics-artifacts-missing', `${backend}: mechanics artifacts are missing`));
    let execution = false;
    for (const entry of entries) {
      const verified = verifyArtifact(entry, record, backend, used);
      issues.push(...verified.issues);
      if (verified.evidence && executionProof(verified.evidence, backend)) execution = true;
    }
    if (!execution) issues.push(failed('storage-mechanics-execution-missing', `${backend}: raw mechanics execution evidence is missing`));
  }
  return issues;
}

// Early-path evaluation is deliberately separate from task inspection.  A
// task blocker never turns an unrun benchmark into a failed benchmark.
function evaluatePreflight(config) {
  const blockers = [];
  const artifacts = [];
  const states = {};
  const addArtifact = (file, role) => {
    if (!file) return;
    try { const evidence = fileEvidence(file, role); artifacts.push({path: evidence.path, role, bytes: evidence.bytes, sha256: evidence.sha256}); } catch (error) { blockers.push(failed('preflight-artifact-invalid', `${role}: ${error.message}`)); }
  };
  const storage = config.storage || {};
  const commandMissing = [storage.commandPath, storage.wrapperPath].filter((file) => !file || !fs.existsSync(file));
  if (commandMissing.length > 0) {
    states.storage = 'failed';
    blockers.push(failed('real-storage-smoke-command-wrapper', `real storage command/wrapper is missing: ${commandMissing.join(', ')}`));
  } else if (!storage.summaryPath) {
    states.storage = 'not_evaluated';
    blockers.push(notEvaluated('storage-smoke-evidence-not-evaluated', 'real storage command/wrapper exists, but no retained summary was supplied for evaluation; this is not a failed backend result'));
  } else {
    addArtifact(storage.summaryPath, 'storage-summary');
    try {
      const envelope = readJSON(storage.summaryPath);
      if (envelope.kind !== 'benchmark' || envelope.suite !== 'benchmark_smoke' || !object(envelope.result)) throw new Error('wrong storage summary identity/result');
      if (envelope.status !== 'passed') {
        states.storage = envelope.status === 'not_implemented' ? 'not_implemented' : 'failed';
        blockers.push(issue(states.storage, 'storage-smoke-not-passed', `storage summary exited with status ${envelope.status}${envelope.error ? `: ${envelope.error.code}: ${envelope.error.message}` : ''}`, {evidencePath: storage.summaryPath}));
      } else if (mechanicsOnly(envelope.result) || envelope.result.reference_evidence === false || envelope.result.performance_targets_measured === false) {
        const mechanicsIssues = validMechanicsDual(envelope, storage.summaryPath, storage.evidenceDir);
        if (mechanicsIssues.length > 0) {
          states.storage = 'not_evaluated';
          blockers.push(...mechanicsIssues.map((item) => ({...item, state: 'not_evaluated', code: 'storage-mechanics-proof-not-evaluated', evidencePath: storage.summaryPath})));
        } else {
          states.storage = 'mechanics_passed';
          blockers.push(notEvaluated('storage-acceptance-not-evaluated', 'real storage mechanics passed, but mechanics-only evidence is not P0-006 or performance acceptance', {evidencePath: storage.summaryPath}));
        }
      } else {
        states.storage = 'not_evaluated';
        blockers.push(notEvaluated('storage-composed-acceptance-not-evaluated', 'storage summary requires independent composed acceptance validation', {evidencePath: storage.summaryPath}));
      }
    } catch (error) {
      states.storage = 'failed';
      blockers.push(failed('storage-smoke-evidence-invalid', `cannot evaluate storage summary: ${error.message}`, {evidencePath: storage.summaryPath}));
    }
  }
  const product = config.product || {};
  const canonicalMissing = (product.canonicalPaths || []).filter((file) => !file || !fs.existsSync(file));
  if (canonicalMissing.length > 0) {
    states.productReadView = 'failed';
    blockers.push(failed('product-cjson-read-view-integration', `canonical read-view files are missing: ${canonicalMissing.join(', ')}`));
  } else if (!product.evidencePath) {
    states.productReadView = 'not_evaluated';
    blockers.push(notEvaluated('product-read-view-evidence-not-evaluated', 'canonical read-view files exist, but actual product/streamed read-view acceptance has not been evaluated; file presence is not a pass'));
  } else {
    addArtifact(product.evidencePath, 'product-read-view-evidence');
    try {
      const evidence = readJSON(product.evidencePath);
      const result = evidence.result || evidence;
      if (evidence.status && evidence.status !== 'passed') {
        states.productReadView = evidence.status === 'not_implemented' ? 'not_implemented' : 'failed';
        blockers.push(issue(states.productReadView, 'product-read-view-not-passed', `product read-view evidence status is ${evidence.status}`, {evidencePath: product.evidencePath}));
      } else if (mechanicsOnly(result) || forbiddenProvenance(result) || syntheticIdentity(result)) {
        states.productReadView = 'mechanics_passed';
        blockers.push(notEvaluated('product-read-view-acceptance-not-evaluated', 'canonical mechanics/files do not establish actual streamed product read-view acceptance', {evidencePath: product.evidencePath}));
      } else {
        states.productReadView = 'not_evaluated';
        blockers.push(notEvaluated('product-read-view-acceptance-not-evaluated', 'product read-view evidence requires independent composed validation', {evidencePath: product.evidencePath}));
      }
    } catch (error) {
      states.productReadView = 'failed';
      blockers.push(failed('product-read-view-evidence-invalid', `cannot evaluate product read-view evidence: ${error.message}`, {evidencePath: product.evidencePath}));
    }
  }
  const composition = config.composition || {};
  if (!composition.evidencePath) {
    states.runnerComposition = 'not_evaluated';
    blockers.push(notEvaluated('p0-006-runner-composition-not-evaluated', 'P0-006 sustained, cold-export, memory, and large-operation runner composition has not been evaluated; storage mechanics alone are insufficient'));
  } else {
    addArtifact(composition.evidencePath, 'runner-composition-evidence');
    try {
      const evidence = readJSON(composition.evidencePath);
      const result = evidence.result || evidence;
      if (evidence.status && evidence.status !== 'passed') {
        states.runnerComposition = evidence.status === 'not_implemented' ? 'not_implemented' : 'failed';
        blockers.push(issue(states.runnerComposition, 'runner-composition-not-passed', `runner composition status is ${evidence.status}`, {evidencePath: composition.evidencePath}));
      } else if (mechanicsOnly(result) || forbiddenProvenance(result) || syntheticIdentity(result)) {
        states.runnerComposition = 'mechanics_passed';
        blockers.push(notEvaluated('p0-006-runner-composition-not-evaluated', 'runner mechanics do not establish composed P0-006 acceptance', {evidencePath: composition.evidencePath}));
      } else {
        states.runnerComposition = 'not_evaluated';
        blockers.push(notEvaluated('p0-006-runner-composition-not-evaluated', 'runner composition requires independent sustained/cold/memory/large-operation validation', {evidencePath: composition.evidencePath}));
      }
    } catch (error) {
      states.runnerComposition = 'failed';
      blockers.push(failed('runner-composition-evidence-invalid', `cannot evaluate runner composition: ${error.message}`, {evidencePath: composition.evidencePath}));
    }
  }
  return {schemaVersion: 'i18n.phase-gate-preflight.v1', evaluationCompleted: true, acceptanceEligible: false, states, blockers, artifacts};
}

function finalize(options) {
  const inspection = readJSON(options.inspectionFile);
  const preflight = options.preflightFile && fs.existsSync(options.preflightFile) ? readJSON(options.preflightFile) : {states: {}, blockers: [failed('preflight-missing', 'preflight evaluation is missing')], artifacts: []};
  const aggregate = options.aggregateFile && fs.existsSync(options.aggregateFile) ? readJSON(options.aggregateFile) : null;
  const inspectionExit = Number(options.inspectionExit);
  const preflightExit = Number(options.preflightExit || 0);
  const aggregateExit = options.aggregateExit === undefined || options.aggregateExit === '' ? null : Number(options.aggregateExit);
  const early = !aggregate;
  const inspectionBlockers = [];
  for (const blocker of inspection.blockers || []) inspectionBlockers.push({state: 'failed', ...((typeof blocker === 'string') ? {code: 'task-blocker', message: blocker} : blocker)});
  if (inspectionExit !== 0) inspectionBlockers.push(failed('inspection-exit-nonzero', `inspection exited ${inspectionExit}`));
  const preflightBlockers = (preflight.blockers || []).map((blocker) => ({state: 'not_evaluated', ...blocker}));
  if (preflightExit !== 0) preflightBlockers.push(failed('preflight-exit-nonzero', `preflight exited ${preflightExit}`));
  const aggregateBlockers = aggregate ? [...(aggregate.blockers || [])] : [];
  if (aggregate && (aggregateExit === null || aggregateExit !== 0)) aggregateBlockers.push(failed('aggregate-exit-nonzero', `aggregation exited ${aggregateExit === null ? 'unknown' : aggregateExit}`));
  // Fresh eligible suites supersede early not-evaluated states.  They remain
  // visible as history, but cannot either cause or hide a current failure.
  const blockers = early ? [...inspectionBlockers, ...preflightBlockers] : [...inspectionBlockers, ...aggregateBlockers];
  const ok = !early && inspectionExit === 0 && preflightExit === 0 && aggregateExit === 0 && aggregate.ok === true && inspection.ok === true && blockers.length === 0 && Array.isArray(aggregate.backends) && aggregate.backends.length === 2;
  const hasFailed = blockers.some((blocker) => blocker.state === 'failed');
  const status = ok ? 'passed' : hasFailed ? 'failed' : 'not_implemented';
  const exitCode = ok ? 0 : status === 'not_implemented' ? 3 : 1;
  const suites = aggregate && Array.isArray(aggregate.suites) ? aggregate.suites : [];
  const artifacts = [];
  const addArtifact = (file, role) => {
    if (!file || !fs.existsSync(file)) return;
    try { const evidence = fileEvidence(file, role); artifacts.push({path: evidence.path, role, bytes: evidence.bytes, sha256: evidence.sha256}); } catch (_) { /* missing evidence remains visible in projections */ }
  };
  addArtifact(options.inspectionFile, 'phase-task-inspection');
  addArtifact(options.preflightFile, 'phase-preflight');
  addArtifact(options.preflightConfig, 'phase-preflight-config');
  addArtifact(options.aggregateFile, 'suite-aggregation');
  for (const suite of suites) {
    addArtifact(suite.summaryPath, `suite-${suite.name}-summary`);
    addArtifact(suite.validatedSummaryPath, `suite-${suite.name}-validated-summary`);
    addArtifact(suite.stdoutPath, `suite-${suite.name}-stdout`);
    addArtifact(suite.stderrPath, `suite-${suite.name}-stderr`);
  }
  for (const artifact of preflight.artifacts || []) addArtifact(artifact.path, artifact.role);
  const manifest = {schemaVersion: 'i18n.verification-evidence.v1', kind: 'phase-gate', suite: '0', phase: 0, runId: options.runId, status, exitCode, createdAt: new Date().toISOString(), inspectionExit, preflightExit, aggregateExit, taskInspection: inspection, preflight, aggregation: aggregate, blockers, preflightBlockers: early ? [] : preflightBlockers, artifacts, backendPolicy: ok ? 'only independently verified source evidence is projected; no backend flags are synthesized' : 'no passed backend claim'};
  writeJSON(options.manifestFile, manifest);
  const manifestHash = hashFile(options.manifestFile);
  const result = {schemaVersion: 'i18n.phase-gate-result.v1', phase: 0, runId: options.runId, status, acceptanceStatus: ok ? 'passed' : 'blocked', evaluationState: ok ? 'passed' : hasFailed ? 'failed' : 'not_evaluated', benchmarkEvaluationState: early ? 'not_evaluated' : (ok ? 'passed' : 'failed'), inspectionExit, preflightExit, aggregateExit, tasks: inspection.tasks || [], preflightStates: preflight.states || {}, preflightBlockers: early ? [] : preflightBlockers, suites, blockers, evidenceManifestPath: path.resolve(options.manifestFile), evidenceManifestSha256: manifestHash, manifestPath: path.resolve(options.manifestFile), manifestSha256: manifestHash, realBackends: ok ? aggregate.backends.map((leg) => leg.backend) : []};
  if (ok) { result.acceptance_status = 'passed'; result.acceptance_eligible = true; delete result.acceptanceStatus; }
  writeJSON(options.resultFile, result);
  writeJSON(options.backendsFile, ok ? aggregate.backends : []);
  return {ok, status, exitCode, result, manifest};
}

function main() {
  const mode = process.argv[2] || 'aggregate';
  if (mode === 'registry') {
    if (process.argv[3] === '--tsv') {
      for (const spec of SUITE_SPECS) {
        const fields = [spec.name, spec.kind, spec.selector, spec.className, spec.execution,
          spec.interfacePath, spec.scriptPath || '', (spec.command || []).join(' '),
          spec.directPolicy || '', spec.outputPattern || '', spec.allowEmptyOutput ? '1' : '0', spec.forbiddenPattern || ''];
        console.log(fields.join('\t'));
      }
    } else console.log(JSON.stringify(SUITE_SPECS, null, 2));
    return;
  }
  if (mode === 'task-registry') {
    const registry = taskRegistry(process.env.GATE_PLAN_FILE, 0, process.env.GATE_RUN_ID);
    if (process.env.GATE_TASK_REGISTRY_FILE) writeJSON(process.env.GATE_TASK_REGISTRY_FILE, registry);
    console.log(JSON.stringify(registry, null, 2));
    return;
  }
  if (mode === 'preflight') {
    const result = evaluatePreflight(readJSON(process.env.GATE_PREFLIGHT_CONFIG));
    writeJSON(process.env.GATE_PREFLIGHT_FILE, result);
    console.log(JSON.stringify(result, null, 2));
    process.exitCode = 0;
    return;
  }
  if (mode === 'finalize') {
    const result = finalize({
      inspectionFile: process.env.GATE_INSPECTION_FILE, inspectionExit: process.env.GATE_INSPECTION_EXIT,
      preflightFile: process.env.GATE_PREFLIGHT_FILE, preflightExit: process.env.GATE_PREFLIGHT_EXIT,
      preflightConfig: process.env.GATE_PREFLIGHT_CONFIG,
      aggregateFile: process.env.GATE_AGGREGATE_FILE, aggregateExit: process.env.GATE_AGGREGATE_EXIT,
      manifestFile: process.env.GATE_MANIFEST_FILE, resultFile: process.env.GATE_RESULT_FILE,
      backendsFile: process.env.GATE_BACKENDS_FILE, runId: process.env.GATE_RUN_ID,
    });
    console.log(JSON.stringify({ok: result.ok, status: result.status, exitCode: result.exitCode, blockers: result.result.blockers}, null, 2));
    process.exitCode = result.exitCode;
    return;
  }
  const inspectionPath = process.env.GATE_INSPECTION_FILE;
  const result = aggregate({
    runId: process.env.GATE_RUN_ID,
    inspectionPath,
    inspection: readJSON(inspectionPath),
    inspectionMeta: readJSON(process.env.GATE_INSPECTION_META),
    inspectionExit: process.env.GATE_INSPECTION_EXIT,
    aggregateExit: process.env.GATE_AGGREGATE_EXIT || 0,
    suiteDir: process.env.GATE_SUITE_DIR,
    taskRegistry: readJSON(process.env.GATE_PHASE_TASK_REGISTRY),
    planPath: process.env.GATE_PLAN_FILE,
  });
  writeJSON(process.env.GATE_AGGREGATE_FILE, result.result);
  writeJSON(process.env.GATE_BACKENDS_FILE, result.backends);
  console.log(JSON.stringify(result.result, null, 2));
  process.exitCode = result.exitCode;
}

if (require.main === module) {
  try { main(); } catch (error) {
    const fallback = {schemaVersion: 'i18n.phase-gate-aggregation.v1', phase: 0, ok: false, status: 'failed', blockers: [failed('aggregation-failed', error.message)], suites: [], backends: []};
    if (process.env.GATE_AGGREGATE_FILE) writeJSON(process.env.GATE_AGGREGATE_FILE, fallback);
    if (process.env.GATE_BACKENDS_FILE) writeJSON(process.env.GATE_BACKENDS_FILE, []);
    console.error(error.stack || error.message);
    process.exitCode = 1;
  }
}

module.exports = {SUITE_SPECS, derivePhaseTaskIds, taskRegistry, validateTaskRegistry, validateInspection, validateRecordIdentity, validateDirectRecord, validateConformanceEvents, validateBackendLeg, validateDualLegs, validateRunnerComposition, validateProductReadView, validateTraceability, validMechanicsDual, evaluatePreflight, aggregate, finalize, fileEvidence, hashFile};
