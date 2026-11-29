// The order console's two write actions (TKT-616): refund and resend, and the one
// step that decides what the page renders after them.
//
// Each handler owns its dispatch and its tracker policy. It returns the action to
// show, with the exact key that action describes, and an optional HTTP status. The
// refund handler also decides whether its submitted terms may prefill a fresh form.
// A handler returns no form and no outstanding request: the page waits for the
// lookup and, when it needs one, a staff detail read after the handler. A request
// read before those waits can be stale.
//
// `resolveOrderForms` runs after the page's last upstream wait. It reads both
// trackers once, retires a saved refund only when commerce named its exact key as
// abandoned, and chooses every form and every instruction about retrying. It does
// not wait, so no other response can change a tracker between its reads and the
// page it describes.
//
// The trackers and clients are parameters, so a test can give each handler an isolated
// tracker and a held client response. The page passes the process singletons and the
// real clients.
import type { Redelivery, redeliverOrderTickets } from './access';
import type { Refund, refundOrder } from './commerce';
import {
  unresolvedRefund,
  type ConsoleView,
  type parseRedelivery,
  type parseRefund,
  type RefundInput,
} from './order-console';
import type { StaffPrincipal } from './session';
import type { UnresolvedRedeliveryTracker } from './unresolved-redeliveries';
import type { UnresolvedRefundTracker } from './unresolved-refunds';

/**
 * Why a refund was refused, so the page selects its copy without reading the message.
 *
 * - `invalid`: the form failed validation. Nothing was sent.
 * - `blocked`: another key holds the order. Nothing was sent.
 * - `ambiguous`: commerce may have applied the request.
 * - `abandoned`: commerce answered `refund_abandoned` for this key.
 * - `refused`: any other decided refusal, `not-found` included.
 */
export type RefundRefusalReason = 'invalid' | 'blocked' | 'ambiguous' | 'abandoned' | 'refused';

export type RefundAction =
  | { kind: 'refunded'; refund: Refund; subjectKey: string }
  | {
      kind: 'refund-refused';
      reason: RefundRefusalReason;
      message: string;
      /**
       * The key this refusal is about: the dispatched key, the saved key that blocked
       * the submission, or null when the form failed validation.
       */
      subjectKey: string | null;
    };

export type RefundActionResult = {
  kind: 'refund';
  action: RefundAction;
  /** Set only when Commerce answered with a refusal. */
  status?: 200 | 404;
  /**
   * True when a fresh refund form must not reuse the submitted terms: this request
   * saw a saved refund, or the refund succeeded, was ambiguous or was abandoned.
   */
  clearTerms: boolean;
};

export type ResendAction =
  | { kind: 'redelivered'; redelivery: Redelivery; subjectKey: string }
  | {
      kind: 'redelivery-refused';
      message: string;
      ambiguous: boolean;
      /** The dispatched key, or null when the form failed validation. */
      subjectKey: string | null;
    };

export type ResendActionResult = {
  kind: 'resend';
  action: ResendAction;
  /** Set only when Access answered with a refusal. */
  status?: 200 | 404;
};

export type OrderActionResult = RefundActionResult | ResendActionResult;

/** The refusal shown when another key holds the order. Nothing was sent. */
export const BLOCKED_REFUND_MESSAGE =
  'This order already has an unresolved refund, so this submission was blocked and did not reach Commerce.';

/**
 * Apply one refund form.
 *
 * Everything before the call to Commerce runs in ONE synchronous turn: the lookup,
 * the different-key refusal and the claim. Two forms rendered before either response
 * arrives can carry different keys, and only the first one may leave this process. An
 * `await` before `tracker.note` would let the second form pass the lookup too.
 *
 * `submittedOrderId` is the raw form field. A form that fails validation can still
 * name an order with a saved refund. That makes the fresh form start blank; the page
 * renders the saved retry itself, after its last wait.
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
      action: { kind: 'refund-refused', reason: 'invalid', message: parsed.message, subjectKey: null },
      // The tracker is the SERVER's record, never the submitted form. This submission
      // has not reached commerce, but an earlier unresolved refund may already have
      // moved money. A fresh form must not then carry these terms one click away.
      clearTerms: tracker.find(staff.organizerId, form.submittedOrderId.trim()) !== undefined,
    };
  }

  const saved = tracker.find(staff.organizerId, parsed.value.orderId);
  if (saved && saved.idempotencyKey !== parsed.value.idempotencyKey) {
    return {
      kind: 'refund',
      action: {
        kind: 'refund-refused',
        reason: 'blocked',
        message: BLOCKED_REFUND_MESSAGE,
        subjectKey: saved.idempotencyKey,
      },
      clearTerms: true,
    };
  }

  // Claim the order before yielding to Commerce. A matching retry uses the stored
  // terms, not browser fields that could change Commerce's idempotency fingerprint.
  const request = saved ?? parsed.value;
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
  const unsettled = unresolvedRefund(outcome, request, saved?.idempotencyKey ?? null);
  if (unsettled) {
    // `note` keeps the first claim. After an expiry, a newer key can hold the order.
    tracker.note(staff.organizerId, unsettled);
  } else {
    // A long request can outlive the tracker's TTL. If another request has
    // claimed the order since, this response must not clear that newer key.
    tracker.clear(staff.organizerId, request.orderId, request.idempotencyKey);
  }

  if (outcome.ok) {
    return {
      kind: 'refund',
      action: { kind: 'refunded', refund: outcome.value, subjectKey: request.idempotencyKey },
      // Clear the prefill. Re-rendering the previous quantity and reason into a
      // freshly keyed form leaves a second refund one click away, on an order that
      // stays `completed` with quantity still refundable (ai-review pass 3).
      clearTerms: true,
    };
  }
  const reason: RefundRefusalReason =
    outcome.kind === 'ambiguous' ? 'ambiguous' : outcome.kind === 'abandoned' ? 'abandoned' : 'refused';
  return {
    kind: 'refund',
    action: { kind: 'refund-refused', reason, message: outcome.message, subjectKey: request.idempotencyKey },
    status: outcome.kind === 'not-found' ? 404 : 200,
    // A retry of a saved refund, an ambiguous answer and an abandonment all leave a
    // refund that may have moved money or that staff decided not to repeat. The fresh
    // form after an abandonment must be BLANK (TKT-525 S2). Only a decided refusal of
    // a first attempt keeps the terms, so staff can correct them.
    clearTerms: saved !== undefined || outcome.kind === 'ambiguous' || outcome.kind === 'abandoned',
  };
}

/**
 * Apply one resend form.
 *
 * A parse refusal sends nothing. The page chooses the resend form from its tracker
 * after its last upstream wait, so a refusal that names a valid order still offers
 * the saved key.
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
      action: { kind: 'redelivery-refused', message: form.message, ambiguous: false, subjectKey: null },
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
  // name it is not evidence of anything. This read also expires a stale entry
  // before `note` below, which keeps the first entry it finds.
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
      action: { kind: 'redelivered', redelivery: outcome.value, subjectKey: request.idempotencyKey },
    };
  }

  if (outcome.kind === 'ambiguous') {
    // `note` keeps the FIRST unsettled key, not this attempt's: only the original
    // can resume the work access may have half-done.
    tracker.note(staff.organizerId, request);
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
      subjectKey: request.idempotencyKey,
    },
    status: outcome.kind === 'not-found' ? 404 : 200,
  };
}

/**
 * What this request DID, and therefore what the page may say about it.
 *
 * One value rather than flags: every combination flags could express that is not
 * one of these is a state the page has no copy for.
 */
export type OrderPageAction =
  | { kind: 'none' }
  | { kind: 'lookup-refused'; message: string }
  | OrderActionResult['action'];

/** A new refund: a freshly minted key, and terms only when the page may prefill them. */
export type FreshRefundForm = { idempotencyKey: string; quantity: string; reason: string };

/** The resend form: the saved key when one is outstanding (`resuming`), else a fresh one. */
export type ResendForm = { idempotencyKey: string; resuming: boolean };

/** Which retry instructions the page may give. Each one names a rendered form. */
export type OrderGuidance = {
  /** The ambiguous action's key is on a rendered retry form, so resubmitting replays it. */
  replay: boolean;
  /** The blocked refund's saved key is on the rendered retry form. */
  retrySavedRefund: boolean;
  /** The ambiguous action's key is on no rendered form. Reconcile before acting again. */
  reconcile: boolean;
  /** After the coded abandonment: a fresh form exists, so staff may submit a new refund. */
  newRefundAfterAbandonment: boolean;
  /** After the retirement: a fresh form exists and no other refund outcome is unknown. */
  newRefundAfterRetirement: boolean;
};

export type OrderForms = {
  /** The action to show. A refusal of the retired key gives way to the retirement notice. */
  action: OrderPageAction;
  /** The saved refund this response retired, with its terms for the notice, or null. */
  retiredRefund: RefundInput | null;
  /** The saved refund to retry, with its saved order, key and terms, or null. */
  refundRetry: RefundInput | null;
  refundForm: FreshRefundForm | null;
  resendForm: ResendForm | null;
  guidance: OrderGuidance;
};

/**
 * Decide what the order page renders, after its last upstream wait (TKT-616).
 *
 * Synchronous on purpose. It reads each tracker once, so no other response can
 * change a tracker between this decision and the page that shows it.
 *
 * 1. Retirement. The saved refund tracked NOW is retired only when commerce's staff
 *    detail named its exact key as abandoned and this call's `clear` removed it. Only
 *    that response shows the notice, and only a refund refusal about that exact key
 *    gives way to it.
 * 2. Refund form. A saved refund is always the one retry, with its saved terms, even
 *    when the public lookup failed. Otherwise a completed order gets a fresh form.
 *    Its terms are blank when the handler said so or when this page saw a saved
 *    refund at any point, including one that disappeared during the waits.
 * 3. Resend form. A completed order gets one, with the saved key when there is one.
 *    A saved refund does not prevent a resend.
 * 4. Guidance. A replay promise needs a rendered retry form that carries the action's
 *    exact key. A tracked key alone is not enough.
 */
export function resolveOrderForms(input: {
  organizerId: string;
  action: OrderPageAction;
  view: ConsoleView | null;
  /** The order the combined lookup named. Only this order gets a resend form. */
  lookupOrderId: string | undefined;
  /** The order whose saved refund the page recovers. */
  refundOrderId: string | undefined;
  /** The refund handler's decision. False on every other path. */
  clearTerms: boolean;
  /** The refund terms this request submitted. Empty on every path but a refund POST. */
  submittedTerms: { quantity: string; reason: string };
  /** The page found a saved refund for `refundOrderId` after its lookup. */
  sawSavedRefund: boolean;
  /** The keys commerce's staff detail reported abandoned for `refundOrderId`. */
  abandonedRefundKeys: ReadonlySet<string>;
  refunds: UnresolvedRefundTracker;
  resends: UnresolvedRedeliveryTracker;
  mintKey: () => string;
}): OrderForms {
  const { organizerId, refundOrderId, lookupOrderId } = input;
  let action = input.action;

  // 1. Retirement, of the key tracked now, not of one seen before a wait.
  let refundRetry = refundOrderId ? (input.refunds.find(organizerId, refundOrderId) ?? null) : null;
  let retiredRefund: RefundInput | null = null;
  if (
    refundRetry &&
    input.abandonedRefundKeys.has(refundRetry.idempotencyKey) &&
    input.refunds.clear(organizerId, refundRetry.orderId, refundRetry.idempotencyKey)
  ) {
    retiredRefund = refundRetry;
    refundRetry = null;
    // The refusal of the retired key says nothing more than the notice. A refusal
    // about another key, a parse refusal and every resend result stay.
    if (action.kind === 'refund-refused' && action.subjectKey === retiredRefund.idempotencyKey) {
      action = { kind: 'none' };
    }
  }

  const completed = input.view?.order?.ok === true && input.view.order.value.status === 'completed';

  // 2. The refund form. The key is minted HERE, per rendered form: two concurrent
  //    submits of one form carry the same key and commerce replays the second.
  const blankTerms = input.clearTerms || input.sawSavedRefund || retiredRefund !== null;
  const refundForm: FreshRefundForm | null =
    refundRetry === null && completed
      ? {
          idempotencyKey: input.mintKey(),
          quantity: blankTerms ? '' : input.submittedTerms.quantity,
          reason: blankTerms ? '' : input.submittedTerms.reason,
        }
      : null;

  // 3. The resend form. An outstanding key is REUSED, not replaced: access resumes a
  //    repeat of the same key, while a fresh key sends every ticket again and uses
  //    another slot of the per-order bound (ai-review F1). A saved refund does not
  //    block it: a resend cannot move money, and blocking it would withhold the
  //    recovery action during the incident where staff most need it.
  let resendForm: ResendForm | null = null;
  if (completed) {
    const savedResend = lookupOrderId ? input.resends.find(organizerId, lookupOrderId) : undefined;
    resendForm = savedResend
      ? { idempotencyKey: savedResend.idempotencyKey, resuming: true }
      : { idempotencyKey: input.mintKey(), resuming: false };
  }

  // 4. Guidance. Matching a tracked key is not enough: the form must be rendered.
  const guidance: OrderGuidance = {
    replay: false,
    retrySavedRefund: false,
    reconcile: false,
    newRefundAfterAbandonment: false,
    newRefundAfterRetirement: false,
  };
  const unknownRefund = action.kind === 'refund-refused' && action.reason === 'ambiguous';
  if (action.kind === 'refund-refused') {
    const onRetryForm = refundRetry !== null && refundRetry.idempotencyKey === action.subjectKey;
    if (action.reason === 'ambiguous') {
      guidance.replay = onRetryForm;
      guidance.reconcile = !onRetryForm;
    } else if (action.reason === 'blocked') {
      guidance.retrySavedRefund = onRetryForm;
    } else if (action.reason === 'abandoned') {
      guidance.newRefundAfterAbandonment = refundForm !== null;
    }
  } else if (action.kind === 'redelivery-refused' && action.ambiguous) {
    const onResendForm = resendForm !== null && resendForm.resuming && resendForm.idempotencyKey === action.subjectKey;
    guidance.replay = onResendForm;
    guidance.reconcile = !onResendForm;
  }
  // A refusal of the retired key was reset above, so an unknown refund outcome that
  // survives is about another key.
  guidance.newRefundAfterRetirement = retiredRefund !== null && refundForm !== null && !unknownRefund;

  return { action, retiredRefund, refundRetry, refundForm, resendForm, guidance };
}
