import { beforeEach, describe, expect, it } from 'vitest';

import type { RefundCompletion } from '../src/lib/order-actions';
import {
  MAX_UNRESOLVED,
  UNRESOLVED_TTL_MS,
  createUnresolvedRefundTracker,
} from '../src/lib/unresolved-refunds';

const ORG = 'org-1';
const ORDER = '11111111-1111-4111-8111-111111111111';
const OTHER_ORDER = '22222222-2222-4222-8222-222222222222';
// Hex letters, so the upper-case spelling is the same order and another string.
const LETTER_ORDER = '9abcdef0-1111-4111-8111-111111111111';
const K1 = 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee';
const K2 = 'ffffffff-1111-4222-8333-444444444444';

const req = (orderId: string, idempotencyKey: string, reason = 'customer called') => ({
  orderId,
  idempotencyKey,
  quantity: 1,
  reason,
});

/** Fails with a named error when the completion has not resolved after a short wait. */
function bounded<T>(promise: Promise<T> | undefined): Promise<T> {
  return Promise.race([
    promise as Promise<T>,
    new Promise<T>((_, fail) => setTimeout(() => fail(new Error('the completion did not resolve')), 200)),
  ]);
}

let now = 1_000_000;
let refunds = createUnresolvedRefundTracker(() => now);

beforeEach(() => {
  now = 1_000_000;
  refunds = createUnresolvedRefundTracker(() => now);
});

const SETTLED = { outcome: 'completed', quantity: 1 } as const;

describe('an outstanding refund outlives the request that produced it (TKT-194)', () => {
  it('keeps independent tracker instances isolated', () => {
    const other = createUnresolvedRefundTracker(() => now);
    refunds.note(ORG, req(ORDER, K1));

    expect(other.find(ORG, ORDER)).toBeUndefined();
    expect(refunds.find(ORG, ORDER)).toMatchObject({ idempotencyKey: K1 });
  });

  // Commerce leaves the order `completed` with quantity still refundable. A
  // later lookup must retain the unsettled key instead of offering a fresh one.
  it('is still there on a later, unrelated request', () => {
    refunds.note(ORG, req(ORDER, K1));
    expect(refunds.find(ORG, ORDER)).toMatchObject({ idempotencyKey: K1 });
  });

  it('is scoped to the order, not to whoever submitted it', () => {
    refunds.note(ORG, req(ORDER, K1));
    // A different operator on the same order sees it across a shift change.
    expect(refunds.find(ORG, ORDER)).toBeDefined();
    expect(refunds.find(ORG, OTHER_ORDER)).toBeUndefined();
    expect(refunds.find('another-org', ORDER)).toBeUndefined();
  });

  // The forged/stale-provenance defect, from the other side: the store is the
  // only source of the key, so a later request naming a different key cannot
  // displace the one that actually became ambiguous.
  it('matches the order and organizer without case, but keeps the key as typed', () => {
    const upperOrder = '9ABCDEF0-1111-4111-8111-111111111111';
    refunds.note('ORG-AB', req(upperOrder, K1));

    expect(refunds.find('org-ab', upperOrder.toLowerCase())).toMatchObject({ idempotencyKey: K1 });
    expect(refunds.clear('org-ab', upperOrder.toLowerCase(), K1.toUpperCase())).toBe(false);
    expect(refunds.clear('org-ab', upperOrder.toLowerCase(), K1)).toBe(true);
  });

  // TKT-616 (D22, D32). Only the owner of the order's claim saves a retry, so a save
  // replaces the entry: an ambiguous answer starts a new window for the saved request.
  it('replaces the entry for the order when a request is saved again', () => {
    refunds.note(ORG, req(ORDER, K1, 'first'));
    refunds.note(ORG, req(ORDER, K2, 'second'));
    expect(refunds.find(ORG, ORDER)).toEqual(req(ORDER, K2, 'second'));
  });

  it('is gone once commerce has settled it', () => {
    refunds.note(ORG, req(ORDER, K1));
    expect(refunds.clear(ORG, ORDER, K1)).toBe(true);
    expect(refunds.find(ORG, ORDER)).toBeUndefined();
  });

  it('does not clear an outstanding request when another key settles', () => {
    refunds.note(ORG, req(ORDER, K1));

    expect(refunds.clear(ORG, ORDER, K2)).toBe(false);
    expect(refunds.find(ORG, ORDER)).toMatchObject({ idempotencyKey: K1 });
  });

  it('expires, so one outage does not block an order forever', () => {
    now = 1_000;
    refunds.note(ORG, req(ORDER, K1));
    now = 1_000 + UNRESOLVED_TTL_MS;
    expect(refunds.find(ORG, ORDER)).toBeDefined();
    now++;
    expect(refunds.find(ORG, ORDER)).toBeUndefined();
  });

  it('starts a new window when a live entry is saved again late in its window', () => {
    now = 1_000;
    refunds.note(ORG, req(ORDER, K1));
    now = 1_000 + UNRESOLVED_TTL_MS - 10;
    refunds.note(ORG, req(ORDER, K1));
    // Past the old deadline, inside the new one.
    now = 1_000 + UNRESOLVED_TTL_MS + 10;
    expect(refunds.find(ORG, ORDER)).toMatchObject({ idempotencyKey: K1 });
    now = 1_000 + UNRESOLVED_TTL_MS - 10 + UNRESOLVED_TTL_MS;
    expect(refunds.find(ORG, ORDER)).toBeDefined();
    now++;
    expect(refunds.find(ORG, ORDER)).toBeUndefined();
  });

  // Bounded like the session map, and bounded in the direction that keeps the
  // newest entries: dropping a record is what costs money, so the eviction must
  // not throw away what just happened.
  it('stays bounded, evicting the oldest', () => {
    for (let i = 0; i < MAX_UNRESOLVED; i++) {
      refunds.note(ORG, req(`order-${i}`, `key-${i}`));
    }
    refunds.note(ORG, req('one-more', K2));
    expect(refunds.find(ORG, 'one-more')).toBeDefined();
    expect(refunds.find(ORG, 'order-0')).toBeUndefined();
    expect(refunds.find(ORG, `order-${MAX_UNRESOLVED - 1}`)).toBeDefined();
  });

  it('moves a refreshed entry to the newest position', () => {
    for (let i = 0; i < MAX_UNRESOLVED; i++) {
      refunds.note(ORG, req(`order-${i}`, `key-${i}`));
    }
    // Refresh the oldest, then add one past the bound.
    refunds.note(ORG, req('order-0', 'key-0'));
    refunds.note(ORG, req('one-more', K2));
    expect(refunds.find(ORG, 'order-0')).toMatchObject({ idempotencyKey: 'key-0' });
    expect(refunds.find(ORG, 'order-1')).toBeUndefined();
    expect(refunds.find(ORG, 'order-2')).toBeDefined();
    expect(refunds.find(ORG, 'one-more')).toBeDefined();
  });

  // A9.3. A refresh in a full map evicts nothing.
  it('evicts nothing when an entry of a full map is refreshed', () => {
    for (let i = 0; i < MAX_UNRESOLVED; i++) {
      refunds.note(ORG, req(`order-${i}`, `key-${i}`));
    }
    refunds.note(ORG, req('order-500', 'key-500'));
    for (let i = 0; i < MAX_UNRESOLVED; i++) {
      expect(refunds.find(ORG, `order-${i}`)).toMatchObject({ idempotencyKey: `key-${i}` });
    }
  });
});

// TKT-616 (D21, D35, D37). The active claim: one request sends a refund for an order
// at a time. It is separate from the saved retry.
describe('the active refund claim (TKT-616)', () => {
  const settled: RefundCompletion = { kind: 'failed', request: req(ORDER, K1) };

  it('holds one claim per organizer and order, with UUID case folded', () => {
    const owner = refunds.acquire('ORG-AB', req(LETTER_ORDER.toUpperCase(), K1));

    expect(refunds.active('org-ab', LETTER_ORDER)).toMatchObject({ request: req(LETTER_ORDER.toUpperCase(), K1), settlement: null });
    expect(() => refunds.acquire('org-ab', req(LETTER_ORDER, K2))).toThrow('already held');
    expect(refunds.active('org-ab', OTHER_ORDER)).toBeUndefined();
    expect(refunds.active('another-org', LETTER_ORDER)).toBeUndefined();
    expect(createUnresolvedRefundTracker(() => now).active('org-ab', LETTER_ORDER)).toBeUndefined();
    // A claim is not a saved retry.
    expect(refunds.find('org-ab', LETTER_ORDER)).toBeUndefined();
    expect(refunds.active('org-ab', LETTER_ORDER)).toBe(owner.claim);
    owner.finish(settled);
    expect(refunds.active('org-ab', LETTER_ORDER)).toBeUndefined();
  });

  it('is ended only by the handle that acquired it, and shares one completion that resolves once', async () => {
    const first = refunds.acquire(ORG, req(ORDER, K1));
    const waiter = refunds.active(ORG, ORDER)?.completion;
    const peer = refunds.acquire(ORG, req(OTHER_ORDER, K1));
    const otherTracker = createUnresolvedRefundTracker(() => now);
    const foreign = otherTracker.acquire(ORG, req(ORDER, K1));
    // Each claim is held before its own handle ends it.
    expect(refunds.active(ORG, OTHER_ORDER)).toBe(peer.claim);
    expect(otherTracker.active(ORG, ORDER)).toBe(foreign.claim);

    foreign.finish(settled);
    peer.finish(settled);
    expect(refunds.active(ORG, OTHER_ORDER)).toBeUndefined();
    expect(otherTracker.active(ORG, ORDER)).toBeUndefined();
    expect(refunds.active(ORG, ORDER)).toBe(first.claim);

    // finish ends the claim and resolves its completion in the same turn (ADR-042 §6):
    // a callback attached before finish has run after one microtask checkpoint.
    const seen: RefundCompletion[] = [];
    void first.claim.completion.then((value) => seen.push(value));
    first.finish(settled);
    expect(refunds.active(ORG, ORDER)).toBeUndefined();
    await Promise.resolve();
    expect(seen).toEqual([settled]);
    expect(await bounded(waiter)).toEqual(settled);

    // A stale handle cannot end a later claim, even one with the same key, cannot
    // change the completion it already resolved, and cannot resolve the later one.
    const second = refunds.acquire(ORG, req(ORDER, K1));
    const laterWaiter = second.claim.completion;
    first.finish({ kind: 'failed', request: req(ORDER, K2) });
    expect(refunds.active(ORG, ORDER)).toBe(second.claim);
    expect(await first.claim.completion).toEqual(settled);
    const secondResult: RefundCompletion = { kind: 'failed', request: req(OTHER_ORDER, K2) };
    second.finish(secondResult);
    expect(await bounded(laterWaiter)).toEqual(secondResult);
  });

  it('stays held when the saved retry expires', () => {
    now = 1_000;
    refunds.note(ORG, req(ORDER, K1));
    const owner = refunds.acquire(ORG, req(ORDER, K1));
    now = 1_000 + UNRESOLVED_TTL_MS + 1;
    expect(refunds.find(ORG, ORDER)).toBeUndefined();
    expect(refunds.active(ORG, ORDER)).toBe(owner.claim);
    owner.finish(settled);
    expect(refunds.active(ORG, ORDER)).toBeUndefined();
  });

  it('stays held when the saved retry is evicted', () => {
    refunds.note(ORG, req(ORDER, K1));
    const owner = refunds.acquire(ORG, req(ORDER, K1));
    for (let i = 0; i < MAX_UNRESOLVED; i++) {
      refunds.note(ORG, req(`order-${i}`, `key-${i}`));
    }
    expect(refunds.find(ORG, ORDER)).toBeUndefined();
    expect(refunds.active(ORG, ORDER)).toBe(owner.claim);
    owner.finish(settled);
    expect(refunds.active(ORG, ORDER)).toBeUndefined();
  });

  it('records a confirmation only for its exact key, and stays held', () => {
    refunds.note(ORG, req(ORDER, K1));
    const owner = refunds.acquire(ORG, req(ORDER, K1));

    expect(refunds.confirmSettled(ORG, ORDER, K2, SETTLED)).toBe(false);
    expect(refunds.confirmSettled(ORG, ORDER, K1.toUpperCase(), SETTLED)).toBe(false);
    expect(refunds.active(ORG, ORDER)?.settlement).toBeNull();
    expect(refunds.confirmSettled(ORG, OTHER_ORDER, K1, SETTLED)).toBe(false);
    expect(refunds.clear(ORG, ORDER, K1)).toBe(true);
    expect(refunds.confirmSettled(ORG, ORDER, K1, SETTLED)).toBe(true);
    expect(refunds.active(ORG, ORDER)).toMatchObject({ request: req(ORDER, K1), settlement: SETTLED });
    expect(owner.claim.settlement).toBe(SETTLED);
    expect(refunds.active(ORG, ORDER)).toBe(owner.claim);
    owner.finish(settled);
    expect(refunds.active(ORG, ORDER)).toBeUndefined();
    expect(refunds.confirmSettled(ORG, ORDER, K1, SETTLED)).toBe(false);
  });
});
