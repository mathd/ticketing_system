// Real-browser coverage for a staff refund that succeeded and whose answer was lost (BUG-11).
//
// Staff A's refund is ambiguous, so the page saves it as the order's one retry. Commerce then has it
// as completed. Staff B cannot replay it, because Commerce binds the key to A. The page asks Commerce's
// staff order detail, says that the refund completed, and gives B a fresh form that works. While
// Commerce still has the refund as pending, B gets the saved retry and no fresh form (the control).
//
// Run through ./scripts/browser.sh (make browser) with host Chrome.

import { chromium } from 'playwright-core';
import { ORGANIZER, provisionAdmin, resultRecorder, signIn, sql, submitForm } from './lib/support.mjs';
import { seedCapturedOperation, seedPaidOrder } from './lib/refund-orders.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const PG = process.env.POSTGRES_CONTAINER;
const CATALOG = process.env.CATALOG_CONTAINER;
if (!PG || !CATALOG) throw new Error('POSTGRES_CONTAINER or CATALOG_CONTAINER is unset; run through ./scripts/browser.sh');

const PATH = '/admin/orders';
const stamp = Date.now();
const staff = { a: `refund-completed-a-${stamp}@example.test`, b: `refund-completed-b-${stamp}@example.test` };
const password = 'correct horse battery staple';
const { check, finish } = resultRecorder('refund-completed browser spec');
for (const who of Object.values(staff)) provisionAdmin(CATALOG, who, password);
const order = seedPaidOrder(PG, 'completed', 3, 1250, stamp);
const refunds = (columns, where = 'true') =>
  sql(PG, 'commerce', `SELECT ${columns} FROM order_refunds WHERE order_id='${order.order}' AND ${where}`);

const browser = await chromium.launch({ channel: 'chrome' });
try {
  const pages = {};
  for (const [name, who] of Object.entries(staff)) {
    pages[name] = await (await browser.newContext({ baseURL: BASE })).newPage();
    await signIn(pages[name], who, password);
  }
  const fresh = (page) => page.locator('form.refund:has(h2:text("Refund this order"))');
  const retry = (page) => page.locator('form.refund:has(h2:text("Retry this refund"))');
  const lookUp = async (page) => {
    await page.goto(PATH, { waitUntil: 'domcontentloaded' });
    await page.fill('#order_id', order.order);
    await submitForm(page, page.getByRole('button', { name: 'Look it up' }));
  };

  // Payments has no operation for this order yet, so A's refund cannot finish and the page saves it.
  await lookUp(pages.a);
  const lostKey = await fresh(pages.a).locator('input[name="idempotency_key"]').inputValue();
  await fresh(pages.a).locator('#quantity').fill('2');
  await fresh(pages.a).locator('#reason').fill('two seats blocked');
  await submitForm(pages.a, fresh(pages.a).getByRole('button', { name: 'Refund' }));
  check('A: the refund without an answer is saved as a retry', (await retry(pages.a).locator('input[name="idempotency_key"]').inputValue()) === lostKey);
  check('A: Commerce has one pending refund', refunds("status || '|' || quantity") === 'pending|2');

  // The control: B sees A's retry while the refund is pending, and Commerce refuses B's repeat.
  seedCapturedOperation(PG, order, order.quantity * order.unit);
  await lookUp(pages.b);
  check('B, pending: the saved retry is offered', (await retry(pages.b).count()) === 1);
  check('B, pending: no fresh refund form', (await fresh(pages.b).count()) === 0);
  await submitForm(pages.b, retry(pages.b).getByRole('button', { name: 'Retry the same refund' }));
  check('B, pending: the refused repeat keeps the saved retry', (await retry(pages.b).locator('input[name="idempotency_key"]').inputValue()) === lostKey);
  check('B, pending: the repeat moved nothing', refunds("count(*) || '|' || min(status)") === '1|pending');

  // Commerce completes A's refund, as CompleteOrderRefund records it. No answer reaches the page.
  sql(PG, 'commerce', `BEGIN;
    UPDATE order_refunds SET status='completed', payment_fact_id=gen_random_uuid(), completed_at=now()
     WHERE order_id='${order.order}' AND organizer_id='${ORGANIZER}';
    UPDATE orders SET refunded_quantity=2, refunded_amount=2500, refund_status='partial' WHERE id='${order.order}';
    COMMIT;`);

  // B submits the saved retry that is still on the open page.
  await submitForm(pages.b, retry(pages.b).getByRole('button', { name: 'Retry the same refund' }));
  const notice = (await pages.b.locator('[data-refund-notice="retired"]').innerText()).replace(/\s+/g, ' ').trim();
  check(
    'B: the page says that Commerce completed the refund, with its quantity and terms',
    notice === 'Commerce completed the saved refund and refunded 2 ticket(s). Request: 2 ticket(s), reason “two seats blocked”. This page cannot confirm that the tickets are void. Submit a new refund below only for other tickets.',
    notice,
  );
  check('B: the page has no refund alert', (await pages.b.getByRole('alert').count()) === 0);
  check('B: the saved retry is gone', (await retry(pages.b).count()) === 0);
  const newKey = await fresh(pages.b).locator('input[name="idempotency_key"]').inputValue();
  check('B: the fresh form has a new key and no terms', newKey !== lostKey
    && (await fresh(pages.b).locator('#quantity').inputValue()) === '' && (await fresh(pages.b).locator('#reason').inputValue()) === '');

  // The order is usable: B refunds the third ticket.
  await fresh(pages.b).locator('#quantity').fill('1');
  await fresh(pages.b).locator('#reason').fill('third seat');
  await submitForm(pages.b, fresh(pages.b).getByRole('button', { name: 'Refund' }));
  const result = (await pages.b.locator('.refund-result').first().innerText()).trim();
  check('B: the refund of the other ticket goes through', result.includes('Commerce refunded 1 ticket(s)'), result);
  check('Commerce has the two refunds, and each ticket is refunded once',
    refunds("string_agg(status || ':' || quantity || ':' || idempotency_key, ',' ORDER BY quantity DESC)") === `completed:2:${lostKey},completed:1:${newKey}`
    && sql(PG, 'commerce', `SELECT refunded_quantity || '|' || refunded_amount || '|' || refund_status FROM orders WHERE id='${order.order}'`) === '3|3750|full');

  // A looks the order up again: nothing is left of the saved retry.
  await lookUp(pages.a);
  check('A: no saved retry after the completion', (await retry(pages.a).count()) === 0);
} finally {
  await browser.close();
}
if (!finish()) process.exit(1);
