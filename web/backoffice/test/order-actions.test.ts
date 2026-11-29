// @vitest-environment node
//
// TKT-616. The refund handler's timing, with an isolated real tracker and a held
// Commerce response. The rendered race in mutation-pages.test.ts starts its second
// request only after the first dispatch began; these cases start the second one in the
// same turn, and settle a key after the tracker gave the order to a newer one.
import { describe, expect, it } from 'vitest';

import type { Refund, RefundOutcome, RefundRequest } from '../src/lib/commerce';
import { handleRefund } from '../src/lib/order-actions';
import { parseRefund, type RefundInput } from '../src/lib/order-console';
import { createUnresolvedRefundTracker, UNRESOLVED_TTL_MS } from '../src/lib/unresolved-refunds';

const ORGANIZER = '00000000-0000-4000-8000-000000000001';
const STAFF = '60000000-0000-4000-8000-000000000001';
const ORDER = '90000000-0000-4000-8000-000000000001';
const KEY_A = 'a0000000-0000-4000-8000-000000000001';
const KEY_B = 'a0000000-0000-4000-8000-000000000002';

const staff = { organizerId: ORGANIZER, staffId: STAFF, organizerAssertion: 'assertion-616' };
const requestA: RefundInput = { orderId: ORDER, quantity: 2, reason: 'first form', idempotencyKey: KEY_A };
const requestB: RefundInput = { orderId: ORDER, quantity: 1, reason: 'second form', idempotencyKey: KEY_B };

function form(request: RefundInput) {
  const fields: Record<string, string> = {
    order_id: request.orderId,
    quantity: String(request.quantity),
    reason: request.reason,
    idempotency_key: request.idempotencyKey,
  };
  return { parsed: parseRefund((name) => fields[name] ?? ''), submittedOrderId: request.orderId };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

const refundA: Refund = {
  refundId: 'b0000000-0000-4000-8000-000000000001',
  orderId: ORDER,
  quantity: 2,
  amount: 2500,
  currency: 'EUR',
  refundStatus: 'partial',
  refundedQuantity: 2,
  refundedAmount: 2500,
  replay: false,
  ticketsVoided: true,
  capacityReturned: true,
};

describe('handleRefund', () => {
  it('claims the order in the same turn as the call, so a second key in that turn sends nothing', async () => {
    const tracker = createUnresolvedRefundTracker();
    const held = deferred<RefundOutcome>();
    const writes: { key: string; claimed: RefundInput | undefined }[] = [];
    const dispatch = async (req: RefundRequest) => {
      // What the tracker holds at the moment Commerce is called.
      writes.push({ key: req.idempotencyKey, claimed: tracker.find(ORGANIZER, req.orderId) });
      return held.promise;
    };

    const first = handleRefund(form(requestA), staff, tracker, dispatch);
    // No await yet: the lookup, the claim and the call already happened.
    expect(writes).toEqual([{ key: KEY_A, claimed: requestA }]);

    // Not awaited: if the second key reached Commerce, the count below fails at once
    // instead of waiting on the held response.
    const second = handleRefund(form(requestB), staff, tracker, dispatch);
    expect(writes).toHaveLength(1);
    expect(await second).toEqual({
      kind: 'refund',
      action: {
        kind: 'refund-refused',
        message: 'This order already has an unresolved refund. Retry the saved request below.',
        ambiguous: true,
      },
      outstanding: requestA,
      clearTerms: false,
    });

    held.resolve({ ok: false, kind: 'ambiguous', message: 'Commerce could not be reached.' });
    expect((await first).outstanding).toEqual(requestA);
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
    expect(writes).toHaveLength(1);
  });

  it('returns the newer claim when an expired key settles late', async () => {
    let now = 1_000;
    const tracker = createUnresolvedRefundTracker(() => now);
    const held = new Map<string, ReturnType<typeof deferred<RefundOutcome>>>();
    const dispatch = (req: RefundRequest) => {
      const answer = deferred<RefundOutcome>();
      held.set(req.idempotencyKey, answer);
      return answer.promise;
    };

    const a = handleRefund(form(requestA), staff, tracker, dispatch);
    now += UNRESOLVED_TTL_MS + 1;
    const b = handleRefund(form(requestB), staff, tracker, dispatch);
    expect([...held.keys()]).toEqual([KEY_A, KEY_B]);

    held.get(KEY_A)?.resolve({ ok: true, value: refundA });
    const settled = await a;
    expect(settled.action).toEqual({ kind: 'refunded', refund: refundA });
    expect(settled.clearTerms).toBe(true);
    expect(settled.outstanding).toEqual(requestB);
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestB);

    held.get(KEY_B)?.resolve({ ok: false, kind: 'ambiguous', message: 'Commerce could not be reached.' });
    expect((await b).outstanding).toEqual(requestB);
  });

  it('returns the newer claim when an expired saved retry answers ambiguous late', async () => {
    let now = 1_000;
    const tracker = createUnresolvedRefundTracker(() => now);
    tracker.note(ORGANIZER, requestA);
    const held = new Map<string, ReturnType<typeof deferred<RefundOutcome>>>();
    const dispatch = (req: RefundRequest) => {
      const answer = deferred<RefundOutcome>();
      held.set(req.idempotencyKey, answer);
      return answer.promise;
    };

    const retry = handleRefund(form(requestA), staff, tracker, dispatch);
    now += UNRESOLVED_TTL_MS + 1;
    const b = handleRefund(form(requestB), staff, tracker, dispatch);
    expect([...held.keys()]).toEqual([KEY_A, KEY_B]);

    held.get(KEY_A)?.resolve({ ok: false, kind: 'ambiguous', message: 'Commerce could not be reached.' });
    const late = await retry;
    expect(late.action).toEqual({ kind: 'refund-refused', message: 'Commerce could not be reached.', ambiguous: true });
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestB);
    expect(late.outstanding).toEqual(requestB);

    held.get(KEY_B)?.resolve({ ok: false, kind: 'ambiguous', message: 'Commerce could not be reached.' });
    expect((await b).outstanding).toEqual(requestB);
  });
});
