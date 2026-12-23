#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$root_dir"
umask 077
test_root="$(mktemp -d /tmp/opencode/i18n-verification-gates-test.XXXXXXXX)"
printf 'test evidence: %s\n' "$test_root"

fail() {
  echo "error: $*" >&2
  exit 1
}
assert_file_contains() {
  local file="$1"
  local text="$2"
  grep -Fq "$text" "$file" || fail "$file does not contain: $text"
}
run_trace_fixture() {
  local name="$1"
  local plan="$2"
  local profile="$3"
  local mode="$4"
  local evidence="$test_root/$name-evidence"
  set +e
  I18N_EVIDENCE_DIR="$evidence" I18N_PLAN_FILE="$plan" I18N_PROFILE_FILE="$profile" \
  I18N_PLAN_VALIDATOR="$test_root/fixture/validator.cjs" FIXTURE_VALIDATOR_MODE="$mode" \
  FIXTURE_VALIDATOR_LOG="$test_root/$name-validator-invocations.log" \
    bash scripts/traceability-check.sh > "$test_root/$name.stdout" 2> "$test_root/$name.stderr"
  local rc=$?
  set -e
  printf '%s\n' "$rc" > "$test_root/$name.exit-code"
}

mkdir -p "$test_root/fixture/adr"
node - "$root_dir" "$test_root/fixture" <<'NODE'
const fs = require('fs');
const path = require('path');
const [root, fixture] = process.argv.slice(2);
const ids = JSON.parse(fs.readFileSync(path.join(root, 'scripts/build/summary/requirements-catalog.json'), 'utf8')).requirements;
const task = (id, req, dep) => `- [ ] **${id} — fixture.** **REQ:** ${req}. **DEP:** ${dep}. **Area:** test. **Done when:** fixture only. **Verify:** fixture only.`;
const validPlan = `# fixture\n\n## 1. Phase 0: fixture\n\n${task('P0-001', ids.join(', '), 'none')}\n`;
const cyclicPlan = `# fixture\n\n## 1. Phase 0: fixture\n\n${task('P0-001', [...ids, 'ZZZ-999'].join(', '), 'P0-002')}\n${task('P0-002', 'none', 'P0-001')}\n`;
fs.writeFileSync(path.join(fixture, 'valid-plan.md'), validPlan);
fs.writeFileSync(path.join(fixture, 'cyclic-plan.md'), cyclicPlan);
fs.writeFileSync(path.join(fixture, 'adr', 'fixture.md'), '# fixture\n\n- **Requirements:** ARC-001, PERF-001–PERF-005\n');
fs.writeFileSync(path.join(fixture, 'validator.cjs'), `const fs = require('fs');\nif (process.env.FIXTURE_VALIDATOR_LOG) fs.appendFileSync(process.env.FIXTURE_VALIDATOR_LOG, 'invoked\\n');\nif (process.env.FIXTURE_VALIDATOR_MODE === 'fail') {\n  console.log(JSON.stringify({status:'FAIL', requirementCount:78, errorCount:1, errors:[{code:'fixture-failure',message:'intentional validator failure'}], adrCatalogIssueCount:0, cycleCount:0, cycles:[]}));\n  process.exit(7);\n}\nconsole.log(JSON.stringify({status:'PASS', requirementCount:78, errorCount:0, errors:[], adrCatalogIssueCount:0, cycleCount:0, cycles:[]}));\n`);
NODE
cp docs/contract/benchmark-profile-v1.json "$test_root/fixture/wrong-profile.json"
printf '\n' >> "$test_root/fixture/wrong-profile.json"

run_trace_fixture valid "$test_root/fixture/valid-plan.md" "$root_dir/docs/contract/benchmark-profile-v1.json" pass
[[ "$(cat "$test_root/valid.exit-code")" -eq 0 ]] || fail "valid traceability fixture exited $(cat "$test_root/valid.exit-code")"
go run ./scripts/build/summarycmd validate --file "$test_root/valid.stdout" --exit-code 0 \
  --expected-kind traceability-check --expected-suite traceability-check > "$test_root/valid.validated.json"
node - "$test_root/valid.stdout" <<'NODE'
const fs = require('fs');
const crypto = require('crypto');
const envelope = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
if (envelope.status !== 'passed' || envelope.backends.length !== 0) throw new Error('valid traceability envelope has wrong status/legs');
const result = envelope.result;
const manifest = fs.readFileSync(result.evidenceManifestPath);
const digest = crypto.createHash('sha256').update(manifest).digest('hex');
if (digest !== result.evidenceManifestSha256) throw new Error('manifest hash binding failed');
if (JSON.parse(manifest).specificationRequirementCount !== 78) throw new Error('manifest does not retain 78 IDs');
NODE
[[ "$(wc -l < "$test_root/valid-validator-invocations.log")" -eq 1 ]] || fail 'plan validator was not invoked exactly once'
set +e
go run ./scripts/build/summarycmd validate --file "$test_root/valid.stdout" --exit-code 0 \
  --expected-kind traceability-check --expected-suite wrong-suite > "$test_root/wrong-identity.stdout" 2> "$test_root/wrong-identity.stderr"
wrong_identity_rc=$?
set -e
[[ "$wrong_identity_rc" -ne 0 ]] || fail 'wrong envelope identity was accepted'

run_trace_fixture wrong-profile "$test_root/fixture/valid-plan.md" "$test_root/fixture/wrong-profile.json" pass
[[ "$(cat "$test_root/wrong-profile.exit-code")" -ne 0 ]] || fail 'wrong profile hash passed'
assert_file_contains "$test_root/wrong-profile.stdout" 'profile-sha256-mismatch'
run_trace_fixture validator-failure "$test_root/fixture/valid-plan.md" "$root_dir/docs/contract/benchmark-profile-v1.json" fail
[[ "$(cat "$test_root/validator-failure.exit-code")" -ne 0 ]] || fail 'validator failure passed'
assert_file_contains "$test_root/validator-failure.stdout" 'plan-validator-failed'
validator_manifest="$(find "$test_root/validator-failure-evidence" -name traceability-check-evidence-manifest.json -print -quit)"
node - "$validator_manifest" <<'NODE'
const r = require(process.argv[2]);
if (r.validator.exitCode !== 7) throw new Error(`validator exit ${r.validator.exitCode}, want retained 7`);
NODE
run_trace_fixture cycle-unknown "$test_root/fixture/cyclic-plan.md" "$root_dir/docs/contract/benchmark-profile-v1.json" pass
[[ "$(cat "$test_root/cycle-unknown.exit-code")" -ne 0 ]] || fail 'cycle/unknown requirement passed'
assert_file_contains "$test_root/cycle-unknown.stdout" 'dependency-cycle'
assert_file_contains "$test_root/cycle-unknown.stdout" 'unknown-requirement'

set +e
I18N_EVIDENCE_DIR="$test_root/current-phase-evidence" bash scripts/phase-gate/0.sh \
  > "$test_root/current-phase.stdout" 2> "$test_root/current-phase.stderr"
current_phase_rc=$?
set -e
printf '%s\n' "$current_phase_rc" > "$test_root/current-phase.exit-code"
[[ "$current_phase_rc" -ne 0 ]] || fail 'current unchecked phase gate passed'
go run ./scripts/build/summarycmd validate --file "$test_root/current-phase.stdout" --exit-code "$current_phase_rc" \
  --expected-kind phase-gate --expected-suite 0 > "$test_root/current-phase.validated.json"
node - "$test_root/current-phase.stdout" <<'NODE'
const r = JSON.parse(require('fs').readFileSync(process.argv[2], 'utf8'));
if (r.kind !== 'phase-gate' || r.suite !== '0' || r.status === 'passed' || r.backends.length !== 0) throw new Error('current phase identity/status/legs are wrong');
for (let i = 1; i <= 8; i += 1) {
  const id = `P0-${String(i).padStart(3, '0')}`;
  if (!r.result.blockers.some((b) => b.task === id && b.unchecked)) throw new Error(`missing blocker ${id}`);
}
const text = JSON.stringify(r.result.blockers);
for (const required of ['product CJSON read-view integration', 'real storage-smoke command/wrapper']) if (!text.includes(required)) throw new Error(`missing current blocker ${required}`);
NODE

mkdir -p "$test_root/empty-suites"
printf '{"phase":0,"ok":true,"tasks":[]}\n' > "$test_root/empty-inspection.json"
set +e
GATE_SUITE_DIR="$test_root/empty-suites" GATE_INSPECTION_FILE="$test_root/empty-inspection.json" \
GATE_AGGREGATE_FILE="$test_root/empty-aggregate.json" GATE_BACKENDS_FILE="$test_root/empty-backends.json" \
  node scripts/phase-gate/aggregate.cjs > "$test_root/empty-aggregate.stdout" 2> "$test_root/empty-aggregate.stderr"
empty_rc=$?
set -e
[[ "$empty_rc" -ne 0 ]] || fail 'missing suite evidence passed aggregation'
assert_file_contains "$test_root/empty-aggregate.stdout" 'missing-suite-evidence'

# Future-path policy fixture only.  These temporary envelopes test aggregation
# mechanics; they are not product evidence and are never used by either gate.
mkdir -p "$test_root/future-suites"
node - "$test_root/future-suites" <<'NODE'
const fs = require('fs');
const path = require('path');
const dir = process.argv[2];
const required = ['fast-tests','conformance-harness','benchmark-dataset','benchmark-smoke','contract','spectral','architecture','release-matrix','traceability'];
const dual = ['conformance-harness','benchmark-dataset','benchmark-smoke'];
const now = new Date().toISOString();
function envelope(kind, suite, backends, result) {
  return {schemaVersion:'i18n.verification-result.v1', kind, suite, status:'passed', startedAt:now, finishedAt:now, requirements:[], backends, result};
}
function legs(conformance) {
  return ['sqlite','postgres'].map((backend) => ({backend, status:'passed', result: conformance ? {execution:'ran',exitCode:0,command:'future-path fixture',events:[{}]} : {real_backend:true,execution:'ran'}}));
}
for (const name of required) {
  const suiteDir = path.join(dir, name); fs.mkdirSync(suiteDir, {recursive:true});
  const stdout = path.join(suiteDir, 'stdout.log'); fs.writeFileSync(stdout, 'future-path fixture output\n');
  const stderr = path.join(suiteDir, 'stderr.log'); fs.writeFileSync(stderr, '');
  let summaryPath = null;
  let kind = 'direct'; let selector = name;
  if (dual.includes(name) || name === 'traceability') {
    if (name === 'conformance-harness') { kind = 'conformance'; selector = 'harness_smoke'; }
    else if (name === 'benchmark-dataset') { kind = 'benchmark'; selector = 'dataset_validation'; }
    else if (name === 'benchmark-smoke') { kind = 'benchmark'; selector = 'benchmark_smoke'; }
    else { kind = 'traceability-check'; selector = 'traceability-check'; }
    summaryPath = path.join(suiteDir, 'summary.json');
    const value = name === 'traceability' ? envelope(kind, selector, [], {manifestPath:'fixture',manifestSha256:'fixture'}) : envelope(kind, selector, legs(name === 'conformance-harness'), {executed:true});
    fs.writeFileSync(summaryPath, JSON.stringify(value) + '\n');
  }
  fs.writeFileSync(path.join(suiteDir, 'suite-record.json'), JSON.stringify({name,kind,selector,exitCode:0,validationExit:kind === 'direct' ? -1 : 0,summaryPath,stdoutPath:stdout,stderrPath:stderr}) + '\n');
}
NODE
for specification in 'conformance-harness conformance harness_smoke' 'benchmark-dataset benchmark dataset_validation' 'benchmark-smoke benchmark benchmark_smoke' 'traceability traceability-check traceability-check'; do
  read -r name kind suite <<< "$specification"
  go run ./scripts/build/summarycmd validate --file "$test_root/future-suites/$name/summary.json" --exit-code 0 \
    --expected-kind "$kind" --expected-suite "$suite" > "$test_root/future-suites/$name/validated.json"
done
GATE_SUITE_DIR="$test_root/future-suites" GATE_INSPECTION_FILE="$test_root/empty-inspection.json" \
GATE_AGGREGATE_FILE="$test_root/future-aggregate.json" GATE_BACKENDS_FILE="$test_root/future-backends.json" \
  node scripts/phase-gate/aggregate.cjs > "$test_root/future-aggregate.stdout" 2> "$test_root/future-aggregate.stderr"
node - "$test_root/future-aggregate.json" <<'NODE'
const r = require(process.argv[2]);
if (!r.ok || r.backends.length !== 2 || r.backends.map((b) => b.backend).sort().join(',') !== 'postgres,sqlite') throw new Error('future valid-path policy fixture did not aggregate exact dual legs');
NODE

printf 'PASS: current blockers, wrong profile, validator failure, cycle/unknown IDs, valid manifest, missing suite evidence, identity, and future-path policy fixture\n'
printf 'retained test logs and exact exit codes: %s\n' "$test_root"
