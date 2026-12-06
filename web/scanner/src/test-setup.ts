// The occurrence queue (ADR-025 §D3) makes IndexedDB part of the scan path;
// jsdom has none, so every suite runs over fake-indexeddb.
import 'fake-indexeddb/auto'
import { configure } from '@testing-library/dom'

// TKT-606: most scanner waits use the Testing Library default (1,000 ms).
// Under CPU starvation, testTimeout=15,000 alone still gave 6 Testing Library
// wait misses (shaping t15_1). 5,000 ms is 0.4x the 11,786 ms largest
// passing-test duration in all recorded loaded runs (CPU-pinned). Per-wait
// margin is not measured: the runs measured whole tests, not single waits.
// This limit stays below 3x on purpose: one wait checks one DOM step and must
// fail with its DOM dump well before testTimeout and hookTimeout (45,000 ms).
// Real-time limits outside this default (not changed by TKT-606):
// - App.sync.test.tsx T5 findByText(waitingNote, {}, { timeout: 3_000 }) runs
//   inside a 5,000 ms instrument.hold(), so the hold watchdog bounds it.
// - occurrence-recovery.test.ts vi.waitFor(..., { timeout: 2_000 }) does not
//   read asyncUtilTimeout.
// - The IDB hold watchdog (test/idb-instrument.ts hold(), 3,000 ms default,
//   5,000 ms in App.sync.test.tsx) is now below or equal to this default while
//   a transaction is held.
// - Production deadlines in entry-scan.ts, for Entry and Exit scans: the
//   local deadline (3,000 ms, real productionScanClock) and the send and
//   response deadline (30,000 ms). App reconcileTimeoutMs (15,000 ms) runs on
//   real timers except in the fake-timer tests of App.sync.test.tsx.
//   This default is now above the 3,000 ms scan deadline.
configure({ asyncUtilTimeout: 5_000 })

type TestLockCallback<T> = (lock: Lock | null) => PromiseLike<T> | T

class TestLockManager {
  private readonly held = new Set<string>()
  private readonly waiters = new Map<string, Array<() => void>>()

  async request<T>(
    name: string,
    optionsOrCallback: LockOptions | TestLockCallback<T>,
    callbackArgument?: TestLockCallback<T>,
  ): Promise<T> {
    const options = typeof optionsOrCallback === 'function' ? {} : optionsOrCallback
    const callback = typeof optionsOrCallback === 'function' ? optionsOrCallback : callbackArgument
    if (!callback) throw new TypeError('lock callback is required')

    if (options.ifAvailable && this.held.has(name)) return callback(null)
    while (this.held.has(name)) {
      await new Promise<void>((resolve) => {
        const waiting = this.waiters.get(name) ?? []
        waiting.push(resolve)
        this.waiters.set(name, waiting)
      })
    }

    this.held.add(name)
    try {
      return await callback({ name, mode: options.mode ?? 'exclusive' } as Lock)
    } finally {
      this.held.delete(name)
      const next = this.waiters.get(name)?.shift()
      if (next) next()
    }
  }
}

if (!navigator.locks) {
  Object.defineProperty(navigator, 'locks', {
    configurable: true,
    value: new TestLockManager(),
  })
}
