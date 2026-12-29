// Reconcile request batches (ADR-085 §7.4).
//
// A normal row sends its captured direction as event_type. A refusal sends
// local_decision only.

import type { QueuedEntry } from './occurrence-store'

/** The ReconcileRequest maxItems bound in services/access/api/openapi.yaml. */
export const RECONCILE_BATCH_LIMIT = 100

export type WireRow = { qr_payload: string; occurrence_id: string; occurred_at: string; event_type?: string; local_decision?: string }
export type ReconcileBatch = {
  /** The stored keys of the rows in this request, in request order. */
  keys: string[]
  occurrences: WireRow[]
}

function wireRow({ record }: QueuedEntry): WireRow {
  return {
    qr_payload: record.qrPayload,
    occurrence_id: record.occurrenceId,
    occurred_at: record.occurredAt,
    ...(record.localDecision === 'revocation_refused' ? { local_decision: record.localDecision } : { event_type: record.direction }),
  }
}

export function planReconcileBatches(entries: readonly QueuedEntry[], limit = RECONCILE_BATCH_LIMIT): ReconcileBatch[] {
  const batches: ReconcileBatch[] = []
  for (let from = 0; from < entries.length; from += limit) {
    const batch = entries.slice(from, from + limit)
    batches.push({ keys: batch.map((entry) => entry.key), occurrences: batch.map(wireRow) })
  }
  return batches
}
