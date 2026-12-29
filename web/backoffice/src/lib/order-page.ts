// The order console page without its HTML (TKT-193, TKT-616): one request in, one view out.
//
// The order of the steps is the design. The action runs first and owns its status. Then the
// page reads the order, then the refunds of a saved retry, and only after the last wait does
// `resolveOrderForms` choose the forms. The page renders what this returns and decides nothing.
//
// The upstream calls and the two trackers are parameters, so a test needs no module mock.
import { randomUUID } from 'node:crypto';

import { redeliverOrderTickets } from './access';
import { readSettledRefunds, refundOrder, type RefundSettlement } from './commerce';
import {
  handleRefund,
  handleResend,
  resolveOrderForms,
  type OrderActionResult,
  type OrderForms,
  type OrderPageAction,
} from './order-actions';
import {
  loadOrderConsole,
  parseLookup,
  parseRedelivery,
  parseRefund,
  type ConsoleView,
  type Lookup,
  type RefundInput,
} from './order-console';
import type { StaffPrincipal } from './session';
import { unresolvedRedeliveries } from './unresolved-redeliveries';
import { unresolvedRefunds } from './unresolved-refunds';

export type OrderPage = OrderForms & {
  status: number;
  /** The identifiers as typed, for the lookup form. */
  submitted: { order_id: string; ticket_ref: string };
  lookedUp: Lookup;
  view: ConsoleView | null;
};

const production = {
  refundOrder,
  redeliverOrderTickets,
  loadOrderConsole,
  readSettledRefunds,
  refunds: unresolvedRefunds,
  resends: unresolvedRedeliveries,
  mintKey: randomUUID as () => string,
};
export type OrderPageDeps = typeof production;

export async function orderPage(
  request: Request,
  staff: Pick<StaffPrincipal, 'organizerId' | 'staffId' | 'organizerAssertion'>,
  deps: OrderPageDeps = production,
): Promise<OrderPage> {
  let action: OrderPageAction = { kind: 'none' };
  let view: ConsoleView | null = null;
  let lookedUp: Lookup = {};
  // Echoed back so the agent can correct what they typed. Only a refund POST carries
  // refund terms, and the resolver decides whether a fresh form may reuse them.
  let submitted = { order_id: '', ticket_ref: '', quantity: '', reason: '' };
  let clearTerms = false;
  let status = 200;
  // The order whose saved refund this page recovers, the saved refund the page found after
  // its lookup (D49), and the keys commerce's staff read reported abandoned or completed for it.
  let refundOrderId: string | undefined;
  let observedRefund: RefundInput | null = null;
  let settledRefunds: ReadonlyMap<string, RefundSettlement> = new Map();

  if (request.method === 'POST') {
    const form = await request.formData();
    const field = (name: string) => String(form.get(name) ?? '');
    const refunding = field('_action') === 'refund';
    const resending = field('_action') === 'resend';
    submitted = {
      order_id: field('order_id'),
      ticket_ref: field('ticket_ref'),
      // Only the refund form carries these. Echoing them off a lookup would let a
      // hand-made lookup POST prefill the refund form it renders.
      quantity: refunding ? field('quantity') : '',
      reason: refunding ? field('reason') : '',
    };

    // 1. Apply the action, if there is one. Its outcome, its HTTP status and its
    //    term-clearing decision belong to the action alone; the lookup below must
    //    overwrite none of them.
    const result: OrderActionResult | null = refunding
      ? await handleRefund(
          { parsed: parseRefund(field), submittedOrderId: submitted.order_id },
          staff,
          deps.refunds,
          deps.refundOrder,
        )
      : resending
        ? await handleResend(parseRedelivery(field), staff, deps.resends, deps.redeliverOrderTickets)
        : null;
    if (result) {
      action = result.action;
      if (result.status !== undefined) status = result.status;
      if (result.kind === 'refund') {
        clearTerms = result.clearTerms;
        // A joined submission sent nothing. The request it shows, and the terms a
        // correction form keeps, are the owner's (TKT-616).
        if (result.action.joined && result.action.request) {
          submitted.quantity = String(result.action.request.quantity);
          submitted.reason = result.action.request.reason;
        }
      }
    }

    // 2. Load the view, so the page shows what it is talking about either way. Only a
    //    plain lookup takes its status from the view or reports a lookup refusal.
    const lookup = parseLookup(submitted.order_id, submitted.ticket_ref);
    if (lookup.ok) {
      lookedUp = lookup.value;
      view = await deps.loadOrderConsole(lookup.value);
      if (!result) status = view.status;
    } else if (!result) {
      action = { kind: 'lookup-refused', message: lookup.message };
    }

    // 3. The saved refund, checked after the lookup on every path. A refund POST whose
    //    combined lookup fails still recovers its order from the order field alone:
    //    it is the one path that offered its saved retry without a lookup. Plain
    //    lookups and resend POSTs keep the lookup's answer (A6).
    //    When a saved refund exists, ask commerce's staff read, scoped by this
    //    session's organizer, which refund keys completed or were abandoned
    //    (TKT-525, ADR-087). The retry is keyed by organizer and order and keeps the original
    //    key, quantity and reason, but the actor is the submitting staff member's, so
    //    another staff member's retry is a generic 409, also when the refund completed and
    //    its answer was lost. The read can settle it; the write cannot.
    refundOrderId = lookedUp.orderId;
    if (!refundOrderId && refunding) {
      const orderOnly = parseLookup(submitted.order_id, '');
      if (orderOnly.ok) refundOrderId = orderOnly.value.orderId;
    }
    observedRefund = refundOrderId ? (deps.refunds.find(staff.organizerId, refundOrderId) ?? null) : null;
    // An invalid refund POST read the saved refund before the lookup, from the same
    // order field. When the read above finds nothing, that earlier observation stays open:
    // the entry's expiry or eviction during the lookup is not evidence that it settled
    // (D49, R7-1). When the read above finds a refund, it is the observation, as on every
    // other path: replacing it would drop a request saved during the lookup (V7-1).
    if (!observedRefund && result?.kind === 'refund' && result.observedRefund) observedRefund = result.observedRefund;
    if (refundOrderId && observedRefund) {
      settledRefunds = await deps.readSettledRefunds({
        orderId: refundOrderId,
        organizerId: staff.organizerId,
        assertion: staff.organizerAssertion,
      });
    }
  }

  // 4. Every form and every retry instruction, from both trackers and the active refund
  //    claim as they are after the last upstream wait. Nothing below waits or reads a
  //    tracker again.
  const resolved: OrderForms = resolveOrderForms({
    organizerId: staff.organizerId,
    action,
    view,
    lookupOrderId: lookedUp.orderId,
    refundOrderId,
    clearTerms,
    submittedTerms: { quantity: submitted.quantity, reason: submitted.reason },
    observedRefund,
    settledRefunds,
    refunds: deps.refunds,
    resends: deps.resends,
    mintKey: deps.mintKey,
  });
  return { status, submitted, lookedUp, view, ...resolved };
}
