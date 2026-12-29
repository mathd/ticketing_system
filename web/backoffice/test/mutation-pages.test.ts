// @vitest-environment node
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import {
  type Answer,
  clearClientUrls,
  type Hit,
  jsonAnswer,
  pointClientsAt,
  type RedirectPair,
  redirectAnswer,
  startRedirectPair,
} from './redirect-fixture';

const STAFF = '60000000-0000-4000-8000-000000000001';
const ORGANIZER = '00000000-0000-4000-8000-000000000001';
const VENUE = '10000000-0000-4000-8000-000000000001';
const OTHER_VENUE = '10000000-0000-4000-8000-000000000002';
const EVENT = '30000000-0000-4000-8000-000000000001';
const PERFORMANCE = '40000000-0000-4000-8000-000000000001';
const SLOT = '80000000-0000-4000-8000-000000000001';
const ORDER = '90000000-0000-4000-8000-000000000001';
const REFUND_KEY = 'a0000000-0000-4000-8000-000000000001';
const OTHER_REFUND_KEY = 'a0000000-0000-4000-8000-000000000002';
const ASSERTION = `v2.catalog-org/test.${STAFF}.${ORGANIZER}.99999999999.${'A'.repeat(86)}`;

const principal = {
  staffId: STAFF,
  organizerId: ORGANIZER,
  role: 'admin' as const,
  organizerAssertion: ASSERTION,
};

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

async function renderPage(
  path: string,
  request: Request,
  params: Record<string, string> = {},
  staff: typeof principal = principal,
): Promise<Response> {
  const { experimental_AstroContainer } = await import('astro/container');
  const container = await experimental_AstroContainer.create({ astroConfig: { base: '/admin' } });
  const mod = await import(/* @vite-ignore */ path);
  return container.renderToResponse(mod.default, {
    request,
    params,
    locals: { staff },
    routeType: 'page',
    partial: false,
  });
}

function post(path: string, fields: Record<string, string>): Request {
  return new Request(`http://backoffice.test${path}`, {
    method: 'POST',
    headers: { 'content-type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams(fields),
  });
}

function venues() {
  return {
    venues: [
      {
        id: VENUE,
        organizer_id: ORGANIZER,
        name: 'Hall',
        ga_capacity: 100,
        created_at: '2026-09-01T10:00:00Z',
      },
      {
        id: OTHER_VENUE,
        organizer_id: ORGANIZER,
        name: 'Arena',
        ga_capacity: 200,
        created_at: '2026-09-01T10:00:00Z',
      },
    ],
  };
}

/** Folds runs of whitespace, as a reader sees the rendered text. */
function squash(text: string) {
  return text.replace(/\s+/g, ' ').trim();
}

/** The order page's retirement notice, with its whitespace folded, or undefined. */
function retirementNotice(html: string) {
  const m = html.match(/<p role="status" data-refund-notice="retired"[^>]*>([\s\S]*?)<\/p>/)?.[1];
  return m === undefined ? undefined : squash(m);
}

/** The order page's notice about an observed refund that no form carries (D49), or undefined. */
function reconcileNotice(html: string) {
  const m = html.match(/<p role="status" data-refund-notice="reconcile"[^>]*>([\s\S]*?)<\/p>/)?.[1];
  return m === undefined ? undefined : squash(m);
}

/** The order page's refund-in-progress status, with its whitespace folded, or undefined. */
function progressNotice(html: string) {
  const m = html.match(/<p role="status" data-refund-notice="in-progress"[^>]*>([\s\S]*?)<\/p>/)?.[1];
  return m === undefined ? undefined : squash(m);
}

/** The order page's one alert, with its whitespace folded, or undefined. */
function refundAlert(html: string) {
  const m = html.match(/<p class="error" role="alert"[^>]*>([\s\S]*?)<\/p>/)?.[1];
  return m === undefined ? undefined : squash(m);
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

beforeEach(() => {
  vi.resetModules();
  process.env.CATALOG_STAFF_WRITE_TOKEN = 'catalog-test-token';
  process.env.COMMERCE_STAFF_WRITE_TOKEN = 'commerce-test-token';
  process.env.INVENTORY_STAFF_WRITE_TOKEN = 'inventory-test-token';
});

afterEach(() => {
  vi.unstubAllGlobals();
  delete process.env.CATALOG_STAFF_WRITE_TOKEN;
  delete process.env.COMMERCE_STAFF_WRITE_TOKEN;
  delete process.env.INVENTORY_STAFF_WRITE_TOKEN;
});

describe('the order page gates unresolved refunds before dispatch', () => {
  it('refuses a crafted fresh key and renders the server-tracked retry', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, {
      orderId: ORDER,
      quantity: 2,
      reason: 'original request',
      idempotencyKey: REFUND_KEY,
    });
    let refundWrites = 0;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (init?.method === 'POST') {
        refundWrites++;
        throw new Error(`unexpected refund dispatch: ${url}`);
      }
      if (url.includes(`/api/commerce/orders/${ORDER}`)) {
        return json({ order_id: ORDER, status: 'completed' });
      }
      throw new Error(`unexpected request: ${url}`);
    }));

    const response = await renderPage(
      '../src/pages/orders.astro',
      post('/admin/orders', {
        _action: 'refund',
        order_id: ORDER,
        quantity: '1',
        reason: 'crafted replacement',
        idempotency_key: OTHER_REFUND_KEY,
      }),
    );
    const html = await response.text();

    expect(refundWrites).toBe(0);
    expect(html).toContain('already has an unresolved refund');
    expect(html).toContain(`name="idempotency_key" value="${REFUND_KEY}"`);
    expect(html).toContain('name="quantity" value="2"');
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toMatchObject({
      idempotencyKey: REFUND_KEY,
      quantity: 2,
      reason: 'original request',
    });
  }, 30_000);

  it('blocks a stale second form while the first key is in flight', async () => {
    const firstWrite = deferred<Response>();
    let refundWrites = 0;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (init?.method === 'POST') {
        refundWrites++;
        if (refundWrites > 1) throw new Error(`unexpected second refund dispatch: ${url}`);
        return firstWrite.promise;
      }
      if (url.includes(`/api/commerce/orders/${ORDER}`)) {
        return json({ order_id: ORDER, status: 'completed' });
      }
      throw new Error(`unexpected request: ${url}`);
    }));

    const firstRender = renderPage(
      '../src/pages/orders.astro',
      post('/admin/orders', {
        _action: 'refund',
        order_id: ORDER,
        quantity: '2',
        reason: 'first form',
        idempotency_key: REFUND_KEY,
      }),
    );
    await vi.waitFor(() => expect(refundWrites).toBe(1));

    const staleResponse = await renderPage(
      '../src/pages/orders.astro',
      post('/admin/orders', {
        _action: 'refund',
        order_id: ORDER,
        quantity: '1',
        reason: 'stale form',
        idempotency_key: OTHER_REFUND_KEY,
      }),
    );
    // The first key holds the order's active claim, not a saved retry (TKT-616).
    expect(await staleResponse.text()).toContain('Another refund request for this order was in progress');
    expect(refundWrites).toBe(1);

    firstWrite.resolve(json({ error: 'response lost after commit' }, 502));
    await firstRender;
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toMatchObject({
      idempotencyKey: REFUND_KEY,
    });
  }, 30_000);
});

// TKT-525 S2 (D12). The saved retry's refund was recorded abandoned by an
// operator. Submitting the retry gets commerce's 409 `refund_abandoned`; the page
// retires THAT saved key and renders a blank refund form with a fresh key. A
// generic 409 keeps the saved retry, exactly as before.
describe('the order page retires a saved retry only when commerce says it was abandoned', () => {
  async function submitSavedRetry(answer: Response) {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, {
      orderId: ORDER,
      quantity: 2,
      reason: 'original request',
      idempotencyKey: REFUND_KEY,
    });
    const writes: { url: string; key: string | null }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (init?.method === 'POST') {
        writes.push({ url, key: new Headers(init.headers).get('Idempotency-Key') });
        return answer;
      }
      if (url.includes(`/api/commerce/orders/${ORDER}`)) {
        return json({ order_id: ORDER, status: 'completed' });
      }
      throw new Error(`unexpected request: ${url}`);
    }));
    const response = await renderPage(
      '../src/pages/orders.astro',
      post('/admin/orders', {
        _action: 'refund',
        order_id: ORDER,
        quantity: '2',
        reason: 'original request',
        idempotency_key: REFUND_KEY,
      }),
    );
    return { html: await response.text(), writes, unresolvedRefunds };
  }

  it('renders a fresh blank form after refund_abandoned', async () => {
    const { html, writes, unresolvedRefunds } = await submitSavedRetry(
      json({ error: 'refund abandoned', code: 'refund_abandoned' }, 409),
    );
    expect(writes).toEqual([{ url: expect.stringContaining(`/internal/orders/${ORDER}/refunds`), key: REFUND_KEY }]);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(html).not.toContain('Retry the same refund');
    expect(html).not.toContain(`value="${REFUND_KEY}"`);
    const keys = [...html.matchAll(/name="idempotency_key" value="([0-9a-f-]{36})"/g)].map((m) => m[1]);
    expect(keys.length).toBeGreaterThan(0);
    expect(keys).not.toContain(REFUND_KEY);
    expect(html).not.toContain('name="quantity" value="2"');
    // The alert names the request it is about; the fresh form does not carry its reason.
    expect(html).not.toContain('value="original request"');
    // The coded refusal states the fact, then the instruction, because a fresh form is
    // rendered. This response retired nothing: the handler settled the key.
    expect(refundAlert(html)).toBe(
      'An operator recorded this refund as abandoned. Request: 2 ticket(s), reason “original request”. If the buyer is still owed, submit a new refund below.',
    );
    expect(retirementNotice(html)).toBeUndefined();
  }, 30_000);

  it('keeps the saved retry after a generic 409', async () => {
    const { html, unresolvedRefunds } = await submitSavedRetry(json({ error: 'refund unresolved' }, 409));
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toMatchObject({ idempotencyKey: REFUND_KEY });
    expect(html).toContain('Retry the same refund');
    expect(html).toContain(`name="idempotency_key" value="${REFUND_KEY}"`);
    // A4-1. A decided refusal of a live retry: the alert states what the exact key
    // guarantees and keeps the staff-identity guidance. It does not promise a replay,
    // because Commerce can refuse a repeat from another staff member.
    expect(refundAlert(html)).toBe(
      'refund unresolved Request: 2 ticket(s), reason “original request”. The retry form below carries the same key, so a repeat cannot create a second refund. If another staff member submitted the original request, Commerce can refuse your repeat: ask that staff member to retry it, or reconcile the refund.',
    );
  }, 30_000);
});

// TKT-525 R2-1. Staff A's refund was ambiguous, so the process saved A's retry.
// An operator then recorded that refund as abandoned. Staff B of the same
// organizer submits the saved retry: commerce compares the actor-bound
// fingerprint and answers a generic 409, never `refund_abandoned`. The page asks
// commerce's staff order detail, retires the saved retry only when it confirms
// the abandonment of this exact organizer, order and key, and offers B a blank
// form with a fresh key. The retry it sent kept A's original terms.
describe('another staff member retires a saved retry that an operator abandoned', () => {
  const STAFF_B = '60000000-0000-4000-8000-000000000002';
  const staffB = {
    ...principal,
    staffId: STAFF_B,
    organizerAssertion: `v2.catalog-org/test.${STAFF_B}.${ORGANIZER}.99999999999.${'B'.repeat(86)}`,
  };

  function staffDetail(abandoned: boolean, organizer = ORGANIZER, orderId = ORDER) {
    return json({
      order_id: orderId,
      organizer_id: organizer,
      status: 'completed',
      refunds: [{ refund_id: 'b0000000-0000-4000-8000-000000000001', idempotency_key: REFUND_KEY, abandoned }],
    });
  }

  async function asStaffB(fields: Record<string, string>, detail: () => Response, savedOrderId = ORDER) {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, {
      orderId: savedOrderId,
      quantity: 2,
      reason: 'original request',
      idempotencyKey: REFUND_KEY,
    });
    const writes: { key: string | null; body: unknown; assertion: string | null }[] = [];
    const reads: (string | null)[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const headers = new Headers(init?.headers);
      if (init?.method === 'POST') {
        writes.push({
          key: headers.get('Idempotency-Key'),
          body: JSON.parse(String(init.body)),
          assertion: headers.get('X-Catalog-Organizer-Assertion'),
        });
        return json({ error: 'refund idempotency key reused with a different request' }, 409);
      }
      const order = savedOrderId.toLowerCase();
      if (url.toLowerCase().endsWith(`/internal/orders/${order}`)) {
        reads.push(headers.get('X-Catalog-Organizer-Assertion'));
        return detail();
      }
      if (url.toLowerCase().includes(`/api/commerce/orders/${order}`)) {
        return json({ order_id: order, status: 'completed' });
      }
      throw new Error(`unexpected request: ${url}`);
    }));
    const response = await renderPage('../src/pages/orders.astro', post('/admin/orders', fields), {}, staffB);
    return { html: await response.text(), writes, reads, unresolvedRefunds };
  }

  const savedRetry = {
    _action: 'refund',
    order_id: ORDER,
    quantity: '2',
    reason: 'original request',
    idempotency_key: REFUND_KEY,
  };

  function freshKeys(html: string) {
    return [...html.matchAll(/name="idempotency_key" value="([0-9a-f-]{36})"/g)].map((m) => m[1]);
  }

  it('retires it after the retry is refused and offers a blank form with a fresh key', async () => {
    const { html, writes, reads, unresolvedRefunds } = await asStaffB(savedRetry, () => staffDetail(true));
    // The retry carried A's original terms and B's session identity.
    expect(writes).toEqual([{
      key: REFUND_KEY,
      body: { quantity: 2, actor: STAFF_B, reason: 'original request' },
      assertion: staffB.organizerAssertion,
    }]);
    expect(reads).toEqual([staffB.organizerAssertion]);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(html).not.toContain('Retry the same refund');
    // The notice names the saved request it retired (A4) and keeps the instruction
    // apart from the fact (TKT-616).
    expect(retirementNotice(html)).toBe(
      'An operator recorded the saved refund as abandoned: 2 ticket(s), reason “original request”. If the buyer is still owed, submit a new refund below.',
    );
    expect(html).not.toContain('Nothing was sent');
    const keys = freshKeys(html);
    expect(keys.length).toBeGreaterThan(0);
    expect(keys).not.toContain(REFUND_KEY);
    expect(html).not.toContain('name="quantity" value="2"');
    expect(html).not.toContain('value="original request"');
  }, 30_000);

  it('retires it on a plain lookup, before any write', async () => {
    const { html, writes, unresolvedRefunds } = await asStaffB(
      { _action: 'lookup', order_id: ORDER, ticket_ref: '' },
      () => staffDetail(true),
    );
    expect(writes).toEqual([]);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(html).not.toContain('Retry the same refund');
    expect(freshKeys(html)).not.toContain(REFUND_KEY);
  }, 30_000);

  // R3-2. Staff A looked the order up by its uppercase UUID, so the saved retry
  // and its form carry that spelling. Commerce's staff read answers the same
  // order in canonical lowercase. The order is the same, so the retry retires.
  it('retires it when the saved order id is uppercase and commerce answers lowercase', async () => {
    const lower = '9abcdef0-0000-4000-8000-0000000000ab';
    const upper = lower.toUpperCase();
    const { html, writes, reads, unresolvedRefunds } = await asStaffB(
      { ...savedRetry, order_id: upper },
      () => staffDetail(true, ORGANIZER, lower),
      upper,
    );
    expect(writes).toHaveLength(1);
    expect(reads).toEqual([staffB.organizerAssertion]);
    expect(unresolvedRefunds.find(ORGANIZER, upper)).toBeUndefined();
    expect(html).not.toContain('Retry the same refund');
    // The notice names the saved request it retired (A4) and keeps the instruction
    // apart from the fact (TKT-616).
    expect(retirementNotice(html)).toBe(
      'An operator recorded the saved refund as abandoned: 2 ticket(s), reason “original request”. If the buyer is still owed, submit a new refund below.',
    );
    expect(html).not.toContain('Nothing was sent');
    const keys = freshKeys(html);
    expect(keys.length).toBeGreaterThan(0);
    expect(keys).not.toContain(REFUND_KEY);
  }, 30_000);

  // BUG-11. A's refund succeeded and only its answer was lost. B cannot replay it, because
  // Commerce binds the key to A. The staff read says that it completed.
  const completedDetail = (row: Record<string, unknown> = {}) => json({
    order_id: ORDER,
    organizer_id: ORGANIZER,
    status: 'completed',
    refunds: [{
      refund_id: 'b0000000-0000-4000-8000-000000000001', idempotency_key: REFUND_KEY, abandoned: false, status: 'completed', quantity: 2, ...row,
    }],
  });

  it.each([
    ['a plain lookup', { _action: 'lookup', order_id: ORDER, ticket_ref: '' }],
    ['a retry that Commerce refuses', savedRetry],
  ])('shows the completed refund after %s and lets the order be used', async (_name, fields) => {
    const { html, unresolvedRefunds } = await asStaffB(fields, () => completedDetail());
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(retirementNotice(html)).toBe(
      'Commerce completed the saved refund and refunded 2 ticket(s). Request: 2 ticket(s), reason “original request”. This page cannot confirm that the tickets are void. Submit a new refund below only for other tickets.',
    );
    expect(html).not.toContain('Retry the same refund');
    expect(html).not.toContain('role="alert"');
    expect(freshKeys(html)).not.toContain(REFUND_KEY);
    expect(freshKeys(html).length).toBeGreaterThan(0);
    expect(html).not.toContain('value="original request"');
  }, 30_000);

  it('names the quantity of Commerce when the saved request has another one', async () => {
    const { html } = await asStaffB({ _action: 'lookup', order_id: ORDER, ticket_ref: '' }, () => completedDetail({ quantity: 1 }));
    expect(retirementNotice(html)).toContain('refunded 1 ticket(s). Request: 2 ticket(s)');
  }, 30_000);

  it.each([
    ['the refund is not abandoned', () => staffDetail(false)],
    ['the refund is still pending', () => completedDetail({ status: 'pending' })],
    ['the read names another organizer', () => staffDetail(true, '00000000-0000-4000-8000-000000000009')],
    // D35: a commerce build older than the `abandoned` flag answers without it.
    ['the read has no abandoned flag', () => json({
      order_id: ORDER,
      organizer_id: ORGANIZER,
      status: 'completed',
      refunds: [{ refund_id: 'b0000000-0000-4000-8000-000000000001', idempotency_key: REFUND_KEY }],
    })],
    ['the read is unavailable', () => json({ error: 'down' }, 500)],
  ])('keeps it when %s', async (_name, detail) => {
    const { html, unresolvedRefunds } = await asStaffB(savedRetry, detail);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toMatchObject({ idempotencyKey: REFUND_KEY, reason: 'original request' });
    expect(html).toContain('Retry the same refund');
    expect(html).toContain(`name="idempotency_key" value="${REFUND_KEY}"`);
  }, 30_000);
});

// TKT-602 (COS2, ADR-088). A redirect from Commerce is not an answer from
// Commerce. Native fetch and the shared loopback fixture: the first hop stands in
// for COMMERCE_URL and GATEWAY_URL, and the target is another origin whose answer
// would settle the saved key if fetch followed the redirect. The page must keep
// the original key K, its terms and the retry form, and must not offer a fresh
// refund form.
describe('a redirected Commerce answer keeps the saved refund retry', () => {
  let pair: RedirectPair | undefined;

  afterEach(async () => {
    await pair?.close();
    pair = undefined;
    clearClientUrls();
  });

  const orderPath = `/api/commerce/orders/${ORDER}`;
  const refundPath = `/internal/orders/${ORDER}/refunds`;
  const staffDetailPath = `/internal/orders/${ORDER}`;

  function staffDetail(abandoned: boolean) {
    return jsonAnswer({
      order_id: ORDER,
      organizer_id: ORGANIZER,
      status: 'completed',
      refunds: [{ refund_id: 'b0000000-0000-4000-8000-000000000001', idempotency_key: REFUND_KEY, abandoned }],
    });
  }

  async function withSavedRetry(
    firstHop: (hit: Hit, targetOrigin: string) => Answer,
    target: (hit: Hit) => Answer,
    fields: Record<string, string>,
  ) {
    pair = await startRedirectPair({ firstHop, target });
    // Before the page imports its clients: they read their base URLs at import.
    pointClientsAt(pair.firstHop.origin);
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, {
      orderId: ORDER,
      quantity: 2,
      reason: 'original request',
      idempotencyKey: REFUND_KEY,
    });
    const response = await renderPage('../src/pages/orders.astro', post('/admin/orders', fields));
    return { html: await response.text(), unresolvedRefunds, p: pair };
  }

  const ABANDONED_TEXT = 'An operator recorded this refund as abandoned.';

  function expectSavedRetryKept(html: string, saved: unknown) {
    expect(saved).toMatchObject({ idempotencyKey: REFUND_KEY, quantity: 2, reason: 'original request' });
    // The order loaded, so the retry is not kept only because nothing rendered.
    expect(html).toMatch(/Commerce reports this order as <strong[^>]*>completed<\/strong>/);
    expect(html).toContain('Retry the same refund');
    expect(html).toContain(`name="idempotency_key" value="${REFUND_KEY}"`);
    expect(html).toContain('name="quantity" value="2"');
    expect(html).not.toContain('Refund this order');
    expect(html).not.toContain(ABANDONED_TEXT);
    // A3-2. No retirement notice either: nothing was retired.
    expect(retirementNotice(html)).toBeUndefined();
  }

  it('keeps K after the saved retry POST is redirected to a coded refund_abandoned', async () => {
    const { html, unresolvedRefunds, p } = await withSavedRetry(
      (hit, targetOrigin) => {
        if (hit.method === 'GET' && hit.path === orderPath) return jsonAnswer({ order_id: ORDER, status: 'completed' });
        if (hit.method === 'POST' && hit.path === refundPath) return redirectAnswer(targetOrigin, refundPath);
        // The independent staff read answers directly, without a confirmation.
        if (hit.method === 'GET' && hit.path === staffDetailPath) return staffDetail(false);
        return jsonAnswer({ error: 'unexpected' }, 404);
      },
      (hit) =>
        hit.method === 'POST' && hit.path === refundPath
          ? jsonAnswer({ error: 'refund abandoned', code: 'refund_abandoned' }, 409)
          : { status: 418 },
      {
        _action: 'refund',
        order_id: ORDER,
        quantity: '2',
        reason: 'original request',
        idempotency_key: REFUND_KEY,
      },
    );

    expectSavedRetryKept(html, unresolvedRefunds.find(ORGANIZER, ORDER));
    // The ambiguous outcome, not a decided refusal: a decided refusal also keeps K,
    // but it tells the operator that Commerce answered (R1-4).
    expect(html).toContain('Commerce could not be reached.');
    expect(html).toContain('This refund may or may not have been applied.');
    expect(p.target.hits).toEqual([]);
    const refundWrites = p.firstHop.hits.filter((hit) => hit.method === 'POST');
    expect(refundWrites.map((hit) => hit.headers['idempotency-key'])).toEqual([REFUND_KEY]);
    expect(p.firstHop.hits.filter((hit) => hit.path === staffDetailPath)).toHaveLength(1);
  }, 30_000);

  it('keeps K after a plain lookup whose staff detail read is redirected to a matching abandonment', async () => {
    const { html, unresolvedRefunds, p } = await withSavedRetry(
      (hit, targetOrigin) => {
        if (hit.method === 'GET' && hit.path === orderPath) return jsonAnswer({ order_id: ORDER, status: 'completed' });
        if (hit.method === 'GET' && hit.path === staffDetailPath) return redirectAnswer(targetOrigin, staffDetailPath);
        return jsonAnswer({ error: 'unexpected' }, 404);
      },
      // An exact committed abandonment for this organizer, order and key.
      (hit) => (hit.method === 'GET' && hit.path === staffDetailPath ? staffDetail(true) : { status: 418 }),
      { _action: 'lookup', order_id: ORDER, ticket_ref: '' },
    );

    expectSavedRetryKept(html, unresolvedRefunds.find(ORGANIZER, ORDER));
    expect(p.target.hits).toEqual([]);
    expect(p.firstHop.hits.filter((hit) => hit.method === 'POST')).toEqual([]);
    // The redirecting first hop received the staff-detail read, so K was kept
    // because the redirect was refused, not because no lookup was made (R1-4).
    const detailReads = p.firstHop.hits.filter((hit) => hit.method === 'GET' && hit.path === staffDetailPath);
    expect(detailReads).toHaveLength(1);
    expect(detailReads[0].headers['x-commerce-staff-write-token']).toBe('commerce-test-token');
    expect(detailReads[0].headers['x-catalog-organizer-assertion']).toBe(ASSERTION);
  }, 30_000);
});

// TKT-615. An ambiguous resend saves its key under the order. A later lookup of the
// same order in the other UUID case must offer that key again, byte for byte. At
// 61512fbf the tracker keyed on the raw spelling, so the lookup missed and rendered a
// fresh key: a second request that claims the tickets again and consumes another slot
// in the per-order bound (ADR-068).
describe('a saved resend survives a lookup in the other UUID case', () => {
  // Hex letters in every group, so the two spellings differ.
  const ORDER_LOWER = 'abcdef12-3456-4789-8abc-def012345678';
  const ORDER_UPPER = ORDER_LOWER.toUpperCase();
  // A valid UUID in mixed case. The key is opaque: folding it would change it.
  const RESEND_KEY = 'AbCdEf01-2345-4678-9aBc-dEf012345678';
  const ACCESS_STAFF_TOKEN = 'access-test-token-615';
  let savedAccessToken: string | undefined;

  beforeEach(() => {
    savedAccessToken = process.env.ACCESS_STAFF_WRITE_TOKEN;
    process.env.ACCESS_STAFF_WRITE_TOKEN = ACCESS_STAFF_TOKEN;
  });

  afterEach(() => {
    if (savedAccessToken === undefined) delete process.env.ACCESS_STAFF_WRITE_TOKEN;
    else process.env.ACCESS_STAFF_WRITE_TOKEN = savedAccessToken;
  });

  type Call = { method: string; path: string; key: string | null; body: unknown };

  /** The resend form of a rendered page: its key, its order and its button text. */
  function resendForm(html: string) {
    const forms = html.split('<form').filter((f) => f.includes('name="_action" value="resend"'));
    expect(forms).toHaveLength(1);
    const form = forms[0].slice(0, forms[0].indexOf('</form>'));
    return {
      key: form.match(/name="idempotency_key" value="([^"]*)"/)?.[1],
      orderId: form.match(/name="order_id" value="([^"]*)"/)?.[1],
      button: form.match(/<button[^>]*>([\s\S]*?)<\/button>/)?.[1].trim(),
    };
  }

  it('offers the original key after an ambiguous resend, and settles only that key', async () => {
    const { unresolvedRedeliveries } = await import('../src/lib/unresolved-redeliveries');
    const calls: Call[] = [];
    // One answer per Access resend, in order. The first is ambiguous: a 500 may have
    // sent mail. A 503 would be `not-yet`, a decided refusal.
    const accessAnswers = [
      () => json({ error: 'redeliver tickets' }, 500),
      () => json({ error: 'no eligible tickets for this resend' }, 409),
      () => json({ error: 'no eligible tickets for this resend' }, 409),
    ];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      const method = init?.method ?? 'GET';
      calls.push({
        method,
        path: url.pathname,
        key: new Headers(init?.headers).get('Idempotency-Key'),
        body: typeof init?.body === 'string' ? JSON.parse(init.body) : null,
      });
      if (method === 'POST' && /^\/internal\/orders\/[^/]+\/redeliveries$/.test(url.pathname)) {
        const answer = accessAnswers.shift();
        if (!answer) throw new Error(`unexpected resend: ${url}`);
        return answer();
      }
      if (method === 'GET' && /^\/api\/commerce\/orders\/[^/]+$/.test(url.pathname)) {
        // Commerce answers with its canonical lower-case id, whatever the spelling asked.
        return json({ order_id: ORDER_LOWER, status: 'completed' });
      }
      throw new Error(`unexpected request: ${method} ${url}`);
    }));
    const submit = async (fields: Record<string, string>) => {
      calls.length = 0;
      const response = await renderPage('../src/pages/orders.astro', post('/admin/orders', fields));
      return response.text();
    };

    // 1. The ambiguous resend, submitted in upper case.
    const first = await submit({
      _action: 'resend',
      order_id: ORDER_UPPER,
      ticket_ref: '',
      idempotency_key: RESEND_KEY,
    });
    expect(calls).toEqual([
      {
        method: 'POST',
        path: `/internal/orders/${ORDER_UPPER}/redeliveries`,
        key: RESEND_KEY,
        body: { organizer_id: ORGANIZER },
      },
      { method: 'GET', path: `/api/commerce/orders/${ORDER_UPPER}`, key: null, body: null },
    ]);
    expect(resendForm(first)).toEqual({
      key: RESEND_KEY,
      orderId: ORDER_UPPER,
      button: 'Retry the same resend',
    });

    // 2. The same order looked up in lower case: the original key, not a fresh one.
    const lookup = await submit({ _action: 'lookup', order_id: ORDER_LOWER, ticket_ref: '' });
    expect(calls).toEqual([
      { method: 'GET', path: `/api/commerce/orders/${ORDER_LOWER}`, key: null, body: null },
    ]);
    expect(resendForm(lookup)).toEqual({
      key: RESEND_KEY,
      orderId: ORDER_LOWER,
      button: 'Retry the same resend',
    });

    // 3. A decided refusal of a key that differs from the saved one only in case. It is
    //    a different opaque key, so its refusal says nothing about the saved request.
    const staleKey = RESEND_KEY.toLowerCase();
    const stale = await submit({
      _action: 'resend',
      order_id: ORDER_LOWER,
      ticket_ref: '',
      idempotency_key: staleKey,
    });
    expect(calls[0]).toEqual({
      method: 'POST',
      path: `/internal/orders/${ORDER_LOWER}/redeliveries`,
      key: staleKey,
      body: { organizer_id: ORGANIZER },
    });
    expect(resendForm(stale)).toEqual({
      key: RESEND_KEY,
      orderId: ORDER_LOWER,
      button: 'Retry the same resend',
    });
    expect(unresolvedRedeliveries.find(ORGANIZER, ORDER_LOWER)).toEqual({
      orderId: ORDER_UPPER,
      idempotencyKey: RESEND_KEY,
    });

    // 4. A decided refusal of the exact saved key settles it. The next form is fresh.
    const settled = await submit({
      _action: 'resend',
      order_id: ORDER_LOWER,
      ticket_ref: '',
      idempotency_key: RESEND_KEY,
    });
    expect(calls[0]).toEqual({
      method: 'POST',
      path: `/internal/orders/${ORDER_LOWER}/redeliveries`,
      key: RESEND_KEY,
      body: { organizer_id: ORGANIZER },
    });
    expect(unresolvedRedeliveries.find(ORGANIZER, ORDER_LOWER)).toBeUndefined();
    expect(unresolvedRedeliveries.find(ORGANIZER, ORDER_UPPER)).toBeUndefined();
    const fresh = resendForm(settled);
    expect(fresh.button).toBe('Re-send to the address on file');
    expect(fresh.key).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/);
    expect(fresh.key?.toLowerCase()).not.toBe(RESEND_KEY.toLowerCase());
    expect(accessAnswers).toHaveLength(0);
  }, 30_000);
});

// TKT-616. Each action owns its result: the action to show, its outstanding request,
// its HTTP status and whether the refund terms are cleared. The lookup reloads the order
// beneath it and must change none of these. A POST for one action also reads the other
// action's tracker, so a saved resend key or a saved refund is offered again rather than
// replaced by a fresh key. The upstream answers differ between the action and the lookup,
// so a lookup status written over an action POST changes the response.
describe('the order page applies each action result before the lookup', () => {
  const RESEND_KEY = 'c0000000-0000-4000-8000-000000000001';
  const OTHER_RESEND_KEY = 'c0000000-0000-4000-8000-000000000002';
  const REFUND_ID = 'b0000000-0000-4000-8000-000000000616';
  const ACCESS_STAFF_TOKEN = 'access-test-token-616';
  const UUID_SHAPE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
  let savedAccessToken: string | undefined;
  // Calls no queued answer covered. A client can catch the stub's error and fail
  // closed, so the case checks this list after its renders finish (R2-5).
  let unexpected: string[] = [];

  beforeEach(() => {
    savedAccessToken = process.env.ACCESS_STAFF_WRITE_TOKEN;
    process.env.ACCESS_STAFF_WRITE_TOKEN = ACCESS_STAFF_TOKEN;
    unexpected = [];
  });

  afterEach(() => {
    if (savedAccessToken === undefined) delete process.env.ACCESS_STAFF_WRITE_TOKEN;
    else process.env.ACCESS_STAFF_WRITE_TOKEN = savedAccessToken;
    expect(unexpected).toEqual([]);
  });

  type Call = { method: string; path: string; key: string | null; assertion: string | null; body: unknown };
  /** A promise is an answer the case holds and releases itself. */
  type Answers = {
    refund?: (Response | Promise<Response>)[];
    resend?: (Response | Promise<Response>)[];
    order?: (Response | Promise<Response>)[];
    detail?: (Response | Promise<Response>)[];
  };

  const refundPath = `/internal/orders/${ORDER}/refunds`;
  const resendPath = `/internal/orders/${ORDER}/redeliveries`;
  const orderPath = `/api/commerce/orders/${ORDER}`;
  const detailPath = `/internal/orders/${ORDER}`;

  /** One queued answer per upstream call, so a call the case did not plan for fails. */
  function stubUpstreams(answers: Answers): Call[] {
    const calls: Call[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      const method = init?.method ?? 'GET';
      const headers = new Headers(init?.headers);
      calls.push({
        method,
        path: url.pathname,
        key: headers.get('Idempotency-Key'),
        assertion: headers.get('X-Catalog-Organizer-Assertion'),
        body: typeof init?.body === 'string' ? JSON.parse(init.body) : null,
      });
      const queue =
        method === 'POST' && url.pathname === refundPath ? answers.refund
          : method === 'POST' && url.pathname === resendPath ? answers.resend
            : method === 'GET' && url.pathname === orderPath ? answers.order
              : method === 'GET' && url.pathname === detailPath ? answers.detail
                : undefined;
      const answer = queue?.shift();
      if (!answer) {
        unexpected.push(`${method} ${url.pathname}`);
        throw new Error(`unexpected request: ${method} ${url}`);
      }
      return answer;
    }));
    return calls;
  }

  const completed = () => json({ order_id: ORDER, status: 'completed' });
  const refunded = () => json({
    refund_id: REFUND_ID,
    order_id: ORDER,
    quantity: 2,
    amount: 2500,
    currency: 'EUR',
    refund_status: 'partial',
    refunded_quantity: 2,
    refunded_amount: 2500,
    replay: false,
    tickets_voided: true,
    capacity_returned: true,
  });
  const resent = () => json({ order_id: ORDER, ticket_count: 2, replay: false });
  const staffDetail = (abandoned: boolean) => json({
    order_id: ORDER,
    organizer_id: ORGANIZER,
    status: 'completed',
    refunds: [{ refund_id: REFUND_ID, idempotency_key: REFUND_KEY, abandoned }],
  });

  const savedRefund = {
    orderId: ORDER,
    quantity: 2,
    reason: 'original request',
    idempotencyKey: REFUND_KEY,
  };

  /** Every form for one action: its key, its terms and its button text. */
  function forms(html: string, action: 'refund' | 'resend') {
    return html
      .split('<form')
      .filter((f) => f.includes(`name="_action" value="${action}"`))
      .map((f) => {
        const form = f.slice(0, f.indexOf('</form>'));
        // Astro renders an empty value as a bare `value` attribute.
        const value = (name: string) => {
          const m = form.match(new RegExp(`name="${name}"[^>]*?\\svalue(?:="([^"]*)")?(?=[\\s>/])`));
          return m ? (m[1] ?? '') : undefined;
        };
        return {
          key: value('idempotency_key'),
          quantity: value('quantity'),
          reason: value('reason'),
          button: form.match(/<button[^>]*>([\s\S]*?)<\/button>/)?.[1].trim(),
        };
      });
  }

  async function submit(fields: Record<string, string>) {
    const response = await renderPage('../src/pages/orders.astro', post('/admin/orders', fields));
    return { status: response.status, html: await response.text() };
  }

  const validRefund = {
    _action: 'refund',
    order_id: ORDER,
    ticket_ref: '',
    quantity: '2',
    reason: 'original request',
    idempotency_key: REFUND_KEY,
  };
  const validResend = { _action: 'resend', order_id: ORDER, ticket_ref: '', idempotency_key: RESEND_KEY };

  it('shows a successful refund and a blank, freshly keyed refund form', async () => {
    const calls = stubUpstreams({ refund: [refunded()], order: [completed()] });
    const { status, html } = await submit(validRefund);
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');

    expect(status).toBe(200);
    expect(html).toMatch(/Commerce refunded <strong[^>]*>2<\/strong>/);
    expect(html).toContain(`Refund ${REFUND_ID}`);
    const refundForms = forms(html, 'refund');
    expect(refundForms).toHaveLength(1);
    expect(refundForms[0].button).toBe('Refund');
    expect(refundForms[0].key).toMatch(UUID_SHAPE);
    expect(refundForms[0].key).not.toBe(REFUND_KEY);
    expect(refundForms[0].quantity).toBe('');
    expect(refundForms[0].reason).toBe('');
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual([`POST ${refundPath}`, `GET ${orderPath}`]);
  }, 30_000);

  it('keeps a successful refund and HTTP 200 when the lookup is unavailable', async () => {
    stubUpstreams({ refund: [refunded()], order: [json({ error: 'down' }, 500)] });
    const { status, html } = await submit(validRefund);

    expect(status).toBe(200);
    expect(html).toContain('Commerce could not answer just now');
    expect(html).toMatch(/Commerce refunded <strong[^>]*>2<\/strong>/);
    expect(html).toContain(`Refund ${REFUND_ID}`);
    expect(forms(html, 'refund')).toEqual([]);
  }, 30_000);

  it.each<[string, Record<string, string>, Answers, string]>([
    ['refund', validRefund, { refund: [json({ error: 'refund order not found' }, 404)] }, 'refund order not found'],
    ['resend', validResend, { resend: [json({ error: 'resend order not found' }, 404)] }, 'resend order not found'],
  ])('answers 404 for a %s that the upstream does not find', async (_name, fields, answer, message) => {
    const calls = stubUpstreams({ ...answer, order: [completed()] });
    const { status, html } = await submit(fields);

    expect(status).toBe(404);
    expect(html).toContain(message);
    // The lookup loaded a completed order, so its own status is 200.
    expect(html).toMatch(/Commerce reports this order as <strong[^>]*>completed<\/strong>/);
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(1);
  }, 30_000);

  it('offers the exact first ambiguous refund again, after the action and on a plain lookup', async () => {
    const calls = stubUpstreams({
      refund: [json({ error: 'response lost after commit' }, 502)],
      order: [json({ error: 'down' }, 500), completed()],
      detail: [staffDetail(false), staffDetail(false)],
    });

    const first = await submit(validRefund);
    expect(first.status).toBe(200);
    expect(first.html).toContain('This refund may or may not have been applied.');
    expect(forms(first.html, 'refund')).toEqual([
      { key: REFUND_KEY, quantity: '2', reason: 'original request', button: 'Retry the same refund' },
    ]);
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual([
      `POST ${refundPath}`,
      `GET ${orderPath}`,
      `GET ${detailPath}`,
    ]);

    const lookup = await submit({ _action: 'lookup', order_id: ORDER, ticket_ref: '' });
    expect(lookup.status).toBe(200);
    expect(lookup.html).toMatch(/Commerce reports this order as <strong[^>]*>completed<\/strong>/);
    expect(forms(lookup.html, 'refund')).toEqual([
      { key: REFUND_KEY, quantity: '2', reason: 'original request', button: 'Retry the same refund' },
    ]);
    expect(calls.slice(3).map((c) => `${c.method} ${c.path}`)).toEqual([`GET ${orderPath}`, `GET ${detailPath}`]);
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(1);
  }, 30_000);

  it('offers the saved retry, not a fresh form, when an invalid refund names its order', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const calls = stubUpstreams({ order: [completed()], detail: [staffDetail(false)] });

    const { status, html } = await submit({
      ...validRefund,
      quantity: '0',
      reason: 'typed again',
      idempotency_key: OTHER_REFUND_KEY,
    });

    expect(status).toBe(200);
    expect(html).toContain('Quantity must be a whole number between 1 and 50.');
    expect(calls.filter((c) => c.method === 'POST')).toEqual([]);
    expect(forms(html, 'refund')).toEqual([
      { key: REFUND_KEY, quantity: '2', reason: 'original request', button: 'Retry the same refund' },
    ]);
  }, 30_000);

  it('offers a saved resend key again after a refund POST', async () => {
    const { unresolvedRedeliveries } = await import('../src/lib/unresolved-redeliveries');
    unresolvedRedeliveries.note(ORGANIZER, { orderId: ORDER, idempotencyKey: RESEND_KEY });
    stubUpstreams({ refund: [refunded()], order: [completed()] });

    const { status, html } = await submit({ ...validRefund, idempotency_key: OTHER_REFUND_KEY });

    expect(status).toBe(200);
    expect(html).toContain(`Refund ${REFUND_ID}`);
    expect(forms(html, 'resend')).toEqual([
      { key: RESEND_KEY, quantity: undefined, reason: undefined, button: 'Retry the same resend' },
    ]);
  }, 30_000);

  it('offers a saved refund again after a resend POST, once Commerce says it is not abandoned', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const calls = stubUpstreams({ resend: [resent()], order: [completed()], detail: [staffDetail(false)] });

    const { status, html } = await submit(validResend);

    expect(status).toBe(200);
    expect(html).toContain('Handed to the mail transport.');
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual([
      `POST ${resendPath}`,
      `GET ${orderPath}`,
      `GET ${detailPath}`,
    ]);
    expect(calls[2].assertion).toBe(ASSERTION);
    expect(forms(html, 'refund')).toEqual([
      { key: REFUND_KEY, quantity: '2', reason: 'original request', button: 'Retry the same refund' },
    ]);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(savedRefund);
  }, 30_000);

  it('retires an abandoned saved refund after a resend POST and keeps the resend result', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const calls = stubUpstreams({ resend: [resent()], order: [completed()], detail: [staffDetail(true)] });

    const { status, html } = await submit(validResend);

    expect(status).toBe(200);
    expect(html).toContain('Handed to the mail transport.');
    expect(html).toMatch(/<strong[^>]*>2<\/strong> ticket\(s\), to the address already on/);
    expect(retirementNotice(html)).toBe(
      'An operator recorded the saved refund as abandoned: 2 ticket(s), reason “original request”. If the buyer is still owed, submit a new refund below.',
    );
    expect(calls[2]).toMatchObject({ method: 'GET', path: detailPath, assertion: ASSERTION });
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    const refundForms = forms(html, 'refund');
    expect(refundForms).toHaveLength(1);
    expect(refundForms[0].button).toBe('Refund');
    expect(refundForms[0].key).toMatch(UUID_SHAPE);
    expect(refundForms[0].key).not.toBe(REFUND_KEY);
    expect(refundForms[0].quantity).toBe('');
    expect(refundForms[0].reason).toBe('');
  }, 30_000);

  it('keeps the saved resend key when another key succeeds', async () => {
    const { unresolvedRedeliveries } = await import('../src/lib/unresolved-redeliveries');
    unresolvedRedeliveries.note(ORGANIZER, { orderId: ORDER, idempotencyKey: RESEND_KEY });
    const calls = stubUpstreams({ resend: [resent()], order: [completed()] });

    const { status, html } = await submit({ ...validResend, idempotency_key: OTHER_RESEND_KEY });

    expect(status).toBe(200);
    expect(calls[0]).toMatchObject({ method: 'POST', path: resendPath, key: OTHER_RESEND_KEY });
    expect(html).toContain('Handed to the mail transport.');
    expect(unresolvedRedeliveries.find(ORGANIZER, ORDER)).toEqual({ orderId: ORDER, idempotencyKey: RESEND_KEY });
    expect(forms(html, 'resend')).toEqual([
      { key: RESEND_KEY, quantity: undefined, reason: undefined, button: 'Retry the same resend' },
    ]);
  }, 30_000);

  // D8 (and the TKT-624 case). A resend POST that fails parsing dispatches nothing, but its
  // order ID still resolves the lookup, so the resend form is chosen from the tracker
  // like on any other path: the saved key, never a fresh one.
  it('offers the saved resend key after a resend POST that fails parsing', async () => {
    const { unresolvedRedeliveries } = await import('../src/lib/unresolved-redeliveries');
    unresolvedRedeliveries.note(ORGANIZER, { orderId: ORDER, idempotencyKey: RESEND_KEY });
    const calls = stubUpstreams({ order: [completed()] });

    const { html } = await submit({ ...validResend, idempotency_key: 'not-a-key' });

    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual([`GET ${orderPath}`]);
    expect(forms(html, 'resend')).toEqual([
      { key: RESEND_KEY, quantity: undefined, reason: undefined, button: 'Retry the same resend' },
    ]);
  }, 30_000);

  // D8. A resend POST with a saved refund waits for Commerce's staff detail read. The
  // forms come from the trackers as they are after that wait, not from the handler's
  // earlier snapshot.
  it('offers a resend key that became ambiguous during the staff detail read', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    const { unresolvedRedeliveries } = await import('../src/lib/unresolved-redeliveries');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const heldDetail = deferred<Response>();
    const calls = stubUpstreams({
      resend: [resent(), json({ error: 'response lost after send' }, 502)],
      order: [completed(), completed()],
      detail: [heldDetail.promise, staffDetail(false)],
    });

    const first = submit(validResend);
    await vi.waitFor(() => expect(calls.map((c) => `${c.method} ${c.path}`)).toContain(`GET ${detailPath}`));

    const second = await submit({ ...validResend, idempotency_key: OTHER_RESEND_KEY });
    expect(second.html).toContain('Access did not confirm the outcome');
    expect(unresolvedRedeliveries.find(ORGANIZER, ORDER)).toEqual({ orderId: ORDER, idempotencyKey: OTHER_RESEND_KEY });

    heldDetail.resolve(staffDetail(false));
    const { status, html } = await first;
    expect(status).toBe(200);
    expect(html).toContain('Handed to the mail transport.');
    expect(forms(html, 'resend')).toEqual([
      { key: OTHER_RESEND_KEY, quantity: undefined, reason: undefined, button: 'Retry the same resend' },
    ]);
    expect(calls.filter((c) => c.method === 'POST' && c.path === resendPath).map((c) => c.key)).toEqual([
      RESEND_KEY,
      OTHER_RESEND_KEY,
    ]);
  }, 30_000);

  // The staff detail answer for these cases: one row per named refund key.
  const detailRows = (...rows: { key: string; abandoned: boolean }[]) => json({
    order_id: ORDER,
    organizer_id: ORGANIZER,
    status: 'completed',
    refunds: rows.map((row, i) => ({
      refund_id: `b0000000-0000-4000-8000-00000000071${i}`,
      idempotency_key: row.key,
      abandoned: row.abandoned,
    })),
  });

  // A2-2, R4-4. A resend POST waits on its staff detail read while saved refund A is
  // tracked. Meanwhile a lookup retires A, and a refund B from its fresh form becomes
  // ambiguous and saved. The held read then confirms A abandoned and names B as not
  // abandoned. An abandonment of A cannot retire B: the page keeps B as the retry and
  // shows no retirement notice.
  it('keeps the newer refund, without the retirement notice, when the held detail confirms only the key another response retired', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const heldDetail = deferred<Response>();
    const calls = stubUpstreams({
      resend: [resent()],
      refund: [json({ error: 'response lost after commit' }, 502)],
      order: [completed(), completed(), completed()],
      // The held read for the resend POST, then the lookup's, then the refund POST's.
      // Each names only the saved key as abandoned, so none confirms the newer key.
      detail: [heldDetail.promise, staffDetail(true), staffDetail(true)],
    });

    const first = submit(validResend);
    await vi.waitFor(() => expect(calls.map((c) => `${c.method} ${c.path}`)).toContain(`GET ${detailPath}`));

    // Meanwhile a lookup retires the saved key, and the fresh form it renders submits
    // different terms that become ambiguous.
    const lookup = await submit({ _action: 'lookup', order_id: ORDER, ticket_ref: '' });
    expect(retirementNotice(lookup.html)).toContain('2 ticket(s), reason “original request”');
    const freshKey = forms(lookup.html, 'refund')[0]?.key;
    expect(freshKey).toMatch(UUID_SHAPE);
    expect(freshKey).not.toBe(REFUND_KEY);
    const newer = { orderId: ORDER, quantity: 1, reason: 'second form', idempotencyKey: freshKey as string };
    const refund = await submit({ ...validRefund, quantity: '1', reason: 'second form', idempotency_key: newer.idempotencyKey });
    expect(refund.html).toContain('This refund may or may not have been applied.');
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(newer);

    heldDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: true }, { key: newer.idempotencyKey, abandoned: false }));
    const { status, html } = await first;
    expect(status).toBe(200);
    expect(html).toContain('Handed to the mail transport.');
    expect(html).toMatch(/<strong[^>]*>2<\/strong> ticket\(s\), to the address already on/);
    expect(forms(html, 'refund')).toEqual([
      { key: newer.idempotencyKey, quantity: '1', reason: 'second form', button: 'Retry the same refund' },
    ]);
    expect(retirementNotice(html)).toBeUndefined();
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(newer);
  }, 30_000);

  it('offers a blank fresh refund form when another response retired the abandoned retry first', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const heldDetail = deferred<Response>();
    const calls = stubUpstreams({
      refund: [json({ error: 'refund idempotency key reused with a different request' }, 409)],
      order: [completed(), completed()],
      detail: [heldDetail.promise, staffDetail(true)],
    });

    const first = submit(validRefund);
    await vi.waitFor(() => expect(calls.map((c) => `${c.method} ${c.path}`)).toContain(`GET ${detailPath}`));
    const lookup = await submit({ _action: 'lookup', order_id: ORDER, ticket_ref: '' });
    expect(retirementNotice(lookup.html)).toContain('2 ticket(s), reason “original request”');
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();

    heldDetail.resolve(staffDetail(true));
    const { status, html } = await first;
    expect(status).toBe(200);
    // This response did not retire the key, so its refusal stays and no notice shows.
    expect(html).toContain('refund idempotency key reused with a different request');
    expect(retirementNotice(html)).toBeUndefined();
    const refundForms = forms(html, 'refund');
    expect(refundForms).toHaveLength(1);
    expect(refundForms[0].button).toBe('Refund');
    expect(refundForms[0].key).toMatch(UUID_SHAPE);
    expect(refundForms[0].key).not.toBe(REFUND_KEY);
    expect(refundForms[0].quantity).toBe('');
    expect(refundForms[0].reason).toBe('');
  }, 30_000);

  const newerRefund = { orderId: ORDER, quantity: 1, reason: 'second form', idempotencyKey: OTHER_REFUND_KEY };
  const newerFields = { ...validRefund, quantity: '1', reason: 'second form', idempotency_key: OTHER_REFUND_KEY };
  const REFUND_UNKNOWN = 'This refund may or may not have been applied.';
  // D51 (A5-1). The refund alert never promises a replay. It gives this guidance when the
  // retry form carries the exact key.
  const REFUND_REPLAY = 'replay rather than refund twice';
  const REFUND_EXACT_KEY =
    'The retry form below carries the same key, so a repeat cannot create a second refund. If another staff member submitted the original request, Commerce can refuse your repeat: ask that staff member to retry it, or reconcile the refund.';
  const REFUND_RECONCILE = 'Reconcile this refund before you start another one.';
  const RESEND_UNKNOWN = 'Access did not confirm the outcome';
  const RESEND_REPLAY = 'replays the same request rather than sending';
  const RESEND_RECONCILE = 'Check whether the mail arrived before you send it again.';
  const NEW_REFUND = 'If the buyer is still owed, submit a new refund below.';
  const callNames = (calls: Call[]) => calls.map((c) => `${c.method} ${c.path}`);

  // R2-1, D45. The page saw saved refund A after its own ambiguous answer. During the
  // staff detail read, a concurrent replay of A succeeds and settles it. No form carries
  // A any more, so the page keeps the warning and drops the retry-form guidance. The
  // success happened on another response, so this response has no exact evidence that A
  // settled, and it offers no fresh form.
  it('drops the retry-form guidance and offers no fresh form when a concurrent replay settles the key during the detail read', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    const heldDetail = deferred<Response>();
    const calls = stubUpstreams({
      refund: [json({ error: 'response lost after commit' }, 502), refunded()],
      order: [completed(), completed()],
      detail: [heldDetail.promise],
    });

    const first = submit(validRefund);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
    const replay = await submit(validRefund);
    expect(replay.html).toContain(`Refund ${REFUND_ID}`);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();

    heldDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: false }));
    const { status, html } = await first;
    expect(forms(html, 'refund')).toEqual([]);
    expect(html).not.toContain(REFUND_EXACT_KEY);
    expect(status).toBe(200);
    expect(html).toContain(REFUND_UNKNOWN);
    expect(html).toContain(REFUND_RECONCILE);
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.key)).toEqual([REFUND_KEY, REFUND_KEY]);
    expect(calls.filter((c) => c.path === detailPath).map((c) => c.assertion)).toEqual([ASSERTION]);
  }, 30_000);

  // R2-2. Refund A succeeds and settles its key. While A's lookup waits, refund B claims
  // the order and becomes ambiguous. A's page must check for a saved refund after the
  // lookup, read the scoped staff detail, and offer B's retry with B's terms.
  it('offers the refund that claimed the order while a successful refund waited for its lookup', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    const heldLookup = deferred<Response>();
    const calls = stubUpstreams({
      refund: [refunded(), json({ error: 'response lost after commit' }, 502)],
      order: [heldLookup.promise, completed()],
      detail: [detailRows({ key: REFUND_KEY, abandoned: false }), detailRows({ key: REFUND_KEY, abandoned: false })],
    });

    const first = submit(validRefund);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));
    const second = await submit(newerFields);
    expect(second.html).toContain(REFUND_UNKNOWN);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(newerRefund);
    const callsBeforeRelease = calls.length;

    heldLookup.resolve(completed());
    const { status, html } = await first;
    expect(callNames(calls.slice(callsBeforeRelease))).toEqual([`GET ${detailPath}`]);
    expect(calls[callsBeforeRelease].assertion).toBe(ASSERTION);
    expect(forms(html, 'refund')).toEqual([
      { key: OTHER_REFUND_KEY, quantity: '1', reason: 'second form', button: 'Retry the same refund' },
    ]);
    expect(status).toBe(200);
    expect(html).toMatch(/Commerce refunded <strong[^>]*>2<\/strong>/);
    expect(html).toContain(`Refund ${REFUND_ID}`);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(newerRefund);
  }, 30_000);

  // R2-3. Resend K answers ambiguously. During K's lookup a concurrent replay of K
  // succeeds and settles it. The fresh resend form does not carry K, so the page keeps
  // the warning without the replay promise.
  it('drops the resend replay promise when a concurrent replay settles the key during the lookup', async () => {
    const { unresolvedRedeliveries } = await import('../src/lib/unresolved-redeliveries');
    const heldLookup = deferred<Response>();
    const calls = stubUpstreams({
      resend: [json({ error: 'redeliver tickets' }, 500), resent()],
      order: [heldLookup.promise, completed()],
    });

    const first = submit(validResend);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));
    const replay = await submit(validResend);
    expect(replay.html).toContain('Handed to the mail transport.');
    expect(unresolvedRedeliveries.find(ORGANIZER, ORDER)).toBeUndefined();

    heldLookup.resolve(completed());
    const { status, html } = await first;
    expect(html).not.toContain(RESEND_REPLAY);
    expect(html).toContain(RESEND_UNKNOWN);
    expect(html).toContain(RESEND_RECONCILE);
    const resendForms = forms(html, 'resend');
    expect(resendForms).toHaveLength(1);
    expect(resendForms[0].button).toBe('Re-send to the address on file');
    expect(resendForms[0].key).toMatch(UUID_SHAPE);
    expect(resendForms[0].key).not.toBe(RESEND_KEY);
    expect(status).toBe(200);
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.key)).toEqual([RESEND_KEY, RESEND_KEY]);
  }, 30_000);

  // R3-2, A3-1, A4, D45. Saved retry A is submitted with different typed terms and gets
  // an answer that leaves A unresolved. A's staff detail read waits. Meanwhile A's saved
  // record expires, and refund B dispatches and becomes saved. The held detail confirms
  // only B. A's alert names A with the saved terms that went on the wire; B's notice
  // names B. Only one request sends at a time: B starts after A's answer.
  it.each<[string, () => Response, string]>([
    ['an ambiguous answer', () => json({ error: 'response lost after commit' }, 502), 'response lost after commit'],
    ['a generic 409', () => json({ error: 'refund unresolved' }, 409), 'refund unresolved'],
  ])('names each request with its own terms when A stays unresolved after %s and only B is confirmed', async (_name, answer, message) => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    // Before the tracker module loads: it captures Date.now as its clock.
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      unresolvedRefunds.note(ORGANIZER, savedRefund);
      const heldDetail = deferred<Response>();
      const calls = stubUpstreams({
        refund: [answer(), json({ error: 'response lost after commit' }, 502)],
        order: [completed(), completed()],
        detail: [heldDetail.promise, detailRows({ key: OTHER_REFUND_KEY, abandoned: false })],
      });

      const a = submit({ ...validRefund, quantity: '5', reason: 'typed again' });
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
      expect(unresolvedRefunds.active(ORGANIZER, ORDER)).toBeUndefined();
      offset = UNRESOLVED_TTL_MS + 1;
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
      const b = await submit(newerFields);
      expect(forms(b.html, 'refund')).toEqual([
        { key: OTHER_REFUND_KEY, quantity: '1', reason: 'second form', button: 'Retry the same refund' },
      ]);
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(newerRefund);

      heldDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: false }, { key: OTHER_REFUND_KEY, abandoned: true }));
      const { status, html } = await a;
      const alert = refundAlert(html);
      expect(alert).toContain(message);
      expect(alert).toContain('Request: 2 ticket(s), reason “original request”.');
      expect(alert).toContain(REFUND_RECONCILE);
      expect(alert).not.toContain('typed again');
      expect(alert).not.toContain('second form');
      const notice = retirementNotice(html);
      expect(notice).toBe('An operator recorded the saved refund as abandoned: 1 ticket(s), reason “second form”.');
      expect(html).not.toContain(REFUND_EXACT_KEY);
      expect(html).not.toContain(NEW_REFUND);
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
      // D45 (R4-1). A is still unresolved and B's retirement settles only B, so the page
      // offers no form: a fresh key here would be a second refund beside A.
      expect(forms(html, 'refund')).toEqual([]);
      expect(status).toBe(200);
      const writes = calls.filter((c) => c.method === 'POST');
      expect(writes.map((c) => [c.key, c.body])).toEqual([
        [REFUND_KEY, { quantity: 2, actor: STAFF, reason: 'original request' }],
        [OTHER_REFUND_KEY, { quantity: 1, actor: STAFF, reason: 'second form' }],
      ]);
      expect(calls.filter((c) => c.path === detailPath).map((c) => c.assertion)).toEqual([ASSERTION, ASSERTION]);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // A2-2. A resend succeeds while saved refund A is tracked, and its staff detail read
  // waits. A concurrent replay settles A, and a new refund B becomes ambiguous. The held
  // answer confirms B abandoned and does not confirm A. The page tests the key it finds
  // after the wait, so it retires B and keeps the resend result. D49: A's success happened
  // on another response, so this response has no exact evidence that A settled. It names
  // A for reconciliation and offers no fresh form.
  it('retires the refund key tracked after the detail read, not the key seen before it', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const heldDetail = deferred<Response>();
    const calls = stubUpstreams({
      resend: [resent()],
      refund: [refunded(), json({ error: 'response lost after commit' }, 502)],
      order: [completed(), completed(), completed()],
      detail: [
        heldDetail.promise,
        detailRows({ key: REFUND_KEY, abandoned: false }, { key: OTHER_REFUND_KEY, abandoned: false }),
      ],
    });

    const first = submit(validResend);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
    const replay = await submit(validRefund);
    expect(replay.html).toContain(`Refund ${REFUND_ID}`);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    const b = await submit(newerFields);
    expect(b.html).toContain(REFUND_UNKNOWN);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(newerRefund);

    heldDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: false }, { key: OTHER_REFUND_KEY, abandoned: true }));
    const { status, html } = await first;
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(html).toContain('Handed to the mail transport.');
    expect(html).toMatch(/<strong[^>]*>2<\/strong> ticket\(s\), to the address already on/);
    const notice = retirementNotice(html);
    expect(notice).toContain('1 ticket(s)');
    expect(notice).toContain('second form');
    expect(notice).not.toContain(NEW_REFUND);
    expect(reconcileNotice(html)).toContain(`key ${REFUND_KEY}, 2 ticket(s), reason “original request”.`);
    expect(forms(html, 'refund')).toEqual([]);
    expect(status).toBe(200);
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.key)).toEqual([RESEND_KEY, REFUND_KEY, OTHER_REFUND_KEY]);
  }, 30_000);

  // A refund POST that fails parsing beside a malformed ticket reference makes no public
  // lookup. Its valid order ID still recovers the saved refund, and the saved form takes
  // the parsed ticket reference, which here is none (A6, A8).
  it('offers the saved retry when an invalid refund names a valid order beside a malformed ticket reference', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const calls = stubUpstreams({ detail: [staffDetail(false)] });

    const { status, html } = await submit({
      ...validRefund,
      ticket_ref: 'not-a-reference',
      quantity: '0',
      reason: 'typed again',
      idempotency_key: OTHER_REFUND_KEY,
    });

    expect(status).toBe(200);
    expect(html).toContain('Quantity must be a whole number between 1 and 50.');
    expect(callNames(calls)).toEqual([`GET ${detailPath}`]);
    expect(calls[0].assertion).toBe(ASSERTION);
    expect(forms(html, 'refund')).toEqual([
      { key: REFUND_KEY, quantity: '2', reason: 'original request', button: 'Retry the same refund' },
    ]);
    const retry = html.split('<form').filter((f) => f.includes('name="_action" value="refund"'));
    expect(retry).toHaveLength(1);
    expect(retry[0]).toMatch(/name="ticket_ref" value(="")?[\s>/]/);
  }, 30_000);

  // A6. Only a refund POST recovers its order from the order field alone. A plain lookup
  // and a resend POST with a malformed ticket reference read no saved refund.
  it.each<[string, Record<string, string>, Answers, string[]]>([
    ['a plain lookup', { _action: 'lookup', order_id: ORDER, ticket_ref: 'not-a-reference' }, {}, []],
    ['a resend POST', { ...validResend, ticket_ref: 'not-a-reference' }, { resend: [resent()] }, [`POST ${resendPath}`]],
  ])('reads no saved refund after %s with a malformed ticket reference', async (_name, fields, answers, expected) => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const calls = stubUpstreams(answers);

    const { html } = await submit(fields);

    expect(callNames(calls)).toEqual(expected);
    expect(forms(html, 'refund')).toEqual([]);
  }, 30_000);

  // ---- TKT-616 R3/P4/P5: one active refund per organizer and order.

  const STAFF_B = '60000000-0000-4000-8000-000000000002';
  const staffB = {
    ...principal,
    staffId: STAFF_B,
    organizerAssertion: `v2.catalog-org/test.${STAFF_B}.${ORGANIZER}.99999999999.${'B'.repeat(86)}`,
  };
  const CLAIM_BLOCKED = 'Another refund request for this order was in progress when you submitted this form';
  const LOOK_UP_AGAIN = 'Look up the order again before you submit another refund.';
  const WAIT_THEN_LOOK_UP = 'Wait for that request to finish, then look up the order again before you submit another refund.';
  const JOINED = 'Another submission of this form was already in progress, so this page sent nothing and shows the result of that submission';

  async function submitAs(staff: typeof principal, fields: Record<string, string>) {
    const response = await renderPage('../src/pages/orders.astro', post('/admin/orders', fields), {}, staff);
    return { status: response.status, html: await response.text() };
  }

  /**
   * Records the key of each refund handler call when the call has returned its promise,
   * that is after its synchronous admission. A joined submission makes no upstream call
   * while it waits, so this is how a case knows it entered.
   */
  function observeRefundHandler() {
    const entered: (string | null)[] = [];
    vi.doMock('../src/lib/order-actions', async (importOriginal) => {
      const real = await importOriginal<typeof import('../src/lib/order-actions')>();
      return {
        ...real,
        handleRefund: (...args: Parameters<typeof real.handleRefund>) => {
          const pending = real.handleRefund(...args);
          entered.push(args[0].parsed.ok ? args[0].parsed.value.idempotencyKey : null);
          return pending;
        },
      };
    });
    return entered;
  }

  afterEach(() => {
    vi.doUnmock('../src/lib/order-actions');
  });

  // P4-1. The same fresh form submitted twice by the same staff member. The second
  // submission joins the first and sends nothing; both pages show the one refund.
  it('sends one refund for a double submit and shows its result on both pages', async () => {
    const entered = observeRefundHandler();
    const heldWrite = deferred<Response>();
    const calls = stubUpstreams({ refund: [heldWrite.promise], order: [completed(), completed()] });
    const fresh = { ...validRefund, quantity: '2', reason: 'double click' };

    const first = submit(fresh);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`POST ${refundPath}`));
    const second = submit(fresh);
    await vi.waitFor(() => expect(entered).toEqual([REFUND_KEY, REFUND_KEY]));
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(1);

    heldWrite.resolve(refunded());
    const pages = await Promise.all([first, second]);
    for (const page of pages) {
      expect(page.status).toBe(200);
      expect(page.html).toMatch(/Commerce refunded <strong[^>]*>2<\/strong>/);
      expect(page.html).toContain(`Refund ${REFUND_ID}`);
    }
    expect(squash(pages[1].html)).toContain(`${JOINED}: 2 ticket(s), reason “double click”.`);
    expect(squash(pages[0].html)).not.toContain(JOINED);
    const writes = calls.filter((c) => c.method === 'POST');
    expect(writes.map((c) => [c.path, c.key, c.body])).toEqual([
      [refundPath, REFUND_KEY, { quantity: 2, actor: STAFF, reason: 'double click' }],
    ]);
  }, 30_000);

  // R3-1. Staff A's refund under key A is held. Staff B submits key A with the order id
  // in the other case and other terms: it waits. B then submits a stale form with
  // another key: it is refused, names A's request, and gets no fresh form.
  it('joins the same key across staff and UUID case, and refuses another key while it is held', async () => {
    const LETTER_ORDER = 'abcdef00-0000-4000-8000-000000000616';
    const entered = observeRefundHandler();
    const heldWrite = deferred<Response>();
    const orderAnswers = 4;
    const writes: { key: string | null; body: unknown; assertion: string | null; path: string }[] = [];
    let lookups = 0;
    let details = 0;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      const headers = new Headers(init?.headers);
      const path = url.pathname.toLowerCase();
      if (init?.method === 'POST' && path === `/internal/orders/${LETTER_ORDER}/refunds`) {
        writes.push({ key: headers.get('Idempotency-Key'), body: JSON.parse(String(init.body)), assertion: headers.get('X-Catalog-Organizer-Assertion'), path: url.pathname });
        if (writes.length > 1) {
          unexpected.push('second refund write');
          throw new Error('unexpected second refund write');
        }
        return heldWrite.promise;
      }
      if (path === `/api/commerce/orders/${LETTER_ORDER}` && ++lookups <= orderAnswers) {
        return json({ order_id: LETTER_ORDER, status: 'completed' });
      }
      if (path === `/internal/orders/${LETTER_ORDER}` && ++details <= 3) {
        return detailRows({ key: REFUND_KEY, abandoned: false });
      }
      unexpected.push(`${init?.method ?? 'GET'} ${url.pathname}`);
      throw new Error(`unexpected request: ${url}`);
    }));
    const fields = (orderId: string, overrides: Record<string, string>) => ({
      _action: 'refund', order_id: orderId, ticket_ref: '', idempotency_key: REFUND_KEY, ...overrides,
    });

    const owner = submitAs(principal, fields(LETTER_ORDER, { quantity: '2', reason: 'staff A terms' }));
    await vi.waitFor(() => expect(writes).toHaveLength(1));
    const joiner = submitAs(staffB, fields(LETTER_ORDER.toUpperCase(), { quantity: '3', reason: 'staff B terms' }));
    await vi.waitFor(() => expect(entered).toEqual([REFUND_KEY, REFUND_KEY]));
    expect(writes).toHaveLength(1);

    const stale = await submitAs(staffB, fields(LETTER_ORDER, {
      quantity: '1', reason: 'stale form', idempotency_key: OTHER_REFUND_KEY,
    }));
    const blocked = refundAlert(stale.html);
    expect(blocked).toContain(CLAIM_BLOCKED);
    expect(blocked).toContain(`The request in progress: key ${REFUND_KEY}, 2 ticket(s), reason “staff A terms”.`);
    expect(blocked).toContain('This page cannot report the outcome of that request.');
    expect(blocked).toContain(WAIT_THEN_LOOK_UP);
    expect(progressNotice(stale.html)).toBeUndefined();
    expect(forms(stale.html, 'refund')).toEqual([]);
    expect(stale.status).toBe(200);
    expect(writes).toHaveLength(1);

    heldWrite.resolve(json({ error: 'response lost after commit' }, 502));
    const [ownerPage, joinedPage] = await Promise.all([owner, joiner]);
    for (const page of [ownerPage, joinedPage]) {
      const alert = refundAlert(page.html);
      expect(alert).toContain('response lost after commit This refund may or may not have been applied.');
      // D51 (A5-1). Staff B's next submission goes out under B's identity, so the page
      // states the exact-key guarantee and never promises a replay.
      expect(alert).toContain(REFUND_EXACT_KEY);
      expect(alert).not.toContain(REFUND_REPLAY);
      expect(alert).not.toContain('staff B terms');
      expect(page.status).toBe(200);
      expect(forms(page.html, 'refund')).toEqual([
        { key: REFUND_KEY, quantity: '2', reason: 'staff A terms', button: 'Retry the same refund' },
      ]);
    }
    expect(refundAlert(joinedPage.html)).toContain(`${JOINED}: 2 ticket(s), reason “staff A terms”.`);
    expect(refundAlert(ownerPage.html)).toContain('Request: 2 ticket(s), reason “staff A terms”.');
    expect(writes).toEqual([{
      key: REFUND_KEY,
      body: { quantity: 2, actor: STAFF, reason: 'staff A terms' },
      assertion: ASSERTION,
      path: `/internal/orders/${LETTER_ORDER}/refunds`,
    }]);

    // After the release the saved retry rules apply: the stale key is refused by the
    // saved retry and sends nothing.
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    expect(unresolvedRefunds.active(ORGANIZER, LETTER_ORDER)).toBeUndefined();
    const after = await submitAs(staffB, fields(LETTER_ORDER, { quantity: '1', reason: 'stale form', idempotency_key: OTHER_REFUND_KEY }));
    expect(refundAlert(after.html)).toContain('already has an unresolved refund');
    expect(refundAlert(after.html)).not.toContain(CLAIM_BLOCKED);
    expect(writes).toHaveLength(1);
  }, 30_000);

  // P5-2. Saved retry A is being replayed when stale form B arrives. B is refused and
  // keeps that refusal, and no fresh form, even though A succeeds during B's lookup.
  it('keeps the claim refusal and withholds a fresh form after the blocking replay succeeds', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const heldWrite = deferred<Response>();
    const heldLookup = deferred<Response>();
    const calls = stubUpstreams({ refund: [heldWrite.promise], order: [heldLookup.promise, completed()] });

    const a = submit(validRefund);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`POST ${refundPath}`));
    const b = submit(newerFields);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));

    heldWrite.resolve(refunded());
    const aPage = await a;
    expect(aPage.html).toContain(`Refund ${REFUND_ID}`);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    expect(unresolvedRefunds.active(ORGANIZER, ORDER)).toBeUndefined();

    heldLookup.resolve(completed());
    const { status, html } = await b;
    expect(html).toMatch(/Commerce reports this order as <strong[^>]*>completed<\/strong>/);
    const alert = refundAlert(html);
    expect(alert).toContain(CLAIM_BLOCKED);
    expect(alert).toContain(`The request in progress: key ${REFUND_KEY}, 2 ticket(s), reason “original request”.`);
    expect(alert).toContain(LOOK_UP_AGAIN);
    expect(alert).not.toContain(WAIT_THEN_LOOK_UP);
    expect(forms(html, 'refund')).toEqual([]);
    expect(status).toBe(200);
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.key)).toEqual([REFUND_KEY]);
  }, 30_000);

  // P4-1, plain lookup. A first refund is being sent. A lookup of the order says so,
  // asks staff to wait, and offers no fresh refund form.
  it('shows the refund in progress on a plain lookup and offers no fresh form', async () => {
    const heldWrite = deferred<Response>();
    const calls = stubUpstreams({ refund: [heldWrite.promise], order: [completed(), completed()] });

    const owner = submit(validRefund);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`POST ${refundPath}`));
    const lookup = await submit({ _action: 'lookup', order_id: ORDER, ticket_ref: '' });
    expect(lookup.status).toBe(200);
    expect(lookup.html).toMatch(/Commerce reports this order as <strong[^>]*>completed<\/strong>/);
    expect(progressNotice(lookup.html)).toBe(
      'A refund for this order is in progress: 2 ticket(s), reason “original request”. Wait for that request to finish, then look up the order again before you submit another refund.',
    );
    expect(forms(lookup.html, 'refund')).toEqual([]);
    expect(forms(lookup.html, 'resend')).toHaveLength(1);
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(1);

    heldWrite.resolve(refunded());
    const { status, html } = await owner;
    expect(status).toBe(200);
    expect(html).toContain(`Refund ${REFUND_ID}`);
    expect(progressNotice(html)).toBeUndefined();
    expect(forms(html, 'refund')).toHaveLength(1);
  }, 30_000);

  // R3-4. A saved retry's replay starts just before the record expires and answers
  // ambiguously after it. The page offers the original key and terms, and the saved
  // window runs from the ambiguous answer.
  it('saves the retry again with a new window when its replay answers ambiguously after expiry', async () => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      unresolvedRefunds.note(ORGANIZER, savedRefund);
      const heldWrite = deferred<Response>();
      const calls = stubUpstreams({
        refund: [heldWrite.promise],
        order: [completed()],
        detail: [detailRows({ key: REFUND_KEY, abandoned: false })],
      });

      offset = UNRESOLVED_TTL_MS - 1_000;
      const replay = submit({ ...validRefund, quantity: '5', reason: 'typed again' });
      await vi.waitFor(() => expect(callNames(calls)).toContain(`POST ${refundPath}`));
      offset = UNRESOLVED_TTL_MS + 1_000;
      heldWrite.resolve(json({ error: 'response lost after commit' }, 502));
      const { status, html } = await replay;

      expect(status).toBe(200);
      expect(forms(html, 'refund')).toEqual([
        { key: REFUND_KEY, quantity: '2', reason: 'original request', button: 'Retry the same refund' },
      ]);
      expect(refundAlert(html)).toContain(`${REFUND_UNKNOWN} Request: 2 ticket(s), reason “original request”. ${REFUND_EXACT_KEY}`);
      expect(html).not.toContain(REFUND_REPLAY);
      expect(calls.filter((c) => c.method === 'POST').map((c) => [c.key, c.body])).toEqual([
        [REFUND_KEY, { quantity: 2, actor: STAFF, reason: 'original request' }],
      ]);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // R3-3. Saved A blocks submission B. The detail read confirms A abandoned. The
  // refusal stays, the notice names A, and staff get a blank fresh form.
  it('keeps the saved-key refusal when this response retires the blocking retry', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const calls = stubUpstreams({ order: [completed()], detail: [staffDetail(true)] });

    const { status, html } = await submit(newerFields);

    expect(status).toBe(200);
    expect(calls.filter((c) => c.method === 'POST')).toEqual([]);
    const alert = refundAlert(html);
    expect(alert).toContain('This order already has an unresolved refund, so this submission was blocked and did not reach Commerce.');
    expect(alert).not.toContain('Use the saved request below');
    expect(retirementNotice(html)).toBe(
      'An operator recorded the saved refund as abandoned: 2 ticket(s), reason “original request”. If the buyer is still owed, submit a new refund below.',
    );
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    const refundForms = forms(html, 'refund');
    expect(refundForms).toHaveLength(1);
    expect(refundForms[0]).toMatchObject({ quantity: '', reason: '', button: 'Refund' });
    expect([REFUND_KEY, OTHER_REFUND_KEY]).not.toContain(refundForms[0].key);
  }, 30_000);

  // D45 (R4-1, and the saved-key variant from the round 4 audit). Saved retry A is still
  // live when the handler answers, and expires while the lookup waits. The page then
  // finds no saved refund and makes no staff detail read. Expiry is not evidence that A
  // settled, so the page gives the reconcile instruction and offers no refund form.
  it.each<[string, Record<string, string>, Answers, string, string[]]>([
    ['a decided refusal of the saved retry', validRefund, { refund: [json({ error: 'refund unresolved' }, 409)] },
      'refund unresolved Request: 2 ticket(s), reason “original request”.', [REFUND_KEY]],
    ['a saved-key refusal', newerFields, {},
      'This order already has an unresolved refund, so this submission was blocked and did not reach Commerce. The unresolved request: 2 ticket(s), reason “original request”.', []],
  ])('offers no refund form after %s whose saved retry expired during the lookup', async (_name, fields, answers, alertStart, writes) => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    // Before the tracker module loads: it captures Date.now as its clock.
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      unresolvedRefunds.note(ORGANIZER, savedRefund);
      const heldLookup = deferred<Response>();
      const calls = stubUpstreams({ ...answers, order: [heldLookup.promise] });

      const page = submit(fields);
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));
      // The handler kept the live entry. It expires before the page reads it again.
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(savedRefund);
      offset = UNRESOLVED_TTL_MS + 1;
      heldLookup.resolve(completed());
      const { status, html } = await page;

      expect(status).toBe(200);
      expect(refundAlert(html)).toBe(
        `${alertStart} No form on this page carries its key, so a new submission would not replay it. Reconcile this refund before you start another one.`,
      );
      expect(forms(html, 'refund')).toEqual([]);
      expect(forms(html, 'resend')).toHaveLength(1);
      expect(callNames(calls)).toEqual([...writes.map(() => `POST ${refundPath}`), `GET ${orderPath}`]);
      expect(calls.filter((c) => c.method === 'POST').map((c) => c.key)).toEqual(writes);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // D49 (R5-1). The page finds saved refund A after its lookup and starts the staff
  // detail read. A expires during the read, and the detail does not name A. Expiry is not
  // evidence that A settled: the page offers no refund form and names A by key and terms.
  // A plain lookup has no action alert, so the instruction is its own notice.
  it.each<[string, Record<string, string>, string | undefined]>([
    ['a plain lookup', { _action: 'lookup', order_id: ORDER, ticket_ref: '' }, undefined],
    ['an invalid refund', { ...validRefund, quantity: '0', reason: 'typed again', idempotency_key: OTHER_REFUND_KEY },
      'Quantity must be a whole number between 1 and 50.'],
  ])('names the observed refund and offers no refund form when it expires during the detail read of %s', async (_name, fields, alert) => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    // Before the tracker module loads: it captures Date.now as its clock.
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      unresolvedRefunds.note(ORGANIZER, savedRefund);
      const heldDetail = deferred<Response>();
      const calls = stubUpstreams({ order: [completed()], detail: [heldDetail.promise] });

      const page = submit(fields);
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
      offset = UNRESOLVED_TTL_MS + 1;
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
      heldDetail.resolve(detailRows({ key: OTHER_REFUND_KEY, abandoned: false }));
      const { status, html } = await page;

      expect(status).toBe(200);
      expect(reconcileNotice(html)).toBe(
        `This page found an unresolved refund for this order, but it cannot offer a retry of it now: key ${REFUND_KEY}, 2 ticket(s), reason “original request”. Commerce did not confirm how this refund ended, so it may have moved money. No form on this page carries its key. ${REFUND_RECONCILE}`,
      );
      expect(forms(html, 'refund')).toEqual([]);
      expect(forms(html, 'resend')).toHaveLength(1);
      expect(refundAlert(html)).toBe(alert);
      expect(html.match(/role="alert"/g) ?? []).toHaveLength(alert === undefined ? 0 : 1);
      expect(retirementNotice(html)).toBeUndefined();
      expect(html).not.toContain('typed again');
      expect(calls.filter((c) => c.method === 'POST')).toEqual([]);
      expect(calls.filter((c) => c.path === detailPath).map((c) => c.assertion)).toEqual([ASSERTION]);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // R7-1. An invalid refund finds saved refund A before the page's public lookup. A
  // expires during that lookup, so the page's own read after the lookup finds nothing.
  // The handler's observation keeps A open: the page still reads the staff detail, offers
  // no refund form and names A by key and terms.
  it('keeps the saved refund an invalid refund found open when it expires during the lookup', async () => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    // Before the tracker module loads: it captures Date.now as its clock.
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      unresolvedRefunds.note(ORGANIZER, savedRefund);
      const heldLookup = deferred<Response>();
      const calls = stubUpstreams({ order: [heldLookup.promise], detail: [detailRows({ key: OTHER_REFUND_KEY, abandoned: false })] });

      const page = submit({ ...validRefund, quantity: '0', reason: 'typed again', idempotency_key: OTHER_REFUND_KEY });
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));
      offset = UNRESOLVED_TTL_MS + 1;
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
      heldLookup.resolve(completed());
      const { status, html } = await page;

      expect(status).toBe(200);
      expect(reconcileNotice(html)).toBe(
        `This page found an unresolved refund for this order, but it cannot offer a retry of it now: key ${REFUND_KEY}, 2 ticket(s), reason “original request”. Commerce did not confirm how this refund ended, so it may have moved money. No form on this page carries its key. ${REFUND_RECONCILE}`,
      );
      expect(forms(html, 'refund')).toEqual([]);
      expect(forms(html, 'resend')).toHaveLength(1);
      expect(refundAlert(html)).toBe('Quantity must be a whole number between 1 and 50.');
      expect(html).not.toContain('typed again');
      expect(calls.filter((c) => c.method === 'POST')).toEqual([]);
      expect(calls.filter((c) => c.path === detailPath).map((c) => c.assertion)).toEqual([ASSERTION]);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // V7-1. An invalid refund finds saved refund A before the lookup. During the lookup an
  // operator's abandonment retires A and another submission saves refund B. The page's
  // read after the lookup finds B, and B is the observation: the earlier A must not
  // replace it. B then expires during the staff detail read, which names only A
  // abandoned. B is still open, so the page offers no refund form and names B.
  it('keeps a refund saved during the lookup open when an invalid refund saw an earlier one', async () => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    // Before the tracker module loads: it captures Date.now as its clock.
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      unresolvedRefunds.note(ORGANIZER, savedRefund);
      const heldLookup = deferred<Response>();
      const heldDetail = deferred<Response>();
      const calls = stubUpstreams({ order: [heldLookup.promise], detail: [heldDetail.promise] });

      const page = submit({ ...validRefund, quantity: '0', reason: 'typed again', idempotency_key: OTHER_REFUND_KEY });
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));
      expect(unresolvedRefunds.clear(ORGANIZER, ORDER, REFUND_KEY)).toBe(true);
      unresolvedRefunds.note(ORGANIZER, newerRefund);
      heldLookup.resolve(completed());
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
      offset = UNRESOLVED_TTL_MS + 1;
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
      heldDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: true }));
      const { status, html } = await page;

      expect(status).toBe(200);
      expect(reconcileNotice(html)).toBe(
        `This page found an unresolved refund for this order, but it cannot offer a retry of it now: key ${OTHER_REFUND_KEY}, 1 ticket(s), reason “second form”. Commerce did not confirm how this refund ended, so it may have moved money. No form on this page carries its key. ${REFUND_RECONCILE}`,
      );
      expect(forms(html, 'refund')).toEqual([]);
      expect(refundAlert(html)).toBe('Quantity must be a whole number between 1 and 50.');
      expect(calls.filter((c) => c.method === 'POST')).toEqual([]);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // D50 (R5-2). Saved A blocks submission B. While B waits for its staff detail read, a
  // lookup retires A. B's read then confirms A abandoned. B did not retire A, so B's alert
  // keeps the refusal, states A's abandonment with A's terms, and gives the new-refund
  // instruction once, beside the blank fresh form.
  it('states the blocking refund\'s abandonment when another response retired it during the detail read', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const heldDetail = deferred<Response>();
    const calls = stubUpstreams({ order: [completed(), completed()], detail: [heldDetail.promise, staffDetail(true)] });

    const b = submit(newerFields);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
    const lookup = await submit({ _action: 'lookup', order_id: ORDER, ticket_ref: '' });
    expect(retirementNotice(lookup.html)).toContain('2 ticket(s), reason “original request”');
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();

    heldDetail.resolve(staffDetail(true));
    const { status, html } = await b;
    expect(status).toBe(200);
    expect(refundAlert(html)).toBe(
      `This order already has an unresolved refund, so this submission was blocked and did not reach Commerce. The blocking request: 2 ticket(s), reason “original request”. An operator recorded this refund as abandoned. ${NEW_REFUND}`,
    );
    expect(retirementNotice(html)).toBeUndefined();
    expect(reconcileNotice(html)).toBeUndefined();
    expect(squash(html).split(NEW_REFUND)).toHaveLength(2);
    const refundForms = forms(html, 'refund');
    expect(refundForms).toHaveLength(1);
    expect(refundForms[0]).toMatchObject({ quantity: '', reason: '', button: 'Refund' });
    expect([REFUND_KEY, OTHER_REFUND_KEY]).not.toContain(refundForms[0].key);
    expect(calls.filter((c) => c.method === 'POST')).toEqual([]);
  }, 30_000);

  // D55 (A6-1). Refund A for one ticket answers ambiguously, and its staff detail read
  // waits. A's saved entry expires. A later submission reuses key A with other terms,
  // answers ambiguously and saves those terms. A's page keeps that saved form, the one
  // retry, but it is not A's retry. The alert names both terms and tells staff to
  // reconcile A before they use the form. It gives no exact-key guarantee for A.
  it('tells staff to reconcile the request when the retry form has its key with other terms', async () => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    // Before the tracker module loads: it captures Date.now as its clock.
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      const heldDetail = deferred<Response>();
      const calls = stubUpstreams({
        refund: [json({ error: 'response lost after commit' }, 502), json({ error: 'response lost after commit' }, 502)],
        order: [completed(), completed()],
        detail: [heldDetail.promise, detailRows({ key: REFUND_KEY, abandoned: false })],
      });
      const laterForm = { orderId: ORDER, quantity: 3, reason: 'later terms', idempotencyKey: REFUND_KEY };
      const laterRetry = { key: REFUND_KEY, quantity: '3', reason: 'later terms', button: 'Retry the same refund' };

      const a = submit({ ...validRefund, quantity: '1', reason: 'one ticket' });
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
      offset = UNRESOLVED_TTL_MS + 1;
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
      const later = await submit({ ...validRefund, quantity: '3', reason: 'later terms' });
      expect(forms(later.html, 'refund')).toEqual([laterRetry]);
      expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(laterForm);

      heldDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: false }));
      const { status, html } = await a;
      expect(status).toBe(200);
      expect(refundAlert(html)).toBe(
        `response lost after commit ${REFUND_UNKNOWN} Request: 1 ticket(s), reason “one ticket”. The retry form below has the same key with different terms: 3 ticket(s), reason “later terms”. Reconcile this request before you use that form.`,
      );
      expect(html).not.toContain(REFUND_EXACT_KEY);
      expect(reconcileNotice(html)).toBeUndefined();
      expect(forms(html, 'refund')).toEqual([laterRetry]);
      expect(calls.filter((c) => c.method === 'POST').map((c) => [c.key, c.body])).toEqual([
        [REFUND_KEY, { quantity: 1, actor: STAFF, reason: 'one ticket' }],
        [REFUND_KEY, { quantity: 3, actor: STAFF, reason: 'later terms' }],
      ]);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // D55, D49. A plain lookup finds saved refund A and starts its staff detail read. A
  // expires, and a later submission saves key A with other terms. The lookup has no action
  // alert, so its notice names A and the form's terms and tells staff to reconcile A first.
  it('names the observed request and the retry form\'s other terms when a later request reuses its key during the detail read', async () => {
    const realNow = Date.now.bind(Date);
    let offset = 0;
    // Before the tracker module loads: it captures Date.now as its clock.
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => realNow() + offset);
    try {
      const { unresolvedRefunds, UNRESOLVED_TTL_MS } = await import('../src/lib/unresolved-refunds');
      unresolvedRefunds.note(ORGANIZER, savedRefund);
      const heldDetail = deferred<Response>();
      const calls = stubUpstreams({
        refund: [json({ error: 'response lost after commit' }, 502)],
        order: [completed(), completed()],
        detail: [heldDetail.promise, detailRows({ key: REFUND_KEY, abandoned: false })],
      });
      const laterRetry = { key: REFUND_KEY, quantity: '3', reason: 'later terms', button: 'Retry the same refund' };

      const lookup = submit({ _action: 'lookup', order_id: ORDER, ticket_ref: '' });
      await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${detailPath}`));
      offset = UNRESOLVED_TTL_MS + 1;
      const later = await submit({ ...validRefund, quantity: '3', reason: 'later terms' });
      expect(forms(later.html, 'refund')).toEqual([laterRetry]);

      heldDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: false }));
      const { status, html } = await lookup;
      expect(status).toBe(200);
      expect(refundAlert(html)).toBeUndefined();
      expect(reconcileNotice(html)).toBe(
        `This page found an unresolved refund for this order, but it cannot offer a retry of it now: key ${REFUND_KEY}, 2 ticket(s), reason “original request”. Commerce did not confirm how this refund ended, so it may have moved money. The retry form below has the same key with different terms: 3 ticket(s), reason “later terms”. Reconcile this refund before you use that form.`,
      );
      expect(forms(html, 'refund')).toEqual([laterRetry]);
    } finally {
      clock.mockRestore();
    }
  }, 30_000);

  // D56 (R6-1). Refund A holds the claim when submission B arrives, so B is refused. A
  // answers ambiguously and is saved. B's lookup then finds A saved and starts its staff
  // detail read. While that read waits, a replay of A succeeds and clears it. The detail
  // does not name A. B's alert names A but does not tell staff to reconcile it, so the
  // page keeps the separate notice for A and offers no refund form.
  it('keeps the reconcile notice on a claim-blocked page when a replay clears the observed key during the detail read', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    const heldWrite = deferred<Response>();
    const heldLookup = deferred<Response>();
    const heldDetail = deferred<Response>();
    const calls = stubUpstreams({
      refund: [heldWrite.promise, refunded()],
      order: [heldLookup.promise, completed(), completed()],
      detail: [detailRows({ key: REFUND_KEY, abandoned: false }), heldDetail.promise],
    });
    const detailReads = () => callNames(calls).filter((n) => n === `GET ${detailPath}`).length;

    const a = submit(validRefund);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`POST ${refundPath}`));
    const b = submit(newerFields);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));
    heldWrite.resolve(json({ error: 'response lost after commit' }, 502));
    const aPage = await a;
    expect(aPage.html).toContain(REFUND_UNKNOWN);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(savedRefund);

    heldLookup.resolve(completed());
    await vi.waitFor(() => expect(detailReads()).toBe(2));
    const replay = await submit(validRefund);
    expect(replay.html).toContain(`Refund ${REFUND_ID}`);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();

    heldDetail.resolve(detailRows());
    const { status, html } = await b;
    expect(status).toBe(200);
    const alert = refundAlert(html);
    expect(alert).toContain(CLAIM_BLOCKED);
    expect(alert).toContain(`The request in progress: key ${REFUND_KEY}, 2 ticket(s), reason “original request”.`);
    expect(alert).toContain(LOOK_UP_AGAIN);
    expect(alert).not.toContain(REFUND_RECONCILE);
    expect(reconcileNotice(html)).toBe(
      `This page found an unresolved refund for this order, but it cannot offer a retry of it now: key ${REFUND_KEY}, 2 ticket(s), reason “original request”. Commerce did not confirm how this refund ended, so it may have moved money. No form on this page carries its key. ${REFUND_RECONCILE}`,
    );
    expect(forms(html, 'refund')).toEqual([]);
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.key)).toEqual([REFUND_KEY, REFUND_KEY]);
  }, 30_000);

  // D57 (R6-2). A first attempt under key A asks for more tickets than the order has, and
  // Commerce refuses it before it binds the key. While that page waits for its lookup, a
  // later valid submission under A answers ambiguously and is saved. The first page's
  // detail read confirms A abandoned, so the page retires the saved request. The quantity
  // refusal stays beside the retirement notice, and each message names its own terms.
  it('keeps a first-attempt refusal beside the retirement of a later request under its key', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    const heldLookup = deferred<Response>();
    const calls = stubUpstreams({
      refund: [json({ error: 'refund quantity exceeds the order' }, 400), json({ error: 'response lost after commit' }, 502)],
      order: [heldLookup.promise, completed()],
      detail: [detailRows({ key: REFUND_KEY, abandoned: false }), detailRows({ key: REFUND_KEY, abandoned: true })],
    });

    const first = submit({ ...validRefund, quantity: '9', reason: 'too many' });
    await vi.waitFor(() => expect(callNames(calls)).toContain(`GET ${orderPath}`));
    const later = await submit(validRefund);
    expect(later.html).toContain(REFUND_UNKNOWN);
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toEqual(savedRefund);

    heldLookup.resolve(completed());
    const { status, html } = await first;
    expect(status).toBe(200);
    expect(refundAlert(html)).toBe('refund quantity exceeds the order Request: 9 ticket(s), reason “too many”.');
    expect(retirementNotice(html)).toBe(
      `An operator recorded the saved refund as abandoned: 2 ticket(s), reason “original request”. ${NEW_REFUND}`,
    );
    expect(unresolvedRefunds.find(ORGANIZER, ORDER)).toBeUndefined();
    const refundForms = forms(html, 'refund');
    expect(refundForms).toHaveLength(1);
    expect(refundForms[0]).toMatchObject({ quantity: '', reason: '', button: 'Refund' });
    expect([REFUND_KEY, OTHER_REFUND_KEY]).not.toContain(refundForms[0].key);
    expect(calls.filter((c) => c.method === 'POST').map((c) => [c.key, c.body])).toEqual([
      [REFUND_KEY, { quantity: 9, actor: STAFF, reason: 'too many' }],
      [REFUND_KEY, { quantity: 2, actor: STAFF, reason: 'original request' }],
    ]);
  }, 30_000);

  // D58 (R6-3). A lookup while the saved retry's replay holds the claim keeps the saved
  // form and its exact-key guarantee. It leaves out the instruction to ask the original
  // staff member to retry: staff wait for the request in progress. With no claim held,
  // the saved form gives that instruction.
  it('gives the staff-identity retry instruction on the saved form only while no claim is held', async () => {
    const { unresolvedRefunds } = await import('../src/lib/unresolved-refunds');
    unresolvedRefunds.note(ORGANIZER, savedRefund);
    const heldWrite = deferred<Response>();
    const calls = stubUpstreams({
      refund: [heldWrite.promise],
      order: [completed(), completed(), completed()],
      detail: [detailRows({ key: REFUND_KEY, abandoned: false }), detailRows({ key: REFUND_KEY, abandoned: false })],
    });
    const lookupFields = { _action: 'lookup', order_id: ORDER, ticket_ref: '' };
    const ASK_ORIGINAL = 'ask that staff member to retry it';
    const savedForm = (html: string) => squash(html.split('<form').find((f) => f.includes('Retry this refund')) ?? '');

    const idle = await submit(lookupFields);
    expect(progressNotice(idle.html)).toBeUndefined();
    expect(savedForm(idle.html)).toContain(ASK_ORIGINAL);

    const owner = submit(validRefund);
    await vi.waitFor(() => expect(callNames(calls)).toContain(`POST ${refundPath}`));
    const held = await submit(lookupFields);
    expect(progressNotice(held.html)).toContain('A refund for this order is in progress');
    expect(forms(held.html, 'refund')).toEqual([
      { key: REFUND_KEY, quantity: '2', reason: 'original request', button: 'Retry the same refund' },
    ]);
    expect(savedForm(held.html)).toContain('A repeat under that key cannot create a second refund.');
    expect(held.html).not.toContain(ASK_ORIGINAL);

    heldWrite.resolve(refunded());
    expect((await owner).html).toContain(`Refund ${REFUND_ID}`);
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.key)).toEqual([REFUND_KEY]);
  }, 30_000);

  // D47 (R4-3). Staff B joins staff A's first refund under key A. Commerce answers
  // ambiguously, so A's owner saves A. B's staff detail read confirms A abandoned, so
  // B's page retires A. The joined alert keeps the owner's message and terms and states
  // no unknown outcome. The notice states the abandonment, and a blank fresh form follows.
  it('states no unknown outcome on a joined page that retires its own key', async () => {
    const entered = observeRefundHandler();
    const heldWrite = deferred<Response>();
    const heldOwnerDetail = deferred<Response>();
    const writes: (string | null)[] = [];
    const detailReads: (string | null)[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      const method = init?.method ?? 'GET';
      const headers = new Headers(init?.headers);
      if (method === 'POST' && url.pathname === refundPath) {
        writes.push(headers.get('Idempotency-Key'));
        if (writes.length > 1) {
          unexpected.push('second refund write');
          throw new Error('unexpected second refund write');
        }
        return heldWrite.promise;
      }
      if (method === 'GET' && url.pathname === orderPath) return completed();
      if (method === 'GET' && url.pathname === detailPath) {
        const assertion = headers.get('X-Catalog-Organizer-Assertion');
        detailReads.push(assertion);
        // B's read answers at once. A's read, if A's page makes one, waits until B's
        // page is rendered, so only B's page can retire A.
        return assertion === staffB.organizerAssertion
          ? detailRows({ key: REFUND_KEY, abandoned: true })
          : heldOwnerDetail.promise;
      }
      unexpected.push(`${method} ${url.pathname}`);
      throw new Error(`unexpected request: ${method} ${url}`);
    }));

    const owner = submit({ ...validRefund, quantity: '2', reason: 'owner terms' });
    await vi.waitFor(() => expect(writes).toHaveLength(1));
    const joiner = submitAs(staffB, { ...validRefund, quantity: '1', reason: 'joiner terms' });
    await vi.waitFor(() => expect(entered).toEqual([REFUND_KEY, REFUND_KEY]));
    heldWrite.resolve(json({ error: 'response lost after commit' }, 502));

    const { status, html } = await joiner;
    heldOwnerDetail.resolve(detailRows({ key: REFUND_KEY, abandoned: true }));
    await owner;

    expect(status).toBe(200);
    expect(detailReads).toContain(staffB.organizerAssertion);
    expect(refundAlert(html)).toBe(`response lost after commit ${JOINED}: 2 ticket(s), reason “owner terms”.`);
    expect(html).not.toContain(REFUND_UNKNOWN);
    expect(retirementNotice(html)).toBe(
      'An operator recorded the saved refund as abandoned: 2 ticket(s), reason “owner terms”. If the buyer is still owed, submit a new refund below.',
    );
    const refundForms = forms(html, 'refund');
    expect(refundForms).toHaveLength(1);
    expect(refundForms[0]).toMatchObject({ quantity: '', reason: '', button: 'Refund' });
    expect(refundForms[0].key).toMatch(UUID_SHAPE);
    expect(refundForms[0].key).not.toBe(REFUND_KEY);
    expect(html).not.toContain('joiner terms');
    expect(writes).toEqual([REFUND_KEY]);
  }, 30_000);

  // A joined correction keeps the owner's terms and the owner's status (D34, A9.6).
  it('prefills a joined correction with the owner\'s terms and answers the owner\'s status', async () => {
    const entered = observeRefundHandler();
    const heldWrite = deferred<Response>();
    const calls = stubUpstreams({ refund: [heldWrite.promise], order: [completed(), completed()] });

    const owner = submit({ ...validRefund, quantity: '3', reason: 'owner terms' });
    await vi.waitFor(() => expect(callNames(calls)).toContain(`POST ${refundPath}`));
    const joiner = submitAs(staffB, { ...validRefund, quantity: '1', reason: 'joiner terms' });
    await vi.waitFor(() => expect(entered).toEqual([REFUND_KEY, REFUND_KEY]));
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(1);

    heldWrite.resolve(json({ error: 'refund order not found' }, 404));
    const pages = await Promise.all([owner, joiner]);
    for (const page of pages) {
      expect(page.status).toBe(404);
      const refundForms = forms(page.html, 'refund');
      expect(refundForms).toHaveLength(1);
      expect(refundForms[0]).toMatchObject({ quantity: '3', reason: 'owner terms', button: 'Refund' });
      expect(refundForms[0].key).toMatch(UUID_SHAPE);
      expect(refundForms[0].key).not.toBe(REFUND_KEY);
      expect(page.html).not.toContain('joiner terms');
    }
    expect(refundAlert(pages[1].html)).toBe(`refund order not found ${JOINED}: 3 ticket(s), reason “owner terms”.`);
    expect(refundAlert(pages[0].html)).toBe('refund order not found Request: 3 ticket(s), reason “owner terms”.');
    expect(calls.filter((c) => c.method === 'POST').map((c) => [c.key, c.body])).toEqual([
      [REFUND_KEY, { quantity: 3, actor: STAFF, reason: 'owner terms' }],
    ]);
  }, 30_000);

  // The template contract for a joined submission whose owner threw (A9.5). The real
  // client throws only before it sends, in the owner's own turn, so this case gives
  // the page the handler's result directly.
  it('renders one safe alert with the owner\'s terms, and no fresh form, when the joined owner failed', async () => {
    vi.doMock('../src/lib/order-actions', async (importOriginal) => {
      const real = await importOriginal<typeof import('../src/lib/order-actions')>();
      return {
        ...real,
        handleRefund: async (): Promise<import('../src/lib/order-actions').RefundActionResult> => ({
          kind: 'refund',
          action: {
            kind: 'refund-refused',
            reason: 'failed',
            message: real.OWNER_FAILED_REFUND_MESSAGE,
            request: savedRefund,
            joined: true,
            unresolved: false,
            settlement: null,
            blockingClaim: null,
          },
          clearTerms: true,
        }),
      };
    });
    const calls = stubUpstreams({ order: [completed()] });

    const { status, html } = await submit({ ...validRefund, quantity: '9', reason: 'waiter terms' });

    expect(status).toBe(200);
    expect(refundAlert(html)).toBe(
      'The refund request could not be sent from this page (a configuration error). Nothing was sent to Commerce. Contact support before you try again. Request: 2 ticket(s), reason “original request”.',
    );
    expect(html.match(/role="alert"/g)).toHaveLength(1);
    expect(forms(html, 'refund')).toEqual([]);
    expect(forms(html, 'resend')).toHaveLength(1);
    expect(html).not.toContain('waiter terms');
    expect(callNames(calls)).toEqual([`GET ${orderPath}`]);
  }, 30_000);
});

describe('mutation pages classify unreadable success responses', () => {
  it('keeps the event key and tells the operator to reconcile before retrying', async () => {
    const key = '00000000-0000-4000-8000-000000000099';
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if ((init?.method ?? 'GET') === 'POST') return json({}, 201);
      if (String(input).includes('/public/venues')) {
        return json(venues());
      }
      throw new Error(`unexpected request: ${String(input)}`);
    }));

    const response = await renderPage(
      '../src/pages/events/new.astro',
      post('/admin/events/new', {
        _action: 'create-event',
        idempotency_key: key,
        name_en: 'Night',
        name_fr: 'Nuit',
      }),
    );
    const html = await response.text();

    expect(response.status).toBe(200);
    expect(html).toContain('may have saved this step');
    expect(html).toContain('Reload and reconcile the current event state before retrying');
    expect(html).toContain(`name="idempotency_key" value="${key}"`);
    expect(html).toMatch(/name="name_en"[^>]*value="Night"/);
    expect(html).toMatch(/name="name_fr"[^>]*value="Nuit"/);
  }, 30_000);

  it('keeps every performance field, its key, and the selected venue after ambiguity', async () => {
    const key = '00000000-0000-4000-8000-000000000098';
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if ((init?.method ?? 'GET') === 'POST') return json({}, 201);
      if (String(input).includes('/public/venues')) return json(venues());
      throw new Error(`unexpected request: ${String(input)}`);
    }));

    const path = `/admin/events/new?event=${EVENT}`;
    const response = await renderPage(
      '../src/pages/events/new.astro',
      post(path, {
        _action: 'create-performance',
        idempotency_key: key,
        venue_id: OTHER_VENUE,
        starts_at: '2026-09-18T19:30:00+02:00',
        timezone: 'Europe/Paris',
      }),
    );
    const html = await response.text();

    expect(response.status).toBe(200);
    expect(html).toContain(`name="idempotency_key" value="${key}"`);
    expect(html).toMatch(new RegExp(`<option value="${OTHER_VENUE}" selected`));
    expect(html).toMatch(/name="starts_at"[^>]*value="2026-09-18T19:30:00\+02:00"/);
    expect(html).toMatch(/name="timezone"[^>]*value="Europe\/Paris"/);
  }, 30_000);

  it('keeps every ticket-type field and its key after ambiguity', async () => {
    const key = '00000000-0000-4000-8000-000000000097';
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if ((init?.method ?? 'GET') === 'POST') return json({}, 201);
      if (String(input).includes('/public/venues')) return json(venues());
      throw new Error(`unexpected request: ${String(input)}`);
    }));

    const path = `/admin/events/new?event=${EVENT}&performance=${PERFORMANCE}`;
    const response = await renderPage(
      '../src/pages/events/new.astro',
      post(path, {
        _action: 'create-ticket-type',
        idempotency_key: key,
        tt_name_en: 'Balcony',
        tt_name_fr: 'Balcon',
        amount: '4250',
        currency: 'CAD',
      }),
    );
    const html = await response.text();

    expect(response.status).toBe(200);
    expect(html).toContain(`name="idempotency_key" value="${key}"`);
    expect(html).toMatch(/name="tt_name_en"[^>]*value="Balcony"/);
    expect(html).toMatch(/name="tt_name_fr"[^>]*value="Balcon"/);
    expect(html).toMatch(/name="amount"[^>]*value="4250"/);
    expect(html).toMatch(/name="currency"[^>]*value="CAD"/);
  }, 30_000);

  it('treats a fetch-observed connection reset as an ambiguous event write', async () => {
    let writeObserved = false;
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      if ((init?.method ?? 'GET') === 'POST') {
        writeObserved = true;
        return Promise.reject(new Error('connection reset'));
      }
      if (String(input).includes('/public/venues')) return Promise.resolve(json(venues()));
      return Promise.reject(new Error(`unexpected request: ${String(input)}`));
    }));

    const response = await renderPage(
      '../src/pages/events/new.astro',
      post('/admin/events/new', {
        _action: 'create-event',
        idempotency_key: 'reset-key',
        name_en: 'Night',
        name_fr: 'Nuit',
      }),
    );
    const html = await response.text();

    expect(writeObserved).toBe(true);
    expect(html).toContain('may have saved this step');
    expect(html).not.toContain('Something went wrong talking to the catalog');
  }, 30_000);

  it('does not claim a publish retry carries an idempotency key', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if ((init?.method ?? 'GET') === 'POST') return json({}, 200);
      if (String(input).includes('/public/venues')) return json(venues());
      throw new Error(`unexpected request: ${String(input)}`);
    }));

    const path = `/admin/events/new?event=${EVENT}&performance=${PERFORMANCE}&ticket_type=ready`;
    const response = await renderPage(
      '../src/pages/events/new.astro',
      post(path, { _action: 'publish-performance' }),
    );
    const html = await response.text();

    expect(html).toContain('may have published this date');
    expect(html).not.toContain('idempotency key');
  }, 30_000);

  it('does not claim an unreadable channel create was rejected', async () => {
    vi.stubGlobal('fetch', vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) =>
      (init?.method ?? 'GET') === 'POST' ? json({}, 201) : json({ channels: [] }),
    ));

    const response = await renderPage(
      '../src/pages/channels.astro',
      post('/admin/channels', {
        _action: 'create',
        code: 'box-office',
        display_name: 'Box office',
        kind: 'pos',
        enabled: 'on',
      }),
    );
    const html = await response.text();

    expect(response.status).toBe(200);
    expect(html).toContain('may have saved this channel change');
    expect(html).toContain('Reload and reconcile the channel list before retrying');
    expect(html).not.toContain('The change was not saved');
  }, 30_000);

  it('tells the operator to reconcile an undecidable 5xx venue write', async () => {
    let writeObserved = false;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if ((init?.method ?? 'GET') === 'POST') {
        writeObserved = true;
        return json({ error: 'failed after commit' }, 502);
      }
      if (url.includes('/public/venues?')) {
        return json(venues());
      }
      if (url.includes(`/public/venues/${VENUE}/seat-maps`)) {
        return json({ seat_maps: [] });
      }
      throw new Error(`unexpected request: ${url}`);
    }));

    const response = await renderPage(
      '../src/pages/venues/[id].astro',
      post(`/admin/venues/${VENUE}`, {
        _action: 'create-map',
        name: 'Floor',
      }),
      { id: VENUE },
    );
    const html = await response.text();

    expect(response.status).toBe(200);
    expect(writeObserved).toBe(true);
    expect(html).toContain('may have saved this venue change');
    expect(html).toContain('Reload and reconcile the venue before retrying');
    expect(html).not.toContain('Could not save: Catalog accepted');
  }, 30_000);

  it('does not claim an unreadable allocation replace saved nothing', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).includes('/availability')) {
        return json({
          slot_id: SLOT,
          capacity: 100,
          buyer_held: 0,
          operational_held: 0,
          reservation_held: 0,
          confirmed: 0,
          available: 100,
          public_available: 100,
          offering_status: 'open',
          channels: [],
          inventory_kind: 'ga',
          allocation_revision: 2,
        });
      }
      if (init?.method === 'PUT') return json({}, 200);
      if (String(input).includes('/internal/channels')) return json({ channels: [] });
      throw new Error(`unexpected request: ${String(input)}`);
    }));

    const response = await renderPage(
      '../src/pages/slots/[id].astro',
      post(`/admin/slots/${SLOT}`, { allocationRevision: '2' }),
      { id: SLOT },
    );
    const html = await response.text();

    expect(response.status).toBe(200);
    expect(html).toContain('may have saved this allocation set');
    expect(html).toContain('Reload and reconcile the current allocations before retrying');
    expect(html).not.toContain('Nothing was saved — try again');
  }, 30_000);
});

// ---------------------------------------------------------------------------------------
// TKT-286. The slot page for a SEATED pool: allocations read-only, plus one separate
// "Clear allocations" operation. Everything below drives the real page through the real
// Astro container and a stubbed inventory, and observes the only things a request can
// leave behind: the response and the PUTs inventory received.
// ---------------------------------------------------------------------------------------

const SELLER = 'c0000000-0000-4000-8000-000000000001';
const OTHER_ORGANIZER = '00000000-0000-4000-8000-0000000000ff';

/** A POST that can carry the same field twice, which `post()` (a Record) cannot. */
function postEntries(path: string, entries: Array<[string, string]>): Request {
  return new Request(`http://backoffice.test${path}`, {
    method: 'POST',
    headers: { 'content-type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams(entries),
  });
}

// Non-default on purpose, so a row rendered from defaults cannot pass: a code-gated
// reseller allocation with every optional boundary set (seconds and microseconds), and a
// plain one that is already released.
const legacyChannels = [
  {
    channel: 'reseller-acme',
    cap: 40,
    release_at: '2026-10-01T09:30:15.123456Z',
    released: false,
    opens_at: '2026-09-20T08:00:00Z',
    closes_at: '2026-09-30T22:15:30Z',
    window_open: false,
    requires_code: true,
    sold_by: SELLER,
    held: 3,
    confirmed: 4,
    available: 33,
  },
  {
    channel: 'pos',
    cap: 12,
    released: true,
    window_open: true,
    held: 1,
    confirmed: 0,
    available: 11,
  },
];

function availabilityBody(
  kind: 'ga' | 'seated',
  channels: unknown[] = legacyChannels,
  revision: number | null = 2,
) {
  return {
    slot_id: SLOT,
    capacity: 100,
    buyer_held: 0,
    operational_held: 0,
    reservation_held: 0,
    confirmed: 0,
    available: 100,
    public_available: 100,
    offering_status: 'open',
    channels,
    inventory_kind: kind,
    ...(revision === null ? {} : { allocation_revision: revision }),
  };
}

type Put = { url: string; body: Record<string, unknown> };

/** Stub inventory. `read` is the availability body, or 'fail' for a failed read. */
function stubInventory(
  read: unknown,
  put: (body: Record<string, unknown>) => Response = () => json({ slot_id: SLOT, allocations: [] }),
): Put[] {
  const puts: Put[] = [];
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (init?.method === 'PUT') {
      const body = JSON.parse(String(init.body)) as Record<string, unknown>;
      puts.push({ url, body });
      return put(body);
    }
    if (url.includes('/availability')) {
      return read === 'fail' ? json({ error: 'inventory is down' }, 500) : json(read);
    }
    if (url.includes('/internal/channels')) return json({ channels: [] });
    throw new Error(`unexpected request: ${url}`);
  }));
  return puts;
}

const SLOT_PAGE = '../src/pages/slots/[id].astro';
const slotPath = `/admin/slots/${SLOT}`;
const clearEntries = (revision = '2'): Array<[string, string]> => [
  ['allocationRevision', revision],
  ['_action', 'clear-allocations'],
];

/** The text of one named cell of one row, so an assertion names WHICH value it checks. */
function cell(html: string, channel: string, field: string): string | undefined {
  const row = new RegExp(`<tr[^>]*data-channel="${channel}"[^>]*>([\\s\\S]*?)</tr>`).exec(html)?.[1];
  const td = row && new RegExp(`<td[^>]*data-field="${field}"[^>]*>([\\s\\S]*?)</td>`).exec(row)?.[1];
  return td?.replace(/<[^>]*>/g, '').replace(/\s+/g, ' ').trim();
}

/**
 * The whole document without the layout's UI-language form. The layout header has this
 * form on every signed-in page (TKT-368), so a form check on the whole page also counts
 * it. This removes only that form and keeps all other HTML, inside or outside <main>.
 * When there is not exactly one such form, this throws, so a change to the header makes
 * the test fail and does not silently change what the test checks.
 */
function withoutUiLanguageForm(html: string): string {
  // `\s` before `action`, not `\b`: `\b` also matches inside `data-action=`.
  const languageForm = /<form\b[^>]*\saction="\/admin\/ui-language"[^>]*>[\s\S]*?<\/form>/g;
  const found = html.match(languageForm)?.length ?? 0;
  if (found !== 1) throw new Error(`expected exactly one UI-language form, found ${found}`);
  return html.replace(languageForm, '');
}

/** Every `name="…"` inside every <form>, as one list per form. */
function formControlNames(html: string): string[][] {
  return [...html.matchAll(/<form\b[\s\S]*?<\/form>/g)].map((f) =>
    [...f[0].matchAll(/\bname="([^"]*)"/g)].map((m) => m[1]),
  );
}

describe('the slot page for a seated pool', () => {
  it('labels seated availability as pool capacity and omits GA allocation guidance', async () => {
    const body = { ...availabilityBody('seated'), available: 100, public_available: 74 };
    stubInventory(body);
    const response = await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT });
    const html = await response.text();

    expect(html).toMatch(/Available pool capacity:\s*<strong data-available="100">\s*100<\/strong>/);
    expect(html).not.toContain('stays available to the public channel');
    expect(html).not.toContain('74</strong> is currently available to the public');
  }, 30_000);

  it('renders the stored allocations as text, with no editable control (COS1)', async () => {
    const puts = stubInventory(availabilityBody('seated'));
    const response = await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT });
    const html = await response.text();

    expect(response.status).toBe(200);
    // Exact values, asserted per field, so dropping or defaulting one is visible.
    expect(cell(html, 'reseller-acme', 'cap')).toBe('40');
    expect(cell(html, 'reseller-acme', 'consumption')).toBe('7');
    expect(cell(html, 'reseller-acme', 'release')).toContain('2026-10-01T09:30:15.123456Z');
    expect(cell(html, 'reseller-acme', 'opens')).toBe('2026-09-20T08:00:00Z');
    expect(cell(html, 'reseller-acme', 'closes')).toBe('2026-09-30T22:15:30Z');
    expect(cell(html, 'reseller-acme', 'window')).toBe('closed');
    expect(cell(html, 'reseller-acme', 'requires-code')).toBe('yes');
    expect(cell(html, 'reseller-acme', 'sold-by')).toBe(SELLER);
    expect(cell(html, 'pos', 'cap')).toBe('12');
    expect(cell(html, 'pos', 'consumption')).toBe('1');
    expect(cell(html, 'pos', 'requires-code')).toBe('no');
    expect(cell(html, 'pos', 'sold-by')).toBe('—');

    // No editable control, and not a disabled copy of the editor either.
    expect(html).not.toMatch(/name="(cap|channel|releaseAt|clearRelease)\./);
    expect(html).not.toContain('data-action="save-allocations"');
    expect(html).not.toContain('Save allocations');
    expect(html).not.toMatch(/<input[^>]*type="(number|text|checkbox)"/);
    expect(puts).toHaveLength(0);
  }, 30_000);

  it('offers one separate clear form whose only named controls are the revision and the operation (COS1, D8)', async () => {
    stubInventory(availabilityBody('seated'));
    const html = await (await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT })).text();

    const forms = formControlNames(withoutUiLanguageForm(html));
    expect(forms).toHaveLength(1);
    expect([...forms[0]].sort()).toEqual(['_action', 'allocationRevision']);
    expect(html).toMatch(/name="_action"[^>]*value="clear-allocations"|value="clear-allocations"[^>]*name="_action"/);
    expect(html).toMatch(/data-allocation-revision/);
    expect(html).toMatch(/name="allocationRevision"[^>]*value="2"|value="2"[^>]*name="allocationRevision"/);
    const button = /<button[^>]*data-action="clear-allocations"[^>]*>/.exec(html)?.[0] ?? '';
    expect(button).not.toBe('');
    expect(button).not.toContain('disabled');
    expect(button).not.toContain('name=');
    // The empty action retains a bookmarked query in the POST target; dispatch reads the
    // body `_action`. This asserts only the empty action; the browser test observes the
    // bookmarked submit (D3).
    expect(html).toMatch(/<form[^>]*action=""/);
  }, 30_000);

  it.each([
    ['no allocation rows', availabilityBody('seated', [], 2)],
    ['no usable rendered revision', availabilityBody('seated', legacyChannels, null)],
  ])('disables the clear button with %s (D7, a UI aid only)', async (_name, body) => {
    stubInventory(body);
    const html = await (await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT })).text();
    const button = /<button[^>]*data-action="clear-allocations"[^>]*>/.exec(html)?.[0] ?? '';
    expect(button).toContain('disabled');
    expect(html).not.toContain('data-action="save-allocations"');
  }, 30_000);

  it('does not render the GA editor-empty claim that the whole slot sells publicly', async () => {
    stubInventory(availabilityBody('seated', []));
    const html = await (await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT })).text();
    expect(html).not.toContain('the whole slot sells publicly');
  }, 30_000);

  it('clears the set with exactly an empty replace carrying the SUBMITTED revision (COS2)', async () => {
    // The fresh read says revision 5; the form carried 2. The write must say 2.
    const puts = stubInventory(availabilityBody('seated', legacyChannels, 5));
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, clearEntries('2')), { id: SLOT });

    expect(response.status).toBe(303);
    // The canonical slot URL: no query. (BASE_URL is not set under vitest, so the
    // `/admin` prefix is not asserted here; the browser spec asserts the real one.)
    expect(response.headers.get('location')).toMatch(new RegExp(`/slots/${SLOT}$`));
    expect(puts).toEqual([
      {
        url: `http://localhost:8081/internal/slots/${SLOT}/channel-allocations`,
        body: { organizer_id: ORGANIZER, allocation_revision: 2, allocations: [] },
      },
    ]);
  }, 30_000);

  it('ignores every other submitted field when clearing', async () => {
    const puts = stubInventory(availabilityBody('seated'));
    const response = await renderPage(
      SLOT_PAGE,
      postEntries(slotPath, [
        ...clearEntries('2'),
        ['organizer_id', OTHER_ORGANIZER],
        ['channel.0', 'reseller-acme'],
        ['cap.0', '1'],
        ['allocations', '[{"channel":"x","cap":1}]'],
        ['allocation_revision', '99'],
      ]),
      { id: SLOT },
    );

    expect(response.status).toBe(303);
    expect(puts.map((p) => p.body)).toEqual([
      { organizer_id: ORGANIZER, allocation_revision: 2, allocations: [] },
    ]);
  }, 30_000);

  it('refuses a stale clear, shows the reload instruction and re-renders the SUBMITTED revision (COS4)', async () => {
    // Inventory is now at revision 3; the page the operator loaded carried 2.
    const puts = stubInventory(availabilityBody('seated', legacyChannels, 3), () =>
      json({ error: 'conflict: allocation set revision mismatch', code: 'allocation_revision_mismatch' }, 409),
    );
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, clearEntries('2')), { id: SLOT });
    const html = await response.text();

    expect(response.status).not.toBe(303);
    expect(puts).toHaveLength(1);
    expect(puts[0].body.allocation_revision).toBe(2);
    expect(html).toContain('Someone else changed this slot’s allocations');
    expect(html).toContain('nothing was cleared');
    expect(html).toMatch(/name="allocationRevision"[^>]*value="2"|value="2"[^>]*name="allocationRevision"/);
    expect(html).not.toMatch(/name="allocationRevision"[^>]*value="3"|value="3"[^>]*name="allocationRevision"/);
    // The stored rows stay on screen and the clear form stays offered.
    expect(cell(html, 'reseller-acme', 'cap')).toBe('40');
    expect(html).toContain('data-action="clear-allocations"');
  }, 30_000);

  it('does not claim an unreadable clear saved nothing', async () => {
    stubInventory(availabilityBody('seated'), () => json({}, 200));
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, clearEntries()), { id: SLOT });
    const html = await response.text();
    expect(response.status).toBe(200);
    expect(html).toContain('may have saved this allocation set');
    expect(html).not.toContain('Nothing was saved — try again');
  }, 30_000);

  it.each([
    ['with no rows', [['allocationRevision', '2']]],
    ['with valid legacy rows', [
      ['allocationRevision', '2'],
      ['channel.0', 'reseller-acme'], ['cap.0', '40'], ['releaseAt.0', '2026-10-01T09:30:15.123456Z'],
      ['channel.1', 'pos'], ['cap.1', '12'], ['releaseAt.1', ''],
    ]],
    ['with an invalid cap', [
      ['allocationRevision', '2'], ['channel.0', 'reseller-acme'], ['cap.0', 'not-a-cap'],
    ]],
  ] as Array<[string, Array<[string, string]>]>)('refuses an editor POST to a seated pool %s at form level (COS3)', async (_name, entries) => {
    const puts = stubInventory(availabilityBody('seated', _name === 'with no rows' ? [] : legacyChannels));
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, entries), { id: SLOT });
    const html = await response.text();

    expect(puts).toHaveLength(0);
    expect(response.status).toBe(400);
    expect(html).toContain('data-form-error');
    expect(html).toContain('Use the Clear allocations action');
    expect(html).not.toContain('data-row-error');
    expect(html).not.toContain('data-action="save-allocations"');
    expect(html).not.toMatch(/<input[^>]*type="(number|text|checkbox)"/);
    const errorPosition = html.indexOf('data-form-error');
    const tablePosition = html.indexOf('<table');
    expect(errorPosition).toBeGreaterThanOrEqual(0);
    expect(tablePosition === -1 || errorPosition < tablePosition).toBe(true);
    if (_name !== 'with no rows') {
      expect(cell(html, 'reseller-acme', 'cap')).toBe('40');
      expect(cell(html, 'pos', 'cap')).toBe('12');
    }
  }, 30_000);

  it.each([
    ['an unknown operation', [['allocationRevision', '2'], ['_action', 'delete-everything']]],
    ['an empty operation', [['allocationRevision', '2'], ['_action', '']]],
    ['a repeated clear', [['allocationRevision', '2'], ['_action', 'clear-allocations'], ['_action', 'clear-allocations']]],
    ['clear then another operation', [['allocationRevision', '2'], ['_action', 'clear-allocations'], ['_action', 'save']]],
    ['another operation then clear', [['allocationRevision', '2'], ['_action', 'save'], ['_action', 'clear-allocations']]],
  ] as Array<[string, Array<[string, string]>]>)('refuses %s with a 400 and no write (D8)', async (_name, entries) => {
    const puts = stubInventory(availabilityBody('seated'));
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, entries), { id: SLOT });
    expect(response.status).toBe(400);
    expect(puts).toHaveLength(0);
  }, 30_000);

  it.each([
    ['a missing revision', [['_action', 'clear-allocations']]],
    ['an empty revision', [['allocationRevision', ''], ['_action', 'clear-allocations']]],
    ['a malformed revision', [['allocationRevision', 'two'], ['_action', 'clear-allocations']]],
    ['a negative revision', [['allocationRevision', '-1'], ['_action', 'clear-allocations']]],
  ] as Array<[string, Array<[string, string]>]>)('refuses a clear with %s with a 400 and no write', async (_name, entries) => {
    const puts = stubInventory(availabilityBody('seated'));
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, entries), { id: SLOT });
    expect(response.status).toBe(400);
    expect(puts).toHaveLength(0);
  }, 30_000);

  it('refuses a clear of an already empty seated set with a 400 and no write (D4)', async () => {
    // Inventory would accept it and burn a revision; the page is the only guard.
    const puts = stubInventory(availabilityBody('seated', []));
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, clearEntries()), { id: SLOT });
    expect(response.status).toBe(400);
    expect(puts).toHaveLength(0);
  }, 30_000);

  it('refuses a clear when its own fresh read failed, with a 400 and no write (D4)', async () => {
    const puts = stubInventory('fail');
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, clearEntries()), { id: SLOT });
    expect(response.status).toBe(400);
    expect(puts).toHaveLength(0);
  }, 30_000);
});

describe('the slot page for a GA pool', () => {
  it('shows the public-channel guidance for unallocated GA capacity', async () => {
    stubInventory(availabilityBody('ga'));
    const html = await (await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT })).text();

    expect(html).toContain('stays available to the public channel');
  }, 30_000);

  it('omits the public-channel guidance when the availability read fails', async () => {
    stubInventory('fail');
    const html = await (await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT })).text();

    expect(html).toContain('Inventory is unavailable');
    expect(html).not.toContain('stays available to the public channel');
  }, 30_000);

  it('refuses the clear operation with a 400 and no write, because inventory would accept an empty GA replace (D4)', async () => {
    const puts = stubInventory(availabilityBody('ga'));
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, clearEntries()), { id: SLOT });
    expect(response.status).toBe(400);
    expect(puts).toHaveLength(0);
  }, 30_000);

  it('still renders the editor, with no clear form and no operation selector (COS5)', async () => {
    stubInventory(availabilityBody('ga'));
    const html = await (await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT })).text();

    expect(html).toContain('data-action="save-allocations"');
    expect(html).toContain('name="cap.0"');
    expect(html).not.toContain('clear-allocations');
    expect(html).not.toContain('name="_action"');
    expect(formControlNames(withoutUiLanguageForm(html))).toHaveLength(1);
  }, 30_000);

  it('runs a POST with no `_action` as the editor, exactly as before (COS5)', async () => {
    const puts = stubInventory(availabilityBody('ga'));
    const response = await renderPage(
      SLOT_PAGE,
      post(slotPath, {
        allocationRevision: '2',
        'channel.0': 'reseller-acme',
        'cap.0': '55',
        'releaseAt.0': '2026-10-01T09:30:15.123456Z',
        'channel.1': 'pos',
        'cap.1': '12',
        'releaseAt.1': '',
      }),
      { id: SLOT },
    );

    expect(response.status).toBe(303);
    // Written out by hand, not derived from toAllocationRequest: the stored window, code
    // gate and seller binding come from inventory's current set, only the cap changed.
    expect(puts).toHaveLength(1);
    expect(puts[0].body).toEqual({
      organizer_id: ORGANIZER,
      allocation_revision: 2,
      allocations: [
        {
          channel: 'reseller-acme',
          cap: 55,
          release_at: '2026-10-01T09:30:15.123456Z',
          opens_at: '2026-09-20T08:00:00Z',
          closes_at: '2026-09-30T22:15:30Z',
          requires_code: true,
          sold_by: SELLER,
        },
        { channel: 'pos', cap: 12, requires_code: false },
      ],
    });
  }, 30_000);

  it('refuses an editor POST that carries an operation selector it does not know (D8)', async () => {
    const puts = stubInventory(availabilityBody('ga'));
    const response = await renderPage(
      SLOT_PAGE,
      postEntries(slotPath, [['allocationRevision', '2'], ['_action', 'save'], ['channel.0', 'pos'], ['cap.0', '12']]),
      { id: SLOT },
    );
    expect(response.status).toBe(400);
    expect(puts).toHaveLength(0);
  }, 30_000);
});

describe('the slot page when the pool kind is unknown', () => {
  it.each([
    ['omitted (version skew)', (() => { const b: Record<string, unknown> = availabilityBody('seated'); delete b.inventory_kind; return b; })()],
    ['unknown', { ...availabilityBody('seated'), inventory_kind: 'hybrid' }],
  ])('shows the inventory-unavailable state, no editor and no clear form, when the kind is %s (D5)', async (_name, body) => {
    const puts = stubInventory(body);
    const html = await (await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT })).text();

    expect(html).toContain('Inventory is unavailable');
    expect(html).not.toContain('stays available to the public channel');
    expect(html).not.toContain('data-action="save-allocations"');
    expect(html).not.toContain('data-action="clear-allocations"');
    expect(withoutUiLanguageForm(html)).not.toContain('<form');
    expect(puts).toHaveLength(0);
  }, 30_000);

  it('refuses a clear POST when the kind is unreadable (D5)', async () => {
    const body: Record<string, unknown> = availabilityBody('seated');
    delete body.inventory_kind;
    const puts = stubInventory(body);
    const response = await renderPage(SLOT_PAGE, postEntries(slotPath, clearEntries()), { id: SLOT });
    expect(response.status).toBe(400);
    expect(puts).toHaveLength(0);
  }, 30_000);
});

// TKT-602 (R1-1, ADR-088). A failed channel-registry read is not an empty registry.
// Inventory answers directly with two allocations. The Catalog operator read is
// redirected, so it fails. The page must keep every row (and the GA editor) and
// show one notice. It must not mark each row as missing from the registry: that
// claim is only true after a successful read. The control case reads the
// registry successfully and marks only the code that the registry does not hold.
describe('the slot page when the channel registry cannot be read', () => {
  let pair: RedirectPair | undefined;

  afterEach(async () => {
    await pair?.close();
    pair = undefined;
    clearClientUrls();
  });

  const availabilityPath = `/internal/slots/${SLOT}/availability?organizer_id=${ORGANIZER}`;
  const channelsPath = '/internal/channels';
  const REGISTRY_NOTICE = 'The channel registry could not be read';
  const registryRow = {
    id: '70000000-0000-4000-8000-000000000001',
    organizer_id: ORGANIZER,
    code: 'reseller-acme',
    display_name: 'Acme',
    kind: 'reseller',
    enabled: true,
    revision: 1,
    created_at: '2026-09-01T10:00:00Z',
    updated_at: '2026-09-01T10:00:00Z',
  };

  async function renderSlot(kind: 'ga' | 'seated', registry: 'redirect' | 'read') {
    pair = await startRedirectPair({
      firstHop: (hit, targetOrigin) => {
        if (hit.method === 'GET' && hit.path === availabilityPath) return jsonAnswer(availabilityBody(kind));
        if (hit.method === 'GET' && hit.path === channelsPath) {
          return registry === 'redirect'
            ? redirectAnswer(targetOrigin, channelsPath)
            : jsonAnswer({ channels: [registryRow] });
        }
        return jsonAnswer({ error: 'unexpected' }, 404);
      },
      target: () => jsonAnswer({ channels: [registryRow] }),
    });
    // Before the page imports its clients: they read their base URLs at import.
    pointClientsAt(pair.firstHop.origin);
    const response = await renderPage(SLOT_PAGE, new Request(`http://backoffice.test${slotPath}`), { id: SLOT });
    return { status: response.status, html: await response.text(), p: pair };
  }

  it.each(['ga', 'seated'] as const)(
    'keeps every %s row, marks none as unregistered and shows one notice when the read is redirected',
    async (kind) => {
      const { status, html, p } = await renderSlot(kind, 'redirect');

      expect(status).toBe(200);
      expect(p.target.hits).toEqual([]);
      expect(p.firstHop.hits.filter((hit) => hit.path === channelsPath)).toHaveLength(1);
      expect(html).not.toContain('Inventory is unavailable');
      expect(html).toMatch(/<tr[^>]*data-channel="reseller-acme"/);
      expect(html).toMatch(/<tr[^>]*data-channel="pos"/);
      expect(html).not.toContain('data-unregistered');
      expect(html).not.toContain('not in the channel registry');
      expect(html.split(REGISTRY_NOTICE)).toHaveLength(2);
      if (kind === 'ga') {
        // Still editable: the registry is a lookup, not a constraint.
        expect(html).toContain('data-action="save-allocations"');
        expect(html).toContain('name="cap.0"');
        expect(html).toContain('name="cap.1"');
      } else {
        expect(html).toContain('data-action="clear-allocations"');
      }
    },
    30_000,
  );

  it.each(['ga', 'seated'] as const)(
    'marks only the unregistered %s row after a successful read, with no notice',
    async (kind) => {
      const { html } = await renderSlot(kind, 'read');

      const acme = /<tr[^>]*data-channel="reseller-acme"[^>]*>([\s\S]*?)<\/tr>/.exec(html)?.[1] ?? '';
      const pos = /<tr[^>]*data-channel="pos"[^>]*>([\s\S]*?)<\/tr>/.exec(html)?.[1] ?? '';
      expect(acme).not.toBe('');
      expect(pos).not.toBe('');
      expect(acme).not.toContain('data-unregistered');
      expect(pos).toContain('data-unregistered');
      expect(html).not.toContain(REGISTRY_NOTICE);
    },
    30_000,
  );
});
