import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { RETENTION_MS, STORE } from './occurrence-store'
import { instrumentTransactions, type Instrument } from './test/idb-instrument'
import { createTestPage, destroyAllPages, eventually, mintOn } from './test/page-fixture'
import { rawGet, rawGetAll, rawPut } from './test/raw-db'

// ST tier: the 30-day retention of the scan records that Access has (ADR-085 §2.5). The rule that matters is the refusal: a record
// that Access neither accepted online nor reconciled is never deleted, however old it is.

const NOW = Date.UTC(2026, 11, 28)
const DAY = 24 * 60 * 60 * 1000
const daysAgo = (days: number) => new Date(NOW - days * DAY).toISOString()
let dbName: string
let instrument: Instrument | undefined

beforeEach(() => { dbName = `retention-${crypto.randomUUID()}` })
afterEach(() => {
  instrument?.restore()
  instrument = undefined
  destroyAllPages()
  vi.restoreAllMocks()
})

const page = (extra: { cleanupDelayMs?: number; cleanupIntervalMs?: number; now?: () => number } = {}) =>
  createTestPage({ dbName, ownerId: 'owner-a', now: () => NOW, renewalMs: 3_600_000, ...extra })

const transport = { family: 'queue', cause: 'transport_failure' } as const
const reserved = { family: 'actuation', cause: 'reserved' } as const
const denied = { family: 'terminal', cause: 'denied', status: 409, latchId: 'latch-1', reason: 'refunded' } as const
/** A decided row of another page, scanned 90 days ago. */
const row = (id: string, change: Record<string, unknown>) => ({
  occurrenceId: id, qrPayload: 'a.b.c', occurredAt: daysAgo(90), createdAt: daysAgo(90), actuated: false,
  ownerId: 'owner-old', leaseExpiresAt: 0, recordFormat: 1, direction: 'entry', localOutcome: transport, decidedAt: daysAgo(90), ...change,
})
const synced = (id: string, retentionFrom?: string) =>
  row(id, { state: 'SYNCED', result: 'recorded', ...(retentionFrom === undefined ? {} : { retentionFrom }) })
const ids = async (store: string = STORE.occurrences) =>
  (await rawGetAll(dbName, store) as Array<{ occurrenceId: string }>).map((entry) => entry.occurrenceId).sort()

describe('retention of scan records', () => {
  it('is 30 days', () => expect(RETENTION_MS).toBe(30 * DAY))

  it('deletes each reconcile result after 30 days, and not before', async () => {
    const a = page()
    await a.ready()
    for (const [id, state, result] of [['recorded', 'SYNCED', 'recorded'], ['synced', 'SYNCED', 'synced'], ['conflict', 'RESOLVED', 'conflict'], ['rejected', 'RESOLVED', 'rejected']] as const) {
      await rawPut(dbName, STORE.occurrences, row(`old-${id}`, { state, result, retentionFrom: daysAgo(30) }))
      await rawPut(dbName, STORE.occurrences, row(`new-${id}`, { state, result, retentionFrom: new Date(NOW - 30 * DAY + 1).toISOString() }))
    }
    expect(await a.store().deleteOldRecords()).toBe(4)
    expect(await ids()).toEqual(['new-conflict', 'new-recorded', 'new-rejected', 'new-synced'])
  })

  it('deletes a scan that Access accepted online 30 days after the first cleanup, not after the scan', async () => {
    let clock = NOW
    const a = page({ now: () => clock })
    await a.ready()
    const accepted = row('accepted', { state: 'ACTUATED', actuated: true, localOutcome: reserved })
    await rawPut(dbName, STORE.occurrences, accepted)
    expect(await a.store().deleteOldRecords()).toBe(0)
    expect(await rawGetAll(dbName, STORE.occurrences)).toStrictEqual([{ ...accepted, retentionFrom: new Date(NOW).toISOString() }])
    clock = NOW + 30 * DAY - 1
    expect(await a.store().deleteOldRecords()).toBe(0)
    clock = NOW + 30 * DAY
    expect(await a.store().deleteOldRecords()).toBe(1)
    expect(await ids()).toEqual([])
  })

  // retentionFrom is set on purpose: only the state and the result may decide.
  it.each([
    ['PENDING', { state: 'PENDING', localOutcome: undefined, decidedAt: undefined }],
    ['QUEUED', { state: 'QUEUED' }],
    ['QUEUED with a result', { state: 'QUEUED', result: 'recorded' }],
    ['an unreadable ACTUATED row', { state: 'ACTUATED', actuated: false, localOutcome: reserved }],
    ['a local decision without a result', { state: 'RESOLVED', localOutcome: denied }],
    ['an unknown result', { state: 'RESOLVED', result: 'lost' }],
    ['an unreadable row', { state: 'SYNCED', result: 'recorded', ownerId: '' }],
  ])('never deletes %s', async (_name, change) => {
    const a = page()
    await a.ready()
    const kept = row('kept', { ...change, retentionFrom: daysAgo(400) })
    await rawPut(dbName, STORE.occurrences, kept)
    await rawPut(dbName, STORE.occurrences, synced('control', daysAgo(31)))
    expect(await a.store().deleteOldRecords()).toBe(1)
    expect(await rawGetAll(dbName, STORE.occurrences)).toStrictEqual([kept])
  })

  it('starts the 30 days at the first cleanup after the result', async () => {
    let clock = NOW
    const a = page({ now: () => clock })
    await a.ready()
    await rawPut(dbName, STORE.occurrences, synced('undated'))
    await rawPut(dbName, STORE.occurrences, synced('unreadable-date', 'yesterday'))
    expect(await a.store().deleteOldRecords()).toBe(0)
    expect(await rawGet(dbName, STORE.occurrences, 'undated')).toStrictEqual(synced('undated', new Date(NOW).toISOString()))
    clock = NOW + 30 * DAY - 1
    expect(await a.store().deleteOldRecords()).toBe(0)
    clock = NOW + 30 * DAY
    expect(await a.store().deleteOldRecords()).toBe(2)
    expect(await ids()).toEqual([])
  })

  it('keeps a record while its recovery notice waits for the operator, then deletes both', async () => {
    const a = page()
    await a.ready()
    await rawPut(dbName, STORE.occurrences, synced('noticed', daysAgo(60)))
    await rawPut(dbName, STORE.recoveryNotices, { occurrenceId: 'noticed', cause: 'uncertain_recovery', recoveredAt: daysAgo(90) })
    expect(await a.store().deleteOldRecords()).toBe(0)
    expect(await a.store().acknowledgeNotice('noticed')).toBe('acknowledged')
    expect(await a.store().deleteOldRecords()).toBe(1)
    expect([await ids(), await ids(STORE.recoveryNotices)]).toEqual([[], []])
  })

  it('deletes a reconciled pre-upgrade row with its class, and never a held one', async () => {
    const a = page()
    await a.ready()
    for (const legacyClass of ['M01', 'M02', 'other', 'unclassifiable']) {
      const { recordFormat: _format, ...legacy } = synced(legacyClass, daysAgo(60)) as Record<string, unknown>
      await rawPut(dbName, STORE.occurrences, legacy)
      await rawPut(dbName, STORE.legacyClasses, { occurrenceId: legacyClass, legacyClass, sourceVersion: 2 })
    }
    // A pre-upgrade scan that still waits for its sync. No state check of the current format protects it.
    await rawPut(dbName, STORE.occurrences, { ...synced('waiting', daysAgo(60)), state: 'QUEUED' })
    await rawPut(dbName, STORE.legacyClasses, { occurrenceId: 'waiting', legacyClass: 'M02', sourceVersion: 2 })
    const kept = ['M01', 'unclassifiable', 'waiting']
    expect(await a.store().deleteOldRecords()).toBe(2)
    expect([await ids(), await ids(STORE.legacyClasses)]).toEqual([kept, kept])
  })

  // Two tabs list the same row before either writes. The first one dates it. The second one must not take that for an old
  // date, or a record would go at once and not after 30 days.
  it('does not delete a row that another tab dates at the same time', async () => {
    const a = page()
    const b = createTestPage({ dbName, ownerId: 'owner-b', now: () => NOW, renewalMs: 3_600_000 })
    await Promise.all([a.ready(), b.ready()])
    for (let index = 0; index < 150; index += 1) await rawPut(dbName, STORE.occurrences, synced(`row-${index}`))
    expect(await Promise.all([a.store().deleteOldRecords(), b.store().deleteOldRecords()])).toEqual([0, 0])
    expect((await ids()).length).toBe(150)
  })

  it('works in batches of 100', async () => {
    const a = page()
    await a.ready()
    for (let index = 0; index < 250; index += 1) await rawPut(dbName, STORE.occurrences, synced(`row-${index}`, daysAgo(60)))
    instrument = instrumentTransactions()
    expect(await a.store().deleteOldRecords()).toBe(250)
    expect(instrument.calls.map((call) => call.mode)).toEqual(['readonly', 'readwrite', 'readwrite', 'readwrite'])
  })

  it('runs after storage is ready and again at the interval', async () => {
    await page().ready().then(() => undefined)
    destroyAllPages()
    await rawPut(dbName, STORE.occurrences, synced('first', daysAgo(60)))
    const a = page({ cleanupDelayMs: 5, cleanupIntervalMs: 5 })
    await a.ready()
    await vi.waitFor(async () => expect(await ids()).toEqual([]), { timeout: 10_000 })
    await rawPut(dbName, STORE.occurrences, synced('second', daysAgo(60)))
    await vi.waitFor(async () => expect(await ids()).toEqual([]), { timeout: 10_000 })
  })

  it('stops when the page stops', async () => {
    const a = page({ cleanupDelayMs: 5, cleanupIntervalMs: 5 })
    await a.ready()
    const cleanup = vi.spyOn(a.store(), 'deleteOldRecords')
    await eventually(() => cleanup.mock.calls.length > 0, 'first cleanup')
    a.destroy()
    const calls = cleanup.mock.calls.length
    await new Promise((resolve) => setTimeout(resolve, 60))
    expect(cleanup.mock.calls.length).toBe(calls)
  })
})

describe('lease renewal', () => {
  it('reads only the scans of this page, and nothing when none is open', async () => {
    const a = page()
    await a.ready()
    await rawPut(dbName, STORE.occurrences, synced('old', daysAgo(1)))
    instrument = instrumentTransactions()
    expect(await a.store().renewOwnedPending()).toBe(0)
    expect(instrument.calls).toEqual([])
    const { scan } = await mintOn(a)
    const getAll = vi.spyOn(IDBObjectStore.prototype, 'getAll')
    expect(await a.store().renewOwnedPending()).toBe(1)
    expect(getAll).not.toHaveBeenCalled()
    a.coordinator.latch({ kind: 'terminal', occurrenceId: scan.occurrenceId, outcome: denied, decidedAt: daysAgo(0) })
    expect(a.coordinator.possiblyPending()).toEqual([scan.occurrenceId])
    // A final write that failed leaves the row PENDING, so its lease still needs the renewal.
    const write = vi.spyOn(a.store(), 'persistDecision').mockRejectedValueOnce(new Error('storage failed'))
    expect((await a.coordinator.persist(scan.occurrenceId)).durable).toBe('failed')
    expect(await a.store().renewOwnedPending()).toBe(1)
    write.mockRestore()
    await a.coordinator.persist(scan.occurrenceId)
    expect(a.coordinator.possiblyPending()).toEqual([])
  })
})
