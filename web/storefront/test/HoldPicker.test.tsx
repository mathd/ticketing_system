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
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(1));

    fireEvent.change(screen.getByLabelText('Quantity'), { target: { value: '3' } });
    fireEvent.click(screen.getByRole('button', { name: 'Reserve' }));
    await waitFor(() => expect(keysFor(stub, '/reservations').length).toBe(2));

    const [first, second] = keysFor(stub, '/reservations');
    expect(second).not.toBe(first);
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

  function shortHold() {
    const serverTime = Date.parse('2026-08-03T12:00:00Z');
    return heldReservation({ expires_at: new Date(serverTime + HOLD_MS).toISOString() });
  }

  function purchaseFetch(checkoutResponse: () => Response | Promise<Response>): ReturnType<typeof vi.fn> {
    return vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/reservations')) return new Response(JSON.stringify(shortHold()), { status: 200 });
      if (url.includes('/checkout')) return checkoutResponse();
      throw new Error(`unexpected fetch ${url}`);
    });
  }

  const realTurn = () => new Promise<void>((resolve) => setImmediate(resolve));

  // Fake the clocks BEFORE Reserve: the component sets its deadline from performance.now().
  async function reserveAndPay(locale: 'en' | 'fr', checkoutResponse: () => Response | Promise<Response>) {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] });
    vi.stubGlobal('fetch', purchaseFetch(checkoutResponse));
    render(<HoldPicker organizerId={ORG} ticketTypeId={TT} locale={locale} />);
    const labels = LABELS[locale];
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: labels.reserve })); });
    await until(() => screen.queryByRole('button', { name: labels.pay }) !== null, 'the Pay button');
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: labels.pay })); });
  }

  async function confirmed(locale: 'en' | 'fr') {
    const labels = LABELS[locale];
    await reserveAndPay(locale, () => new Response(JSON.stringify(COMPLETED), { status: 200 }));
    await until(() => screen.queryByRole('link', { name: labels.tickets }) !== null, 'the ticket link');
    expect(liveText()).toBe(labels.confirmed);
    expect(checkoutForms()).toBe(0);
    return labels;
  }

  afterEach(() => {
    // Unmount first, so no interval of the faked clock outlives the test.
    cleanup();
    vi.useRealTimers();
  });

  it.each(['en', 'fr'] as const)(
    'keeps the exact confirmation and no checkout form past countdown ticks and the old deadline (%s)',
    async (locale) => {
      const labels = await confirmed(locale);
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
    await confirmed('en');
    const reserve = () => screen.getByRole('button', { name: 'Reserve' }) as HTMLButtonElement;
    expect.soft(reserve().disabled, 'Reserve right after confirmation').toBe(true);

    await advance(1_250);
    expect.soft(reserve().disabled, 'Reserve past the old hold deadline').toBe(true);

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
  const RELEASED = { order_id: ORDER, status: 'timeout', replay: false, error: 'payment timed out' };
  const HOLD_MS = 1_000;

  function shortHold() {
    const serverTime = Date.parse('2026-08-03T12:00:00Z');
    return heldReservation({ expires_at: new Date(serverTime + HOLD_MS).toISOString() });
  }

  function purchaseFetch(
    checkout: () => Response | Promise<Response>,
    hold: () => Record<string, unknown> = () => heldReservation(),
  ): ReturnType<typeof vi.fn> {
    return vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/reservations')) return new Response(JSON.stringify(hold()), { status: 201 });
      if (url.includes('/checkout')) return checkout();
      throw new Error(`unexpected fetch ${url}`);
    });
  }

  /** Every request body sent to a given path, in order. */
  function bodiesFor(stub: ReturnType<typeof vi.fn>, path: string): string[] {
    return stub.mock.calls
      .filter(([url]) => String(url).includes(path))
      .map(([, init]) => String((init as RequestInit).body));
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
  const DECLINED = 'Payment declined — try again';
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
        return heldReservation({ expires_at: new Date(serverTime + ms).toISOString() });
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
