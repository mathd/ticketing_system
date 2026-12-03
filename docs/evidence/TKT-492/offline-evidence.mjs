import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import path from 'node:path';

export const EXPECTED_SOURCE_HEAD = '036f776f32656cf978b8a397ff51787b7f834de6';
export const EXPECTED_SUPPLEMENT_NOTICE = 'Synced 2 offline scan(s) \u2014 1 conflict flagged for the operator.';
export const OBSERVED_FIELDS = ['offline_control', 'transport', 'error_classification', 'status', 'decision'];
export const SHA256_HEX = /^[0-9a-f]{64}$/;
export const SCANNER_BUNDLE_RE = /^web\/scanner\/dist\/.*\.(?:m?js)$/;

export const REQUIRED_SUPPLEMENT_ARTIFACTS = [
  'bin/gate/catalog',
  'bin/gate/inventory',
  'bin/gate/commerce',
  'bin/gate/payments',
  'bin/gate/access',
  'bin/gate/gateway',
  'web/storefront/dist/server/entry.mjs',
  'web/backoffice/dist/server/entry.mjs',
  'web/scanner/dist/index.html',
];

const EXPECTED_OFFLINE_OBSERVED = {
  offline_control: 'enabled',
  transport: 'failed_offline',
  error_classification: 'intentional_offline',
  status: null,
  decision: null,
};

export const SUPPLEMENT_EXPECTED_OBSERVED = {
  'control-online': { offline_control: 'disabled', transport: 'response', error_classification: null, status: 200, decision: 'accepted' },
  'control-502': { offline_control: 'disabled', transport: 'response', error_classification: 'unknown_transport', status: 502, decision: null },
  'a-shared': EXPECTED_OFFLINE_OBSERVED,
  'a-unique': EXPECTED_OFFLINE_OBSERVED,
  'b-shared': EXPECTED_OFFLINE_OBSERVED,
};

export function isOfflineClass(className) {
  return className === 'offline_single_queued' || className === 'offline_pass_queued';
}

export function requestFitsClickResult(click, start, response, dom) {
  return [click, start, response, dom].every(Number.isFinite) && click <= start && start <= response && response <= dom;
}

export function hasValidOfflineControl(row) {
  return Boolean(row && typeof row === 'object' && row.offline_control === 'enabled');
}

export function hasKnownOfflineTransport(row) {
  if (!row || typeof row !== 'object') return false;
  if (typeof row.occurrence_id !== 'string' || row.occurrence_id.length === 0) return false;
  if (row.scan_post_count !== 1) return false;
  if (!Number.isFinite(row.request_started_at_epoch_ms) || !Number.isFinite(row.response_at_epoch_ms)) return false;
  if (row.response_at_epoch_ms < row.request_started_at_epoch_ms) return false;
  if (row.transport !== 'failed_offline') return false;
  if (row.error_classification !== 'intentional_offline') return false;
  if (row.status !== null || row.decision !== null) return false;
  if (row.reason !== null && row.reason !== undefined) return false;
  return true;
}

export function hasFreshVisibleRender(row, previousGeneration = 0) {
  if (!row || typeof row !== 'object') return false;
  if (row.clear_seen === false || (row.render_error !== null && row.render_error !== undefined)) return false;
  if (!Number.isSafeInteger(row.result_generation) || row.result_generation <= previousGeneration) return false;
  if (row.visibility_at_click !== 'visible' || row.visibility_at_render !== 'visible') return false;
  if (!Number.isFinite(row.scheduled_at_ms) || !Number.isFinite(row.scheduled_at_epoch_ms)) return false;
  if (!Number.isFinite(row.click_at_ms) || !Number.isFinite(row.dom_at_ms) || !Number.isFinite(row.render_at_ms)) return false;
  if (row.render_at_ms < row.dom_at_ms || row.dom_at_ms < row.click_at_ms) return false;
  if (!Number.isFinite(row.latency_ms) || row.latency_ms < 0 || Math.abs((row.render_at_ms - row.click_at_ms) - row.latency_ms) >= 0.01) return false;
  const clickEpoch = row.scheduled_at_epoch_ms - row.scheduled_at_ms + row.click_at_ms;
  const domEpoch = row.scheduled_at_epoch_ms - row.scheduled_at_ms + row.dom_at_ms;
  return requestFitsClickResult(clickEpoch, row.request_started_at_epoch_ms, row.response_at_epoch_ms, domEpoch);
}

export function hasExactQueuedRender(row, offlineProfile) {
  if (!row || typeof row !== 'object' || !offlineProfile) return false;
  return (
    row.rendered_class === 'queued' &&
    row.rendered_heading === offlineProfile.heading &&
    row.rendered_body_prefix === offlineProfile.body_prefix
  );
}

export function hasDurableQueuedRow(row, offlineProfile) {
  if (!row || typeof row !== 'object' || !offlineProfile) return false;
  return (
    typeof row.occurrence_id === 'string' &&
    row.occurrence_id.length > 0 &&
    row.local_occurrence_id === row.occurrence_id &&
    row.queue_state === offlineProfile.queue_state
  );
}

export function evaluateOfflineRow(row, offlineProfile, { previousGeneration = 0 } = {}) {
  if (!hasValidOfflineControl(row)) {
    return { status: 'inconclusive_generator', reason: 'invalid_offline_control', generatorValid: false, correctnessFail: false };
  }
  if (!hasKnownOfflineTransport(row)) {
    return { status: 'inconclusive_generator', reason: 'invalid_offline_transport', generatorValid: false, correctnessFail: false };
  }
  if (!hasFreshVisibleRender(row, previousGeneration)) {
    return { status: 'inconclusive_generator', reason: 'missing_or_unbound_render', generatorValid: false, correctnessFail: false };
  }
  if (!hasExactQueuedRender(row, offlineProfile)) {
    return { status: 'correctness_failure', reason: 'wrong_offline_render', generatorValid: true, correctnessFail: true };
  }
  return { status: 'valid_offline_observation', reason: null, generatorValid: true, correctnessFail: false };
}

export function checkSupplementObservedFields(alias, row) {
  const expected = SUPPLEMENT_EXPECTED_OBSERVED[alias];
  if (!expected || !row || typeof row !== 'object') {
    return { ok: false, expected: expected ?? null, observed: null, mismatched_fields: [...OBSERVED_FIELDS] };
  }
  const observed = {};
  const mismatched = [];
  for (const field of OBSERVED_FIELDS) {
    const value = row[field] ?? null;
    observed[field] = value;
    if (value !== expected[field]) mismatched.push(field);
  }
  return { ok: mismatched.length === 0, expected, observed, mismatched_fields: mismatched };
}

export function compareCapturesAndSamples(captures, samples) {
  const mismatches = [];
  const pushMismatch = (row, changedFields, extra = {}) => {
    mismatches.push({ code: 'capture_fields_mismatch', context: row?.context ?? null, fixture_alias: row?.fixture_alias ?? null, changed_fields: changedFields, ...extra });
  };
  const indexRows = (rows, field, reason) => {
    const map = new Map();
    for (const row of rows ?? []) {
      const key = `${row?.context ?? ''}::${row?.fixture_alias ?? ''}`;
      if (!row?.context || !row?.fixture_alias || map.has(key)) {
        pushMismatch(row, [field], { reason });
        continue;
      }
      map.set(key, row);
    }
    return map;
  };
  const captureMap = indexRows(captures, 'capture_key', 'duplicate_or_missing_capture_key');
  const sampleMap = indexRows(samples, 'sample_key', 'duplicate_or_missing_sample_key');
  const comparedFields = ['occurrence_id', ...OBSERVED_FIELDS];

  for (const [key, sample] of sampleMap) {
    const capture = captureMap.get(key);
    if (!capture) {
      pushMismatch(sample, ['missing_capture'], { reason: 'missing_capture' });
      continue;
    }
    const changed = comparedFields.filter((field) => (capture[field] ?? null) !== (sample[field] ?? null));
    if (changed.length > 0) {
      pushMismatch(sample, changed, {
        captured: Object.fromEntries(comparedFields.map((field) => [field, capture[field] ?? null])),
        normalized: Object.fromEntries(comparedFields.map((field) => [field, sample[field] ?? null])),
      });
    }
  }
  for (const [key, capture] of captureMap) {
    if (!sampleMap.has(key)) pushMismatch(capture, ['missing_sample'], { reason: 'missing_sample' });
  }
  return mismatches;
}

export function isSafeRelativeArtifactPath(relPath) {
  if (typeof relPath !== 'string' || relPath.length === 0) return false;
  if (relPath.startsWith('/') || relPath.includes('\\') || relPath.includes('\0')) return false;
  const segments = relPath.split('/');
  return segments.every((segment) => segment.length > 0 && segment !== '.' && segment !== '..');
}

export function validateSupplementArtifactManifest(artifactSha256) {
  if (!artifactSha256 || typeof artifactSha256 !== 'object' || Array.isArray(artifactSha256)) {
    return { ok: false, error: 'artifact hash list is missing' };
  }
  const entries = Object.entries(artifactSha256);
  if (entries.length === 0) {
    return { ok: false, error: 'artifact hash list is empty' };
  }
  for (const [name, hash] of entries) {
    if (!isSafeRelativeArtifactPath(name)) {
      return { ok: false, error: `artifact path is invalid: ${name}` };
    }
    if (typeof hash !== 'string' || !SHA256_HEX.test(hash)) {
      return { ok: false, error: `artifact hash format is invalid: ${name}` };
    }
  }
  for (const required of REQUIRED_SUPPLEMENT_ARTIFACTS) {
    if (!Object.hasOwn(artifactSha256, required)) {
      return { ok: false, error: `required artifact hash is missing: ${required}` };
    }
  }
  if (!Object.keys(artifactSha256).some((name) => SCANNER_BUNDLE_RE.test(name))) {
    return { ok: false, error: 'scanner JavaScript artifact hash is missing' };
  }
  return { ok: true, error: null };
}

export function validateBuildToolchain(toolchain) {
  if (!toolchain || typeof toolchain !== 'object' || Array.isArray(toolchain)) {
    return { ok: false, error: 'build_toolchain metadata is missing' };
  }
  const stringFields = ['original_package_manager', 'effective_package_manager', 'pnpm_version', 'node_version', 'go_version'];
  for (const field of stringFields) {
    if (typeof toolchain[field] !== 'string' || toolchain[field].trim().length === 0) {
      return { ok: false, error: `build_toolchain.${field} is missing` };
    }
  }
  const hashFields = ['original_manifest_sha256', 'effective_manifest_sha256', 'lockfile_sha256'];
  for (const field of hashFields) {
    if (typeof toolchain[field] !== 'string' || !SHA256_HEX.test(toolchain[field])) {
      return { ok: false, error: `build_toolchain.${field} is invalid` };
    }
  }
  return { ok: true, error: null };
}

export async function readHarnessHashes(dir) {
  const hashFile = async (filename) => createHash('sha256').update(await readFile(path.join(dir, filename))).digest('hex');
  return {
    runner: await hashFile('run.mjs'),
    analyzer: await hashFile('analyze.mjs'),
    offline_evidence: await hashFile('offline-evidence.mjs'),
  };
}
