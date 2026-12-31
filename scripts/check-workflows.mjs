#!/usr/bin/env node
// Checks the GitHub workflows, the main ruleset and the Makefile lines that keep
// the required checks honest (TKT-324, ADR-081, ADR-086). `make check` runs it.
//
//   node scripts/check-workflows.mjs [ROOT]
//
// It refuses a change after which a check stays pending, is skipped, or is green
// without the work that it stands for:
//   check.yaml     the required context comes from one job, which always runs,
//                  needs every gate part, and fails when a part did not succeed
//   hermetic.yaml  a pull request that changes an input of the production images
//                  builds them
//   security.yaml  every pull request gets the repository scan, and the scans read
//                  the reviewed allowlist (checkWiring in scan-allowlist.mjs)
//   Makefile       check-all runs the two guards that accepted risks depend on
//
// Threat model: this is a tripwire against accidental or careless edits. It does
// not stop a writer who changes a Makefile target, scripts/gate.sh, an action
// input (`ref: main` on actions/checkout), a step that writes $GITHUB_ENV, or this
// file. It reads files only, not the live ruleset on GitHub.
//
// The workflows are read as YAML. Thus a spelling (flow style, quotes, an escape, a
// folded scalar) cannot hide a value. A key that is not in the list for its place is
// refused, so a new GitHub feature fails closed.
//
// Exit status: 0 = accepted, 1 = refused.
import { readFileSync, readdirSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { isDeepStrictEqual } from 'node:util';

import { WORKFLOW as SECURITY, allowedKeys, checkWiring, isObject, parseStrict } from './scan-allowlist.mjs';

export const WORKFLOWS = '.github/workflows';
export const CHECK = `${WORKFLOWS}/check.yaml`;
export const HERMETIC = `${WORKFLOWS}/hermetic.yaml`;
export const RULESET = '.github/rulesets/main.json';
export const SMOKE = 'scripts/smoke.sh';
export const MAKEFILE = 'Makefile';
export { SECURITY };

// No `env` or `defaults`: MAKEFLAGS or a shell can change what `make` does.
const WORKFLOW_KEYS = ['name', 'run-name', 'on', 'permissions', 'concurrency', 'jobs'];
// No `if`, `needs` or `continue-on-error`: each one can skip a job or hide a failure.
const JOB_KEYS = ['name', 'runs-on', 'permissions', 'timeout-minutes', 'steps'];
const STEP_KEYS = ['name', 'id', 'uses', 'with', 'run'];

const VERDICT_RUN = "./scripts/gate-parts-verdict.sh '${{ toJSON(needs) }}'";

// The files that decide what the production images and the e2e stack are.
export const HERMETIC_INPUTS = [
  'compose.yaml',
  'compose.direct-ports.yaml',
  'compose.onsale-load.yaml',
  'compose.smoke-cadence.yaml',
  'deploy/nats/nats-server.conf',
  'deploy/nats/consumers/access-ticket-issuer.json',
  'deploy/nats/consumers/inventory-catalog-offering.json',
  ...['backoffice', 'storefront', 'scanner'].flatMap((app) => [`web/${app}/Dockerfile`, `web/${app}/package.json`]),
];

// The guards that an accepted risk depends on: ADR-081, and CVE-2026-93748 in
// docs/conventions/security.md.
const MAKE_GUARDS = {
  'check-scan-allowlist': ['node --test scripts/scan-allowlist.test.mjs', 'node scripts/scan-allowlist.mjs check'],
  'check-astro-image-premise': [
    'node --test scripts/check-astro-image-premise.test.mjs',
    'node scripts/check-astro-image-premise.mjs',
  ],
};

function parseWorkflow(path, text, problems) {
  if (text === undefined) {
    problems.push(`${path}: missing`);
    return undefined;
  }
  const workflow = parseStrict(path, text, problems, { wholeFile: true })?.toJS();
  if (workflow === undefined) return undefined;
  if (!isObject(workflow) || !isObject(workflow.jobs) || !Object.values(workflow.jobs).every(isObject)) {
    problems.push(`${path}: "jobs" must be a map of jobs`);
    return undefined;
  }
  return workflow;
}

// A job that nothing can skip, with a step that is exactly `run`.
function requireJob(path, workflow, id, run, problems, extraKeys = []) {
  const job = workflow.jobs[id];
  if (!job) {
    problems.push(`${path}: job ${id} is missing`);
    return;
  }
  allowedKeys(`${path}: job ${id}`, job, [...JOB_KEYS, ...extraKeys], problems);
  const steps = Array.isArray(job.steps) ? job.steps : [];
  for (const step of steps) {
    if (isObject(step)) allowedKeys(`${path}: job ${id}: step`, step, STEP_KEYS, problems);
    else problems.push(`${path}: job ${id}: a step is not a map`);
  }
  if (!steps.some((step) => step?.run === run)) {
    problems.push(`${path}: job ${id} must have a step that is exactly \`run: ${run}\``);
  }
}

function requiredContexts(text, problems) {
  let ruleset;
  try {
    ruleset = JSON.parse(text);
  } catch (error) {
    problems.push(`${RULESET}: cannot read (${error.message})`);
    return [];
  }
  const contexts = (ruleset?.rules ?? [])
    .filter((rule) => rule.type === 'required_status_checks')
    .flatMap((rule) => rule.parameters.required_status_checks.map((check) => check.context));
  if (contexts.length === 0) problems.push(`${RULESET}: names no required status check`);
  return contexts;
}

function smokeParts(text = '', problems) {
  const assignments = text.match(/^SMOKE_ALL_PARTS=.*$/gm) ?? [];
  const list = /^SMOKE_ALL_PARTS="([a-z0-9 -]+)"$/.exec(assignments[0] ?? '');
  if (assignments.length !== 1 || !list) {
    problems.push(`${SMOKE}: must assign SMOKE_ALL_PARTS once, as a plain list: SMOKE_ALL_PARTS="a b"`);
    return [];
  }
  return list[1].trim().split(/ +/);
}

// GitHub reports a job under its `name`, or under its id when it has no name. A
// name with an expression can become any text that starts with its literal prefix.
function canReport(context, [id, job]) {
  const name = String(job.name ?? id).trim();
  const expression = name.indexOf('${{');
  return expression < 0 ? name === context : context.startsWith(name.slice(0, expression));
}

function checkRequiredContext(files, workflows, problems) {
  const contexts = requiredContexts(files[RULESET], problems);
  const parts = smokeParts(files[SMOKE], problems);
  const check = workflows[CHECK];
  if (!check) return;

  allowedKeys(`${CHECK}: workflow`, check, WORKFLOW_KEYS, problems);
  // A filter on an event skips the workflow, and a skipped workflow leaves the
  // required check pending.
  if (!isDeepStrictEqual(check.on, { push: { branches: ['main'] }, pull_request: null })) {
    problems.push(`${CHECK}: "on" must be exactly push to main and an unfiltered pull_request`);
  }

  const partRuns = {
    'gate-static': 'make check-ci-static',
    ...Object.fromEntries(parts.map((part) => [`gate-smoke-${part}`, `make check-ci-smoke-${part}`])),
  };
  for (const [id, run] of Object.entries(partRuns)) requireJob(CHECK, check, id, run, problems);

  for (const context of contexts) {
    const producers = Object.entries(workflows).flatMap(([path, workflow]) =>
      Object.entries(workflow.jobs)
        .filter((entry) => canReport(context, entry))
        .map(([id]) => ({ path, id })),
    );
    const verdict = producers.find(({ path }) => path === CHECK);
    if (producers.length !== 1 || !verdict) {
      const found = producers.map(({ path, id }) => `${path}: ${id}`).join(', ') || 'none';
      problems.push(`required context "${context}" must come from exactly one job, in ${CHECK}; found: ${found}`);
    }
    if (!verdict) continue;
    requireJob(CHECK, check, verdict.id, VERDICT_RUN, problems, ['needs', 'if']);
    const job = check.jobs[verdict.id];
    // GitHub counts a SKIPPED required check as passed, so one failed part would
    // skip the verdict and the pull request would merge green.
    if (job.if !== 'always()') problems.push(`${CHECK}: job ${verdict.id}: "if" must be exactly always()`);
    const needs = Array.isArray(job.needs) ? job.needs.toSorted() : job.needs;
    if (!isDeepStrictEqual(needs, Object.keys(partRuns).toSorted())) {
      problems.push(`${CHECK}: job ${verdict.id}: "needs" must list each gate part once: ${Object.keys(partRuns).join(', ')}`);
    }
  }
}

// GitHub path filters: `*` stops at `/`, `**` does not, and the last pattern that
// matches wins. `?`, `+` and `[]` also have a meaning there; they are refused, not
// interpreted.
function pathFilter(patterns, problems) {
  const rules = patterns.map((pattern) => {
    const [, not, glob] = /^(!?)(.*)$/s.exec(String(pattern));
    if (/[?+[\]\\]/.test(glob)) problems.push(`${HERMETIC}: path pattern "${pattern}" uses a character that this guard does not read`);
    const source = glob
      .split(/(\*\*\/|\*\*|\*)/)
      .map((part) => ({ '**/': '(?:.*/)?', '**': '.*', '*': '[^/]*' })[part] ?? RegExp.escape(part))
      .join('');
    return { include: not === '', regexp: new RegExp(`^${source}$`, 's') };
  });
  return (path) => rules.findLast(({ regexp }) => regexp.test(path))?.include ?? false;
}

function checkHermetic(workflow, problems) {
  allowedKeys(`${HERMETIC}: workflow`, workflow, WORKFLOW_KEYS, problems);
  const event = workflow.on?.pull_request;
  if (!Array.isArray(event?.paths)) {
    problems.push(`${HERMETIC}: pull_request must have a "paths" list`);
  } else {
    allowedKeys(`${HERMETIC}: pull_request`, event, ['paths'], problems);
    const covered = pathFilter(event.paths, problems);
    for (const input of HERMETIC_INPUTS) {
      if (!covered(input)) problems.push(`${HERMETIC}: pull_request paths do not cover ${input}`);
    }
  }
  requireJob(HERMETIC, workflow, 'hermetic-smoke', 'make smoke-hermetic', problems);
}

function checkSecurity(text, workflow, problems) {
  if (workflow.on?.pull_request !== null) {
    problems.push(`${SECURITY}: pull_request must be present and have no filter`);
  }
  for (const problem of checkWiring(text)) problems.push(`${SECURITY}: ${problem}`);
}

// The recipe lines must be exact, because a `-` prefix or `|| true` ignores a
// failure. A second definition of the target replaces the recipe. `.IGNORE`,
// `.ONESHELL` and MAKEFLAGS can ignore a failure for every target.
function checkMakefile(text = '', problems) {
  if (/^\.(IGNORE|ONESHELL)\b/m.test(text) || /^[ \t]*(override[ \t]+)?(export[ \t]+)?(GNU)?MAKEFLAGS[ \t]*([:+?!]*=|$)/m.test(text)) {
    problems.push(`${MAKEFILE}: .IGNORE, .ONESHELL and MAKEFLAGS assignments are not allowed`);
  }
  if (!/^check-all: gate-lock-held deps check-generate\n\t\$\(MAKE\) -j[1-9]\d* check-build\n\t\$\(MAKE\) -j[1-9]\d* check-parallel$/m.test(text)) {
    problems.push(`${MAKEFILE}: check-all must run check-parallel after generation`);
  }
  const stages = /^check-parallel:(.*)$/m.exec(text)?.[1].trim().split(/\s+/) ?? [];
  for (const group of ['gate-services', 'gate-e2e', 'gate-e2e-slow']) {
    if (!stages.includes(group)) problems.push(`${MAKEFILE}: check-parallel must list ${group}`);
  }
  for (const [target, recipe] of Object.entries(MAKE_GUARDS)) {
    if (!stages.includes(target)) problems.push(`${MAKEFILE}: check-parallel must list ${target}`);
    const definitions = text.match(new RegExp(`^${target}[ \\t]*::?.*\\n(\\t.*\\n)*`, 'gm')) ?? [];
    const want = `${target}:\n${recipe.map((line) => `\t@${line}\n`).join('')}`;
    if (definitions.length !== 1 || definitions[0] !== want) {
      problems.push(`${MAKEFILE}: ${target} must be defined once, and run exactly: ${recipe.join('; ')}`);
    }
  }
}

// files: { path: text }, with every workflow of the repository.
export function checkWorkflows(files) {
  const problems = [];
  const workflows = {};
  for (const path of new Set([CHECK, HERMETIC, SECURITY, ...Object.keys(files).filter((name) => name.startsWith(`${WORKFLOWS}/`))])) {
    const workflow = parseWorkflow(path, files[path], problems);
    if (workflow) workflows[path] = workflow;
  }
  checkRequiredContext(files, workflows, problems);
  if (workflows[HERMETIC]) checkHermetic(workflows[HERMETIC], problems);
  if (workflows[SECURITY]) checkSecurity(files[SECURITY], workflows[SECURITY], problems);
  checkMakefile(files[MAKEFILE], problems);
  return problems;
}

// A missing file is not in the result, and checkWorkflows refuses its absence.
export function readRepository(root) {
  const names = readdirSync(join(root, WORKFLOWS)).filter((name) => /\.ya?ml$/.test(name));
  const files = {};
  for (const path of [RULESET, SMOKE, MAKEFILE, ...names.map((name) => `${WORKFLOWS}/${name}`)]) {
    try {
      files[path] = readFileSync(join(root, path), 'utf8');
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
  }
  return files;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const problems = checkWorkflows(readRepository(process.argv[2] ?? process.cwd()));
  for (const problem of problems) console.error(`workflow check failed: ${problem}`);
  if (problems.length === 0) console.log('workflows: the required check, the hermetic build and the security scans are wired');
  process.exitCode = problems.length === 0 ? 0 : 1;
}
