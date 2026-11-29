// Real-browser coverage for the ticket-resend form (TKT-203, ADR-068).
//
// `make check` cannot verify this. Its smoke suite does submit back-office forms, but
// through a Go client that constructs its own target, headers, cookies and redirect
// behaviour — it does not read the rendered form action, reproduce browser-generated
// Origin/Referer and SameSite, or execute JavaScript. A broken action, cookie path or
// CSP rule passes `make check` and fails a real click (AGENTS.md; TKT-105, TKT-226).
//
// WHAT THIS SPEC CAN AND CANNOT SEE. The page submits a form POST; the call to access
// happens SERVER-side, inside the SSR handler, so counting requests from Playwright
// observes zero. So the assertions are what the browser can see — the submit, the
// redirect, the rendered result — and what the write LEFT BEHIND, re-read from the
// access database. Exactly, not "non-null": TKT-244's assertion stayed green through a
// truncation because it only checked for presence.

import { randomUUID } from 'node:crypto';
import { chromium } from 'playwright-core';
import { ORGANIZER, provisionAdmin, resultRecorder, signIn, sql, submitForm } from './lib/support.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const PG = process.env.POSTGRES_CONTAINER;
const CATALOG = process.env.CATALOG_CONTAINER;
if (!PG) throw new Error('POSTGRES_CONTAINER is unset; run through ./scripts/browser.sh');
if (!CATALOG) throw new Error('CATALOG_CONTAINER is unset; run through ./scripts/browser.sh');

const PATH = '/admin/orders';
const stamp = Date.now();
const identifier = `order-resend-${stamp}@example.test`;
const password = 'correct horse battery staple';
const reservationId = randomUUID();
// The first character is a hex letter, so the upper-case lookup below (TKT-615) always
// changes the spelling. The rest of the spec submits this lower-case form.
const orderId = `a${randomUUID().slice(1)}`;
const guestRef = randomUUID();
const buyerId = randomUUID();
const slotId = randomUUID();
const ticketTypeId = randomUUID();
// Two tickets, because a one-ticket fixture cannot tell "one event per delivery" from
// "one event per order".
const ticketIds = [randomUUID(), randomUUID()];

provisionAdmin(CATALOG, identifier, password);

// A distinctive address, so the COS-6 assertions below prove an ABSENCE that could
// actually have been present. A fixture with no buyer row at all would make the resend
// fail (commerce 404s on the address lookup) and the "no address on the page" check pass
// for the wrong reason — which is how the first run of this spec went.
const buyerEmail = `resend-buyer-${stamp}@example.test`;

// The commerce half: a completed order with a real buyer record, so the console renders,
// offers the form, and access can resolve the address the way it does in production.
sql(
  PG,
  'commerce',
  `INSERT INTO buyer_pii (buyer_id, name, email)
   VALUES ('${buyerId}', 'Resend Buyer', '${buyerEmail}');
   INSERT INTO reservations
     (id, organizer_id, hold_id, slot_id, ticket_type_id, buyer_id, quantity,
      unit_amount, total_amount, face_value_amount, currency, status)
   VALUES
     ('${reservationId}', '${ORGANIZER}', '${randomUUID()}', '${slotId}',
      '${ticketTypeId}', '${buyerId}', 2, 1250, 2500, 2500, 'EUR', 'completed');
   INSERT INTO orders
     (id, reservation_id, status, idempotency_key, request_fingerprint, guest_order_ref)
   VALUES
     ('${orderId}', '${reservationId}', 'completed', 'browser-resend-${stamp}',
      'browser-resend-${stamp}', '${guestRef}');`,
);

// The access half: two issued tickets for that order.
//
// Tickets only — NO lifecycle_events rows are inserted here. Every lifecycle event must
// go through the signed append path, and a direct insert reads as tampering to
// `access verify-lifecycle`, which runs in the gate (AGENTS.md, ADR-021). So this spec
// asserts what the RESEND writes; the already-delivered case is covered where it can be
// driven honestly, in the store and smoke tiers.
sql(
  PG,
  'access',
  ticketIds
    .map(
      (id) =>
        `INSERT INTO tickets
           (id, order_id, guest_order_ref, organizer_id, buyer_id, slot_id, ticket_type_id,
            qr_payload, issued_at)
         VALUES
           ('${id}', '${orderId}', '${guestRef}', '${ORGANIZER}', '${buyerId}', '${slotId}',
            '${ticketTypeId}', 'browser-spec-credential', now());`,
    )
    .join('\n'),
);

const countAccess = (where) => Number(sql(PG, 'access', `SELECT count(*) FROM ${where}`));
const ticketList = ticketIds.map((id) => `'${id}'`).join(',');

const { check, finish } = resultRecorder('order-resend browser spec');
const browser = await chromium.launch({ channel: 'chrome' });

try {
  const context = await browser.newContext({ baseURL: BASE });
  const page = await context.newPage();
  await signIn(page, identifier, password);

  await page.goto(PATH, { waitUntil: 'domcontentloaded' });
  await page.fill('#order_id', orderId);
  await submitForm(page, page.getByRole('button', { name: 'Look it up' }));

  const resendForm = page.locator("form.refund:has(h2:text(\"Re-send this order's tickets\"))");
  check('a completed order renders the resend form', (await resendForm.count()) === 1);

  // COS-2, in the rendered DOM. The destination must be UNSUBMITTABLE, not validated:
  // there must be no input for it at all, of any kind — including a hidden one, which
  // always submits and would read as present-and-empty rather than absent (TKT-236).
  const names = await resendForm.locator('input, select, textarea').evaluateAll((els) =>
    els.map((e) => e.getAttribute('name')),
  );
  check(
    'the resend form carries no recipient field of any kind',
    !names.some((n) => /mail|address|recipient|to$|dest/i.test(n ?? '')),
    JSON.stringify(names),
  );
  check(
    'the resend form submits only the fields the server decides from',
    JSON.stringify([...names].sort()) ===
      JSON.stringify(['_action', 'idempotency_key', 'order_id', 'ticket_ref']),
    JSON.stringify(names),
  );

  const key = await resendForm.locator('input[name="idempotency_key"]').inputValue();
  check('the rendered resend form carries a server-minted key', /^[0-9a-f-]{36}$/i.test(key), key);

  check('no resend has happened yet', countAccess(`redelivery_attempts WHERE ticket_id IN (${ticketList})`) === 0);

  // The submit itself — the thing only a browser can prove. A wrong form action, a
  // cookie path that drops the session, or a CSP rule blocking the post all fail here
  // and pass `make check`.
  const request = await submitForm(
    page,
    resendForm.getByRole('button', { name: 'Re-send to the address on file' }),
  );
  check(
    'the resend form posts to the order console',
    new URL(request.url()).pathname === PATH,
    request.url(),
  );

  const rendered = await page.locator('.refund-result').innerText();
  check('the page reports the resend', rendered.includes('Handed to the mail transport'), rendered);
  check('the page states the destination is the address on file', rendered.includes('address already on file'));

  // COS-6 at the boundary the value would cross on its way to a human: the buyer's
  // address must not appear on the rendered page, nor a capability link.
  const html = await page.content();
  // The SEEDED address specifically, not a generic email-shaped pattern: the value that
  // must not appear is the one the resend actually resolved and handed to the transport.
  check('the rendered page shows no buyer address', !html.includes(buyerEmail));
  check(
    'the resend result shows nothing email-shaped at all',
    !/[\w.+-]+@[\w-]+\.[\w.]+/.test(await page.locator('.refund-result').innerText()),
  );
  check('the rendered page shows no ticket capability link', !html.includes('/en/tickets/'));
  check('the rendered page does not leak the guest reference', !html.includes(guestRef));

  // What the write LEFT BEHIND, re-read exactly.
  check(
    'the submit wrote one resend attempt per ticket',
    countAccess(`redelivery_attempts WHERE ticket_id IN (${ticketList})`) === ticketIds.length,
  );
  check(
    'the submit appended one redelivered event per ticket',
    countAccess(
      `lifecycle_events WHERE event_type='redelivered' AND ticket_id IN (${ticketList})`,
    ) === ticketIds.length,
  );
  check(
    'the resend bound its request to this order',
    sql(PG, 'access', `SELECT order_id::text FROM redelivery_requests WHERE order_id='${orderId}'`) === orderId,
  );

  // COS-7 through a real double submit of ONE key.
  //
  // Not page.goBack(): the console sets Cache-Control: no-store (ADR-004's "never"
  // tier), so the POST result cannot be re-fetched from cache and goBack fails with
  // ERR_CACHE_MISS. That is the page behaving correctly, and the first run of this spec
  // crashed on it.
  //
  // Instead, re-render the form and REPLACE its key with the one already used. The page
  // mints a fresh key per rendered form — which is right, a deliberate second resend
  // should be a second request — so the double-click case is specifically the same key
  // arriving twice, and forcing that is the only way to submit it from a browser.
  await page.goto(PATH, { waitUntil: 'domcontentloaded' });
  await page.fill('#order_id', orderId);
  await submitForm(page, page.getByRole('button', { name: 'Look it up' }));

  const againForm = page.locator("form.refund:has(h2:text(\"Re-send this order's tickets\"))");
  const freshKey = await againForm.locator('input[name="idempotency_key"]').inputValue();
  check('a re-rendered resend form mints a NEW key', freshKey !== key, freshKey);

  await againForm
    .locator('input[name="idempotency_key"]')
    .evaluate((el, value) => {
      el.value = value;
    }, key);
  await submitForm(page, againForm.getByRole('button', { name: 'Re-send to the address on file' }));

  check(
    'the page reports the second submit of one key as a replay',
    (await page.locator('.refund-result').innerText()).includes('replayed it rather than sending again'),
    await page.locator('.refund-result').innerText(),
  );
  check(
    'resubmitting the same key sent nothing further',
    countAccess(`redelivery_attempts WHERE ticket_id IN (${ticketList})`) === ticketIds.length,
  );
  check(
    'resubmitting the same key appended no further trail events',
    countAccess(
      `lifecycle_events WHERE event_type='redelivered' AND ticket_id IN (${ticketList})`,
    ) === ticketIds.length,
  );

  // TKT-615: an ambiguous resend, then a lookup of the same order in upper case.
  //
  // The lookup must offer the ORIGINAL key. A fresh key is a second request: it claims
  // the tickets again and consumes another slot in the per-order bound (ADR-068).
  //
  // The ambiguity is real, not simulated. Access commits the request and its attempts
  // before it resolves the address. With this buyer's address empty, the address client
  // refuses it, Access answers 500, and the page reports an unconfirmed outcome. The
  // retry then runs with the address restored and must settle the same attempts.
  await page.goto(PATH, { waitUntil: 'domcontentloaded' });
  await page.fill('#order_id', orderId);
  await submitForm(page, page.getByRole('button', { name: 'Look it up' }));
  const thirdForm = page.locator("form.refund:has(h2:text(\"Re-send this order's tickets\"))");
  const ambiguousKey = await thirdForm.locator('input[name="idempotency_key"]').inputValue();
  check(
    'the lookup before the ambiguous resend mints a new key',
    /^[0-9a-f-]{36}$/i.test(ambiguousKey) && ambiguousKey !== key && ambiguousKey !== freshKey,
    ambiguousKey,
  );
  // The key comes from the rendered page and is interpolated into the SQL below, which
  // runs as the postgres role. Stop here unless it is exactly a UUID.
  if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(ambiguousKey)) {
    throw new Error(`the rendered resend key is not a UUID: ${JSON.stringify(ambiguousKey)}`);
  }

  sql(PG, 'commerce', `UPDATE buyer_pii SET email = '' WHERE buyer_id = '${buyerId}'`);
  try {
    const ambiguousPost = await submitForm(
      page,
      thirdForm.getByRole('button', { name: 'Re-send to the address on file' }),
    );
    check(
      'the ambiguous resend posts the lower-case order',
      new URLSearchParams(ambiguousPost.postData() ?? '').get('order_id') === orderId,
      ambiguousPost.postData() ?? '',
    );
  } finally {
    sql(PG, 'commerce', `UPDATE buyer_pii SET email = '${buyerEmail}' WHERE buyer_id = '${buyerId}'`);
  }
  const ambiguousText = await page.locator('.refund-result').innerText();
  check(
    'the page reports the resend as unconfirmed',
    ambiguousText.includes('may have gone out'),
    ambiguousText,
  );
  const ambiguousRequest = `organizer_id='${ORGANIZER}' AND idempotency_key='${ambiguousKey}'`;
  check(
    'Access committed one request under the ambiguous key',
    countAccess(`redelivery_requests WHERE ${ambiguousRequest} AND order_id='${orderId}'`) === 1,
  );
  check(
    'both attempts under the ambiguous key are pending',
    countAccess(
      `redelivery_attempts WHERE ${ambiguousRequest} AND accepted_at IS NULL AND ticket_id IN (${ticketList})`,
    ) === ticketIds.length,
  );
  check(
    'the ambiguous resend appended no trail events',
    countAccess(
      `lifecycle_events WHERE event_type='redelivered' AND ticket_id IN (${ticketList})`,
    ) === ticketIds.length,
  );

  const upperOrderId = orderId.toUpperCase();
  await page.goto(PATH, { waitUntil: 'domcontentloaded' });
  await page.fill('#order_id', upperOrderId);
  await submitForm(page, page.getByRole('button', { name: 'Look it up' }));
  const statusText = await page.locator('body').innerText();
  check(
    'the upper-case lookup renders the completed order',
    statusText.includes('Commerce reports this order as completed'),
    statusText.includes('Commerce reports this order as completed') ? '' : statusText.slice(0, 400),
  );
  const resumeForm = page.locator('form.refund:has(input[name="_action"][value="resend"])');
  check('the upper-case lookup renders one resend form', (await resumeForm.count()) === 1);
  const resumeKey = await resumeForm.locator('input[name="idempotency_key"]').inputValue();
  check('the upper-case lookup offers the ambiguous key', resumeKey === ambiguousKey, resumeKey);
  const resumeButton = resumeForm.getByRole('button', { name: 'Retry the same resend' });
  const canResume = resumeKey === ambiguousKey && (await resumeButton.isVisible());
  check('the upper-case lookup offers the retry, not a fresh resend', canResume);

  if (canResume) {
    const requestsBefore = countAccess(`redelivery_requests WHERE order_id='${orderId}'`);
    const redeliveredEvents = (ticketId) =>
      countAccess(`lifecycle_events WHERE event_type='redelivered' AND ticket_id='${ticketId}'`);
    const eventsBefore = ticketIds.map(redeliveredEvents);
    const retry = await submitForm(page, resumeButton);
    const posted = new URLSearchParams(retry.postData() ?? '');
    check('the retry posts to the order console', new URL(retry.url()).pathname === PATH, retry.url());
    check(
      'the retry posts the resend, the upper-case order and the original key',
      posted.get('_action') === 'resend' &&
        posted.get('order_id') === orderId.toUpperCase() &&
        posted.get('order_id') !== orderId &&
        posted.get('idempotency_key') === ambiguousKey,
      retry.postData() ?? '',
    );

    const retryResult = page.locator('.refund-result');
    const retryText = (await retryResult.count()) === 1 ? await retryResult.innerText() : '';
    // Access's count is the one <strong> in the result line; compare it exactly, so 12 or 22 fail.
    const retryCount = (await retryResult.count()) === 1 ? (await retryResult.locator('strong').innerText()).trim() : '';
    check('the page reports the resend for exactly 2 tickets', retryCount === String(ticketIds.length), retryText);
    const nextForm = page.locator("form.refund:has(h2:text(\"Re-send this order's tickets\"))");
    check(
      'the page then offers a fresh resend',
      (await nextForm.count()) === 1 &&
        (await nextForm.getByRole('button', { name: 'Re-send to the address on file' }).isVisible()) &&
        (await nextForm.locator('input[name="idempotency_key"]').inputValue()) !== ambiguousKey,
    );

    // Access's own record. The upstream call runs inside SSR, so only the database
    // shows the key Access received and what it did under it.
    check(
      'the retry created no further request for the order',
      countAccess(`redelivery_requests WHERE order_id='${orderId}'`) === requestsBefore,
    );
    check(
      'the retry accepted both attempts under the original key',
      countAccess(
        `redelivery_attempts WHERE ${ambiguousRequest} AND accepted_at IS NOT NULL AND ticket_id IN (${ticketList})`,
      ) === ticketIds.length,
    );
    ticketIds.forEach((ticketId, i) => {
      check(
        `the retry appended one redelivered event for ticket ${i + 1}`,
        redeliveredEvents(ticketId) === eventsBefore[i] + 1,
      );
    });
  }

  // TKT-616: a decided refusal. Access holds no tickets for this second completed
  // order, so it answers 503 "tickets not issued yet" before it saves anything, and
  // the client reads that as `not-yet`. Nothing is left to resume under the refused
  // key, so the page answers 200, shows Access's message, and offers a FRESH key.
  const bareReservationId = randomUUID();
  const bareOrderId = randomUUID();
  sql(
    PG,
    'commerce',
    `INSERT INTO reservations
       (id, organizer_id, hold_id, slot_id, ticket_type_id, buyer_id, quantity,
        unit_amount, total_amount, face_value_amount, currency, status)
     VALUES
       ('${bareReservationId}', '${ORGANIZER}', '${randomUUID()}', '${slotId}',
        '${ticketTypeId}', '${buyerId}', 1, 1250, 1250, 1250, 'EUR', 'completed');
     INSERT INTO orders
       (id, reservation_id, status, idempotency_key, request_fingerprint, guest_order_ref)
     VALUES
       ('${bareOrderId}', '${bareReservationId}', 'completed', 'browser-resend-bare-${stamp}',
        'browser-resend-bare-${stamp}', '${randomUUID()}');`,
  );
  await page.goto(PATH, { waitUntil: 'domcontentloaded' });
  await page.fill('#order_id', bareOrderId);
  await submitForm(page, page.getByRole('button', { name: 'Look it up' }));
  const bareForm = page.locator('form.refund:has(input[name="_action"][value="resend"])');
  check('the order without tickets renders one resend form', (await bareForm.count()) === 1);
  const refusedKey = await bareForm.locator('input[name="idempotency_key"]').inputValue();

  const refusedPost = await submitForm(
    page,
    bareForm.getByRole('button', { name: 'Re-send to the address on file' }),
  );
  const refusedFields = new URLSearchParams(refusedPost.postData() ?? '');
  check(
    'the refused resend posts its order and key to the order console',
    new URL(refusedPost.url()).pathname === PATH &&
      refusedFields.get('_action') === 'resend' &&
      refusedFields.get('order_id') === bareOrderId &&
      refusedFields.get('idempotency_key') === refusedKey,
    `${refusedPost.url()} ${refusedPost.postData() ?? ''}`,
  );
  const refusedStatus = (await refusedPost.response())?.status();
  check('the Back Office answers 200 for the decided refusal', refusedStatus === 200, String(refusedStatus));
  const refusal = page.locator('.refund-result p.error');
  const refusalText = (await refusal.count()) === 1 ? (await refusal.innerText()).trim() : '';
  check('the page shows the Access refusal exactly', refusalText === 'tickets not issued yet', refusalText);
  const afterRefusal = page.locator('form.refund:has(input[name="_action"][value="resend"])');
  const afterKey = (await afterRefusal.count()) === 1
    ? await afterRefusal.locator('input[name="idempotency_key"]').inputValue()
    : '';
  check(
    'the page then offers a fresh resend key',
    /^[0-9a-f-]{36}$/i.test(afterKey) &&
      afterKey !== refusedKey &&
      (await afterRefusal.getByRole('button', { name: 'Re-send to the address on file' }).isVisible()),
    `${refusedKey} -> ${afterKey}`,
  );
  check(
    'the page does not say the refused mail may have gone out',
    !(await page.locator('.refund-result').innerText()).includes('may have gone out'),
  );
  check(
    'Access saved no resend request for the order without tickets',
    countAccess(`redelivery_requests WHERE order_id='${bareOrderId}'`) === 0,
  );
} finally {
  await browser.close();
}

if (!finish()) process.exit(1);
