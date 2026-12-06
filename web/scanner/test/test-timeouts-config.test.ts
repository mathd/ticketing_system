import { expect, it } from 'vitest'
import viteConfig from '../vite.config.ts'

// TKT-606: static config pin for hookTimeout. Vitest 5.1.2 exposes no live,
// typed public seam for the resolved hookTimeout (task.timeout exposes only
// testTimeout; TestRunner.getSuiteHooks() does not type Vitest's internal
// Symbol.for('VITEST_CLEANUP_TIMEOUT'); __vitest_worker__ is untyped).
// Limit: proves vite.config.ts exports test.hookTimeout === 45_000, not that
// Vitest's worker runner loaded it; src/test-timeouts.test.ts proves the same
// test block was loaded through the live task.timeout.
it('configures Vitest hookTimeout in vite.config (static config check)', () => {
  expect(viteConfig.test?.hookTimeout).toBe(45_000)
})
