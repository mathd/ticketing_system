import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import type { ProposedDecision } from './occurrence-coordinator'
import { planReconcileBatches } from './reconcile-batch'
import { createTestPage, destroyAllPages, mintOn } from './test/page-fixture'

// ST tier with batch planner fixtures (plan, checkpoint stage): queued entries
// come from the production store; the expected wire rows are written out from
// ADR-085 §7.4 and owner D31, not from a serializer run.

let dbName: string
beforeEach(() => {
  dbName = `plan-${crypto.randomUUID()}`
})
afterEach(() => destroyAllPages())

const time = '2026-10-02T10:00:00.123Z'
describe('wire rows (I5-05)', () => {
  it('sends explicit entry for a new normal row and local_decision only for a new refusal (I7-01)', async () => {
    const a = createTestPage({ dbName, ownerId: 'owner-a', renewalMs: 3_600_000 })
    await a.ready()
    const normal = await mintOn(a)
    const refusal = await mintOn(a, { type: 'refusal' })
    const decide = (occurrenceId: string, cause: 'transport_failure' | 'local_refusal'): ProposedDecision =>
      ({ kind: 'queue', occurrenceId, outcome: { family: 'queue', cause }, decidedAt: time })
    a.coordinator.latch(decide(normal.scan.occurrenceId, 'transport_failure'))
    a.coordinator.latch(decide(refusal.scan.occurrenceId, 'local_refusal'))
    await a.coordinator.repairAll()
    const batches = planReconcileBatches((await a.store().queued()).entries)
    const expected = [
      { qr_payload: normal.scan.qrPayload, occurrence_id: normal.scan.occurrenceId, occurred_at: normal.scan.occurredAt, event_type: 'entry' },
      { qr_payload: refusal.scan.qrPayload, occurrence_id: refusal.scan.occurrenceId, occurred_at: refusal.scan.occurredAt, local_decision: 'revocation_refused' },
    ].sort((x, y) => x.occurrence_id.localeCompare(y.occurrence_id))
    expect(batches).toStrictEqual([{ keys: expected.map((row) => row.occurrence_id), occurrences: expected }])
  })
})

describe('batch bound', () => {
  it('chunks valid rows by the request limit in queue order', async () => {
    const a = createTestPage({ dbName, ownerId: 'owner-a', renewalMs: 3_600_000 })
    await a.ready()
    for (let count = 0; count < 5; count += 1) {
      const { scan } = await mintOn(a)
      a.coordinator.latch({ kind: 'queue', occurrenceId: scan.occurrenceId, outcome: { family: 'queue', cause: 'transport_failure' }, decidedAt: time })
    }
    await a.coordinator.repairAll()
    const { entries } = await a.store().queued()
    const batches = planReconcileBatches(entries, 2)
    expect(batches.map((batch) => batch.keys.length)).toEqual([2, 2, 1])
    expect(batches.flatMap((batch) => batch.keys)).toEqual(entries.map((entry) => entry.key))
    expect(planReconcileBatches(entries.slice(0, 4), 2)).toHaveLength(2)
    expect(planReconcileBatches([])).toEqual([])
  })
})
