// Refunds commerce may have applied without telling us (TKT-194).
//
// When a refund request times out or answers 5xx, the money may have moved. The
// only safe next step is replaying the SAME idempotency key. This process keeps
// offering that key until commerce settles it, for at most 24 hours and while it
// remains within the 1,000-entry bound. During that window it survives a new
// lookup, reload, navigation, and shift change to another operator.
//
// Holding that in the page, or in a hidden form field, does neither: request
// state dies with the request, and a browser-supplied field is not evidence of
// anything. An operator who simply looks the order up again would be offered a
// freshly keyed refund form on an order commerce deliberately leaves
// `completed` with quantity still refundable — one click from refunding a
// second time, to a customer who may already have been refunded once.
//
// So the server holds it, keyed by organizer and order, which is the scope the
// risk actually has: it is the ORDER that has an outstanding refund, not the
// person who happened to submit it.
//
// **The saved retry has a known replacement: TKT-201.** It exists only because
// there is no commerce read of an order's refunds — ADR-042 puts it plainly:
// *"the durable answer is a read, not a store."* Once TKT-201 lands that read,
// the page can ASK commerce what it applied instead of remembering what it sent,
// and the saved retry can go.
//
// **The active claim is a separate control and stays (TKT-616, ADR-042).** While
// one request sends a refund for an order, this process admits no other refund
// for that order: a submission with the same key waits for the active request and
// shows its result, and a submission with another key is refused before it
// reaches Commerce. A read cannot do this, because a read cannot see a request
// that is still in flight. The claim does not depend on the saved retry: the
// retry's expiry, eviction or retirement does not release it. Only the request
// that acquired it releases it, after it has saved or settled its retry.
//
// **Limits, stated rather than implied.** This is in-memory, like the session
// store it sits beside (TKT-190). It does not survive a restart and is not
// shared between replicas — the back office runs as a single container today,
// and a second one would need this in Postgres or Redis. A restart during an
// outage therefore still loses the key; that residual is named in ADR-042. What
// it is not is the far larger everyday window of "the operator looked the order
// up again", which this closes. The claim lasts as long as the local dispatch,
// which the five-second upstream deadline bounds, so a request that this process
// timed out can still run at Commerce after the claim ends.
import type { RefundCompletion } from './order-actions';
import type { RefundInput } from './order-console';

type Entry = { request: RefundInput; recordedAt: number };

/**
 * How long an unresolved refund keeps blocking new ones.
 *
 * Long, deliberately. The failure this guards is rare and expensive, and the
 * cost of holding it too long is that an operator must reconcile a refund by
 * hand — which is the correct outcome — while the cost of dropping it too early
 * is refunding a customer twice.
 */
export const UNRESOLVED_TTL_MS = 24 * 60 * 60 * 1000;

/**
 * A bound, so a pathological run of outages cannot grow this without limit.
 *
 * This and the TTL are defensive rather than based on measured demand. The
 * eviction direction matters: dropping the oldest keeps the newest ambiguous
 * request available for recovery.
 */
export const MAX_UNRESOLVED = 1000;

/**
 * The refund one request is sending now, for one organizer and order (TKT-616).
 *
 * `completion` always resolves, with the owner's result or with a failure marker. It
 * never rejects: a rejection that no waiter handles would end the Node process and
 * lose every claim and saved retry.
 *
 * The tracker gives the same object for one claim for as long as that claim is held.
 * Compare two values by identity to tell a claim from a later claim with the same key.
 */
export type ActiveRefund = {
  /** The request the owner sends: its exact key and its effective terms. */
  readonly request: RefundInput;
  readonly completion: Promise<RefundCompletion>;
  /**
   * Commerce's scoped staff detail named this exact key as abandoned while the claim
   * was held. The owner then does not save a retry for it.
   */
  readonly confirmedAbandoned: boolean;
};

/** What only the request that acquired a claim holds. */
export interface RefundClaimHandle {
  readonly claim: ActiveRefund;
  /**
   * Ends the claim if this handle still holds it. A handle whose claim already ended
   * returns false and changes nothing, also when another request now holds a claim
   * with the same key.
   */
  release(): boolean;
  /** Resolves the shared completion. Only the first call has an effect. */
  settle(value: RefundCompletion): void;
}

export interface UnresolvedRefundTracker {
  /**
   * Saves `request` as the order's unresolved refund. It replaces any saved entry for
   * the order, starts a new window from now, and takes the newest eviction position.
   */
  note(organizerId: string, request: RefundInput): void;
  find(organizerId: string, orderId: string): RefundInput | undefined;
  clear(organizerId: string, orderId: string, idempotencyKey: string): boolean;
  /** The refund being sent for this order now, or undefined. */
  active(organizerId: string, orderId: string): ActiveRefund | undefined;
  /**
   * Claims the order for `request`. Call it only in the same synchronous turn as an
   * `active` check that found no claim. It throws when the order is already claimed,
   * because two owners would send two refunds.
   */
  acquire(organizerId: string, request: RefundInput): RefundClaimHandle;
  /**
   * Records that Commerce confirmed this exact key as abandoned, on the active claim
   * that holds it. Returns false when no claim holds this key. The claim stays held.
   */
  confirmAbandoned(organizerId: string, orderId: string, idempotencyKey: string): boolean;
}

type Claim = {
  request: RefundInput;
  completion: Promise<RefundCompletion>;
  confirmedAbandoned: boolean;
  /** The one public view of this claim. */
  view: ActiveRefund;
};

/** Creates one isolated tracker. Production owns the instance exported below. */
export function createUnresolvedRefundTracker(
  clock: () => number = Date.now,
): UnresolvedRefundTracker {
  const outstanding = new Map<string, Entry>();
  const claims = new Map<string, Claim>();
  // Organizer and order ids are UUIDs, which compare without case: staff A can type
  // an order in upper case and staff B in lower case (TKT-525).
  const key = (organizerId: string, orderId: string) =>
    `${organizerId.toLowerCase()} ${orderId.toLowerCase()}`;

  return {
    note(organizerId, request) {
      const k = key(organizerId, request.orderId);
      // Remove first: a Map keeps the insertion position of a key it already holds,
      // and the refreshed entry must not be the next one evicted. Removing first also
      // keeps a refresh in a full map from evicting another entry.
      outstanding.delete(k);
      if (outstanding.size >= MAX_UNRESOLVED) {
        // Dropping the oldest keeps the new ambiguous request recoverable.
        const oldest = outstanding.keys().next();
        if (!oldest.done) outstanding.delete(oldest.value);
      }
      outstanding.set(k, { request, recordedAt: clock() });
    },

    find(organizerId, orderId) {
      const k = key(organizerId, orderId);
      const entry = outstanding.get(k);
      if (!entry) return undefined;
      if (clock() - entry.recordedAt > UNRESOLVED_TTL_MS) {
        outstanding.delete(k);
        return undefined;
      }
      return entry.request;
    },

    clear(organizerId, orderId, idempotencyKey) {
      const k = key(organizerId, orderId);
      if (outstanding.get(k)?.request.idempotencyKey !== idempotencyKey) return false;
      return outstanding.delete(k);
    },

    active(organizerId, orderId) {
      const claim = claims.get(key(organizerId, orderId));
      return claim?.view;
    },

    acquire(organizerId, request) {
      const k = key(organizerId, request.orderId);
      if (claims.has(k)) throw new Error('refund claim already held for this organizer and order');
      let resolve!: (value: RefundCompletion) => void;
      const completion = new Promise<RefundCompletion>((done) => {
        resolve = done;
      });
      const claim: Claim = {
        request,
        completion,
        confirmedAbandoned: false,
        view: {
          request,
          completion,
          // Read when used, so a confirmation recorded later is visible to the owner.
          get confirmedAbandoned() {
            return claim.confirmedAbandoned;
          },
        },
      };
      claims.set(k, claim);
      return {
        claim: claim.view,
        release() {
          // Identity, not key: a stale handle must not end a later claim on the same key.
          if (claims.get(k) !== claim) return false;
          return claims.delete(k);
        },
        settle(value) {
          resolve(value);
        },
      };
    },

    confirmAbandoned(organizerId, orderId, idempotencyKey) {
      const claim = claims.get(key(organizerId, orderId));
      if (claim?.request.idempotencyKey !== idempotencyKey) return false;
      claim.confirmedAbandoned = true;
      return true;
    },
  };
}

/** Unresolved refunds and active refund claims held by this back-office process. */
export const unresolvedRefunds = createUnresolvedRefundTracker();
