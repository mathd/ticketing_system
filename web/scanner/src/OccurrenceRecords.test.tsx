import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import App from './App'
import { rawGet } from './test/raw-db'
import { instrumentTransactions, type Instrument } from './test/idb-instrument'
import { mintOn } from './test/page-fixture'
import type { StorageController } from './occurrence-readiness'
import { createTestPage, destroyAllPages, type TestPage } from './test/page-fixture'
import { STORE } from './occurrence-store'
const runtime = vi.hoisted(() => ({ storage: null as StorageController | null }))
vi.mock('./occurrence-readiness', async (load) => {
  const actual = await load<typeof import('./occurrence-readiness')>()
  return { ...actual, get pageStorage() { return runtime.storage! } }
})
let page: TestPage
let dbName: string

let instrument: Instrument | undefined
beforeEach(async () => {
  dbName = `app-records-${crypto.randomUUID()}`
  localStorage.clear()
  vi.stubGlobal('fetch', vi.fn(async (input: Request | string, init?: RequestInit) => {
    if (typeof input === 'string' && input.includes('voided-tickets')) return new Response(JSON.stringify({ ticket_ids: [], next_cursor: null }), { status: 200 })
    const rows = JSON.parse(init!.body as string).occurrences
    return new Response(JSON.stringify({ results: rows.map((row: { occurrence_id: string }) => ({ occurrence_id: row.occurrence_id, result: 'recorded' })) }), { status: 200 })
  }))
})
afterEach(() => { cleanup(); instrument?.restore(); instrument = undefined; destroyAllPages(); localStorage.clear(); vi.restoreAllMocks(); vi.unstubAllGlobals() })
it('shows a durable recovery notice after retirement and acknowledges only the notice', async () => {
  let clock = 1000
  const prior = createTestPage({ dbName: `${dbName}-notice`, now: () => clock }); await prior.ready()
  const { scan } = await mintOn(prior)
  clock += 31000; prior.destroy()
  page = createTestPage({ dbName: `${dbName}-notice`, now: () => clock }); runtime.storage = page.storage; await page.ready()
  localStorage.setItem('scanner.device-token', 'token')
  const view = render(<App />)
  const expected = `Recovered scanScan ${scan.occurrenceId} at ${scan.occurredAt}. Type: entry. Recovery cause: uncertain_recovery. Sync state: QUEUED.The prior result and physical passage are unknown. Do not admit from this notice.Acknowledge recovery notice`
  await waitFor(() => expect(screen.getByRole('region', { name: `Recovered scan ${scan.occurrenceId}` }).textContent).toBe(expected))
  fireEvent.click(await screen.findByRole('button', { name: 'Sync queued scans' }))
  await screen.findByText('Synced 1 offline scan(s).')
  await waitFor(() => expect(screen.getByRole('region', { name: `Recovered scan ${scan.occurrenceId}` }).textContent).toContain('Sync state: SYNCED.'))
  const before = await rawGet(`${dbName}-notice`, STORE.occurrences, scan.occurrenceId)
  instrument = instrumentTransactions(); instrument.inject('abort', { stores: [STORE.recoveryNotices], mode: 'readwrite' })
  fireEvent.click(screen.getByRole('button', { name: 'Acknowledge recovery notice' }))
  await screen.findByText('Notice acknowledgement failed. The notice remains.')
  fireEvent.click(screen.getByRole('button', { name: 'Acknowledge recovery notice' }))
  await waitFor(() => expect(screen.queryByRole('region', { name: `Recovered scan ${scan.occurrenceId}` })).toBeNull())
  expect(await rawGet(`${dbName}-notice`, STORE.occurrences, scan.occurrenceId)).toStrictEqual(before)
  view.unmount(); render(<App />)
  await waitFor(() => expect(page.storage.readyStore()).toBeTruthy())
  expect(screen.queryByRole('heading', { name: 'Recovered scan' })).toBeNull()
})
