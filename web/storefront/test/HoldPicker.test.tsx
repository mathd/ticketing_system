// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import HoldPicker, { reservationTerms } from '../src/components/HoldPicker';

// TKT-184. Both commerce endpoints key off `Idempotency-Key`, and the storefront used to
// mint a fresh uuid on every attempt — which is the same as sending none.
//
// The two failures are different and both silent:
//  - reserve: commerce DERIVES the reservation id from the key, so a retry under a new
//    key takes out a SECOND hold. Nothing errors; the seats are just held twice.
//  - checkout: commerce compares the incoming key against the one stored on the order
//    and answers 409 when they differ, forever. The buyer cannot finish paying.
//
// These assert on the header the component sends, because that IS the contract — a test
// that only checked "a request was made" passes against the bug.

const ORG = '00000000-0000-0000-0000-000000000001';
const TT = '00000000-0000-0000-0000-000000000002';
const RESERVATION = '00000000-0000-0000-0000-000000000003';
const HOLD = '00000000-0000-0000-0000-000000000004';
const BUYER = '00000000-0000-0000-0000-000000000005';
const ORDER = '00000000-0000-0000-0000-000000000006';
const GUEST_ORDER_REF = '00000000-0000-0000-0000-000000000007';
const SLOT = '00000000-0000-0000-0000-000000000008';
const MAP = '00000000-0000-0000-0000-000000000009';
const VENUE = '00000000-0000-0000-0000-000000000010';
const SECTION = '00000000-0000-0000-0000-000000000011';
const ROW = '00000000-0000-0000-0000-000000000012';
const SEAT = '00000000-0000-0000-0000-000000000013';
const SECOND_SEAT = '00000000-0000-0000-0000-000000000014';
const RESERVATION_2 = '00000000-0000-0000-0000-000000000015';
const HOLD_2 = '00000000-0000-0000-0000-000000000016';
const SEAT_IDENTITY = 'Stalls/A/1';
const SECOND_SEAT_IDENTITY = 'Stalls/A/2';

function heldReservation(extra: Record<string, unknown> = {}) {
  const now = new Date('2026-08-03T12:00:00Z');
  return {
    hold_id: HOLD, reservation_id: RESERVATION, buyer_id: BUYER,
    status: 'held', amount: 2500, currency: 'EUR',
    server_time: now.toISOString(),
    expires_at: new Date(now.getTime() + 10 * 60_000).toISOString(),
    ...extra,
  };
}

function seatGeometry(seatIdentity = SEAT_IDENTITY) {
  return {
    map: {
      id: MAP,
      organizer_id: ORG,
      venue_id: VENUE,
      name: 'Stalls',
      status: 'published',
      version: 1,
      published_at: '2026-08-03T12:00:00Z',
      orphan_prevention_enabled: false,
      created_at: '2026-08-03T11:00:00Z',
    },
    sections: [{
      id: SECTION,
      name: 'Stalls',
      position: 1,
      rows: [{
        id: ROW,
        label: 'A',
        position: 1,
        seats: [
          { id: SEAT, seat_identity: seatIdentity, label: '1', position: 1 },
          { id: SECOND_SEAT, seat_identity: SECOND_SEAT_IDENTITY, label: '2', position: 2 },
        ],
      }],
    }],
  };
}

function seatOccupancy() {
  return {
    slot_id: SLOT,
    seat_map_id: MAP,
    offering_status: 'open',
    remaining_capacity: 2,
    unavailable_seat_identities: [],
  };
}

/** Every Idempotency-Key sent to a given path, in order. */
function keysFor(stub: ReturnType<typeof vi.fn>, path: string): string[] {
  return stub.mock.calls
    .filter(([url]) => String(url).includes(path))
    .map(([, init]) => new Headers((init as RequestInit).headers).get('Idempotency-Key') ?? '');
}

/** Every request method sent to a given path, in order. */
function methodsFor(stub: ReturnType<typeof vi.fn>, path: string): string[] {
  return stub.mock.calls
    .filter(([url]) => String(url).includes(path))
    .map(([, init]) => String((init as RequestInit | undefined)?.method));
}

/** Every request body sent to a given path, in order. */
function bodiesFor(stub: ReturnType<typeof vi.fn>, path: string): string[] {
  return stub.mock.calls
    .filter(([url]) => String(url).includes(path))
    .map(([, init]) => String((init as RequestInit).body));
}

function mountGA(stub: ReturnType<typeof vi.fn>) {
  vi.stubGlobal('fetch', stub);
  // No slotId/seatMapId: the GA path, so the seat map never mounts and the only thing
  // under test is the reservation/checkout pair.
  render(<HoldPicker organizerId={ORG} ticketTypeId={TT} locale="en" />);
}

function mountSeated(stub: ReturnType<typeof vi.fn>) {
  vi.stubGlobal('fetch', stub);
  render(
    <HoldPicker
      organizerId={ORG}
      ticketTypeId={TT}
      locale="en"
      slotId={SLOT}
      seatMapId={MAP}
    />,
  );
}

function seatedFetch(
  reservationBody: unknown,
  status = 200,
  seatIdentity = SEAT_IDENTITY,
): ReturnType<typeof vi.fn> {
  return vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes('/api/catalog/public/seat-maps/')) {
      return new Response(JSON.stringify(seatGeometry(seatIdentity)), { status: 200 });
    }
    if (url.includes('/seat-occupancy')) {
      return new Response(JSON.stringify(seatOccupancy()), { status: 200 });
    }
    if (url.includes('/reservations')) {
      return new Response(JSON.stringify(reservationBody), { status });
    }
    throw new Error(`unexpected fetch ${url}`);
  });
}

async function selectAndReserve(
  stub: ReturnType<typeof vi.fn>,
  selectSecondSeat = false,
): Promise<void> {
  mountSeated(stub);
  fireEvent.click(await screen.findByRole('button', { name: /Stalls, row A, seat 1, Available/ }));
  if (selectSecondSeat) {
    fireEvent.click(screen.getByRole('button', { name: /Stalls, row A, seat 2, Available/ }));
  }
  const reserve = screen.getByRole('button', { name: 'Reserve seats' });
  await waitFor(() => expect((reserve as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(reserve);
}

const reserveSeats = () => screen.getByRole('button', { name: 'Reserve seats' }) as HTMLButtonElement;

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// Direct DOM reads. While the interval clock is fake, read the DOM directly and not
// through findBy or waitFor (TKT-513).
const liveText = () => document.querySelector('span[aria-live="polite"]')?.textContent ?? null;
const checkoutForms = () => document.querySelectorAll('.checkout-form').length;

async function until(predicate: () => boolean, what: string): Promise<void> {
  for (let attempt = 0; attempt < 50; attempt += 1) {
    if (predicate()) return;
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
  }
  throw new Error(`timed out waiting for ${what}`);
}

async function advance(ms: number): Promise<void> {
  await act(async () => { await vi.advanceTimersByTimeAsync(ms); });
}

describe('reservationTerms', () => {
  it('is order-independent for seats, because commerce compares the SET', () => {
    expect(reservationTerms(true, ['B/2', 'A/1'], 1)).toBe(reservationTerms(true, ['A/1', 'B/2'], 1));
  });

  it('does not reorder the caller\'s selection as a side effect of naming it', () => {
    const seats = ['B/2', 'A/1'];
    reservationTerms(true, seats, 1);
    expect(seats).toEqual(['B/2', 'A/1']);
  });

  it('separates a GA quantity from a seat list, and distinguishes different terms', () => {
    expect(reservationTerms(false, [], 2)).not.toBe(reservationTerms(false, [], 3));
    expect(reservationTerms(false, [], 1)).not.toBe(reservationTerms(true, ['A/1'], 1));
  });
});

describe('reserve idempotency', () => {
  it('replays a failed reserve under the SAME key rather than taking a second hold', async () => {
    const stub = vi.fn(async () => { throw new TypeError('network'); });
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    await screen.findByText('Service unavailable');
    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    const [first, second] = keysFor(stub, '/reservations');
    expect(first).not.toBe('');
    expect(second).toBe(first);
  });

  it('mints a NEW key when the terms change, which commerce would otherwise refuse', async () => {
    const stub = vi.fn(async () => { throw new TypeError('network'); });
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    await screen.findByText('Service unavailable');
    await waitFor(() => {
      expect(keysFor(stub, '/reservations').length).toBe(1);
      expect((screen.getByLabelText('Quantity') as HTMLInputElement).disabled).toBe(false);
    });

    fireEvent.change(screen.getByLabelText('Quantity'), { target: { value: '3' } });
    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    const [first, second] = keysFor(stub, '/reservations');
    expect(second).not.toBe(first);
  });

  it('sends one Reserve POST and stays disabled until it settles', async () => {
    let rejectReserve: (err: Error) => void = () => {};
    const pending = new Promise<Response>((_resolve, reject) => { rejectReserve = reject; });
    const stub = vi.fn(() => pending);
    mountGA(stub);

    const reserve = screen.getByRole('button', { name: 'Reserve' }) as HTMLButtonElement;
    expect(reserve.disabled).toBe(false);

    await act(async () => {
      fireEvent.click(reserve);
      fireEvent.click(reserve);
    });

    expect(keysFor(stub, '/reservations').length).toBe(1);
    expect(reserve.disabled).toBe(true);

    await act(async () => {
      rejectReserve(new TypeError('network'));
    });
    await screen.findByText('Service unavailable');
    await waitFor(() => expect(reserve.disabled).toBe(false));
  });

  // TKT-653. The inputs that set the Reserve terms lock while the request is pending, so
  // the reply cannot install a hold for terms the buyer no longer sees. jsdom still
  // delivers a change event to a disabled input (D12), so these tests assert the disabled
  // property; reserve-request-ownership.mjs proves the refusal in real Chrome.
  it('disables Quantity while a GA Reserve is pending and installs the submitted hold', async () => {
    let resolveReserve: (response: Response) => void = () => {};
    const pending = new Promise<Response>((resolve) => { resolveReserve = resolve; });
    const stub = vi.fn(() => pending);
    mountGA(stub);

    const quantity = screen.getByLabelText('Quantity') as HTMLInputElement;
    const reserve = screen.getByRole('button', { name: 'Reserve' }) as HTMLButtonElement;
    expect(quantity.disabled).toBe(false);
    expect(quantity.value).toBe('1');

    await act(async () => {
      fireEvent.click(reserve);
    });

    expect(keysFor(stub, '/reservations').length).toBe(1);
    expect(quantity.disabled).toBe(true);

    // A live 201 leaves the hold active: the lock follows the request, not the hold (D7).
    await act(async () => {
      resolveReserve(new Response(JSON.stringify(heldReservation()), { status: 201 }));
    });
    await screen.findByRole('button', { name: 'Pay €25.00' });
    expect(quantity.disabled).toBe(false);
    expect(quantity.value).toBe('1');
  });

  it('disables non-taken seat buttons while a seated Reserve is pending and re-enables them after settlement', async () => {
    let resolveReserve: (response: Response) => void = () => {};
    const pending = new Promise<Response>((resolve) => { resolveReserve = resolve; });
    // seatedFetch answers the seat-map reads; this test holds only the reservation reply.
    const baseFetch = seatedFetch(heldReservation({ seats: [SEAT_IDENTITY] }), 201) as unknown as typeof fetch;
    const stub = vi.fn((input: RequestInfo | URL) => {
      if (String(input).includes('/reservations')) return pending;
      return baseFetch(input);
    });
    mountSeated(stub);

    const seat1 = await screen.findByRole('button', { name: /Stalls, row A, seat 1, Available/ }) as HTMLButtonElement;
    const seat2 = screen.getByRole('button', { name: /Stalls, row A, seat 2, Available/ }) as HTMLButtonElement;
    fireEvent.click(seat1);
    await waitFor(() => expect(reserveSeats().disabled).toBe(false));

    await act(async () => {
      fireEvent.click(reserveSeats());
    });

    expect(keysFor(stub, '/reservations').length).toBe(1);
    expect(seat1.disabled).toBe(true);
    expect(seat1.getAttribute('aria-pressed')).toBe('true');
    expect(seat2.disabled).toBe(true);
    expect(seat2.getAttribute('aria-pressed')).toBe('false');

    await act(async () => {
      resolveReserve(new Response(JSON.stringify(heldReservation({ seats: [SEAT_IDENTITY] })), { status: 201 }));
    });
    await screen.findByRole('button', { name: 'Pay €25.00' });
    expect(seat1.disabled).toBe(false);
    expect(seat1.getAttribute('aria-pressed')).toBe('true');
    expect(seat2.disabled).toBe(false);
  });
});

describe('commerce response decoding', () => {
  it.each([
    ['an absent identity', () => {
      const { hold_id: _holdId, ...body } = heldReservation();
      return body;
    }],
    ['a malformed identity', () => ({ ...heldReservation(), buyer_id: 'buyer-1' })],
    ['a non-integer money amount', () => ({ ...heldReservation(), amount: 12.5 })],
    ['a negative money amount', () => ({ ...heldReservation(), amount: -1 })],
    ['a malformed currency', () => ({ ...heldReservation(), currency: 'eur' })],
    ['seats on a general-admission hold', () => heldReservation({ seats: [SEAT_IDENTITY] })],
    ['an unsafe amount', () => ({ ...heldReservation(), amount: Number.MAX_SAFE_INTEGER + 1 })],
    ['an unsafe face value', () => heldReservation({ face_value: Number.MAX_SAFE_INTEGER + 1 })],
    ['an unsafe passed-on fee total', () => heldReservation({ passed_on_fees: Number.MAX_SAFE_INTEGER + 1 })],
    ['a negative face value', () => heldReservation({ face_value: -1 })],
    ['a negative passed-on fee total', () => heldReservation({ passed_on_fees: -1 })],
    ['an unsafe fee amount', () => heldReservation({
      fee_breakdown: [{
        fee_code: 'booking',
        basis: 'per_order_fixed',
        incidence: 'passed_on',
        amount: Number.MAX_SAFE_INTEGER + 1,
        currency: 'EUR',
      }],
    })],
    ['a negative fee amount', () => heldReservation({
      fee_breakdown: [{
        fee_code: 'booking',
        basis: 'per_order_fixed',
        incidence: 'passed_on',
        amount: -1,
        currency: 'EUR',
      }],
    })],
    ['an empty fee code', () => heldReservation({
      fee_breakdown: [{
        fee_code: '',
        basis: 'per_order_fixed',
        incidence: 'passed_on',
        amount: 100,
        currency: 'EUR',
      }],
    })],
    ['an overlong fee code', () => heldReservation({
      fee_breakdown: [{
        fee_code: 'F'.repeat(65),
        basis: 'per_order_fixed',
        incidence: 'passed_on',
        amount: 100,
        currency: 'EUR',
      }],
    })],
    ['an invalid expiry', () => ({ ...heldReservation(), expires_at: 'later' })],
    ['an invalid fee discriminant', () => ({
      ...heldReservation(),
      fee_breakdown: [{
        fee_code: 'booking',
        basis: 'sometimes',
        incidence: 'passed_on',
        amount: 100,
        currency: 'EUR',
      }],
    })],
  ])('does not expose checkout when a 200 reservation contains %s', async (_name, body) => {
    const stub = vi.fn(async () => new Response(JSON.stringify(body()), { status: 200 }));
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    await screen.findByText('Service unavailable');
    expect(screen.queryByRole('button', { name: /^Pay/ })).toBe(null);
  });

  it('accepts the exact JavaScript-safe money ceiling and 64-character fee-code limit', async () => {
    const amount = Number.MAX_SAFE_INTEGER;
    const body = heldReservation({
      amount,
      face_value: 0,
      passed_on_fees: amount,
      fee_breakdown: [{
        fee_code: 'F'.repeat(64),
        basis: 'per_order_fixed',
        incidence: 'passed_on',
        amount,
        currency: 'EUR',
      }],
    });
    const stub = vi.fn(async () => new Response(JSON.stringify(body), { status: 200 }));
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    expect(await screen.findByRole('button', { name: /^Pay/ })).toBeTruthy();
  });

  it.each([
    ['omits seats', heldReservation()],
    ['returns an empty seat set', heldReservation({ seats: [] })],
    ['returns a different seat', heldReservation({ seats: ['Stalls/A/2'] })],
  ])('fails a seated reservation closed when its 200 response %s', async (_name, body) => {
    await selectAndReserve(seatedFetch(body));

    await screen.findByText('Service unavailable');
    expect(screen.queryByRole('button', { name: /^Pay/ })).toBeNull();
  });

  it('accepts a seated reservation only when its returned seat set matches the request', async () => {
    await selectAndReserve(seatedFetch(heldReservation({ seats: [SEAT_IDENTITY] })));

    expect(await screen.findByRole('button', { name: /^Pay/ })).toBeTruthy();
  });

  it('accepts the same multi-seat set in commerce canonical order', async () => {
    await selectAndReserve(seatedFetch(heldReservation({
      seats: [SECOND_SEAT_IDENTITY, SEAT_IDENTITY],
    })), true);

    expect(await screen.findByRole('button', { name: /^Pay/ })).toBeTruthy();
  });

  it('rejects a nonempty strict subset of the submitted seat set', async () => {
    await selectAndReserve(seatedFetch(heldReservation({ seats: [SEAT_IDENTITY] })), true);

    await screen.findByText('Service unavailable');
    expect(screen.queryByRole('button', { name: /^Pay/ })).toBeNull();
  });

  it('accepts a 200-character seat identity on both sides of a seated reservation', async () => {
    const seatIdentity = '🎟'.repeat(200);
    await selectAndReserve(seatedFetch(
      heldReservation({ seats: [seatIdentity] }),
      200,
      seatIdentity,
    ));

    expect(await screen.findByRole('button', { name: /^Pay/ })).toBeTruthy();
  });

  it.each([
    ['omits the refused seats', undefined],
    ['returns an empty refused-seat set', []],
    ['names a seat outside the submitted selection', ['Stalls/A/2']],
    ['repeats a submitted seat', [SEAT_IDENTITY, SEAT_IDENTITY]],
  ])('does not apply a seat_taken refusal that %s', async (_name, seatIdentities) => {
    const body = {
      error: 'seat unavailable',
      code: 'seat_taken',
      ...(seatIdentities === undefined ? {} : { seat_identities: seatIdentities }),
    };
    await selectAndReserve(seatedFetch(body, 409));

    await screen.findByText('Quantity unavailable');
    expect(screen.queryByText(/No longer available/)).toBeNull();
  });

  it('applies a seat_taken refusal only to a seat in the submitted selection', async () => {
    await selectAndReserve(seatedFetch({
      error: 'seat unavailable',
      code: 'seat_taken',
      seat_identities: [SEAT_IDENTITY],
    }, 409));

    await screen.findByText(`No longer available: ${SEAT_IDENTITY}`);
  });

  it('accepts a nonempty seat_taken subset without discarding the other submitted seat', async () => {
    await selectAndReserve(seatedFetch({
      error: 'seat unavailable',
      code: 'seat_taken',
      seat_identities: [SEAT_IDENTITY],
    }, 409), true);

    await screen.findByText(`No longer available: ${SEAT_IDENTITY}`);
    expect(screen.getByRole('button', { name: /Stalls, row A, seat 2, Selected/ })).toBeTruthy();
  });

  it.each([
    ['an absent order identity', { guest_order_ref: GUEST_ORDER_REF, status: 'completed' }],
    ['a malformed guest reference', { order_id: ORDER, guest_order_ref: 'ref-1', status: 'completed' }],
    ['an invalid status discriminant', { order_id: ORDER, guest_order_ref: GUEST_ORDER_REF, status: 'pending' }],
  ])('does not confirm an order when a 200 checkout contains %s', async (_name, checkoutBody) => {
    const stub = vi.fn(async (url: RequestInfo | URL) => {
      const body = String(url).includes('/reservations') ? heldReservation() : checkoutBody;
      return new Response(JSON.stringify(body), { status: 200 });
    });
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    fireEvent.click(await screen.findByRole('button', { name: /^Pay/ }));

    await screen.findByText(/Payment status is being checked/);
    expect(screen.queryByText('Order confirmed')).toBe(null);
    expect(screen.queryByRole('link', { name: 'View my tickets' })).toBe(null);
  });
});

describe('checkout idempotency', () => {
  // The dead end this closes: first attempt binds the order under key K, the response is
  // lost, the retry sends a new key, commerce answers 409 on the mismatch — and every
  // later attempt does the same. A stable key makes the retry a replay instead.
  it('retries checkout under the SAME key, and says the 409 is temporary', async () => {
    let checkouts = 0;
    const stub = vi.fn(async (url: RequestInfo | URL) => {
      if (String(url).includes('/reservations')) {
        return new Response(JSON.stringify(heldReservation()), { status: 200 });
      }
      checkouts += 1;
      // First: commerce is holding the order under a recovery lease. Then it clears.
      if (checkouts === 1) {
        return new Response(JSON.stringify({ error: 'this order is being recovered; retry shortly' }), { status: 409 });
      }
      return new Response(
        JSON.stringify({ order_id: ORDER, guest_order_ref: GUEST_ORDER_REF, status: 'completed' }),
        { status: 200 },
      );
    });
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    const pay = await screen.findByRole('button', { name: /^Pay/ });

    fireEvent.click(pay);
    // A 409 must NOT read as the ambiguous "being checked": it clears on its own, and
    // leaving the buyer on a message that implies nothing to do is how they abandon.
    // Substring, not exact: the status span also carries the live countdown while the
    // hold is alive, which is exactly the state a retryable 409 leaves the buyer in.
    await screen.findByText(/This order is being finalised/);

    fireEvent.click(screen.getByRole('button', { name: /^Pay/ }));
    await screen.findByText('Order confirmed');

    const keys = keysFor(stub, '/checkout');
    expect(keys.length).toBe(2);
    expect(keys[0]).not.toBe('');
    expect(keys[1]).toBe(keys[0]);
  });

  it('uses a different key from the reserve that produced the reservation', async () => {
    const stub = vi.fn(async (url: RequestInfo | URL) => {
      if (String(url).includes('/reservations')) {
        return new Response(JSON.stringify(heldReservation()), { status: 200 });
      }
      return new Response(
        JSON.stringify({ order_id: ORDER, guest_order_ref: GUEST_ORDER_REF, status: 'completed' }),
        { status: 200 },
      );
    });
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    fireEvent.click(await screen.findByRole('button', { name: /^Pay/ }));
    await screen.findByText('Order confirmed');

    // Distinct keyspaces: commerce derives the reservation id from one and the order's
    // stored key from the other, so sharing a value would collide two identities.
    expect(keysFor(stub, '/checkout')[0]).not.toBe(keysFor(stub, '/reservations')[0]);
  });

  it('sends one checkout POST for two Pay clicks in one act', async () => {
    let resolveCheckout: (response: Response) => void = () => {};
    const pendingCheckout = new Promise<Response>((resolve) => { resolveCheckout = resolve; });
    const stub = vi.fn(async (url: RequestInfo | URL) => {
      if (String(url).includes('/reservations')) {
        return new Response(JSON.stringify(heldReservation({ status: undefined })), { status: 201 });
      }
      return pendingCheckout;
    });
    mountGA(stub);

    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    const pay = await screen.findByRole('button', { name: /^Pay / }) as HTMLButtonElement;
    await waitFor(() => expect(pay.disabled).toBe(false));

    await act(async () => {
      fireEvent.click(pay);
      fireEvent.click(pay);
    });

    expect(keysFor(stub, '/checkout').length).toBe(1);
    expect(pay.disabled).toBe(true);

    await act(async () => {
      resolveCheckout(
        new Response(JSON.stringify({ error: 'this order is being recovered; retry shortly' }), { status: 409 }),
      );
    });
    await screen.findByText(/This order is being finalised — try again in a moment\./);
    await waitFor(() => expect(pay.disabled).toBe(false));
  });
});

// TKT-341 / ADR-082. Commerce answers a public GA reserve on a pool with zero public
// headroom with 409 `sold_out`. The picker shows the localized sellout message for that
// exact answer, and for nothing else: every other refusal keeps "Quantity unavailable", so
// a closed slot or a malformed answer never reads as a sellout. No waitlist action yet.
describe('GA sellout refusal', () => {
  function gaRefusal(body: string, status = 409): ReturnType<typeof vi.fn> {
    return vi.fn(async (input: RequestInfo | URL) => {
      if (String(input).includes('/reservations')) return new Response(body, { status });
      throw new Error(`unexpected fetch ${String(input)}`);
    });
  }

  function mountGAIn(stub: ReturnType<typeof vi.fn>, locale: 'en' | 'fr') {
    vi.stubGlobal('fetch', stub);
    render(<HoldPicker organizerId={ORG} ticketTypeId={TT} locale={locale} />);
  }

  const SOLD_OUT = JSON.stringify({ error: 'sold out', code: 'sold_out' });

  it.each([
    ['en', 'Reserve', 'Sold out for now — check back later'],
    ['fr', 'Réserver', 'Complet pour le moment — revenez plus tard'],
  ] as const)('shows the localized sellout for an exact sold_out refusal (%s)', async (locale, reserve, soldOut) => {
    mountGAIn(gaRefusal(SOLD_OUT), locale);
    fireEvent.click(screen.getByRole('button', { name: reserve }));
    await screen.findByText(soldOut);
    expect(screen.queryByRole('button', { name: /^(Pay|Payer)/ })).toBeNull();
    expect(screen.queryByText(/waitlist|liste d'attente/i)).toBeNull();
  });

  it.each([
    ['a code-less refusal', JSON.stringify({ error: 'inventory unavailable' }), 409],
    ['another code', JSON.stringify({ error: 'x', code: 'seated_pool_unsupported' }), 409],
    ['the code in another case', JSON.stringify({ error: 'sold out', code: 'SOLD_OUT' }), 409],
    ['the code without an error string', JSON.stringify({ code: 'sold_out' }), 409],
    ['an error of another type', JSON.stringify({ error: 7, code: 'sold_out' }), 409],
    ['a body that is not JSON', 'sold_out', 409],
    ['an empty body', '', 409],
    ['the code on another status', SOLD_OUT, 400],
  ])('keeps the neutral refusal for %s', async (_name, body, status) => {
    mountGAIn(gaRefusal(body, status), 'en');
    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    await screen.findByText('Quantity unavailable');
  });

  it('keeps the neutral refusal for a seated reservation answered with sold_out', async () => {
    await selectAndReserve(seatedFetch({ error: 'sold out', code: 'sold_out' }, 409));
    await screen.findByText('Quantity unavailable');
  });
});

// TKT-513. A completed checkout is terminal. The hold countdown interval used to keep
// running after the order was confirmed: its next tick put the countdown suffix and the
// checkout form back, and at the old deadline it replaced the confirmation with "Hold
// expired". Reserve stays disabled after confirmation until the page reloads (owner
// decision D1).
//
// Only the interval and performance clocks are fake. Real setTimeout and setImmediate
// still let the stubbed fetch responses settle, and the DOM is read directly, not
// through findBy or waitFor.
describe('a confirmed checkout stays confirmed', () => {
  const HOLD_MS = 1_000;
  const LABELS = {
    en: { reserve: 'Reserve', pay: /^Pay /, confirmed: 'Order confirmed', tickets: 'View my tickets' },
    fr: { reserve: 'Réserver', pay: /^Payer /, confirmed: 'Commande confirmée', tickets: 'Voir mes billets' },
  } as const;
  const COMPLETED = { order_id: ORDER, guest_order_ref: GUEST_ORDER_REF, status: 'completed' };

  // Contract-valid reservation (Commerce answers 201 and declares no `status` field).
  function shortHold() {
    const serverTime = Date.parse('2026-08-03T12:00:00Z');
    return heldReservation({ status: undefined, expires_at: new Date(serverTime + HOLD_MS).toISOString() });
  }

  function purchaseFetch(checkoutResponse: () => Response | Promise<Response>): ReturnType<typeof vi.fn> {
    return vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/reservations')) return new Response(JSON.stringify(shortHold()), { status: 201 });
      if (url.includes('/checkout')) return checkoutResponse();
      throw new Error(`unexpected fetch ${url}`);
    });
  }

  const realTurn = () => new Promise<void>((resolve) => setImmediate(resolve));

  // Fake the clocks BEFORE Reserve: the component sets its deadline from performance.now().
  async function reserveAndPay(locale: 'en' | 'fr', checkoutResponse: () => Response | Promise<Response>) {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    const stub = purchaseFetch(checkoutResponse);
    vi.stubGlobal('fetch', stub);
    render(<HoldPicker organizerId={ORG} ticketTypeId={TT} locale={locale} />);
    const labels = LABELS[locale];
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: labels.reserve })); });
    await until(() => screen.queryByRole('button', { name: labels.pay }) !== null, 'the Pay button');
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: labels.pay })); });
    return stub;
  }

  async function confirmed(locale: 'en' | 'fr') {
    const labels = LABELS[locale];
    const stub = await reserveAndPay(locale, () => new Response(JSON.stringify(COMPLETED), { status: 200 }));
    await until(() => screen.queryByRole('link', { name: labels.tickets }) !== null, 'the ticket link');
    expect(liveText()).toBe(labels.confirmed);
    expect(checkoutForms()).toBe(0);
    return { labels, stub };
  }

  afterEach(() => {
    // Unmount first, so no interval of the faked clock outlives the test.
    cleanup();
    vi.useRealTimers();
  });

  it.each(['en', 'fr'] as const)(
    'keeps the exact confirmation and no checkout form past countdown ticks and the old deadline (%s)',
    async (locale) => {
      const { labels } = await confirmed(locale);
      // Dropping the hold stops the countdown. The ref guard alone would hide the
      // ticks but leave the interval running for the life of the page.
      expect.soft(vi.getTimerCount(), 'countdown intervals after confirmation').toBe(0);

      const before = performance.now();
      await advance(300);
      // Guards against an inert fake: the interval clock must move performance.now().
      expect(performance.now() - before).toBe(300);
      expect.soft(liveText(), 'after one countdown tick').toBe(labels.confirmed);
      expect.soft(checkoutForms(), 'checkout forms after one countdown tick').toBe(0);

      await advance(950);
      expect.soft(liveText(), 'past the old hold deadline').toBe(labels.confirmed);
      expect.soft(checkoutForms(), 'checkout forms past the old hold deadline').toBe(0);
    },
  );

  it('keeps Reserve disabled after confirmation until the page reloads (D1)', async () => {
    const { stub } = await confirmed('en');
    const reserve = () => screen.getByRole('button', { name: 'Reserve' }) as HTMLButtonElement;
    expect.soft(reserve().disabled, 'Reserve right after confirmation').toBe(true);
    await act(async () => {
      fireEvent.click(reserve());
      for (let turn = 0; turn < 3; turn += 1) await realTurn();
    });
    expect.soft(
      keysFor(stub, '/reservations').length,
      'reservation POSTs after clicking Reserve before the old deadline',
    ).toBe(1);

    await advance(1_250);
    expect.soft(reserve().disabled, 'Reserve past the old hold deadline').toBe(true);
    await act(async () => {
      fireEvent.click(reserve());
      for (let turn = 0; turn < 3; turn += 1) await realTurn();
    });
    expect.soft(
      keysFor(stub, '/reservations').length,
      'reservation POSTs after clicking Reserve past the old deadline',
    ).toBe(1);

    cleanup();
    render(<HoldPicker organizerId={ORG} ticketTypeId={TT} locale="en" />);
    expect(reserve().disabled, 'Reserve on a fresh mount').toBe(false);
  });

  // D2. React commits the success setters only when the event-loop turn ends. A tick
  // that runs between the setters and that commit must not queue a countdown value or
  // the expiry message. One act scope holds that window open deterministically.
  it('ignores a countdown tick that runs before the confirmation commits (D2)', async () => {
    let answer: (response: Response) => void = () => {};
    const pending = new Promise<Response>((resolve) => { answer = resolve; });
    await reserveAndPay('en', () => pending);

    await act(async () => {
      answer(new Response(JSON.stringify(COMPLETED), { status: 200 }));
      for (let turn = 0; turn < 3; turn += 1) await realTurn();
      vi.advanceTimersByTime(250);
    });

    expect(liveText()).toBe('Order confirmed');
    expect(checkoutForms()).toBe(0);
  });
});

// TKT-503. Commerce answers 408 with `status: "timeout"` and the order id when it
// released the checkout (ADR-016 `not_attempted`). Only that exact answer tells the
// buyer that the order was not completed and that they must select their tickets again
// (owner decision D5: the copy makes no charge claim). Any other 408, and the same body
// on another status, keeps the hold and the ambiguous "being checked" message, so a
// retry replays the same checkout.
describe('a released checkout says the order was not completed', () => {
  const NOT_COMPLETED = 'Your order was not completed. Please select your tickets again.';
  const DECLINED = 'Payment declined — try again';
  const RELEASED = { order_id: ORDER, status: 'timeout', replay: false, error: 'payment timed out' };
  const HOLD_MS = 1_000;

  // Contract-valid reservations (no `status` field; Commerce declares none).
  function shortHold() {
    const serverTime = Date.parse('2026-08-03T12:00:00Z');
    return heldReservation({ status: undefined, expires_at: new Date(serverTime + HOLD_MS).toISOString() });
  }

  function purchaseFetch(
    checkout: () => Response | Promise<Response>,
    hold: () => Record<string, unknown> = () => heldReservation({ status: undefined }),
  ): ReturnType<typeof vi.fn> {
    return vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/reservations')) return new Response(JSON.stringify(hold()), { status: 201 });
      if (url.includes('/checkout')) return checkout();
      throw new Error(`unexpected fetch ${url}`);
    });
  }

  const reserveButton = () => screen.getByRole('button', { name: 'Reserve' }) as HTMLButtonElement;

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it('clears the hold, enables Reserve and keeps the exact copy past the old deadline', async () => {
    // Fake the clocks BEFORE Reserve: the component sets its deadline from performance.now().
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    const stub = purchaseFetch(() => new Response(JSON.stringify(RELEASED), { status: 408 }), shortHold);
    mountGA(stub);
    await act(async () => { fireEvent.click(reserveButton()); });
    await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'the Pay button');
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: /^Pay / })); });
    await until(() => keysFor(stub, '/checkout').length === 1 && !reserveButton().disabled, 'the checkout answer');

    // Exact: no countdown suffix after the copy.
    expect.soft(liveText(), 'right after the 408').toBe(NOT_COMPLETED);
    expect.soft(checkoutForms(), 'checkout forms right after the 408').toBe(0);
    expect.soft(reserveButton().disabled, 'Reserve right after the 408').toBe(false);
    // Dropping the hold stops the countdown. The ref guard alone would make the DOM
    // assertions below pass with the interval still running for the life of the page.
    expect.soft(vi.getTimerCount(), 'countdown intervals right after the 408').toBe(0);

    await advance(HOLD_MS + 250);
    expect.soft(liveText(), 'past the old hold deadline').toBe(NOT_COMPLETED);
    expect.soft(checkoutForms(), 'checkout forms past the old hold deadline').toBe(0);
    expect(reserveButton().disabled, 'Reserve past the old hold deadline').toBe(false);
  });

  it('asks for a new hold when the buyer reserves the same quantity again', async () => {
    const stub = purchaseFetch(() => new Response(JSON.stringify(RELEASED), { status: 408 }));
    mountGA(stub);
    fireEvent.click(reserveButton());
    fireEvent.click(await screen.findByRole('button', { name: /^Pay / }));
    await waitFor(() => {
      expect(keysFor(stub, '/checkout').length).toBe(1);
      expect(reserveButton().disabled).toBe(false);
    });

    // Same quantity, same mount: only the released checkout can make this a new hold.
    fireEvent.click(reserveButton());
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    const [firstBody, secondBody] = bodiesFor(stub, '/reservations');
    expect(secondBody).toBe(firstBody);
    const [first, second] = keysFor(stub, '/reservations');
    expect(first).not.toBe('');
    expect(second).not.toBe('');
    expect(second, 'a replayed reserve key returns the released reservation').not.toBe(first);
  });

  function retryAfter402Fetch(
    seated: boolean,
    checkoutBody: Record<string, unknown>,
    checkoutStatus = 402,
  ): ReturnType<typeof vi.fn> {
    const seatFields = seated ? { seats: [SEAT_IDENTITY] } : {};
    const created = (extra: Record<string, unknown> = {}) => new Response(
      JSON.stringify(heldReservation({ status: undefined, ...seatFields, ...extra })),
      { status: 201 },
    );
    let firstKey: string | null = null;
    return vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (seated && url.includes('/api/catalog/public/seat-maps/')) {
        return new Response(JSON.stringify(seatGeometry()), { status: 200 });
      }
      if (seated && url.includes('/seat-occupancy')) {
        return new Response(JSON.stringify(seatOccupancy()), { status: 200 });
      }
      if (url.includes('/reservations')) {
        const key = new Headers(init?.headers).get('Idempotency-Key') ?? '';
        if (firstKey === null) {
          firstKey = key;
          return created();
        }
        if (key !== firstKey) {
          return created({ reservation_id: RESERVATION_2, hold_id: HOLD_2 });
        }
        if (seated) {
          return new Response(JSON.stringify({ error: 'inventory unavailable' }), { status: 409 });
        }
        return created({ server_time: '2026-08-03T12:00:05.000Z' });
      }
      if (url.includes('/checkout')) {
        return new Response(JSON.stringify(checkoutBody), { status: checkoutStatus });
      }
      throw new Error(`unexpected fetch ${url}`);
    });
  }

  it('uses a fresh reserve key after 402 for the same GA quantity', async () => {
    const stub = retryAfter402Fetch(false, { order_id: ORDER, status: 'declined', replay: false });
    mountGA(stub);
    fireEvent.click(reserveButton());
    const pay = await screen.findByRole('button', { name: /^Pay / });
    fireEvent.change(screen.getByLabelText('Fake payment'), { target: { value: 'fake-decline' } });
    fireEvent.click(pay);
    await waitFor(() => {
      expect(liveText()).toBe(DECLINED);
      expect(keysFor(stub, '/checkout').length).toBe(1);
      expect(checkoutForms()).toBe(0);
      expect(reserveButton().disabled).toBe(false);
    });

    fireEvent.click(reserveButton());
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    expect(methodsFor(stub, '/checkout')).toEqual(['POST']);
    expect(methodsFor(stub, '/reservations')).toEqual(['POST', 'POST']);
    const bodies = bodiesFor(stub, '/reservations');
    expect(bodies.length).toBe(2);
    expect(bodies[1]).toBe(bodies[0]);
    expect((JSON.parse(bodies[0]) as { quantity: number }).quantity).toBe(1);
    const [first, second] = keysFor(stub, '/reservations');
    expect(first).not.toBe('');
    expect(second).not.toBe('');
    expect(second, 'a replayed reserve key after 402 replays the released claim').not.toBe(first);
    expect(await screen.findByRole('button', { name: /^Pay / }), 'the fresh hold renders Pay').toBeTruthy();
  });

  it('uses a fresh reserve key after 402 for the same seated selection', async () => {
    const stub = retryAfter402Fetch(true, { order_id: ORDER, status: 'refunded', replay: true });
    await selectAndReserve(stub);
    fireEvent.click(await screen.findByRole('button', { name: /^Pay / }));
    await waitFor(() => {
      expect(liveText()).toBe(DECLINED);
      expect(keysFor(stub, '/checkout').length).toBe(1);
      expect(checkoutForms()).toBe(0);
      expect(reserveSeats().disabled).toBe(false);
    });

    fireEvent.click(reserveSeats());
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    expect(methodsFor(stub, '/checkout')).toEqual(['POST']);
    expect(methodsFor(stub, '/reservations')).toEqual(['POST', 'POST']);
    const bodies = bodiesFor(stub, '/reservations');
    expect(bodies.length).toBe(2);
    expect(bodies[1]).toBe(bodies[0]);
    expect((JSON.parse(bodies[0]) as { seat_identities: string[] }).seat_identities).toEqual([SEAT_IDENTITY]);
    const [first, second] = keysFor(stub, '/reservations');
    expect(first).not.toBe('');
    expect(second).not.toBe('');
    expect(second, 'a replayed reserve key after 402 is refused by seated inventory').not.toBe(first);
    expect(await screen.findByRole('button', { name: /^Pay / }), 'the fresh hold renders Pay').toBeTruthy();
    expect(methodsFor(stub, '/reservations'), 'reservation methods after the fresh hold settles').toEqual(['POST', 'POST']);
    expect(keysFor(stub, '/reservations'), 'reservation keys after the fresh hold settles').toEqual([first, second]);
  });

  // TKT-651: commerce sends the coded 400 only after the Inventory release answered 200,
  // so the island retires the reserve key exactly as it does after a 402.
  const INVALID_TOKEN = { error: 'invalid payment token', code: 'invalid_payment_token' };

  it('uses a fresh reserve key after 400 invalid_payment_token for the same GA quantity', async () => {
    const stub = retryAfter402Fetch(false, INVALID_TOKEN, 400);
    mountGA(stub);
    fireEvent.click(reserveButton());
    fireEvent.click(await screen.findByRole('button', { name: /^Pay / }));
    await waitFor(() => {
      expect(liveText()).toBe(NOT_COMPLETED);
      expect(keysFor(stub, '/checkout').length).toBe(1);
      expect(checkoutForms()).toBe(0);
      expect(reserveButton().disabled).toBe(false);
    });

    fireEvent.click(reserveButton());
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    expect(methodsFor(stub, '/checkout')).toEqual(['POST']);
    expect(methodsFor(stub, '/reservations')).toEqual(['POST', 'POST']);
    const bodies = bodiesFor(stub, '/reservations');
    expect(bodies.length).toBe(2);
    expect(bodies[1]).toBe(bodies[0]);
    expect((JSON.parse(bodies[0]) as { quantity: number }).quantity).toBe(1);
    const [first, second] = keysFor(stub, '/reservations');
    expect(first).not.toBe('');
    expect(second).not.toBe('');
    expect(second, 'a replayed reserve key after the coded 400 replays the released claim').not.toBe(first);
    expect(await screen.findByRole('button', { name: /^Pay / }), 'the fresh hold renders Pay').toBeTruthy();
  });

  it('uses a fresh reserve key after 400 invalid_payment_token for the same seated selection', async () => {
    const stub = retryAfter402Fetch(true, INVALID_TOKEN, 400);
    await selectAndReserve(stub);
    fireEvent.click(await screen.findByRole('button', { name: /^Pay / }));
    await waitFor(() => {
      expect(liveText()).toBe(NOT_COMPLETED);
      expect(keysFor(stub, '/checkout').length).toBe(1);
      expect(checkoutForms()).toBe(0);
      expect(reserveSeats().disabled).toBe(false);
    });

    fireEvent.click(reserveSeats());
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    expect(methodsFor(stub, '/checkout')).toEqual(['POST']);
    expect(methodsFor(stub, '/reservations')).toEqual(['POST', 'POST']);
    const bodies = bodiesFor(stub, '/reservations');
    expect(bodies.length).toBe(2);
    expect(bodies[1]).toBe(bodies[0]);
    expect((JSON.parse(bodies[0]) as { seat_identities: string[] }).seat_identities).toEqual([SEAT_IDENTITY]);
    const [first, second] = keysFor(stub, '/reservations');
    expect(first).not.toBe('');
    expect(second).not.toBe('');
    expect(second, 'a replayed reserve key after the coded 400 is refused by seated inventory').not.toBe(first);
    expect(await screen.findByRole('button', { name: /^Pay / }), 'the fresh hold renders Pay').toBeTruthy();
    expect(methodsFor(stub, '/reservations'), 'reservation methods after the fresh hold settles').toEqual(['POST', 'POST']);
    expect(keysFor(stub, '/reservations'), 'reservation keys after the fresh hold settles').toEqual([first, second]);
  });

  it.each([
    ['a 408 body that is not JSON', 408, () => '<html>Gateway Timeout</html>'],
    ['a 408 with another status', 408, () => JSON.stringify({ ...RELEASED, status: 'failed' })],
    ['a 408 with a numeric order id', 408, () => JSON.stringify({ ...RELEASED, order_id: 42 })],
    ['the released body on HTTP 500', 500, () => JSON.stringify(RELEASED)],
  ])('keeps the hold and replays the same checkout for %s', async (_name, status, body) => {
    const stub = purchaseFetch(() => new Response(body(), { status }));
    mountGA(stub);
    fireEvent.click(reserveButton());
    fireEvent.click(await screen.findByRole('button', { name: /^Pay / }));

    await screen.findByText(/^Payment status is being checked/);
    // The countdown suffix shows that the hold is still live.
    expect(liveText()).toMatch(/^Payment status is being checked \d+s$/);
    expect(screen.queryByText(NOT_COMPLETED)).toBeNull();
    expect(checkoutForms()).toBe(1);
    expect(reserveButton().disabled).toBe(true);

    fireEvent.click(screen.getByRole('button', { name: /^Pay / }));
    await waitFor(() => expect(keysFor(stub, '/checkout').length).toBe(2));

    const [firstBody, secondBody] = bodiesFor(stub, '/checkout');
    expect(secondBody).toBe(firstBody);
    const [first, second] = keysFor(stub, '/checkout');
    expect(first).not.toBe('');
    expect(second).toBe(first);
  });

  const realTurn = () => new Promise<void>((resolve) => setImmediate(resolve));

  // R1. React commits the release setters only when the event-loop turn ends. A tick of
  // the old countdown that runs between the setters and that commit must not queue a
  // countdown value or, at the deadline, the expiry message over the copy. One act scope
  // holds that window open deterministically, as in the TKT-513 D2 test. The 402 decline
  // shares the guard, so it gets the same window. Its body stays timeout-shaped: only the
  // status selects the branch.
  it.each([
    ['a countdown tick', 'released 408', 408, 250, NOT_COMPLETED],
    ['the old hold deadline', 'released 408', 408, HOLD_MS + 250, NOT_COMPLETED],
    ['a countdown tick', '402 decline', 402, 250, DECLINED],
    ['the old hold deadline', '402 decline', 402, HOLD_MS + 250, DECLINED],
  ])('ignores %s that runs before the %s commits', async (_name, _answer, status, ms, copy) => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    let answer: (response: Response) => void = () => {};
    const pending = new Promise<Response>((resolve) => { answer = resolve; });
    const stub = purchaseFetch(() => pending, shortHold);
    mountGA(stub);
    await act(async () => { fireEvent.click(reserveButton()); });
    await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'the Pay button');
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: /^Pay / })); });

    await act(async () => {
      answer(new Response(JSON.stringify(RELEASED), { status }));
      for (let turn = 0; turn < 3; turn += 1) await realTurn();
      vi.advanceTimersByTime(ms);
    });

    // Exact: no countdown suffix and no expiry message.
    expect.soft(liveText(), `after the ${status} commits`).toBe(copy);
    expect.soft(checkoutForms(), `checkout forms after the ${status} commits`).toBe(0);
    expect.soft(reserveButton().disabled, `Reserve after the ${status} commits`).toBe(false);
    // Dropping the hold stops the countdown. The ref guard alone would hide the ticks
    // but leave the interval running for the life of the page.
    expect(vi.getTimerCount(), `countdown intervals after the ${status} commits`).toBe(0);
  });

  // R1. The guard that stops the released hold's countdown must not stop the next one.
  it('runs the countdown of the next hold after a released checkout', async () => {
    const NEXT_HOLD_MS = 5_000;
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    let holds = 0;
    const stub = purchaseFetch(
      () => new Response(JSON.stringify(RELEASED), { status: 408 }),
      () => {
        holds += 1;
        const serverTime = Date.parse('2026-08-03T12:00:00Z');
        const ms = holds === 1 ? HOLD_MS : NEXT_HOLD_MS;
        return heldReservation({ status: undefined, expires_at: new Date(serverTime + ms).toISOString() });
      },
    );
    mountGA(stub);
    await act(async () => { fireEvent.click(reserveButton()); });
    await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'the Pay button');
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: /^Pay / })); });
    await until(() => liveText() === NOT_COMPLETED && !reserveButton().disabled, 'the released checkout');

    // Same page, same quantity.
    await act(async () => { fireEvent.click(reserveButton()); });
    await until(() => keysFor(stub, '/reservations').length === 2 && checkoutForms() === 1, 'the next hold');
    expect.soft(liveText(), 'the next hold').toBe('Held for 5s');

    await advance(1_250);
    expect.soft(liveText(), 'the next hold after countdown ticks').toBe('Held for 4s');

    await advance(NEXT_HOLD_MS);
    expect.soft(liveText(), 'the next hold past its deadline').toBe('Hold expired');
    expect(checkoutForms(), 'checkout forms past the next deadline').toBe(0);
  });

  it('keeps the decline copy for a 402 with the same body', async () => {
    const stub = purchaseFetch(() => new Response(JSON.stringify(RELEASED), { status: 402 }));
    mountGA(stub);
    fireEvent.click(reserveButton());
    fireEvent.click(await screen.findByRole('button', { name: /^Pay / }));

    await waitFor(() => expect(liveText()).toBe('Payment declined — try again'));
    expect(screen.queryByText(NOT_COMPLETED)).toBeNull();
    expect(checkoutForms()).toBe(0);
  });
});

// TKT-289 (D8), TKT-646 (D4), TKT-643 (D1-D6). When the first usable reservation response for a
// reserve-key entry arrives already expired (duration === 0), HoldPicker shows `Hold expired`
// immediately, installs no hold or 250 ms interval, and clears only that unexposed key entry
// so the next same-selection Reserve mints a fresh key. Transport/decode failures do not
// consume the entry. After an ordinary countdown expiry with no checkout sent for that
// reservation, the next same-selection Reserve retires the key; once a checkout request was
// sent and remains undecided, later zero-duration replays keep the key.
describe('expired first reservation response', () => {
  const HOLD_MS = 1_000;
  const SERVER_TIME = '2026-08-03T12:00:00.000Z';
  const PAST_EXPIRY = '2026-08-03T11:59:55.000Z';

  // Contract-valid Reservation 201 response (ADR-028: omits `status`; omits `seats` for GA).
  function reservationCreated(
    expiresAt: string,
    overrides: {
      server_time?: string;
      reservation_id?: string;
      hold_id?: string;
      amount?: number;
      seats?: string[];
    } = {},
  ) {
    return new Response(
      JSON.stringify(heldReservation({ status: undefined, server_time: SERVER_TIME, expires_at: expiresAt, ...overrides })),
      { status: 201 },
    );
  }

  const nextReservation = () => reservationCreated('2026-08-03T12:10:00.000Z', {
    reservation_id: RESERVATION_2,
    hold_id: HOLD_2,
  });

  const reserveButton = () => screen.getByRole('button', { name: 'Reserve' }) as HTMLButtonElement;
  const realTurn = () => new Promise<void>((resolve) => setImmediate(resolve));

  function countdownRegistrations(spy: { mock: { calls: readonly unknown[][] } }): number {
    return spy.mock.calls.filter(([cb, delay]) => typeof cb === 'function' && delay === 250).length;
  }

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it.each([
    ['equal timestamps', SERVER_TIME],
    ['strictly past expiry', PAST_EXPIRY],
  ])(
    'shows Hold expired before any clock advance with no Pay form and zero 250 ms intervals on an expired first 201 (%s)',
    async (_label, expiresAt) => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
      const setIntervalSpy = vi.spyOn(window, 'setInterval');
      try {
        const stub = vi.fn(async () => reservationCreated(expiresAt));
        mountGA(stub);

        await act(async () => { fireEvent.click(reserveButton()); });
        await until(
          () => keysFor(stub, '/reservations').length === 1 && !reserveButton().disabled,
          'the expired reservation response to settle',
        );

        expect.soft(liveText(), 'status before any clock advance').toBe('Hold expired');
        expect.soft(checkoutForms(), 'checkout forms on expired first response').toBe(0);
        expect.soft(screen.queryByRole('button', { name: /^Pay / }), 'Pay button on expired first response').toBeNull();
        expect.soft(reserveButton().disabled, 'Reserve button on expired first response').toBe(false);
        expect(countdownRegistrations(setIntervalSpy), '250 ms setInterval registrations before advancing time').toBe(0);
      } finally {
        setIntervalSpy.mockRestore();
      }
    },
  );

  it('registers one 250 ms interval and renders checkout on a live first 201 (positive control)', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    const setIntervalSpy = vi.spyOn(window, 'setInterval');
    try {
      const stub = vi.fn(async () => reservationCreated('2026-08-03T12:00:10.000Z'));
      mountGA(stub);

      await act(async () => { fireEvent.click(reserveButton()); });
      await until(() => checkoutForms() === 1, 'the live reservation checkout form');

      expect.soft(liveText(), 'live hold status before advancing time').toBe('Held for 10s');
      expect.soft(screen.queryByRole('button', { name: /^Pay / }), 'Pay button on live response').not.toBeNull();
      expect(countdownRegistrations(setIntervalSpy), '250 ms setInterval registrations on live hold').toBe(1);
    } finally {
      setIntervalSpy.mockRestore();
    }
  });

  it('rotates the reserve key on a same-selection retry after an expired first 201 and renders checkout', async () => {
    let attempts = 0;
    const stub = vi.fn(async () => {
      attempts += 1;
      return attempts === 1 ? reservationCreated(PAST_EXPIRY) : nextReservation();
    });
    mountGA(stub);

    fireEvent.click(reserveButton());
    await waitFor(() => {
      expect(keysFor(stub, '/reservations').length).toBe(1);
      expect(reserveButton().disabled).toBe(false);
    });
    expect.soft(liveText(), 'status after expired first 201').toBe('Hold expired');
    expect.soft(checkoutForms(), 'checkout forms after expired first 201').toBe(0);

    fireEvent.click(reserveButton());
    await screen.findByRole('button', { name: /^Pay / });

    const bodies = bodiesFor(stub, '/reservations');
    expect(bodies.length).toBe(2);
    expect(bodies[1], 'same-selection retry sends identical terms').toBe(bodies[0]);

    const [firstKey, secondKey] = keysFor(stub, '/reservations');
    expect(firstKey).not.toBe('');
    expect(secondKey).not.toBe('');
    expect(secondKey, 'expired first response must rotate the reserve key').not.toBe(firstKey);
    expect(checkoutForms()).toBe(1);
  });

  it.each([
    ['a transport failure', async () => { throw new TypeError('network'); }],
    ['an unusable 201 body', async () => new Response(JSON.stringify({ invalid: true }), { status: 201 })],
  ])(
    'keeps the reserve key across %s and rotates it once the first usable 201 arrives expired',
    async (_label, firstAnswer) => {
      let attempts = 0;
      const stub = vi.fn(async () => {
        attempts += 1;
        if (attempts === 1) return firstAnswer();
        return attempts === 2 ? reservationCreated(SERVER_TIME) : nextReservation();
      });
      mountGA(stub);

      fireEvent.click(reserveButton());
      await screen.findByText('Service unavailable');
      await waitFor(() => expect(reserveButton().disabled).toBe(false));

      fireEvent.click(reserveButton());
      await waitFor(() => {
        expect(keysFor(stub, '/reservations').length).toBe(2);
        expect(reserveButton().disabled).toBe(false);
      });
      expect.soft(liveText(), 'status after first usable expired 201').toBe('Hold expired');
      expect.soft(checkoutForms(), 'checkout forms after expired 201').toBe(0);

      fireEvent.click(reserveButton());
      await screen.findByRole('button', { name: /^Pay / });

      const [firstKey, secondKey, thirdKey] = keysFor(stub, '/reservations');
      expect(firstKey).not.toBe('');
      expect(secondKey, 'retry after failure must reuse the original key').toBe(firstKey);
      expect(thirdKey).not.toBe('');
      expect(thirdKey, 'submit after first usable expired 201 must mint a fresh key').not.toBe(secondKey);
    },
  );

  it.each([
    ['GA', false],
    ['seated', true],
  ] as const)(
    'rotates the reserve key after ordinary countdown expiry without Pay (%s)',
    async (_label, seated) => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
      const setIntervalSpy = vi.spyOn(window, 'setInterval');
      try {
        const baseTime = Date.parse(SERVER_TIME);
        const originalExpiry = new Date(baseTime + HOLD_MS).toISOString();
        const replayServerTime = new Date(baseTime + 2_000).toISOString();
        const nextExpiry = new Date(baseTime + 12_000).toISOString();
        const requestedSeats = [SEAT_IDENTITY, SECOND_SEAT_IDENTITY];
        let firstKey = '';

        const stub = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (seated && url.includes('/api/catalog/public/seat-maps/')) {
            return new Response(JSON.stringify(seatGeometry()), { status: 200 });
          }
          if (seated && url.includes('/seat-occupancy')) {
            return new Response(JSON.stringify(seatOccupancy()), { status: 200 });
          }
          if (url.includes('/reservations')) {
            const key = new Headers(init?.headers).get('Idempotency-Key') ?? '';
            if (!firstKey) {
              firstKey = key;
              return reservationCreated(originalExpiry, seated ? { seats: requestedSeats } : {});
            }
            if (key === firstKey) {
              return seated
                ? new Response(JSON.stringify({ error: 'inventory unavailable' }), { status: 409 })
                : reservationCreated(originalExpiry, { server_time: replayServerTime });
            }
            return reservationCreated(nextExpiry, {
              server_time: replayServerTime,
              reservation_id: RESERVATION_2,
              hold_id: HOLD_2,
              ...(seated ? { seats: requestedSeats } : {}),
            });
          }
          throw new Error(`unexpected fetch ${url}`);
        });

        const reserveControl = () =>
          screen.getByRole('button', { name: seated ? 'Reserve seats' : 'Reserve' }) as HTMLButtonElement;

        if (seated) {
          mountSeated(stub);
          await until(
            () =>
              screen.queryByRole('button', { name: /Stalls, row A, seat 1, Available/ }) !== null &&
              screen.queryByRole('button', { name: /Stalls, row A, seat 2, Available/ }) !== null,
            'available seat buttons',
          );
          await act(async () => {
            fireEvent.click(screen.getByRole('button', { name: /Stalls, row A, seat 1, Available/ }));
            fireEvent.click(screen.getByRole('button', { name: /Stalls, row A, seat 2, Available/ }));
          });
          await until(() => !reserveControl().disabled, 'Reserve seats enabled');
        } else {
          mountGA(stub);
        }

        await act(async () => { fireEvent.click(reserveControl()); });
        await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'first live Pay button');
        expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay visible on live hold').not.toBeNull();
        expect(reserveControl().disabled, 'Reserve disabled while live hold is active').toBe(true);
        expect(countdownRegistrations(setIntervalSpy), '250 ms countdown registrations after first live hold').toBe(1);

        await advance(750);
        expect(reserveControl().disabled, 'Reserve still disabled before countdown deadline').toBe(true);

        await advance(500);
        expect(liveText(), 'status after ordinary countdown expiry').toBe('Hold expired');
        expect(checkoutForms(), 'checkout forms after ordinary countdown expiry').toBe(0);
        expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after ordinary countdown expiry').toBeNull();
        expect(reserveControl().disabled, 'Reserve enabled after ordinary countdown expiry').toBe(false);

        await act(async () => { fireEvent.click(reserveControl()); });
        await until(() => keysFor(stub, '/reservations').length === 2, 'second reservation POST');

        expect(keysFor(stub, '/reservations').length, 'reservation POST count').toBe(2);
        expect(methodsFor(stub, '/reservations'), 'reservation HTTP methods').toEqual(['POST', 'POST']);
        expect(keysFor(stub, '/checkout').length, 'checkout POST count').toBe(0);

        const bodies = bodiesFor(stub, '/reservations');
        expect(bodies[1], 'same-selection retry sends byte-identical body').toBe(bodies[0]);
        expect(JSON.parse(bodies[0])).toEqual(
          seated
            ? { organizer_id: ORG, ticket_type_id: TT, seat_identities: requestedSeats }
            : { organizer_id: ORG, ticket_type_id: TT, quantity: 1 },
        );

        const [sentFirstKey, sentSecondKey] = keysFor(stub, '/reservations');
        expect(sentFirstKey).not.toBe('');
        expect(sentSecondKey).not.toBe('');
        expect(sentSecondKey, 'TKT-643 rotation after ordinary expiry').not.toBe(sentFirstKey);

        await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'second live Pay button');
        expect(checkoutForms(), 'checkout form after fresh hold').toBe(1);
        expect(methodsFor(stub, '/reservations'), 'reservation methods after the fresh hold settles').toEqual(['POST', 'POST']);
        expect(keysFor(stub, '/reservations'), 'reservation keys after the fresh hold settles').toEqual([
          sentFirstKey,
          sentSecondKey,
        ]);
        expect(countdownRegistrations(setIntervalSpy), '250 ms countdown registrations after second live hold').toBe(2);
      } finally {
        setIntervalSpy.mockRestore();
      }
    },
  );

  it.each([
    [
      '503 being checked',
      503,
      { error: 'the payment outcome is unknown; it is being checked' },
      /^Payment status is being checked \d+s$/,
      false,
    ],
    [
      '409 checkoutRetryShortly',
      409,
      { error: 'this order is being recovered; retry shortly' },
      /^This order is being finalised — try again in a moment\. \d+s$/,
      false,
    ],
    [
      // Commerce refuses the assertion before checkout runs, so Inventory still marks the GA
      // claim held. The first post-expiry Reserve with that key expires the claim and gets a
      // code-less 409; only later replays are zero-duration 201s (ai-review R1).
      '401 signInAgain',
      401,
      { error: 'invalid customer assertion' },
      /^Your sign-in has expired\. Sign in again, then try once more — and check your tickets first in case this purchase already went through\. \d+s$/,
      true,
    ],
    [
      // Commerce answers 202 payment_unknown when the charge outcome is undecided
      // (services/commerce/internal/api/server.go:1955, :2019). The bridge forwards it
      // verbatim; HoldPicker takes the response.ok branch, fails decodeOrderResult, and
      // lands in catch with paymentChecking while Inventory keeps the claim finalizing.
      '202 payment_unknown',
      202,
      { order_id: ORDER, status: 'payment_unknown' },
      /^Payment status is being checked \d+s$/,
      false,
    ],
    // TKT-651 (COS-5): only HTTP 400 with an object body and the exact code
    // `invalid_payment_token` retires the key. Every other 400, and the code on another
    // status, keeps the hold and the reserve key.
    [
      '400 invalid checkout without code',
      400,
      { error: 'invalid checkout' },
      /^Payment status is being checked \d+s$/,
      false,
    ],
    [
      '400 invalid payment token without code',
      400,
      { error: 'invalid payment token' },
      /^Payment status is being checked \d+s$/,
      false,
    ],
    [
      'invalid_payment_token on 503',
      503,
      { error: 'invalid payment token', code: 'invalid_payment_token' },
      /^Payment status is being checked \d+s$/,
      false,
    ],
    [
      'invalid_payment_token on 409',
      409,
      { error: 'invalid payment token', code: 'invalid_payment_token' },
      /^This order is being finalised — try again in a moment\. \d+s$/,
      false,
    ],
    [
      'invalid_payment_token in uppercase',
      400,
      { error: 'invalid payment token', code: 'INVALID_PAYMENT_TOKEN' },
      /^Payment status is being checked \d+s$/,
      false,
    ],
    [
      '400 body that is not JSON',
      400,
      'invalid_payment_token',
      /^Payment status is being checked \d+s$/,
      false,
    ],
  ] as const)(
    'keeps the reserve key after a sent checkout across later zero-duration replays (%s)',
    async (_label, checkoutStatus, checkoutBody, expectedStatusPattern, refuseFirstReplay) => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
      const setIntervalSpy = vi.spyOn(window, 'setInterval');
      try {
        const baseTime = Date.parse(SERVER_TIME);
        const originalExpiry = new Date(baseTime + HOLD_MS).toISOString();
        let firstKey = '';
        let originalKeyCalls = 0;
        let freshKeyCalls = 0;

        const stub = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (url.includes('/reservations')) {
            const key = new Headers(init?.headers).get('Idempotency-Key') ?? '';
            if (!firstKey) {
              firstKey = key;
              originalKeyCalls = 1;
              return reservationCreated(originalExpiry);
            }
            if (key === firstKey) {
              originalKeyCalls += 1;
              if (refuseFirstReplay && originalKeyCalls === 2) {
                return new Response(JSON.stringify({ error: 'inventory unavailable' }), { status: 409 });
              }
              // Keep the original IDs and expiry; advance server_time to +2,000 ms then +3,000 ms.
              const serverTime = new Date(baseTime + originalKeyCalls * 1_000).toISOString();
              return reservationCreated(originalExpiry, { server_time: serverTime });
            }
            freshKeyCalls += 1;
            const freshServerTime = new Date(baseTime + (freshKeyCalls + 1) * 1_000).toISOString();
            const freshExpiry = new Date(baseTime + (freshKeyCalls + 11) * 1_000).toISOString();
            return reservationCreated(freshExpiry, {
              server_time: freshServerTime,
              reservation_id: RESERVATION_2,
              hold_id: HOLD_2,
            });
          }
          if (url.includes('/checkout')) {
            const raw = typeof checkoutBody === 'string' ? checkoutBody : JSON.stringify(checkoutBody);
            return new Response(raw, {
              status: checkoutStatus,
              headers: { 'content-type': 'application/json' },
            });
          }
          throw new Error(`unexpected fetch ${url}`);
        });
        mountGA(stub);

        await act(async () => { fireEvent.click(reserveButton()); });
        await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'the Pay button');
        expect(countdownRegistrations(setIntervalSpy), '250 ms countdown registrations after live hold').toBe(1);

        const payButton = () => screen.getByRole('button', { name: /^Pay / }) as HTMLButtonElement;
        await act(async () => { fireEvent.click(payButton()); });
        await until(
          () => keysFor(stub, '/checkout').length === 1 && !payButton().disabled,
          'the undecided checkout response',
        );
        const sentCheckoutKeys = keysFor(stub, '/checkout');
        expect(sentCheckoutKeys.length, 'checkout POST count').toBe(1);
        expect.soft(methodsFor(stub, '/checkout'), 'checkout HTTP methods').toEqual(['POST']);
        expect(sentCheckoutKeys[0], 'checkout Idempotency-Key is nonempty').not.toBe('');
        expect(
          (JSON.parse(bodiesFor(stub, '/checkout')[0]) as { reservation_id: string }).reservation_id,
          'checkout targets original reservation',
        ).toBe(RESERVATION);
        expect(liveText(), 'undecided checkout status while hold is live').toMatch(expectedStatusPattern);

        // Advance both clocks past the 1,000 ms deadline so the countdown expires and Reserve re-enables.
        await advance(HOLD_MS + 250);
        expect(liveText(), 'status after countdown expiry').toBe('Hold expired');
        expect(checkoutForms(), 'checkout forms after countdown expiry').toBe(0);
        expect(reserveButton().disabled, 'Reserve enabled after countdown expiry').toBe(false);

        // GA refusal of the first post-expiry Reserve (401 row only): the code-less 409 must
        // not discard the key.
        const refusals = refuseFirstReplay ? 1 : 0;
        if (refuseFirstReplay) {
          await act(async () => { fireEvent.click(reserveButton()); });
          await until(() => keysFor(stub, '/reservations').length === 2, 'refused post-expiry reservation POST');
          const [refusedFirstKey, refusedKey] = keysFor(stub, '/reservations');
          expect(refusedFirstKey).not.toBe('');
          expect(refusedKey, 'TKT-643 retained key after sent checkout').toBe(refusedFirstKey);
          await until(() => !reserveButton().disabled, 'the code-less 409 refusal to settle');
          expect(liveText(), 'status after the code-less 409 refusal').toBe('Quantity unavailable');
          expect(checkoutForms(), 'checkout forms after the code-less 409 refusal').toBe(0);
        }

        // First zero-duration replay: check key retention before waiting for replay UI.
        await act(async () => { fireEvent.click(reserveButton()); });
        await until(() => keysFor(stub, '/reservations').length === 2 + refusals, 'first replay reservation POST');
        const sentFirstKey = keysFor(stub, '/reservations')[0];
        const sentSecondKey = keysFor(stub, '/reservations')[1 + refusals];
        expect(sentFirstKey).not.toBe('');
        expect(sentSecondKey, 'TKT-643 retained key after sent checkout').toBe(sentFirstKey);

        await until(() => !reserveButton().disabled, 'the first zero-duration replay to settle');
        expect(bodiesFor(stub, '/reservations')[1 + refusals], 'first replay sends identical body').toBe(bodiesFor(stub, '/reservations')[0]);
        expect(liveText(), 'status after the first zero-duration replay').toBe('Held for');
        expect(checkoutForms(), 'checkout forms after the first zero-duration replay').toBe(0);
        expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after the first replay').toBeNull();
        expect(countdownRegistrations(setIntervalSpy), 'no new countdown registration after first replay').toBe(1);
        expect(keysFor(stub, '/checkout').length, 'still one checkout POST after first replay').toBe(1);

        // Second zero-duration replay: must STILL carry the original key.
        await act(async () => { fireEvent.click(reserveButton()); });
        await until(() => keysFor(stub, '/reservations').length === 3 + refusals, 'second replay reservation POST');
        const sentThirdKey = keysFor(stub, '/reservations')[2 + refusals];
        expect(sentThirdKey, 'TKT-643 retained key after sent checkout').toBe(sentFirstKey);

        await until(() => !reserveButton().disabled, 'the second zero-duration replay to settle');
        expect(bodiesFor(stub, '/reservations')[2 + refusals], 'second replay sends identical body').toBe(bodiesFor(stub, '/reservations')[0]);
        expect(liveText(), 'status after the second zero-duration replay').toBe('Held for');
        expect(checkoutForms(), 'checkout forms after the second zero-duration replay').toBe(0);
        expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after the second replay').toBeNull();
        expect(countdownRegistrations(setIntervalSpy), 'no new countdown registration after second replay').toBe(1);
        expect(keysFor(stub, '/checkout').length, 'still one checkout POST after second replay').toBe(1);
        const totalReservationPosts = 3 + refusals;
        expect(methodsFor(stub, '/reservations'), 'reservation HTTP methods after the last replay settles').toEqual(
          Array.from({ length: totalReservationPosts }, () => 'POST'),
        );
        expect(keysFor(stub, '/reservations'), 'reservation keys after the last replay settles').toEqual(
          Array.from({ length: totalReservationPosts }, () => sentFirstKey),
        );
        expect(methodsFor(stub, '/checkout'), 'checkout HTTP methods after the last replay settles').toEqual(['POST']);
      } finally {
        setIntervalSpy.mockRestore();
      }
    },
  );

  // TKT-644 (D2-D4). Seated residual proofs: code-less 409s keep the reserve key
  // after an undecided checkout (TKT-505 boundary) and after a lost first response
  // followed by a transient pin failure. Inventory keeps the hold live on that failure
  // and a same-key retry re-pins it (services/inventory/internal/api/server.go,
  // pin_unavailable branch). ADR-031's "releases the hold" wording is stale (TKT-652).
  function seatedResidualFetch(handlers: {
    onFirstKey: (attempt: number) => Promise<Response> | Response;
    onFreshKey: () => Response;
    onCheckout?: () => Promise<Response> | Response;
  }): ReturnType<typeof vi.fn> {
    let firstKey = '';
    let firstKeyAttempts = 0;
    return vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes('/api/catalog/public/seat-maps/')) {
        return new Response(JSON.stringify(seatGeometry()), { status: 200 });
      }
      if (url.includes('/seat-occupancy')) {
        const occupancy = init?.cache === 'no-store'
          ? { ...seatOccupancy(), remaining_capacity: 1, unavailable_seat_identities: [SEAT_IDENTITY] }
          : seatOccupancy();
        return new Response(JSON.stringify(occupancy), { status: 200 });
      }
      if (url.includes('/reservations')) {
        const key = new Headers(init?.headers).get('Idempotency-Key')?.trim() ?? '';
        if (key === '') {
          // Unexpected fixture input: HoldPicker always sends a key. Refuse it before any
          // scenario branch; this body is a test diagnostic, not Commerce's public 400.
          return new Response(
            JSON.stringify({ error: 'test fixture: reservation POST without an Idempotency-Key' }),
            { status: 400 },
          );
        }
        if (!firstKey) {
          firstKey = key;
        }
        if (key === firstKey) {
          firstKeyAttempts += 1;
          return handlers.onFirstKey(firstKeyAttempts);
        }
        return handlers.onFreshKey();
      }
      if (url.includes('/checkout') && handlers.onCheckout) {
        return handlers.onCheckout();
      }
      throw new Error(`unexpected fetch ${url}`);
    });
  }

  function expectSeatedReservationPosts(stub: ReturnType<typeof vi.fn>) {
    expect(methodsFor(stub, '/reservations'), 'reservation HTTP methods').toEqual(['POST', 'POST', 'POST']);
    const bodies = bodiesFor(stub, '/reservations');
    expect(bodies.length, 'reservation POST count').toBe(3);
    expect(bodies[1], 'second reservation POST sends identical body').toBe(bodies[0]);
    expect(bodies[2], 'third reservation POST sends identical body').toBe(bodies[0]);
    expect(JSON.parse(bodies[0]), 'first reservation request body').toEqual({
      organizer_id: ORG,
      ticket_type_id: TT,
      seat_identities: [SEAT_IDENTITY],
    });
  }

  it('keeps the seated reserve key after an undecided checkout and code-less 409', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    const setIntervalSpy = vi.spyOn(window, 'setInterval');
    try {
      const baseTime = Date.parse(SERVER_TIME);
      const originalExpiry = new Date(baseTime + HOLD_MS).toISOString();
      const freshServerTime = new Date(baseTime + 1_250).toISOString();
      const freshExpiry = new Date(baseTime + 11_250).toISOString();

      const stub = seatedResidualFetch({
        onFirstKey: (attempt) => (
          attempt === 1
            ? reservationCreated(originalExpiry, { seats: [SEAT_IDENTITY] })
            : new Response(JSON.stringify({ error: 'inventory unavailable' }), { status: 409 })
        ),
        onFreshKey: () => reservationCreated(freshExpiry, {
          server_time: freshServerTime,
          reservation_id: RESERVATION_2,
          hold_id: HOLD_2,
          seats: [SEAT_IDENTITY],
        }),
        onCheckout: () => new Response(
          JSON.stringify({ error: 'the payment outcome is unknown; it is being checked' }),
          { status: 503, headers: { 'content-type': 'application/json' } },
        ),
      });

      mountSeated(stub);
      await until(
        () => screen.queryByRole('button', { name: /Stalls, row A, seat 1, Available/ }) !== null,
        'available seat 1 button',
      );
      await act(async () => {
        fireEvent.click(screen.getByRole('button', { name: /Stalls, row A, seat 1, Available/ }));
      });
      await until(() => !reserveSeats().disabled, 'Reserve seats enabled');

      await act(async () => { fireEvent.click(reserveSeats()); });
      await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'first live Pay button');
      expect(countdownRegistrations(setIntervalSpy), '250 ms countdown registrations after live hold').toBe(1);

      const payButton = () => screen.getByRole('button', { name: /^Pay / }) as HTMLButtonElement;
      await act(async () => { fireEvent.click(payButton()); });
      await until(
        () => keysFor(stub, '/checkout').length === 1 && !payButton().disabled,
        'the undecided checkout response',
      );
      const sentCheckoutKeys = keysFor(stub, '/checkout');
      expect(sentCheckoutKeys.length, 'checkout POST count').toBe(1);
      expect(methodsFor(stub, '/checkout'), 'checkout HTTP methods').toEqual(['POST']);
      expect(sentCheckoutKeys[0], 'checkout Idempotency-Key is nonempty').not.toBe('');
      expect(
        (JSON.parse(bodiesFor(stub, '/checkout')[0]) as { reservation_id: string }).reservation_id,
        'checkout targets original reservation',
      ).toBe(RESERVATION);
      expect(liveText(), 'undecided checkout status while hold is live').toMatch(
        /^Payment status is being checked \d+s$/,
      );

      await advance(HOLD_MS + 250);
      expect(liveText(), 'status after countdown expiry').toBe('Hold expired');
      expect(checkoutForms(), 'checkout forms after countdown expiry').toBe(0);
      expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after countdown expiry').toBeNull();
      expect(reserveSeats().disabled, 'Reserve seats enabled after countdown expiry').toBe(false);

      await act(async () => { fireEvent.click(reserveSeats()); });
      await until(
        () => keysFor(stub, '/reservations').length === 2 && !reserveSeats().disabled,
        'first code-less 409 refusal to settle',
      );
      expect(liveText(), 'status after first code-less 409').toBe('Quantity unavailable');
      expect(checkoutForms(), 'checkout forms after first code-less 409').toBe(0);
      expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after first code-less 409').toBeNull();
      expect(reserveSeats().disabled, 'Reserve seats enabled after first code-less 409').toBe(false);

      await act(async () => { fireEvent.click(reserveSeats()); });
      await until(() => keysFor(stub, '/reservations').length === 3, 'third seated reservation POST');
      const sentKeys = keysFor(stub, '/reservations');
      expect(sentKeys[0], 'first reserve key is nonempty').not.toBe('');
      expect(sentKeys, 'TKT-644 retains the key after undecided checkout refusal').toEqual([
        sentKeys[0],
        sentKeys[0],
        sentKeys[0],
      ]);

      await until(() => !reserveSeats().disabled, 'second code-less 409 refusal to settle');
      expectSeatedReservationPosts(stub);
      expect(liveText(), 'status after second code-less 409').toBe('Quantity unavailable');
      expect(checkoutForms(), 'checkout forms after second code-less 409').toBe(0);
      expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after second code-less 409').toBeNull();
      expect(reserveSeats().disabled, 'Reserve seats enabled after second code-less 409').toBe(false);
      expect(keysFor(stub, '/checkout').length, 'checkout POST count total').toBe(1);
      expect(countdownRegistrations(setIntervalSpy), '250 ms countdown registrations total').toBe(1);
    } finally {
      setIntervalSpy.mockRestore();
    }
  });

  it('recovers the original seated hold after a lost response and transient pin refusal', async () => {
    const baseTime = Date.parse(SERVER_TIME);
    const liveExpiry = new Date(baseTime + 10 * 60_000).toISOString();
    const recoveryServerTime = new Date(baseTime + 2_000).toISOString();

    const stub = seatedResidualFetch({
      onFirstKey: (attempt) => {
        if (attempt === 1) throw new TypeError('network');
        if (attempt === 2) {
          return new Response(JSON.stringify({ error: 'inventory unavailable' }), { status: 409 });
        }
        return reservationCreated(liveExpiry, {
          server_time: recoveryServerTime,
          seats: [SEAT_IDENTITY],
        });
      },
      onFreshKey: () => new Response(
        JSON.stringify({
          error: 'one or more of the requested seats are no longer available',
          code: 'seat_taken',
          seat_identities: [SEAT_IDENTITY],
        }),
        { status: 409 },
      ),
    });

    await selectAndReserve(stub);
    await waitFor(() => {
      expect(liveText()).toBe('Service unavailable');
      expect(reserveSeats().disabled).toBe(false);
    });
    expect(checkoutForms(), 'checkout forms after lost first response').toBe(0);
    expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after lost first response').toBeNull();

    fireEvent.click(reserveSeats());
    await waitFor(() => {
      expect(keysFor(stub, '/reservations').length).toBe(2);
      expect(liveText()).toBe('Quantity unavailable');
      expect(reserveSeats().disabled).toBe(false);
    });
    expect(checkoutForms(), 'checkout forms after transient pin refusal').toBe(0);
    expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after transient pin refusal').toBeNull();

    fireEvent.click(reserveSeats());
    await waitFor(() => {
      expect(checkoutForms() === 1 || liveText() === 'No longer available: Stalls/A/1').toBe(true);
    });

    expect(liveText(), 'TKT-644 repin restores Pay').toMatch(/^Held for \d+s$/);
    expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay visible after recovered hold').not.toBeNull();
    expect(checkoutForms(), 'checkout forms after recovered hold').toBe(1);

    expectSeatedReservationPosts(stub);
    const sentKeys = keysFor(stub, '/reservations');
    expect(sentKeys[0], 'first reserve key is nonempty').not.toBe('');
    expect(sentKeys, 'original key retained across lost response and transient pin refusal').toEqual([
      sentKeys[0],
      sentKeys[0],
      sentKeys[0],
    ]);
    expect(keysFor(stub, '/checkout').length, 'checkout POST count').toBe(0);
  });

  // TKT-654 (D4, D5). Commerce answers a seated replay of a spent claim (elapsed,
  // released or already expired) with 409 {error, code: "hold_spent"}. The island
  // retires the reserve key on that exact code only, and only when no checkout request
  // was sent for the reservation. It sends no request on its own: the next Reserve
  // press mints a fresh key. Every other refusal keeps the key.
  const HOLD_SPENT = { error: 'the hold for this reservation has ended', code: 'hold_spent' };
  const holdSpentResponse = (status = 409) => new Response(JSON.stringify(HOLD_SPENT), { status });
  const lostFirstResponses = [
    ['a thrown first POST', 'Service unavailable', (): Response => { throw new TypeError('network'); }],
    ['a 502 first POST', 'Quantity unavailable', (): Response => new Response(
      JSON.stringify({ error: 'bad gateway' }),
      { status: 502 },
    )],
  ] as const;

  it.each(lostFirstResponses)(
    'retires the seated reserve key on hold_spent after %s',
    async (_name, firstStatus, lostFirst) => {
      const liveExpiry = new Date(Date.parse(SERVER_TIME) + 10 * 60_000).toISOString();
      const stub = seatedResidualFetch({
        onFirstKey: (attempt) => {
          if (attempt === 1) return lostFirst();
          if (attempt === 2) return holdSpentResponse();
          // Reached only when the island keeps the spent key: a code-less refusal, so
          // the test fails on the missing Pay button and on the repeated key.
          return new Response(JSON.stringify({ error: 'inventory unavailable' }), { status: 409 });
        },
        onFreshKey: () => reservationCreated(liveExpiry, {
          reservation_id: RESERVATION_2,
          hold_id: HOLD_2,
          seats: [SEAT_IDENTITY],
        }),
      });

      await selectAndReserve(stub);
      await waitFor(() => {
        expect(liveText()).toBe(firstStatus);
        expect(reserveSeats().disabled).toBe(false);
      });
      expect(checkoutForms(), 'checkout forms after the lost first response').toBe(0);

      fireEvent.click(reserveSeats());
      await waitFor(() => {
        expect(keysFor(stub, '/reservations').length).toBe(2);
        expect(liveText()).toBe('Hold expired');
        expect(reserveSeats().disabled).toBe(false);
      });
      expect(checkoutForms(), 'checkout forms after hold_spent').toBe(0);
      expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay absent after hold_spent').toBeNull();
      const keysAfterSpent = keysFor(stub, '/reservations');
      expect(keysAfterSpent[1], 'the hold_spent replay used the first key').toBe(keysAfterSpent[0]);
      await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
      expect(keysFor(stub, '/reservations').length, 'no automatic reservation POST after hold_spent').toBe(2);

      fireEvent.click(reserveSeats());
      await waitFor(() => expect(checkoutForms()).toBe(1));
      expect(liveText(), 'status of the fresh-key hold').toMatch(/^Held for \d+s$/);
      expect(screen.queryByRole('button', { name: /^Pay / }), 'Pay visible after the fresh-key hold').not.toBeNull();
      expectSeatedReservationPosts(stub);
      const sentKeys = keysFor(stub, '/reservations');
      expect(sentKeys[0], 'first reserve key is nonempty').not.toBe('');
      expect(sentKeys[2], 'fresh reserve key is nonempty').not.toBe('');
      expect(sentKeys[2], 'fresh key differs from the first key').not.toBe(sentKeys[0]);
      expect(sentKeys[2], 'fresh key differs from the second key').not.toBe(sentKeys[1]);
      expect(keysFor(stub, '/checkout').length, 'checkout POST count').toBe(0);
    },
  );

  it('keeps the seated reserve key on hold_spent after an undecided checkout', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    const setIntervalSpy = vi.spyOn(window, 'setInterval');
    try {
      const baseTime = Date.parse(SERVER_TIME);
      const originalExpiry = new Date(baseTime + HOLD_MS).toISOString();
      const freshServerTime = new Date(baseTime + 1_250).toISOString();
      const freshExpiry = new Date(baseTime + 11_250).toISOString();

      const stub = seatedResidualFetch({
        onFirstKey: (attempt) => (
          attempt === 1
            ? reservationCreated(originalExpiry, { seats: [SEAT_IDENTITY] })
            : holdSpentResponse()
        ),
        // Reached only when the island retires the key after a sent checkout: a live
        // hold, so the test fails on the rotated key and on the Pay form.
        onFreshKey: () => reservationCreated(freshExpiry, {
          server_time: freshServerTime,
          reservation_id: RESERVATION_2,
          hold_id: HOLD_2,
          seats: [SEAT_IDENTITY],
        }),
        onCheckout: () => new Response(
          JSON.stringify({ error: 'the payment outcome is unknown; it is being checked' }),
          { status: 503, headers: { 'content-type': 'application/json' } },
        ),
      });

      mountSeated(stub);
      await until(
        () => screen.queryByRole('button', { name: /Stalls, row A, seat 1, Available/ }) !== null,
        'available seat 1 button',
      );
      await act(async () => {
        fireEvent.click(screen.getByRole('button', { name: /Stalls, row A, seat 1, Available/ }));
      });
      await until(() => !reserveSeats().disabled, 'Reserve seats enabled');

      await act(async () => { fireEvent.click(reserveSeats()); });
      await until(() => screen.queryByRole('button', { name: /^Pay / }) !== null, 'first live Pay button');

      const payButton = () => screen.getByRole('button', { name: /^Pay / }) as HTMLButtonElement;
      await act(async () => { fireEvent.click(payButton()); });
      await until(
        () => keysFor(stub, '/checkout').length === 1 && !payButton().disabled,
        'the undecided checkout response',
      );
      expect(
        (JSON.parse(bodiesFor(stub, '/checkout')[0]) as { reservation_id: string }).reservation_id,
        'checkout targets original reservation',
      ).toBe(RESERVATION);

      await advance(HOLD_MS + 250);
      expect(liveText(), 'status after countdown expiry').toBe('Hold expired');
      expect(reserveSeats().disabled, 'Reserve seats enabled after countdown expiry').toBe(false);

      await act(async () => { fireEvent.click(reserveSeats()); });
      await until(
        () => keysFor(stub, '/reservations').length === 2 && !reserveSeats().disabled,
        'the hold_spent refusal to settle',
      );
      expect(liveText(), 'hold_spent after a sent checkout keeps the neutral refusal').toBe('Quantity unavailable');
      expect(checkoutForms(), 'checkout forms after hold_spent').toBe(0);
      expect(reserveSeats().disabled, 'Reserve seats enabled after hold_spent').toBe(false);

      await act(async () => { fireEvent.click(reserveSeats()); });
      await until(() => keysFor(stub, '/reservations').length === 3, 'third seated reservation POST');
      await until(() => !reserveSeats().disabled, 'the second hold_spent refusal to settle');
      const sentKeys = keysFor(stub, '/reservations');
      expect(sentKeys[0], 'first reserve key is nonempty').not.toBe('');
      expect(sentKeys, 'the key stays after a sent checkout (TKT-505)').toEqual([
        sentKeys[0],
        sentKeys[0],
        sentKeys[0],
      ]);
      expectSeatedReservationPosts(stub);
      expect(liveText(), 'status after the second hold_spent').toBe('Quantity unavailable');
      expect(checkoutForms(), 'checkout forms after the second hold_spent').toBe(0);
      expect(keysFor(stub, '/checkout').length, 'checkout POST count total').toBe(1);
    } finally {
      setIntervalSpy.mockRestore();
    }
  });

  it.each([
    ['a code-less 409', JSON.stringify({ error: 'inventory unavailable' }), 409],
    ['the code in another case', JSON.stringify({ ...HOLD_SPENT, code: 'HOLD_SPENT' }), 409],
    ['the code with padding', JSON.stringify({ ...HOLD_SPENT, code: 'hold_spent ' }), 409],
    ['the code without an error string', JSON.stringify({ code: 'hold_spent' }), 409],
    ['an error of another type', JSON.stringify({ error: 7, code: 'hold_spent' }), 409],
    ['a body that is not JSON', 'hold_spent', 409],
    ['the code on another status', JSON.stringify(HOLD_SPENT), 400],
  ])('keeps the seated reserve key for %s after a lost first response', async (_name, body, status) => {
    const liveExpiry = new Date(Date.parse(SERVER_TIME) + 10 * 60_000).toISOString();
    const stub = seatedResidualFetch({
      onFirstKey: (attempt) => {
        if (attempt === 1) throw new TypeError('network');
        return new Response(body, { status });
      },
      // Reached only when the island retires the key: a live hold, so the test fails on
      // the rotated key and on the Pay form.
      onFreshKey: () => reservationCreated(liveExpiry, {
        reservation_id: RESERVATION_2,
        hold_id: HOLD_2,
        seats: [SEAT_IDENTITY],
      }),
    });

    await selectAndReserve(stub);
    await waitFor(() => {
      expect(liveText()).toBe('Service unavailable');
      expect(reserveSeats().disabled).toBe(false);
    });

    fireEvent.click(reserveSeats());
    await waitFor(() => {
      expect(keysFor(stub, '/reservations').length).toBe(2);
      expect(reserveSeats().disabled).toBe(false);
    });
    expect(liveText(), 'a refusal that is not an exact hold_spent keeps the neutral status').toBe('Quantity unavailable');

    fireEvent.click(reserveSeats());
    await waitFor(() => {
      expect(keysFor(stub, '/reservations').length).toBe(3);
      expect(reserveSeats().disabled).toBe(false);
    });
    expect(liveText(), 'status after the third POST').toBe('Quantity unavailable');
    expect(checkoutForms(), 'checkout forms after the third POST').toBe(0);
    expectSeatedReservationPosts(stub);
    const sentKeys = keysFor(stub, '/reservations');
    expect(sentKeys[0], 'first reserve key is nonempty').not.toBe('');
    expect(sentKeys, 'the key stays on a refusal that is not an exact hold_spent').toEqual([
      sentKeys[0],
      sentKeys[0],
      sentKeys[0],
    ]);
  });

  it('keeps the GA reserve key and the neutral refusal on a GA 409 hold_spent', async () => {
    let attempt = 0;
    const stub = vi.fn(async (input: RequestInfo | URL) => {
      if (!String(input).includes('/reservations')) throw new Error(`unexpected fetch ${String(input)}`);
      attempt += 1;
      if (attempt === 1) throw new TypeError('network');
      if (attempt === 2) return holdSpentResponse();
      return new Response(JSON.stringify({ error: 'inventory unavailable' }), { status: 409 });
    });
    mountGA(stub);

    fireEvent.click(reserveButton());
    await waitFor(() => {
      expect(liveText()).toBe('Service unavailable');
      expect(reserveButton().disabled).toBe(false);
    });

    fireEvent.click(reserveButton());
    await waitFor(() => {
      expect(keysFor(stub, '/reservations').length).toBe(2);
      expect(reserveButton().disabled).toBe(false);
    });
    expect(liveText(), 'a GA hold_spent keeps the neutral refusal').toBe('Quantity unavailable');
    expect(checkoutForms(), 'checkout forms after a GA hold_spent').toBe(0);

    fireEvent.click(reserveButton());
    await waitFor(() => {
      expect(keysFor(stub, '/reservations').length).toBe(3);
      expect(reserveButton().disabled).toBe(false);
    });
    const sentKeys = keysFor(stub, '/reservations');
    expect(sentKeys[0], 'first GA reserve key is nonempty').not.toBe('');
    expect(sentKeys, 'the GA key stays on hold_spent').toEqual([sentKeys[0], sentKeys[0], sentKeys[0]]);
  });

  // TKT-646 (adapted for TKT-643 D6). Shared request exclusivity stops two Reserve clicks
  // in one act from overlapping, so a duplicate expired replay for a key with a sent
  // undecided checkout (A) cannot run in parallel and later overwrite a newer live hold (B)
  // or its Pay form.
  it('keeps the newer Pay form when a duplicate expired replay would arrive late', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    const baseTime = Date.parse(SERVER_TIME);
    const originalExpiry = new Date(baseTime + HOLD_MS).toISOString();
    const holdBServerTime = new Date(baseTime + 3_000).toISOString();
    const holdBExpiry = new Date(baseTime + 13_000).toISOString();

    let resolveReplay1: (response: Response) => void = () => {};
    let resolveReplay2: (response: Response) => void = () => {};
    const replay1Pending = new Promise<Response>((resolve) => { resolveReplay1 = resolve; });
    const replay2Pending = new Promise<Response>((resolve) => { resolveReplay2 = resolve; });

    let qty1Calls = 0;
    const stub = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes('/checkout')) {
        return new Response(
          JSON.stringify({ error: 'the payment outcome is unknown; it is being checked' }),
          { status: 503, headers: { 'content-type': 'application/json' } },
        );
      }
      const payload = JSON.parse(String(init?.body)) as { quantity: number };
      if (payload.quantity === 1) {
        qty1Calls += 1;
        if (qty1Calls === 1) return reservationCreated(originalExpiry);
        if (qty1Calls === 2) return replay1Pending;
        if (qty1Calls === 3) return replay2Pending;
        throw new Error(`unexpected qty=1 reserve call #${qty1Calls}`);
      }
      if (payload.quantity === 2) {
        return reservationCreated(holdBExpiry, {
          server_time: holdBServerTime,
          reservation_id: RESERVATION_2,
          hold_id: HOLD_2,
          amount: 5000,
        });
      }
      throw new Error(`unexpected quantity ${payload.quantity}`);
    });
    mountGA(stub);

    // Expose Pay for short hold A (qty=1, €25.00), send an undecided 503 checkout so A's
    // reserve key stays bound across expiry, then expire A with the fake clock.
    await act(async () => { fireEvent.click(reserveButton()); });
    await until(() => screen.queryByRole('button', { name: 'Pay €25.00' }) !== null, 'hold A Pay button');

    const payButton = () => screen.getByRole('button', { name: 'Pay €25.00' }) as HTMLButtonElement;
    await act(async () => { fireEvent.click(payButton()); });
    await until(
      () => keysFor(stub, '/checkout').length === 1 && !payButton().disabled,
      'hold A undecided checkout response',
    );
    expect(liveText(), 'hold A undecided checkout status before expiry').toMatch(
      /^Payment status is being checked \d+s$/,
    );

    await advance(HOLD_MS + 250);
    expect(liveText(), 'status after hold A expires').toBe('Hold expired');
    expect(checkoutForms(), 'checkout forms after hold A expires').toBe(0);
    expect(reserveButton().disabled, 'Reserve enabled after hold A expires').toBe(false);

    // Click Reserve twice in one act to replay A. Soft assertion lets base and mutant
    // runs continue through hold B to the late-replay stale-write check below.
    await act(async () => {
      fireEvent.click(reserveButton());
      fireEvent.click(reserveButton());
    });
    const countAfterDoubleClick = keysFor(stub, '/reservations').length;
    expect.soft(countAfterDoubleClick, 'total POSTs after double-clicking Reserve to replay A').toBe(2);

    // While the first replay is pending, Quantity and Reserve stay disabled (TKT-653).
    const quantity = screen.getByLabelText('Quantity') as HTMLInputElement;
    expect(quantity.disabled, 'Quantity stays disabled while replay is pending').toBe(true);
    expect(reserveButton().disabled, 'Reserve stays disabled while replay is pending').toBe(true);

    // Settle the first replay with A's original IDs and expiry and a later server_time.
    await act(async () => {
      resolveReplay1(reservationCreated(originalExpiry, {
        server_time: new Date(baseTime + 2_000).toISOString(),
      }));
      for (let turn = 0; turn < 3; turn += 1) await realTurn();
    });
    await until(() => !reserveButton().disabled, 'Reserve re-enabled after replay 1 settles');
    expect(quantity.disabled, 'Quantity re-enabled after replay 1 settles').toBe(false);

    // Change quantity to 2 after replay 1 settles: changing quantity sends no reserve POST.
    await act(async () => {
      fireEvent.change(quantity, { target: { value: '2' } });
    });
    expect(keysFor(stub, '/reservations').length, 'changing quantity sends no reserve POST').toBe(countAfterDoubleClick);

    // Submit quantity 2 after settlement; wait for hold B through the DOM rather than POST count.
    await act(async () => { fireEvent.click(reserveButton()); });
    await until(() => screen.queryByRole('button', { name: 'Pay €50.00' }) !== null, 'hold B Pay button');
    expect(liveText(), 'hold B countdown status before late duplicate barrier').toBe('Held for 10s');

    const keys = keysFor(stub, '/reservations');
    const bodies = bodiesFor(stub, '/reservations');
    const keyA = keys[0];
    const replayKey = keys[1];
    const keyB = keys[keys.length - 1];
    expect((JSON.parse(bodies[0]) as { quantity: number }).quantity, 'hold A request quantity').toBe(1);
    expect((JSON.parse(bodies[1]) as { quantity: number }).quantity, 'hold A replay request quantity').toBe(1);
    expect((JSON.parse(bodies[bodies.length - 1]) as { quantity: number }).quantity, 'hold B request quantity').toBe(2);
    expect(keyA).not.toBe('');
    expect(replayKey, 'hold A replay reuses hold A key').toBe(keyA);
    expect(keyB).not.toBe('');
    expect(keyB, 'hold B mints a fresh key').not.toBe(keyA);

    // Release the deferred duplicate A response after B renders and drain the act turn barrier.
    await act(async () => {
      resolveReplay2(reservationCreated(originalExpiry, {
        server_time: new Date(baseTime + 4_000).toISOString(),
      }));
      for (let turn = 0; turn < 3; turn += 1) await realTurn();
    });

    expect.soft(liveText(), 'hold B countdown status after late duplicate replay').toBe('Held for 10s');
    expect.soft(checkoutForms(), 'hold B checkout form count after late duplicate replay').toBe(1);
    expect.soft(screen.queryByRole('button', { name: 'Pay €50.00' }), 'hold B Pay button after late duplicate replay').not.toBeNull();
    expect(reserveButton().disabled, 'Reserve stays disabled for hold B after late duplicate replay').toBe(true);
  });
});
