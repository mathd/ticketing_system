// Durable occurrence store, database version 3 (ADR-085 §2, §7; ADR-025 §3).
//
// Every write is one guarded IndexedDB transaction. A write result follows the
// transaction's complete or abort event, never request success. The store
// borrows the page coordinator: it reads the latched decision and the scan
// phase from it and reports mint and mark settlement to it. The store never
// owns the page owner lock and never releases it.
//
// Version 3 is a storage barrier. The version-2 reader cannot open this
// database, so it never sees a new-format row. This code does not read rows of
// version 1 or 2: the upgrade refuses a database that has them (§7.4).

import type { DecisionWriter, FinalDecision, PageCoordinator, TerminalDecision, TransitionResult } from './occurrence-coordinator'
import {
  RECONCILE_RESULTS,
  RECORD_FORMAT,
  readCurrentRecord,
  sameOutcome,
  scanType,
  type CurrentRecord,
  type ReconcileResult,
  type ScanType,
  type ScanDirection,
} from './occurrence-model'

export const OCCURRENCE_DB = 'gate-occurrences'
export const OCCURRENCE_DB_VERSION = 3
export const PENDING_LEASE_MS = 30_000
export const LEASE_RENEWAL_MS = 10_000
/** How long the device keeps a scan record that Access has: an online acceptance or a reconcile result (ADR-085 §2.5). */
export const RETENTION_MS = 30 * 24 * 60 * 60 * 1000
const CLEANUP_BATCH = 100

export const STORE = {
  occurrences: 'occurrences',
  revocations: 'revocations',
  revocationMeta: 'revocation_meta',
  recoveryNotices: 'recovery_notices',
} as const
export const REQUIRED_STORES: readonly string[] = Object.values(STORE)
/**
 * Stores of the held and pre-upgrade records, which this code no longer has. They stay empty. An earlier version-3 scanner
 * refuses a database without them, so a rollback would stop every device whose database this code created.
 */
const ROLLBACK_STORES = [['legacy_classes', 'occurrenceId'], ['held_disposals', 'occurrenceId'], ['export_receipts', 'receiptId']] as const

export type RecoveryNotice = {
  occurrenceId: string
  cause: 'uncertain_recovery'
  recoveredAt: string
  acknowledgedAt?: string
}
export type NoticeView = {
  occurrenceId: string
  occurredAt: string | undefined
  type: ScanType | undefined
  direction?: ScanDirection
  cause: 'uncertain_recovery'
  syncState: string
}

export type QueuedEntry = { key: string; record: CurrentRecord }
export type StorageWarning = { key: IDBValidKey; problem: string }

export type RecoveryReport = {
  recovered: string[]
  liveOwner: string[]
  notEligible: string[]
  failed: Array<{ occurrenceId: string; error: unknown }>
}

export type ActuationResult =
  | { reserved: true }
  | { reserved: false; why: 'own_existing_actuation' | 'missing' | 'foreign' | 'refusal' | 'ineligible_state' | 'not_marking' | 'invalid_record' }

export type ReconcileApplyResult =
  | { status: 'applied'; retired: number; alreadyApplied: number }
  | { status: 'invalid'; why: string }
  | { status: 'incompatible'; key: string }

export type StoreMode = 'initializing' | 'ready' | 'draining' | 'closed'

/** A write that did not commit. phase says where it failed. */
export class StorageWriteError extends Error {
  readonly operation: string
  readonly phase: 'create' | 'body' | 'abort' | 'inactive'
  constructor(operation: string, phase: 'create' | 'body' | 'abort' | 'inactive', cause: unknown) {
    super(`${operation}: transaction ${phase === 'create' ? 'could not start' : 'did not commit'}`, { cause })
    this.name = 'StorageWriteError'
    this.operation = operation
    this.phase = phase
  }
}

const STRICT: IDBTransactionOptions = { durability: 'strict' }
const DEFAULT: IDBTransactionOptions = { durability: 'default' }

export function requestDone<T>(request: IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    request.onsuccess = () => resolve(request.result)
    request.onerror = () => reject(request.error)
  })
}

type TransactionHooks = { onComplete?: () => void; onAbort?: () => void }

/**
 * Runs body inside one transaction and resolves with its value only after the
 * complete event. The observers are attached when the transaction is created.
 * A body failure aborts the transaction, so a half-written body never commits.
 */
function runTransaction<T>(
  db: IDBDatabase,
  operation: string,
  storeNames: string | string[],
  mode: IDBTransactionMode,
  options: IDBTransactionOptions | undefined,
  body: (tx: IDBTransaction) => Promise<T> | T,
  hooks: TransactionHooks = {},
): Promise<T> {
  let tx: IDBTransaction
  try {
    tx = options ? db.transaction(storeNames, mode, options) : db.transaction(storeNames, mode)
  } catch (cause) {
    hooks.onAbort?.()
    return Promise.reject(new StorageWriteError(operation, 'create', cause))
  }
  return new Promise<T>((resolve, reject) => {
    let outcome: { ok: true; value: T } | { ok: false; error: unknown } | undefined
    tx.oncomplete = () => {
      hooks.onComplete?.()
      if (outcome?.ok) resolve(outcome.value)
      else reject(new StorageWriteError(operation, outcome ? 'body' : 'inactive', outcome && !outcome.ok ? outcome.error : undefined))
    }
    tx.onabort = () => {
      hooks.onAbort?.()
      reject(new StorageWriteError(operation, outcome && !outcome.ok ? 'body' : 'abort', outcome && !outcome.ok ? outcome.error : tx.error))
    }
    let pending: Promise<T> | T
    try {
      pending = body(tx)
    } catch (error) {
      outcome = { ok: false, error }
      try { tx.abort() } catch { /* the transaction already finished */ }
      return
    }
    Promise.resolve(pending).then(
      (value) => { outcome = { ok: true, value } },
      (error) => {
        outcome = { ok: false, error }
        try { tx.abort() } catch { /* the transaction already finished */ }
      },
    )
  })
}

/** Aborts the transaction and ends the body with a refusal value. Nothing commits. */
class Refusal<T> {
  readonly value: T
  constructor(value: T) { this.value = value }
}

async function refusing<T>(operation: () => Promise<T>): Promise<T> {
  try {
    return await operation()
  } catch (error) {
    if (error instanceof StorageWriteError && error.phase === 'body' && error.cause instanceof Refusal) {
      return (error.cause as Refusal<T>).value
    }
    throw error
  }
}

const isObject = (value: unknown): value is Record<string, unknown> =>
  typeof value === 'object' && value !== null && !Array.isArray(value)

/** True for a row that the retention covers: Access accepted the scan online, or it gave a reconcile result. */
const canExpire = (raw: unknown): raw is Record<string, unknown> & { occurrenceId: IDBValidKey } =>
  isObject(raw) && (raw.state === 'ACTUATED'
    || ((raw.state === 'SYNCED' || raw.state === 'RESOLVED') && RECONCILE_RESULTS.includes(raw.result as ReconcileResult)))

/**
 * Creates the stores of version 3. A database of version 1 or 2 that has scan records is refused: the abort leaves the
 * old version and its records unchanged. One without records upgrades, so its revocation list stays.
 */
function upgrade(request: IDBOpenDBRequest, oldVersion: number, onOldRecords: () => void) {
  const db = request.result
  const tx = request.transaction
  if (!tx) throw new Error('upgrade without a version-change transaction')
  if (!db.objectStoreNames.contains(STORE.occurrences)) db.createObjectStore(STORE.occurrences, { keyPath: 'occurrenceId' })
  if (!db.objectStoreNames.contains(STORE.revocations)) db.createObjectStore(STORE.revocations, { keyPath: 'ticketID' })
  if (!db.objectStoreNames.contains(STORE.revocationMeta)) db.createObjectStore(STORE.revocationMeta, { keyPath: 'key' })
  if (!db.objectStoreNames.contains(STORE.recoveryNotices)) db.createObjectStore(STORE.recoveryNotices, { keyPath: 'occurrenceId' })
  for (const [name, keyPath] of ROLLBACK_STORES) if (!db.objectStoreNames.contains(name)) db.createObjectStore(name, { keyPath })
  if (oldVersion === 0) return
  const count = tx.objectStore(STORE.occurrences).count()
  count.onsuccess = () => {
    if (count.result === 0) return
    onOldRecords()
    tx.abort()
  }
}

/**
 * Starts the version-3 open. The caller owns the request: it can abandon it and close a late connection.
 * onOldRecords runs before the request fails, when the database has scan records of an older scanner.
 */
export function requestOccurrenceDatabase(factory: IDBFactory, dbName: string, onOldRecords: () => void): IDBOpenDBRequest {
  const request = factory.open(dbName, OCCURRENCE_DB_VERSION)
  request.onupgradeneeded = (event) => upgrade(request, event.oldVersion, onOldRecords)
  return request
}

/** A version-3 database without every required store is incompatible: TKT-399's three-store schema, for example. */
export function missingStores(db: IDBDatabase): string[] {
  return REQUIRED_STORES.filter((name) => !db.objectStoreNames.contains(name))
}

export interface OccurrenceStore extends DecisionWriter {
  readonly db: IDBDatabase
  mode(): StoreMode
  setMode(mode: StoreMode): void

  mintNormal(occurrenceId: string): Promise<CurrentRecord>
  mintRefusal(occurrenceId: string): Promise<CurrentRecord>
  reserveActuation(occurrenceId: string): Promise<ActuationResult>
  persistDecision(decision: FinalDecision): Promise<TransitionResult>
  enrichDenial(decision: TerminalDecision, reason: string): Promise<TransitionResult>
  applyReconcileResults(submitted: readonly string[], results: ReadonlyArray<{ occurrence_id: string; result: string }>): Promise<ReconcileApplyResult>
  renewOwnedPending(): Promise<number>
  recoverDeadOwners(): Promise<RecoveryReport>
  /**
   * Dates each record that Access accepted online or reconciled since the last cleanup, deletes the ones that have their
   * date for the retention time, and returns the number of deleted records. No other record is ever deleted.
   */
  deleteOldRecords(): Promise<number>
  queued(): Promise<{ entries: QueuedEntry[]; warnings: StorageWarning[] }>

  readNotices(): Promise<NoticeView[]>
  acknowledgeNotice(occurrenceId: string): Promise<'acknowledged' | 'alreadySame' | 'missing'>

  isRevoked(ticketID: string): Promise<boolean>
  mergeRevoked(ticketIDs: string[]): Promise<void>
  completeRevocationPull(fingerprint: string, completedAt: string): Promise<void>
  revocationPull(fingerprint: string): Promise<{ completedAt?: string }>

  /** Raw read of one stored occurrence, for diagnostics and tests. */
  get(occurrenceId: IDBValidKey): Promise<unknown>
}

export type OccurrenceStoreOptions = {
  db: IDBDatabase
  coordinator: PageCoordinator
  generation: number
  now?: () => number
  leaseMs?: number
}

type RevocationMeta = { key: `pull:${string}`; completedAt: string }

export function createOccurrenceStore(options: OccurrenceStoreOptions): OccurrenceStore {
  const { db, coordinator, generation } = options
  const now = options.now ?? Date.now
  const leaseMs = options.leaseMs ?? PENDING_LEASE_MS
  let mode: StoreMode = 'initializing'
  const iso = () => new Date(now()).toISOString()

  const requireMode = (operation: string, allowed: readonly StoreMode[]) => {
    if (!allowed.includes(mode)) throw new StorageWriteError(operation, 'create', new Error(`store is ${mode}`))
  }

  const mint = async (occurrenceId: string, type: ScanType): Promise<CurrentRecord> => {
    const operation = type === 'normal' ? 'mintNormal' : 'mintRefusal'
    const view = coordinator.view(occurrenceId)
    if (!view) throw new Error(`occurrence ${occurrenceId} is not registered on this page`)
    if (view.captured.type !== type) throw new Error(`occurrence ${occurrenceId} is not a ${type} scan`)
    const observer = coordinator.mintStarted(occurrenceId)
    try {
      requireMode(operation, ['ready'])
    } catch (error) {
      observer.aborted()
      throw error
    }
    const { captured } = view
    const base = {
      occurrenceId: captured.occurrenceId,
      qrPayload: captured.qrPayload,
      occurredAt: captured.occurredAt,
      createdAt: captured.createdAt,
      state: 'PENDING' as const,
      actuated: false,
      ownerId: coordinator.ownerId,
      leaseExpiresAt: now() + leaseMs,
      recordFormat: RECORD_FORMAT,
    }
    const record: CurrentRecord = captured.type === 'normal'
      ? { ...base, direction: captured.direction }
      : { ...base, localDecision: 'revocation_refused' }
    return runTransaction(db, operation, STORE.occurrences, 'readwrite', STRICT, (tx) => {
      // add, not put: a duplicate id aborts instead of overwriting another row.
      tx.objectStore(STORE.occurrences).add(record)
      return record
    }, { onComplete: observer.committed, onAbort: observer.aborted })
  }

  const store: OccurrenceStore = {
    db,
    generation,
    mode: () => mode,
    setMode(next) {
      mode = next
    },

    mintNormal: (occurrenceId) => mint(occurrenceId, 'normal'),
    mintRefusal: (occurrenceId) => mint(occurrenceId, 'refusal'),

    async reserveActuation(occurrenceId) {
      const view = coordinator.view(occurrenceId)
      if (!view || view.mark !== 'none' || !coordinator.canReserve(occurrenceId)) return { reserved: false, why: 'not_marking' }
      requireMode('reserveActuation', ['initializing', 'ready', 'draining'])
      const decidedAt = iso()
      const observer = coordinator.markStarted(occurrenceId, decidedAt)
      let result: ActuationResult = { reserved: false, why: 'missing' }
      let existingDecidedAt: string | undefined
      try {
        return await runTransaction(db, 'reserveActuation', STORE.occurrences, 'readwrite', STRICT, async (tx) => {
          const os = tx.objectStore(STORE.occurrences)
          const raw = await requestDone(os.get(occurrenceId))
          const read = readCurrentRecord(raw)
          if (raw === undefined) result = { reserved: false, why: 'missing' }
          else if (!read.ok) result = { reserved: false, why: 'invalid_record' }
          else if (read.record.ownerId !== coordinator.ownerId) result = { reserved: false, why: 'foreign' }
          else if (scanType(read.record) !== 'normal') result = { reserved: false, why: 'refusal' }
          else if (read.record.state === 'ACTUATED') {
            result = { reserved: false, why: 'own_existing_actuation' }
            existingDecidedAt = read.record.decidedAt
          }
          else if (read.record.state !== 'PENDING') result = { reserved: false, why: 'ineligible_state' }
          // actuated:false needs no check here: readCurrentRecord refuses an actuated PENDING row.
          else if (!coordinator.canReserve(occurrenceId)) result = { reserved: false, why: 'not_marking' }
          else {
            os.put({
              ...read.record,
              state: 'ACTUATED',
              actuated: true,
              localOutcome: { family: 'actuation', cause: 'reserved' },
              decidedAt,
            })
            result = { reserved: true }
          }
          return result
        }, {
          onComplete: () => {
            if (result.reserved) observer.reserved()
            else if (result.why === 'own_existing_actuation') observer.reserved(existingDecidedAt)
            else observer.notReserved()
          },
          onAbort: observer.aborted,
        })
      } catch (error) {
        observer.aborted()
        throw error
      }
    },

    async persistDecision(decision) {
      // Only the coordinator's latched decision can be written. A caller cannot
      // supply another decision for a latched occurrence (I1).
      if (coordinator.latched(decision.occurrenceId) !== decision) return { status: 'ineligible', why: 'not the latched decision' }
      if (decision.kind === 'actuation') return { status: 'ineligible', why: 'actuation is written by the reservation' }
      requireMode('persistDecision', ['initializing', 'ready', 'draining'])
      const targetState = decision.kind === 'queue' ? 'QUEUED' : 'RESOLVED'
      return runTransaction(db, 'persistDecision', STORE.occurrences, 'readwrite', STRICT, async (tx): Promise<TransitionResult> => {
        const os = tx.objectStore(STORE.occurrences)
        const raw = await requestDone(os.get(decision.occurrenceId))
        if (raw === undefined) return { status: 'missing' }
        const read = readCurrentRecord(raw)
        if (!read.ok) return { status: 'ineligible', why: read.problem }
        const row = read.record
        if (row.ownerId !== coordinator.ownerId) return { status: 'foreign' }
        const type = scanType(row)
        const refusalDecision = decision.kind === 'queue' && decision.outcome.cause === 'local_refusal'
        const refusalCancellation = decision.kind === 'terminal' && (decision.outcome.cause === 'cancelled' || (decision.outcome.cause === 'stopped' && decision.outcome.checkpoint === 'send'))
          && decision.outcome.requestMayHaveBeenSent === false
        if (type === 'refusal' ? !refusalDecision && !refusalCancellation : refusalDecision) return { status: 'ineligible', why: 'decision does not match the scan type' }
        if (row.state === 'PENDING') {
          os.put({ ...row, state: targetState, localOutcome: decision.outcome, decidedAt: decision.decidedAt })
          return { status: 'changed' }
        }
        if (row.state === targetState && row.localOutcome && row.decidedAt === decision.decidedAt) {
          const stored = row.localOutcome
          const same = sameOutcome(stored, decision.outcome)
            // An enriched denial still satisfies its unknown-reason target (TKT-558 D11).
            || (decision.kind === 'terminal' && decision.outcome.cause === 'denied' && decision.outcome.reason === null
              && stored.family === 'terminal' && stored.cause === 'denied' && stored.latchId === decision.outcome.latchId
              && stored.status === decision.outcome.status)
          if (same) return { status: 'alreadySame' }
        }
        return { status: 'ineligible', why: `row is ${row.state}` }
      })
    },

    async enrichDenial(decision, reason) {
      if (coordinator.latched(decision.occurrenceId) !== decision) return { status: 'ineligible', why: 'not the latched decision' }
      const target = decision.outcome
      if (target.cause !== 'denied' || target.reason !== null || !reason) return { status: 'ineligible', why: 'not an unknown-reason denial' }
      requireMode('enrichDenial', ['initializing', 'ready', 'draining'])
      return runTransaction(db, 'enrichDenial', STORE.occurrences, 'readwrite', STRICT, async (tx): Promise<TransitionResult> => {
        const os = tx.objectStore(STORE.occurrences)
        const raw = await requestDone(os.get(decision.occurrenceId))
        if (raw === undefined) return { status: 'missing' }
        const read = readCurrentRecord(raw)
        if (!read.ok) return { status: 'ineligible', why: read.problem }
        const row = read.record
        if (row.ownerId !== coordinator.ownerId) return { status: 'foreign' }
        const stored = row.localOutcome
        if (row.state !== 'RESOLVED' || stored?.family !== 'terminal' || stored.cause !== 'denied'
          || stored.latchId !== target.latchId || stored.status !== target.status || row.decidedAt !== decision.decidedAt) {
          return { status: 'ineligible', why: 'row is not this denial' }
        }
        if (stored.reason === reason) return { status: 'alreadySame' }
        if (stored.reason !== null) return { status: 'ineligible', why: 'reason already recorded' }
        // Only the reason changes: state, identity, type, times and the latch stay.
        os.put({ ...row, localOutcome: { ...stored, reason } })
        return { status: 'changed' }
      })
    },

    async applyReconcileResults(submitted, results) {
      // Validate the whole response before any write (I7, TKT-558 D17).
      const submittedKeys = new Set(submitted)
      if (submittedKeys.size !== submitted.length) return { status: 'invalid', why: 'a submitted id repeats' }
      const planned = new Map<string, ReconcileResult>()
      for (const entry of results) {
        if (!submittedKeys.has(entry.occurrence_id)) return { status: 'invalid', why: 'a result names an id that was not submitted' }
        if (planned.has(entry.occurrence_id)) return { status: 'invalid', why: 'a result repeats an id' }
        if (!RECONCILE_RESULTS.includes(entry.result as ReconcileResult)) return { status: 'invalid', why: 'a result is outside the contract' }
        planned.set(entry.occurrence_id, entry.result as ReconcileResult)
      }
      if (planned.size !== submittedKeys.size) return { status: 'invalid', why: 'a submitted id has no result' }
      requireMode('applyReconcileResults', ['initializing', 'ready', 'draining'])

      return refusing(() => runTransaction(db, 'applyReconcileResults', STORE.occurrences, 'readwrite', STRICT, async (tx): Promise<ReconcileApplyResult> => {
        const os = tx.objectStore(STORE.occurrences)
        const writes: Record<string, unknown>[] = []
        let alreadyApplied = 0
        for (const [id, result] of planned) {
          const raw = await requestDone(os.get(id))
          const retired = result === 'recorded' || result === 'synced' ? 'SYNCED' : 'RESOLVED'
          const read = readCurrentRecord(raw)
          if (read.ok && read.record.state === 'QUEUED') {
            writes.push({ ...read.record, state: retired, result })
            continue
          }
          if (isObject(raw) && raw.state === retired && raw.result === result) {
            alreadyApplied += 1
            continue
          }
          // A changed row aborts the whole batch: no peer is retired without it.
          throw new Refusal<ReconcileApplyResult>({ status: 'incompatible', key: id })
        }
        for (const next of writes) os.put(next)
        return { status: 'applied', retired: writes.length, alreadyApplied }
      }))
    },

    async renewOwnedPending() {
      requireMode('renewOwnedPending', ['ready'])
      // The coordinator knows every occurrence that this page minted, so the renewal reads only those rows and not the
      // whole store: it runs every 10 s for the life of the page.
      const candidates = coordinator.possiblyPending()
      if (candidates.length === 0) return 0
      // One transaction reads, checks and writes, so a snapshot never lands after a decision.
      return runTransaction(db, 'renewOwnedPending', STORE.occurrences, 'readwrite', DEFAULT, async (tx) => {
        const os = tx.objectStore(STORE.occurrences)
        const leaseExpiresAt = now() + leaseMs
        let renewed = 0
        for (const id of candidates) {
          const read = readCurrentRecord(await requestDone(os.get(id)))
          if (read.ok && read.record.state === 'PENDING' && read.record.ownerId === coordinator.ownerId) {
            os.put({ ...read.record, leaseExpiresAt })
            renewed += 1
          }
        }
        return renewed
      })
    },

    async recoverDeadOwners() {
      requireMode('recoverDeadOwners', ['initializing', 'ready'])
      const report: RecoveryReport = { recovered: [], liveOwner: [], notEligible: [], failed: [] }
      const candidates = await runTransaction(db, 'recoverDeadOwners.list', STORE.occurrences, 'readonly', undefined, async (tx) => {
        const rows = await requestDone(tx.objectStore(STORE.occurrences).getAll())
        return rows.flatMap((raw) => {
          const read = readCurrentRecord(raw)
          if (!read.ok) return []
          const row = read.record
          return row.state === 'PENDING' && row.ownerId !== coordinator.ownerId ? [{ occurrenceId: row.occurrenceId, ownerId: row.ownerId }] : []
        })
      })

      for (const candidate of candidates) {
        try {
          const outcome = await coordinator.lock.runIfOwnerAbsent(candidate.ownerId, () =>
            runTransaction(db, 'recoverDeadOwners', [STORE.occurrences, STORE.recoveryNotices], 'readwrite', STRICT, async (tx) => {
              const os = tx.objectStore(STORE.occurrences)
              const raw = await requestDone(os.get(candidate.occurrenceId))
              const read = readCurrentRecord(raw)
              // Re-read every predicate under the dead owner's lock.
              if (!read.ok) return false
              const row = read.record
              if (row.state !== 'PENDING' || row.ownerId !== candidate.ownerId || row.ownerId === coordinator.ownerId) return false
              const reloadPredecessor = coordinator.recoverOwnerId !== undefined && row.ownerId === coordinator.recoverOwnerId
              if (!(reloadPredecessor || row.leaseExpiresAt <= now())) return false
              // The row and its notice commit together, or neither does (I8, TKT-558 D7).
              os.put({ ...row, state: 'QUEUED', localOutcome: { family: 'queue', cause: 'uncertain_recovery' } })
              const notice: RecoveryNotice = { occurrenceId: row.occurrenceId, cause: 'uncertain_recovery', recoveredAt: iso() }
              tx.objectStore(STORE.recoveryNotices).put(notice)
              return true
            })
          )
          if (!outcome.ran) report.liveOwner.push(candidate.occurrenceId)
          else if (outcome.value) report.recovered.push(candidate.occurrenceId)
          else report.notEligible.push(candidate.occurrenceId)
        } catch (error) {
          report.failed.push({ occurrenceId: candidate.occurrenceId, error })
        }
      }
      return report
    },

    async deleteOldRecords() {
      requireMode('deleteOldRecords', ['ready'])
      const cutoff = now() - RETENTION_MS
      // No date yet, or an unreadable one: the row is due for its date.
      const retentionTime = (raw: Record<string, unknown>) => typeof raw.retentionFrom === 'string' ? Date.parse(raw.retentionFrom) : NaN
      const due = (raw: Record<string, unknown>) => !(retentionTime(raw) > cutoff)
      const candidates = await runTransaction(db, 'deleteOldRecords.list', STORE.occurrences, 'readonly', undefined, async (tx) =>
        (await requestDone(tx.objectStore(STORE.occurrences).getAll())).flatMap((raw) => canExpire(raw) && due(raw) ? [raw.occurrenceId] : []))

      let deleted = 0
      // Small transactions: a scan that arrives during the cleanup waits for one batch at most.
      for (let from = 0; from < candidates.length; from += CLEANUP_BATCH) {
        if (mode !== 'ready') break
        deleted += await runTransaction(db, 'deleteOldRecords', [STORE.occurrences, STORE.recoveryNotices], 'readwrite', DEFAULT, async (tx) => {
          const os = tx.objectStore(STORE.occurrences)
          const notices = tx.objectStore(STORE.recoveryNotices)
          let count = 0
          for (const key of candidates.slice(from, from + CLEANUP_BATCH)) {
            // Read every predicate again in the transaction that deletes.
            const raw: unknown = await requestDone(os.get(key))
            const notice = await requestDone(notices.get(key) as IDBRequest<RecoveryNotice | undefined>)
            if (!canExpire(raw) || !due(raw)) continue
            if (!readCurrentRecord(raw).ok) continue
            if (Number.isNaN(retentionTime(raw))) {
              // The first cleanup after the answer starts the retention. The sync does not write this date, so it leaves a
              // row that differs from the queued one in its state and its result only.
              os.put({ ...raw, retentionFrom: iso() })
              continue
            }
            // The operator still has to see this notice, and it names the record.
            if (notice && notice.acknowledgedAt === undefined) continue
            os.delete(key)
            notices.delete(key)
            count += 1
          }
          return count
        })
      }
      return deleted
    },

    async queued() {
      return runTransaction(db, 'queued', STORE.occurrences, 'readonly', undefined, async (tx) => {
        const os = tx.objectStore(STORE.occurrences)
        const keys = await requestDone(os.getAllKeys())
        const rows = await requestDone(os.getAll())
        const entries: QueuedEntry[] = []
        const warnings: StorageWarning[] = []
        rows.forEach((raw, index) => {
          const read = readCurrentRecord(raw)
          if (!read.ok) {
            warnings.push({ key: keys[index], problem: read.problem })
            return
          }
          if (read.record.state === 'QUEUED') entries.push({ key: read.record.occurrenceId, record: read.record })
        })
        return { entries, warnings }
      })
    },

    async readNotices() {
      return runTransaction(db, 'readNotices', [STORE.recoveryNotices, STORE.occurrences], 'readonly', undefined, async (tx) => {
        const notices = await requestDone(tx.objectStore(STORE.recoveryNotices).getAll() as IDBRequest<RecoveryNotice[]>)
        const views: NoticeView[] = []
        for (const notice of notices) {
          if (notice.acknowledgedAt !== undefined) continue
          const read = readCurrentRecord(await requestDone(tx.objectStore(STORE.occurrences).get(notice.occurrenceId)))
          views.push({
            occurrenceId: notice.occurrenceId,
            occurredAt: read.ok ? read.record.occurredAt : undefined,
            type: read.ok ? scanType(read.record) : undefined,
            ...(read.ok && read.record.direction !== undefined ? { direction: read.record.direction } : {}),
            cause: notice.cause,
            syncState: read.ok ? read.record.state : 'unreadable',
          })
        }
        return views
      })
    },

    async acknowledgeNotice(occurrenceId) {
      return runTransaction(db, 'acknowledgeNotice', STORE.recoveryNotices, 'readwrite', STRICT, async (tx) => {
        const os = tx.objectStore(STORE.recoveryNotices)
        const notice = await requestDone(os.get(occurrenceId) as IDBRequest<RecoveryNotice | undefined>)
        if (!notice) return 'missing' as const
        if (notice.acknowledgedAt !== undefined) return 'alreadySame' as const
        os.put({ ...notice, acknowledgedAt: iso() } satisfies RecoveryNotice)
        return 'acknowledged' as const
      })
    },

    async isRevoked(ticketID) {
      return runTransaction(db, 'isRevoked', STORE.revocations, 'readonly', undefined, async (tx) =>
        (await requestDone(tx.objectStore(STORE.revocations).get(ticketID.toLowerCase()))) !== undefined)
    },
    async mergeRevoked(ticketIDs) {
      await runTransaction(db, 'mergeRevoked', STORE.revocations, 'readwrite', undefined, (tx) => {
        for (const ticketID of ticketIDs) tx.objectStore(STORE.revocations).put({ ticketID: ticketID.toLowerCase() })
      })
    },
    async completeRevocationPull(fingerprint, completedAt) {
      await runTransaction(db, 'completeRevocationPull', STORE.revocationMeta, 'readwrite', undefined, (tx) => {
        tx.objectStore(STORE.revocationMeta).put({ key: `pull:${fingerprint}`, completedAt } satisfies RevocationMeta)
      })
    },
    async revocationPull(fingerprint) {
      return runTransaction(db, 'revocationPull', STORE.revocationMeta, 'readonly', undefined, async (tx) => {
        const meta = await requestDone(tx.objectStore(STORE.revocationMeta).get(`pull:${fingerprint}`) as IDBRequest<RevocationMeta | undefined>)
        return meta?.completedAt === undefined ? {} : { completedAt: meta.completedAt }
      })
    },

    async get(occurrenceId) {
      return runTransaction(db, 'get', STORE.occurrences, 'readonly', undefined, (tx) => requestDone(tx.objectStore(STORE.occurrences).get(occurrenceId)))
    },
  }
  return store
}
