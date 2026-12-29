import { afterEach, expect, it } from 'vitest'
import { STORE } from './occurrence-store'
import { instrumentTransactions, type Instrument } from './test/idb-instrument'
import { captured, createTestPage, destroyAllPages } from './test/page-fixture'

let instrument: Instrument | undefined
afterEach(() => { instrument?.restore(); instrument = undefined; destroyAllPages() })
const DECIDED = '2026-10-18T09:00:05.000Z'

it.each(['missing', 'aborted'] as const)('refuses marking when the occurrence is %s without throwing (C2I-2)', async (state) => {
  const page = createTestPage({ dbName: `mark-${crypto.randomUUID()}` })
  await page.ready()
  const scan = captured()
  if (state === 'aborted') {
    page.coordinator.register(scan)
    instrument = instrumentTransactions()
    instrument.inject('abort', { stores: [STORE.occurrences], mode: 'readwrite' })
    await expect(page.store().mintNormal(scan.occurrenceId)).rejects.toBeDefined()
    expect(page.coordinator.view(scan.occurrenceId)).toBeUndefined()
  }
  expect(page.coordinator.beginMarking(scan.occurrenceId)).toBe(false)
  expect(page.coordinator.canReserve(scan.occurrenceId)).toBe(false)
  expect(page.coordinator.pendingTargets()).toEqual([])
})

it.each(['missing', 'aborted'] as const)('refuses denial enrichment when the occurrence is %s without throwing (C2I-1)', async (state) => {
  const page = createTestPage({ dbName: `reason-${crypto.randomUUID()}` })
  await page.ready()
  const scan = captured()
  if (state === 'aborted') {
    page.coordinator.register(scan)
    instrument = instrumentTransactions()
    instrument.inject('abort', { stores: [STORE.occurrences], mode: 'readwrite' })
    await expect(page.store().mintNormal(scan.occurrenceId)).rejects.toBeDefined()
    expect(page.coordinator.view(scan.occurrenceId)).toBeUndefined()
    page.coordinator.latch({ kind: 'terminal', occurrenceId: scan.occurrenceId,
      outcome: { family: 'terminal', cause: 'cancelled', requestMayHaveBeenSent: false }, decidedAt: DECIDED })
  }
  expect(page.coordinator.captureDenialReason(scan.occurrenceId, 'already_redeemed')).toBe(false)
  expect(page.coordinator.pendingTargets()).toEqual([])
})
