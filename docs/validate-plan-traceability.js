#!/usr/bin/env node
'use strict';

const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
const verificationLib = require(path.join(__dirname, '..', 'scripts', 'phase-gate', 'verification-lib.cjs'));

const args = process.argv.slice(2);
const EXPECTED_TASK_COUNT = 102;
const EXPECTED_REQUIREMENT_COUNT = 78;
const EXPECTED_DEPENDENCY_EDGE_COUNT = 244;
const VERIFICATION_EVIDENCE_SCHEMA = 'i18n.plan-traceability-verification.v1';
const NEGATIVE_EVIDENCE_SCHEMA = 'i18n.plan-traceability-negative-evidence.v1';
const options = {
  plan: 'docs/implementation-plan.md',
  spec: 'docs/specification.md',
  addendum: 'docs/implementation-plan-addendum.md',
  verification: 'docs/plan-traceability-verification.md',
  negativeEvidence: 'scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json',
  taskEvidence: '',
  taskEvidenceDir: '',
  runId: process.env.GATE_RUN_ID || process.env.I18N_RUN_ID || process.env.I18N_PHASE_GATE_RUN_ID || '',
  adrDir: null,
  planOnly: false,
  skipOwnedDocs: false,
};
let verificationRequested = false;
let negativeEvidenceRequested = false;
const valueOptions = new Map([
  ['--plan', 'plan'],
  ['--spec', 'spec'],
  ['--addendum', 'addendum'],
  ['--verification', 'verification'],
  ['--negative-evidence', 'negativeEvidence'],
  ['--task-evidence', 'taskEvidence'],
  ['--task-evidence-dir', 'taskEvidenceDir'],
  ['--run-id', 'runId'],
  ['--adr-dir', 'adrDir'],
]);
for (let i = 0; i < args.length; i += 1) {
  const arg = args[i];
  if (arg === '--plan-only') options.planOnly = true;
  else if (arg === '--skip-owned-docs') options.skipOwnedDocs = true;
  else if (valueOptions.has(arg)) {
    const value = args[i + 1];
    if (!value) throw new Error(`${arg} requires a value`);
    const key = valueOptions.get(arg);
    options[key] = value;
    if (key === 'verification') verificationRequested = true;
    if (key === 'negativeEvidence') negativeEvidenceRequested = true;
    i += 1;
  } else throw new Error(`Unknown argument: ${arg}`);
}

const planPath = path.resolve(options.plan);
const specPath = path.resolve(options.spec);
const addendumPath = path.resolve(options.addendum);
const planText = fs.readFileSync(planPath, 'utf8');
const specText = fs.readFileSync(specPath, 'utf8');
const addendumText = options.planOnly || options.skipOwnedDocs
  ? ''
  : fs.readFileSync(addendumPath, 'utf8');
const planSha256 = crypto.createHash('sha256').update(planText, 'utf8').digest('hex');
const specificationSha256 = crypto.createHash('sha256').update(specText, 'utf8').digest('hex');
const addendumSha256 = options.planOnly || options.skipOwnedDocs
  ? ''
  : crypto.createHash('sha256').update(addendumText, 'utf8').digest('hex');
const errors = [];
const warnings = [];
const addError = (code, details = {}) => errors.push({ code, ...details });

// The specification is the only source of requirement IDs and scope membership.
const requirementIds = [];
const requirementSeen = new Set();
for (const match of specText.matchAll(/^- \*\*([A-Z]+-\d{3}) —/gm)) {
  const id = match[1];
  if (requirementSeen.has(id)) addError('duplicate-specification-requirement', { value: id });
  else {
    requirementSeen.add(id);
    requirementIds.push(id);
  }
}
const functionalPrefixes = new Set(['DOM', 'AUTH', 'API', 'DFF', 'TR', 'RT', 'CLT']);
const scopeDefinitions = {
  'functional-requirements': requirementIds.filter((id) => functionalPrefixes.has(id.split('-')[0])),
  'all-requirements': [...requirementIds],
};

const tasks = new Map();
const taskOrder = [];
const phaseGates = new Set();
let currentPhase = null;
const lines = planText.split(/\r?\n/);
for (let index = 0; index < lines.length; index += 1) {
  const line = lines[index];
  const lineNumber = index + 1;
  const phaseMatch = line.match(/^## \d+\. Phase (\d+):/);
  if (phaseMatch) currentPhase = Number(phaseMatch[1]);
  const gateMatch = line.match(/^\*\*Phase (\d+) exit gate:\*\*/);
  if (gateMatch) phaseGates.add(Number(gateMatch[1]));

  const taskMatch = line.match(/^- \[([ xX])\] \*\*(P\d+-\d+) —/);
  if (!taskMatch) continue;
  const id = taskMatch[2];
  if (tasks.has(id)) {
    addError('duplicate-task', { task: id, line: lineNumber });
    continue;
  }
  const reqMatch = line.match(/\*\*REQ:\*\*\s*(.*?)\.\s*(?=\*\*(?:SCOPE|DEP):\*\*)/);
  const scopeMatch = line.match(/\*\*SCOPE:\*\*\s*(.*?)\.\s*(?=\*\*DEP:\*\*)/);
  const depMatch = line.match(/\*\*DEP:\*\*\s*(.*?)\.\s*\*\*Area:\*\*/);
  const doneMatch = line.match(/\*\*Done when:\*\*\s*(.*?)\s*\*\*Verify:\*\*/);
  const verifyMatch = line.match(/\*\*Verify:\*\*\s*(.*)$/);
  if (!reqMatch || !depMatch || !doneMatch || !verifyMatch) {
    addError('malformed-task', { task: id, line: lineNumber });
    continue;
  }
  const phase = Number(id.slice(1, id.indexOf('-')));
  if (currentPhase !== phase) {
    addError('task-phase-mismatch', { task: id, line: lineNumber, expected: currentPhase, actual: phase });
  }
  const reqText = reqMatch[1].trim();
  const depText = depMatch[1].trim();
  const required = reqText === 'none' ? [] : reqText.split(',').map((value) => value.trim());
  const dependencies = depText === 'none' ? [] : depText.split(/,\s*/).map((value) => value.trim());
  const task = {
    id,
    line: lineNumber,
    phase,
    checked: taskMatch[1].toLowerCase() === 'x',
    reqText,
    required,
    scope: scopeMatch ? scopeMatch[1].trim() : null,
    depText,
    dependencies,
    done: doneMatch[1].trim(),
    verify: verifyMatch[1].trim(),
    lineText: line,
  };
  tasks.set(id, task);
  taskOrder.push(id);
}

const dependencyEdgeCount = [...tasks.values()].reduce((sum, value) => sum + value.dependencies.length, 0);
if (tasks.size !== EXPECTED_TASK_COUNT) {
  addError('task-catalog-count', { expected: EXPECTED_TASK_COUNT, actual: tasks.size });
}
if (requirementIds.length !== EXPECTED_REQUIREMENT_COUNT || requirementSeen.size !== EXPECTED_REQUIREMENT_COUNT) {
  addError('requirement-catalog-count', { expected: EXPECTED_REQUIREMENT_COUNT, actual: requirementSeen.size });
}
if (dependencyEdgeCount !== EXPECTED_DEPENDENCY_EDGE_COUNT) {
  addError('dependency-edge-count', { expected: EXPECTED_DEPENDENCY_EDGE_COUNT, actual: dependencyEdgeCount });
}

for (const task of tasks.values()) {
  if (task.reqText !== 'none' && /\ball\b/i.test(task.reqText)) {
    addError('req-all', { task: task.id, line: task.line, value: task.reqText });
  }
  if (task.reqText === 'none') {
    if (task.required.length !== 0) addError('invalid-empty-requirement-catalog', { task: task.id });
  } else {
    for (const entry of task.required) {
      if (!/^[A-Z]+-\d{3}$/.test(entry)) {
        addError('invalid-requirement-catalog-entry', { task: task.id, line: task.line, value: entry });
      } else if (!requirementSeen.has(entry)) {
        addError('unknown-requirement', { task: task.id, line: task.line, value: entry });
      }
      if (/^P\d+-\d+$/.test(entry)) {
        addError('task-id-in-requirement-catalog', { task: task.id, line: task.line, value: entry });
      }
    }
  }
  if (new Set(task.required).size !== task.required.length) {
    addError('duplicate-requirement-link', { task: task.id, line: task.line });
  }
  if (task.scope && !Object.hasOwn(scopeDefinitions, task.scope)) {
    addError('unknown-scope', { task: task.id, line: task.line, value: task.scope });
  }
  if (new Set(task.dependencies).size !== task.dependencies.length) {
    addError('duplicate-dependency', { task: task.id, line: task.line });
  }
  for (const dependency of task.dependencies) {
    if (!/^P\d+-\d+$/.test(dependency)) {
      addError('invalid-dependency', { task: task.id, line: task.line, value: dependency });
      continue;
    }
    if (dependency === task.id) {
      addError('self-dependency', { task: task.id, line: task.line, value: dependency });
      continue;
    }
    const dependencyTask = tasks.get(dependency);
    if (!dependencyTask) {
      addError('unknown-dependency', { task: task.id, line: task.line, value: dependency });
    } else if (dependencyTask.phase > task.phase) {
      addError('forward-phase-dependency', {
        task: task.id,
        line: task.line,
        value: dependency,
        taskPhase: task.phase,
        dependencyPhase: dependencyTask.phase,
      });
    }
  }
}

// Detect explicit dependency cycles after all task records exist.
const cycles = [];
const cycleKeys = new Set();
const visitState = new Map();
const stack = [];
function visit(id) {
  const state = visitState.get(id) || 0;
  if (state === 2) return;
  if (state === 1) {
    const start = stack.indexOf(id);
    const cycle = [...stack.slice(start), id];
    const key = cycle.join('->');
    if (!cycleKeys.has(key)) {
      cycleKeys.add(key);
      cycles.push(cycle);
    }
    return;
  }
  visitState.set(id, 1);
  stack.push(id);
  const task = tasks.get(id);
  if (task) {
    for (const dependency of task.dependencies) {
      if (tasks.has(dependency)) visit(dependency);
    }
  }
  stack.pop();
  visitState.set(id, 2);
}
for (const id of taskOrder) visit(id);
for (const cycle of cycles) addError('dependency-cycle', { cycle });
for (let phase = 0; phase <= 9; phase += 1) {
  if (!phaseGates.has(phase)) addError('missing-phase-gate', { phase });
}

// Checked boxes are evidence claims, not automatic failures and never automatic
// passes. The shared fail-closed validator requires current, identity-bound,
// hashed task/suite evidence and an externally supplied run identity.
const taskEvidenceErrors = [];
const taskEvidence = verificationLib.evidenceMap(options.taskEvidence, options.taskEvidenceDir, taskEvidenceErrors);
const checkedTaskIdsForEvidence = taskOrder.filter((id) => tasks.get(id).checked);
verificationLib.checkCheckedTasks({ tasks, order: taskOrder }, taskEvidence, taskEvidenceErrors, true, null, {
  planSha256,
  specificationSha256,
  runId: options.runId,
});
for (const id of checkedTaskIdsForEvidence) {
  const related = taskEvidenceErrors.filter((error) => error.task === id
    || (Array.isArray(error.tasks) && error.tasks.includes(id))
    || (!error.task && !Array.isArray(error.tasks)));
  if (related.length > 0) {
    addError('checked-task', {
      task: id,
      line: tasks.get(id).line,
      message: 'checked task evidence was rejected; see the precise accompanying blocker codes',
      reasonCodes: [...new Set(related.map((error) => error.code))],
    });
  }
}
errors.push(...taskEvidenceErrors);
const taskEvidenceStatus = {
  schemaVersion: verificationLib.TASK_EVIDENCE_SCHEMA,
  status: taskEvidenceErrors.length === 0 ? 'PASS' : 'FAIL',
  checkedTaskCount: checkedTaskIdsForEvidence.length,
  evidenceEntryCount: taskEvidence.size,
  runIdSupplied: Boolean(options.runId),
  runId: options.runId || null,
  evidenceFile: options.taskEvidence ? path.resolve(options.taskEvidence) : null,
  evidenceDirectory: options.taskEvidenceDir ? path.resolve(options.taskEvidenceDir) : null,
  errors: taskEvidenceErrors,
};

// Direct coverage is deliberately separate from generated final-certification scope.
const directCovered = new Set();
for (const task of tasks.values()) {
  for (const requirement of task.required) directCovered.add(requirement);
}
const uncoveredRequirements = requirementIds.filter((id) => !directCovered.has(id));
for (const requirement of uncoveredRequirements) addError('uncovered-requirement', { value: requirement });

const requirementManifest = {};
for (const requirement of requirementIds) {
  requirementManifest[requirement] = {
    directTasks: taskOrder.filter((id) => tasks.get(id).required.includes(requirement)),
    scopedTasks: taskOrder.filter((id) => {
      const scope = tasks.get(id).scope;
      return scope && Object.hasOwn(scopeDefinitions, scope) && scopeDefinitions[scope].includes(requirement);
    }),
  };
}
const manifestCanonical = JSON.stringify(requirementManifest);
const requirementManifestSha256 = crypto.createHash('sha256').update(manifestCanonical).digest('hex');
const scopeManifest = Object.fromEntries(
  Object.entries(scopeDefinitions).map(([name, ids]) => [name, {
    count: ids.length,
    requirementIds: ids,
    sha256: crypto.createHash('sha256').update(JSON.stringify(ids)).digest('hex'),
  }]),
);

// Structured ownership checks: these inspect fields, not arbitrary prose volume.
function task(id) { return tasks.get(id) || null; }
function requireTask(id) {
  if (!tasks.has(id)) addError('missing-required-task', { value: id });
  return task(id);
}
function expectDeps(id, expected) {
  const value = task(id);
  if (!value) return;
  if (JSON.stringify(value.dependencies) !== JSON.stringify(expected)) {
    addError('unexpected-dependency-catalog', { task: id, expected, actual: value.dependencies });
  }
}
function expectReq(id, expected) {
  const value = task(id);
  if (!value) return;
  const actual = [...value.required].sort();
  const wanted = [...expected].sort();
  if (JSON.stringify(actual) !== JSON.stringify(wanted)) {
    addError('unexpected-requirement-catalog', { task: id, expected: wanted, actual });
  }
}
function expectText(id, text, field = 'lineText') {
  const value = task(id);
  if (value && !value[field].includes(text)) {
    addError('missing-required-task-boundary', { task: id, field, value: text });
  }
}
for (const id of [
  'P0-002', 'P0-003', 'P1-002', 'P1-003', 'P1-004', 'P1-005', 'P1-006', 'P1-010',
  'P2-001', 'P2-003', 'P2-006', 'P2-007', 'P2-011', 'P2-012', 'P2-013',
  'P7-006', 'P7-008', 'P9-001', 'P9-009',
]) requireTask(id);

expectReq('P0-002', ['ARC-001', 'ARC-004', 'ARC-005', 'ARC-006']);
expectReq('P0-003', ['API-001', 'API-002', 'API-006', 'API-007', 'API-008', 'DOM-011', 'DFF-004', 'TR-007', 'OPS-005']);
expectReq('P2-003', ['AUTH-005', 'AUTH-006', 'API-008', 'OPS-004']);
expectReq('P7-006', ['API-001', 'API-008', 'AUTH-003', 'DOM-005', 'DOM-006', 'DOM-010', 'DOM-011', 'CLT-003', 'OPS-004']);
expectReq('P7-008', ['SEC-001', 'SEC-002', 'CLT-003', 'API-008', 'OPS-004']);
expectDeps('P1-005', ['P1-002', 'P1-003', 'P1-004']);
expectDeps('P1-006', ['P1-002', 'P1-003']);
expectDeps('P1-010', ['P1-002', 'P1-006', 'P1-007', 'P1-008', 'P1-009']);
expectDeps('P2-006', ['P1-002', 'P1-009']);
expectDeps('P2-011', ['P1-004', 'P2-004', 'P2-009']);
expectDeps('P2-012', ['P2-009', 'P1-005']);
expectDeps('P2-013', ['P2-001', 'P2-002', 'P2-009', 'P1-005', 'P1-006', 'P1-007', 'P1-008', 'P1-009']);
expectText('P0-002', 'specification section 14', 'done');
expectText('P1-002', 'production DDL/migrations', 'done');
expectText('P1-002', 'audit schema', 'done');
expectText('P1-002', 'not AuditAppender implementation', 'done');
expectText('P1-003', 'does not require durable audit emission before P1-005', 'done');
expectText('P1-004', 'action contract and fixtures', 'done');
expectText('P1-005', 'early durable AuditAppender', 'done');
expectText('P1-005', 'identity audit integration', 'done');
expectText('P1-006', 'performs no full aggregate orchestration', 'done');
expectText('P1-010', 'extracted from and completely revalidated against current P1-002 production DDL', 'done');
expectText('P1-010', 'both SQLite and PostgreSQL', 'done');
expectText('P1-010', 'fixtures never count as production migrations or production/completion evidence', 'done');
expectText('P2-001', 'localLogout', 'done');
expectText('P2-001', 'self_logout', 'done');
expectText('P2-001', 'same revoked `sid`', 'done');
expectText('P2-001', 'canonical payload hash', 'done');
expectText('P2-001', 'original CSRF-token hash', 'done');
expectText('P2-001', '403', 'done');
expectText('P2-001', '409', 'done');
expectText('P2-001', '410', 'done');
expectText('P2-001', 'no session resurrection', 'verify');
expectText('P2-006', 'P1-002 production migrations', 'done');
expectText('P2-006', 'not P1-010', 'done');
expectText('P2-007', 'environment-local create/read/update/delete', 'done');
expectText('P2-011', 'CLI-only', 'done');
expectText('P2-011', 'not server identity/HTTP handlers', 'done');
expectText('P2-012', "P1-005's early durable AuditAppender", 'done');
expectText('P2-013', 'full aggregate orchestration', 'done');
if (task('P9-001') && task('P9-001').scope !== 'functional-requirements') {
  addError('missing-explicit-scope', { task: 'P9-001', expected: 'functional-requirements' });
}
if (task('P9-009') && task('P9-009').scope !== 'all-requirements') {
  addError('missing-explicit-scope', { task: 'P9-009', expected: 'all-requirements' });
}
if (task('P9-009') && task('P9-009').reqText !== 'none') {
  addError('scope-task-has-direct-req-catalog', { task: 'P9-009', actual: task('P9-009').reqText });
}

// Semantic checks analyze independent clauses. A negative or HELD clause never
// exempts a contradictory affirmative clause in the same line or statement.
function hasUnnegatedMatch(text, pattern) {
  const flags = pattern.flags.includes('g') ? pattern.flags : `${pattern.flags}g`;
  const negators = new Set(['not', 'no', 'never', 'neither', 'nor', 'without']);
  for (const match of text.matchAll(new RegExp(pattern.source, flags))) {
    const prefix = text.slice(Math.max(0, match.index - 64), match.index);
    const tokens = (prefix.toLowerCase().match(/[a-z0-9-]+/g) || []).slice(-4);
    if (!tokens.some((token) => negators.has(token))) return true;
  }
  return false;
}

function semanticStatementIssues(statement) {
  const issues = [];
  const s = statement.trim();
  if (!s) return issues;
  if (/\bP2-015\b|\bP2-016\b/.test(s)) issues.push('forbidden-task-reference');
  const incumbentNegative = /\b(?:not|no longer|former|previous|HELD|withdrawn|non-normative|background|rejected)\b/i.test(s);
  if (hasUnnegatedMatch(s, /\bincumbent\b/gi) && !incumbentNegative) issues.push('incumbent-adr-0017-approval');
  if (/\bADR[- ]?0017\b/i.test(s)
      && hasUnnegatedMatch(s, /\b(?:approved|authoritative|controlling|controls|supersedes|implementation authority)\b/gi)) {
    issues.push('incumbent-adr-0017-approval');
  }
  const etagNegative = /\b(?:withdrawn|not evidence|non-normative|HELD|rejected|not approved|no implementation authority)\b/i.test(s);
  const etagAffirmative = /\b(?:approved|authoritative|controlling|controls|supersedes|implementation authority|required|active|adopted|use[sd]?|using)\b/gi;
  if (/\bETag[- ]?v2\b/i.test(s) && (!etagNegative || hasUnnegatedMatch(s, etagAffirmative))) {
    issues.push('etag-v2-approval');
  }
  if (/\bgeneric (?:deletion|prepareDeletion|applyDeletion)/i.test(s)
      && hasUnnegatedMatch(s, /\b(?:approved|assigned|implement|expose|required|active)\b/gi)) {
    issues.push('generic-deletion-approval');
  }
  if (/\*\*REQ:\*\*\s*all\b/i.test(s) || /\bREQ-all\b/i.test(s)) issues.push('req-all');
  if (/result_expired/i.test(s)) issues.push('result-expired-machine-spelling');
  const machineMaximum = /\b(?:idempotencyMaxSeconds|jobResultMaxSeconds|realtimeReplayMaxSeconds|auditMaxSeconds)\b/gi;
  const machineMaximumNegative = /\b(?:not|no|never|prohibited|forbidden|removed|withdrawn|rejected)\b/i.test(s);
  const retentionMaximum = /(?:retention|idempotency|jobResult|replay|audit)/i.test(s)
    && /\b(?:maximum|maxSeconds|ceiling|cap)\b/i.test(s);
  const negativeMaximum = /\b(?:no maximum|no approved maximum|maximum is withdrawn|without a maximum|maximum is not approved)\b/i.test(s);
  const numericMaximum = /\b(?:maximum|maxSeconds|ceiling|cap)\b\s*(?:\*\*)?\s*(?:is|are|=|:|of|at)\s*(?:\*\*)?\s*\d/gi;
  const approvedMaximum = /\b(?:maximum\s+(?:is\s+)?approved|approved\s+maximum)\b/gi;
  const affirmativeMaximum = hasUnnegatedMatch(s, numericMaximum) || hasUnnegatedMatch(s, approvedMaximum);
  if ((hasUnnegatedMatch(s, machineMaximum) && !machineMaximumNegative)
      || (retentionMaximum && (!negativeMaximum || affirmativeMaximum))) {
    issues.push('retention-maximum');
  }
  if (/\bpresence\b[^.!?]*\b(?:follows?|uses?|may|can)\b[^.!?]*\b(?:configured|configurable)\b[^.!?]*\bretention\b/i.test(s)
      || /\bpresence\b[^.!?]*\bretention\b[^.!?]*\b(?:is|are)\s+configurable\b/i.test(s)) {
    issues.push('configurable-presence');
  }
  if (/\bfixtures?\b[^.!?]*\b(?:count|counts|constitute|provides?|proves?|is|are)\b[^.!?]*\b(?:completion|production)\b/i.test(s)
      && !/\b(?:never|not|no)\b/i.test(s)) {
    issues.push('fixture-only-completion');
  }
  if (/\binitial (?:logical[- ]manifest|manifest)\b|\blater regeneration\b|\bregenerated later\b/i.test(s)
      && !/\b(?:no|not|never|prohibited|removed)\b/i.test(s)) {
    issues.push('fixture-provenance');
  }
  if (/\bP1-002\b[^.!?]*\b(?:owns|implements)\b[^.!?]*\bAuditAppender\b/i.test(s)
      && hasUnnegatedMatch(s, /\b(?:owns|implements)\b/gi)) {
    issues.push('p1-002-appender-ownership');
  }
  if (/\blogout\b[^.!?]*\b(?:blocked|blocker|pending clarification)\b/i.test(s)
      && !/\b(?:not blocked|no longer blocked|resolved)\b/i.test(s)) {
    issues.push('resolved-logout-blocker');
  }
  return [...new Set(issues)];
}
function semanticTextIssues(text) {
  const issues = [];
  for (const line of text.split(/\r?\n/)) {
    const clauses = line.split(/(?:[.!?];?\s+|;\s*|\s+(?:but|yet)\s+|,\s*(?:but|yet|however),?\s+|\s+however,\s+)/i);
    for (const statement of clauses) {
      for (const code of semanticStatementIssues(statement)) issues.push(code);
    }
  }
  return [...new Set(issues)];
}

const semanticRejectionCases = [
  { name: 'incumbent-adr-0017-approval', text: 'ADR-0017 is the incumbent approved revision authority.', expected: 'incumbent-adr-0017-approval' },
  { name: 'etag-v2-approval', text: 'ETag-v2 is approved for snapshots.', expected: 'etag-v2-approval' },
  { name: 'etag-v2-combined-clause', text: 'ETag-v2 is withdrawn but ETag-v2 is approved for snapshots.', expected: 'etag-v2-approval' },
  { name: 'p2-015-task', text: 'P2-015 is assigned as a new task.', expected: 'forbidden-task-reference' },
  { name: 'p2-016-dependency', text: 'P2-011 depends on P2-016.', expected: 'forbidden-task-reference' },
  { name: 'fixture-only-completion', text: 'Fixtures alone count as completion evidence.', expected: 'fixture-only-completion' },
  { name: 'req-all', text: '**REQ:** all. **DEP:** none.', expected: 'req-all' },
  { name: 'result-expired-machine-spelling', text: 'Canonical JSON emits result_expired=true.', expected: 'result-expired-machine-spelling' },
  { name: 'retention-maximum', text: 'RETENTION maximum is 3,650 days.', expected: 'retention-maximum' },
  { name: 'retention-combined-clause', text: 'RETENTION has no maximum but RETENTION maximum is 3650 days', expected: 'retention-maximum' },
  { name: 'generic-deletion-approval', text: 'Generic deletion is approved for public routes.', expected: 'generic-deletion-approval' },
  { name: 'generic-deletion-combined-clause', text: 'Generic deletion is HELD but generic deletion is approved for snapshots.', expected: 'generic-deletion-approval' },
  { name: 'p1-002-appender-ownership', text: 'P1-002 owns AuditAppender implementation.', expected: 'p1-002-appender-ownership' },
  { name: 'p1-002-appender-combined-clause', text: 'P1-002 neither owns nor implements AuditAppender but P1-002 owns AuditAppender.', expected: 'p1-002-appender-ownership' },
  { name: 'configurable-presence', text: 'Presence follows configurable retention.', expected: 'configurable-presence' },
  { name: 'initial-manifest-fixtures', text: 'Initial logical-manifest fixtures may be used now and regenerated later.', expected: 'fixture-provenance' },
  { name: 'resolved-logout-blocker', text: 'Logout replay remains blocked pending clarification.', expected: 'resolved-logout-blocker' },
];
const semanticRejectionResults = [];
for (const testCase of semanticRejectionCases) {
  const actual = semanticTextIssues(testCase.text);
  const passed = actual.includes(testCase.expected);
  semanticRejectionResults.push({ name: testCase.name, expected: testCase.expected, actual, passed });
  if (!passed) addError('semantic-rejection-self-test-failed', { value: testCase.name, actual });
}
const semanticAcceptanceCases = [
  { name: 'etag-v2-legitimate-withdrawal', text: 'ETag-v2 is withdrawn and is not approved.' },
  { name: 'retention-legitimate-no-maximum', text: 'RETENTION has no maximum and no approved maximum.' },
  { name: 'generic-deletion-legitimate-hold', text: 'Generic deletion is HELD and not approved.' },
  { name: 'p1-002-legitimate-negative-ownership', text: 'P1-002 neither owns nor implements AuditAppender.' },
  { name: 'independent-legitimate-clauses', text: 'ETag-v2 is withdrawn but ETag-v1 is approved. RETENTION has no maximum but RETENTION minimum is 400 days.' },
];
const semanticAcceptanceResults = [];
for (const testCase of semanticAcceptanceCases) {
  const actual = semanticTextIssues(testCase.text);
  const passed = actual.length === 0;
  semanticAcceptanceResults.push({ name: testCase.name, actual, passed });
  if (!passed) addError('semantic-acceptance-self-test-failed', { value: testCase.name, actual });
}

const ownedDocumentsScanned = [];
if (!options.planOnly && !options.skipOwnedDocs) {
  for (const document of [
    { role: 'plan', file: planPath, text: planText },
    { role: 'addendum', file: addendumPath, text: addendumText },
  ]) {
    ownedDocumentsScanned.push({ role: document.role, file: document.file });
    for (const [index, line] of document.text.split(/\r?\n/).entries()) {
      for (const code of semanticTextIssues(line)) {
        addError('semantic-rejection', { file: document.file, line: index + 1, value: code });
      }
    }
  }

  // Each rule is anchored to a complete addendum line; contradictory clauses
  // are independently rejected above rather than rewarded for verbosity.
  const addendumLines = addendumText.split(/\r?\n/);
  const requiredAddendumRules = [
    ['controlling-adrs', /ADR-0019 is controlling\. ADR-0017 is non-normative background until reissued/],
    ['coordinator-deletion-hold', /HELD by coordinator decision/],
    ['preserved-p2-007-delete', /P2-007 environment-local `deleteTranslation`/],
    ['exact-byte-etag', /Exact-byte ETag algorithm v1/],
    ['actual-bytes-and-reorder', /actual response bytes/],
    ['reorder-200', /200 with the new coherent body\/revision/],
    ['current-validator-304', /current validator may receive \*\*304\*\*/],
    ['withdrawn-v2-not-evidence', /Withdrawn v2 fixtures are not evidence/],
    ['canonical-result-field', /\*\*`resultExpired`\*\*/],
    ['retention-minimums', /400-day minimum\/default/],
    ['retention-no-maximum', /\*\*no maximum\*\*/],
    ['retention-4000', /\*\*4,000-day\*\*/],
    ['retention-order-and-boundaries', /idempotencySeconds >= jobResultSeconds/],
    ['equal-instant-410', /instants are equal/],
    ['ephemeral-presence', /\*\*Presence is ephemeral:\*\*/],
    ['profile-sha', /1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34/],
    ['profile-operation-digest', /2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc/],
    ['corrected-load-totals', /3,420,000 namespace reads/],
    ['write-coverage', /\*\*no repeats\*\*/],
    ['all-locales-separate-coverage', /\*\*all 20 locales\*\*/],
    ['recovery-states', /`running`, `completed`, `recovery_required`, and `aborted`/],
    ['noop-event', /`noop: true`/],
    ['config-aliases', /I18N_HTTP__ADDR/],
    ['adoption-pending', /adoption pending and not currently present in `go\.mod`/],
    ['deletion-rejected-boundary', /after impact computation/],
    ['direct-reference-grants', /direct-reference grant matrix applies/],
    ['clt005-only-blocker', /Only the affected P2-011 CLT-005 device\/token flows remain blocked/],
    ['unrelated-work-not-blocked', /Native builds and unrelated translation commands are not blocked/],
  ];
  for (const [name, pattern] of requiredAddendumRules) {
    if (!addendumLines.some((line) => pattern.test(line))) {
      addError('missing-controlling-rule', { value: name });
    }
  }
}

// Optional ADR catalog check is explicitly requested; no ADR prose is treated
// as plan authority and no ADR file is modified by this validator.
const adrCatalogIssues = [];
if (options.adrDir && !options.planOnly) {
  const adrDir = path.resolve(options.adrDir);
  for (const name of fs.readdirSync(adrDir).filter((file) => file.endsWith('.md')).sort()) {
    const text = fs.readFileSync(path.join(adrDir, name), 'utf8');
    for (const [index, line] of text.split(/\r?\n/).entries()) {
      const match = line.match(/^- \*\*Requirements:\*\*\s*(.*)$/);
      if (!match) continue;
      for (const id of match[1].match(/\bP\d+-\d+\b/g) || []) {
        adrCatalogIssues.push({ code: 'task-id-in-adr-requirements', file: name, line: index + 1, value: id });
      }
      for (const id of match[1].match(/[A-Z]+-\d{3}/g) || []) {
        if (!requirementSeen.has(id)) adrCatalogIssues.push({ code: 'unknown-adr-requirement', file: name, line: index + 1, value: id });
      }
    }
  }
  for (const issue of adrCatalogIssues) addError(issue.code, issue);
}

let verificationEvidence = {status: 'NOT_REQUESTED'};
if (verificationRequested || negativeEvidenceRequested) {
  const verificationErrors = [];
  if (!verificationRequested) {
    verificationErrors.push({
      code: 'verification-evidence-required',
      message: '--negative-evidence requires an explicit --verification report',
    });
  } else if (options.planOnly || options.skipOwnedDocs) {
    verificationErrors.push({
      code: 'verification-evidence-required',
      message: '--verification requires the full plan, specification, and addendum scan; --plan-only/--skip-owned-docs cannot validate current evidence hashes',
    });
  } else {
    const rootDir = path.resolve(__dirname, '..');
    const checked = verificationLib.checkVerificationEvidence({
      rootDir,
      planFile: planPath,
      specFile: specPath,
      addendumFile: addendumPath,
      validatorFile: __filename,
      verificationLibraryFile: path.join(rootDir, 'scripts', 'phase-gate', 'verification-lib.cjs'),
      wrapperFile: path.join(rootDir, 'scripts', 'traceability-check.sh'),
      testHarnessFile: path.join(rootDir, 'scripts', 'phase-gate', 'tests', 'traceability-validation-test.cjs'),
      verificationFile: path.resolve(options.verification),
      negativeEvidenceFile: path.resolve(options.negativeEvidence),
    }, verificationErrors, {planSha256, specificationSha256, addendumSha256});
    verificationEvidence = checked || {status: 'FAIL'};
  }
  if (verificationEvidence.status === 'NOT_REQUESTED') verificationEvidence = {status: 'FAIL'};
  if (verificationErrors.length > 0 && verificationEvidence.status !== 'FAIL') verificationEvidence.status = 'FAIL';
  errors.push(...verificationErrors);
}

const checkedTaskIds = taskOrder.filter((id) => tasks.get(id).checked);
const result = {
  status: errors.length === 0 ? 'PASS' : 'FAIL',
  plan: planPath,
  specification: specPath,
  addendum: options.planOnly || options.skipOwnedDocs ? null : addendumPath,
  verification: path.resolve(options.verification),
  verificationRequested,
  verificationEvidence,
  inputHashes: {planSha256, specificationSha256, addendumSha256},
  taskCount: tasks.size,
  requirementCount: requirementIds.length,
  dependencyEdgeCount,
  catalogInvariants: {
    tasks: {expected: EXPECTED_TASK_COUNT, actual: tasks.size, passed: tasks.size === EXPECTED_TASK_COUNT},
    requirements: {expected: EXPECTED_REQUIREMENT_COUNT, actual: requirementIds.length, passed: requirementIds.length === EXPECTED_REQUIREMENT_COUNT},
    dependencyEdges: {expected: EXPECTED_DEPENDENCY_EDGE_COUNT, actual: dependencyEdgeCount, passed: dependencyEdgeCount === EXPECTED_DEPENDENCY_EDGE_COUNT},
  },
  checkedTaskCount: checkedTaskIds.length,
  checkedTaskIds,
  taskEvidence: taskEvidenceStatus,
  cycleCount: cycles.length,
  cycles,
  uncoveredRequirements,
  directCoveredRequirementCount: directCovered.size,
  scopeOnlyRequirements: requirementIds.filter((id) => !directCovered.has(id) && requirementManifest[id].scopedTasks.length > 0),
  requirementManifestSha256,
  requirementManifest,
  scopeManifest,
  semanticRejectionCaseCount: semanticRejectionCases.length,
  semanticRejectionCasesPassed: semanticRejectionResults.filter((value) => value.passed).length,
  semanticRejectionResults,
  semanticAcceptanceCaseCount: semanticAcceptanceCases.length,
  semanticAcceptanceCasesPassed: semanticAcceptanceResults.filter((value) => value.passed).length,
  semanticAcceptanceResults,
  ownedDocumentsScanned,
  adrCatalogIssueCount: adrCatalogIssues.length,
  errorCount: errors.length,
  errors,
  warningCount: warnings.length,
  warnings,
};
console.log(JSON.stringify(result, null, 2));
process.exitCode = result.status === 'PASS' ? 0 : 1;
