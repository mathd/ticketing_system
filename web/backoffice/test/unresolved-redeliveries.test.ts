import { beforeEach, describe, expect, it } from 'vitest';

import {
  MAX_UNRESOLVED_REDELIVERIES,
  UNRESOLVED_REDELIVERY_TTL_MS,
  createUnresolvedRedeliveryTracker,
} from '../src/lib/unresolved-redeliveries';

// After a resend whose
// outcome is unknown, the order keeps offering the key that may have partially executed,
// because only that key can resume it.
describe('an unsettled resend keeps its original key', () => {
  const ORG = 'org-1';
  const ORDER = 'abcdef01-2345-4678-89ab-cdef01234567';
  const request = { orderId: ORDER, idempotencyKey: 'the-original-key' };
  let now = 1_000_000;
  let redeliveries = createUnresolvedRedeliveryTracker(() => now);

  beforeEach(() => {
    now = 1_000_000;
    redeliveries = createUnresolvedRedeliveryTracker(() => now);
  });

  it('keeps independent tracker instances isolated', () => {
    const other = createUnresolvedRedeliveryTracker(() => now);
    redeliveries.note(ORG, request);

    expect(other.find(ORG, ORDER)).toBeUndefined();
    expect(redeliveries.find(ORG, ORDER)).toEqual(request);
  });

  it('offers the recorded key back for that organizer and order', () => {
    redeliveries.note(ORG, request);
    expect(redeliveries.find(ORG, ORDER)).toEqual(request);
  });

  // The whole point: a LATER attempt must not replace the first. The first key is the
  // only one access can resume; a later one starts a fresh request and strands the
  // partial work.
  it('keeps the FIRST key when a later attempt is also unsettled', () => {
    redeliveries.note(ORG, request);
    redeliveries.note(ORG, { orderId: ORDER, idempotencyKey: 'a-later-key' });
    expect(redeliveries.find(ORG, ORDER)?.idempotencyKey).toBe('the-original-key');
  });

  // Scoped by organizer AND order, because the risk belongs to the order. Another
  // tenant's identical order id must not see this key.
  it('does not leak an outstanding key to another organizer', () => {
    redeliveries.note(ORG, request);
    expect(redeliveries.find('org-2', ORDER)).toBeUndefined();
  });

  it('does not offer one order key for a different order', () => {
    redeliveries.note(ORG, request);
    expect(redeliveries.find(ORG, 'deadbeef-1234-4567-89ab-cdef01234567')).toBeUndefined();
  });

  it('stops offering the key once access has settled it', () => {
    redeliveries.note(ORG, request);
    redeliveries.clear(ORG, ORDER);
    expect(redeliveries.find(ORG, ORDER)).toBeUndefined();
  });

  // Both sides of the TTL boundary. A test that only checked a very old entry would pass
  // just as happily against a TTL of one second.
  it('expires the key after the TTL and not before', () => {
    redeliveries.note(ORG, request);
    now += UNRESOLVED_REDELIVERY_TTL_MS;
    expect(redeliveries.find(ORG, ORDER)).toEqual(request);
    now++;
    expect(redeliveries.find(ORG, ORDER)).toBeUndefined();
  });

  // The eviction DIRECTION is the half worth testing: dropping the newest instead of the
  // oldest would silently discard the entry most likely to still be unsettled.
  it('evicts the oldest entry, not the newest, when full', () => {
    // Keep every write and read inside one TTL window so expiry cannot hide the
    // eviction direction.
    for (let i = 0; i < MAX_UNRESOLVED_REDELIVERIES; i++) {
      redeliveries.note(ORG, { orderId: `order-${i}`, idempotencyKey: `key-${i}` });
      now++;
    }
    redeliveries.note(ORG, { orderId: 'newest', idempotencyKey: 'newest-key' });

    expect(redeliveries.find(ORG, 'newest')?.idempotencyKey).toBe('newest-key');
    expect(redeliveries.find(ORG, 'order-0')).toBeUndefined();
    expect(redeliveries.find(ORG, 'order-1')?.idempotencyKey).toBe('key-1');
  });
});

// TKT-615. Organizer and order ids are UUIDs, and the order parser accepts either case.
// Staff A can submit an order in upper case and staff B look it up in lower case. Both
// spellings name one order, so both must find the one saved request. A miss renders a
// fresh key, and a fresh key is a second request: it claims the tickets again and
// consumes another slot in the per-order bound (ADR-068).
//
// Each UUID has hex letters, so its two spellings differ. One UUID varies at a time,
// with the other held in one spelling, so each component of the key has its own case.
describe('an unsettled resend is found under any spelling of its UUIDs', () => {
  const ORG = 'abcdef01-0000-4000-8000-00000000000a';
  const ORDER = 'fedcba98-7654-4321-8abc-def012345678';
  // Mixed case on purpose: the saved key is opaque and must come back byte for byte.
  const KEY = 'AbCdEf01-2345-4678-9aBc-dEf012345678';
  let now = 1_000_000;
  let redeliveries = createUnresolvedRedeliveryTracker(() => now);

  beforeEach(() => {
    now = 1_000_000;
    redeliveries = createUnresolvedRedeliveryTracker(() => now);
  });

  const saved = (orderId: string) => ({ orderId, idempotencyKey: KEY });

  it('finds an upper-case order note under the lower-case order', () => {
    redeliveries.note(ORG, saved(ORDER.toUpperCase()));
    expect(redeliveries.find(ORG, ORDER)).toEqual({
      orderId: ORDER.toUpperCase(),
      idempotencyKey: KEY,
    });
  });

  it('finds a lower-case order note under the upper-case order', () => {
    redeliveries.note(ORG, saved(ORDER));
    expect(redeliveries.find(ORG, ORDER.toUpperCase())).toEqual({
      orderId: ORDER,
      idempotencyKey: KEY,
    });
  });

  it('finds an upper-case organizer note under the lower-case organizer', () => {
    redeliveries.note(ORG.toUpperCase(), saved(ORDER));
    expect(redeliveries.find(ORG, ORDER)).toEqual({ orderId: ORDER, idempotencyKey: KEY });
  });

  it('finds a lower-case organizer note under the upper-case organizer', () => {
    redeliveries.note(ORG, saved(ORDER));
    expect(redeliveries.find(ORG.toUpperCase(), ORDER)).toEqual({
      orderId: ORDER,
      idempotencyKey: KEY,
    });
  });

  it('clears the entry under the upper-case order', () => {
    redeliveries.note(ORG, saved(ORDER));
    expect(redeliveries.find(ORG, ORDER)).toEqual(saved(ORDER));
    redeliveries.clear(ORG, ORDER.toUpperCase());
    expect(redeliveries.find(ORG, ORDER)).toBeUndefined();
  });

  it('clears the entry under the upper-case organizer', () => {
    redeliveries.note(ORG, saved(ORDER));
    expect(redeliveries.find(ORG, ORDER)).toEqual(saved(ORDER));
    redeliveries.clear(ORG.toUpperCase(), ORDER);
    expect(redeliveries.find(ORG, ORDER)).toBeUndefined();
  });

  // Case folding must not merge different UUIDs. A neighbour that shares one component
  // keeps its own key, before and after the target is cleared.
  it('keeps an entry per organizer and per order when it folds case', () => {
    const OTHER_ORG = 'abcdef01-0000-4000-8000-00000000000b';
    const OTHER_ORDER = 'fedcba98-7654-4321-8abc-def01234567f';
    redeliveries.note(ORG.toUpperCase(), saved(ORDER.toUpperCase()));
    redeliveries.note(OTHER_ORG, { orderId: ORDER, idempotencyKey: 'other-organizer-key' });
    redeliveries.note(ORG, { orderId: OTHER_ORDER, idempotencyKey: 'other-order-key' });

    expect(redeliveries.find(ORG, ORDER)?.idempotencyKey).toBe(KEY);
    expect(redeliveries.find(OTHER_ORG.toUpperCase(), ORDER)?.idempotencyKey).toBe(
      'other-organizer-key',
    );
    expect(redeliveries.find(ORG, OTHER_ORDER.toUpperCase())?.idempotencyKey).toBe(
      'other-order-key',
    );

    redeliveries.clear(ORG, ORDER);
    expect(redeliveries.find(ORG, ORDER)).toBeUndefined();
    expect(redeliveries.find(OTHER_ORG, ORDER)?.idempotencyKey).toBe('other-organizer-key');
    expect(redeliveries.find(ORG, OTHER_ORDER)?.idempotencyKey).toBe('other-order-key');
  });

  // The first key is the only one access can resume. A later attempt under the other
  // spelling is the same order, so it must not replace the first.
  it('keeps the FIRST request when a later note uses the other spelling', () => {
    redeliveries.note(ORG, saved(ORDER));
    redeliveries.note(ORG.toUpperCase(), {
      orderId: ORDER.toUpperCase(),
      idempotencyKey: 'a-later-key',
    });
    expect(redeliveries.find(ORG.toUpperCase(), ORDER.toUpperCase())).toEqual({
      orderId: ORDER,
      idempotencyKey: KEY,
    });
  });

  it('expires a request found under the other spelling after the TTL and not before', () => {
    redeliveries.note(ORG, saved(ORDER));
    now += UNRESOLVED_REDELIVERY_TTL_MS;
    expect(redeliveries.find(ORG.toUpperCase(), ORDER.toUpperCase())).toEqual(saved(ORDER));
    now++;
    expect(redeliveries.find(ORG.toUpperCase(), ORDER.toUpperCase())).toBeUndefined();

    // The expired entry is gone, not only hidden: a replacement is kept and found.
    redeliveries.note(ORG.toUpperCase(), {
      orderId: ORDER.toUpperCase(),
      idempotencyKey: 'the-replacement-key',
    });
    expect(redeliveries.find(ORG, ORDER)).toEqual({
      orderId: ORDER.toUpperCase(),
      idempotencyKey: 'the-replacement-key',
    });
  });
});
