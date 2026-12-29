// The sequence of the order console (WEB-01), with its dependencies as parameters. The page tests
// (mutation-pages.test.ts) cover the rendered text.
import { describe, expect, it } from 'vitest';

import { orderPage, type OrderPageDeps } from '../src/lib/order-page';
import { createUnresolvedRedeliveryTracker } from '../src/lib/unresolved-redeliveries';
import { createUnresolvedRefundTracker } from '../src/lib/unresolved-refunds';

const ORDER = '70000000-0000-4000-8000-000000000001';
const KEY = 'a0000000-0000-4000-8000-000000000001';
const staff = { organizerId: '00000000-0000-0000-0000-000000000001', staffId: 'staff-a', organizerAssertion: 'assertion' };
const saved = { orderId: ORDER, quantity: 2, reason: 'saved', idempotencyKey: KEY };

const post = (fields: Record<string, string>) =>
  new Request('http://localhost/admin/orders', { method: 'POST', body: new URLSearchParams(fields) });

function setup(over: Partial<OrderPageDeps> = {}) {
  const calls: string[] = [];
  const deps: OrderPageDeps = {
    refundOrder: async () => (calls.push('refund'), { ok: false, kind: 'not-found', message: 'no such order' }),
    redeliverOrderTickets: async () => (calls.push('resend'), { ok: false, kind: 'refused', message: 'refused' }),
    loadOrderConsole: async () => (calls.push('lookup'), { order: { ok: false, kind: 'unavailable' }, status: 503 }),
    readSettledRefunds: async () => (calls.push('settled'), new Map()),
    refunds: createUnresolvedRefundTracker(),
    resends: createUnresolvedRedeliveryTracker(),
    mintKey: () => 'fresh',
    ...over,
  };
  return { deps, calls };
}

describe('orderPage', () => {
  it('reads nothing for a GET', async () => {
    const { deps, calls } = setup();
    expect(await orderPage(new Request('http://localhost/admin/orders'), staff, deps))
      .toMatchObject({ status: 200, view: null, action: { kind: 'none' }, refundForm: null, resendForm: null });
    expect(calls).toEqual([]);
  });

  it('takes the status of a plain lookup from the view, and refuses one that names nothing', async () => {
    const { deps, calls } = setup();
    expect(await orderPage(post({ _action: 'lookup', order_id: ORDER }), staff, deps)).toMatchObject({ status: 503, lookedUp: { orderId: ORDER } });
    const refused = await orderPage(post({ _action: 'lookup', order_id: '' }), staff, deps);
    expect(refused).toMatchObject({ status: 200, action: { kind: 'lookup-refused' }, view: null });
    expect(calls).toEqual(['lookup']);
  });

  it('sends the refund first and keeps its status, whatever the lookup answers', async () => {
    const { deps, calls } = setup();
    const page = await orderPage(post({ _action: 'refund', order_id: ORDER, quantity: '1', reason: 'r', idempotency_key: KEY }), staff, deps);
    expect(calls).toEqual(['refund', 'lookup']);
    expect(page).toMatchObject({ status: 404, action: { kind: 'refund-refused', reason: 'refused' }, view: { status: 503 } });
  });

  it('asks how a saved refund ended after the lookup, also when the ticket reference is not valid', async () => {
    const { deps, calls } = setup();
    deps.refunds.note(staff.organizerId, saved);
    const page = await orderPage(post({ _action: 'refund', order_id: ORDER, ticket_ref: 'not-a-uuid', quantity: '0', reason: '' }), staff, deps);
    expect(calls).toEqual(['settled']);
    expect(page).toMatchObject({ view: null, refundRetry: saved, refundForm: null });
  });

  it('does not prefill a refund form from a lookup', async () => {
    const { deps } = setup({ loadOrderConsole: async () => ({ order: { ok: true, value: { orderId: ORDER, status: 'completed' } }, status: 200 }) });
    const page = await orderPage(post({ _action: 'lookup', order_id: ORDER, quantity: '9', reason: 'typed' }), staff, deps);
    expect(page.refundForm).toEqual({ idempotencyKey: 'fresh', quantity: '', reason: '' });
  });
});
