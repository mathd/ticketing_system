import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { STORE } from './occurrence-store'
import { instrumentTransactions, type Instrument } from './test/idb-instrument'
import { createTestPage, destroyAllPages } from './test/page-fixture'
import { V1_STORES, V2_STORES, openRaw, rawGetAll, rawPut, rawStoreNames, seedDatabase } from './test/raw-db'

// ST tier: the production version-3 upgrade over literal version-1 and
// version-2 databases (shapes from 98e70e80 and ec336db8).

let dbName: string
let instrument: Instrument | undefined

beforeEach(() => {
  dbName = `mig-${crypto.randomUUID()}`
})
afterEach(() => {
  instrument?.restore()
  instrument = undefined
  destroyAllPages()
})

const page = (ownerId: string) => createTestPage({ dbName, ownerId, renewalMs: 3_600_000 })
const TICKET = 'a8e94ed1-a02b-4cb7-a47b-a607f7b3872d'
const old = { occurrenceId: 'old-row', qrPayload: 'qr-old', occurredAt: '2026-10-01T10:00:00.111Z', actuated: false, createdAt: '2026-10-01T10:00:00.112Z' }

// Every version-3 scanner since TKT-558 refuses a database without one of these stores, so a rollback needs all of them.
const SCHEMA = ['export_receipts', 'held_disposals', 'legacy_classes', 'occurrences', 'recovery_notices', 'revocation_meta', 'revocations']

describe('version-3 upgrade', () => {
  it('creates the complete schema on an empty device (source 0)', async () => {
    const a = page('owner-a')
    await a.ready()
    expect(await rawStoreNames(dbName)).toEqual(SCHEMA)
  })

  it.each([
    [1, V1_STORES, {}],
    [2, V2_STORES, { revocations: [{ ticketID: TICKET }], revocation_meta: [{ key: 'pull:fingerprint-a', completedAt: '2026-10-01T09:00:00Z' }] }],
  ] as const)('upgrades a version-%i database without scan records and keeps its revocation list', async (version, stores, rows) => {
    await seedDatabase(dbName, version, [...stores], rows as unknown as Record<string, unknown[]>)
    const a = page('owner-a')
    await a.ready()
    expect(await rawStoreNames(dbName)).toEqual(SCHEMA)
    expect(await a.store().isRevoked(TICKET.toUpperCase())).toBe(version === 2)
    expect(await a.store().revocationPull('fingerprint-a')).toEqual(version === 2 ? { completedAt: '2026-10-01T09:00:00Z' } : {})
  })

  // One record in any state is enough: this code cannot tell which ones Access still needs.
  it.each([1, 2].flatMap((version) => ['PENDING', 'QUEUED', 'ACTUATED', 'SYNCED', 'RESOLVED', 'MYSTERY'].map((state) => [version, state] as const)))(
    'refuses a version-%i database with a %s record and changes nothing', async (version, state) => {
      const stores = version === 1 ? V1_STORES : V2_STORES
      await seedDatabase(dbName, version, stores, { occurrences: [{ ...old, state }] })
      const a = page('owner-a')
      a.storage.start()
      await a.waitFor('failed')
      expect(a.storage.state()).toMatchObject({ status: 'failed', cause: 'old_records' })
      expect(a.storage.readyStore()).toBeNull()
      const raw = await openRaw(dbName)
      expect([raw.version, [...raw.objectStoreNames].sort()]).toEqual([version, stores.map((store) => store.name).sort()])
      raw.close()
      expect(await rawGetAll(dbName, STORE.occurrences)).toStrictEqual([{ ...old, state }])
      // A retry gives the same answer, and not a generic one.
      a.storage.retry()
      await a.waitFor('failed')
      expect(a.storage.state()).toMatchObject({ generation: 2, cause: 'old_records' })
    })

  it('shows an old row that a version-3 database already has, and neither sends nor deletes it', async () => {
    await page('owner-a').ready()
    destroyAllPages()
    const rows = [{ ...old, state: 'QUEUED' }, { ...old, occurrenceId: 'old-synced', state: 'SYNCED', result: 'recorded', retentionFrom: '2020-01-01T00:00:00Z' }]
    for (const row of rows) await rawPut(dbName, STORE.occurrences, row)
    const b = page('owner-b')
    await b.ready()
    const read = await b.store().queued()
    expect(read.entries).toEqual([])
    expect(read.warnings).toEqual([...rows].map((row) => ({ key: row.occurrenceId, problem: 'not a current-format record' }))
      .sort((x, y) => x.key.localeCompare(y.key)))
    expect(await b.store().deleteOldRecords()).toBe(0)
    expect(await rawGetAll(dbName, STORE.occurrences)).toHaveLength(2)
  })

  it('refuses an already-v3 database without the metadata stores and keeps its data (MG-02)', async () => {
    const row = { occurrenceId: 'tkt399-row', qrPayload: 'qr', occurredAt: '2026-10-10T10:00:00Z', state: 'QUEUED', actuated: false, createdAt: '2026-10-10T10:00:00Z', direction: 'exit' }
    await seedDatabase(dbName, 3, V2_STORES, { occurrences: [row] })
    instrument = instrumentTransactions()
    const a = page('owner-a')
    a.storage.start()
    await a.waitFor('failed')
    expect(a.storage.state()).toMatchObject({ status: 'failed', cause: 'incompatible_schema' })
    expect(a.storage.readyStore()).toBeNull()
    expect(instrument.calls).toEqual([])
    instrument.restore()
    instrument = undefined
    expect(await rawStoreNames(dbName)).toEqual(['occurrences', 'revocation_meta', 'revocations'])
    expect(await rawGetAll(dbName, STORE.occurrences)).toStrictEqual([row])
  })
})
