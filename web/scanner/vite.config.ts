/// <reference types="vitest/config" />
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// Served through the gateway under /scanner/
export default defineConfig({
  base: '/scanner/',
  plugins: [react()],
  test: {
    environment: 'jsdom',
    setupFiles: ['./src/test-setup.ts'],
    // TKT-606: CPU starvation made the old 5,000 ms default fail scanner tests
    // (shaping c1..c3 and the CPU-pinned COS-1 run). The largest passing-test
    // duration in all recorded loaded runs is 11,786 ms (CPU-pinned diagnostic
    // run after COS-4; the 8 COS-4 runs reached 6,303 ms). 45,000 ms is 3.8x
    // that maximum, so it meets the 3x margin rule. See docs/testing.md
    // "Scanner test budgets (TKT-606)".
    testTimeout: 45_000,
    // TKT-606: beforeEach hooks run page.ready(), which waits up to BOUND_MS
    // (10,000 ms). The Vitest default hookTimeout is also 10,000 ms, so a
    // stalled hook would stop as a hook timeout before it reports its wait
    // label. 45,000 ms keeps BOUND_MS and asyncUtilTimeout below hookTimeout,
    // with the same 3.8x margin as testTimeout.
    hookTimeout: 45_000,
  },
})
