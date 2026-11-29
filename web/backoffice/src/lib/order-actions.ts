// The order console's two write actions (TKT-616): refund and resend.
//
// Each handler owns its tracker policy and returns one result: the action to show,
// the request still outstanding for that action, an optional HTTP status, and whether
// the page clears the submitted refund terms. The page applies the result once, then
// reloads the order beneath it. The lookup must change none of these values.
//
// The trackers and clients are parameters, so a test can give each handler an isolated
// tracker and a held client response. The page passes the process singletons and the
// real clients.
import type { Redelivery, redeliverOrderTickets } from './access';
import type { Refund, refundOrder } from './commerce';
import {
  unresolvedRefund,
  type parseRedelivery,
  type parseRefund,
  type RedeliveryInput,
  type RefundInput,
} from './order-console';
import type { StaffPrincipal } from './session';
import type { UnresolvedRedeliveryTracker } from './unresolved-redeliveries';
import type { UnresolvedRefundTracker } from './unresolved-refunds';

export type RefundActionResult = {
  kind: 'refund';
  action:
    | { kind: 'refunded'; refund: Refund }
    | { kind: 'refund-refused'; message: string; ambiguous: boolean };
  /** The refund still hanging over this order, or null. */
  outstanding: RefundInput | null;
  /** Set only when Commerce answered with a refusal. */
  status?: 200 | 404;
  clearTerms: boolean;
};

export type ResendActionResult = {
  kind: 'resend';
  action:
    | { kind: 'redelivered'; redelivery: Redelivery }
    | { kind: 'redelivery-refused'; message: string; ambiguous: boolean };
  /** The resend still hanging over this order, or null. */
  outstanding: RedeliveryInput | null;
  /** Set only when Access answered with a refusal. */
  status?: 200 | 404;
  /** A resend carries no refund terms. */
  clearTerms: false;
};

export type OrderActionResult = RefundActionResult | ResendActionResult;

/**
 * Apply one refund form.
 *
 * Everything before the call to Commerce runs in ONE synchronous turn: the lookup,
 * the different-key refusal and the claim. Two forms rendered before either response
 * arrives can carry different keys, and only the first one may leave this process. An
 * `await` before `tracker.note` would let the second form pass the lookup too.
 *
 * `submittedOrderId` is the raw form field. A form that fails validation can still
 * name an order with a saved retry, and the page must offer that retry.
 */
export async function handleRefund(
  form: { parsed: ReturnType<typeof parseRefund>; submittedOrderId: string },
  staff: Pick<StaffPrincipal, 'organizerId' | 'staffId' | 'organizerAssertion'>,
  tracker: UnresolvedRefundTracker,
  dispatch: typeof refundOrder,
): Promise<RefundActionResult> {
  const { parsed } = form;
  if (!parsed.ok) {
    return {
      kind: 'refund',
      action: { kind: 'refund-refused', message: parsed.message, ambiguous: false },
      // The key comes from the SERVER, never from the submitted form. This
      // submission has not reached commerce, but an earlier unresolved refund
      // may already have moved money. Offer its retry rather than a fresh form.
      // Browser-supplied provenance cannot identify that key.
      outstanding: tracker.find(staff.organizerId, form.submittedOrderId.trim()) ?? null,
      clearTerms: false,
    };
  }

  const outstandingBeforeDispatch = tracker.find(staff.organizerId, parsed.value.orderId);
  if (outstandingBeforeDispatch && outstandingBeforeDispatch.idempotencyKey !== parsed.value.idempotencyKey) {
    return {
      kind: 'refund',
      action: {
        kind: 'refund-refused',
        message: 'This order already has an unresolved refund. Retry the saved request below.',
        ambiguous: true,
      },
      outstanding: outstandingBeforeDispatch,
      clearTerms: false,
    };
  }

  // Claim the order before yielding to Commerce. A matching retry uses the stored
  // terms, not browser fields that could change Commerce's idempotency fingerprint.
  const request = outstandingBeforeDispatch ?? parsed.value;
  tracker.note(staff.organizerId, request);
  const outcome = await dispatch({
    orderId: request.orderId,
    quantity: request.quantity,
    reason: request.reason,
    idempotencyKey: request.idempotencyKey,
    // From the session, never the form (COS-5). The assertion names the
    // organizer to commerce (TKT-287); the body no longer carries one.
    actor: staff.staffId,
    assertion: staff.organizerAssertion,
  });

  // Provenance comes from the SERVER, never the browser. An earlier version read a
  // hidden `retry_of` field, which is not evidence of anything: a forged or stale
  // value could name a key other than the one that actually became ambiguous,
  // discarding the only replay-safe key there was (ai-review pass 4).
  const unsettled = unresolvedRefund(outcome, request, outstandingBeforeDispatch?.idempotencyKey ?? null);
  if (unsettled) {
    tracker.note(staff.organizerId, unsettled);
  } else {
    // A long request can outlive the tracker's TTL. If another request has
    // claimed the order since, this response must not clear that newer key.
    tracker.clear(staff.organizerId, request.orderId, request.idempotencyKey);
  }
  // Return the request the tracker kept, not this call's candidate. After an expiry,
  // a newer key can hold the order, and `note` keeps that first claim.
  const outstanding = tracker.find(staff.organizerId, request.orderId) ?? null;

  if (outcome.ok) {
    return {
      kind: 'refund',
      action: { kind: 'refunded', refund: outcome.value },
      outstanding,
      // Clear the prefill. Re-rendering the previous quantity and reason into a
      // freshly keyed form leaves a second refund one click away, on an order that
      // stays `completed` with quantity still refundable (ai-review pass 3).
      clearTerms: true,
    };
  }
  return {
    kind: 'refund',
    action: { kind: 'refund-refused', message: outcome.message, ambiguous: outcome.kind === 'ambiguous' },
    outstanding,
    status: outcome.kind === 'not-found' ? 404 : 200,
    // The fresh form after an abandonment must be BLANK (TKT-525 S2): a new refund
    // is a deliberate decision, not the old terms resent.
    clearTerms: outcome.kind === 'abandoned',
  };
}

/**
 * Apply one resend form.
 *
 * A parse refusal sends nothing and returns no outstanding request. The page does
 * not use this result's outstanding request for its form: it reads the tracker after
 * its last upstream wait, so a refusal that names a valid order still offers the
 * saved key.
 */
export async function handleResend(
  form: ReturnType<typeof parseRedelivery>,
  staff: Pick<StaffPrincipal, 'organizerId'>,
  tracker: UnresolvedRedeliveryTracker,
  dispatch: typeof redeliverOrderTickets,
): Promise<ResendActionResult> {
  if (!form.ok) {
    return {
      kind: 'resend',
      action: { kind: 'redelivery-refused', message: form.message, ambiguous: false },
      outstanding: null,
      clearTerms: false,
    };
  }

  const request = form.value;
  const outcome = await dispatch({
    orderId: request.orderId,
    // From the session, never the form. A browser that could name the
    // organizer could resend another tenant's order.
    organizerId: staff.organizerId,
    idempotencyKey: request.idempotencyKey,
  });
  // Provenance comes from the SERVER, never the browser: the key that may have
  // partially executed is the one this process sent, and a form field claiming to
  // name it is not evidence of anything.
  const outstandingResend = tracker.find(staff.organizerId, request.orderId);
  // Clear ONLY when this response settled the key that was outstanding. A stale
  // tab or a back-button submit carries an older key, and clearing on its outcome
  // would discard the entry for a request access has NOT settled — stranding the
  // partially-executed one and letting the next render mint a fresh key
  // (ai-review pass 2). Nothing outstanding at all is the ordinary case and
  // clears nothing. The order lookup folds UUID case; the key compares byte for
  // byte, because it is opaque (TKT-615).
  const settledTheOutstandingKey =
    outstandingResend === undefined || outstandingResend.idempotencyKey === request.idempotencyKey;

  if (outcome.ok) {
    // Access answered about THIS key — a fresh send or a resumed replay both mean
    // nothing is left hanging for it.
    if (settledTheOutstandingKey) tracker.clear(staff.organizerId, request.orderId);
    return {
      kind: 'resend',
      action: { kind: 'redelivered', redelivery: outcome.value },
      outstanding: tracker.find(staff.organizerId, request.orderId) ?? null,
      clearTerms: false,
    };
  }

  if (outcome.kind === 'ambiguous') {
    // Keep the FIRST unsettled key, not this attempt's: only the original can
    // resume the work access may have half-done.
    tracker.note(staff.organizerId, outstandingResend ?? request);
  } else if (settledTheOutstandingKey) {
    // A decided refusal means access did nothing under THIS key in this call,
    // and after a no-eligible refusal nothing is left to resume under it. Only
    // that clears it — a refusal of some other key says nothing about the one
    // still outstanding. The next form then gets a fresh key, which can claim
    // tickets that are still valid, subject to the per-order bound.
    tracker.clear(staff.organizerId, request.orderId);
  }
  return {
    kind: 'resend',
    action: {
      kind: 'redelivery-refused',
      message: outcome.message,
      // Only an ambiguous result may have sent mail in this call. A decided
      // refusal — not-found, not-yet, too-many, refused — sent nothing in this
      // call, and telling the operator "this may have gone out" about one of
      // those would stop them retrying something they should retry. Access's
      // "no eligible tickets" 409 (TKT-526) is such a refusal: the refused call
      // sent nothing, and no eligible attempt remains under this key. An earlier
      // call under the same key may have sent mail, and a new key can still
      // claim eligible tickets.
      ambiguous: outcome.kind === 'ambiguous',
    },
    outstanding: tracker.find(staff.organizerId, request.orderId) ?? null,
    status: outcome.kind === 'not-found' ? 404 : 200,
    clearTerms: false,
  };
}
