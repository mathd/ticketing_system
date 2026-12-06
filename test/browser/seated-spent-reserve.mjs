// TKT-654: a seated Reserve whose first response is lost, and whose claim is then spent,
// gets 409 `hold_spent` from the real Commerce on the same-key retry. The island shows
// `Hold expired` and retires the key, and the next Reserve press sends a fresh key and
// gets a real live hold for the same seat.
//
// The spec publishes a seated performance through the gateway Catalog API, with the
// stack's staff-write credential read from the Back Office container configuration (no
// value goes on a command line or into the output) and an organizer assertion from a
// real staff sign-in.
//
// The first reservation POST goes to Commerce through route.fetch(), so the real hold
// is taken. The spec then expires that claim in the Inventory database and fulfills the
// page with a 502, so the browser never sees the 201. The expiry runs inside the route
// handler, right after the real 201, to narrow the race with the seat map's 5-second
// occupancy poll. It does not remove that race, so the spec checks that the seat is
// still selected and Reserve is enabled before the same-key press.

import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { chromium } from 'playwright-core';
import { ORGANIZER, provisionAdmin, resultRecorder, sql } from './lib/support.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const PG = process.env.POSTGRES_CONTAINER;
const CATALOG = process.env.CATALOG_CONTAINER;
const BACKOFFICE = process.env.BACKOFFICE_CONTAINER;
if (!PG || !CATALOG || !BACKOFFICE) {
  throw new Error('POSTGRES_CONTAINER, CATALOG_CONTAINER or BACKOFFICE_CONTAINER is unset. Run this spec through ./scripts/browser.sh');
}

const READY_MS = 30_000;
// The venue GA capacity. Seat occupancy reports it as remaining_capacity, a coarse
// ceiling and not a seat count (ADR-031).
const GA_CAPACITY = 50;
const SEAT = 'Stalls/A/1';
// Unavailable is included so that, if the occupancy poll marks the seat taken, the
// check below reads its label at once instead of waiting for the locator timeout.
const SEAT_BUTTON = /^Stalls, row A, seat 1, (Available|Selected|Unavailable)$/;
const stamp = Date.now();
const identifier = `seated-spent-${stamp}@example.test`;
const password = 'correct horse battery staple';
const startsAt = new Date(Date.now() + 90 * 24 * 60 * 60 * 1000).toISOString();
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const recorder = resultRecorder('seated spent reserve browser spec');
const { check } = recorder;

function staffWriteToken() {
  const env = JSON.parse(
    execFileSync('docker', ['inspect', '--format', '{{json .Config.Env}}', BACKOFFICE], { encoding: 'utf8' }),
  );
  const entry = env.find((value) => value.startsWith('CATALOG_STAFF_WRITE_TOKEN='));
  const token = entry?.slice('CATALOG_STAFF_WRITE_TOKEN='.length);
  if (!token) throw new Error('the stack Back Office has no CATALOG_STAFF_WRITE_TOKEN');
  return token;
}

async function catalogPost(headers, path, body, { create = true } = {}) {
  const response = await fetch(`${BASE}/api/catalog${path}`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...headers,
      ...(create ? { 'Idempotency-Key': randomUUID() } : {}),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await response.text();
  const want = create ? 201 : 200;
  if (response.status !== want) throw new Error(`POST /api/catalog${path}: ${response.status} ${text}`);
  return text ? JSON.parse(text) : {};
}

async function publishSeatedPerformance() {
  const token = staffWriteToken();
  const auth = await fetch(`${BASE}/api/catalog/staff/authenticate`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-Catalog-Staff-Write-Token': token },
    body: JSON.stringify({ identifier, password }),
  });
  if (auth.status !== 200) throw new Error(`staff authenticate: ${auth.status}`);
  const { organizer_assertion: assertion } = await auth.json();
  const headers = { 'X-Catalog-Staff-Write-Token': token, 'X-Catalog-Organizer-Assertion': assertion };

  const venue = await catalogPost(headers, '/venues', { name: `Spent hold venue ${stamp}`, ga_capacity: GA_CAPACITY });
  const event = await catalogPost(headers, '/events', {
    name: { en: `Spent hold ${stamp}`, fr: `Réservation épuisée ${stamp}` },
  });
  const map = await catalogPost(headers, `/venues/${venue.id}/seat-maps`, { name: 'Stalls' });
  const section = await catalogPost(headers, `/seat-maps/${map.id}/sections`, { name: 'Stalls', position: 1 });
  const row = await catalogPost(headers, `/seat-maps/${map.id}/rows`, { section_id: section.id, label: 'A', position: 1 });
  for (let i = 1; i <= 3; i += 1) {
    await catalogPost(headers, `/seat-maps/${map.id}/seats`, { row_id: row.id, label: String(i), position: i });
  }
  await catalogPost(headers, `/seat-maps/${map.id}/publish`, undefined, { create: false });
  const performance = await catalogPost(headers, '/performances', {
    event_id: event.id, venue_id: venue.id, starts_at: startsAt, timezone: 'UTC', seat_map_id: map.id,
  });
  await catalogPost(headers, '/ticket-types', {
    performance_id: performance.id,
    name: { en: 'Seat', fr: 'Place' },
    price: { amount: 3000, currency: 'EUR' },
  });
  await catalogPost(headers, `/performances/${performance.id}/publish`, undefined, { create: false });
  return { eventId: event.id, performanceId: performance.id };
}

async function waitForSeatedPool(performanceId) {
  const deadline = Date.now() + READY_MS;
  let last = '';
  while (Date.now() < deadline) {
    const response = await fetch(
      `${BASE}/api/inventory/slots/${performanceId}/seat-occupancy?organizer_id=${ORGANIZER}`,
      { cache: 'no-store' },
    );
    last = `${response.status} ${await response.text()}`;
    if (response.status === 200) {
      const body = JSON.parse(last.slice(4));
      if (
        body.offering_status === 'open' &&
        body.remaining_capacity === GA_CAPACITY &&
        Array.isArray(body.unavailable_seat_identities) &&
        body.unavailable_seat_identities.length === 0
      ) return;
    }
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  throw new Error(`the seated pool never opened with no unavailable seat: ${last}`);
}

async function waitForEventPage(eventId) {
  const deadline = Date.now() + READY_MS;
  let status = 0;
  while (Date.now() < deadline) {
    const response = await fetch(`${BASE}/en/events/${eventId}`);
    status = response.status;
    if (status === 200 && (await response.text()).includes('Reserve seats')) return;
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  throw new Error(`the event page never rendered the seated picker: last status ${status}`);
}

provisionAdmin(CATALOG, identifier, password);
const browser = await chromium.launch({ channel: 'chrome' });

try {
  const { eventId, performanceId } = await publishSeatedPerformance();
  await waitForSeatedPool(performanceId);
  await waitForEventPage(eventId);

  const context = await browser.newContext({ baseURL: BASE });
  const page = await context.newPage();
  const baseOrigin = new URL(BASE).origin;
  const recorded = [];
  let upstreamFirstStatus = 0;
  let expiredRows = '';

  await page.route(
    (url) => url.origin === baseOrigin && url.pathname === '/api/commerce/reservations',
    async (route) => {
      const request = route.request();
      if (request.method() !== 'POST') {
        await route.continue();
        return;
      }
      const key = request.headers()['idempotency-key'] ?? '';
      recorded.push({ key, body: request.postData() ?? '' });
      if (recorded.length !== 1) {
        await route.continue();
        return;
      }
      // The real hold is taken, then spent, and the page sees a lost response.
      const upstream = await route.fetch();
      upstreamFirstStatus = upstream.status();
      if (UUID.test(key)) {
        expiredRows = sql(PG, 'inventory', `WITH u AS (UPDATE claims SET expires_at=now()-interval '1 second'
          WHERE organizer_id='${ORGANIZER}' AND idempotency_key='${key}' RETURNING id) SELECT count(*) FROM u`);
      }
      await route.fulfill({ status: 502, contentType: 'application/json', body: JSON.stringify({ error: 'bad gateway' }) });
    },
  );

  const reservationResponse = () => page.waitForResponse((response) =>
    response.request().method() === 'POST' &&
    new URL(response.url()).origin === baseOrigin &&
    new URL(response.url()).pathname === '/api/commerce/reservations');
  const status = page.locator('span[aria-live="polite"]');
  const statusText = async () => (await status.innerText()).trim();
  const reserve = page.getByRole('button', { name: 'Reserve seats', exact: true });
  const pay = page.getByRole('button', { name: /^Pay / });
  const seat = page.getByRole('button', { name: SEAT_BUTTON });

  // Wait for an occupancy read right before the selection, so the next routine poll is
  // about 5 seconds away when the first Reserve press runs.
  const occupancyRead = page.waitForResponse((response) =>
    new URL(response.url()).pathname === `/api/inventory/slots/${performanceId}/seat-occupancy` &&
    response.status() === 200);
  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  await occupancyRead;
  await page.getByRole('button', { name: 'Stalls, row A, seat 1, Available', exact: true }).click();
  await page.getByRole('button', { name: 'Stalls, row A, seat 1, Selected', exact: true }).waitFor();
  await reserve.waitFor({ state: 'visible' });
  await page.waitForFunction(() => {
    const button = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Reserve seats');
    return button !== undefined && !button.disabled;
  });

  // Press 1: the response is lost.
  const [first] = await Promise.all([reservationResponse(), reserve.click()]);
  check('first Reserve: the page sees the 502', first.status() === 502, `${first.status()}`);
  check('first Reserve: real Commerce took the hold (201)', upstreamFirstStatus === 201, `${upstreamFirstStatus}`);
  check('first Reserve: the key is a UUID', UUID.test(recorded[0]?.key ?? ''), JSON.stringify(recorded[0]?.key));
  check('first Reserve: exactly one claim was expired in Inventory', expiredRows === '1', JSON.stringify(expiredRows));
  await page.waitForFunction(() => document.querySelector('span[aria-live="polite"]')?.textContent?.trim() === 'Quantity unavailable');
  check('first Reserve: the lost response shows Quantity unavailable', (await statusText()) === 'Quantity unavailable');
  check('first Reserve: no checkout form', (await page.locator('.checkout-form').count()) === 0);

  // The seat must still be selected and Reserve enabled, so a poll race reports itself.
  check(
    'before the same-key press: the seat is still selected',
    (await seat.getAttribute('aria-pressed')) === 'true',
    `${await seat.getAttribute('aria-label')}`,
  );
  check('before the same-key press: Reserve is enabled', await reserve.isEnabled());

  // Press 2: the same key reaches the real Commerce, whose replay finds a spent claim.
  const [second] = await Promise.all([reservationResponse(), reserve.click()]);
  const secondBody = await second.text();
  let secondJSON = null;
  try { secondJSON = JSON.parse(secondBody); } catch { /* checked below */ }
  check('second Reserve: real Commerce answers 409', second.status() === 409, `${second.status()} ${secondBody}`);
  check(
    'second Reserve: the body is exactly hold_spent with its static error',
    secondJSON !== null && Object.keys(secondJSON).length === 2 &&
      secondJSON.code === 'hold_spent' && secondJSON.error === 'the hold for this reservation has ended',
    secondBody,
  );
  check(
    'second Reserve: the same key was replayed',
    recorded[1]?.key === recorded[0]?.key,
    JSON.stringify({ first: recorded[0]?.key, second: recorded[1]?.key }),
  );
  await page.getByText('Hold expired', { exact: true }).waitFor({ timeout: 10_000 });
  check('second Reserve: the island shows exactly Hold expired', (await statusText()) === 'Hold expired');
  check('second Reserve: no checkout form and no Pay control',
    (await page.locator('.checkout-form').count()) === 0 && (await pay.count()) === 0);
  check('second Reserve: Reserve stays enabled', await reserve.isEnabled());
  check('second Reserve: no automatic request', recorded.length === 2, `count=${recorded.length}`);

  // Press 3: a fresh key, a real live hold on the same seat.
  const [third] = await Promise.all([reservationResponse(), reserve.click()]);
  const thirdBody = await third.text();
  let thirdJSON = null;
  try { thirdJSON = JSON.parse(thirdBody); } catch { /* checked below */ }
  check('third Reserve: real Commerce answers 201', third.status() === 201, `${third.status()} ${thirdBody}`);
  check(
    'third Reserve: the hold is on the same seat',
    JSON.stringify(thirdJSON?.seats) === JSON.stringify([SEAT]),
    JSON.stringify(thirdJSON?.seats),
  );
  check(
    'third Reserve: the key is new and not empty',
    Boolean(recorded[2]?.key) && recorded[2].key !== recorded[0].key,
    JSON.stringify({ first: recorded[0]?.key, third: recorded[2]?.key }),
  );
  check(
    'all three Reserve presses send the same terms',
    Boolean(recorded[0]?.body) && recorded[1]?.body === recorded[0].body && recorded[2]?.body === recorded[0].body,
  );
  await page.locator('.checkout-form').waitFor();
  check('third Reserve: the Pay control is visible', await pay.isVisible());
  check('exactly three reservation POSTs were sent', recorded.length === 3, `count=${recorded.length}`);
  check(
    'Inventory: the first claim is expired and the fresh claim is held',
    sql(PG, 'inventory', `SELECT status FROM claims WHERE organizer_id='${ORGANIZER}' AND idempotency_key='${recorded[0].key}'`) === 'expired' &&
      sql(PG, 'inventory', `SELECT status FROM claims WHERE organizer_id='${ORGANIZER}' AND idempotency_key='${recorded[2].key}'`) === 'held',
  );
} catch (error) {
  check('the spec runs to completion', false, error instanceof Error ? error.message : String(error));
} finally {
  await browser.close();
  if (!recorder.finish()) process.exitCode = 1;
}
