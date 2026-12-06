// TKT-646: two synchronous Reserve clicks in the same task on a hydrated HoldPicker
// must produce exactly one POST to /api/commerce/reservations, render Pay from the
// real 201, and complete checkout through /checkout to Order confirmed.
// TKT-653: while that POST is pending, Quantity is disabled and real Chrome refuses an
// edit; after the 201 the input unlocks and Pay matches the submitted quantity.

import { chromium } from 'playwright-core';
import { provisionAdmin, resultRecorder } from './lib/support.mjs';
import { publishOffer, waitForAvailability, waitForOffer } from './lib/checkout-offer.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const CATALOG = process.env.CATALOG_CONTAINER;
if (!CATALOG) throw new Error('CATALOG_CONTAINER is unset. Run this spec through ./scripts/browser.sh');

const FIXTURE_CAPACITY = 2;
const PRICE_MINOR = 1250;
const stamp = Date.now();
const identifier = `reserve-ownership-${stamp}@example.test`;
const password = 'correct horse battery staple';
const startsAt = new Date(Date.now() + 90 * 24 * 60 * 60 * 1000).toISOString();

const recorder = resultRecorder('reserve request ownership browser spec');
const { check } = recorder;

function waitForCount(list, target, timeoutMs, label) {
  return new Promise((resolve, reject) => {
    if (list.length >= target) { resolve(); return; }
    const deadline = setTimeout(() => {
      clearInterval(poll);
      reject(new Error(`timed out after ${timeoutMs}ms waiting for ${label} >= ${target} (got ${list.length})`));
    }, timeoutMs);
    const poll = setInterval(() => {
      if (list.length >= target) { clearTimeout(deadline); clearInterval(poll); resolve(); }
    }, 25);
  });
}

provisionAdmin(CATALOG, identifier, password);
const browser = await chromium.launch({ channel: 'chrome' });
let closing = false;
let releaseFirst = () => {};
const firstGate = new Promise((resolve) => { releaseFirst = resolve; });

try {
  const admin = await browser.newContext({ baseURL: BASE });
  const adminPage = await admin.newPage();
  const { eventId, performanceId } = await publishOffer(adminPage, check, {
    identifier,
    password,
    capacity: FIXTURE_CAPACITY,
    nameEn: `Reserve ownership ${stamp}`,
    nameFr: `Exclusivité réservation ${stamp}`,
    startsAt,
    timezone: 'UTC',
    amountMinor: PRICE_MINOR,
  });
  await waitForOffer(adminPage, {
    eventId, performanceId, capacity: FIXTURE_CAPACITY, locale: 'en', reserveLabel: 'Reserve',
  });
  await admin.close();

  const buyer = await browser.newContext({ baseURL: BASE });
  const page = await buyer.newPage();
  const baseOrigin = new URL(BASE).origin;
  const recorded = [];
  const reservationResponses = [];

  page.on('response', (response) => {
    const url = new URL(response.url());
    if (response.request().method() === 'POST' && url.origin === baseOrigin && url.pathname === '/api/commerce/reservations') {
      reservationResponses.push(response);
    }
  });

  await page.route(
    (url) => url.origin === baseOrigin && url.pathname === '/api/commerce/reservations',
    async (route) => {
      const request = route.request();
      if (request.method() !== 'POST') { await route.continue(); return; }
      recorded.push({ key: request.headers()['idempotency-key'] ?? '', body: request.postData() ?? '' });
      if (recorded.length === 1) await firstGate;
      if (closing) return;
      await route.continue();
    },
  );

  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  // The Reserve button is server-rendered before React attaches its click handler.
  await page.waitForLoadState('networkidle');
  const reserve = page.getByRole('button', { name: 'Reserve', exact: true });
  await reserve.waitFor({ state: 'visible' });

  const reserveHandle = await reserve.elementHandle();
  if (!reserveHandle) throw new Error('Reserve button handle unavailable');
  let inPage;
  try {
    inPage = await page.evaluate((button) => {
      if (!(button instanceof HTMLButtonElement)) throw new Error('Reserve control is not a button');
      let fetchCount = 0;
      const originalFetch = window.fetch;
      window.fetch = function wrappedFetch(input, init) {
        const rawUrl = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const method = (init?.method ?? (input instanceof Request ? input.method : 'GET')).toUpperCase();
        const parsed = new URL(rawUrl, window.location.href);
        if (method === 'POST' && parsed.origin === window.location.origin && parsed.pathname === '/api/commerce/reservations') {
          fetchCount += 1;
        }
        return originalFetch.apply(this, arguments);
      };
      let disabledBeforeSecondClick;
      try {
        button.click();
        disabledBeforeSecondClick = button.disabled;
        button.click();
      } finally {
        window.fetch = originalFetch;
      }
      return { fetchCount, disabledBeforeSecondClick };
    }, reserveHandle);
  } finally {
    await reserveHandle.dispose();
  }

  const observed = () => ({
    inPageFetchCount: inPage.fetchCount,
    routeCount: recorded.length,
    disabledBeforeSecondClick: inPage.disabledBeforeSecondClick,
  });

  if (inPage.fetchCount < 1) {
    check('same-task Reserve clicks issue one reservation POST before release', false, JSON.stringify(observed()));
    throw new Error(`hydrated Reserve double-click issued 0 reservation fetches: ${JSON.stringify(inPage)}`);
  }

  await waitForCount(recorded, inPage.fetchCount, 10_000, 'recorded reservation POSTs');
  check(
    'same-task Reserve clicks issue one reservation POST before release',
    inPage.fetchCount === 1 && recorded.length === 1 && Boolean(recorded[0]?.key),
    JSON.stringify({ ...observed(), keys: recorded.map((entry) => entry.key) }),
  );

  // firstGate still holds the first POST here. Each pending-phase check also asserts that
  // no reservation response has arrived, so a broken gate cannot pass after settlement.
  const quantity = page.getByLabel('Quantity');
  const quantityDisabledWhilePending = await quantity.isDisabled();
  const reserveDisabledWhilePending = await reserve.isDisabled();
  check(
    'Quantity input is disabled while Reserve is pending',
    reservationResponses.length === 0 && quantityDisabledWhilePending,
    JSON.stringify({ quantityDisabledWhilePending, responseCount: reservationResponses.length }),
  );
  check(
    'Reserve button is disabled while Reserve is pending',
    reservationResponses.length === 0 && reserveDisabledWhilePending,
    JSON.stringify({ reserveDisabledWhilePending, responseCount: reservationResponses.length }),
  );
  // Playwright fill waits for an enabled control, so a disabled input makes it time out.
  let fillRefused = false;
  let fillError = '';
  try {
    await quantity.fill('2', { timeout: 500 });
  } catch (err) {
    fillRefused = true;
    fillError = err instanceof Error ? err.message : String(err);
  }
  const quantityWhilePending = await quantity.inputValue();
  check(
    'host Chrome refuses editing Quantity while Reserve is pending',
    reservationResponses.length === 0 && fillRefused && quantityWhilePending === '1',
    JSON.stringify({ fillRefused, quantityWhilePending, responseCount: reservationResponses.length, fillError }),
  );

  // If a base or mutant run issued extra POSTs, let them settle before releasing the
  // first request so Commerce answers every replay cleanly.
  await waitForCount(reservationResponses, inPage.fetchCount - 1, 15_000, 'unblocked reservation responses');
  releaseFirst();
  await waitForCount(reservationResponses, inPage.fetchCount, 15_000, 'all reservation responses');

  const statuses = reservationResponses.map((response) => response.status());
  check('reservation POST reaches Commerce and returns 201', statuses.length >= 1 && statuses.every((s) => s === 201), JSON.stringify({ statuses }));
  check('recorded reservation POST count stays one after the 201 settles', recorded.length === 1 && inPage.fetchCount === 1, JSON.stringify(observed()));

  await page.locator('.checkout-form').waitFor();
  const pay = page.getByRole('button', { name: /^Pay / });
  check('Reserve renders a visible Pay control', await pay.isVisible());
  const quantityAfter201 = await quantity.inputValue();
  const quantityDisabledAfter201 = await quantity.isDisabled();
  const payName = (await pay.innerText()).trim();
  check(
    'Quantity stays 1 and unlocks after the 201 settles',
    quantityAfter201 === '1' && !quantityDisabledAfter201,
    JSON.stringify({ quantityAfter201, quantityDisabledAfter201 }),
  );
  check(
    'Pay button matches submitted quantity 1 (€12.50)',
    payName === 'Pay €12.50',
    JSON.stringify({ payName }),
  );

  const checkoutResponsePromise = page.waitForResponse((response) =>
    response.request().method() === 'POST' &&
    new URL(response.url()).origin === baseOrigin &&
    new URL(response.url()).pathname === '/checkout');
  await pay.click();
  const checkoutResponse = await checkoutResponsePromise;
  const checkoutBody = await checkoutResponse.text();
  check('Pay submits through /checkout and returns 200', checkoutResponse.status() === 200, `${checkoutResponse.status()} ${checkoutBody}`);

  await page.getByText('Order confirmed', { exact: true }).waitFor();
  const finalStatus = (await page.locator('span[aria-live="polite"]').innerText()).trim();
  check('checkout renders Order confirmed', finalStatus === 'Order confirmed', JSON.stringify(finalStatus));

  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY, held: 0, confirmed: 1, available: 1, offering_status: 'open',
  });
} finally {
  closing = true;
  releaseFirst();
  await browser.close();
  if (!recorder.finish()) process.exitCode = 1;
}
