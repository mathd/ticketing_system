// The order console's two write actions (TKT-616): refund and resend, and the one
// step that decides what the page renders after them.
//
// Each handler owns its dispatch and its tracker policy. It returns the action to
// show, with the request that action describes, and an optional HTTP status. The
// refund handler also decides whether its submitted terms may prefill a fresh form.
// A handler returns no form and no outstanding request: the page waits for the
// lookup and, when it needs one, a staff detail read after the handler. A request
// read before those waits can be stale.
//
// A refund has one more control: the active claim (ADR-042, TKT-616). While one
// request sends a refund for an order, it holds that order's claim. A submission with
// the same key joins it: it sends nothing, waits for the owner and shows the owner's
// result and terms. A submission with another key is refused before it reaches
// Commerce. The claim is separate from the saved retry (see unresolved-refunds.ts).
//
// `resolveOrderForms` runs after the page's last upstream wait. It reads both
// trackers once, retires a saved refund only when commerce named its exact key as
// abandoned or completed, and chooses every form and every instruction about retrying. It does
// not wait, so no other response can change a tracker between its reads and the
// page it describes.
//
// The trackers and clients are parameters, so a test can give each handler an isolated
// tracker and a held client response. The page passes the process singletons and the
// real clients.
import type { Redelivery, redeliverOrderTickets } from './access';
import type { Refund, RefundOutcome, RefundSettlement, refundOrder } from './commerce';
import {
  unresolvedRefund,
  type ConsoleView,
  type parseRedelivery,
  type parseRefund,
  type RefundInput,
} from './order-console';
import type { StaffPrincipal } from './session';
import type { UnresolvedRedeliveryTracker } from './unresolved-redeliveries';
import type { ActiveRefund, UnresolvedRefundTracker } from './unresolved-refunds';

/**
 * Why a refund was refused, so the page selects its copy without reading the message.
 *
 * - `invalid`: the form failed validation. Nothing was sent.
 * - `blocked`: a saved retry with another key holds the order. Nothing was sent.
 * - `claim-blocked`: another key was being sent for the order. Nothing was sent, and
 *   this response cannot report the outcome of that request.
 * - `ambiguous`: commerce may have applied the request.
 * - `abandoned`: commerce answered `refund_abandoned` for this key.
 * - `refused`: any other decided refusal, `not-found` included.
 * - `failed`: this submission joined a request whose dispatch threw. Only a joined
 *   action has this reason.
 */
export type RefundRefusalReason =
  | 'invalid'
  | 'blocked'
  | 'claim-blocked'
  | 'ambiguous'
  | 'abandoned'
  | 'refused'
  | 'failed';

export type RefundAction =
  | {
      kind: 'refunded';
      refund: Refund;
      /** The request that was sent: its key and effective terms. */
      request: RefundInput;
      /** This submission waited for another submission of the same key and sent nothing. */
      joined: boolean;
    }
  | {
      kind: 'refund-refused';
      reason: RefundRefusalReason;
      message: string;
      /**
       * The request this refusal is about, with its exact key and its terms: the request
       * that was sent (for a joined action, the owner's), or the request that blocked
       * this submission. Null when the form failed validation.
       */
      request: RefundInput | null;
      /** This submission waited for another submission of the same key and sent nothing. */
      joined: boolean;
      /**
       * The answer left this key unresolved: an ambiguous answer, or a decided refusal
       * of a saved retry. Commerce may have moved money under it.
       */
      unresolved: boolean;
      /**
       * What Commerce's staff detail said about this key while the request was in flight.
       * When it is set, the answer did not leave the key unresolved.
       */
      settlement: RefundSettlement | null;
      /**
       * For `claim-blocked`, the claim that blocked this submission. The page compares
       * it by identity with the claim held at its final read, because a later claim can
       * hold the same key. Null for every other reason.
       */
      blockingClaim: ActiveRefund | null;
    };

export type RefundActionResult = {
  kind: 'refund';
  action: RefundAction;
  /** Set only when Commerce answered with a refusal. A joined result has the owner's. */
  status?: 200 | 404;
  /**
   * True when a fresh refund form must not reuse the submitted terms: this request
   * saw a saved refund or an active claim, or the refund succeeded, was ambiguous or
   * was abandoned.
   */
  clearTerms: boolean;
  /**
   * The saved refund that an invalid submission found for its order, before the page's
   * lookup. The page keeps it open across that lookup: its expiry or eviction during the
   * lookup is not evidence that it settled (D49, R7-1). Absent on every other path,
   * because those carry their request in the action.
   */
  observedRefund?: RefundInput;
};

/**
 * What the owner of an active claim gives every submission that joined it. It
 * always resolves: a thrown dispatch gives `failed`, never a rejection.
 */
export type RefundCompletion =
  | { kind: 'result'; result: RefundActionResult }
  | { kind: 'failed'; request: RefundInput };

export type ResendAction =
  | { kind: 'redelivered'; redelivery: Redelivery }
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

/** The refusal shown when a saved retry with another key holds the order. Nothing was sent. */
export const BLOCKED_REFUND_MESSAGE =
  'This order already has an unresolved refund, so this submission was blocked and did not reach Commerce.';

/** The refusal shown when another key was being sent for the order. Nothing was sent. */
export const CLAIM_BLOCKED_REFUND_MESSAGE =
  'Another refund request for this order was in progress when you submitted this form, so this submission was blocked and did not reach Commerce.';

/**
 * What a joined submission shows when the owner's dispatch threw. The production
 * client throws only for a missing credential, before it sends anything; it reports
 * transport and response failures as ambiguous.
 */
export const OWNER_FAILED_REFUND_MESSAGE =
  'The refund request could not be sent from this page (a configuration error). Nothing was sent to Commerce. Contact support before you try again.';

function refusal(
  reason: RefundRefusalReason,
  message: string,
  request: RefundInput | null,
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
  };
}

/**
 * Apply one refund form.
 *
 * Admission runs in ONE synchronous turn, before any `await`: the active claim, then
 * the saved retry, then the claim. Two forms rendered before either response arrives
 * can both reach this function, and only one refund per order may leave this process
 * at a time. An `await` between the `active` check and `acquire` would let both pass.
 *
 * - Another request holds the claim with the same key: join it. This submission sends
 *   nothing and returns the owner's result, marked as joined.
 * - Another request holds the claim with another key: refuse it (`claim-blocked`).
 * - No claim, and a saved retry with another key: refuse it (`blocked`).
 * - Otherwise acquire the claim and send. A matching saved retry sends its saved terms.
 *
 * The owner saves or settles the retry, then finishes the claim: it ends the claim and
 * resolves the shared completion in one call, on every exit. A thrown dispatch still
 * throws here.
 *
 * `submittedOrderId` is the raw form field. A form that fails validation can still
 * name an order with a saved refund or an active claim. That makes the fresh form
 * start blank; the page renders the saved retry itself, after its last wait.
 */
export async function handleRefund(
  form: { parsed: ReturnType<typeof parseRefund>; submittedOrderId: string },
  staff: Pick<StaffPrincipal, 'organizerId' | 'staffId' | 'organizerAssertion'>,
  tracker: UnresolvedRefundTracker,
  dispatch: typeof refundOrder,
): Promise<RefundActionResult> {
  const { parsed } = form;
  if (!parsed.ok) {
    const orderId = form.submittedOrderId.trim();
    const saved = tracker.find(staff.organizerId, orderId);
    return {
      kind: 'refund',
      action: refusal('invalid', parsed.message, null),
      // The tracker is the SERVER's record, never the submitted form. This submission
      // has not reached commerce, but an earlier unresolved refund may already have
      // moved money, or a refund may be in flight now. A fresh form must not then carry
      // these terms one click away.
      clearTerms: saved !== undefined || tracker.active(staff.organizerId, orderId) !== undefined,
      ...(saved ? { observedRefund: saved } : {}),
    };
  }

  // The claim first. While a saved retry is being replayed, a stale form with another
  // key must learn that a request is in flight, not only that a retry is saved.
  const active = tracker.active(staff.organizerId, parsed.value.orderId);
  if (active) {
    // The completion is captured in this turn. The key compares byte for byte: it is opaque.
    if (active.request.idempotencyKey === parsed.value.idempotencyKey) return joinedResult(await active.completion);
    return {
      kind: 'refund',
      action: { ...refusal('claim-blocked', CLAIM_BLOCKED_REFUND_MESSAGE, active.request), blockingClaim: active },
      clearTerms: true,
    };
  }

  const saved = tracker.find(staff.organizerId, parsed.value.orderId);
  if (saved && saved.idempotencyKey !== parsed.value.idempotencyKey) {
    return { kind: 'refund', action: refusal('blocked', BLOCKED_REFUND_MESSAGE, saved), clearTerms: true };
  }

  // A matching retry uses the stored terms, not browser fields that could change
  // Commerce's idempotency fingerprint.
  const request = saved ?? parsed.value;
  const owner = tracker.acquire(staff.organizerId, request);
  let completion: RefundCompletion = { kind: 'failed', request };
  try {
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
    const result = applyRefundOutcome(outcome, request, saved, owner.claim, staff.organizerId, tracker);
    completion = { kind: 'result', result };
    return result;
  } finally {
    // End the claim and resolve the completion after the retry is saved or settled, in
    // the same turn: no response can find the order with neither a claim nor the retry
    // it needs.
    owner.finish(completion);
  }
}

/**
 * Save or settle the retry for one answer, and describe the answer. Synchronous: it
 * runs while the owner still holds the claim, so no other request publishes for this
 * order in between.
 */
function applyRefundOutcome(
  outcome: RefundOutcome,
  request: RefundInput,
  saved: RefundInput | undefined,
  claim: ActiveRefund,
  organizerId: string,
  tracker: UnresolvedRefundTracker,
): RefundActionResult {
  // Provenance comes from the SERVER, never the browser. An earlier version read a
  // hidden `retry_of` field, which is not evidence of anything: a forged or stale
  // value could name a key other than the one that actually became ambiguous,
  // discarding the only replay-safe key there was (ai-review pass 4).
  const unsettled = unresolvedRefund(outcome, request, saved?.idempotencyKey ?? null);
  // Commerce settled this exact key while the call ran. Saving the retry again would restore
  // a key that is finished.
  const settlement = unsettled === null ? null : claim.settlement;
  if (unsettled === null || settlement !== null) {
    tracker.clear(organizerId, request.orderId, request.idempotencyKey);
  } else if (!outcome.ok && outcome.kind === 'ambiguous') {
    // This call may have moved money: a new 24-hour window from this answer, at the
    // newest eviction position.
    tracker.note(organizerId, unsettled);
  } else if (tracker.find(organizerId, request.orderId) === undefined) {
    // A decided refusal of a saved retry settles the retry, not the original. A live
    // entry keeps its timestamp and terms. If it expired or was evicted during the
    // call, save it again, with a new window.
    tracker.note(organizerId, unsettled);
  }

  if (outcome.ok) {
    return {
      kind: 'refund',
      action: { kind: 'refunded', refund: outcome.value, request, joined: false },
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
    action: {
      ...refusal(reason, outcome.message, request),
      unresolved: unsettled !== null && settlement === null,
      settlement,
    },
    status: outcome.kind === 'not-found' ? 404 : 200,
    // A retry of a saved refund, an ambiguous answer and an abandonment all leave a
    // refund that may have moved money or that staff decided not to repeat. The fresh
    // form after an abandonment must be BLANK (TKT-525 S2). Only a decided refusal of
    // a first attempt keeps the terms, so staff can correct them.
    clearTerms: saved !== undefined || outcome.kind === 'ambiguous' || outcome.kind === 'abandoned',
  };
}

/**
 * The owner's result for a submission that joined it. It keeps the owner's action,
 * key, terms, status and term decision. A thrown dispatch gives one safe alert that
 * names the owner's request and no exception detail.
 */
function joinedResult(completion: RefundCompletion): RefundActionResult {
  if (completion.kind === 'failed') {
    return {
      kind: 'refund',
      action: { ...refusal('failed', OWNER_FAILED_REFUND_MESSAGE, completion.request), joined: true },
      clearTerms: true,
    };
  }
  const { result } = completion;
  return { ...result, action: { ...result.action, joined: true } };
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
      action: { kind: 'redelivered', redelivery: outcome.value },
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
  /**
   * An ambiguous resend's key is on the resend form, so resubmitting replays it. A refund
   * never gets this promise (D51): Commerce can refuse a repeat from another staff member.
   */
  replay: boolean;
  /** The blocked refund's saved key is on the rendered retry form. */
  retrySavedRefund: boolean;
  /**
   * An ambiguous answer or a decided refusal left the action's key unresolved, and that
   * key is on the rendered retry form. A repeat under it cannot make a second refund, but
   * Commerce can refuse a repeat from another staff member, so the page does not promise
   * a replay (A4-1, D51).
   */
  retryExactKey: boolean;
  /**
   * D55. The rendered retry form has the key of the unsettled request that the action or
   * its blocker names, with other terms. It is not that request's retry: reconcile that
   * request before using the form. No exact-key guarantee for it.
   */
  retryOtherTerms: boolean;
  /**
   * The unsettled key that the action or its blocker names is on no rendered form.
   * Reconcile before acting again.
   */
  reconcile: boolean;
  /** D55. The rendered retry form has the key of `reconcileRefund`, with other terms. */
  observedRetryOtherTerms: boolean;
  /**
   * An ambiguous refund answer whose own key no exact evidence settled. Only then may
   * the page say the refund may or may not have been applied (D47).
   */
  outcomeUnknown: boolean;
  /**
   * How Commerce settled the action's own key, or the key of the saved refund that blocked
   * it (D50), when nothing else on the page says so: not the action's message, and not this
   * response's retirement notice.
   */
  actionSettlement: RefundSettlement | null;
  /** The instruction for a new refund in the action alert: a fresh form exists. */
  newRefundInAlert: RefundSettlement | null;
  /** The same in the retirement notice: a fresh form exists and no other refund outcome is unknown. */
  newRefundInNotice: RefundSettlement | null;
  /**
   * A refund for this order is being sent now: the claim held at the final read. Wait,
   * then look the order up again. False only when that claim is the one a claim refusal
   * already describes.
   */
  refundInProgress: boolean;
  /**
   * The claim that blocked this submission is still held: the same claim instance, not
   * only the same key. Wait before the lookup.
   */
  waitForActiveRefund: boolean;
};

export type OrderForms = {
  /**
   * The action to show. A refusal that left the retired request unresolved, or a coded
   * abandonment of it, gives way to the retirement notice (D57).
   */
  action: OrderPageAction;
  /** The saved refund this response retired, and how Commerce settled it, or null. */
  retiredRefund: { request: RefundInput; settlement: RefundSettlement } | null;
  /** The saved refund to retry, with its saved order, key and terms, or null. */
  refundRetry: RefundInput | null;
  /** The refund being sent for this order now, with its terms, or null. */
  activeRefund: RefundInput | null;
  /**
   * The saved refund this page found before its last wait, when no exact evidence settled
   * its key and no rendered form carries it (D49). Staff must reconcile it, so no fresh
   * form is rendered. Null when the action alert already tells staff to reconcile that same
   * request (D56).
   */
  reconcileRefund: RefundInput | null;
  refundForm: FreshRefundForm | null;
  resendForm: ResendForm | null;
  guidance: OrderGuidance;
};

/**
 * D55. One refund request: its exact key and its terms. A form or a message that has the
 * same key with other terms does not carry or cover the request. Commerce's evidence is per
 * key, so `settledRefunds` still compares the key only.
 */
function sameRequest(a: RefundInput, b: RefundInput): boolean {
  return a.idempotencyKey === b.idempotencyKey && a.quantity === b.quantity && a.reason === b.reason;
}

/**
 * Decide what the order page renders, after its last upstream wait (TKT-616).
 *
 * Synchronous on purpose. It reads each tracker once, so no other response can
 * change a tracker between this decision and the page that shows it.
 *
 * 1. Retirement. The saved refund tracked NOW is retired only when commerce's staff
 *    detail named its exact key as abandoned or completed. Only that response shows the notice.
 *    Only a refusal that this submission got from Commerce about that exact request, and
 *    that left it unresolved or was a coded abandonment, gives way to it (D57). A joined
 *    result, a blocked result and every other result stay. A
 *    confirmation of the active claim's key is recorded on the claim, which stays held.
 * 2. Refund form. A saved refund is always the one retry, with its saved terms, even
 *    when the public lookup failed. Otherwise a completed order gets a fresh form,
 *    except while a refund is being sent for it, after a claim-blocked submission,
 *    after a joined submission whose owner failed, and while the action or its blocker
 *    names a key that no exact evidence settled (D45), and while the saved refund that
 *    this page found before its staff detail read is open and on no rendered form (D49).
 *    Only a success, a coded abandonment, or an exact confirmation in Commerce's staff
 *    detail settles an action's key. Only that confirmation or a success for it settles
 *    the observed key. Expiry, eviction and the retirement of another key do not. Its
 *    terms are blank when the handler said so or when this page saw a saved refund.
 * 3. Resend form. A completed order gets one, with the saved key when there is one.
 *    A saved refund or an active claim does not prevent a resend.
 * 4. Guidance. A retry instruction needs a rendered retry form that carries the action's
 *    exact request: its key and terms (D55). A tracked key alone is not enough. A form
 *    with that key and other terms gets the instruction to reconcile first. While a refund
 *    is being sent, the instruction to wait replaces every instruction to use the saved
 *    retry form.
 *    Progress always describes the claim held now (D46).
 */
export function resolveOrderForms(input: {
  organizerId: string;
  action: OrderPageAction;
  view: ConsoleView | null;
  /** The order the combined lookup named. Only this order gets a resend form. */
  lookupOrderId: string | undefined;
  /** The order whose saved refund and active claim the page reads. */
  refundOrderId: string | undefined;
  /** The refund handler's decision. False on every other path. */
  clearTerms: boolean;
  /**
   * The refund terms this request submitted, or the owner's terms for a joined
   * refund. Empty on every path but a refund POST.
   */
  submittedTerms: { quantity: string; reason: string };
  /**
   * The saved refund the page found for `refundOrderId` after its lookup and before its
   * staff detail read, with its key and terms, or null.
   */
  observedRefund: RefundInput | null;
  /** The keys commerce's staff detail reported abandoned or completed for `refundOrderId`. */
  settledRefunds: ReadonlyMap<string, RefundSettlement>;
  refunds: UnresolvedRefundTracker;
  resends: UnresolvedRedeliveryTracker;
  mintKey: () => string;
}): OrderForms {
  const { organizerId, refundOrderId, lookupOrderId, settledRefunds } = input;
  let action = input.action;

  // 1. Retirement, of the key tracked now, not of one seen before a wait. The find and
  //    the clear run in this one turn, so the clear removes the entry it found.
  let refundRetry = refundOrderId ? (input.refunds.find(organizerId, refundOrderId) ?? null) : null;
  let retiredRefund: OrderForms['retiredRefund'] = null;
  const retrySettlement = refundRetry && settledRefunds.get(refundRetry.idempotencyKey);
  if (refundRetry && retrySettlement) {
    input.refunds.clear(organizerId, refundRetry.orderId, refundRetry.idempotencyKey);
    retiredRefund = { request: refundRetry, settlement: retrySettlement };
    refundRetry = null;
    // D57. A refusal that this submission got from Commerce, that left the retired request
    // unresolved or abandoned it under a code, says nothing more than the notice. A decided
    // refusal left nothing unresolved: its reason is its own, so it stays. A joined result
    // shows the owner's outcome, which staff on this page did not otherwise see. A blocked
    // result, a parse refusal and every result about another request or a resend stay.
    if (
      action.kind === 'refund-refused' &&
      !action.joined &&
      (action.unresolved || action.reason === 'abandoned') &&
      action.request !== null &&
      sameRequest(action.request, retiredRefund.request)
    ) {
      action = { kind: 'none' };
    }
  }
  const active = refundOrderId ? (input.refunds.active(organizerId, refundOrderId) ?? null) : null;
  const activeSettlement = active && settledRefunds.get(active.request.idempotencyKey);
  if (active && activeSettlement) {
    input.refunds.confirmSettled(organizerId, active.request.orderId, active.request.idempotencyKey, activeSettlement);
  }

  const completed = input.view?.order?.ok === true && input.view.order.value.status === 'completed';
  const refusal = action.kind === 'refund-refused' ? action : null;
  const claimBlocked = refusal?.reason === 'claim-blocked';
  const ownerFailed = refusal?.reason === 'failed';
  // The exact key the refund refusal is about. A refund's key is its request's.
  const refusalKey = refusal?.request?.idempotencyKey ?? null;
  // Only an exact confirmation of the action's own key settles an unresolved answer.
  const keySettlement = refusalKey === null ? null : (settledRefunds.get(refusalKey) ?? null);
  const confirmed = refusal === null ? null : (refusal.settlement ?? (refusal.unresolved ? keySettlement : null));
  // The answer left the action's key unresolved, and no exact evidence settled it.
  const outcomeOpen = refusal !== null && refusal.unresolved && confirmed === null;
  // The saved refund that blocked this submission, unless the staff detail settled it. Its
  // expiry or eviction during the waits is not evidence.
  const blockerOpen = refusal?.reason === 'blocked' && refusalKey !== null && keySettlement === null;
  // The claim that refused this submission is still held: the same instance.
  const blockerHeld = claimBlocked && active !== null && refusal?.blockingClaim === active;
  // D49. The saved refund seen before the staff detail read stays open unless the detail
  // settles its exact key or this action is a success for it. Its expiry or
  // eviction during the read is not evidence. The final read still selects the retry form,
  // which carries the observed refund only with its key and terms (D55).
  const observed = input.observedRefund;
  const observedOpen =
    observed !== null &&
    !settledRefunds.has(observed.idempotencyKey) &&
    !(action.kind === 'refunded' && sameRequest(action.request, observed)) &&
    !(refundRetry !== null && sameRequest(refundRetry, observed));

  // 2. The refund form. The key is minted HERE, per rendered form. Two concurrent
  //    submits of one form carry the same key: the second joins the first's local
  //    dispatch and sends nothing. While the page names an unsettled key, a fresh key
  //    would be a second refund beside one that may have moved money (D45).
  const blankTerms = input.clearTerms || observed !== null;
  const refundForm: FreshRefundForm | null =
    refundRetry === null && completed && active === null && !claimBlocked && !ownerFailed && !outcomeOpen && !blockerOpen && !observedOpen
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
    retryExactKey: false,
    retryOtherTerms: false,
    reconcile: false,
    observedRetryOtherTerms: false,
    outcomeUnknown: false,
    actionSettlement: null,
    newRefundInAlert: null,
    newRefundInNotice: null,
    // The claim held now. A claim refusal describes its own blocker, so the status
    // repeats nothing only while that same claim is held. A joined response's owner
    // released its claim before the waiter resumed, so a claim held now is a later one.
    refundInProgress: active !== null && !blockerHeld,
    waitForActiveRefund: blockerHeld,
  };
  if (refusal !== null) {
    const onRetryForm = refundRetry !== null && refusal.request !== null && sameRequest(refundRetry, refusal.request);
    // D55. The retry form has this key with other terms. It stays the one retry, but it is
    // not this request's retry, so staff reconcile this request before they use it.
    const otherTerms = refundRetry !== null && !onRetryForm && refundRetry.idempotencyKey === refusalKey;
    if (outcomeOpen) {
      guidance.outcomeUnknown = refusal.reason === 'ambiguous';
      if (otherTerms) guidance.retryOtherTerms = true;
      else if (!onRetryForm) guidance.reconcile = true;
      else if (active === null) guidance.retryExactKey = true;
    } else if (refusal.reason === 'blocked') {
      if (onRetryForm) guidance.retrySavedRefund = active === null;
      else if (otherTerms) guidance.retryOtherTerms = blockerOpen;
      else guidance.reconcile = blockerOpen;
    }
    // D50. A blocker that the detail settles and that this response did not retire: the alert
    // states how it ended, because no notice does. A notice about the same key with other
    // terms does not state it for this request (D55).
    const settlement = confirmed ?? (refusal.reason === 'blocked' ? keySettlement : null);
    const retiredThisRequest = retiredRefund !== null && refusal.request !== null && sameRequest(retiredRefund.request, refusal.request);
    if (refusal.reason !== 'abandoned' && !retiredThisRequest) guidance.actionSettlement = settlement;
  } else if (action.kind === 'redelivery-refused' && action.ambiguous) {
    const onResendForm = resendForm !== null && resendForm.resuming && resendForm.idempotencyKey === action.subjectKey;
    guidance.replay = onResendForm;
    guidance.reconcile = !onResendForm;
  }
  // The instruction to submit a new refund appears once, beside a fresh form. A fresh
  // form exists only when no refund outcome on the page is still unknown. The action
  // alert takes it when it states how a refund ended; otherwise the retirement notice does.
  if (refundForm !== null) {
    guidance.newRefundInAlert = refusal?.reason === 'abandoned' ? { outcome: 'abandoned' } : guidance.actionSettlement;
    if (guidance.newRefundInAlert === null) guidance.newRefundInNotice = retiredRefund?.settlement ?? null;
  }

  // D56. The separate notice gives way only when the action alert already tells staff to
  // reconcile that same request. A claim refusal and a decided refusal name it without
  // that instruction, so they keep the notice.
  const alertReconciles =
    observed !== null &&
    refusal !== null &&
    refusal.request !== null &&
    (guidance.reconcile || guidance.retryOtherTerms) &&
    sameRequest(refusal.request, observed);
  const reconcileRefund = observedOpen && !alertReconciles ? observed : null;
  guidance.observedRetryOtherTerms =
    reconcileRefund !== null && refundRetry !== null && refundRetry.idempotencyKey === reconcileRefund.idempotencyKey;

  return {
    action,
    retiredRefund,
    refundRetry,
    activeRefund: active?.request ?? null,
    reconcileRefund,
    refundForm,
    resendForm,
    guidance,
  };
}
