#!/usr/bin/env node
'use strict';

// Read-only verification helpers shared by traceability-check.sh and 0.sh.
// The plan owner's validator remains a separate, required invocation.  This
// file deliberately does not edit plans, checkboxes, ADRs, or summaries.

const fs = require('fs');
const path = require('path');
const crypto = require('crypto');

const PROFILE_SHA256 = '1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34';
const OPERATION_SHA256 = '2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc';
const REQUIREMENT_COUNT = 78;
const TASK_COUNT = 102;
const DEPENDENCY_EDGE_COUNT = 244;
const TASK_EVIDENCE_SCHEMA = 'i18n.task-evidence.v2';
const ENVELOPE_SCHEMA = 'i18n.verification-result.v1';
const VERIFICATION_EVIDENCE_SCHEMA = 'i18n.plan-traceability-verification.v1';
const NEGATIVE_EVIDENCE_SCHEMA = 'i18n.plan-traceability-negative-evidence.v1';
const requirementPattern = /^[A-Z][A-Z0-9]*-\d{3}$/;
const taskPattern = /^P\d+-\d+$/;
const sha256Pattern = /^[a-f0-9]{64}$/;
const runIdPattern = /^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$/;
const envelopeKinds = new Set(['conformance', 'e2e', 'benchmark', 'security', 'restore-drill', 'phase-gate', 'traceability-check']);
const executionKinds = new Set(['conformance', 'e2e', 'benchmark', 'security', 'restore-drill']);

function issue(errors, code, message, details = {}) {
  errors.push({code, message, ...details});
}

function readText(file, errors, code = 'read-failed') {
  try {
    return fs.readFileSync(file, 'utf8');
  } catch (error) {
    issue(errors, code, `cannot read ${file}: ${error.message}`, {file});
    return null;
  }
}

function readJSON(file, errors, code = 'invalid-json') {
  const text = readText(file, errors, code);
  if (text === null) return null;
  try {
    return JSON.parse(text);
  } catch (error) {
    issue(errors, code, `cannot decode ${file}: ${error.message}`, {file});
    return null;
  }
}

function sha256Text(text) {
  return crypto.createHash('sha256').update(text, 'utf8').digest('hex');
}

function sha256File(file) {
  return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');
}

function fileEvidence(file, role) {
  const stat = fs.statSync(file);
  if (!stat.isFile()) throw new Error(`${file} is not a regular file`);
  return {path: path.resolve(file), role, bytes: stat.size, sha256: sha256File(file)};
}

function unique(values) {
  return [...new Set(values)];
}

function specificationIDs(text, errors) {
  const ids = [];
  const seen = new Set();
  if (text === null) return ids;
  for (const [index, line] of text.split(/\r?\n/).entries()) {
    const match = line.match(/^\s*-\s+\*\*([A-Z][A-Z0-9]*-\d{3})\s+(?:—|–|-)/);
    if (!match) continue;
    const id = match[1];
    if (seen.has(id)) issue(errors, 'duplicate-specification-requirement', `duplicate specification ID ${id}`, {line: index + 1, value: id});
    seen.add(id);
    ids.push(id);
  }
  return ids;
}

function parseRequirementCatalog(rawValue, known, errors, context) {
  let raw = String(rawValue || '').trim();
  raw = raw.split(';')[0].trim().replace(/\.$/, '').trim();
  const result = [];
  if (!raw || raw === 'none') return result;
  for (const match of raw.matchAll(/\bP\d+-\d+\b/g)) {
    issue(errors, 'task-id-in-requirement-catalog', `${context} contains task-shaped ID ${match[0]}`, {context, value: match[0]});
  }
  for (let entry of raw.split(',')) {
    entry = entry.trim().replace(/\.$/, '').trim();
    if (!entry) {
      issue(errors, 'invalid-requirement-catalog-entry', `${context} contains an empty requirement entry`, {context});
      continue;
    }
    const range = entry.match(/^([A-Z][A-Z0-9]*)-(\d{3})\s*[–—-]\s*(?:\1-)?(\d{3})$/);
    if (range) {
      const first = Number(range[2]);
      const last = Number(range[3]);
      if (last < first || last - first > 999) {
        issue(errors, 'invalid-requirement-range', `${context} has invalid range ${entry}`, {context, value: entry});
        continue;
      }
      for (let number = first; number <= last; number += 1) {
        const id = `${range[1]}-${String(number).padStart(3, '0')}`;
        if (!known.has(id)) issue(errors, 'unknown-requirement', `${context} references unknown ${id}`, {context, value: id});
        result.push(id);
      }
      continue;
    }
    if (!requirementPattern.test(entry)) {
      issue(errors, 'invalid-requirement-catalog-entry', `${context} has invalid requirement entry ${entry}`, {context, value: entry});
      continue;
    }
    if (!known.has(entry)) issue(errors, 'unknown-requirement', `${context} references unknown ${entry}`, {context, value: entry});
    result.push(entry);
  }
  const duplicates = result.filter((id, index) => result.indexOf(id) !== index);
  for (const id of unique(duplicates)) issue(errors, 'duplicate-requirement-link', `${context} repeats ${id}`, {context, value: id});
  return result;
}

function field(line, name, following) {
  const marker = `**${name}:**`;
  const start = line.indexOf(marker);
  if (start < 0) return null;
  const rest = line.slice(start + marker.length);
  let end = rest.length;
  for (const next of following) {
    const nextMarker = `**${next}:**`;
    const position = rest.indexOf(nextMarker);
    if (position >= 0 && position < end) end = position;
  }
  return rest.slice(0, end).trim().replace(/\.$/, '').trim();
}

function parsePlan(text, known, errors, options = {}) {
  const tasks = new Map();
  const order = [];
  let currentPhase = null;
  if (text === null) return {tasks, order, currentPhase};
  for (const [index, line] of text.split(/\r?\n/).entries()) {
    const phaseMatch = line.match(/^##\s+\d+\.\s+Phase\s+(\d+):/);
    if (phaseMatch) currentPhase = Number(phaseMatch[1]);
    const match = line.match(/^- \[([ xX])\] \*\*(P\d+-\d+)\s+(?:—|–|-)/);
    if (!match) continue;
    const id = match[2];
    const lineNumber = index + 1;
    if (tasks.has(id)) {
      issue(errors, 'duplicate-task', `duplicate task ${id}`, {task: id, line: lineNumber});
      continue;
    }
    const reqText = field(line, 'REQ', ['SCOPE', 'DEP', 'Area', 'Done when', 'Verify']);
    const depText = field(line, 'DEP', ['Area', 'Done when', 'Verify']);
    const scopeText = field(line, 'SCOPE', ['DEP', 'Area', 'Done when', 'Verify']);
    if (reqText === null || depText === null) {
      if (!options.forPhase || id.startsWith(`P${options.forPhase}-`)) {
        issue(errors, 'malformed-task', `${id} lacks REQ or DEP`, {task: id, line: lineNumber});
      }
      continue;
    }
    const required = parseRequirementCatalog(reqText, known, errors, `${id} REQ`);
    const dependencies = depText === 'none' ? [] : depText.split(/[\s,+]+/).filter(Boolean);
    for (const dependency of dependencies) {
      if (!taskPattern.test(dependency)) issue(errors, 'invalid-dependency', `${id} has invalid dependency ${dependency}`, {task: id, value: dependency});
    }
    const task = {
      id, line: lineNumber, lineText: line, checked: match[1].toLowerCase() === 'x',
      phase: Number(id.slice(1, id.indexOf('-'))), reqText, required: unique(required),
      depText, dependencies, scopeText: scopeText || '',
      verifyText: field(line, 'Verify', []) || '',
    };
    if (currentPhase !== null && task.phase !== currentPhase && (!options.forPhase || id.startsWith(`P${options.forPhase}-`))) {
      issue(errors, 'task-phase-mismatch', `${id} is under phase ${currentPhase}`, {task: id, expected: currentPhase, actual: task.phase});
    }
    tasks.set(id, task);
    order.push(id);
  }
  return {tasks, order, currentPhase};
}

function checkGraph(parsed, known, errors, options = {}) {
  const {tasks, order} = parsed;
  for (const id of order) {
    const task = tasks.get(id);
    const seen = new Set();
    for (const dependency of task.dependencies) {
      if (seen.has(dependency)) issue(errors, 'duplicate-dependency', `${id} repeats dependency ${dependency}`, {task: id, value: dependency});
      seen.add(dependency);
      if (!taskPattern.test(dependency)) continue;
      if (!tasks.has(dependency)) issue(errors, 'unknown-dependency', `${id} depends on unknown ${dependency}`, {task: id, value: dependency});
      else if (dependency === id) issue(errors, 'self-dependency', `${id} depends on itself`, {task: id, value: dependency});
      else if (tasks.get(dependency).phase > task.phase) issue(errors, 'forward-phase-dependency', `${id} depends on later-phase ${dependency}`, {task: id, value: dependency});
    }
  }
  const state = new Map();
  const stack = [];
  const cycles = [];
  function visit(id) {
    if (state.get(id) === 2) return;
    if (state.get(id) === 1) {
      const start = stack.indexOf(id);
      cycles.push([...stack.slice(start), id]);
      return;
    }
    state.set(id, 1);
    stack.push(id);
    const task = tasks.get(id);
    if (task) for (const dependency of task.dependencies) if (tasks.has(dependency)) visit(dependency);
    stack.pop();
    state.set(id, 2);
  }
  for (const id of order) visit(id);
  for (const cycle of cycles) issue(errors, 'dependency-cycle', `dependency cycle: ${cycle.join(' -> ')}`, {cycle});

  let coverage = {direct: [], scoped: [], scopeOnly: [], uncovered: []};
  if (!options.forPhase) {
    // SCOPE describes generated certification membership; it never satisfies a
    // task's direct REQ coverage obligation.
    const direct = new Set();
    const scoped = new Set();
    for (const id of order) {
      const task = tasks.get(id);
      for (const requirement of task.required) direct.add(requirement);
      const scope = task.scopeText.toLowerCase();
      if (scope === 'all-requirements') for (const requirement of known) scoped.add(requirement);
      if (scope === 'functional-requirements') {
        for (const requirement of known) if (/^(?:DOM|AUTH|API|DFF|TR|RT|CLT)-/.test(requirement)) scoped.add(requirement);
      }
    }
    const uncovered = [...known].filter((requirement) => !direct.has(requirement)).sort();
    for (const requirement of uncovered) {
      issue(errors, 'uncovered-requirement', `requirement ${requirement} has no direct task REQ link; SCOPE membership does not count`, {value: requirement});
    }
    coverage = {
      direct: [...direct].sort(),
      scoped: [...scoped].sort(),
      scopeOnly: [...scoped].filter((requirement) => !direct.has(requirement)).sort(),
      uncovered,
    };
  }
  return {cycles, coverage};
}

function adrCatalogCheck(adrDir, known, errors) {
  let files = [];
  function walk(directory) {
    let entries;
    try {
      entries = fs.readdirSync(directory, {withFileTypes: true});
    } catch (error) {
      issue(errors, 'adr-directory-missing', `cannot read ADR directory ${directory}: ${error.message}`, {file: directory});
      return;
    }
    for (const entry of entries) {
      const file = path.join(directory, entry.name);
      if (entry.isDirectory()) walk(file);
      else if (entry.isFile() && entry.name.endsWith('.md')) files.push(file);
    }
  }
  walk(adrDir);
  files = files.sort();
  for (const file of files) {
    const text = readText(file, errors, 'adr-read-failed');
    if (text === null) continue;
    for (const [index, line] of text.split(/\r?\n/).entries()) {
      const match = line.match(/^-\s+\*\*Requirements:\*\*\s*(.*)$/);
      if (match) parseRequirementCatalog(match[1], known, errors, `${path.basename(file)}:${index + 1} Requirements`);
    }
  }
  return files;
}

function evidenceMap(evidenceFile, taskEvidenceDir, errors) {
  const map = new Map();
  function add(id, entry, source, manifest) {
    if (!taskPattern.test(id)) {
      issue(errors, 'unsafe-checked-task-identity', `task evidence has invalid task identity ${id}`, {file: source, value: id});
      return;
    }
    if (map.has(id)) {
      issue(errors, 'duplicate-task-evidence', `duplicate task evidence for ${id}`, {task: id, file: source});
      return;
    }
    map.set(id, {entry, source, manifest, baseDir: path.dirname(source)});
  }
  if (evidenceFile) {
    if (!fs.existsSync(evidenceFile)) {
      issue(errors, 'task-evidence-manifest-missing', `task evidence manifest is missing: ${evidenceFile}`, {file: evidenceFile});
    } else {
      const value = readJSON(evidenceFile, errors, 'invalid-task-evidence-manifest');
      if (value !== null) {
        if (!value || typeof value !== 'object' || Array.isArray(value) || value.schemaVersion !== TASK_EVIDENCE_SCHEMA || !Array.isArray(value.tasks)) {
          issue(errors, 'unsupported-task-evidence-schema', `task evidence manifest must use ${TASK_EVIDENCE_SCHEMA} with a tasks array`, {file: evidenceFile});
        } else {
          for (const entry of value.tasks) {
            if (!entry || typeof entry !== 'object' || Array.isArray(entry)) {
              issue(errors, 'invalid-task-evidence', 'every task evidence entry must be an object', {file: evidenceFile});
              continue;
            }
            add(String(entry.taskId || ''), entry, evidenceFile, value);
          }
        }
      }
    }
  }
  if (taskEvidenceDir) {
    if (!fs.existsSync(taskEvidenceDir)) {
      issue(errors, 'task-evidence-directory-missing', `task evidence directory is missing: ${taskEvidenceDir}`, {file: taskEvidenceDir});
    } else {
      for (const name of fs.readdirSync(taskEvidenceDir).filter((entry) => /^P\d+-\d+\.json$/.test(entry)).sort()) {
        const id = name.slice(0, -5);
        const file = path.join(taskEvidenceDir, name);
        const entry = readJSON(file, errors, 'invalid-task-evidence');
        if (entry && typeof entry === 'object' && !Array.isArray(entry)) add(id, entry, file, null);
      }
    }
  }
  return map;
}

function artifactList(entry) {
  return Array.isArray(entry.artifacts) ? entry.artifacts : [];
}

function suiteList(entry) {
  return Array.isArray(entry.suites) ? entry.suites : [];
}

function publicationOnly(value) {
  const text = value && typeof value === 'object' ? String(value.path || '') : '';
  return /(?:^|\/)docs\/(?:adr|contract\/fixtures)(?:\/|$)/.test(text.replace(/\\/g, '/'));
}

function sameArray(actual, expected) {
  return Array.isArray(actual) && actual.length === expected.length && actual.every((value, index) => value === expected[index]);
}

function validRunId(value) {
  return typeof value === 'string' && runIdPattern.test(value);
}

function taskRecordDigest(task, planSha256, specificationSha256) {
  const rawVerify = task.verifyText !== undefined ? task.verifyText : task.verify || '';
  const verifyText = String(rawVerify).trim().replace(/\.$/, '').trim();
  return sha256Text(JSON.stringify({
    taskId: task.id,
    planSha256,
    specificationSha256,
    requirements: task.required,
    dependencies: task.dependencies,
    taskLineSha256: sha256Text(task.lineText || ''),
    verifySha256: sha256Text(verifyText),
  }));
}

function evidencePath(reference, baseDir) {
  return path.isAbsolute(reference) ? path.normalize(reference) : path.resolve(baseDir, reference);
}

function regularFileHash(file) {
  const stat = fs.lstatSync(file);
  if (!stat.isFile()) throw new Error('not a regular file (symbolic links are not accepted)');
  return {bytes: stat.size, sha256: sha256File(file)};
}

function expectEvidenceValue(errors, code, actual, expected, message, details) {
  if (actual !== expected) issue(errors, code, message, {...details, expected, actual});
}

function fileHashOrIssue(file, errors, code = 'verification-evidence-required') {
  try {
    return regularFileHash(file).sha256;
  } catch (error) {
    issue(errors, code, `required verification evidence is missing or not a regular file: ${file}: ${error.message}`, {file});
    return '';
  }
}

function checkVerificationEvidence(options, errors, current = {}) {
  const initialErrorCount = errors.length;
  if (!options.verificationFile || !options.negativeEvidenceFile) {
    issue(errors, 'verification-evidence-required', 'verification evidence requires both --verification and --negative-evidence repository files', {});
    return null;
  }
  const reportPath = path.resolve(options.verificationFile);
  const negativePath = path.resolve(options.negativeEvidenceFile);
  const reportText = readText(reportPath, errors, 'verification-evidence-required');
  if (reportText === null) return null;
  const match = reportText.match(/<!--\s*plan-traceability-evidence\s*([\s\S]*?)-->/);
  if (!match) {
    issue(errors, 'verification-evidence-required', 'verification report lacks a plan-traceability-evidence JSON block', {file: reportPath});
    return null;
  }
  let declared;
  try { declared = JSON.parse(match[1].trim()); } catch (error) {
    issue(errors, 'invalid-verification-evidence', `verification evidence block is not valid JSON: ${error.message}`, {file: reportPath});
    return null;
  }
  const negative = readJSON(negativePath, errors, 'invalid-negative-evidence');
  if (!declared || typeof declared !== 'object' || Array.isArray(declared)) {
    issue(errors, 'invalid-verification-evidence', 'verification evidence block must be an object', {file: reportPath});
    return null;
  }
  expectEvidenceValue(errors, 'invalid-verification-evidence', declared.schemaVersion, VERIFICATION_EVIDENCE_SCHEMA, 'verification evidence schema is invalid', {file: reportPath});
  expectEvidenceValue(errors, 'invalid-verification-evidence', declared.status, 'PASS', 'verification evidence status must be PASS for current static checks only', {file: reportPath});
  const actual = {
    planSha256: current.planSha256 || fileHashOrIssue(options.planFile, errors),
    specificationSha256: current.specificationSha256 || fileHashOrIssue(options.specFile, errors),
    addendumSha256: current.addendumSha256 || fileHashOrIssue(options.addendumFile, errors),
    validatorSha256: fileHashOrIssue(options.validatorFile, errors),
    verificationLibrarySha256: fileHashOrIssue(options.verificationLibraryFile, errors),
    wrapperSha256: fileHashOrIssue(options.wrapperFile, errors),
    testHarnessSha256: fileHashOrIssue(options.testHarnessFile, errors),
    negativeEvidenceSha256: fileHashOrIssue(negativePath, errors),
    verificationSha256: fileHashOrIssue(reportPath, errors),
  };
  for (const key of ['planSha256', 'specificationSha256', 'addendumSha256', 'validatorSha256', 'verificationLibrarySha256', 'wrapperSha256', 'negativeEvidenceSha256']) {
    expectEvidenceValue(errors, 'verification-hash-mismatch', declared[key], actual[key], `verification report ${key} is stale or missing`, {file: reportPath, field: key});
  }
  const declaredNegativePath = typeof declared.negativeEvidencePath === 'string'
    ? path.resolve(options.rootDir || process.cwd(), declared.negativeEvidencePath)
    : '';
  expectEvidenceValue(errors, 'verification-evidence-path-mismatch', declaredNegativePath, negativePath, 'verification report points to different negative evidence', {file: reportPath});
  if (!negative || typeof negative !== 'object' || Array.isArray(negative)) {
    issue(errors, 'invalid-negative-evidence', 'retained negative evidence must be a JSON object', {file: negativePath});
    return {...actual, status: 'FAIL'};
  }
  expectEvidenceValue(errors, 'invalid-negative-evidence', negative.schemaVersion, NEGATIVE_EVIDENCE_SCHEMA, 'negative evidence schema is invalid', {file: negativePath});
  expectEvidenceValue(errors, 'invalid-negative-evidence', negative.status, 'PASS', 'retained negative evidence did not pass', {file: negativePath});
  for (const key of ['planSha256', 'specificationSha256', 'addendumSha256', 'validatorSha256', 'verificationLibrarySha256', 'wrapperSha256', 'testHarnessSha256']) {
    expectEvidenceValue(errors, 'negative-evidence-hash-mismatch', negative[key], actual[key], `retained negative evidence ${key} is stale or missing`, {file: negativePath, field: key});
  }
  if (JSON.stringify(negative).includes('/tmp/')) {
    issue(errors, 'non-reproducible-negative-evidence', 'retained negative evidence must not depend on mutable /tmp paths', {file: negativePath});
  }
  for (const [resultKey, countKey, passedKey] of [
    ['rejectionResults', 'rejectionCaseCount', 'rejectionCasesPassed'],
    ['acceptanceResults', 'acceptanceCaseCount', 'acceptanceCasesPassed'],
    ['supplementalResults', 'supplementalCaseCount', 'supplementalCasesPassed'],
  ]) {
    const results = negative[resultKey];
    if (!Array.isArray(results) || results.length === 0 || results.some((result) => !result || result.passed !== true)) {
      issue(errors, 'invalid-negative-evidence', `retained negative evidence ${resultKey} must be nonempty and every case must have passed=true`, {file: negativePath});
      continue;
    }
    expectEvidenceValue(errors, 'invalid-negative-evidence', negative[countKey], results.length, `negative evidence ${countKey} does not match ${resultKey}`, {file: negativePath});
    expectEvidenceValue(errors, 'invalid-negative-evidence', negative[passedKey], results.filter((result) => result.passed === true).length, `negative evidence ${passedKey} does not match ${resultKey}`, {file: negativePath});
  }
  for (const result of Array.isArray(negative.rejectionResults) ? negative.rejectionResults : []) {
    if (result.exitCode !== 1 || result.status !== 'FAIL' || !Array.isArray(result.matchingErrorCodes) || !result.matchingErrorCodes.includes(result.expected)) {
      issue(errors, 'invalid-negative-evidence', `rejection case ${result.name || 'unnamed'} lacks its expected FAIL identity`, {file: negativePath, value: result.name});
    }
  }
  return {...actual, status: errors.length === initialErrorCount ? 'PASS' : 'FAIL', declared, negativeEvidencePath: negativePath};
}

function verifyReferenceAuthorizes(verifyRef, kind, suite) {
  const reference = String(verifyRef || '').trim().replace(/^`|`$/g, '');
  const escape = (value) => String(value).replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const name = escape(kind);
  const selector = escape(suite);
  let pattern;
  if (['conformance', 'e2e', 'benchmark', 'security'].includes(kind)) {
    pattern = new RegExp(`(?:make\\s+${name}\\s+SUITE=${selector}|run-suite\\.sh\\s+${name}\\s+${selector})(?=$|\\s)`);
  } else if (kind === 'restore-drill') {
    pattern = new RegExp(`(?:make\\s+restore-drill\\s+BACKEND=${selector}|run-suite\\.sh\\s+restore-drill\\s+${selector})(?=$|\\s)`);
  } else if (kind === 'phase-gate') {
    pattern = new RegExp(`(?:make\\s+phase-gate\\s+PHASE=${selector}|run-suite\\.sh\\s+phase-gate\\s+${selector}|scripts/phase-gate/${selector}\\.sh)(?=$|\\s)`);
  } else if (kind === 'traceability-check' && suite === 'traceability-check') {
    pattern = /(?:make\s+traceability-check|run-suite\.sh\s+traceability-check(?:\s+traceability-check)?)(?=$|\s)/;
  } else {
    return false;
  }
  return pattern.test(reference);
}

function validTimestamp(value) {
  return typeof value === 'string' && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z$/.test(value) && Number.isFinite(Date.parse(value));
}

function meaningfulObject(value) {
  return Boolean(value && typeof value === 'object' && !Array.isArray(value) && Object.keys(value).length > 0);
}

function validateBackendLegs(envelope, errors, taskID, file) {
  const legs = envelope.backends;
  if (!Array.isArray(legs)) {
    issue(errors, 'invalid-suite-backends', `${taskID} suite backends must be an array`, {task: taskID, file});
    return;
  }
  const seen = new Set();
  for (const [index, leg] of legs.entries()) {
    const at = `backends[${index}]`;
    if (!leg || typeof leg !== 'object' || Array.isArray(leg) || typeof leg.backend !== 'string' || !leg.backend.trim()) {
      issue(errors, 'invalid-suite-backends', `${taskID} ${at} lacks a backend identity`, {task: taskID, file});
      continue;
    }
    if (seen.has(leg.backend)) issue(errors, 'invalid-suite-backends', `${taskID} repeats backend ${leg.backend}`, {task: taskID, file});
    seen.add(leg.backend);
    if (/synthetic|not-a-backend/i.test(leg.backend) || leg.status !== 'passed' || leg.error) {
      issue(errors, 'invalid-suite-backend-outcome', `${taskID} ${at} is not a coherent passed leg`, {task: taskID, file, backend: leg.backend});
    }
    const result = leg.result;
    if (!meaningfulObject(result) || result.real_backend !== true || result.execution !== 'ran' || result.exitCode !== 0 || result.synthetic === true) {
      issue(errors, 'invalid-suite-backend-evidence', `${taskID} ${at} requires real_backend=true, execution=ran, exitCode=0, and meaningful result evidence`, {task: taskID, file, backend: leg.backend});
    }
  }
  const backends = [...seen].sort();
  if (envelope.kind === 'conformance' || envelope.kind === 'phase-gate') {
    if (legs.length !== 2 || backends.join(',') !== 'postgres,sqlite') {
      issue(errors, 'real-dual-backend-required', `${taskID} ${envelope.kind} suite requires exactly one real passed sqlite and postgres leg`, {task: taskID, file});
    }
  } else if (envelope.kind === 'restore-drill') {
    if (legs.length !== 1 || backends[0] !== envelope.suite) {
      issue(errors, 'invalid-suite-backends', `${taskID} restore-drill suite must have exactly its named real backend`, {task: taskID, file});
    }
  } else if (['benchmark', 'security', 'e2e'].includes(envelope.kind) && legs.length === 0) {
    issue(errors, 'real-backend-required', `${taskID} ${envelope.kind} suite requires at least one real passed backend`, {task: taskID, file});
  } else if (envelope.kind === 'traceability-check' && legs.length !== 0) {
    issue(errors, 'invalid-suite-backends', `${taskID} static traceability evidence must not claim backend legs`, {task: taskID, file});
  }
}

function validateSuiteEnvelope(task, suite, wrapped, errors, context, expectedDigest) {
  const id = task.id;
  const file = wrapped.source;
  if (!suite || typeof suite !== 'object' || Array.isArray(suite)) {
    issue(errors, 'invalid-suite-evidence', `${id} suite evidence must be an object`, {task: id, file});
    return null;
  }
  const details = {task: id, file};
  for (const key of ['kind', 'suite', 'envelopePath', 'sha256', 'runId', 'verifyRef']) {
    if (typeof suite[key] !== 'string' || !suite[key].trim()) issue(errors, 'missing-suite-evidence', `${id} suite lacks ${key}`, details);
  }
  if (typeof suite.envelopePath !== 'string' || !suite.envelopePath || !sha256Pattern.test(String(suite.sha256 || ''))) {
    issue(errors, 'missing-suite-evidence-hash', `${id} suite requires envelopePath and a SHA-256`, details);
    return null;
  }
  expectEvidenceValue(errors, 'suite-task-identity-mismatch', suite.taskId, id, `${id} suite taskId does not match`, details);
  expectEvidenceValue(errors, 'suite-run-id-mismatch', suite.runId, context.runId, `${id} suite runId does not match the supplied run`, details);
  expectEvidenceValue(errors, 'suite-plan-hash-mismatch', suite.planSha256, context.planSha256, `${id} suite plan hash is stale`, details);
  expectEvidenceValue(errors, 'suite-specification-hash-mismatch', suite.specificationSha256, context.specificationSha256, `${id} suite specification hash is stale`, details);
  expectEvidenceValue(errors, 'suite-task-record-hash-mismatch', suite.taskRecordSha256, expectedDigest, `${id} suite task-record hash is stale`, details);
  if (!sameArray(suite.dependencies, task.dependencies)) issue(errors, 'suite-task-dependencies-mismatch', `${id} suite DEP catalog does not match the current task`, details);
  if (!Array.isArray(suite.requirements) || new Set(suite.requirements).size !== suite.requirements.length || suite.requirements.some((requirement) => !task.required.includes(requirement))) {
    issue(errors, 'suite-task-requirements-mismatch', `${id} suite requirements must be a unique subset of current task REQ IDs`, details);
  }
  const verifyText = task.verifyText !== undefined ? task.verifyText : task.verify || '';
  if (typeof suite.verifyRef !== 'string' || !verifyText.includes(suite.verifyRef) || !verifyReferenceAuthorizes(suite.verifyRef, suite.kind, suite.suite)) {
    issue(errors, 'task-suite-not-authorized', `${id} suite kind/suite is not authorized by an exact Verify command reference`, {...details, verifyRef: suite.verifyRef, kind: suite.kind, suite: suite.suite});
  }

  const envelopePath = evidencePath(suite.envelopePath, wrapped.baseDir);
  let actualHash;
  try {
    actualHash = regularFileHash(envelopePath).sha256;
  } catch (error) {
    issue(errors, 'missing-suite-evidence', `${id} suite envelope is missing or not a regular file: ${envelopePath}: ${error.message}`, {...details, file: envelopePath});
    return null;
  }
  if (actualHash !== suite.sha256) {
    issue(errors, 'suite-evidence-hash-mismatch', `${id} suite envelope hash does not match ${envelopePath}`, {...details, file: envelopePath, expected: suite.sha256, actual: actualHash});
    return null;
  }
  let envelope;
  try { envelope = JSON.parse(fs.readFileSync(envelopePath, 'utf8')); } catch (error) {
    issue(errors, 'invalid-suite-envelope', `${id} suite envelope is not valid JSON: ${error.message}`, {...details, file: envelopePath});
    return null;
  }
  if (!envelope || typeof envelope !== 'object' || Array.isArray(envelope)) {
    issue(errors, 'invalid-suite-envelope', `${id} suite envelope must be an object`, {...details, file: envelopePath});
    return null;
  }
  const envelopeDetails = {...details, file: envelopePath};
  expectEvidenceValue(errors, 'invalid-suite-envelope-schema', envelope.schemaVersion, ENVELOPE_SCHEMA, `${id} suite envelope schema is invalid`, envelopeDetails);
  if (!envelopeKinds.has(envelope.kind)) issue(errors, 'invalid-suite-envelope-kind', `${id} suite envelope kind is invalid`, envelopeDetails);
  expectEvidenceValue(errors, 'wrong-suite-kind', envelope.kind, suite.kind, `${id} suite envelope kind does not match its evidence reference`, envelopeDetails);
  expectEvidenceValue(errors, 'wrong-suite-identity', envelope.suite, suite.suite, `${id} suite envelope suite does not match its evidence reference`, envelopeDetails);
  expectEvidenceValue(errors, 'contradictory-suite-result', envelope.status, 'passed', `${id} suite envelope is not passed`, envelopeDetails);
  if (envelope.error) issue(errors, 'contradictory-suite-result', `${id} passed suite contains an error`, envelopeDetails);
  if (!validTimestamp(envelope.startedAt) || !validTimestamp(envelope.finishedAt) || Date.parse(envelope.finishedAt) < Date.parse(envelope.startedAt)) {
    issue(errors, 'invalid-suite-timestamps', `${id} suite requires ordered RFC3339 UTC startedAt/finishedAt timestamps`, envelopeDetails);
  }
  if (!sameArray(envelope.requirements, suite.requirements)) {
    issue(errors, 'suite-task-requirements-mismatch', `${id} envelope requirements do not match the declared covered REQ subset`, envelopeDetails);
  }
  if (!meaningfulObject(envelope.result)) issue(errors, 'invalid-suite-outcome', `${id} suite result must be a nonempty object`, envelopeDetails);
  else {
    const result = envelope.result;
    expectEvidenceValue(errors, 'contradictory-suite-result', result.status, 'passed', `${id} suite result status is not passed`, envelopeDetails);
    expectEvidenceValue(errors, 'contradictory-suite-result', result.acceptance_status, 'passed', `${id} suite result acceptance_status is not passed`, envelopeDetails);
    expectEvidenceValue(errors, 'contradictory-suite-result', result.acceptance_eligible, true, `${id} suite result acceptance_eligible is not true`, envelopeDetails);
    if (!Array.isArray(result.blockers) || result.blockers.length !== 0 || result.error) issue(errors, 'contradictory-suite-result', `${id} suite result has blockers or an error`, envelopeDetails);
    const binding = result.taskEvidence;
    if (!meaningfulObject(binding)) issue(errors, 'missing-suite-task-binding', `${id} suite result.taskEvidence is required`, envelopeDetails);
    else {
      expectEvidenceValue(errors, 'suite-task-identity-mismatch', binding.taskId, id, `${id} envelope taskId is wrong`, envelopeDetails);
      expectEvidenceValue(errors, 'suite-run-id-mismatch', binding.runId, context.runId, `${id} envelope runId is wrong`, envelopeDetails);
      expectEvidenceValue(errors, 'suite-plan-hash-mismatch', binding.planSha256, context.planSha256, `${id} envelope plan hash is stale`, envelopeDetails);
      expectEvidenceValue(errors, 'suite-specification-hash-mismatch', binding.specificationSha256, context.specificationSha256, `${id} envelope specification hash is stale`, envelopeDetails);
      expectEvidenceValue(errors, 'suite-task-record-hash-mismatch', binding.taskRecordSha256, expectedDigest, `${id} envelope task-record hash is stale`, envelopeDetails);
      expectEvidenceValue(errors, 'suite-verify-reference-mismatch', binding.verifyRef, suite.verifyRef, `${id} envelope Verify reference is wrong`, envelopeDetails);
      if (!sameArray(binding.requirements, task.required)) issue(errors, 'suite-task-requirements-mismatch', `${id} envelope taskEvidence REQ IDs do not match the current task`, envelopeDetails);
      if (!sameArray(binding.dependencies, task.dependencies)) issue(errors, 'suite-task-dependencies-mismatch', `${id} envelope taskEvidence DEP IDs do not match the current task`, envelopeDetails);
    }
  }
  validateBackendLegs(envelope, errors, id, envelopePath);
  return envelope.kind;
}

function validateEvidenceEntry(task, wrapped, errors, context) {
  const id = task.id;
  const {entry, source, manifest, baseDir} = wrapped;
  const details = {task: id, file: source};
  const expectedDigest = taskRecordDigest(task, context.planSha256, context.specificationSha256);
  if (!manifest && entry.schemaVersion !== TASK_EVIDENCE_SCHEMA) issue(errors, 'unsupported-task-evidence-schema', `${id} directory evidence must use ${TASK_EVIDENCE_SCHEMA}`, details);
  if (manifest) {
    expectEvidenceValue(errors, 'task-evidence-run-id-mismatch', manifest.runId, context.runId, `${id} manifest runId does not match the supplied run`, details);
    expectEvidenceValue(errors, 'stale-task-evidence-plan', manifest.planSha256, context.planSha256, `${id} manifest plan hash is stale`, details);
    expectEvidenceValue(errors, 'stale-task-evidence-specification', manifest.specificationSha256, context.specificationSha256, `${id} manifest specification hash is stale`, details);
  }
  expectEvidenceValue(errors, 'unsafe-checked-task-identity', entry.taskId, id, `${id} evidence task identity does not match`, details);
  expectEvidenceValue(errors, 'task-evidence-run-id-mismatch', entry.runId, context.runId, `${id} evidence runId does not match the supplied run`, details);
  expectEvidenceValue(errors, 'stale-task-evidence-plan', entry.planSha256, context.planSha256, `${id} evidence plan hash is stale`, details);
  expectEvidenceValue(errors, 'stale-task-evidence-specification', entry.specificationSha256, context.specificationSha256, `${id} evidence specification hash is stale`, details);
  expectEvidenceValue(errors, 'stale-task-evidence-task', entry.taskRecordSha256, expectedDigest, `${id} evidence task-record hash is stale`, details);
  if (!sameArray(entry.requirements, task.required)) issue(errors, 'task-evidence-requirements-mismatch', `${id} evidence REQ IDs do not exactly match the current task`, details);
  if (!sameArray(entry.dependencies, task.dependencies)) issue(errors, 'task-evidence-dependencies-mismatch', `${id} evidence DEP IDs do not exactly match the current task`, details);
  expectEvidenceValue(errors, 'unsafe-checked-task-status', entry.status, 'passed', `${id} evidence status must be passed`, details);
  expectEvidenceValue(errors, 'unsafe-checked-task-acceptance-status', entry.acceptance_status, 'passed', `${id} evidence acceptance_status must be passed`, details);
  expectEvidenceValue(errors, 'unsafe-checked-task-acceptance-eligibility', entry.acceptance_eligible, true, `${id} evidence acceptance_eligible must be true`, details);
  if ((entry.status === 'passed') !== (entry.acceptance_status === 'passed')) {
    issue(errors, 'contradictory-task-evidence-status', `${id} status and acceptance_status contradict each other`, details);
  }
  if (!Array.isArray(entry.blockers) || entry.blockers.length !== 0 || entry.error) issue(errors, 'unsafe-checked-task-blocked', `${id} has unresolved evidence blockers`, details);

  const artifacts = artifactList(entry);
  if (artifacts.length === 0) issue(errors, 'unsafe-checked-task-missing-evidence', `${id} has no retained hashed artifacts`, details);
  if (artifacts.length > 0 && artifacts.every(publicationOnly)) issue(errors, 'publication-is-not-completion', `${id} cites only ADR/fixture publication`, details);
  for (const artifact of artifacts) {
    if (typeof artifact === 'string') {
      issue(errors, 'missing-task-artifact-hash', `${id} string artifacts are not accepted; use an object with path, sha256, and runId`, {...details, file: artifact});
      continue;
    }
    if (!artifact || typeof artifact !== 'object' || Array.isArray(artifact) || typeof artifact.path !== 'string' || !artifact.path || !sha256Pattern.test(String(artifact.sha256 || ''))) {
      issue(errors, 'invalid-task-artifact', `${id} every artifact requires path and SHA-256`, details);
      continue;
    }
    expectEvidenceValue(errors, 'task-evidence-run-id-mismatch', artifact.runId, context.runId, `${id} artifact runId does not match`, {...details, file: artifact.path});
    const artifactPath = evidencePath(artifact.path, baseDir);
    try {
      const actual = regularFileHash(artifactPath);
      if (actual.sha256 !== artifact.sha256) issue(errors, 'task-artifact-hash-mismatch', `${id} artifact hash does not match ${artifactPath}`, {...details, file: artifactPath, expected: artifact.sha256, actual: actual.sha256});
    } catch (error) {
      issue(errors, 'missing-task-artifact', `${id} artifact is missing or not a regular file: ${artifactPath}: ${error.message}`, {...details, file: artifactPath});
    }
  }

  const suites = suiteList(entry);
  if (suites.length === 0) issue(errors, 'missing-suite-evidence', `${id} has no suite envelope evidence`, details);
  const actualKinds = [];
  const suiteCoveredRequirements = new Set();
  for (const suite of suites) {
    actualKinds.push(validateSuiteEnvelope(task, suite, wrapped, errors, context, expectedDigest));
    if (suite && Array.isArray(suite.requirements)) for (const requirement of suite.requirements) suiteCoveredRequirements.add(requirement);
  }
  for (const requirement of task.required) {
    if (!suiteCoveredRequirements.has(requirement)) issue(errors, 'suite-task-requirements-mismatch', `${id} no suite envelope covers current REQ ${requirement}`, {...details, value: requirement});
  }
  if (suites.length > 0 && !actualKinds.some((kind) => executionKinds.has(kind))) {
    issue(errors, 'missing-execution-suite-evidence', `${id} requires at least one executed conformance/e2e/benchmark/security/restore-drill suite`, details);
  }
}

function checkCheckedTasks(parsed, evidence, errors, strictPhase = false, phase = null, context = {}) {
  const {tasks, order} = parsed;
  const checked = order.filter((id) => {
    const task = tasks.get(id);
    return task.checked && (phase === null || task.phase === phase);
  });
  if (checked.length > 0 && !validRunId(context.runId)) {
    issue(errors, 'task-evidence-run-id-required', 'checked tasks require an externally supplied I18N_RUN_ID matching every evidence binding', {tasks: checked});
  }
  if (checked.length > 0 && (!sha256Pattern.test(String(context.planSha256 || '')) || !sha256Pattern.test(String(context.specificationSha256 || '')))) {
    issue(errors, 'task-evidence-current-inputs-required', 'checked tasks require current plan and specification SHA-256 values', {tasks: checked});
  }
  for (const id of checked) {
    const task = tasks.get(id);
    const wrapped = evidence.get(id);
    if (!wrapped) {
      issue(errors, 'unsafe-checked-task-missing-evidence', `${id} is checked but has no ${TASK_EVIDENCE_SCHEMA} task evidence`, {task: id});
    } else {
      validateEvidenceEntry(task, wrapped, errors, context);
    }
    for (const dependency of task.dependencies) {
      if (tasks.has(dependency) && !tasks.get(dependency).checked) {
        issue(errors, 'unsafe-checked-task-dependency', `${id} is checked while dependency ${dependency} is unchecked`, {task: id, value: dependency});
      }
    }
  }
}

function operationText() {
  let text = '';
  for (let ordinal = 0; ordinal < 100; ordinal += 1) {
    for (let subject = 0; subject < 10; subject += 1) {
      const global = ordinal * 10 + subject;
      const operation = ordinal <= 94 ? 'canonicalNamespaceRead' : ordinal <= 98 ? 'metadataRead' : 'singleValueWrite';
      text += `${global},${subject},${operation}\n`;
    }
  }
  return text;
}

function checkProfile(profileFile, revisionFile, operationOutput, errors) {
  const report = {profilePath: path.resolve(profileFile), expectedProfileSha256: PROFILE_SHA256, expectedOperationSha256: OPERATION_SHA256};
  let profile = null;
  let revision = null;
  try {
    report.profileSha256 = sha256File(profileFile);
    report.profileBytes = fs.statSync(profileFile).size;
    if (report.profileSha256 !== PROFILE_SHA256) issue(errors, 'profile-sha256-mismatch', `profile SHA-256 ${report.profileSha256} does not match required ${PROFILE_SHA256}`, {expected: PROFILE_SHA256, actual: report.profileSha256, file: profileFile});
    profile = readJSON(profileFile, errors, 'invalid-profile');
  } catch (error) {
    issue(errors, 'profile-read-failed', `cannot hash profile ${profileFile}: ${error.message}`, {file: profileFile});
  }
  const text = operationText();
  report.operation = {lineCount: text.split('\n').length - 1, byteCount: Buffer.byteLength(text), sha256: sha256Text(text)};
  if (operationOutput) {
    try {
      fs.writeFileSync(operationOutput, text, {mode: 0o600});
      fs.chmodSync(operationOutput, 0o600);
      report.operation.path = path.resolve(operationOutput);
    } catch (error) {
      issue(errors, 'operation-evidence-write-failed', `cannot retain operation evidence: ${error.message}`, {file: operationOutput});
    }
  }
  if (report.operation.lineCount !== 1000 || report.operation.byteCount !== 28430 || report.operation.sha256 !== OPERATION_SHA256) {
    issue(errors, 'operation-digest-mismatch', 'recomputed normative first-1000 operation identity does not match the required digest', {actual: report.operation});
  }
  if (profile) {
    const normative = profile.sustainedLoad && profile.sustainedLoad.superblock && profile.sustainedLoad.superblock.normativeFirst1000;
    report.declaredOperation = normative || null;
    if (!normative || normative.lineCount !== 1000 || normative.byteCount !== 28430 || String(normative.sha256 || '').replace(/^sha256:/, '') !== OPERATION_SHA256) {
      issue(errors, 'profile-operation-declaration-mismatch', 'profile normativeFirst1000 declaration does not match 1000 lines / 28430 bytes / required SHA-256', {file: profileFile});
    }
    report.profileVersion = profile.profileVersion;
  }
  if (revisionFile) {
    report.revisionPath = path.resolve(revisionFile);
    try { report.revisionSha256 = sha256File(revisionFile); } catch (error) { issue(errors, 'profile-revision-read-failed', error.message, {file: revisionFile}); }
    revision = readJSON(revisionFile, errors, 'invalid-profile-revision');
    if (revision) {
      if (String(revision.profileSha256 || '').replace(/^sha256:/, '') !== PROFILE_SHA256) issue(errors, 'profile-revision-identity-mismatch', 'profile revision does not pin the required profile SHA-256', {file: revisionFile});
      const normative = revision.normativeFirst1000;
      if (!normative || normative.lineCount !== 1000 || normative.byteCount !== 28430 || String(normative.sha256 || '').replace(/^sha256:/, '') !== OPERATION_SHA256) issue(errors, 'profile-revision-operation-mismatch', 'profile revision does not pin the required operation digest', {file: revisionFile});
      if (profile && revision.profileVersion !== profile.profileVersion) issue(errors, 'profile-version-mismatch', 'profile and revision profileVersion differ', {file: revisionFile});
      if (revision.profileFile) {
        const pointed = path.resolve(path.dirname(revisionFile), revision.profileFile);
        if (pointed !== path.resolve(profileFile)) issue(errors, 'profile-revision-pointer-mismatch', `revision points to ${pointed}, not ${path.resolve(profileFile)}`, {file: revisionFile});
      }
    }
  }
  return report;
}

function analyzeTraceability(options) {
  const errors = [];
  const specText = readText(options.specFile, errors, 'specification-read-failed');
  const specIDs = specificationIDs(specText, errors);
  const known = new Set(specIDs);
  if (specIDs.length !== REQUIREMENT_COUNT || known.size !== REQUIREMENT_COUNT) issue(errors, 'specification-catalog-count', `specification catalog has ${known.size} unique IDs, want ${REQUIREMENT_COUNT}`, {actual: known.size, expected: REQUIREMENT_COUNT});
  const catalog = readJSON(options.catalogFile, errors, 'requirement-catalog-read-failed');
  let catalogIDs = [];
  if (catalog) {
    catalogIDs = Array.isArray(catalog.requirements) ? catalog.requirements : [];
    if (catalog.schemaVersion !== 'i18n.specification-requirements.v1' || catalog.source !== 'docs/specification.md') issue(errors, 'requirement-catalog-identity', 'embedded requirement catalog identity is invalid', {file: options.catalogFile});
    if (catalogIDs.length !== REQUIREMENT_COUNT || new Set(catalogIDs).size !== REQUIREMENT_COUNT) issue(errors, 'requirement-catalog-count', `requirement catalog has ${catalogIDs.length} entries, want ${REQUIREMENT_COUNT} unique IDs`, {file: options.catalogFile});
    for (const id of catalogIDs) {
      if (!requirementPattern.test(id) || taskPattern.test(id)) issue(errors, 'invalid-requirement-catalog-id', `catalog contains invalid ID ${id}`, {file: options.catalogFile, value: id});
      if (!known.has(id)) issue(errors, 'unknown-requirement', `catalog ID ${id} is absent from specification`, {file: options.catalogFile, value: id});
    }
    for (const id of known) if (!catalogIDs.includes(id)) issue(errors, 'specification-catalog-mismatch', `specification ID ${id} is absent from requirement catalog`, {value: id});
  }
  const planText = readText(options.planFile, errors, 'plan-read-failed');
  const parsed = parsePlan(planText, known, errors);
  const graph = checkGraph(parsed, known, errors);
  const dependencyEdgeCount = parsed.order.reduce((sum, id) => sum + parsed.tasks.get(id).dependencies.length, 0);
  if (parsed.tasks.size !== TASK_COUNT) issue(errors, 'plan-task-catalog-count', `plan has ${parsed.tasks.size} tasks, want ${TASK_COUNT}`, {actual: parsed.tasks.size, expected: TASK_COUNT});
  if (dependencyEdgeCount !== DEPENDENCY_EDGE_COUNT) issue(errors, 'plan-dependency-edge-count', `plan has ${dependencyEdgeCount} DEP edges, want ${DEPENDENCY_EDGE_COUNT}`, {actual: dependencyEdgeCount, expected: DEPENDENCY_EDGE_COUNT});
  const adrFiles = adrCatalogCheck(options.adrDir, known, errors);
  const evidence = evidenceMap(options.evidenceFile, options.taskEvidenceDir, errors);
  const context = {
    planSha256: planText === null ? '' : sha256Text(planText),
    specificationSha256: specText === null ? '' : sha256Text(specText),
    runId: options.runId || '',
  };
  checkCheckedTasks(parsed, evidence, errors, true, null, context);
  const verification = options.verificationFile || options.negativeEvidenceFile
    ? checkVerificationEvidence(options, errors, context)
    : {status: 'NOT_REQUESTED'};
  const profile = checkProfile(options.profileFile, options.revisionFile, options.operationOutput, errors);
  return {
    schemaVersion: 'i18n.traceability-analysis.v1', ok: errors.length === 0,
    specification: {path: path.resolve(options.specFile), requirementCount: known.size, requirementIds: [...known].sort(), catalogPath: path.resolve(options.catalogFile), sha256: context.specificationSha256},
    plan: {path: path.resolve(options.planFile), taskCount: parsed.tasks.size, dependencyEdgeCount, checkedTaskIds: parsed.order.filter((id) => parsed.tasks.get(id).checked), sha256: context.planSha256},
    coverage: graph.coverage,
    taskEvidence: {
      evidenceFile: options.evidenceFile ? path.resolve(options.evidenceFile) : null,
      evidenceDirectory: options.taskEvidenceDir ? path.resolve(options.taskEvidenceDir) : null,
      runId: options.runId || null,
    },
    adr: {directory: path.resolve(options.adrDir), files: adrFiles.map((file) => path.resolve(file))},
    cycles: graph.cycles, profile, verification, errors, errorCount: errors.length,
  };
}

function analyzePhase(options) {
  const errors = [];
  const phase = Number(options.phase);
  const specText = readText(options.specFile, errors, 'specification-read-failed');
  const known = new Set(specificationIDs(specText, errors));
  const planText = readText(options.planFile, errors, 'plan-read-failed');
  const parsed = parsePlan(planText, known, errors, {forPhase: phase});
  const evidence = evidenceMap(options.evidenceFile, options.taskEvidenceDir, errors);
  const context = {
    planSha256: planText === null ? '' : sha256Text(planText),
    specificationSha256: specText === null ? '' : sha256Text(specText),
    runId: options.runId || '',
  };
  const blockers = [];
  const states = [];
  for (let number = 1; number <= 8; number += 1) {
    const id = `P${phase}-${String(number).padStart(3, '0')}`;
    const task = parsed.tasks.get(id);
    if (!task) {
      blockers.push({code: 'missing-task', task: id, message: `${id} is missing from the plan`});
      states.push({task: id, present: false, checked: false, evidencePresent: false});
      continue;
    }
    const entry = evidence.get(id);
    states.push({task: id, line: task.line, present: true, checked: task.checked, evidencePresent: Boolean(entry), requirements: task.required, dependencies: task.dependencies});
    if (!task.checked || !entry) {
      const reasons = [];
      if (!task.checked) reasons.push('unchecked');
      if (!entry) reasons.push('evidence manifest missing');
      blockers.push({code: 'task-not-ready', task: id, message: `${id}: ${reasons.join('; ')}`, unchecked: !task.checked, evidenceMissing: !entry});
    }
  }
  const beforeCheckedTaskErrors = errors.length;
  checkCheckedTasks(parsed, evidence, errors, true, phase, context);
  for (const error of errors.slice(beforeCheckedTaskErrors)) blockers.push({code: error.code, task: error.task, message: error.message});
  // These are recorded current product-acceptance limits, not suite results.
  // They are included only while the phase is not eligible to run; eligible
  // gates must establish fresh suite evidence instead of inheriting this list.
  const currentBenchmarkBlockers = blockers.length > 0 ? [
    'benchmark product CJSONv1 snapshot-schema and codec-conformance acceptance is blocked',
    'benchmark real sqlite+postgres backend acceptance evidence is blocked',
    'benchmark performance acceptance and raw measured targets are blocked',
  ] : [];
  for (const error of errors) if (!blockers.some((blocker) => blocker.message === error.message)) blockers.push({code: error.code, message: error.message});
  return {schemaVersion: 'i18n.phase-task-inspection.v1', phase, ok: blockers.length === 0, tasks: states, blockers, currentBenchmarkBlockers, errorCount: errors.length, errors};
}

function main() {
  const command = process.argv[2];
  const rootDir = process.env.GATE_ROOT_DIR || path.resolve(__dirname, '..', '..');
  const options = {
    rootDir,
    planFile: process.env.GATE_PLAN_FILE || 'docs/implementation-plan.md',
    specFile: process.env.GATE_SPEC_FILE || 'docs/specification.md',
    addendumFile: process.env.GATE_ADDENDUM_FILE || path.join(rootDir, 'docs/implementation-plan-addendum.md'),
    catalogFile: process.env.GATE_CATALOG_FILE || 'scripts/build/summary/requirements-catalog.json',
    adrDir: process.env.GATE_ADR_DIR || 'docs/adr',
    validatorFile: process.env.GATE_VALIDATOR_FILE || path.join(rootDir, 'docs/validate-plan-traceability.js'),
    verificationLibraryFile: __filename,
    wrapperFile: process.env.GATE_WRAPPER_FILE || path.join(rootDir, 'scripts/traceability-check.sh'),
    testHarnessFile: process.env.GATE_TEST_HARNESS_FILE || path.join(rootDir, 'scripts/phase-gate/tests/traceability-validation-test.cjs'),
    verificationFile: process.env.GATE_VERIFICATION_FILE || '',
    negativeEvidenceFile: process.env.GATE_NEGATIVE_EVIDENCE_FILE || '',
    profileFile: process.env.GATE_PROFILE_FILE || 'docs/contract/benchmark-profile-v1.json',
    revisionFile: process.env.GATE_PROFILE_REVISION_FILE || 'docs/contract/fixtures/benchmark/profile-revision-v1.json',
    operationOutput: process.env.GATE_OPERATION_OUTPUT || '',
    evidenceFile: process.env.GATE_TASK_EVIDENCE_FILE || '',
    taskEvidenceDir: process.env.GATE_TASK_EVIDENCE_DIR || '',
    runId: process.env.GATE_RUN_ID || '',
    phase: process.env.GATE_PHASE || '0',
  };
  let report;
  if (command === 'traceability') report = analyzeTraceability(options);
  else if (command === 'phase-tasks') report = analyzePhase(options);
  else {
    console.error('usage: verification-lib.cjs traceability | phase-tasks');
    process.exitCode = 2;
    return;
  }
  console.log(JSON.stringify(report, null, 2));
  process.exitCode = report.ok ? 0 : 1;
}

if (require.main === module) main();

module.exports = {
  analyzeTraceability,
  analyzePhase,
  checkCheckedTasks,
  checkVerificationEvidence,
  evidenceMap,
  taskRecordDigest,
  verifyReferenceAuthorizes,
  operationText,
  PROFILE_SHA256,
  OPERATION_SHA256,
  REQUIREMENT_COUNT,
  TASK_COUNT,
  DEPENDENCY_EDGE_COUNT,
  TASK_EVIDENCE_SCHEMA,
  ENVELOPE_SCHEMA,
  VERIFICATION_EVIDENCE_SCHEMA,
  NEGATIVE_EVIDENCE_SCHEMA,
};
