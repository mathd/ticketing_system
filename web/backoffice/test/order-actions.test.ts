// @vitest-environment node
//
// TKT-616. The refund handler's admission, claim, retry publication and term decision,
// with an isolated real tracker and a held Commerce response, and the post-wait
// resolver with isolated real trackers. The rendered races in mutation-pages.test.ts
// start their second request only after the first one reached a named upstream call;
// the handler cases here start the second one in the same turn, and observe the
// tracker when the owner finishes its claim.
import { describe, expect, it } from 'vitest';

import type { Refund, RefundOutcome, RefundRequest, RefundSettlement } from '../src/lib/commerce';
import {
  BLOCKED_REFUND_MESSAGE,
  CLAIM_BLOCKED_REFUND_MESSAGE,
  OWNER_FAILED_REFUND_MESSAGE,
  handleRefund,
  resolveOrderForms,
  type OrderGuidance,
  type OrderPageAction,
  type RefundAction,
  type RefundActionResult,
} from '../src/lib/order-actions';
import { parseRefund, type ConsoleView, type RefundInput } from '../src/lib/order-console';
import { createUnresolvedRedeliveryTracker } from '../src/lib/unresolved-redeliveries';
import {
  createUnresolvedRefundTracker,
  MAX_UNRESOLVED,
  UNRESOLVED_TTL_MS,
  type ActiveRefund,
  type UnresolvedRefundTracker,
} from '../src/lib/unresolved-refunds';

const ORGANIZER = '00000000-0000-4000-8000-000000000001';
const STAFF = '60000000-0000-4000-8000-000000000001';
const ORDER = '90000000-0000-4000-8000-000000000001';
// Hex letters, so the upper-case spelling is the same order and another string.
const LETTER_ORDER = 'abcdef00-0000-4000-8000-000000000001';
const KEY_A = 'a0000000-0000-4000-8000-000000000001';
const KEY_B = 'a0000000-0000-4000-8000-000000000002';
// Hex letters in the key, so its upper-case spelling is a different opaque key.
const KEY_C = 'abcdef00-0000-4000-8000-0000000000cc';
const RESEND_KEY = 'cdef0000-0000-4000-8000-000000000001';

const staff = { organizerId: ORGANIZER, staffId: STAFF, organizerAssertion: 'assertion-616' };
const requestA: RefundInput = { orderId: ORDER, quantity: 2, reason: 'first form', idempotencyKey: KEY_A };
const requestB: RefundInput = { orderId: ORDER, quantity: 1, reason: 'second form', idempotencyKey: KEY_B };
const requestC: RefundInput = { orderId: ORDER, quantity: 3, reason: 'third form', idempotencyKey: KEY_C };
// D55. Key A with other terms: another request, not a retry of `requestA`.
const requestAOtherQuantity: RefundInput = { ...requestA, quantity: 1 };
const requestAOtherReason: RefundInput = { ...requestA, reason: 'later form' };
const requestAOtherTerms: RefundInput = { ...requestA, quantity: 1, reason: 'later form' };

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
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

/** Fails with a named error when `promise` has not settled after a short wait. */
function bounded<T>(promise: Promise<T>, what: string): Promise<T> {
  return Promise.race([
    promise,
    new Promise<T>((_, fail) => setTimeout(() => fail(new Error(`${what} did not settle`)), 200)),
  ]);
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
const refused: RefundOutcome = { ok: false, kind: 'refused', message: 'refund unresolved' };
const notFound: RefundOutcome = { ok: false, kind: 'not-found', message: 'refund order not found' };

/** A refund refusal action with every field, so a case states only what differs. */
function refusalAction(
  reason: Extract<RefundAction, { kind: 'refund-refused' }>['reason'],
  message: string,
  request: RefundInput | null,
  overrides: Partial<Extract<RefundAction, { kind: 'refund-refused' }>> = {},
): Extract<RefundAction, { kind: 'refund-refused' }> {
  return {
    kind: 'refund-refused',
    reason,
    message,
    request,
    joined: false,
    unresolved: false,
    settlement: null,
    blockingClaim: null,
    ...overrides,
  };
}

/** One held Commerce answer per dispatched key, and the requests that reached it. */
function heldDispatch() {
  const sent: RefundRequest[] = [];
  const answers = new Map<string, ReturnType<typeof deferred<RefundOutcome>>>();
  // Not async: the handler awaits this promise directly, so a case can order its own
  // continuation after the handler's.
  const dispatch = (req: RefundRequest) => {
    sent.push(req);
    const answer = deferred<RefundOutcome>();
    answers.set(req.idempotencyKey, answer);
    return answer.promise;
  };
  return { dispatch, sent, answer: (key: string) => answers.get(key) as ReturnType<typeof deferred<RefundOutcome>> };
}

/**
 * A call-through observer of a real tracker. It records the saved retry and the claim
 * when the owner finishes its claim, and, in a microtask queued by each `note`, whether
 * the claim ended in the same turn as the publication.
 */
function observed(tracker: UnresolvedRefundTracker) {
  const atFinish: { saved: RefundInput | undefined; active: RefundInput | undefined }[] = [];
  const afterNote: (ActiveRefund | undefined)[] = [];
  const wrapped: UnresolvedRefundTracker = {
    ...tracker,
    note(organizerId, request) {
      tracker.note(organizerId, request);
      queueMicrotask(() => afterNote.push(tracker.active(organizerId, request.orderId)));
    },
    acquire(organizerId, request) {
      const handle = tracker.acquire(organizerId, request);
      return {
        claim: handle.claim,
        finish(value) {
          atFinish.push({
            saved: tracker.find(organizerId, request.orderId),
            active: tracker.active(organizerId, request.orderId)?.request,
          });
          handle.finish(value);
        },
      };
    },
  };
  return { tracker: wrapped, atFinish, afterNote };
}

const ABANDONED: RefundSettlement = { outcome: 'abandoned' };
const COMPLETED: RefundSettlement = { outcome: 'completed', quantity: 2 };
const abandoned = (...keys: string[]) => new Map(keys.map((key) => [key, ABANDONED] as const));
const completed = (...keys: string[]) => new Map(keys.map((key) => [key, COMPLETED] as const));

describe('handleRefund: admission and the active claim', () => {
  it('claims the order in the same turn as the call, so a second key in that turn sends nothing', async () => {
    const real = createUnresolvedRefundTracker();
    const { tracker, atFinish, afterNote } = observed(real);
    const writes: { key: string; active: RefundInput | undefined; saved: RefundInput | undefined }[] = [];
    const held = deferred<RefundOutcome>();
    const dispatch = (req: RefundRequest) => {
      // What the tracker holds at the moment Commerce is called.
      writes.push({ key: req.idempotencyKey, active: real.active(ORGANIZER, req.orderId)?.request, saved: real.find(ORGANIZER, req.orderId) });
      return held.promise;
    };

    const first = handleRefund(form(requestA), staff, tracker, dispatch);
    // No await yet: the admission, the claim and the call already happened. The claim
    // is not a saved retry.
    expect(writes).toEqual([{ key: KEY_A, active: requestA, saved: undefined }]);

    // Not awaited: if the second key reached Commerce, the count below fails at once
    // instead of waiting on the held response.
    const second = handleRefund(form(requestB), staff, tracker, dispatch);
    expect(writes).toHaveLength(1);
    const blocked = await second;
    expect(blocked).toEqual({
      kind: 'refund',
      action: refusalAction('claim-blocked', CLAIM_BLOCKED_REFUND_MESSAGE, requestA, {
        blockingClaim: real.active(ORGANIZER, ORDER) ?? null,
      }),
      clearTerms: true,
    });
    // D46. The refusal holds the claim instance itself, so the page can tell it from a
    // later claim with the same key.
    expect(blocked.action.kind === 'refund-refused' && blocked.action.blockingClaim).toBe(real.active(ORGANIZER, ORDER));

    held.resolve(ambiguous);
    expect((await first).action).toEqual(
      refusalAction('ambiguous', 'Commerce could not be reached.', requestA, { unresolved: true }),
    );
    // The retry was saved before the claim ended, and the claim ended in the same turn.
    expect(atFinish).toEqual([{ saved: requestA, active: requestA }]);
    expect(afterNote).toEqual([undefined]);
    expect(real.active(ORGANIZER, ORDER)).toBeUndefined();
    expect(real.find(ORGANIZER, ORDER)).toEqual(requestA);
    expect(writes).toHaveLength(1);
  });

  it('refuses another key with the replay that holds the claim, and sends only the replay', async () => {
    const tracker = createUnresolvedRefundTracker();
    tracker.note(ORGANIZER, requestA);
    const { dispatch, sent, answer } = heldDispatch();

    const replay = handleRefund(form(requestA, { quantity: '5', reason: 'typed again' }), staff, tracker, dispatch);
    const b = await handleRefund(form(requestB), staff, tracker, dispatch);

    expect(b).toEqual({
      kind: 'refund',
      action: refusalAction('claim-blocked', CLAIM_BLOCKED_REFUND_MESSAGE, requestA, {
        blockingClaim: tracker.active(ORGANIZER, ORDER) ?? null,
      }),
      clearTerms: true,
    });
    answer(KEY_A).resolve({ ok: true, value: refundA });
    expect((await replay).action).toEqual({ kind: 'refunded', refund: refundA, request: requestA, joined: false });
    expect(sent.map((r) => [r.idempotencyKey, r.quantity, r.reason])).toEqual([[KEY_A, 2, 'first form']]);
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(tracker.active(ORGANIZER, ORDER)).toBeUndefined();
  });

  it('keeps the claim when the saved retry expires during the call, and saves it again with a new window', async () => {
    let now = 1_000;
    const tracker = createUnresolvedRefundTracker(() => now);
    tracker.note(ORGANIZER, requestA);
    const { dispatch, sent, answer } = heldDispatch();

    const replay = handleRefund(form(requestA), staff, tracker, dispatch);
    now += UNRESOLVED_TTL_MS + 1;
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(tracker.active(ORGANIZER, ORDER)?.request).toEqual(requestA);
    // With the retry gone, the claim alone refuses another key.
    expect((await handleRefund(form(requestB), staff, tracker, dispatch)).action).toMatchObject({ reason: 'claim-blocked', request: requestA });

    answer(KEY_A).resolve(ambiguous);
    await replay;
    const answeredAt = now;
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
    expect(sent.map((r) => r.idempotencyKey)).toEqual([KEY_A]);
    now = answeredAt + UNRESOLVED_TTL_MS;
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
    now++;
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
  });

  it('keeps the claim when the saved retry is retired during the call, and does not restore it', async () => {
    const tracker = createUnresolvedRefundTracker();
    tracker.note(ORGANIZER, requestA);
    const { dispatch, sent, answer } = heldDispatch();

    const replay = handleRefund(form(requestA), staff, tracker, dispatch);
    // What the resolver does on another page when Commerce confirms A abandoned.
    expect(tracker.clear(ORGANIZER, ORDER, KEY_A)).toBe(true);
    expect(tracker.confirmSettled(ORGANIZER, ORDER, KEY_A, ABANDONED)).toBe(true);
    expect(tracker.active(ORGANIZER, ORDER)).toMatchObject({ request: requestA, settlement: ABANDONED });
    expect((await handleRefund(form(requestB), staff, tracker, dispatch)).action).toMatchObject({ reason: 'claim-blocked', request: requestA });

    answer(KEY_A).resolve(ambiguous);
    const result = await replay;
    expect(result.action).toEqual(
      refusalAction('ambiguous', 'Commerce could not be reached.', requestA, { settlement: ABANDONED }),
    );
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(tracker.active(ORGANIZER, ORDER)).toBeUndefined();
    expect(sent.map((r) => r.idempotencyKey)).toEqual([KEY_A]);
  });

  it('does not let another key confirm the active request', async () => {
    const tracker = createUnresolvedRefundTracker();
    const { dispatch, answer } = heldDispatch();

    const first = handleRefund(form(requestA), staff, tracker, dispatch);
    expect(tracker.confirmSettled(ORGANIZER, ORDER, KEY_B, ABANDONED)).toBe(false);
    expect(tracker.confirmSettled(ORGANIZER, ORDER, KEY_A.toUpperCase(), ABANDONED)).toBe(false);
    answer(KEY_A).resolve(ambiguous);

    expect((await first).action).toEqual(
      refusalAction('ambiguous', 'Commerce could not be reached.', requestA, { unresolved: true }),
    );
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
  });
});

describe('handleRefund: a submission with the active key joins it', () => {
  it.each<[string, RefundOutcome, RefundActionResult]>([
    ['a success', { ok: true, value: refundA }, {
      kind: 'refund',
      action: { kind: 'refunded', refund: refundA, request: requestA, joined: false },
      clearTerms: true,
    }],
    ['a decided refusal with a status', notFound, {
      kind: 'refund',
      action: refusalAction('refused', 'refund order not found', requestA),
      status: 404,
      clearTerms: false,
    }],
    ['an ambiguous answer', ambiguous, {
      kind: 'refund',
      action: refusalAction('ambiguous', 'Commerce could not be reached.', requestA, { unresolved: true }),
      status: 200,
      clearTerms: true,
    }],
  ])('shares the owner\'s %s, with the owner\'s key, terms and status', async (_name, outcome, ownerResult) => {
    const tracker = createUnresolvedRefundTracker();
    const { dispatch, sent, answer } = heldDispatch();

    const owner = handleRefund(form(requestA), staff, tracker, dispatch);
    // Other terms and the order in another case, under the same key.
    const joiner = handleRefund(form({ ...requestA, quantity: 7, reason: 'other terms' }), staff, tracker, dispatch);
    expect(sent).toHaveLength(1);

    answer(KEY_A).resolve(outcome);
    expect(await owner).toEqual(ownerResult);
    expect(await joiner).toEqual({ ...ownerResult, action: { ...ownerResult.action, joined: true } });
    expect(sent.map((r) => [r.idempotencyKey, r.quantity, r.reason])).toEqual([[KEY_A, 2, 'first form']]);
    // Released after the answer: the next submission is admitted by the saved retry rules.
    expect(tracker.active(ORGANIZER, ORDER)).toBeUndefined();
  });

  it('joins across the UUID case of the order', async () => {
    const tracker = createUnresolvedRefundTracker();
    const { dispatch, sent, answer } = heldDispatch();
    const lower = { ...requestA, orderId: LETTER_ORDER };

    const owner = handleRefund(form(lower), staff, tracker, dispatch);
    const joiner = handleRefund(form({ ...lower, orderId: LETTER_ORDER.toUpperCase(), reason: 'upper case' }), staff, tracker, dispatch);
    answer(KEY_A).resolve(ambiguous);

    expect((await joiner).action).toMatchObject({ joined: true, request: lower });
    await owner;
    expect(sent).toHaveLength(1);
  });

  it('gives a waiter a safe failure with the owner\'s terms when the owner\'s dispatch throws', async () => {
    const tracker = createUnresolvedRefundTracker();
    tracker.note(ORGANIZER, requestA);
    const { dispatch, sent, answer } = heldDispatch();

    const owner = handleRefund(form(requestA), staff, tracker, dispatch);
    const waiter = handleRefund(form(requestA, { quantity: '9', reason: 'waiter terms' }), staff, tracker, dispatch);
    const failure = new Error('COMMERCE_STAFF_WRITE_TOKEN is not set');
    answer(KEY_A).reject(failure);

    await expect(owner).rejects.toBe(failure);
    expect(await bounded(waiter, 'the waiter')).toEqual({
      kind: 'refund',
      action: refusalAction('failed', OWNER_FAILED_REFUND_MESSAGE, requestA, { joined: true }),
      clearTerms: true,
    });
    expect(sent).toHaveLength(1);
    // The owner released its claim, kept the saved retry and made no retry of its own.
    expect(tracker.active(ORGANIZER, ORDER)).toBeUndefined();
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
  });

  it('creates no saved retry from a thrown first attempt', async () => {
    const tracker = createUnresolvedRefundTracker();
    const { dispatch, answer } = heldDispatch();

    const owner = handleRefund(form(requestA), staff, tracker, dispatch);
    const waiter = handleRefund(form(requestA), staff, tracker, dispatch);
    answer(KEY_A).reject(new Error('boom'));

    await expect(owner).rejects.toThrow('boom');
    expect((await bounded(waiter, 'the waiter')).action).toMatchObject({ reason: 'failed', joined: true, request: requestA });
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(tracker.active(ORGANIZER, ORDER)).toBeUndefined();
  });

  it('leaves no unhandled rejection when the owner throws and nobody joined', async () => {
    const tracker = createUnresolvedRefundTracker();
    const unhandled: unknown[] = [];
    const listener = (reason: unknown) => unhandled.push(reason);
    process.on('unhandledRejection', listener);
    try {
      const { dispatch, answer } = heldDispatch();
      const owner = handleRefund(form(requestA), staff, tracker, dispatch);
      answer(KEY_A).reject(new Error('boom'));
      await expect(owner).rejects.toThrow('boom');
      // Node reports an unhandled rejection after the microtask queue drains.
      await new Promise((done) => setTimeout(done, 20));
      expect(unhandled).toEqual([]);
      expect(tracker.active(ORGANIZER, ORDER)).toBeUndefined();
    } finally {
      process.off('unhandledRejection', listener);
    }
  });
});

// A9.1. A decided refusal of a saved retry settles the retry, not the original. The
// saved entry keeps its window while it lives, and is saved again when it was lost
// during the call.
describe('handleRefund: the saved window after a decided refusal of a retry', () => {
  function heldReplay(now: { value: number }) {
    const tracker = createUnresolvedRefundTracker(() => now.value);
    tracker.note(ORGANIZER, requestA);
    const real = tracker;
    const { tracker: watched, atFinish } = observed(real);
    const { dispatch, answer } = heldDispatch();
    const replay = handleRefund(form(requestA, { quantity: '5', reason: 'typed again' }), staff, watched, dispatch);
    return { tracker: real, atFinish, replay, answer: answer(KEY_A) };
  }

  it('saves the retry again with a new window when it expired during the call', async () => {
    const now = { value: 1_000 };
    const { tracker, atFinish, replay, answer } = heldReplay(now);
    now.value += UNRESOLVED_TTL_MS + 1;
    answer.resolve(refused);
    expect((await replay).action).toEqual(refusalAction('refused', 'refund unresolved', requestA, { unresolved: true }));
    expect(atFinish).toEqual([{ saved: requestA, active: requestA }]);
    const answeredAt = now.value;
    now.value = answeredAt + UNRESOLVED_TTL_MS;
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
    now.value++;
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
  });

  it('saves the retry again when it was evicted during the call', async () => {
    const now = { value: 1_000 };
    const { tracker, atFinish, replay, answer } = heldReplay(now);
    for (let i = 0; i < MAX_UNRESOLVED; i++) {
      tracker.note(ORGANIZER, { ...requestB, orderId: `order-${i}`, idempotencyKey: `key-${i}` });
    }
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
    answer.resolve(refused);
    await replay;
    expect(atFinish).toEqual([{ saved: requestA, active: requestA }]);
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
  });

  it('does not restore the retry when it was retired during the call, and reports the abandonment', async () => {
    const now = { value: 1_000 };
    const { tracker, atFinish, replay, answer } = heldReplay(now);
    tracker.clear(ORGANIZER, ORDER, KEY_A);
    tracker.confirmSettled(ORGANIZER, ORDER, KEY_A, ABANDONED);
    answer.resolve(refused);
    expect((await replay).action).toEqual(
      refusalAction('refused', 'refund unresolved', requestA, { settlement: ABANDONED }),
    );
    expect(atFinish).toEqual([{ saved: undefined, active: requestA }]);
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
  });

  it('keeps the original window of a live retry', async () => {
    const now = { value: 1_000 };
    const { tracker, replay, answer } = heldReplay(now);
    now.value += 10_000;
    answer.resolve(refused);
    await replay;
    now.value = 1_000 + UNRESOLVED_TTL_MS;
    expect(tracker.find(ORGANIZER, ORDER)).toEqual(requestA);
    now.value++;
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
  });
});

describe('handleRefund: clearTerms (A7)', () => {
  // Whether a fresh form may reuse the submitted terms. Each true row has its own
  // predicate; the false rows show the terms survive where staff must correct them.
  const answers: Record<string, RefundOutcome> = {
    ambiguous,
    refused: { ok: false, kind: 'refused', message: 'order has no captured money to refund' },
    abandoned: { ok: false, kind: 'abandoned', message: 'An operator recorded this refund as abandoned.' },
    refunded: { ok: true, value: refundA },
  };
  it.each<[string, RefundInput | null, ReturnType<typeof form>, keyof typeof answers | null, unknown, boolean]>([
    ['a parse refusal with no saved refund', null, form(requestA, { quantity: '0' }), null,
      refusalAction('invalid', 'Quantity must be a whole number between 1 and 50.', null), false],
    ['a parse refusal that names an order with a saved refund', requestA, form(requestB, { quantity: '0' }), null,
      refusalAction('invalid', 'Quantity must be a whole number between 1 and 50.', null), true],
    ['the different-key guard', requestA, form(requestB), null,
      refusalAction('blocked', BLOCKED_REFUND_MESSAGE, requestA), true],
    ['an exact-key retry with a decided refusal', requestA, form(requestA, { quantity: '5', reason: 'typed again' }), 'refused',
      refusalAction('refused', 'order has no captured money to refund', requestA, { unresolved: true }), true],
    ['a first-attempt ambiguity', null, form(requestA), 'ambiguous',
      refusalAction('ambiguous', 'Commerce could not be reached.', requestA, { unresolved: true }), true],
    ['a first-attempt decided refusal', null, form(requestA), 'refused',
      refusalAction('refused', 'order has no captured money to refund', requestA), false],
    ['a success', null, form(requestA), 'refunded',
      { kind: 'refunded', refund: refundA, request: requestA, joined: false }, true],
    ['a coded abandonment', null, form(requestA), 'abandoned',
      refusalAction('abandoned', 'An operator recorded this refund as abandoned.', requestA), true],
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
    // R7-1. Only a parse refusal carries the saved refund it found: every other path
    // carries its request in the action.
    expect(result.observedRefund).toEqual(answer === null && saved !== null && submitted !== null && (action as { reason?: string }).reason === 'invalid' ? saved : undefined);
    expect(sent.map((r) => [r.idempotencyKey, r.quantity, r.reason])).toEqual(
      // An exact-key retry sends the SAVED terms, not the typed ones.
      answer ? [[(saved ?? requestA).idempotencyKey, (saved ?? requestA).quantity, (saved ?? requestA).reason]] : [],
    );
  });

  // D30. No saved retry, but a first attempt holds the claim. The invalid form names
  // the same order with whitespace and in another case.
  it('decides clearTerms for a parse refusal while a first attempt holds the claim', async () => {
    const tracker = createUnresolvedRefundTracker();
    const lower = { ...requestA, orderId: LETTER_ORDER };
    const { dispatch, sent, answer } = heldDispatch();

    const owner = handleRefund(form(lower), staff, tracker, dispatch);
    expect(tracker.find(ORGANIZER, LETTER_ORDER)).toBeUndefined();
    const invalid = await handleRefund(
      form(requestB, { order_id: ` ${LETTER_ORDER.toUpperCase()} `, quantity: '0' }),
      staff,
      tracker,
      dispatch,
    );
    expect(invalid.action).toEqual(refusalAction('invalid', 'Quantity must be a whole number between 1 and 50.', null));
    expect(invalid.clearTerms).toBe(true);
    // A held claim is not a saved refund: the page reads the claim itself after its lookup.
    expect(invalid.observedRefund).toBeUndefined();

    answer(KEY_A).resolve({ ok: true, value: refundA });
    await owner;
    expect(sent).toHaveLength(1);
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
  /** A request that holds the order's active claim while the resolver runs. */
  claim?: RefundInput;
  /**
   * The action is a claim refusal by a claim on this request. `held`: the claim held
   * now (`claim` must name the same request). `ended`: a claim that was released before
   * `claim`, if any, was acquired, so a held `claim` is a later instance.
   */
  claimBlockedBy?: { request: RefundInput; instance: 'held' | 'ended' };
  /** Changes the refund tracker after `savedRefund` is saved, before the resolver runs. */
  prepare?: (refunds: UnresolvedRefundTracker) => void;
} & Partial<Omit<ResolveInput, 'refunds' | 'resends' | 'mintKey'>>;

/** The resolver with isolated real trackers and a counting key generator. */
function resolve(setup: Setup = {}) {
  const { savedRefund, savedResend, claim, claimBlockedBy, prepare, ...overrides } = setup;
  const refunds = createUnresolvedRefundTracker();
  const resends = createUnresolvedRedeliveryTracker();
  if (savedRefund) refunds.note(ORGANIZER, savedRefund);
  prepare?.(refunds);
  if (savedResend) resends.note(ORGANIZER, { orderId: ORDER, idempotencyKey: savedResend });
  let blockingClaim: ActiveRefund | null = null;
  if (claimBlockedBy?.instance === 'ended') {
    const ended = refunds.acquire(ORGANIZER, claimBlockedBy.request);
    blockingClaim = ended.claim;
    ended.finish({ kind: 'failed', request: claimBlockedBy.request });
  }
  const owner = claim ? refunds.acquire(ORGANIZER, claim) : undefined;
  if (claimBlockedBy?.instance === 'held') blockingClaim = owner?.claim ?? null;
  const action: OrderPageAction = claimBlockedBy
    ? refusalAction('claim-blocked', CLAIM_BLOCKED_REFUND_MESSAGE, claimBlockedBy.request, { blockingClaim })
    : (overrides.action ?? { kind: 'none' });
  let minted = 0;
  const result = resolveOrderForms({
    organizerId: ORGANIZER,
    view: completedView,
    lookupOrderId: ORDER,
    refundOrderId: ORDER,
    clearTerms: false,
    submittedTerms: { quantity: '4', reason: 'typed terms' },
    observedRefund: null,
    settledRefunds: new Map(),
    refunds,
    resends,
    mintKey: () => `f0000000-0000-4000-8000-0000000000${String(++minted).padStart(2, '0')}`,
    ...overrides,
    action,
  });
  return { result, refunds, resends, owner, action };
}

const noGuidance: OrderGuidance = {
  replay: false,
  retrySavedRefund: false,
  retryExactKey: false,
  retryOtherTerms: false,
  reconcile: false,
  observedRetryOtherTerms: false,
  outcomeUnknown: false,
  actionSettlement: null,
  newRefundInAlert: null,
  newRefundInNotice: null,
  refundInProgress: false,
  waitForActiveRefund: false,
};

const refundAmbiguous = (request: RefundInput, overrides = {}): OrderPageAction =>
  refusalAction('ambiguous', 'Commerce could not be reached.', request, { unresolved: true, ...overrides });
const refundUnresolvedRefusal = (request: RefundInput, overrides = {}): OrderPageAction =>
  refusalAction('refused', 'refund unresolved', request, { unresolved: true, ...overrides });
const refundBlocked = (request: RefundInput): OrderPageAction => refusalAction('blocked', BLOCKED_REFUND_MESSAGE, request);
/** A claim refusal with no claim instance, for cases where no claim is held at the final read. */
const claimBlocked = (request: RefundInput): OrderPageAction =>
  refusalAction('claim-blocked', CLAIM_BLOCKED_REFUND_MESSAGE, request);
const codedAbandonment = (request: RefundInput): OrderPageAction =>
  refusalAction('abandoned', 'An operator recorded this refund as abandoned.', request);
const resendAmbiguous = (key: string): OrderPageAction => ({
  kind: 'redelivery-refused', message: 'redeliver tickets', ambiguous: true, subjectKey: key,
});
const resent: OrderPageAction = {
  kind: 'redelivered', redelivery: { orderId: ORDER, ticketCount: 2, replay: false },
};

describe('resolveOrderForms: prefill and form eligibility', () => {
  it.each<[string, Setup, { retry: RefundInput | null; fresh: { quantity: string; reason: string } | null; resend: { key: string | RegExp; resuming: boolean } | null }]>([
    ['ordinary correction prefill', {}, {
      retry: null, fresh: { quantity: '4', reason: 'typed terms' }, resend: { key: FRESH, resuming: false },
    }],
    // A saved refund that the page saw and then lost: see the D49 cases below.
    ['the handler clears terms with no earlier observation', { clearTerms: true }, {
      retry: null, fresh: { quantity: '', reason: '' }, resend: { key: FRESH, resuming: false },
    }],
    ['an unavailable order with a saved refund and a saved resend', {
      view: unavailableView, savedRefund: requestA, savedResend: RESEND_KEY, observedRefund: requestA,
    }, { retry: requestA, fresh: null, resend: null }],
    ['a completed order with a saved refund and a saved resend', {
      savedRefund: requestA, savedResend: RESEND_KEY, observedRefund: requestA,
    }, { retry: requestA, fresh: null, resend: { key: RESEND_KEY, resuming: true } }],
    ['an order that is not completed', { view: pendingView }, { retry: null, fresh: null, resend: null }],
    ['an unavailable order with nothing saved', { view: unavailableView, savedResend: RESEND_KEY }, {
      retry: null, fresh: null, resend: null,
    }],
    ['no lookup at all, with a saved refund', { view: null, lookupOrderId: undefined, savedRefund: requestA }, {
      retry: requestA, fresh: null, resend: null,
    }],
    // A live claim withholds the fresh form, and only the fresh form.
    ['a completed order while a refund is being sent', { claim: requestA }, {
      retry: null, fresh: null, resend: { key: FRESH, resuming: false },
    }],
    ['a saved retry while its replay is being sent', { savedRefund: requestA, claim: requestA, observedRefund: requestA }, {
      retry: requestA, fresh: null, resend: { key: FRESH, resuming: false },
    }],
    // These withhold the fresh form for the whole response, also with no claim left.
    ['a claim-blocked submission after the blocking request ended', {
      claimBlockedBy: { request: requestA, instance: 'ended' }, clearTerms: true,
    }, { retry: null, fresh: null, resend: { key: FRESH, resuming: false } }],
    ['a joined submission whose owner failed', {
      action: refusalAction('failed', OWNER_FAILED_REFUND_MESSAGE, requestA, { joined: true }), clearTerms: true,
    }, { retry: null, fresh: null, resend: { key: FRESH, resuming: false } }],
    ['a joined submission whose owner failed, with a saved retry', {
      action: refusalAction('failed', OWNER_FAILED_REFUND_MESSAGE, requestA, { joined: true }), clearTerms: true,
      savedRefund: requestA, observedRefund: requestA,
    }, { retry: requestA, fresh: null, resend: { key: FRESH, resuming: false } }],
    // D45 (R4-1). No fresh form while the action, its blocker or its joined owner names a
    // key that no exact evidence settled. Expiry and eviction are not evidence.
    ['an unresolved decided refusal whose saved entry expired during the waits', {
      action: refundUnresolvedRefusal(requestA), clearTerms: true, observedRefund: requestA,
    }, { retry: null, fresh: null, resend: { key: FRESH, resuming: false } }],
    ['an ambiguous refund whose saved entry is gone', { action: refundAmbiguous(requestA), clearTerms: true }, {
      retry: null, fresh: null, resend: { key: FRESH, resuming: false },
    }],
    ['a joined unresolved refusal whose saved entry is gone', {
      action: refundUnresolvedRefusal(requestA, { joined: true }), clearTerms: true,
    }, { retry: null, fresh: null, resend: { key: FRESH, resuming: false } }],
    ['an ambiguous refund beside the retirement of another key', {
      action: refundAmbiguous(requestA), clearTerms: true, savedRefund: requestB, observedRefund: requestB,
      settledRefunds: abandoned(KEY_B),
    }, { retry: null, fresh: null, resend: { key: FRESH, resuming: false } }],
    ['a saved-key refusal whose blocker expired during the waits', {
      action: refundBlocked(requestA), clearTerms: true, observedRefund: requestA,
    }, { retry: null, fresh: null, resend: { key: FRESH, resuming: false } }],
    // The same without an observation: the blocker expired before the page looked (D45).
    ['a saved-key refusal whose blocker expired before the page looked', { action: refundBlocked(requestA), clearTerms: true }, {
      retry: null, fresh: null, resend: { key: FRESH, resuming: false },
    }],
    ['a saved-key refusal whose blocker is confirmed abandoned after another response retired it', {
      action: refundBlocked(requestA), clearTerms: true, observedRefund: requestA, settledRefunds: abandoned(KEY_A),
    }, { retry: null, fresh: { quantity: '', reason: '' }, resend: { key: FRESH, resuming: false } }],
    ['an unresolved refusal whose key the detail confirms', {
      action: refundUnresolvedRefusal(requestA), clearTerms: true, settledRefunds: abandoned(KEY_A),
    }, { retry: null, fresh: { quantity: '', reason: '' }, resend: { key: FRESH, resuming: false } }],
    ['an unresolved refusal whose key the detail confirms only in another case', {
      action: refundUnresolvedRefusal(requestC), clearTerms: true, settledRefunds: abandoned(KEY_C.toUpperCase()),
    }, { retry: null, fresh: null, resend: { key: FRESH, resuming: false } }],
    ['a first-attempt decided refusal, which settled its key', {
      action: refusalAction('refused', 'refund unresolved', requestA),
    }, { retry: null, fresh: { quantity: '4', reason: 'typed terms' }, resend: { key: FRESH, resuming: false } }],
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
  it.each<[string, Setup, Partial<OrderGuidance>]>([
    // D51 (A5-1). An ambiguous refund whose key is on the retry form gets the exact-key
    // guidance, never a replay promise: Commerce can refuse a repeat from another staff member.
    ['an ambiguous refund whose key is on the retry form', { action: refundAmbiguous(requestA), savedRefund: requestA }, {
      retryExactKey: true, outcomeUnknown: true,
    }],
    ['an ambiguous refund beside a retry for another key', { action: refundAmbiguous(requestA), savedRefund: requestB }, {
      reconcile: true, outcomeUnknown: true,
    }],
    ['an ambiguous refund beside a retry whose key differs only in case', {
      action: refundAmbiguous({ ...requestC, idempotencyKey: KEY_C.toUpperCase() }), savedRefund: requestC,
    }, { reconcile: true, outcomeUnknown: true }],
    ['an ambiguous refund whose saved entry is gone', { action: refundAmbiguous(requestA) }, { reconcile: true, outcomeUnknown: true }],
    // D55 (A6-1). A request is its key, quantity and reason. A retry form with the same key
    // and other terms is not this request's retry: reconcile it before using the form.
    ['an ambiguous refund whose key is on the retry form with another quantity', {
      action: refundAmbiguous(requestA), savedRefund: requestAOtherQuantity,
    }, { retryOtherTerms: true, outcomeUnknown: true }],
    ['an ambiguous refund whose key is on the retry form with another reason', {
      action: refundAmbiguous(requestA), savedRefund: requestAOtherReason,
    }, { retryOtherTerms: true, outcomeUnknown: true }],
    // A decided refusal of a saved retry leaves its key unresolved too. Its alert states
    // the exact-key guarantee, not a replay promise (A4-1): Commerce can refuse a repeat
    // from another staff member.
    ['an unresolved decided refusal whose key is on the retry form', { action: refundUnresolvedRefusal(requestA), savedRefund: requestA }, {
      retryExactKey: true,
    }],
    ['a joined unresolved decided refusal whose key is on the retry form', {
      action: refundUnresolvedRefusal(requestA, { joined: true }), savedRefund: requestA,
    }, { retryExactKey: true }],
    ['an unresolved decided refusal whose saved entry is gone', { action: refundUnresolvedRefusal(requestA) }, { reconcile: true }],
    ['a blocked refund whose blocking key is on the retry form', { action: refundBlocked(requestA), savedRefund: requestA }, { retrySavedRefund: true }],
    ['a blocked refund whose blocking key is on the retry form with other terms', {
      action: refundBlocked(requestA), savedRefund: requestAOtherTerms,
    }, { retryOtherTerms: true }],
    // D45. An unsettled blocker on no rendered form gets the reconcile instruction.
    ['a blocked refund beside a retry for another key', { action: refundBlocked(requestA), savedRefund: requestB }, { reconcile: true }],
    ['a blocked refund whose blocker expired', { action: refundBlocked(requestA) }, { reconcile: true }],
    // D50 (R5-2). Another response retired the blocker. The alert states its abandonment
    // and gives the new-refund instruction once, beside the fresh form.
    ['a blocked refund whose blocker is confirmed abandoned', { action: refundBlocked(requestA), settledRefunds: abandoned(KEY_A) }, {
      actionSettlement: ABANDONED, newRefundInAlert: ABANDONED,
    }],
    // Wait guidance takes precedence over every instruction to use the saved form.
    ['a blocked refund whose key is on the retry form while a refund is being sent', {
      action: refundBlocked(requestA), savedRefund: requestA, claim: requestA,
    }, { refundInProgress: true }],
    ['an ambiguous refund whose key is on the retry form while a refund is being sent', {
      action: refundAmbiguous(requestA), savedRefund: requestA, claim: requestA,
    }, { refundInProgress: true, outcomeUnknown: true }],
    ['an unresolved decided refusal whose key is on the retry form while a refund is being sent', {
      action: refundUnresolvedRefusal(requestA), savedRefund: requestA, claim: requestA,
    }, { refundInProgress: true }],
    // D46 (R4-2). The wait instruction is for the same claim instance only. Progress
    // always describes the claim held at the final read.
    ['a claim-blocked submission while the blocking claim is still held', {
      claimBlockedBy: { request: requestA, instance: 'held' }, claim: requestA,
    }, { waitForActiveRefund: true }],
    ['a claim-blocked submission after the blocking claim ended', { claimBlockedBy: { request: requestA, instance: 'ended' } }, {}],
    ['a claim-blocked submission while a later claim with the same key is held', {
      claimBlockedBy: { request: requestA, instance: 'ended' }, claim: requestA,
    }, { refundInProgress: true }],
    ['a claim-blocked submission while a later claim with another key is held', {
      claimBlockedBy: { request: requestA, instance: 'ended' }, claim: requestB,
    }, { refundInProgress: true }],
    ['a joined result while a later refund is being sent', {
      action: { kind: 'refunded', refund: refundA, request: requestA, joined: true }, claim: requestB,
    }, { refundInProgress: true }],
    ['a joined ambiguous answer while a later refund is being sent', {
      action: refundAmbiguous(requestA, { joined: true }), claim: requestB,
    }, { refundInProgress: true, reconcile: true, outcomeUnknown: true }],
    ['a successful refund while a later refund is being sent', {
      action: { kind: 'refunded', refund: refundA, request: requestA, joined: false }, claim: requestB,
    }, { refundInProgress: true }],
    ['a parse refusal while a refund is being sent', {
      action: refusalAction('invalid', 'Quantity must be a whole number between 1 and 50.', null), claim: requestA, clearTerms: true,
    }, { refundInProgress: true }],
    ['a plain lookup while a refund is being sent', { claim: requestA }, { refundInProgress: true }],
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
    ['a coded abandonment beside a fresh form', { action: codedAbandonment(requestA), clearTerms: true }, { newRefundInAlert: ABANDONED }],
    ['a coded abandonment beside a retry for another key', {
      action: codedAbandonment(requestA), clearTerms: true, savedRefund: requestB,
    }, {}],
  ])('%s', (_name, setup, want) => {
    const { result, action } = resolve(setup);
    expect(result.guidance).toEqual({ ...noGuidance, ...want });
    // The action, and so its own message, survives every mismatch.
    expect(result.action).toEqual(action);
    // Progress names the claim held at the final read, never the blocking request.
    expect(result.activeRefund).toEqual(setup.claim ?? null);
  });

  it('keeps a resend result and its form beside a refund in progress, with no fresh refund form', () => {
    const { result } = resolve({ action: resent, claim: requestA });
    expect(result.action).toEqual(resent);
    expect(result.resendForm).toEqual({ idempotencyKey: expect.stringMatching(FRESH), resuming: false });
    expect(result.refundForm).toBeNull();
    expect(result.activeRefund).toEqual(requestA);
    expect(result.guidance).toEqual({ ...noGuidance, refundInProgress: true });
  });
});

// D49 (R5-1). The saved refund that the page found before its staff detail read. Only
// an exact confirmation of its key or a success for it settles that key. Its expiry or
// eviction during the read does not.
describe('resolveOrderForms: the saved refund observed before the last wait', () => {
  const invalid = refusalAction('invalid', 'Quantity must be a whole number between 1 and 50.', null);
  const refundedA: OrderPageAction = { kind: 'refunded', refund: refundA, request: requestA, joined: false };

  it.each<[string, Setup, { reconcile: RefundInput | null; retry: RefundInput | null; fresh: boolean; guidance?: Partial<OrderGuidance> }]>([
    ['a lookup whose observed key expired', { observedRefund: requestA }, { reconcile: requestA, retry: null, fresh: false }],
    ['a lookup whose observed key was evicted', {
      observedRefund: requestA,
      savedRefund: requestA,
      prepare: (refunds) => {
        for (let i = 0; i < MAX_UNRESOLVED; i++) {
          refunds.note(ORGANIZER, { ...requestB, orderId: `order-${i}`, idempotencyKey: `key-${i}` });
        }
        expect(refunds.find(ORGANIZER, ORDER)).toBeUndefined();
      },
    }, { reconcile: requestA, retry: null, fresh: false }],
    ['an invalid refund whose observed key was lost', { action: invalid, clearTerms: true, observedRefund: requestA }, {
      reconcile: requestA, retry: null, fresh: false,
    }],
    ['an observed key lost beside a retry for another key', { observedRefund: requestA, savedRefund: requestB }, {
      reconcile: requestA, retry: requestB, fresh: false,
    }],
    ['an observed key that the detail confirms only in another case', {
      observedRefund: requestC, settledRefunds: abandoned(KEY_C.toUpperCase()),
    }, { reconcile: requestC, retry: null, fresh: false }],
    ['an observed key still on the retry form', { observedRefund: requestA, savedRefund: requestA }, {
      reconcile: null, retry: requestA, fresh: false,
    }],
    // D55. The retry form has the observed key with other terms, so it does not carry the
    // observed request.
    ['an observed key on the retry form with other terms', { observedRefund: requestA, savedRefund: requestAOtherTerms }, {
      reconcile: requestA, retry: requestAOtherTerms, fresh: false, guidance: { observedRetryOtherTerms: true },
    }],
    ['an observed key that the detail confirms abandoned', { observedRefund: requestA, settledRefunds: abandoned(KEY_A) }, {
      reconcile: null, retry: null, fresh: true,
    }],
    ['a success for the observed key', { action: refundedA, clearTerms: true, observedRefund: requestA }, {
      reconcile: null, retry: null, fresh: true,
    }],
    ['a success for another key', {
      action: { kind: 'refunded', refund: refundA, request: requestB, joined: false }, clearTerms: true, observedRefund: requestA,
    }, { reconcile: requestA, retry: null, fresh: false }],
    ['a success for the observed key with other terms', {
      action: { kind: 'refunded', refund: refundA, request: requestAOtherTerms, joined: false }, clearTerms: true, observedRefund: requestA,
    }, { reconcile: requestA, retry: null, fresh: false }],
    // D56 (R6-1). The notice stays unless the action alert already tells staff to reconcile
    // that same request.
    ['a claim refusal that names the observed request', { action: claimBlocked(requestA), clearTerms: true, observedRefund: requestA }, {
      reconcile: requestA, retry: null, fresh: false,
    }],
    ['a first-attempt decided refusal of the observed request', {
      action: refusalAction('refused', 'refund unresolved', requestA), observedRefund: requestA,
    }, { reconcile: requestA, retry: null, fresh: false }],
    ['an unresolved refusal whose observed request has other terms', {
      action: refundUnresolvedRefusal(requestAOtherTerms), clearTerms: true, observedRefund: requestA,
    }, { reconcile: requestA, retry: null, fresh: false, guidance: { reconcile: true } }],
    // D45's wording already covers a key that the action or its blocker names.
    ['a blocked refund whose observed blocker expired', { action: refundBlocked(requestA), clearTerms: true, observedRefund: requestA }, {
      reconcile: null, retry: null, fresh: false, guidance: { reconcile: true },
    }],
    ['an unresolved refusal whose observed key expired', {
      action: refundUnresolvedRefusal(requestA), clearTerms: true, observedRefund: requestA,
    }, { reconcile: null, retry: null, fresh: false, guidance: { reconcile: true } }],
  ])('%s', (_name, setup, want) => {
    const { result } = resolve(setup);
    expect(result.reconcileRefund).toEqual(want.reconcile);
    expect(result.refundRetry).toEqual(want.retry);
    if (want.fresh) expect(result.refundForm).toEqual({ idempotencyKey: expect.stringMatching(FRESH), quantity: '', reason: '' });
    else expect(result.refundForm).toBeNull();
    expect(result.guidance).toEqual({ ...noGuidance, ...want.guidance });
    expect(result.action).toEqual(setup.action ?? { kind: 'none' });
  });
});

describe('resolveOrderForms: retirement and confirmation', () => {
  const refusalOf = (request: RefundInput | null): OrderPageAction =>
    refusalAction(request === null ? 'invalid' : 'refused', 'refused', request);

  it.each<[string, Setup, { retired: RefundInput | null; kept: RefundInput | undefined; action: 'kept' | 'none'; newRefund: boolean; fresh?: boolean; unknown?: boolean }]>([
    // D57 (R6-2). Only the action's own request (D55), unresolved or abandoned under a code,
    // gives way. A decided refusal left nothing unresolved, so it stays beside the notice.
    ['the tracked key is confirmed and cleared, with an unresolved refusal of that request', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A),
      action: refundUnresolvedRefusal(requestA), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'none', newRefund: true }],
    ['the tracked key is confirmed and cleared, with a coded abandonment of that request', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A),
      action: codedAbandonment(requestA), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'none', newRefund: true }],
    ['the tracked key is confirmed and cleared, with a decided refusal of that request', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A), action: refusalOf(requestA),
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
    ['a first-attempt quantity refusal of the retired key, whose later valid request is confirmed abandoned', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A),
      action: refusalAction('refused', 'refund quantity exceeds the order', { ...requestA, quantity: 9, reason: 'too many' }),
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
    ['the tracked key is confirmed and cleared, with an unresolved answer for that key', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A), action: refundAmbiguous(requestA), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'none', newRefund: true }],
    ['the detail names only another key', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_B), action: refusalOf(requestA),
    }, { retired: null, kept: requestA, action: 'kept', newRefund: false }],
    ['the detail names the key in another case', {
      savedRefund: requestC, observedRefund: requestC, settledRefunds: abandoned(KEY_C.toUpperCase()), action: refusalOf(requestC),
    }, { retired: null, kept: requestC, action: 'kept', newRefund: false }],
    ['a refusal about another key', {
      savedRefund: requestB, observedRefund: requestB, settledRefunds: abandoned(KEY_B), action: refusalOf(requestA),
    }, { retired: requestB, kept: undefined, action: 'kept', newRefund: true }],
    ['a parse refusal', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A), action: refusalOf(null), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
    ['an unknown outcome for another key', {
      savedRefund: requestB, observedRefund: requestB, settledRefunds: abandoned(KEY_B), action: refundAmbiguous(requestA), clearTerms: true,
    }, { retired: requestB, kept: undefined, action: 'kept', newRefund: false, fresh: false, unknown: true }],
    ['a resend result', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A), action: resent,
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
    // D24. A blocked result survives the retirement of its blocker.
    ['a saved-key refusal whose blocker is retired', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A), action: refundBlocked(requestA), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
    ['a claim refusal whose blocker is retired', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A), action: claimBlocked(requestA), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: false, fresh: false }],
    // A9.4. A joined page shows the owner's outcome, which staff there did not otherwise see.
    ['a joined unresolved refusal of the retired key', {
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A),
      action: refundUnresolvedRefusal(requestA, { joined: true }), clearTerms: true,
    }, { retired: requestA, kept: undefined, action: 'kept', newRefund: true }],
  ])('%s', (_name, setup, want) => {
    const { result, refunds } = resolve(setup);
    expect(result.retiredRefund).toEqual(want.retired && { request: want.retired, settlement: ABANDONED });
    expect(refunds.find(ORGANIZER, ORDER)).toEqual(want.kept);
    expect(result.refundRetry).toEqual(want.kept ?? null);
    expect(result.action).toEqual(want.action === 'none' ? { kind: 'none' } : setup.action);
    expect(result.guidance.newRefundInNotice).toEqual(want.newRefund ? ABANDONED : null);
    // The instruction appears once: never in the alert as well.
    expect(result.guidance.newRefundInAlert).toBeNull();
    // A retirement settles only the retired key. It says nothing about another key.
    expect(result.guidance.outcomeUnknown).toBe(want.unknown ?? false);
    if (want.retired) {
      // A retirement leaves a blank fresh form on a completed order, except where the
      // page still names an unsettled key or refused a submission for an active claim.
      if (want.fresh === false) expect(result.refundForm).toBeNull();
      else
        expect(result.refundForm).toEqual({ idempotencyKey: expect.stringMatching(FRESH), quantity: '', reason: '' });
    }
  });

  // D47 (R4-3). The resolver's exact-key decision, not a template inference, says whether
  // the outcome is still unknown.
  it('states no unknown outcome for a joined ambiguous answer whose own key this response retires', () => {
    const { result } = resolve({
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A),
      action: refundAmbiguous(requestA, { joined: true }), clearTerms: true,
    });
    expect(result.action).toMatchObject({ reason: 'ambiguous', joined: true, request: requestA });
    expect(result.retiredRefund).toEqual({ request: requestA, settlement: ABANDONED });
    expect(result.guidance).toEqual({ ...noGuidance, newRefundInNotice: ABANDONED });
  });

  it('names a joined result with the owner\'s terms and the retired entry with its own', () => {
    const { result } = resolve({
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A),
      action: refundUnresolvedRefusal(requestA, { joined: true }), clearTerms: true,
    });
    expect(result.action).toMatchObject({ joined: true, request: requestA });
    expect(result.retiredRefund).toEqual({ request: requestA, settlement: ABANDONED });
    expect(result.guidance).toEqual({ ...noGuidance, newRefundInNotice: ABANDONED });
  });

  // D55, D57. The retired request has the action's key with other terms, so the action
  // stays. Commerce's evidence is per key: the alert states the abandonment of the action's
  // key, because the notice names other terms, and the new-refund instruction appears once.
  it('keeps an unresolved answer for the retired key with other terms and states its abandonment', () => {
    const action = refundAmbiguous(requestAOtherTerms);
    const { result } = resolve({
      savedRefund: requestA, observedRefund: requestA, settledRefunds: abandoned(KEY_A), action, clearTerms: true,
    });
    expect(result.action).toEqual(action);
    expect(result.retiredRefund).toEqual({ request: requestA, settlement: ABANDONED });
    expect(result.reconcileRefund).toBeNull();
    expect(result.guidance).toEqual({ ...noGuidance, actionSettlement: ABANDONED, newRefundInAlert: ABANDONED });
    expect(result.refundForm).toEqual({ idempotencyKey: expect.stringMatching(FRESH), quantity: '', reason: '' });
  });

  // BUG-11. A completed refund whose answer was lost settles as an abandoned one does. The
  // page gives its own message and instruction, so the resolver passes the settlement on.
  it('retires a saved refund that Commerce completed, for a lookup and for an unresolved retry', () => {
    const notice = { ...noGuidance, newRefundInNotice: COMPLETED };
    for (const action of [undefined, refundUnresolvedRefusal(requestA), refundAmbiguous(requestA)]) {
      const { result, refunds } = resolve({
        savedRefund: requestA, observedRefund: requestA, settledRefunds: completed(KEY_A), clearTerms: true, ...(action ? { action } : {}),
      });
      expect(result.retiredRefund).toEqual({ request: requestA, settlement: COMPLETED });
      expect(result.action).toEqual({ kind: 'none' });
      expect(result.guidance).toEqual(notice);
      expect(result.reconcileRefund).toBeNull();
      expect(result.refundForm).toEqual({ idempotencyKey: expect.stringMatching(FRESH), quantity: '', reason: '' });
      expect(refunds.find(ORGANIZER, ORDER)).toBeUndefined();
    }
  });

  it('states a completion in the alert when another response retired the blocking refund first', () => {
    const { result } = resolve({ action: refundBlocked(requestA), clearTerms: true, observedRefund: requestA, settledRefunds: completed(KEY_A) });
    expect(result.guidance).toEqual({ ...noGuidance, actionSettlement: COMPLETED, newRefundInAlert: COMPLETED });
    expect(result.refundForm).not.toBeNull();
  });

  it('does not save a retry again when Commerce completed it during the call', async () => {
    const tracker = createUnresolvedRefundTracker();
    tracker.note(ORGANIZER, requestA);
    const { dispatch, answer } = heldDispatch();
    const owner = handleRefund(form(requestA), staff, tracker, dispatch);
    resolveOrderForms({
      organizerId: ORGANIZER, action: { kind: 'none' }, view: completedView, lookupOrderId: ORDER, refundOrderId: ORDER,
      clearTerms: false, submittedTerms: { quantity: '', reason: '' }, observedRefund: requestA, settledRefunds: completed(KEY_A),
      refunds: tracker, resends: createUnresolvedRedeliveryTracker(), mintKey: () => 'unused',
    });
    answer(KEY_A).resolve({ ok: false, kind: 'ambiguous', message: 'Commerce could not be reached.' });
    expect((await owner).action).toMatchObject({ unresolved: false, settlement: COMPLETED });
    expect(tracker.find(ORGANIZER, ORDER)).toBeUndefined();
  });

  // D23. Only an exact confirmation of the unresolved action's own key settles it.
  it.each<[string, Setup, Partial<OrderGuidance>]>([
    ['the detail confirms the action\'s key after its entry is gone', {
      action: refundAmbiguous(requestA), settledRefunds: abandoned(KEY_A), clearTerms: true,
    }, { actionSettlement: ABANDONED, newRefundInAlert: ABANDONED }],
    ['the detail confirms the action\'s key in another case', {
      action: refundAmbiguous(requestC), settledRefunds: abandoned(KEY_C.toUpperCase()), clearTerms: true,
    }, { reconcile: true, outcomeUnknown: true }],
    ['the detail confirms another key', {
      action: refundUnresolvedRefusal(requestA), settledRefunds: abandoned(KEY_B), clearTerms: true,
    }, { reconcile: true }],
    // A9.2. The owner recorded the confirmation it saw while it held the claim.
    ['the owner\'s page with a confirmation recorded on its claim', {
      action: refundAmbiguous(requestA, { unresolved: false, settlement: ABANDONED }), clearTerms: true,
    }, { actionSettlement: ABANDONED, newRefundInAlert: ABANDONED }],
    ['a joined page with the owner\'s confirmation', {
      action: refundUnresolvedRefusal(requestA, { unresolved: false, settlement: ABANDONED, joined: true }), clearTerms: true,
    }, { actionSettlement: ABANDONED, newRefundInAlert: ABANDONED }],
    ['a confirmation beside a retry for another key', {
      action: refundAmbiguous(requestA, { unresolved: false, settlement: ABANDONED }), clearTerms: true, savedRefund: requestB,
    }, { actionSettlement: ABANDONED }],
  ])('%s', (_name, setup, want) => {
    const { result } = resolve(setup);
    expect(result.guidance).toEqual({ ...noGuidance, ...want });
    expect(result.action).toEqual(setup.action);
  });

  it('records a confirmation of the active key on the claim, which stays held', () => {
    const { result, refunds, owner } = resolve({
      savedRefund: requestA, observedRefund: requestA, claim: requestA, settledRefunds: abandoned(KEY_A),
    });
    expect(result.retiredRefund).toEqual({ request: requestA, settlement: ABANDONED });
    expect(refunds.active(ORGANIZER, ORDER)).toMatchObject({ request: requestA, settlement: ABANDONED });
    expect(result.refundForm).toBeNull();
    expect(result.guidance).toEqual({ ...noGuidance, refundInProgress: true });
    expect(refunds.active(ORGANIZER, ORDER)).toBe(owner?.claim);
    owner?.finish({ kind: 'failed', request: requestA });
    expect(refunds.active(ORGANIZER, ORDER)).toBeUndefined();
  });

  it('records nothing on the claim for another key', () => {
    const { refunds } = resolve({ claim: requestA, settledRefunds: abandoned(KEY_B, KEY_A.toUpperCase()) });
    expect(refunds.active(ORGANIZER, ORDER)).toMatchObject({ request: requestA, settlement: null });
  });
});
