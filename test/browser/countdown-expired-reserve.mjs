// TKT-643: after a live hold's countdown expires with no checkout request sent, the next
// same-selection Reserve press in the same mount retires the reserve key before sending,
// minting a fresh Idempotency-Key and obtaining a real live hold from Commerce.

import { chromium } from 'playwright-core';
import { provisionAdmin, resultRecorder } from './lib/support.mjs';
import { publishOffer, waitForAvailability, waitForOffer } from './lib/checkout-offer.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const CATALOG = process.env.CATALOG_CONTAINER;
if (!CATALOG) throw new Error('CATALOG_CONTAINER is unset. Run this spec through ./scripts/browser.sh');

const FIXTURE_CAPACITY = 2;
const PRICE_MINOR = 1250;
const SHORT_HOLD_MS = 2_000;
const stamp = Date.now();
const identifier = `countdown-expired-${stamp}@example.test`;
const password = 'correct horse battery staple';
const nameEn = `Countdown expired reserve ${stamp}`;
const nameFr = `Réservation expirée au décompte ${stamp}`;
const startsAt = new Date(Date.now() + 90 * 24 * 60 * 60 * 1000).toISOString();

const recorder = resultRecorder('countdown-expired reserve browser spec');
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
  let resolveSecondRequest;
  const secondRequestArrived = new Promise((resolve) => {
    resolveSecondRequest = resolve;
  });

  // Scope the intercept to the exact same-origin reservation POST. Fulfill only the first
  // submit with a contract-valid live 201 expiring 2,000 ms after server_time; pass the
  // second submit through to Commerce so it takes a real hold.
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
        const shortHold = {
          reservation_id: '00000000-0000-0000-0000-000000000094',
          hold_id: '00000000-0000-0000-0000-000000000095',
          buyer_id: '00000000-0000-0000-0000-000000000096',
          amount: PRICE_MINOR,
          currency: 'EUR',
          expires_at: new Date(now.getTime() + SHORT_HOLD_MS).toISOString(),
          server_time: now.toISOString(),
        };
        await route.fulfill({
          status: 201,
          contentType: 'application/json',
          body: JSON.stringify(shortHold),
        });
        return;
      }
      if (recorded.length === 2) resolveSecondRequest();
      await route.continue();
    },
  );

  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  // The Reserve button is server-rendered before React attaches its click handler.
  await page.waitForLoadState('networkidle');

  const reserve = page.getByRole('button', { name: 'Reserve', exact: true });
  const pay = page.getByRole('button', { name: /^Pay / });
  const reservationPost = () => page.waitForResponse((response) =>
    response.request().method() === 'POST' &&
    new URL(response.url()).origin === baseOrigin &&
    new URL(response.url()).pathname === '/api/commerce/reservations');

  const firstResponsePromise = reservationPost();
  await reserve.click();
  const firstResponse = await firstResponsePromise;
  check('first Reserve receives the live 201 response', firstResponse.status() === 201, `${firstResponse.status()}`);
  await pay.waitFor({ state: 'visible' });
  check('live hold renders a visible Pay control', await pay.isVisible());
  check('live hold disables Reserve while counting down', await reserve.isDisabled());

  // Wait for ordinary countdown expiry on the native clock, without invoking Pay.
  await page.getByText('Hold expired', { exact: true }).waitFor({ timeout: 10_000 });
  const statusAfterExpiry = (await page.locator('span[aria-live="polite"]').innerText()).trim();
  check('countdown expiry shows exact Hold expired', statusAfterExpiry === 'Hold expired', JSON.stringify(statusAfterExpiry));
  check(
    'countdown expiry removes checkout form and Pay control',
    (await page.locator('.checkout-form').count()) === 0 && (await pay.count()) === 0,
  );
  check('countdown expiry re-enables Reserve', await reserve.isEnabled());

  // Second Reserve on the same mount with quantity untouched: reaches real Commerce.
  const secondResponsePromise = reservationPost();
  await reserve.click();
  await secondRequestArrived;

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

  const secondResponse = await secondResponsePromise;
  const secondText = await secondResponse.text();
  check('second Reserve reaches Commerce and returns 201', secondResponse.status() === 201, `${secondResponse.status()} ${secondText}`);
  await page.locator('.checkout-form').waitFor();
  check('second Reserve renders a visible Pay control', await pay.isVisible());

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
