// Tests for scripts/check-workflows.mjs.
//
// Each case starts from the real files, changes one fact, and names the refusal.
// Every problem that the guard reports must match, so a case cannot go red through
// another rule. The rules for pnpm-audit and Trivy are in scan-allowlist.test.mjs.
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { describe, it } from 'node:test';
import { fileURLToPath } from 'node:url';

import {
  CHECK,
  HERMETIC,
  HERMETIC_INPUTS,
  MAKEFILE,
  RULESET,
  SECURITY,
  SMOKE,
  checkWorkflows,
  readRepository,
} from './check-workflows.mjs';

const SCRIPT = fileURLToPath(new URL('./check-workflows.mjs', import.meta.url));
const REAL = readRepository(fileURLToPath(new URL('..', import.meta.url)));

// change(path, old, new, old, new ...): the real files with each `old` replaced.
function change(path, ...edits) {
  let text = REAL[path];
  for (let i = 0; i < edits.length; i += 2) {
    assert.equal(text.split(edits[i]).length, 2, `want this text once in ${path}: ${edits[i]}`);
    text = text.replace(edits[i], () => edits[i + 1]);
  }
  return { ...REAL, [path]: text };
}
function without(path) {
  const files = { ...REAL };
  delete files[path];
  return files;
}
function refused(name, files, pattern) {
  it(`refuses ${name}`, () => {
    const problems = checkWorkflows(files);
    assert.ok(problems.length > 0, 'accepted');
    for (const problem of problems) assert.match(problem, pattern);
  });
}
function accepted(name, files) {
  it(`accepts ${name}`, () => assert.deepEqual(checkWorkflows(files), []));
}

accepted('the real repository', REAL);

describe('check.yaml: events and workflow keys', () => {
  const PUSH = '  push:\n    branches: [main]\n';
  const PR = '  pull_request:\n';
  const events = /check\.yaml: "on" must be exactly/;
  refused('a path filter on push', change(CHECK, PUSH, `${PUSH}    paths-ignore: ["docs/**"]\n`), events);
  refused('a push to another branch', change(CHECK, PUSH, '  push:\n    branches: [develop]\n'), events);
  refused('no push event', change(CHECK, PUSH, ''), events);
  refused('a path filter on pull_request', change(CHECK, PR, `${PR}    paths: ["docs/**"]\n`), events);
  refused('a filter in flow style', change(CHECK, PR, '  pull_request: {"paths-ignore": ["docs/**"]}\n'), events);
  refused('a type filter on pull_request', change(CHECK, PR, `${PR}    types: [labeled]\n`), events);
  refused('no pull_request event', change(CHECK, PR, ''), events);
  refused('an extra event', change(CHECK, PR, `${PR}  workflow_dispatch:\n`), events);
  refused('workflow env', change(CHECK, 'jobs:\n', 'env:\n  MAKEFLAGS: --just-print\njobs:\n'), /workflow key "env"/);
  refused('workflow defaults', change(CHECK, 'jobs:\n', 'defaults:\n  run:\n    shell: bash -n {0}\njobs:\n'), /workflow key "defaults"/);
  accepted('quoted keys', change(CHECK, 'on:\n', '"on":\n'));
});

describe('check.yaml: the gate parts', () => {
  const JOB = '  gate-static:\n    runs-on: ubuntu-latest\n';
  const STEP = '      - run: make check-ci-static\n';
  const SLOW = 'make check-ci-smoke-e2e-slow\n';
  const PARTS = 'SMOKE_ALL_PARTS="services-inventory services-rest e2e e2e-slow"\n';
  for (const [key, value] of Object.entries({
    if: 'false',
    needs: 'gate-selftest',
    'continue-on-error': 'true',
    env: '{ MAKEFLAGS: --just-print }',
    defaults: '{ run: { shell: "bash -n {0}" } }',
    '<<': '{ if: false }',
  })) {
    refused(`job key ${key}`, change(CHECK, JOB, `${JOB}    ${key}: ${value}\n`), new RegExp(`job gate-static key "${key}"`));
  }
  for (const [key, value] of Object.entries({
    if: 'false',
    'continue-on-error': 'true',
    env: '{ MAKEFLAGS: --just-print }',
    shell: 'bash -n {0}',
  })) {
    refused(`step key ${key}`, change(CHECK, STEP, `${STEP}        ${key}: ${value}\n`), new RegExp(`job gate-static: step key "${key}"`));
  }
  const exactStep = /job gate-static must have a step that is exactly/;
  refused('no gate step', change(CHECK, STEP, ''), exactStep);
  refused('a gate step that continues on the next line', change(CHECK, STEP, `${STEP}          || true\n`), exactStep);
  refused('a step that is not a map', change(CHECK, STEP, `${STEP}      - make lint\n`), /a step is not a map/);
  refused('a part job that runs another part', change(CHECK, SLOW, 'make check-ci-smoke-e2e\n'), /job gate-smoke-e2e-slow must have a step/);
  refused(
    'a renamed part job',
    change(CHECK, '  gate-smoke-e2e-slow:\n', '  gate-smoke-slow:\n', 'e2e, gate-smoke-e2e-slow]', 'e2e, gate-smoke-slow]'),
    /job gate-smoke-e2e-slow is missing|"needs" must list/,
  );
  refused('a smoke part with no job', change(SMOKE, PARTS, PARTS.replace('slow', 'slow more')), /job gate-smoke-more is missing|"needs" must list/);
  it('names the smoke part that has no job', () => {
    assert.match(checkWorkflows(change(SMOKE, PARTS, PARTS.replace('slow', 'slow more'))).join('\n'), /job gate-smoke-more is missing/);
  });
  const oneList = /must assign SMOKE_ALL_PARTS once|"needs" must list/;
  for (const [name, files] of Object.entries({
    'two part lists': change(SMOKE, PARTS, `${PARTS}SMOKE_ALL_PARTS="e2e"\n`),
    'a part list that is not plain': change(SMOKE, PARTS, 'SMOKE_ALL_PARTS="$OTHER"\n'),
    'no smoke script': without(SMOKE),
  })) {
    refused(name, files, oneList);
    it(`names the part list for ${name}`, () => assert.match(checkWorkflows(files).join('\n'), /must assign SMOKE_ALL_PARTS once/));
  }
  accepted('permissions and a timeout on a part job', change(CHECK, JOB, `${JOB}    permissions: { contents: read }\n    timeout-minutes: 30\n`));
  accepted('an extra step of several lines', change(CHECK, STEP, `      - run: |\n          echo one\n          echo two\n${STEP}`));
});

describe('check.yaml: the verdict job', () => {
  const IF = '    if: always()\n';
  const NEEDS = 'gate-smoke-e2e, gate-smoke-e2e-slow]';
  const STEP = "      - run: ./scripts/gate-parts-verdict.sh '${{ toJSON(needs) }}'\n";
  const always = /job check: "if" must be exactly always\(\)/;
  refused('no if: always()', change(CHECK, IF, ''), always);
  refused('if: success()', change(CHECK, IF, '    if: success()\n'), always);
  const needs = /job check: "needs" must list each gate part once/;
  refused('a part that is not needed', change(CHECK, NEEDS, 'gate-smoke-e2e]'), needs);
  refused('a needed job that is not a part', change(CHECK, NEEDS, 'gate-smoke-e2e, gate-smoke-e2e-slow, gate-selftest]'), needs);
  refused('a part needed twice', change(CHECK, NEEDS, 'gate-smoke-e2e, gate-smoke-e2e-slow, gate-static]'), needs);
  refused('no needs', change(CHECK, /^ {4}needs: \[.*\n/m.exec(REAL[CHECK])[0], ''), needs);
  refused('continue-on-error', change(CHECK, IF, `${IF}    continue-on-error: true\n`), /job check key "continue-on-error"/);
  refused('another verdict step', change(CHECK, STEP, '      - run: "true"\n'), /job check must have a step that is exactly/);
  refused('a tolerant verdict step', change(CHECK, STEP, `${STEP}        continue-on-error: true\n`), /job check: step key "continue-on-error"/);
});

describe('the required context has one producer', () => {
  const JOB = '  hermetic-smoke:\n';
  const other = (id, name) => change(HERMETIC, JOB, `  ${id}:\n${name}    runs-on: ubuntu-latest\n    steps: []\n${JOB}`);
  const one = /required context "check" must come from exactly one job/;
  refused('a renamed job', change(CHECK, '  check:\n', '  gate:\n'), one);
  refused('another name on the job', change(CHECK, '  check:\n', '  check:\n    name: gate\n'), one);
  refused('a second job with that name in check.yaml', change(CHECK, '  gate-selftest:\n', '  gate-selftest:\n    name: check\n'), one);
  refused('that job id in another workflow', other('check', ''), one);
  refused('that name in another workflow', other('sneaky', '    name: check\n'), one);
  refused('that name with an escape', other('sneaky', '    "na\\x6de": "che\\x63k"\n'), one);
  refused('that name as a folded scalar', other('sneaky', '    name: >-\n      check\n'), one);
  refused('an expression that can become that name', other('sneaky', '    name: c${{ matrix.x }}\n'), one);
  refused('that job id in a new workflow', { ...REAL, '.github/workflows/new.yml': 'on: push\njobs: {check: {steps: []}}\n' }, one);
  accepted('that job id with another name', other('check', '    name: unrelated\n'));
  accepted('an expression that cannot become that name', other('sneaky', '    name: vuln-${{ matrix.x }}\n'));

  const rules = JSON.parse(REAL[RULESET]);
  const noCheck = { ...rules, rules: rules.rules.filter((rule) => rule.type !== 'required_status_checks') };
  refused('a ruleset with no required check', { ...REAL, [RULESET]: JSON.stringify(noCheck) }, /names no required status check/);
  refused('a ruleset that is not JSON', { ...REAL, [RULESET]: '{' }, /main\.json: cannot read|names no required/);
  refused('no ruleset', without(RULESET), /main\.json: cannot read|names no required/);
});

describe('every workflow is one plain YAML document', () => {
  const NEW = '.github/workflows/new.yaml';
  refused('a missing workflow', without(CHECK), /check\.yaml: missing|required context/);
  refused('a duplicate key', change(CHECK, 'on:\n', 'on:\n  pull_request:\n    paths: [docs]\non:\n'), /check\.yaml: parse error|required context/);
  refused('a second document', { ...REAL, [HERMETIC]: `${REAL[HERMETIC]}---\nenv: {}\n` }, /hermetic\.yaml: must hold exactly one YAML document/);
  refused('an alias', { ...REAL, [NEW]: 'on: &a push\njobs: {x: {name: *a}}\n' }, /new\.yaml: an (alias|anchor)/);
  refused('no jobs', { ...REAL, [NEW]: 'on: push\n' }, /new\.yaml: "jobs" must be a map/);
  refused('a job that is not a map', { ...REAL, [NEW]: 'on: push\njobs: {x: }\n' }, /new\.yaml: "jobs" must be a map/);
});

describe('hermetic.yaml', () => {
  const WEB = '      - "web/*/Dockerfile"\n';
  const STEP = '      - run: make smoke-hermetic\n';
  const JOB = '  hermetic-smoke:\n';
  const LINES = {
    'web/': '      - "web/*/package.json"\n      - "web/*/Dockerfile"\n',
    'deploy/nats/consumers/': '      - "deploy/nats/consumers/**"\n',
  };
  it('refuses each input that no path covers', () => {
    for (const input of HERMETIC_INPUTS) {
      const prefix = Object.keys(LINES).find((start) => input.startsWith(start));
      const line = prefix ? LINES[prefix] : `      - ${input}\n`;
      // Keep every other input covered, so only this one can be reported.
      const others = HERMETIC_INPUTS.filter((name) => prefix && name.startsWith(prefix) && name !== input);
      const files = change(HERMETIC, line, others.map((name) => `      - ${name}\n`).join(''));
      assert.deepEqual(checkWorkflows(files), [`${HERMETIC}: pull_request paths do not cover ${input}`]);
    }
  });
  const uncovered = /paths do not cover web\/backoffice\/Dockerfile/;
  refused('a wildcard that stops above the input', change(HERMETIC, WEB, '      - "web/*"\n'), /do not cover web\/\w+\/Dockerfile/);
  refused('a later exclusion', change(HERMETIC, WEB, `${WEB}      - "!web/backoffice/Dockerfile"\n`), uncovered);
  refused(
    'an exclusion after the inclusion',
    change(HERMETIC, WEB, `${WEB}      - web/backoffice/Dockerfile\n      - "!web/backoffice/Dockerfile"\n`),
    uncovered,
  );
  accepted(
    'an inclusion after the exclusion',
    change(HERMETIC, WEB, `${WEB}      - "!web/backoffice/Dockerfile"\n      - web/backoffice/Dockerfile\n`),
  );
  accepted('** across directories, and at the root', change(HERMETIC, WEB, '      - "web/**"\n', '      - compose.yaml\n', '      - "**/compose.yaml"\n'));
  refused('a pattern that it does not read', change(HERMETIC, WEB, `${WEB}      - "web/[ab]"\n`), /uses a character that this guard does not read/);
  refused('another filter on pull_request', change(HERMETIC, '    paths:\n', '    types: [labeled]\n    paths:\n'), /pull_request key "types"/);
  refused('no paths list', change(HERMETIC, '    paths:\n', '    paths-ignore:\n'), /must have a "paths" list/);
  refused('no events', change(HERMETIC, 'on:\n', 'off:\n'), /must have a "paths" list|workflow key "off"/);
  refused('no pull_request event', change(HERMETIC, '  pull_request:\n', '  push:\n'), /must have a "paths" list/);
  refused('workflow env', change(HERMETIC, 'jobs:\n', 'env: { MAKEFLAGS: -n }\njobs:\n'), /workflow key "env"/);
  refused('the fast smoke target', change(HERMETIC, STEP, '      - run: make smoke\n'), /job hermetic-smoke must have a step/);
  refused('a conditional job', change(HERMETIC, JOB, `${JOB}    if: false\n`), /job hermetic-smoke key "if"/);
  refused('a conditional step', change(HERMETIC, STEP, `${STEP}        if: false\n`), /job hermetic-smoke: step key "if"/);
  refused('a tolerant step', change(HERMETIC, STEP, `${STEP}        continue-on-error: true\n`), /step key "continue-on-error"/);
});

describe('security.yaml', () => {
  const PR = '  pull_request:\n';
  const filter = /security\.yaml: pull_request must be present and have no filter/;
  refused('a path filter', change(SECURITY, PR, `${PR}    paths: ["**/go.mod"]\n`), filter);
  refused('no pull_request event', change(SECURITY, PR, ''), filter);
  refused('no events', change(SECURITY, 'on:\n', 'off:\n'), filter);
  refused('a change that checkWiring refuses', change(SECURITY, 'vuln,misconfig,secret', 'vuln'), /security\.yaml: .*Trivy input "scanners"/);
});

describe('Makefile', () => {
  const flags = /\.IGNORE, \.ONESHELL and MAKEFLAGS/;
  for (const line of ['.IGNORE:', '.IGNORE: check-scan-allowlist', '.ONESHELL:', 'MAKEFLAGS += -i', 'export MAKEFLAGS', 'override MAKEFLAGS := -i', 'GNUMAKEFLAGS = -i']) {
    refused(line, { ...REAL, [MAKEFILE]: `${line}\n${REAL[MAKEFILE]}` }, flags);
  }
  refused('parallel checks disconnected', change(MAKEFILE, ' check-parallel\n', ' unused\n'), /check-all must run check-parallel/);
  const stages = /^check-parallel:.*$/m.exec(REAL[MAKEFILE])[0];
  for (const group of ['gate-services', 'gate-e2e', 'gate-e2e-slow']) {
    refused(`missing ${group}`, change(MAKEFILE, stages, stages.replace(` ${group} `, ' ')), new RegExp(`check-parallel must list ${group}`));
  }
  for (const target of ['check-scan-allowlist', 'check-astro-image-premise']) {
    const name = target.replace('check-', '');
    refused(`check-parallel without ${target}`, change(MAKEFILE, stages, stages.replace(` ${target}`, '')), new RegExp(`check-parallel must list ${target}`));
    const recipe = new RegExp(`${target} must be defined once`);
    refused(`a second ${target}`, { ...REAL, [MAKEFILE]: `${REAL[MAKEFILE]}\n${target}:\n\t@true\n` }, recipe);
    for (const line of REAL[MAKEFILE].split('\n').filter((text) => text.startsWith('\t@node') && text.includes(`${name}.`))) {
      refused(`no "${line.trim()}"`, change(MAKEFILE, `${line}\n`, ''), recipe);
      refused(`a tolerant "${line.trim()}"`, change(MAKEFILE, `${line}\n`, `${line} || true\n`), recipe);
    }
  }
  refused('no Makefile', without(MAKEFILE), /^Makefile: /);
});

describe('command line', () => {
  function run(files) {
    const root = mkdtempSync(join(tmpdir(), 'check-workflows-'));
    try {
      for (const [path, text] of Object.entries(files)) {
        mkdirSync(join(root, dirname(path)), { recursive: true });
        writeFileSync(join(root, path), text);
      }
      return spawnSync(process.execPath, [SCRIPT, root], { encoding: 'utf8' });
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  }
  it('accepts the real files', () => assert.equal(run(REAL).status, 0));
  it('refuses a missing file, and names it', () => {
    const { status, stderr } = run(without(RULESET));
    assert.equal(status, 1);
    assert.match(stderr, /workflow check failed: \.github\/rulesets\/main\.json: cannot read/);
  });
  it('reads .yml files too', () => {
    assert.equal(run({ ...REAL, '.github/workflows/new.yml': 'on: push\njobs: {check: {steps: []}}\n' }).status, 1);
  });
});
