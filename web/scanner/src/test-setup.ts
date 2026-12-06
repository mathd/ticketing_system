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
// See docs/testing.md "Scanner test budgets (TKT-606)".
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
