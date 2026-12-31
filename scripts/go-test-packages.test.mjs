import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { selectPackages } from './go-test-packages.mjs';

function moduleForTest(t, files) {
  const root = mkdtempSync(join(tmpdir(), 'go-test-packages-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  writeFileSync(join(root, 'go.mod'), 'module ticketing\n');
  for (const [name, source] of Object.entries(files)) {
    const path = join(root, name);
    mkdirSync(dirname(path), { recursive: true });
    writeFileSync(path, source + '\n');
  }
  return root;
}

test('discovers ordinary, mixed, external and smoke-only suites and leaves e2e to smoke.sh', t => {
  const root = moduleForTest(t, {
    'shared/unit_test.go': 'package shared',
    'services/catalog/api/unit_test.go': 'package api',
    'services/catalog/api/new_test.go': '//go:build smoke\n\npackage api_test',
    'services/catalog/cmd/db_test.go': '//go:build smoke\n\npackage main',
    'smoke/journey_test.go': '//go:build smoke\n\npackage smoke',
    'smoke/internal/loadtest/load_test.go': 'package loadtest',
  });
  const groups = selectPackages(root);
  assert.deepEqual(groups.get('static'), ['ticketing/shared']);
  const catalog = ['ticketing/services/catalog/api', 'ticketing/services/catalog/cmd'];
  assert.deepEqual(groups.get('catalog'), catalog);
  assert.deepEqual(selectPackages(root, './services/catalog/...').get('catalog'), catalog);
});

test('keeps both builds when each selects a different test', t => {
  const root = moduleForTest(t, {
    'services/access/a_test.go': '//go:build !smoke\n\npackage access',
    'services/access/b_test.go': '//go:build smoke\n\npackage access',
  });
  const groups = selectPackages(root);
  assert.deepEqual(groups.get('static'), ['ticketing/services/access']);
  assert.deepEqual(groups.get('access'), ['ticketing/services/access']);
});

test('rejects smoke tests with no database stage', t => {
  const root = moduleForTest(t, {
    'services/new/main.go': 'package example',
    'services/new/db_test.go': '//go:build smoke\n\npackage example',
  });
  assert.throws(() => selectPackages(root), /No smoke stage for ticketing\/services\/new/);
});
