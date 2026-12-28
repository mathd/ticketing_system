import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import App, { revocationTimeoutMs } from './App'
import { pageStorage } from './occurrence-readiness'
import { BOUND_MS } from './test/page-fixture'

// The download of the revocation list has a time limit. Before it, one request without an answer held each later refresh,
// also the one that the operator starts.

const voided = 'a8e94ed1-a02b-4cb7-a47b-a607f7b3872d'
type Call = { url: string; signal: AbortSignal }
let calls: Call[]
let answer: (call: Call, index: number) => Promise<Response>

const never = (call: Call) => new Promise<Response>((_resolve, reject) =>
  call.signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), { once: true }))
const page = (ids: string[], next: string | null = null) => Response.json({ ticket_ids: ids, next_cursor: next })
const reached = (count: number) => vi.waitFor(() => expect(calls.length).toBe(count), { timeout: BOUND_MS })
const refresh = () => fireEvent.click(screen.getByRole('button', { name: 'Refresh revocation list' }))
// Taken before a test replaces the timers: IndexedDB needs real macrotasks while the clock of the app stands still.
const realTimeout = globalThis.setTimeout
const until = async (done: () => boolean) => {
  // A real time limit and not a number of steps: a loaded machine needs more steps.
  const limit = Date.now() + BOUND_MS
  while (!done() && Date.now() < limit) await act(async () => { await new Promise((resolve) => { realTimeout(resolve, 0) }) })
  expect(done()).toBe(true)
}
const passLimit = () => act(async () => { await vi.advanceTimersByTimeAsync(revocationTimeoutMs) })

beforeEach(async () => {
  calls = []
  localStorage.setItem('scanner.device-token', 'device-token')
  vi.stubGlobal('fetch', vi.fn((url: string, init?: RequestInit) => {
    const call = { url, signal: init!.signal! }
    calls.push(call)
    return answer(call, calls.length - 1)
  }))
  answer = async () => page([])
  render(<App />)
  await vi.waitFor(() => expect(pageStorage.readyStore()).not.toBeNull(), { timeout: BOUND_MS })
  await reached(1)
  await screen.findByRole('button', { name: 'Refresh revocation list' })
  // The first download is complete when the page no longer says that it holds no list.
  await vi.waitFor(() => expect(screen.queryByText(/holds no revocation list yet/)).toBeNull(), { timeout: BOUND_MS })
  calls = []
})
afterEach(() => {
  vi.useRealTimers()
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})
/** Starts a download. A click joins one that still runs, so it clicks until a request goes out. */
async function startDownload() {
  const before = calls.length
  await until(() => { if (calls.length === before) refresh(); return calls.length > before })
}

it('asks once more for a page without an answer, and continues at the same page', async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
  answer = (call, index) => index === 0 ? Promise.resolve(page([], 'cursor-2')) : index === 1 ? never(call) : Promise.resolve(page([voided]))
  await startDownload()
  await until(() => calls.length === 2)
  await passLimit()
  await until(() => calls.length === 3)
  vi.useRealTimers()
  expect(calls[1].signal.aborted).toBe(true)
  expect(calls[2].url).toBe(calls[1].url)
  expect(calls[2].url).toContain('cursor=cursor-2')
  await vi.waitFor(async () => expect(await pageStorage.readyStore()!.isRevoked(voided)).toBe(true), { timeout: BOUND_MS })
})

it.each([
  ['no answer', never],
  ['headers without a body', (call: Call) => Promise.resolve(new Response(new ReadableStream({
    start(controller) { call.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError')), { once: true }) },
  }), { status: 200 }))],
])('ends after the second limit, and the next refresh works: %s', async (_name, stuck) => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
  answer = stuck
  await startDownload()
  refresh() // joins the download that is running
  await passLimit()
  await until(() => calls.length === 2)
  expect(calls.length).toBe(2)
  await passLimit()
  await until(() => calls[1].signal.aborted)
  // Nothing asks again on its own after the second limit.
  for (let step = 0; step < 20; step += 1) await act(async () => { await new Promise((resolve) => { realTimeout(resolve, 0) }) })
  expect(calls.length).toBe(2)
  answer = async () => page([voided])
  await startDownload()
  vi.useRealTimers()
  expect(calls.length).toBeGreaterThan(2)
  await vi.waitFor(async () => expect(await pageStorage.readyStore()!.isRevoked(voided)).toBe(true), { timeout: BOUND_MS })
})

it('does not repeat a refused or broken download at once', async () => {
  answer = () => Promise.reject(new TypeError('Failed to fetch'))
  await startDownload()
  await new Promise((resolve) => setTimeout(resolve, 50))
  expect(calls.length).toBe(1)
})
