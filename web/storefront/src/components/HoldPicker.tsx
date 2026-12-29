import { useCallback, useEffect, useRef, useState } from 'react';
import type { components } from '../../../api-types/commerce.gen';
import { formatMoney } from '../lib/format';
import { UI_STRINGS, fill, plural } from '../lib/locales';
import { dateTimeField, isObject, objectBody, stringArray, stringField, uuidField } from '../lib/wire-primitives';
import SeatMapPicker, { type SeatMapHandle, type SeatSelection } from './SeatMapPicker';

// slotId + seatMapId together mean "this performance is seated" (TKT-174). Their
// presence is the mode switch: absence is the GA path, byte-for-byte as before.
// SeatMapPicker owns the seat concern; this component keeps the reservation and the
// checkout, so a seated purchase and a GA one go through ONE reservation state and
// ONE checkout — the seated fork AC3 forbids never exists.
type Props = {
  organizerId: string;
  ticketTypeId: string;
  locale: 'en' | 'fr';
  slotId?: string;
  seatMapId?: string;
};
type Reservation = components['schemas']['Reservation'];
type OrderResult = components['schemas']['OrderResult'];
type OrderFailure = components['schemas']['OrderFailure'];
type ReservationRefusal =
  | { error: string; code: 'seat_taken'; seat_identities: string[] }
  | {
      error: string;
      code: 'orphaned_seats' | 'seated_pool_unsupported';
      seat_identities?: string[];
    };
type FeeEntry = NonNullable<Reservation['fee_breakdown']>[number];
type Hold = Pick<Reservation, 'hold_id' | 'expires_at' | 'server_time'>;

const CURRENCY = /^[A-Z]{3}$/;

/**
 * This storefront stores displayed money in a JavaScript number. Commerce can
 * return larger int64 totals after multiplying bounded units by quantity, so
 * this client has a narrower capability and rejects values it cannot represent
 * exactly. The service contract must still describe the producer's full range.
 */
function moneyAmount(value: unknown, name: string): number {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 0) {
    throw new TypeError(`${name} must be a non-negative safe integer this storefront can represent exactly`);
  }
  return value;
}

function currencyField(value: unknown, name: string): string {
  const result = stringField(value, name);
  if (!CURRENCY.test(result)) throw new TypeError(`${name} must be an ISO currency code`);
  return result;
}

function decodeFee(value: unknown, index: number): FeeEntry {
  const fee = objectBody(value, `fee_breakdown[${index}]`);
  const basis = fee.basis;
  if (
    basis !== 'per_ticket_fixed' &&
    basis !== 'per_order_fixed' &&
    basis !== 'percentage_bps'
  ) {
    throw new TypeError(`fee_breakdown[${index}].basis is invalid`);
  }
  const incidence = fee.incidence;
  if (incidence !== 'passed_on' && incidence !== 'absorbed') {
    throw new TypeError(`fee_breakdown[${index}].incidence is invalid`);
  }
  return {
    fee_code: stringField(fee.fee_code, `fee_breakdown[${index}].fee_code`, 64),
    basis,
    incidence,
    amount: moneyAmount(fee.amount, `fee_breakdown[${index}].amount`),
    currency: currencyField(fee.currency, `fee_breakdown[${index}].currency`),
  };
}

function decodeReservation(value: unknown, requestedSeats: readonly string[] | undefined): Reservation {
  const body = objectBody(value, 'reservation');
  const result: Reservation = {
    reservation_id: uuidField(body.reservation_id, 'reservation_id'),
    hold_id: uuidField(body.hold_id, 'hold_id'),
    buyer_id: uuidField(body.buyer_id, 'buyer_id'),
    amount: moneyAmount(body.amount, 'amount'),
    currency: currencyField(body.currency, 'currency'),
    expires_at: dateTimeField(body.expires_at, 'expires_at'),
    server_time: dateTimeField(body.server_time, 'server_time'),
  };
  if (requestedSeats === undefined) {
    if (body.seats !== undefined) throw new TypeError('a general-admission reservation must omit seats');
  } else {
    const seats = stringArray(body.seats, 'seats', 200);
    const expected = new Set(requestedSeats);
    if (
      seats.length === 0 ||
      seats.length !== expected.size ||
      seats.some((seat) => !expected.has(seat))
    ) {
      throw new TypeError('reservation seats do not match the request');
    }
    result.seats = seats;
  }
  if (body.face_value !== undefined) result.face_value = moneyAmount(body.face_value, 'face_value');
  if (body.passed_on_fees !== undefined) {
    result.passed_on_fees = moneyAmount(body.passed_on_fees, 'passed_on_fees');
  }
  if (body.fee_breakdown !== undefined) {
    if (!Array.isArray(body.fee_breakdown)) throw new TypeError('fee_breakdown must be an array');
    result.fee_breakdown = body.fee_breakdown.map(decodeFee);
  }
  return result;
}

function decodeReservationRefusal(
  value: unknown,
  requestedSeats: readonly string[],
): ReservationRefusal | null {
  if (!isObject(value) || typeof value.error !== 'string') return null;
  if (
    value.code !== 'seat_taken' &&
    value.code !== 'orphaned_seats' &&
    value.code !== 'seated_pool_unsupported'
  ) {
    return null;
  }
  let seatIdentities: string[] | undefined;
  if (value.seat_identities !== undefined) {
    try {
      seatIdentities = stringArray(value.seat_identities, 'seat_identities', 200);
    } catch {
      return null;
    }
  }
  if (value.code === 'seat_taken') {
    if (!seatIdentities?.length || seatIdentities.some((seat) => !requestedSeats.includes(seat))) {
      return null;
    }
    return { error: value.error, code: value.code, seat_identities: seatIdentities };
  }
  return {
    error: value.error,
    code: value.code,
    ...(seatIdentities ? { seat_identities: seatIdentities } : {}),
  };
}

// isSoldOutRefusal reads commerce's GA sellout (TKT-341, ADR-082): a 409 body with a
// string `error` and EXACTLY `code: "sold_out"`. Anything else, including a body that
// does not parse, is not a sellout and keeps the neutral refusal.
function isSoldOutRefusal(value: unknown): boolean {
  return isObject(value) && typeof value.error === 'string' && value.code === 'sold_out';
}

// isHoldSpentRefusal reads commerce's spent seated reserve refusal (TKT-654): a 409 body
// with a string `error` and EXACTLY `code: "hold_spent"`. Anything else, including a body
// that does not parse, keeps the reserve key and the neutral refusal.
function isHoldSpentRefusal(value: unknown): boolean {
  return isObject(value) && typeof value.error === 'string' && value.code === 'hold_spent';
}

function decodeOrderResult(value: unknown): OrderResult {
  const body = objectBody(value, 'order result');
  if (body.status !== 'completed') throw new TypeError('order result status must be completed');
  return {
    order_id: uuidField(body.order_id, 'order_id'),
    guest_order_ref: uuidField(body.guest_order_ref, 'guest_order_ref'),
    status: body.status,
  };
}

// isReleasedCheckout reads commerce's answer for a checkout it released (TKT-503,
// ADR-016 `not_attempted`): HTTP 408, an object body, `status: "timeout"` and a string
// `order_id`. `replay` and other fields are optional. Any other 408, including one whose
// body does not parse, keeps the hold and the ambiguous "being checked" message, because
// nothing here proves that the checkout ended.
function isReleasedCheckout(
  httpStatus: number,
  value: unknown,
): value is Pick<OrderFailure, 'order_id' | 'status'> {
  if (httpStatus !== 408) return false;
  if (!isObject(value)) return false;
  if (value.status !== 'timeout') return false;
  return typeof value.order_id === 'string';
}

// isInvalidPaymentTokenRefusal reads commerce's proven token refusal (TKT-651,
// ADR-069): HTTP 400, an object body, and exact `code: "invalid_payment_token"`.
// Commerce sends this code only after the Inventory release answered 200, so no
// order can complete behind the reserve key. Any other 400, or the same code on
// another status, keeps the hold and the reserve key.
function isInvalidPaymentTokenRefusal(httpStatus: number, value: unknown): boolean {
  if (httpStatus !== 400) return false;
  if (!isObject(value)) return false;
  return value.code === 'invalid_payment_token';
}

// isRefundedFailure reads commerce's answer for an order that recovery refunded after
// capture (TKT-610, ADR-016): an object body, exactly `status: "refunded"`, and a string
// `order_id`. `replay` is optional. The caller checks HTTP 402 first. Any other 402 body,
// including one that does not parse, keeps the decline copy.
function isRefundedFailure(value: unknown): boolean {
  return isObject(value) && value.status === 'refunded' && typeof value.order_id === 'string';
}

export function remainingMilliseconds(hold: Pick<Hold, 'expires_at' | 'server_time'>): number {
  return Math.max(0, Date.parse(hold.expires_at) - Date.parse(hold.server_time));
}

/**
 * reservationTerms fingerprints what a reserve call is ASKING FOR, so the idempotency
 * key can be bound to the terms rather than to the click.
 *
 * The seat list is sorted and copied: commerce compares the SET, so [B,A] and [A,B] are
 * one request, and mutating the caller's array here would reorder the buyer's selection
 * as a side effect of naming it.
 */
export function reservationTerms(seated: boolean, seats: string[], quantity: number): string {
  return seated ? `seats:${[...seats].sort().join(',')}` : `qty:${quantity}`;
}

export default function HoldPicker({ organizerId, ticketTypeId, locale, slotId, seatMapId }: Props) {
  const seated = Boolean(slotId && seatMapId);
  // Both halves matter: the identities, and whether the child can currently vouch
  // for them. Gating Reserve on seats.length alone leaves the button live over a
  // selection made before a read failed, closed or shrank (ai-review).
  const [selection, setSelection] = useState<SeatSelection>({ seats: [], claimable: false });
  const [quantity, setQuantity] = useState(1);
  const [remaining, setRemaining] = useState<number | null>(null);
  const [holdId, setHoldId] = useState<string | null>(null);
  const [status, setStatus] = useState('');
  const [busy, setBusy] = useState(false);
  // Shared synchronous request lock for reserve() and checkout(): React state `busy`
  // does not disable controls until commit, so same-task clicks overlap without it.
  const inFlight = useRef(false);
  const [reservation, setReservation] = useState<Reservation | null>(null);
  // The testbed's initial buyer name, in the page's language (TKT-365). Only the initial
  // value: once the buyer types, the field holds their data.
  const [name, setName] = useState(() => UI_STRINGS[locale].testBuyerName);
  const [email, setEmail] = useState('buyer@example.test');
  const [paymentToken, setPaymentToken] = useState('fake-ok');
  const [ticketLink, setTicketLink] = useState<string | null>(null);
  const deadline = useRef(0);
  // Set synchronously, before the first setter, when checkout ends the hold: a confirmed
  // order (TKT-513), a decline or a released checkout (TKT-503). A countdown tick queued
  // before React commits that result must not restore the countdown or show the expiry
  // message over it. The next accepted hold clears the flag, so its countdown runs. After
  // a confirmation the ticket link keeps Reserve disabled, so the flag stays set.
  const holdEnded = useRef(false);
  const map = useRef<SeatMapHandle>(null);
  // One string table. There used to be a second, inline one here, and the two had
  // colliding keys with different meanings (`tickets` was "Tickets" in one and "View my
  // tickets" in the other), so a new string landed in whichever the author happened to
  // be looking at — and the status messages never got translated at all (TKT-184).
  const t = UI_STRINGS[locale];
  // Stable identity so SeatMapPicker's effect does not re-run on every render.
  const onSelectionChange = useCallback((next: SeatSelection) => setSelection(next), []);

  // Idempotency keys are STATE, not decoration — minting a fresh uuid per attempt is the
  // same as sending none. Commerce DERIVES the reservation id from the reserve key, so a
  // retry under a new key takes out a SECOND hold; and it compares the checkout key
  // against the one stored on the order, so a retry under a new key is refused 409 and
  // the buyer can never finish paying an order they may already have been charged for.
  //
  // So the key is bound to the TERMS, not to the click: the same request replays under
  // the same key subject to the retirement rules (an expired first usable response, an
  // ordinary countdown expiry with no checkout sent for that reservation, a seated 409
  // `hold_spent` with no checkout sent for that reservation, or a 402 / qualifying
  // released 408 / coded 400 `invalid_payment_token` checkout), and changing the
  // selection mints a new one
  // (reusing it there is what commerce answers with "idempotency key reused with
  // different terms").
  const reserveKey = useRef<{
    terms: string;
    key: string;
    hasUsableResponse: boolean;
    reservationId: string;
  } | null>(null);
  const checkoutKeys = useRef(new Map<string, string>());

  function keyForTerms(terms: string) {
    if (reserveKey.current?.terms !== terms) {
      reserveKey.current = {
        terms,
        key: crypto.randomUUID(),
        hasUsableResponse: false,
        reservationId: '',
      };
    }
    return reserveKey.current;
  }

  function keyForReservation(reservationId: string): string {
    const existing = checkoutKeys.current.get(reservationId);
    if (existing !== undefined) return existing;
    const key = crypto.randomUUID();
    checkoutKeys.current.set(reservationId, key);
    return key;
  }

  useEffect(() => {
    if (holdId === null) return;
    const timer = window.setInterval(() => {
      if (holdEnded.current) return;
      const next = Math.max(0, deadline.current - performance.now());
      setRemaining(next);
      if (next === 0) {
        window.clearInterval(timer);
        setStatus(t.holdExpired);
      }
    }, 250);
    return () => window.clearInterval(timer);
  }, [holdId, t.holdExpired]);

  async function reserve() {
    if (inFlight.current) return;
    inFlight.current = true;
    try {
      setBusy(true); setStatus('');
      const requestedSeats = seated ? [...selection.seats] : undefined;
      // Exactly one of quantity or seat_identities — the contract rejects both and
      // neither, and so does the handler.
      const claim = seated
        ? { organizer_id: organizerId, ticket_type_id: ticketTypeId, seat_identities: requestedSeats }
        : { organizer_id: organizerId, ticket_type_id: ticketTypeId, quantity };
      const terms = reservationTerms(seated, selection.seats, quantity);
      const previousEntry = reserveKey.current;
      if (
        previousEntry?.terms === terms &&
        previousEntry.hasUsableResponse &&
        !checkoutKeys.current.has(previousEntry.reservationId)
      ) {
        reserveKey.current = null;
      }
      const entry = keyForTerms(terms);
      const response = await fetch('/api/commerce/reservations', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'Idempotency-Key': entry.key,
        },
        body: JSON.stringify(claim),
      });
      if (!response.ok) {
        // A 409 body is read ONCE, here, and both branches below decide on that one
        // value. A body that does not parse reads as null: it is neither a seat
        // refusal nor a sellout.
        const refusalBody: unknown = response.status === 409
          ? await response.json().catch(() => null)
          : null;
        // TKT-173 answers a contended selection by NAME. Handing those identities to
        // the map is the whole point of it going to that trouble: the buyer sees
        // exactly which seats they lost, keeps the ones they did not, and the map
        // re-renders rather than going stale under a generic error.
        if (seated && response.status === 409) {
          const refusal = decodeReservationRefusal(refusalBody, requestedSeats ?? []);
          if (refusal?.code === 'seat_taken') {
            map.current?.applyConflict(refusal.seat_identities);
            setStatus(plural(locale, t.seatsNoLongerAvailable, refusal.seat_identities.length, {
              seats: refusal.seat_identities.join(', '),
            }));
            return;
          }
          // An orphan refusal names seats that are FREE and that the buyer did not
          // request. They must NOT go through the conflict channel: marking them
          // unavailable would remove the buyer's only repair, which is to add one.
          if (refusal?.code === 'orphaned_seats' && refusal.seat_identities?.length) {
            setStatus(plural(locale, t.seatsWouldStrand, refusal.seat_identities.length, {
              seats: refusal.seat_identities.join(', '),
            }));
            return;
          }
          // TKT-654: the claim under this key is spent (elapsed, released or already
          // expired), so a replay of the key can never succeed. Retire the key only when
          // no checkout request was sent for this reservation. After an undecided
          // checkout, an order with captured money can still exist (ADR-016), so the key
          // stays (TKT-505). The island sends no request on its own: the next Reserve
          // press mints a fresh key. After a lost first response, reservationId is ''
          // and checkoutKeys holds only reservation ids, so the key is retired.
          if (isHoldSpentRefusal(refusalBody) && !checkoutKeys.current.has(entry.reservationId)) {
            reserveKey.current = null;
            setStatus(t.holdExpired);
            return;
          }
        }
        // GA only, like commerce: a seated refusal keeps the mapping above. No
        // waitlist action yet; a later story adds it behind an account check.
        if (!seated && isSoldOutRefusal(refusalBody)) {
          setStatus(t.soldOut); return;
        }
        setStatus(t.quantityUnavailable); return;
      }
      const hold = decodeReservation(await response.json(), requestedSeats);
      const duration = remainingMilliseconds(hold);
      // TKT-289 (D8) / TKT-646 (D4): when the first usable response for an unexposed
      // reserve key arrives already expired, show `Hold expired` immediately without
      // installing a hold or countdown interval, and clear the entry. The shared
      // `inFlight` lock serializes all `reserveKey` writers so `entry` stays current;
      // removing that lock requires a fresh key-ownership audit.
      if (duration === 0 && !entry.hasUsableResponse) {
        reserveKey.current = null;
        setStatus(t.holdExpired);
        return;
      }
      entry.hasUsableResponse = true;
      entry.reservationId = hold.reservation_id;
      deadline.current = performance.now() + duration;
      holdEnded.current = false;
      setRemaining(duration); setHoldId(hold.hold_id); setReservation(hold); setStatus(t.heldFor);
    } catch { setStatus(t.serviceUnavailable); }
    finally { inFlight.current = false; setBusy(false); }
  }

  async function checkout() {
    if (inFlight.current) return;
    if (!reservation) return;
    inFlight.current = true;
    try {
      setBusy(true); setStatus('');
      // Posts to the storefront's own bridge, not straight to commerce (TKT-221).
      // The session cookie is httpOnly, so this island cannot know who is signed
      // in — and must not: the proof of identity is added server-side, where the
      // browser cannot reach it. Signed out, the bridge forwards the same request
      // to the same place and the checkout is a guest checkout exactly as before.
      const response = await fetch('/checkout', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'Idempotency-Key': keyForReservation(reservation.reservation_id),
        },
        body: JSON.stringify({ reservation_id: reservation.reservation_id, name, email, payment_token: paymentToken }),
      });
      // Tolerant parse: the error bodies are JSON but a proxy failure page is not, and
      // throwing here would report a decided outcome as an unknown one.
      const body: unknown = await response.json().catch(() => undefined);
      if (response.ok) {
        const result = decodeOrderResult(body);
        // A completed order is terminal: stop the countdown and drop the hold.
        holdEnded.current = true;
        setRemaining(0); setHoldId(null); setTicketLink(`/${locale}/tickets/${result.guest_order_ref}`); setStatus(t.orderConfirmed); return;
      }
      const released =
        isReleasedCheckout(response.status, body) ||
        isInvalidPaymentTokenRefusal(response.status, body);
      if (response.status === 402 || released) {
        // Before any setter: a countdown tick that runs before React commits this
        // branch must not restore the countdown or replace the message at the deadline.
        holdEnded.current = true;
        setReservation(null); setHoldId(null); setRemaining(null);
        // Commerce has released the hold. The old key can only replay it or be refused.
        // The shared inFlight lock prevents Reserve from replacing the key during checkout.
        reserveKey.current = null;
        setStatus(released ? t.paymentNotCompleted : isRefundedFailure(body) ? t.paymentRefunded : t.paymentDeclined); return;
      }
      // 401 = the customer assertion was refused (expired, or signed with a key
      // that has since rotated). It is NOT the payment-uncertainty answer, which
      // is what this fell through to before — a lie in the frightening direction.
      //
      // But it is not proof that nothing happened either, and the first version of
      // this said "your seats are still held" as if it were (ai-review pass 2
      // [high]). Commerce verifies the assertion BEFORE it resolves an existing
      // order, so a retry of an already-successful checkout whose assertion has
      // since died gets this same 401 — with the order completed and the seats
      // long since confirmed. The copy therefore points at the tickets page rather
      // than asserting a state this code cannot know.
      if (response.status === 401) { setStatus(t.signInAgain); return; }
      // 409 is commerce holding this order under its recovery lease. It clears on its
      // own, and because the key above is stable the retry is a REPLAY rather than a
      // second attempt — so keep the reservation and say "try again" instead of
      // stranding the buyer on the ambiguous checking message (TKT-184).
      //
      // NOT covered, and named so it is not mistaken for covered: claimOrder answers
      // 409 for a second reason — `storedFingerprint != fingerprint`, the fingerprint
      // being sha256 over reservation id, name, email and payment token. A buyer who
      // edits any of those between attempts gets this same 409, and for them it does
      // NOT clear on its own, so "try again in a moment" is a promise this branch
      // cannot keep. It is still an improvement on what main said there (the same
      // ambiguous "being checked"), and the two causes are distinguishable only by
      // commerce's error string today. Telling them apart wants a machine-readable
      // code on the response rather than copy matched against prose.
      if (response.status === 409) { setStatus(t.checkoutRetryShortly); return; }
      setStatus(t.paymentChecking);
    } catch { setStatus(t.paymentChecking); }
    finally { inFlight.current = false; setBusy(false); }
  }

  const seconds = Math.ceil((remaining ?? 0) / 1000);
  const holding = remaining !== null && remaining > 0;
  return <div className="hold-picker">
    {seated
      ? <SeatMapPicker ref={map} organizerId={organizerId} slotId={slotId!} seatMapId={seatMapId!} locale={locale} onSelectionChange={onSelectionChange} disabled={busy} />
      : <label>{t.quantity} <input aria-label={t.quantity} type="number" min="1" max="50" value={quantity} disabled={busy} onChange={(e) => setQuantity(Math.max(1, Math.min(50, Number(e.target.value))))} /></label>}
    <button type="button" disabled={busy || holding || ticketLink !== null || (seated && !selection.claimable)} onClick={reserve}>{seated ? t.reserveSeats : t.reserve}</button>
    <span aria-live="polite">{status}{remaining !== null && remaining > 0 ? ` ${fill(t.holdCountdown, { n: seconds })}` : ''}</span>
    {ticketLink && <a href={ticketLink}>{t.viewMyTickets}</a>}
    {reservation && remaining !== null && remaining > 0 && <div className="checkout-form">
      <label>{t.nameLabel} <input aria-label={t.nameLabel} value={name} onChange={(e) => setName(e.target.value)} /></label>
      <label>{t.emailLabel} <input aria-label={t.emailLabel} type="email" value={email} onChange={(e) => setEmail(e.target.value)} /></label>
      {/* The option values are payment tokens and stay untranslated (TKT-365). */}
      <label>{t.fakePaymentLabel} <select aria-label={t.fakePaymentLabel} value={paymentToken} onChange={(e) => setPaymentToken(e.target.value)}><option value="fake-ok">{t.fakePaymentSuccess}</option><option value="fake-decline">{t.fakePaymentDecline}</option><option value="fake-timeout">{t.fakePaymentTimeout}</option></select></label>
      <button type="button" disabled={busy} onClick={checkout}>{t.pay} {formatMoney(reservation.amount, reservation.currency, locale)}</button>
    </div>}
  </div>;
}
