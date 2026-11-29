// @vitest-environment node
//
// TKT-616. The refund handler's timing and term decision, with an isolated real
// tracker and a held Commerce response, and the post-wait resolver with isolated real
// trackers. The rendered races in mutation-pages.test.ts start their second request
// only after the first one reached a named upstream call; the handler cases here start
// the second one in the same turn, and settle a key after the tracker gave the order to
// a newer one.
import { describe, expect, it } from 'vitest';

import type { Refund, RefundOutcome, RefundRequest } from '../src/lib/commerce';
import {
  BLOCKED_REFUND_MESSAGE,
  handleRefund,
  resolveOrderForms,
  type OrderGuidance,
  type OrderPageAction,
} from '../src/lib/order-actions';
import { parseRefund, type ConsoleView, type RefundInput } from '../src/lib/order-console';
import { createUnresolvedRedeliveryTracker } from '../src/lib/unresolved-redeliveries';
import {
  createUnresolvedRefundTracker,
  UNRESOLVED_TTL_MS,
  type UnresolvedRefundTracker,
} from '../src/lib/unresolved-refunds';

const ORGANIZER = '00000000-0000-4000-8000-000000000001';
const STAFF = '60000000-0000-4000-8000-000000000001';
const ORDER = '90000000-0000-4000-8000-000000000001';
const KEY_A = 'a0000000-0000-4000-8000-000000000001';
const KEY_B = 'a0000000-0000-4000-8000-000000000002';
// Hex letters in the key, so its upper-case spelling is a different opaque key.
const KEY_C = 'abcdef00-0000-4000-8000-0000000000cc';
const RESEND_KEY = 'cdef0000-0000-4000-8000-000000000001';

const staff = { organizerId: ORGANIZER, staffId: STAFF, organizerAssertion: 'assertion-616' };
const requestA: RefundInput = { orderId: ORDER, quantity: 2, reason: 'first form', idempotencyKey: KEY_A };
const requestB: RefundInput = { orderId: ORDER, quantity: 1, reason: 'second form', idempotencyKey: KEY_B };
const requestC: RefundInput = { orderId: ORDER, quantity: 3, reason: 'third form', idempotencyKey: KEY_C };

function form(request: RefundInput, overrides: Record<string, string> = {}) {
  const fields: Record<string, string> = {
    order_id: request.orderId,
    quantity: String(request.quantity),
    reason: request.reason,
    idempotency_key: request.idempotencyKey,
    ...overrides,
  };
  return { parsed: parseRefund((name) => fields[name] ?? ''), submittedOrderId: fields.order_id };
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

const ambiguous: RefundOutcome = { ok: false, kind: 'ambiguous', message: 'Commerce could not be reached.' };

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
      action: { kind: 'refund-refused', reason: 'blocked', message: BLOCKED_REFUND_MESSAGE, subjectKey: KEY_A },
      // The submission saw a saved refund, so a fresh form must not carry its terms (A7).
      clearTerms: true,
    });

    held.resolve(ambiguous);
    expect((await first).action).toEqual({
      kind: 'refund-refused',
      reason: 'ambiguous',
      message: 'Commerce could not be reached.',
      subjectKey: KEY_A,
    });
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
    expect(writes).toHaveLength(1);
  });

  it('keeps the newer claim when an expired key settles late', async () => {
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
    expect((await a).action).toEqual({ kind: 'refunded', refund: refundA, subjectKey: KEY_A });
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestB);

    held.get(KEY_B)?.resolve(ambiguous);
    expect((await b).action).toMatchObject({ reason: 'ambiguous', subjectKey: KEY_B });
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestB);
  });

  it('describes the late key and keeps the newer claim when an expired saved retry answers ambiguous late', async () => {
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

    held.get(KEY_A)?.resolve(ambiguous);
    expect((await retry).action).toEqual({
      kind: 'refund-refused',
      reason: 'ambiguous',
      message: 'Commerce could not be reached.',
      subjectKey: KEY_A,
    });
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestB);

    held.get(KEY_B)?.resolve(ambiguous);
    await b;
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestB);
  });

  // A7. Whether a fresh form may reuse the submitted terms. Each true row has its own
  // predicate; the false rows show the terms survive where staff must correct them.
  const answers: Record<string, RefundOutcome> = {
    ambiguous,
    refused: { ok: false, kind: 'refused', message: 'order has no captured money to refund' },
    abandoned: { ok: false, kind: 'abandoned', message: 'An operator recorded this refund as abandoned.' },
    refunded: { ok: true, value: refundA },
  };
  it.each<[string, RefundInput | null, ReturnType<typeof form>, keyof typeof answers | null, unknown, boolean]>([
    ['a parse refusal with no saved refund', null, form(requestA, { quantity: '0' }), null,
      { kind: 'refund-refused', reason: 'invalid', message: 'Quantity must be a whole number between 1 and 50.', subjectKey: null }, false],
    ['a parse refusal that names an order with a saved refund', requestA, form(requestB, { quantity: '0' }), null,
      { kind: 'refund-refused', reason: 'invalid', message: 'Quantity must be a whole number between 1 and 50.', subjectKey: null }, true],
    ['the different-key guard', requestA, form(requestB), null,
      { kind: 'refund-refused', reason: 'blocked', message: BLOCKED_REFUND_MESSAGE, subjectKey: KEY_A }, true],
    ['an exact-key retry with a decided refusal', requestA, form(requestA, { quantity: '5', reason: 'typed again' }), 'refused',
      { kind: 'refund-refused', reason: 'refused', message: 'order has no captured money to refund', subjectKey: KEY_A }, true],
    ['a first-attempt ambiguity', null, form(requestA), 'ambiguous',
      { kind: 'refund-refused', reason: 'ambiguous', message: 'Commerce could not be reached.', subjectKey: KEY_A }, true],
    ['a first-attempt decided refusal', null, form(requestA), 'refused',
      { kind: 'refund-refused', reason: 'refused', message: 'order has no captured money to refund', subjectKey: KEY_A }, false],
    ['a success', null, form(requestA), 'refunded', { kind: 'refunded', refund: refundA, subjectKey: KEY_A }, true],
    ['a coded abandonment', null, form(requestA), 'abandoned',
      { kind: 'refund-refused', reason: 'abandoned', message: 'An operator recorded this refund as abandoned.', subjectKey: KEY_A }, true],
  ])('decides clearTerms for %s', async (_name, saved, submitted, answer, action, clearTerms) => {
    const tracker = createUnresolvedRefundTracker();
    if (saved) tracker.note(ORGANIZER, saved);
    const sent: RefundRequest[] = [];
    const dispatch = async (req: RefundRequest) => {
      sent.push(req);
      if (!answer) throw new Error('unexpected dispatch');
      return answers[answer];
    };

    const result = await handleRefund(submitted, staff, tracker, dispatch);

    expect(result.action).toEqual(action);
    expect(result.clearTerms).toBe(clearTerms);
    expect(sent.map((r) => [r.idempotencyKey, r.quantity, r.reason])).toEqual(
      // An exact-key retry sends the SAVED terms, not the typed ones.
      answer ? [[(saved ?? requestA).idempotencyKey, (saved ?? requestA).quantity, (saved ?? requestA).reason]] : [],
    );
  });
});

const completedView: ConsoleView = { order: { ok: true, value: { orderId: ORDER, status: 'completed' } }, status: 200 };
const unavailableView: ConsoleView = { order: { ok: false, kind: 'unavailable' }, status: 503 };
const pendingView: ConsoleView = { order: { ok: true, value: { orderId: ORDER, status: 'pending' } }, status: 200 };
const FRESH = /^f0000000-0000-4000-8000-0000000000\d\d$/;

type ResolveInput = Parameters<typeof resolveOrderForms>[0];
type Setup = {
  savedRefund?: RefundInput;
  savedResend?: string;
  refunds?: (tracker: UnresolvedRefundTracker) => UnresolvedRefundTracker;
} & Partial<Omit<ResolveInput, 'refunds' | 'resends' | 'mintKey'>>;

/** The resolver with isolated real trackers and a counting key generator. */
function resolve(setup: Setup = {}) {
  const { savedRefund, savedResend, refunds: wrap, ...overrides } = setup;
  const refunds = createUnresolvedRefundTracker();
  const resends = createUnresolvedRedeliveryTracker();
  if (savedRefund) refunds.note(ORGANIZER, savedRefund);
  if (savedResend) resends.note(ORGANIZER, { orderId: ORDER, idempotencyKey: savedResend });
  let minted = 0;
  const result = resolveOrderForms({
    organizerId: ORGANIZER,
    action: { kind: 'none' },
    view: completedView,
    lookupOrderId: ORDER,
    refundOrderId: ORDER,
    clearTerms: false,
    submittedTerms: { quantity: '4', reason: 'typed terms' },
    sawSavedRefund: false,
    abandonedRefundKeys: new Set(),
    refunds: wrap ? wrap(refunds) : refunds,
    resends,
    mintKey: () => `f0000000-0000-4000-8000-0000000000${String(++minted).padStart(2, '0')}`,
    ...overrides,
  });
  return { result, refunds, resends };
}

const noGuidance: OrderGuidance = {
  replay: false,
  retrySavedRefund: false,
  reconcile: false,
  newRefundAfterAbandonment: false,
  newRefundAfterRetirement: false,
};

describe('resolveOrderForms: prefill and form eligibility', () => {
  it.each<[string, Setup, { retry: RefundInput | null; fresh: { quantity: string; reason: string } | null; resend: { key: string | RegExp; resuming: boolean } | null }]>([
    ['ordinary correction prefill', {}, {
      retry: null, fresh: { quantity: '4', reason: 'typed terms' }, resend: { key: FRESH, resuming: false },
    }],
    ['a saved refund the page saw and then lost', { sawSavedRefund: true }, {
      retry: null, fresh: { quantity: '', reason: '' }, resend: { key: FRESH, resuming: false },
    }],
    ['the handler clears terms with no earlier observation', { clearTerms: true }, {
      retry: null, fresh: { quantity: '', reason: '' }, resend: { key: FRESH, resuming: false },
    }],
    ['an unavailable order with a saved refund and a saved resend', {
      view: unavailableView, savedRefund: requestA, savedResend: RESEND_KEY, sawSavedRefund: true,
    }, { retry: requestA, fresh: null, resend: null }],
    ['a completed order with a saved refund and a saved resend', {
      savedRefund: requestA, savedResend: RESEND_KEY, sawSavedRefund: true,
    }, { retry: requestA, fresh: null, resend: { key: RESEND_KEY, resuming: true } }],
    ['an order that is not completed', { view: pendingView }, { retry: null, fresh: null, resend: null }],
    ['an unavailable order with nothing saved', { view: unavailableView, savedResend: RESEND_KEY }, {
      retry: null, fresh: null, resend: null,
    }],
    ['no lookup at all, with a saved refund', { view: null, lookupOrderId: undefined, savedRefund: requestA }, {
      retry: requestA, fresh: null, resend: null,
    }],
  ])('%s', (_name, setup, want) => {
    const { result } = resolve(setup);
    expect(result.refundRetry).toEqual(want.retry);
    if (want.fresh === null) expect(result.refundForm).toBeNull();
    else expect(result.refundForm).toEqual({ idempotencyKey: expect.stringMatching(FRESH), ...want.fresh });
    if (want.resend === null) expect(result.resendForm).toBeNull();
    else {
      expect(result.resendForm?.resuming).toBe(want.resend.resuming);
      if (typeof want.resend.key === 'string') expect(result.resendForm?.idempotencyKey).toBe(want.resend.key);
      else expect(result.resendForm?.idempotencyKey).toMatch(want.resend.key);
    }
    // Two minted forms never share a key.
    if (result.refundForm && result.resendForm) {
      expect(result.refundForm.idempotencyKey).not.toBe(result.resendForm.idempotencyKey);
    }
  });
});

describe('resolveOrderForms: retry guidance', () => {
  const refundAmbiguous = (key: string): OrderPageAction => ({
    kind: 'refund-refused', reason: 'ambiguous', message: 'Commerce could not be reached.', subjectKey: key,
  });
  const refundBlocked = (key: string): OrderPageAction => ({
    kind: 'refund-refused', reason: 'blocked', message: BLOCKED_REFUND_MESSAGE, subjectKey: key,
  });
  const resendAmbiguous = (key: string): OrderPageAction => ({
    kind: 'redelivery-refused', message: 'redeliver tickets', ambiguous: true, subjectKey: key,
  });
  it.each<[string, Setup, Partial<OrderGuidance>]>([
    ['an ambiguous refund whose key is on the retry form', { action: refundAmbiguous(KEY_A), savedRefund: requestA }, { replay: true }],
    ['an ambiguous refund beside a retry for another key', { action: refundAmbiguous(KEY_A), savedRefund: requestB }, { reconcile: true }],
    ['an ambiguous refund beside a retry whose key differs only in case', {
      action: refundAmbiguous(KEY_C.toUpperCase()), savedRefund: requestC,
    }, { reconcile: true }],
    ['an ambiguous refund beside a fresh form', { action: refundAmbiguous(KEY_A) }, { reconcile: true }],
    ['an ambiguous refund with no form at all', { action: refundAmbiguous(KEY_A), view: unavailableView }, { reconcile: true }],
    ['a blocked refund whose blocking key is on the retry form', { action: refundBlocked(KEY_A), savedRefund: requestA }, { retrySavedRefund: true }],
    ['a blocked refund beside a retry for another key', { action: refundBlocked(KEY_A), savedRefund: requestB }, {}],
    ['a blocked refund beside a fresh form', { action: refundBlocked(KEY_A) }, {}],
    ['an ambiguous resend whose key is on the resend form', { action: resendAmbiguous(RESEND_KEY), savedResend: RESEND_KEY }, { replay: true }],
    ['an ambiguous resend beside a saved key that differs only in case', {
      action: resendAmbiguous(RESEND_KEY), savedResend: RESEND_KEY.toUpperCase(),
    }, { reconcile: true }],
    ['an ambiguous resend beside a fresh resend form', { action: resendAmbiguous(RESEND_KEY) }, { reconcile: true }],
    ['an ambiguous resend whose saved key is on no rendered form', {
      action: resendAmbiguous(RESEND_KEY), savedResend: RESEND_KEY, view: unavailableView,
    }, { reconcile: true }],
    ['a decided resend refusal', {
      action: { kind: 'redelivery-refused', message: 'tickets not issued yet', ambiguous: false, subjectKey: RESEND_KEY },
    }, {}],
    ['a coded abandonment beside a fresh form', {
      action: { kind: 'refund-refused', reason: 'abandoned', message: 'An operator recorded this refund as abandoned.', subjectKey: KEY_A },
      clearTerms: true,
    }, { newRefundAfterAbandonment: true }],
    ['a coded abandonment beside a retry for another key', {
      action: { kind: 'refund-refused', reason: 'abandoned', message: 'An operator recorded this refund as abandoned.', subjectKey: KEY_A },
      clearTerms: true,
      savedRefund: requestB,
    }, {}],
  ])('%s', (_name, setup, want) => {
    const { result } = resolve(setup);
    expect(result.guidance).toEqual({ ...noGuidance, ...want });
    // The action, and so its unknown-outcome warning, survives every mismatch.
    expect(result.action).toEqual(setup.action);
  });
});

describe('resolveOrderForms: retirement', () => {
  const refusalOf = (key: string | null): OrderPageAction => ({
    kind: 'refund-refused', reason: key === null ? 'invalid' : 'refused', message: 'refused', subjectKey: key,
  });
  const ambiguousA: OrderPageAction = {
    kind: 'refund-refused', reason: 'ambiguous', message: 'Commerce could not be reached.', subjectKey: KEY_A,
  };
  const resent: OrderPageAction = {
    kind: 'redelivered', redelivery: { orderId: ORDER, ticketCount: 2, replay: false }, subjectKey: RESEND_KEY,
  };
  /** A tracker whose clear reports that another response removed the key first. */
  const lostClear = (tracker: UnresolvedRefundTracker): UnresolvedRefundTracker => ({ ...tracker, clear: () => false });

  it.each<[string, Setup, { retired: RefundInput | null; kept: RefundInput | undefined; action: 'kept' | 'none'; newRefund: boolean }]>([
    ['the tracked key is confirmed and cleared, with a refusal of that key', {
      savedRefund: requestA, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_A]), action: refusalOf(KEY_A),
    }, { retired: requestA, kept: undefined, action: 'none', newRefund: true }],
    ['the detail names only another key', {
      savedRefund: requestA, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_B]), action: refusalOf(KEY_A),
    }, { retired: null, kept: requestA, action: 'kept', newRefund: false }],
    ['the detail names the key in another case', {
      savedRefund: requestC, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_C.toUpperCase()]), action: refusalOf(KEY_C),
    }, { retired: null, kept: requestC, action: 'kept', newRefund: false }],
    ['the tracker clear returns false', {
      savedRefund: requestA, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_A]), action: refusalOf(KEY_A), refunds: lostClear,
    }, { retired: null, kept: requestA, action: 'kept', newRefund: false }],
    ['a refusal about another key', {
      savedRefund: requestB, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_B]), action: refusalOf(KEY_A),
    }, { retired: requestB, kept: undefined, action: 'kept', newRefund: true }],
    ['a parse refusal', {
      savedRefund: requestA, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_A]), action: refusalOf(null), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
    ['an unknown outcome for another key', {
      savedRefund: requestB, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_B]), action: ambiguousA, clearTerms: true,
    }, { retired: requestB, kept: undefined, action: 'kept', newRefund: false }],
    ['a resend result', {
      savedRefund: requestA, sawSavedRefund: true, abandonedRefundKeys: new Set([KEY_A]), action: resent,
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
  ])('%s', (_name, setup, want) => {
    const { result, refunds } = resolve(setup);
    expect(result.retiredRefund).toEqual(want.retired);
    expect(refunds.find(ORGANIZER, ORDER)).toEqual(want.kept);
    expect(result.refundRetry).toEqual(want.kept ?? null);
    expect(result.action).toEqual(want.action === 'none' ? { kind: 'none' } : setup.action);
    expect(result.guidance.newRefundAfterRetirement).toBe(want.newRefund);
    if (want.retired) {
      // A retirement always leaves a blank fresh form on a completed order.
      expect(result.refundForm).toEqual({ idempotencyKey: expect.stringMatching(FRESH), quantity: '', reason: '' });
    }
  });
});
