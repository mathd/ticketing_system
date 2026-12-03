// TKT-289: when the first usable reservation response arrives already expired (zero
// remaining duration), HoldPicker enters `Hold expired` with no checkout form and clears
// only that unexposed reserve key so a same-selection retry in the same mount sends a
// fresh idempotency key and obtains a real live hold from Commerce.

import { chromium } from 'playwright-core';
import { provisionAdmin, resultRecorder } from './lib/support.mjs';
import { publishOffer, waitForAvailability, waitForOffer } from './lib/checkout-offer.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const CATALOG = process.env.CATALOG_CONTAINER;
if (!CATALOG) throw new Error('CATALOG_CONTAINER is unset. Run this spec through ./scripts/browser.sh');

const FIXTURE_CAPACITY = 2;
const PRICE_MINOR = 1250;
const stamp = Date.now();
const identifier = `expired-first-${stamp}@example.test`;
const password = 'correct horse battery staple';
const nameEn = `Expired first reserve ${stamp}`;
const nameFr = `Première réservation expirée ${stamp}`;
const startsAt = new Date(Date.now() + 90 * 24 * 60 * 60 * 1000).toISOString();

const recorder = resultRecorder('expired-first reserve browser spec');
const { check } = recorder;

provisionAdmin(CATALOG, identifier, password);
const browser = await chromium.launch({ channel: 'chrome' });

try {
  const admin = await browser.newContext({ baseURL: BASE });
  const adminPage = await admin.newPage();
  const { eventId, performanceId } = await publishOffer(adminPage, check, {
    identifier,
    password,
    capacity: FIXTURE_CAPACITY,
    nameEn,
    nameFr,
    startsAt,
    timezone: 'UTC',
    amountMinor: PRICE_MINOR,
  });
  await waitForOffer(adminPage, {
    eventId,
    performanceId,
    capacity: FIXTURE_CAPACITY,
    locale: 'en',
    reserveLabel: 'Reserve',
  });
  await admin.close();

  const buyer = await browser.newContext({ baseURL: BASE });
  const page = await buyer.newPage();
  const baseOrigin = new URL(BASE).origin;
  const recorded = [];

  // Scope the intercept to the exact same-origin reservation POST. Fulfill only the first
  // submit with a contract-valid expired 201 (no status or seats fields, strictly past
  // expiry); pass the second submit through to Commerce so it takes a real hold.
  await page.route(
    (url) => url.origin === baseOrigin && url.pathname === '/api/commerce/reservations',
    async (route) => {
      const request = route.request();
      if (request.method() !== 'POST') {
        await route.continue();
        return;
      }
      const key = request.headers()['idempotency-key'] ?? '';
      const body = request.postData() ?? '';
      recorded.push({ key, body });
      if (recorded.length === 1) {
        const now = new Date();
        const expiredReservation = {
          reservation_id: '00000000-0000-0000-0000-000000000091',
          hold_id: '00000000-0000-0000-0000-000000000092',
          buyer_id: '00000000-0000-0000-0000-000000000093',
          amount: PRICE_MINOR,
          currency: 'EUR',
          expires_at: new Date(now.getTime() - 5_000).toISOString(),
          server_time: now.toISOString(),
        };
        await route.fulfill({
          status: 201,
          contentType: 'application/json',
          body: JSON.stringify(expiredReservation),
        });
        return;
      }
      await route.continue();
    },
  );

  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  // The Reserve button is server-rendered before React attaches its click handler.
  await page.waitForLoadState('networkidle');

  const reserve = page.getByRole('button', { name: 'Reserve', exact: true });
  const reservationPost = () => page.waitForResponse((response) =>
    response.request().method() === 'POST' &&
    new URL(response.url()).origin === baseOrigin &&
    new URL(response.url()).pathname === '/api/commerce/reservations');

  const firstResponsePromise = reservationPost();
  await reserve.click();
  const firstResponse = await firstResponsePromise;
  check('first Reserve receives the expired 201 response', firstResponse.status() === 201, `${firstResponse.status()}`);
  await page.getByText('Hold expired', { exact: true }).waitFor();
  const statusAfterFirst = (await page.locator('span[aria-live="polite"]').innerText()).trim();
  check('expired first response shows exact Hold expired', statusAfterFirst === 'Hold expired', JSON.stringify(statusAfterFirst));
  check('expired first response renders no checkout form', (await page.locator('.checkout-form').count()) === 0);
  check('expired first response leaves Reserve enabled', await reserve.isEnabled());

  // Second Reserve on the same mount with no quantity change: reaches real Commerce.
  const secondResponsePromise = reservationPost();
  await reserve.click();
  const secondResponse = await secondResponsePromise;
  const secondText = await secondResponse.text();
  check('second Reserve reaches Commerce and returns 201', secondResponse.status() === 201, `${secondResponse.status()} ${secondText}`);
  await page.locator('.checkout-form').waitFor();
  const pay = page.getByRole('button', { name: /^Pay / });
  check('second Reserve renders a visible Pay control', await pay.isVisible());

  check('exactly two reservation POSTs were sent from the single mount', recorded.length === 2, `count=${recorded.length}`);
  const [firstPost, secondPost] = recorded;
  check(
    'both Reserve submits carry identical terms',
    Boolean(firstPost?.body) && firstPost.body === secondPost?.body,
    JSON.stringify({ first: firstPost?.body, second: secondPost?.body }),
  );
  check(
    'both Reserve submits send nonempty idempotency keys',
    Boolean(firstPost?.key) && Boolean(secondPost?.key),
    JSON.stringify({ first: firstPost?.key, second: secondPost?.key }),
  );
  check(
    'second Reserve rotates to a distinct idempotency key',
    Boolean(firstPost?.key) && Boolean(secondPost?.key) && secondPost.key !== firstPost.key,
    JSON.stringify({ first: firstPost?.key, second: secondPost?.key }),
  );

  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 1,
    confirmed: 0,
    available: 1,
    offering_status: 'open',
  });
} finally {
  await browser.close();
  if (!recorder.finish()) process.exitCode = 1;
}
