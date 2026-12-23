#!/usr/bin/env node
'use strict';

// Isolated regression fixtures only. No real plan checkbox or product result is
// changed. Set TRACEABILITY_EVIDENCE_OUTPUT to retain the sanitized JSON evidence.
const assert = require('assert');
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
const {spawnSync} = require('child_process');
const lib = require('../verification-lib.cjs');

const root = path.resolve(__dirname, '..', '..', '..');
const validator = path.join(root, 'docs', 'validate-plan-traceability.js');
const wrapper = path.join(root, 'scripts', 'traceability-check.sh');
const baseline = {
  plan: fs.readFileSync(path.join(root, 'docs', 'implementation-plan.md'), 'utf8'),
  spec: fs.readFileSync(path.join(root, 'docs', 'specification.md'), 'utf8'),
  addendum: fs.readFileSync(path.join(root, 'docs', 'implementation-plan-addendum.md'), 'utf8'),
};
const temp = fs.mkdtempSync('/tmp/opencode/i18n-traceability-validation-');
const rejectionResults = [];
const acceptanceResults = [];
const supplementalResults = [];
const hash = (value) => crypto.createHash('sha256').update(value).digest('hex');
const fileHash = (file) => hash(fs.readFileSync(file));
const write = (file, text) => {
  fs.mkdirSync(path.dirname(file), {recursive: true});
  fs.writeFileSync(file, text);
  return file;
};
const writeJSON = (file, value) => write(file, `${JSON.stringify(value, null, 2)}\n`);
const unique = (values) => [...new Set(values)];
const errorCodes = (errors) => unique((errors || []).map((error) => error.code || error.value).filter(Boolean));
const matchingCodes = (errors, expected) => unique((errors || []).filter((error) => error.code === expected || error.value === expected).map((error) => (error.code === expected ? error.code : error.value)));

function replaceOnce(text, before, after) {
  assert(text.includes(before), `fixture source not found: ${before}`);
  return text.replace(before, after);
}

function taskLine(plan, id) {
  const line = plan.split(/\r?\n/).find((candidate) => candidate.startsWith(`- [ ] **${id} `) || candidate.startsWith(`- [x] **${id} `));
  assert(line, `task line not found: ${id}`);
  return line;
}

function mutateTask(plan, id, mutate) {
  const before = taskLine(plan, id);
  const after = mutate(before);
  assert.notStrictEqual(after, before, `task mutation had no effect: ${id}`);
  return replaceOnce(plan, before, after);
}

function parseTask(plan, id) {
  const lineText = taskLine(plan, id);
  const reqText = lineText.match(/\*\*REQ:\*\*\s*(.*?)\.\s*(?=\*\*(?:SCOPE|DEP):\*\*)/)[1].trim();
  const depText = lineText.match(/\*\*DEP:\*\*\s*(.*?)\.\s*\*\*Area:\*\*/)[1].trim();
  const verify = lineText.match(/\*\*Verify:\*\*\s*(.*)$/)[1].trim();
  return {
    id,
    lineText,
    required: reqText === 'none' ? [] : reqText.split(',').map((value) => value.trim()),
    dependencies: depText === 'none' ? [] : depText.split(/,\s*/).map((value) => value.trim()),
    verify,
    verifyText: verify,
  };
}

function checkedPlan(id = 'P0-001') {
  const ids = Array.isArray(id) ? id : [id];
  let plan = baseline.plan;
  for (const taskId of ids) {
    plan = replaceOnce(plan, `- [ ] **${taskId} `, `- [x] **${taskId} `);
    plan = mutateTask(plan, taskId, (line) => line.replace(/\*\*Verify:\*\*\s*/, '**Verify:** `make conformance SUITE=fixture_task` and '));
  }
  return plan;
}

let caseSequence = 0;
function pathsFor(name, plan = baseline.plan, spec = baseline.spec, addendum = baseline.addendum) {
  caseSequence += 1;
  const dir = path.join(temp, `${String(caseSequence).padStart(3, '0')}-${name.replace(/[^A-Za-z0-9_.-]/g, '-')}`);
  return {
    dir,
    plan: write(path.join(dir, 'plan.md'), plan),
    spec: write(path.join(dir, 'spec.md'), spec),
    addendum: write(path.join(dir, 'addendum.md'), addendum),
  };
}

function runValidator(name, paths, expected, extraArgs = [], acceptance = false) {
  const child = spawnSync(process.execPath, [validator, '--plan', paths.plan, '--spec', paths.spec, '--addendum', paths.addendum, ...extraArgs], {cwd: root, encoding: 'utf8', maxBuffer: 16 * 1024 * 1024});
  if (child.error) throw child.error;
  let report;
  try { report = JSON.parse(child.stdout); } catch (error) {
    throw new Error(`${name}: non-JSON validator output: ${child.stdout}\n${child.stderr}`);
  }
  const codes = errorCodes(report.errors);
  const matching = matchingCodes(report.errors, expected);
  const passed = acceptance
    ? child.status === 0 && report.status === 'PASS' && report.errorCount === 0
    : child.status === 1 && report.status === 'FAIL' && matching.length > 0;
  const record = {name, expected: acceptance ? null : expected, passed, exitCode: child.status, status: report.status, errorCount: report.errorCount, errorCodes: codes, matchingErrorCodes: matching, checkedTaskIds: report.checkedTaskIds};
  (acceptance ? acceptanceResults : rejectionResults).push(record);
  return {report, child, passed, record};
}

function libOptions(paths, extra = {}) {
  return {
    rootDir: root,
    planFile: paths.plan,
    specFile: paths.spec,
    addendumFile: paths.addendum,
    catalogFile: path.join(root, 'scripts', 'build', 'summary', 'requirements-catalog.json'),
    adrDir: path.join(root, 'docs', 'adr'),
    profileFile: path.join(root, 'docs', 'contract', 'benchmark-profile-v1.json'),
    revisionFile: path.join(root, 'docs', 'contract', 'fixtures', 'benchmark', 'profile-revision-v1.json'),
    operationOutput: '',
    evidenceFile: '',
    taskEvidenceDir: '',
    runId: '',
    ...extra,
  };
}

function runSupplemental(name, paths, expected, extra = {}, acceptance = false) {
  let report;
  try { report = lib.analyzeTraceability(libOptions(paths, extra)); } catch (error) {
    report = {ok: false, errors: [{code: 'fixture-exception', message: error.message}]};
  }
  const codes = errorCodes(report.errors);
  const matching = matchingCodes(report.errors, expected);
  const passed = acceptance ? report.ok === true && report.errorCount === 0 : report.ok === false && matching.length > 0;
  const record = {name, expected: acceptance ? null : expected, passed, exitCode: report.ok ? 0 : 1, status: report.ok ? 'PASS' : 'FAIL', errorCount: report.errorCount, errorCodes: codes, matchingErrorCodes: matching};
  supplementalResults.push(record);
  return {report, passed, record};
}

function bothReject(name, plan, expected, mainExpected = expected, supplementalExpected = expected, spec = baseline.spec) {
  const paths = pathsFor(name, plan, spec);
  const main = runValidator(`${name}:main`, paths, mainExpected, ['--plan-only']);
  const supplemental = runSupplemental(`${name}:supplemental`, paths, supplementalExpected);
  assert(main.passed, `${name}: main validator did not reject with ${mainExpected}: ${JSON.stringify(main.record)}`);
  assert(supplemental.passed, `${name}: supplemental analysis did not reject with ${supplementalExpected}: ${JSON.stringify(supplemental.record)}`);
}

function semantic(name, sentence, expected) {
  const paths = pathsFor(name, baseline.plan, baseline.spec, `${baseline.addendum}\n${sentence}\n`);
  const result = runValidator(name, paths, expected);
  assert(result.passed, `${name}: ${JSON.stringify(result.record)}`);
}

function semanticAcceptance(name, sentence) {
  const paths = pathsFor(name, baseline.plan, baseline.spec, `${baseline.addendum}\n${sentence}\n`);
  const result = runValidator(name, paths, null, [], true);
  assert(result.passed, `${name}: legitimate negative statement was rejected: ${JSON.stringify(result.record)}`);
}

// Current valid, all-unchecked state needs no task evidence or run ID.
{
  const paths = pathsFor('unchecked-valid');
  const main = runValidator('unchecked-valid:main', paths, null, [], true);
  const supplemental = runSupplemental('unchecked-valid:supplemental', paths, null, {}, true);
  assert(main.passed && supplemental.passed, 'unchecked current plan must remain valid');
  assert.deepStrictEqual(main.report.checkedTaskIds, []);
}

const semanticCases = [
  ['incumbent-adr-0017', 'ADR-0017 is the incumbent approved revision authority.', 'incumbent-adr-0017-approval'],
  ['etag-v2', 'ETag-v2 is approved for snapshots.', 'etag-v2-approval'],
  ['etag-v2-combined', 'ETag-v2 is withdrawn but ETag-v2 is approved for snapshots.', 'etag-v2-approval'],
  ['p2-015', 'P2-015 is assigned as a new task.', 'forbidden-task-reference'],
  ['p2-016', 'P2-011 depends on P2-016.', 'forbidden-task-reference'],
  ['fixture-only-completion', 'Fixtures alone count as completion evidence.', 'fixture-only-completion'],
  ['result-expired-machine', 'Canonical JSON emits result_expired=true.', 'result-expired-machine-spelling'],
  ['retention-maximum', 'RETENTION maximum is 3,650 days.', 'retention-maximum'],
  ['retention-combined', 'RETENTION has no maximum but RETENTION maximum is 3650 days', 'retention-maximum'],
  ['generic-deletion', 'Generic deletion is approved for public routes.', 'generic-deletion-approval'],
  ['generic-deletion-combined', 'Generic deletion is HELD but generic deletion is approved for snapshots.', 'generic-deletion-approval'],
  ['p1-002-appender', 'P1-002 owns AuditAppender implementation.', 'p1-002-appender-ownership'],
  ['p1-002-appender-combined', 'P1-002 neither owns nor implements AuditAppender but P1-002 owns AuditAppender.', 'p1-002-appender-ownership'],
  ['configurable-presence', 'Presence follows configurable retention.', 'configurable-presence'],
  ['initial-manifest', 'Initial logical-manifest fixtures may be used now and regenerated later.', 'fixture-provenance'],
  ['resolved-logout-blocker', 'Logout replay remains blocked pending clarification.', 'resolved-logout-blocker'],
];
for (const [name, sentence, expected] of semanticCases) semantic(name, sentence, expected);

semanticAcceptance('legitimate-etag-withdrawal', 'ETag-v2 is withdrawn and is not approved.');
semanticAcceptance('legitimate-retention-no-maximum', 'RETENTION has no maximum and no approved maximum.');
semanticAcceptance('legitimate-generic-hold', 'Generic deletion is HELD and not approved.');
semanticAcceptance('legitimate-appender-negative', 'P1-002 neither owns nor implements AuditAppender.');

// REQ-all remains a structured and semantic rejection.
{
  const plan = mutateTask(baseline.plan, 'P9-009', (line) => line.replace('**REQ:** none.', '**REQ:** all.'));
  bothReject('req-all', plan, 'req-all', 'req-all', 'invalid-requirement-catalog-entry');
}

const graphCases = [
  ['unknown-dependency', mutateTask(baseline.plan, 'P1-005', (line) => line.replace('**DEP:** P1-002, P1-003, P1-004.', '**DEP:** P1-999, P1-003, P1-004.')), 'unknown-dependency'],
  ['duplicate-task', `${baseline.plan}\n${taskLine(baseline.plan, 'P0-002')}\n`, 'duplicate-task'],
  ['self-dependency', mutateTask(baseline.plan, 'P1-006', (line) => line.replace('**DEP:** P1-002, P1-003.', '**DEP:** P1-006, P1-003.')), 'self-dependency'],
  ['forward-phase', mutateTask(baseline.plan, 'P0-002', (line) => line.replace('**DEP:** P0-001.', '**DEP:** P1-001.')), 'forward-phase-dependency'],
  ['unknown-requirement', mutateTask(baseline.plan, 'P0-002', (line) => line.replace('ARC-001, ARC-004', 'ARC-999, ARC-004')), 'unknown-requirement'],
  ['duplicate-requirement', mutateTask(baseline.plan, 'P0-002', (line) => line.replace('ARC-001, ARC-004', 'ARC-001, ARC-001, ARC-004')), 'duplicate-requirement-link'],
  ['duplicate-dependency', mutateTask(baseline.plan, 'P1-005', (line) => line.replace('**DEP:** P1-002, P1-003, P1-004.', '**DEP:** P1-002, P1-002, P1-003, P1-004.')), 'duplicate-dependency'],
];
for (const [name, plan, expected] of graphCases) bothReject(name, plan, expected);

// Dependency-cycle fixture: P1-002 -> P1-005 -> P1-002.
{
  const plan = mutateTask(baseline.plan, 'P1-002', (line) => line.replace('**DEP:** P1-001.', '**DEP:** P1-005.'));
  bothReject('dependency-cycle', plan, 'dependency-cycle');
}

// Direct REQ coverage must fail in both implementations even though P9 SCOPE
// membership still includes the requirement.
{
  const plan = mutateTask(baseline.plan, 'P1-006', (line) => line.replace('DOM-001, DOM-002, DOM-003', 'DOM-001, DOM-003'));
  bothReject('scope-does-not-mask-direct-coverage', plan, 'uncovered-requirement');
}

// Exact active-catalog invariants and structured DEP mutation detection.
{
  const plan = baseline.plan.split(/\r?\n/).filter((line) => !line.startsWith('- [ ] **P0-004 ')).join('\n');
  bothReject('task-removal-count', plan, 'task-catalog-count', 'task-catalog-count', 'plan-task-catalog-count');
}
{
  const plan = mutateTask(baseline.plan, 'P1-005', (line) => line.replace('**DEP:** P1-002, P1-003, P1-004.', '**DEP:** P1-002, P1-003.'));
  bothReject('dependency-edge-removal-count', plan, 'dependency-edge-count', 'dependency-edge-count', 'plan-dependency-edge-count');
}
{
  const plan = mutateTask(baseline.plan, 'P1-005', (line) => line.replace('P1-002, P1-003, P1-004', 'P1-002, P1-003, P1-006'));
  const paths = pathsFor('dependency-edge-mutation');
  const main = runValidator('dependency-edge-mutation:main', pathsFor('dependency-edge-mutation-main', plan), 'unexpected-dependency-catalog', ['--plan-only']);
  assert(main.passed, 'DEP mutation with an unchanged edge count must fail the structured catalog');
}
{
  const spec = baseline.spec.split(/\r?\n/).filter((line) => !line.includes('**DOM-002 —')).join('\n');
  assert.notStrictEqual(spec, baseline.spec, 'requirement removal fixture had no effect');
  bothReject('requirement-removal-count', baseline.plan, 'requirement-catalog-count', 'requirement-catalog-count', 'specification-catalog-count', spec);
}
{
  const spec = replaceOnce(baseline.spec, '**DOM-002 —', '**DOM-999 —');
  bothReject('requirement-mutation', baseline.plan, 'unknown-requirement', 'unknown-requirement', 'unknown-requirement', spec);
}

// Checked-task evidence fixture factory. All identities are synthetic and all
// files live under this test's temporary directory.
const RUN_ID = 'fixture-run-00000001';
function evidenceFixture(name, id = 'P0-001') {
  const plan = checkedPlan(id);
  const paths = pathsFor(name, plan);
  const task = parseTask(plan, id);
  const planSha256 = fileHash(paths.plan);
  const specificationSha256 = fileHash(paths.spec);
  const taskRecordSha256 = lib.taskRecordDigest(task, planSha256, specificationSha256);
  const verifyRef = 'make conformance SUITE=fixture_task';
  const artifactPath = write(path.join(paths.dir, 'execution.log'), 'synthetic validator fixture only\n');
  const binding = {taskId: id, runId: RUN_ID, planSha256, specificationSha256, taskRecordSha256, requirements: task.required, dependencies: task.dependencies, verifyRef};
  const envelope = {
    schemaVersion: lib.ENVELOPE_SCHEMA,
    kind: 'conformance', suite: 'fixture_task', status: 'passed',
    startedAt: '2026-12-22T00:00:00Z', finishedAt: '2026-12-22T00:00:01Z',
    requirements: task.required,
    backends: ['sqlite', 'postgres'].map((backend) => ({backend, status: 'passed', result: {real_backend: true, execution: 'ran', exitCode: 0, fixture: true}})),
    result: {status: 'passed', acceptance_status: 'passed', acceptance_eligible: true, blockers: [], taskEvidence: binding},
  };
  const envelopePath = path.join(paths.dir, 'envelope.json');
  const suite = {kind: 'conformance', suite: 'fixture_task', envelopePath, sha256: '', runId: RUN_ID, verifyRef, taskId: id, planSha256, specificationSha256, taskRecordSha256, requirements: task.required, dependencies: task.dependencies};
  const entry = {taskId: id, runId: RUN_ID, status: 'passed', acceptance_status: 'passed', acceptance_eligible: true, planSha256, specificationSha256, taskRecordSha256, requirements: task.required, dependencies: task.dependencies, blockers: [], artifacts: [{path: artifactPath, sha256: fileHash(artifactPath), runId: RUN_ID, role: 'synthetic-fixture-log'}], suites: [suite]};
  const manifest = {schemaVersion: lib.TASK_EVIDENCE_SCHEMA, runId: RUN_ID, planSha256, specificationSha256, tasks: [entry]};
  const manifestPath = path.join(paths.dir, 'task-evidence.json');
  function saveManifest() { writeJSON(manifestPath, manifest); }
  function saveEnvelope() {
    writeJSON(envelopePath, envelope);
    suite.sha256 = fileHash(envelopePath);
    saveManifest();
  }
  saveEnvelope();
  return {paths, plan, task, manifest, entry, suite, envelope, manifestPath, envelopePath, artifactPath, saveManifest, saveEnvelope};
}

function evidenceArgs(fixture, runId = RUN_ID, directory = false) {
  const args = [];
  if (directory) args.push('--task-evidence-dir', path.join(fixture.paths.dir, 'directory-evidence'));
  else args.push('--task-evidence', fixture.manifestPath);
  if (runId) args.push('--run-id', runId);
  return args;
}

function evidenceCase(name, expected, mutate, options = {}) {
  const fixture = evidenceFixture(name, options.taskId || 'P0-001');
  mutate(fixture);
  if (options.directory) {
    const directory = path.join(fixture.paths.dir, 'directory-evidence');
    writeJSON(path.join(directory, `${options.taskId || 'P0-001'}.json`), {schemaVersion: lib.TASK_EVIDENCE_SCHEMA, ...fixture.entry});
  } else {
    fixture.saveManifest();
  }
  const runId = options.runId === undefined ? RUN_ID : options.runId;
  const args = evidenceArgs(fixture, runId, options.directory);
  const main = runValidator(`${name}:main`, fixture.paths, expected, args);
  const supplemental = runSupplemental(`${name}:supplemental`, fixture.paths, expected, {evidenceFile: options.directory ? '' : fixture.manifestPath, taskEvidenceDir: options.directory ? path.join(fixture.paths.dir, 'directory-evidence') : '', runId});
  assert(main.passed, `${name}: main ${JSON.stringify(main.record)}`);
  assert(supplemental.passed, `${name}: supplemental ${JSON.stringify(supplemental.record)}`);
}

// A complete synthetic binding is accepted by both checkers; this is not product
// acceptance and does not check any real plan task.
{
  const fixture = evidenceFixture('checked-valid-evidence');
  const main = runValidator('checked-valid-evidence:main', fixture.paths, null, evidenceArgs(fixture), true);
  const supplemental = runSupplemental('checked-valid-evidence:supplemental', fixture.paths, null, {evidenceFile: fixture.manifestPath, runId: RUN_ID}, true);
  assert(main.passed && supplemental.passed, `valid strict evidence fixture failed: ${JSON.stringify({main: main.record, supplemental: supplemental.record})}`);
  assert.deepStrictEqual(main.report.checkedTaskIds, ['P0-001']);
}

// A checked box with no final manifest must fail even if other fixture files exist.
{
  const fixture = evidenceFixture('checked-no-manifest');
  const main = runValidator('checked-no-manifest:main', fixture.paths, 'unsafe-checked-task-missing-evidence', ['--run-id', RUN_ID]);
  const supplemental = runSupplemental('checked-no-manifest:supplemental', fixture.paths, 'unsafe-checked-task-missing-evidence', {runId: RUN_ID});
  assert(main.passed && supplemental.passed, 'checked task without a manifest must fail in both checkers');
}
{
  const fixture = evidenceFixture('checked-no-run-id');
  const main = runValidator('checked-no-run-id:main', fixture.paths, 'task-evidence-run-id-required', evidenceArgs(fixture, null));
  const supplemental = runSupplemental('checked-no-run-id:supplemental', fixture.paths, 'task-evidence-run-id-required', {evidenceFile: fixture.manifestPath, runId: ''});
  assert(main.passed && supplemental.passed, 'checked task without an external run ID must fail');
}

evidenceCase('forge-status-failed-acceptance-passed', 'contradictory-task-evidence-status', (fixture) => { fixture.entry.status = 'failed'; });
evidenceCase('forge-status-passed-acceptance-not-evaluated', 'contradictory-task-evidence-status', (fixture) => { fixture.entry.acceptance_status = 'not_evaluated'; });
evidenceCase('forge-missing-acceptance-eligibility', 'unsafe-checked-task-acceptance-eligibility', (fixture) => { delete fixture.entry.acceptance_eligible; });
evidenceCase('forge-empty-envelope-correct-hash', 'invalid-suite-envelope-schema', (fixture) => {
  for (const key of Object.keys(fixture.envelope)) delete fixture.envelope[key];
  fixture.saveEnvelope();
});
evidenceCase('string-artifact-without-hash', 'missing-task-artifact-hash', (fixture) => { fixture.entry.artifacts = [fixture.artifactPath]; });
evidenceCase('stale-plan-hash', 'stale-task-evidence-plan', (fixture) => { fixture.entry.planSha256 = '0'.repeat(64); });
evidenceCase('stale-specification-hash', 'stale-task-evidence-specification', (fixture) => { fixture.entry.specificationSha256 = '0'.repeat(64); });
evidenceCase('stale-task-record', 'stale-task-evidence-task', (fixture) => { fixture.entry.taskRecordSha256 = '0'.repeat(64); });
evidenceCase('wrong-task-identity', 'unsafe-checked-task-identity', (fixture) => { fixture.entry.taskId = 'P0-002'; }, {directory: true});
evidenceCase('wrong-kind-and-suite', 'wrong-suite-kind', (fixture) => {
  fixture.envelope.kind = 'security';
  fixture.envelope.suite = 'wrong_suite';
  fixture.saveEnvelope();
});
evidenceCase('modified-envelope-stale-hash', 'suite-evidence-hash-mismatch', (fixture) => {
  fs.appendFileSync(fixture.envelopePath, '\n');
});
evidenceCase('missing-envelope', 'missing-suite-evidence', (fixture) => { fs.unlinkSync(fixture.envelopePath); });
evidenceCase('forged-run-identity', 'task-evidence-run-id-mismatch', (fixture) => { fixture.entry.runId = 'forge-run-00000001'; });
evidenceCase('forged-envelope-task-binding', 'suite-task-identity-mismatch', (fixture) => {
  fixture.envelope.result.taskEvidence.taskId = 'P0-002';
  fixture.saveEnvelope();
});
evidenceCase('contradictory-envelope-outcome', 'contradictory-suite-result', (fixture) => {
  fixture.envelope.result.status = 'failed';
  fixture.saveEnvelope();
});
evidenceCase('forged-empty-backend-legs', 'invalid-suite-backends', (fixture) => {
  fixture.envelope.backends = [{}, {}];
  fixture.saveEnvelope();
});
evidenceCase('requirements-mismatch', 'task-evidence-requirements-mismatch', (fixture) => { fixture.entry.requirements = fixture.entry.requirements.slice(1); });
evidenceCase('dependencies-mismatch', 'task-evidence-dependencies-mismatch', (fixture) => { fixture.entry.dependencies = ['P9-009']; });
evidenceCase('dependency-unchecked', 'unsafe-checked-task-dependency', () => {}, {taskId: 'P0-002'});

// Wrapper-level count drift checks. Evidence-hash blockers are expected in these
// mutants too; the asserted count identity must independently be present.
function wrapperCountCase(name, plan, spec, expected) {
  const paths = pathsFor(name, plan, spec);
  const evidenceParent = path.join(paths.dir, 'wrapper-evidence');
  const child = spawnSync('bash', [wrapper], {
    cwd: root,
    encoding: 'utf8',
    maxBuffer: 16 * 1024 * 1024,
    env: {...process.env, I18N_EVIDENCE_DIR: evidenceParent, I18N_PLAN_FILE: paths.plan, I18N_SPEC_FILE: paths.spec, I18N_ADDENDUM_FILE: paths.addendum, I18N_PLAN_VALIDATOR: validator},
    timeout: 120000,
  });
  if (child.error) throw child.error;
  let envelope;
  try { envelope = JSON.parse(child.stdout); } catch (error) {
    throw new Error(`${name}: wrapper produced non-JSON output: ${child.stdout}\n${child.stderr}`);
  }
  const serialized = JSON.stringify(envelope);
  const passed = child.status !== 0 && serialized.includes(expected);
  rejectionResults.push({name: `${name}:wrapper`, expected, passed, exitCode: child.status, status: 'FAIL', errorCount: null, errorCodes: [], matchingErrorCodes: passed ? [expected] : []});
  assert(passed, `${name}: wrapper did not fail with ${expected}: ${child.stdout}\n${child.stderr}`);
}
{
  const plan = baseline.plan.split(/\r?\n/).filter((line) => !line.startsWith('- [ ] **P0-004 ')).join('\n');
  wrapperCountCase('wrapper-task-removal', plan, baseline.spec, 'plan-task-catalog-count');
}
{
  const plan = mutateTask(baseline.plan, 'P1-005', (line) => line.replace('**DEP:** P1-002, P1-003, P1-004.', '**DEP:** P1-002, P1-003.'));
  wrapperCountCase('wrapper-dependency-removal', plan, baseline.spec, 'plan-dependency-edge-count');
}
{
  const spec = baseline.spec.split(/\r?\n/).filter((line) => !line.includes('**DOM-002 —')).join('\n');
  wrapperCountCase('wrapper-requirement-removal', baseline.plan, spec, 'specification-catalog-count');
}

const evidence = {
  schemaVersion: lib.NEGATIVE_EVIDENCE_SCHEMA,
  status: 'PASS',
  planSha256: hash(baseline.plan),
  specificationSha256: hash(baseline.spec),
  addendumSha256: hash(baseline.addendum),
  validatorSha256: fileHash(validator),
  verificationLibrarySha256: fileHash(path.join(root, 'scripts', 'phase-gate', 'verification-lib.cjs')),
  wrapperSha256: fileHash(wrapper),
  testHarnessSha256: fileHash(__filename),
  rejectionCaseCount: rejectionResults.length,
  rejectionCasesPassed: rejectionResults.filter((result) => result.passed).length,
  rejectionResults,
  acceptanceCaseCount: acceptanceResults.length,
  acceptanceCasesPassed: acceptanceResults.filter((result) => result.passed).length,
  acceptanceResults,
  supplementalCaseCount: supplementalResults.length,
  supplementalCasesPassed: supplementalResults.filter((result) => result.passed).length,
  supplementalResults,
  evidenceLimit: 'Synthetic isolated validator fixtures only; no implementation, real backend, task, or phase acceptance is claimed.',
};
evidence.status = [...rejectionResults, ...acceptanceResults, ...supplementalResults].every((result) => result.passed) ? 'PASS' : 'FAIL';
const output = process.env.TRACEABILITY_EVIDENCE_OUTPUT || path.join(temp, 'negative-evidence.json');
writeJSON(output, evidence);
console.log(JSON.stringify({status: evidence.status, temp, output, rejection: `${evidence.rejectionCasesPassed}/${evidence.rejectionCaseCount}`, acceptance: `${evidence.acceptanceCasesPassed}/${evidence.acceptanceCaseCount}`, supplemental: `${evidence.supplementalCasesPassed}/${evidence.supplementalCaseCount}`}, null, 2));
if (evidence.status !== 'PASS') process.exitCode = 1;
