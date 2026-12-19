// Real-browser coverage for the buyer journey the service smoke suite cannot see:
// storefront reservation and checkout, ticket rendering, scanner pairing, and
// accepted and duplicate scans.

import { chromium } from 'playwright-core';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { enrolScanner, provisionAdmin, resultRecorder, sql } from './lib/support.mjs';
import { publishOffer, waitForAvailability, waitForOffer } from './lib/checkout-offer.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const ACCESS = process.env.ACCESS_CONTAINER;
const CATALOG = process.env.CATALOG_CONTAINER;
if (!ACCESS) throw new Error('ACCESS_CONTAINER is unset. Run this spec through ./scripts/browser.sh');
if (!CATALOG) throw new Error('CATALOG_CONTAINER is unset. Run this spec through ./scripts/browser.sh');
const PG = process.env.POSTGRES_CONTAINER;
if (!PG) throw new Error('POSTGRES_CONTAINER is unset. Run this spec through ./scripts/browser.sh');

const FIXTURE_CAPACITY = 2;
const stamp = Date.now();
const identifier = `checkout-${stamp}@example.test`;
const password = 'correct horse battery staple';
const eventName = `Browser checkout ${stamp}`;
const startsAt = new Date(Date.now() + 90 * 24 * 60 * 60 * 1000).toISOString();

const recorder = resultRecorder('checkout browser spec');
const { check } = recorder;

provisionAdmin(CATALOG, identifier, password);
const scannerToken = enrolScanner(ACCESS, `checkout browser ${stamp}`);

async function reserve(page, scenario, { installClock = false } = {}) {
  // The button is server-rendered before React attaches its click handler. Waiting
  // only for DOMContentLoaded can click inert markup, especially after returning
  // from Scanner, and then misreport the missing checkout form as a capacity issue.
  await page.waitForLoadState('networkidle');
  // TKT-513: the hold countdown reads its deadline at Reserve, so the page clock must
  // be installed before the click for a later runFor to move that countdown.
  if (installClock) await page.clock.install();
  const reservationResponse = page.waitForResponse((response) =>
    response.request().method() === 'POST' &&
    new URL(response.url()).pathname === '/api/commerce/reservations');
  await page.getByRole('button', { name: 'Reserve', exact: true }).click();
  const response = await reservationResponse;
  const body = await response.text();
  if (!response.ok()) {
    throw new Error(`${scenario} reservation returned ${response.status()}: ${body}`);
  }
  try {
    await page.locator('.checkout-form').waitFor();
  } catch {
    throw new Error(`${scenario} reservation returned ${response.status()} but rendered no checkout form: ${body}`);
  }
  check(
    `${scenario} reservation posts through the storefront bridge`,
    new URL(response.url()).pathname === '/api/commerce/reservations',
    response.url(),
  );
  await page.getByLabel('Name').fill('Browser Buyer');
  await page.getByLabel('Email').fill(`buyer-${stamp}@example.test`);
  return response;
}

// TKT-341 / ADR-082. Click the real Reserve control and return the refusal the page
// received and rendered. A refusal renders in the picker's live status region; it never
// renders a checkout form.
async function reserveRefused(page, scenario, reserveLabel) {
  await page.waitForLoadState('networkidle');
  const reservationResponse = page.waitForResponse((response) =>
    response.request().method() === 'POST' &&
    new URL(response.url()).pathname === '/api/commerce/reservations');
  await page.getByRole('button', { name: reserveLabel, exact: true }).click();
  const response = await reservationResponse;
  const text = await response.text();
  let body = null;
  try {
    body = JSON.parse(text);
  } catch {
    // Not JSON: the checks below report it.
  }
  const status = page.locator('span[aria-live="polite"]');
  await status.filter({ hasText: /\S/ }).waitFor();
  const rendered = (await status.innerText()).trim();
  check(`${scenario}: the refusal posts through the storefront bridge`,
    new URL(response.url()).pathname === '/api/commerce/reservations', response.url());
  check(`${scenario}: no checkout form renders`, (await page.locator('.checkout-form').count()) === 0);
  check(`${scenario}: no waitlist action renders`,
    (await page.getByText(/waitlist|liste d'attente/i).count()) === 0);
  return { status: response.status(), body, text, rendered };
}

const browser = await chromium.launch({ channel: 'chrome' });

try {
  const context = await browser.newContext({ baseURL: BASE });
  const page = await context.newPage();
  const { eventId, performanceId } = await publishOffer(page, check, {
    identifier,
    password,
    capacity: FIXTURE_CAPACITY,
    nameEn: eventName,
    nameFr: `Paiement navigateur ${stamp}`,
    startsAt,
    timezone: 'UTC',
  });
  await waitForOffer(page, { eventId, performanceId, capacity: FIXTURE_CAPACITY, locale: 'en', reserveLabel: 'Reserve' });

  await reserve(page, 'successful purchase', { installClock: true });
  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 1,
    confirmed: 0,
    available: 1,
    offering_status: 'open',
  });
  const checkoutResponse = page.waitForResponse((response) =>
    response.request().method() === 'POST' && new URL(response.url()).pathname === '/checkout');
  await page.getByRole('button', { name: /^Pay / }).click();
  const submittedCheckout = await checkoutResponse;
  const checkoutBody = await submittedCheckout.text();
  try {
    // The ticket link, not the status text: the link stays when a countdown tick
    // overwrites the confirmation, so the checks below can report that overwrite.
    await page.getByRole('link', { name: 'View my tickets', exact: true }).waitFor();
  } catch {
    throw new Error(`checkout returned ${submittedCheckout.status()} without completing: ${checkoutBody}`);
  }
  check('the checkout form posts through the storefront bridge', new URL(submittedCheckout.url()).pathname === '/checkout');
  // TKT-513: a confirmed order is terminal. Move the page clock past two countdown
  // ticks, then yield once to the page event loop so React commits what they queued.
  await page.clock.runFor(500);
  await page.evaluate(() => new Promise((resolve) => {
    const channel = new MessageChannel();
    channel.port1.onmessage = () => resolve();
    channel.port2.postMessage(0);
  }));
  const statusSpan = page.locator('span[aria-live="polite"]');
  const confirmation = (await statusSpan.innerText()).trim();
  const statusVisible = await statusSpan.isVisible();
  check('the completed order stays exactly confirmed after countdown ticks',
    statusVisible && confirmation === 'Order confirmed', JSON.stringify({ confirmation, statusVisible }));
  check('no checkout form returns after the order is confirmed',
    (await page.locator('.checkout-form').count()) === 0);
  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 0,
    confirmed: 1,
    available: 1,
    offering_status: 'open',
  });

  const ticketLink = page.getByRole('link', { name: 'View my tickets', exact: true });
  const ticketPath = await ticketLink.getAttribute('href');
  if (!ticketPath) throw new Error('completed checkout rendered no ticket link');
  const orderRef = ticketPath.split('/').at(-1);
  if (!orderRef) throw new Error(`ticket link has no order reference: ${ticketPath}`);
  const qrResponsePromise = page.waitForResponse((response) =>
    response.request().resourceType() === 'image' &&
    new URL(response.url()).pathname.endsWith('/qr.png'));
  await ticketLink.click();
  await page.getByRole('heading', { name: 'My tickets', exact: true }).waitFor();
  const qrImage = page.getByRole('img', { name: 'Ticket QR code', exact: true });
  await qrImage.waitFor();
  await page.waitForFunction(
    (image) => image instanceof HTMLImageElement && image.complete && image.naturalWidth > 0,
    await qrImage.elementHandle(),
  );
  const qrResponse = await qrResponsePromise;
  check('the rendered QR image request succeeds', qrResponse.ok());
  check('the rendered QR response is a PNG', qrResponse.headers()['content-type'] === 'image/png');
  check('the issued ticket renders through its guest link', page.url().endsWith(ticketPath));

  const qrDirectory = mkdtempSync(join(tmpdir(), 'ticketing-checkout-qr-'));
  const qrPath = join(qrDirectory, 'ticket.png');
  let credential;
  try {
    writeFileSync(qrPath, await qrResponse.body());
    credential = execFileSync('zbarimg', ['--quiet', '--raw', qrPath], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    }).trim();
  } finally {
    rmSync(qrDirectory, { recursive: true, force: true });
  }
  if (!credential) throw new Error('the rendered QR image contains no scanner credential');

  await page.goto('/scanner/', { waitUntil: 'domcontentloaded' });
  await page.fill('#pairing-token', scannerToken);
  await page.click('button[type=submit]');
  await page.getByLabel('Ticket credential').waitFor();
  check('the scanner pairs before receiving a ticket', await page.getByLabel('Ticket credential').isVisible());

  await page.getByLabel('Ticket credential').fill(credential);
  await page.getByRole('button', { name: 'Check ticket', exact: true }).click();
  await page.getByRole('heading', { name: 'Accepted', exact: true }).waitFor();
  check('the purchased ticket is accepted at the gate', await page.getByRole('heading', { name: 'Accepted', exact: true }).isVisible());

  await page.getByRole('button', { name: 'Check ticket', exact: true }).click();
  await page.getByRole('heading', { name: 'Rejected', exact: true }).waitFor();
  check('a second scan is rejected as a duplicate', (await page.getByRole('alert').innerText()).includes('Already redeemed'));

  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  await reserve(page, 'decline scenario');
  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 1,
    confirmed: 1,
    available: 0,
    offering_status: 'open',
  });
  await page.getByLabel('Fake payment').selectOption('fake-decline');
  await page.getByRole('button', { name: /^Pay / }).click();
  await page.getByText('Payment declined — try again', { exact: true }).waitFor();
  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 0,
    confirmed: 1,
    available: 1,
    offering_status: 'open',
  });
  check('a declined payment returns to a reservable state', await page.getByRole('button', { name: 'Reserve', exact: true }).isEnabled());

  // TKT-503. Commerce releases a fake-timeout checkout and answers 408 `status:
  // "timeout"`. No installClock here: the purchase above
  // already installed the page clock (TKT-513).
  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  await reserve(page, 'released checkout');
  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 1,
    confirmed: 1,
    available: 0,
    offering_status: 'open',
  });
  await page.getByLabel('Fake payment').selectOption('fake-timeout');
  const releasedResponse = page.waitForResponse((response) =>
    response.request().method() === 'POST' && new URL(response.url()).pathname === '/checkout');
  await page.getByRole('button', { name: /^Pay / }).click();
  const released = await releasedResponse;
  check('a released checkout answers 408 through the storefront bridge',
    released.status() === 408, `${released.status()} ${await released.text()}`);
  // The wait is inside the check: a missing copy records a named FAIL with the rendered
  // status, and the scenarios below still run.
  const notCompleted = page.getByText('Your order was not completed. Please select your tickets again.', { exact: true });
  const notCompletedShown = await notCompleted.waitFor().then(() => notCompleted.isVisible(), () => false);
  check('a released checkout shows the exact not-completed copy', notCompletedShown,
    JSON.stringify((await page.locator('span[aria-live="polite"]').innerText()).trim()));
  check('a released checkout closes the checkout form', (await page.locator('.checkout-form').count()) === 0);
  check('a released checkout enables Reserve', await page.getByRole('button', { name: 'Reserve', exact: true }).isEnabled());
  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 0,
    confirmed: 1,
    available: 1,
    offering_status: 'open',
  });

  // TKT-341 / ADR-082. One unit is left. Two asked for is a partial shortage: the
  // buyer can buy fewer now, so it is not a sellout.
  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  await page.waitForLoadState('networkidle');
  await page.getByLabel('Quantity').fill('2');
  const partial = await reserveRefused(page, 'partial shortage', 'Reserve');
  check('a partial shortage is a code-less 409',
    partial.status === 409 && partial.body?.error === 'inventory unavailable' && partial.body?.code === undefined,
    `${partial.status} ${partial.text}`);
  check('a partial shortage renders the neutral refusal', partial.rendered === 'Quantity unavailable', partial.rendered);

  // A live hold takes the last unit. The pool is held out, not sold: that is a
  // sellout at the locked decision (point-in-time, ADR-082).
  await page.goto(`/en/events/${eventId}`, { waitUntil: 'domcontentloaded' });
  await reserve(page, 'exhausting hold');
  await waitForAvailability(page, performanceId, {
    capacity: FIXTURE_CAPACITY,
    held: 1,
    confirmed: 1,
    available: 0,
    offering_status: 'open',
  });

  // A different buyer, in a fresh browser context, in each locale.
  for (const [locale, reserveLabel, soldOut] of [
    ['en', 'Reserve', 'Sold out for now — check back later'],
    ['fr', 'Réserver', 'Complet pour le moment — revenez plus tard'],
  ]) {
    const buyer = await browser.newContext({ baseURL: BASE });
    try {
      const fresh = await buyer.newPage();
      await fresh.goto(`/${locale}/events/${eventId}`, { waitUntil: 'domcontentloaded' });
      const refused = await reserveRefused(fresh, `sellout (${locale})`, reserveLabel);
      check(`an exhausted pool answers 409 sold_out (${locale})`,
        refused.status === 409 && refused.body?.code === 'sold_out' && refused.body?.error === 'sold out',
        `${refused.status} ${refused.text}`);
      check(`an exhausted pool renders the localized sellout (${locale})`, refused.rendered === soldOut, refused.rendered);
    } finally {
      await buyer.close();
    }
  }

  // TKT-645. Same-quantity Reserve after a 402 decline must mint a fresh key and take
  // a new hold: a replayed GA key also answers 201 and renders Pay, so both the browser
  // Idempotency-Key header and inventory availability distinguish a new hold from a replay.
  const retryContext = await browser.newContext({ baseURL: BASE });
  try {
    const retryPage = await retryContext.newPage();
    const retryOffer = await publishOffer(retryPage, check, {
      identifier,
      password,
      capacity: 1,
      nameEn: `Browser decline retry ${stamp}`,
      nameFr: `Nouvelle tentative refus ${stamp}`,
      startsAt,
      timezone: 'UTC',
    });
    await waitForOffer(retryPage, {
      eventId: retryOffer.eventId,
      performanceId: retryOffer.performanceId,
      capacity: 1,
      locale: 'en',
      reserveLabel: 'Reserve',
    });

    const firstReserve = await reserve(retryPage, 'same-quantity Reserve after a decline (initial)');
    check(
      'same-quantity Reserve after a decline: initial Reserve answers 201',
      firstReserve.status() === 201,
      `${firstReserve.status()}`,
    );
    check(
      'same-quantity Reserve after a decline: initial Reserve renders Pay',
      await retryPage.getByRole('button', { name: /^Pay / }).isVisible(),
    );
    await waitForAvailability(retryPage, retryOffer.performanceId, {
      capacity: 1,
      held: 1,
      confirmed: 0,
      available: 0,
      offering_status: 'open',
    });

    await retryPage.getByLabel('Fake payment').selectOption('fake-decline');
    const declineCheckoutPromise = retryPage.waitForResponse((response) =>
      response.request().method() === 'POST' && new URL(response.url()).pathname === '/checkout');
    await retryPage.getByRole('button', { name: /^Pay / }).click();
    const declineCheckout = await declineCheckoutPromise;
    check(
      'same-quantity Reserve after a decline: declined Pay answers 402',
      declineCheckout.status() === 402,
      `${declineCheckout.status()} ${await declineCheckout.text()}`,
    );
    const declinedMessage = retryPage.getByText('Payment declined — try again', { exact: true });
    await declinedMessage.waitFor();
    check('same-quantity Reserve after a decline: shows the exact decline message', await declinedMessage.isVisible());
    check('same-quantity Reserve after a decline: closes the checkout form', (await retryPage.locator('.checkout-form').count()) === 0);
    check(
      'same-quantity Reserve after a decline: enables Reserve',
      await retryPage.getByRole('button', { name: 'Reserve', exact: true }).isEnabled(),
    );
    await waitForAvailability(retryPage, retryOffer.performanceId, {
      capacity: 1,
      held: 0,
      confirmed: 0,
      available: 1,
      offering_status: 'open',
    });

    const secondReserve = await reserve(retryPage, 'same-quantity Reserve after a decline');
    check(
      'same-quantity Reserve after a decline: retry Reserve answers 201',
      secondReserve.status() === 201,
      `${secondReserve.status()}`,
    );
    check(
      'same-quantity Reserve after a decline: retry Reserve renders Pay',
      await retryPage.getByRole('button', { name: /^Pay / }).isVisible(),
    );
    const firstBody = firstReserve.request().postData() ?? '';
    const secondBody = secondReserve.request().postData() ?? '';
    const firstKey = firstReserve.request().headers()['idempotency-key'] ?? '';
    const secondKey = secondReserve.request().headers()['idempotency-key'] ?? '';
    check(
      'same-quantity Reserve after a decline: sends identical reservation terms',
      firstBody !== '' && secondBody === firstBody,
      JSON.stringify({ firstBody, secondBody }),
    );
    check(
      'same-quantity Reserve after a decline: sends a fresh nonempty Idempotency-Key',
      firstKey !== '' && secondKey !== '' && secondKey !== firstKey,
      JSON.stringify({ firstKey, secondKey }),
    );
    try {
      const heldAvailability = await waitForAvailability(retryPage, retryOffer.performanceId, {
        capacity: 1,
        held: 1,
        confirmed: 0,
        available: 0,
        offering_status: 'open',
      });
      check(
        'same-quantity Reserve after a decline: takes a new hold in inventory',
        true,
        JSON.stringify(heldAvailability),
      );
    } catch (error) {
      check(
        'same-quantity Reserve after a decline: takes a new hold in inventory',
        false,
        error instanceof Error ? error.message : String(error),
      );
    }
  } finally {
    await retryContext.close();
  }

  // TKT-651. Same-quantity Reserve after an invalid payment token. The storefront offers
  // no invalid-token choice, so a route scoped to the exact same-origin POST /checkout
  // changes only `payment_token`. The real bridge, gateway, Commerce, Inventory and fake
  // PSP then produce the real coded 400, which Commerce sends only after a 200 release.
  const baseOrigin = new URL(BASE).origin;
  const invalidTokenContext = await browser.newContext({ baseURL: BASE });
  try {
    const invalidTokenPage = await invalidTokenContext.newPage();
    const invalidTokenOffer = await publishOffer(invalidTokenPage, check, {
      identifier,
      password,
      capacity: 1,
      nameEn: `Browser invalid token ${stamp}`,
      nameFr: `Jeton invalide ${stamp}`,
      startsAt,
      timezone: 'UTC',
    });
    await waitForOffer(invalidTokenPage, {
      eventId: invalidTokenOffer.eventId,
      performanceId: invalidTokenOffer.performanceId,
      capacity: 1,
      locale: 'en',
      reserveLabel: 'Reserve',
    });

    let rewroteCheckout = 0;
    let originalCheckout = {};
    let rewrittenCheckout = {};
    await invalidTokenPage.route(
      (url) => url.origin === baseOrigin && url.pathname === '/checkout',
      async (route) => {
        const request = route.request();
        if (request.method() !== 'POST') {
          await route.continue();
          return;
        }
        originalCheckout = JSON.parse(request.postData() ?? '{}');
        rewrittenCheckout = { ...originalCheckout, payment_token: 'not-a-token' };
        rewroteCheckout += 1;
        await route.continue({ postData: JSON.stringify(rewrittenCheckout) });
      },
    );

    const firstReserve = await reserve(invalidTokenPage, 'same-quantity Reserve after an invalid token (initial)');
    check(
      'same-quantity Reserve after an invalid token: initial Reserve answers 201',
      firstReserve.status() === 201,
      `${firstReserve.status()}`,
    );
    check(
      'same-quantity Reserve after an invalid token: initial Reserve renders Pay',
      await invalidTokenPage.getByRole('button', { name: /^Pay / }).isVisible(),
    );
    await waitForAvailability(invalidTokenPage, invalidTokenOffer.performanceId, {
      capacity: 1,
      held: 1,
      confirmed: 0,
      available: 0,
      offering_status: 'open',
    });

    // Fake payment stays at its default approve token; the route replaces it.
    const invalidCheckoutPromise = invalidTokenPage.waitForResponse((response) =>
      response.request().method() === 'POST' && new URL(response.url()).pathname === '/checkout');
    await invalidTokenPage.getByRole('button', { name: /^Pay / }).click();
    const invalidCheckout = await invalidCheckoutPromise;
    const invalidText = await invalidCheckout.text();
    let invalidBody = null;
    try {
      invalidBody = JSON.parse(invalidText);
    } catch {
      // Not JSON: the check below reports it.
    }
    const { payment_token: originalToken, ...originalRest } = originalCheckout;
    const { payment_token: rewrittenToken, ...rewrittenRest } = rewrittenCheckout;
    check(
      'same-quantity Reserve after an invalid token: the route changes only payment_token',
      rewroteCheckout === 1 && originalToken === 'fake-ok' && rewrittenToken === 'not-a-token' &&
        JSON.stringify(rewrittenRest) === JSON.stringify(originalRest),
      JSON.stringify({ rewroteCheckout, originalCheckout, rewrittenCheckout }),
    );
    check(
      'same-quantity Reserve after an invalid token: Pay answers 400 invalid_payment_token',
      invalidCheckout.status() === 400 && invalidBody?.error === 'invalid payment token' &&
        invalidBody?.code === 'invalid_payment_token',
      `${invalidCheckout.status()} ${invalidText}`,
    );
    const notCompleted = 'Your order was not completed. Please select your tickets again.';
    const notCompletedMessage = invalidTokenPage.getByText(notCompleted, { exact: true });
    await notCompletedMessage.waitFor();
    check('same-quantity Reserve after an invalid token: shows the exact message', await notCompletedMessage.isVisible());
    const liveStatus = (await invalidTokenPage.locator('span[aria-live="polite"]').innerText()).trim();
    check(
      'same-quantity Reserve after an invalid token: the live status has no countdown',
      liveStatus === notCompleted,
      liveStatus,
    );
    check(
      'same-quantity Reserve after an invalid token: closes the checkout form',
      (await invalidTokenPage.locator('.checkout-form').count()) === 0,
    );
    check(
      'same-quantity Reserve after an invalid token: enables Reserve',
      await invalidTokenPage.getByRole('button', { name: 'Reserve', exact: true }).isEnabled(),
    );
    try {
      const releasedAvailability = await waitForAvailability(invalidTokenPage, invalidTokenOffer.performanceId, {
        capacity: 1,
        held: 0,
        confirmed: 0,
        available: 1,
        offering_status: 'open',
      });
      check(
        'same-quantity Reserve after an invalid token: inventory released the hold',
        true,
        JSON.stringify(releasedAvailability),
      );
    } catch (error) {
      check(
        'same-quantity Reserve after an invalid token: inventory released the hold',
        false,
        error instanceof Error ? error.message : String(error),
      );
    }

    const secondReserve = await reserve(invalidTokenPage, 'same-quantity Reserve after an invalid token');
    check(
      'same-quantity Reserve after an invalid token: retry Reserve answers 201',
      secondReserve.status() === 201,
      `${secondReserve.status()}`,
    );
    check(
      'same-quantity Reserve after an invalid token: retry Reserve renders Pay',
      await invalidTokenPage.getByRole('button', { name: /^Pay / }).isVisible(),
    );
    const firstBody = firstReserve.request().postData() ?? '';
    const secondBody = secondReserve.request().postData() ?? '';
    const firstKey = firstReserve.request().headers()['idempotency-key'] ?? '';
    const secondKey = secondReserve.request().headers()['idempotency-key'] ?? '';
    check(
      'same-quantity Reserve after an invalid token: sends identical reservation terms',
      firstBody !== '' && secondBody === firstBody,
      JSON.stringify({ firstBody, secondBody }),
    );
    check(
      'same-quantity Reserve after an invalid token: sends a fresh nonempty Idempotency-Key',
      firstKey !== '' && secondKey !== '' && secondKey !== firstKey,
      JSON.stringify({ firstKey, secondKey }),
    );
    try {
      const heldAvailability = await waitForAvailability(invalidTokenPage, invalidTokenOffer.performanceId, {
        capacity: 1,
        held: 1,
        confirmed: 0,
        available: 0,
        offering_status: 'open',
      });
      check(
        'same-quantity Reserve after an invalid token: takes a new hold in inventory',
        true,
        JSON.stringify(heldAvailability),
      );
    } catch (error) {
      check(
        'same-quantity Reserve after an invalid token: takes a new hold in inventory',
        false,
        error instanceof Error ? error.message : String(error),
      );
    }
  } finally {
    await invalidTokenContext.close();
  }

  // TKT-610. A checkout replay of an order that recovery refunded answers 402
  // `{order_id, status: "refunded", replay: true}`. The refunded state is staged with SQL,
  // as in smoke/psp_recovery_test.go: a real captured-then-claim-gone order needs a
  // mid-protocol crash the composed stack cannot stage. The first POST goes to the real
  // stack through route.fetch() and the page receives the bridge's lost-hop 503, so the
  // island keeps the hold. The replay is a browser-submitted POST through the storefront
  // bridge, the gateway and commerce.
  const refundedContext = await browser.newContext({ baseURL: BASE });
  try {
    const refundedPage = await refundedContext.newPage();
    const refundedOffer = await publishOffer(refundedPage, check, {
      identifier,
      password,
      capacity: 1,
      nameEn: `Browser refunded replay ${stamp}`,
      nameFr: `Relance remboursée ${stamp}`,
      startsAt,
      timezone: 'UTC',
    });
    await waitForOffer(refundedPage, {
      eventId: refundedOffer.eventId,
      performanceId: refundedOffer.performanceId,
      capacity: 1,
      locale: 'en',
      reserveLabel: 'Reserve',
    });

    const isCheckout = (url) => url.origin === baseOrigin && url.pathname === '/checkout';
    const intercepted = [];
    await refundedPage.route(isCheckout, async (route) => {
      const request = route.request();
      if (request.method() !== 'POST' || intercepted.length > 0) {
        await route.continue();
        return;
      }
      const record = {
        key: request.headers()['idempotency-key'] ?? '',
        body: request.postData() ?? '',
        status: 0,
        text: '',
      };
      intercepted.push(record);
      const upstream = await route.fetch();
      record.status = upstream.status();
      record.text = await upstream.text();
      await route.fulfill({
        status: 503,
        contentType: 'application/json',
        headers: { 'cache-control': 'no-store' },
        body: JSON.stringify({ error: 'the payment outcome is unknown; it is being checked' }),
      });
    });

    await reserve(refundedPage, 'refunded replay');
    await refundedPage.getByLabel('Fake payment').selectOption('fake-decline');
    const checkoutResponse = () => refundedPage.waitForResponse((response) =>
      response.request().method() === 'POST' &&
      new URL(response.url()).origin === baseOrigin &&
      new URL(response.url()).pathname === '/checkout');
    const live = refundedPage.locator('span[aria-live="polite"]');
    const liveText = async () => ((await live.textContent()) ?? '').trim();
    const checking = /^Payment status is being checked \d+s$/;

    const lostPromise = checkoutResponse();
    await refundedPage.getByRole('button', { name: /^Pay / }).click();
    const lost = await lostPromise;
    let first = null;
    try {
      first = JSON.parse(intercepted[0]?.text ?? '');
    } catch {
      // Not JSON: the check below reports it.
    }
    check(
      'refunded replay: the real first checkout answers 402 declined',
      intercepted.length === 1 && intercepted[0].status === 402 && first?.status === 'declined',
      JSON.stringify(intercepted),
    );
    check('refunded replay: the island receives the lost-hop 503', lost.status() === 503, `${lost.status()}`);
    let checkingText = '';
    try {
      await refundedPage.waitForFunction(
        (pattern) => new RegExp(pattern).test(
          document.querySelector('span[aria-live="polite"]')?.textContent?.trim() ?? ''),
        checking.source,
      );
      checkingText = await liveText();
    } catch (error) {
      checkingText = `${await liveText()} (${error instanceof Error ? error.message : String(error)})`;
    }
    const formsWhileChecking = await refundedPage.locator('.checkout-form').count();
    check(
      'refunded replay: the island keeps the hold and says the payment is being checked',
      checking.test(checkingText) && formsWhileChecking === 1,
      JSON.stringify({ checkingText, formsWhileChecking }),
    );

    const orderId = typeof first?.order_id === 'string' ? first.order_id : '';
    if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(orderId)) {
      throw new Error(`refunded replay: the first checkout returned no order id: ${intercepted[0]?.text}`);
    }
    const staged = sql(PG, 'commerce',
      `UPDATE orders SET status='refunded', terminal_outcome=NULL WHERE id='${orderId}' AND status='declined' RETURNING id`);

    await refundedPage.unroute(isCheckout);
    const replayPromise = checkoutResponse();
    await refundedPage.getByRole('button', { name: /^Pay / }).click();
    const replay = await replayPromise;
    const replayText = await replay.text();
    let replayBody = null;
    try {
      replayBody = JSON.parse(replayText);
    } catch {
      // Not JSON: the check below reports it.
    }
    const detached = await refundedPage.locator('.checkout-form')
      .waitFor({ state: 'detached' }).then(() => true, () => false);

    const stagedLines = staged.split('\n').filter((line) => line.trim() !== '');
    check(
      'refunded replay: exactly one declined order is staged as refunded',
      stagedLines.length === 1 && stagedLines[0].trim() === orderId,
      JSON.stringify({ staged, orderId }),
    );
    const replayKey = replay.request().headers()['idempotency-key'] ?? '';
    const replayPost = replay.request().postData() ?? '';
    check(
      'refunded replay: the replay sends the same Idempotency-Key and a byte-identical body',
      intercepted[0].key !== '' && intercepted[0].body !== '' &&
        replayKey === intercepted[0].key && replayPost === intercepted[0].body,
      JSON.stringify({ first: intercepted[0].key, replayKey, firstBody: intercepted[0].body, replayPost }),
    );
    check(
      'refunded replay: the replay answers 402 refunded with replay true',
      replay.status() === 402 && replayBody?.status === 'refunded' && replayBody?.replay === true &&
        replayBody?.order_id === orderId,
      `${replay.status()} ${replayText}`,
    );
    const refunded = 'Your payment was refunded and your order was not completed. Please select your tickets again.';
    const rendered = await liveText();
    check(
      'refunded replay: shows the exact refunded copy with no countdown',
      rendered === refunded,
      JSON.stringify({ rendered, detached }),
    );
    check(
      'refunded replay: the refunded copy is visible',
      (await live.isVisible()) && (await liveText()) === refunded,
      await liveText(),
    );
    check('refunded replay: closes the checkout form', (await refundedPage.locator('.checkout-form').count()) === 0);
    check(
      'refunded replay: enables Reserve',
      await refundedPage.getByRole('button', { name: 'Reserve', exact: true }).isEnabled(),
    );
  } finally {
    await refundedContext.close();
  }
} finally {
  await browser.close();
  if (!recorder.finish()) process.exitCode = 1;
}
