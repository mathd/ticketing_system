import { assert, blank, pair, submit, read, seedLegacy, scanPath, reconcilePath, installProbe, arm, matched, release } from './scanner-controls.mjs';
import { randomUUID } from 'node:crypto';

export async function storageCore({ browser, BASE, token, check, fixture }) {
  // B2: only the terminal id fails. The queued control and other pages remain usable.
  const context = await browser.newContext({ baseURL: BASE });
  await installProbe(context);
  const page = await context.newPage();
  try {
    await pair(page, token);
    await page.route(scanPath, route => route.fulfill({ status: 503, body: 'not decided' }));
    const controlRequest = page.waitForRequest(r => scanPath(r.url()) && r.method() === 'POST');
    await submit(page, fixture().credential);
    const control = (await controlRequest).postDataJSON().occurrence_id;
    await page.getByRole('heading', { name: 'Offline decision' }).waitFor();
    await page.waitForFunction(id => window.__tkt558IdbProbe.events.some(e => e.id === id && e.state === 'QUEUED' && e.event === 'complete'), control);
    await page.unroute(scanPath);
    await page.route(scanPath, route => route.fulfill({ status: 409, contentType: 'application/json', body: '{"decision":"rejected","reason":"refunded"}' }));
    // The refusal id is captured at the transport boundary, before its response.
    let terminal;
    await page.unroute(scanPath);
    await page.route(scanPath, async route => {
      terminal = route.request().postDataJSON().occurrence_id;
      await arm(page, { id: terminal, state: 'RESOLVED', action: 'throw' });
      await route.fulfill({ status: 409, contentType: 'application/json', body: '{"decision":"rejected","reason":"refunded"}' });
    });
    await submit(page, 'denial-with-failed-write');
    await page.getByRole('heading', { name: 'Rejected', exact: true }).waitFor();
    await matched(page, { id: terminal, state: 'RESOLVED' });
    await page.getByText('The outcome write needs repair. Keep this page open and retry storage.').waitFor();
    const pending = (await read(page)).find(row => row.occurrenceId === terminal);
    assert.equal(pending.state, 'PENDING');
    await page.clock.install({ time: new Date() });
    await arm(page, { id: terminal, state: 'PENDING', action: 'abort' });
    await page.clock.runFor(31_001);
    assert.ok((await read(page)).find(row => row.occurrenceId === terminal).leaseExpiresAt < await page.evaluate(() => Date.now()));
    await page.evaluate(() => { for (const db of window.__tkt558IdbProbe.connections) { db.close(); db.dispatchEvent(new Event('close')); } });
    await page.getByRole('button', { name: 'Retry storage' }).click();
    await page.waitForFunction(() => !document.querySelector('form[aria-label="Ticket scan"] button[type="submit"]')?.disabled);
    const second = await context.newPage(); await pair(second, token);
    assert.equal(await second.evaluate(owner => navigator.locks.request(`ticketing.scanner.occurrence-owner.${owner}`, { ifAvailable: true }, lock => !!lock), pending.ownerId), false);
    const seen = [];
    context.on('request', request => { if (request.method() === 'POST' && reconcilePath(request.url())) seen.push(...request.postDataJSON().occurrences.map(row => row.occurrence_id)); });
    await page.getByRole('button', { name: 'Sync queued scans' }).click();
    await page.getByText('Synced 1 offline scan(s).', { exact: true }).waitFor();
    await second.getByRole('button', { name: 'Sync queued scans' }).click();
    assert.deepEqual(seen, [control]);
    assert.equal((await read(second)).find(row => row.occurrenceId === terminal).state, 'PENDING');
    await page.evaluate(() => { window.__tkt558IdbProbe.rules = []; });
    await page.getByRole('button', { name: 'Retry storage' }).click();
    await page.waitForFunction(id => window.__tkt558IdbProbe.events.some(e => e.id === id && e.state === 'RESOLVED' && e.event === 'complete'), terminal);
    await page.reload();
    await page.getByRole('button', { name: 'Check ticket' }).waitFor();
    const { latchId, ...outcome } = (await read(page)).find(row => row.occurrenceId === terminal).localOutcome;
    assert.match(latchId, /^[0-9a-f-]{36}$/);
    assert.deepEqual(outcome, { family: 'terminal', cause: 'denied', reason: 'refunded', status: 409 });
    check('B2 failed TERM stays protected through expiry, connection replacement and genuine cross-page owner exclusion', true);
  } finally { await context.close(); }

  // B2 mark completion survives an actual versionchange event while the write is held.
  for (const finish of ['commit', 'abort']) {
    const context = await browser.newContext({ baseURL: BASE }); await installProbe(context);
    const page = await context.newPage();
    try {
      await pair(page, token);
      await arm(page, { state: 'ACTUATED', action: 'hold', once: true, name: 'mark' });
      await page.route(scanPath, route => route.fulfill({ status: 200, contentType: 'application/json', body: '{"decision":"accepted","scanned_at":"2026-10-18T12:34:56.789Z"}' }));
      await submit(page, 'mark-boundary');
      await matched(page, { state: 'ACTUATED' });
      assert.equal(await page.getByRole('heading', { name: 'Accepted', exact: true }).count(), 0);
      await page.evaluate(() => {
        const request = indexedDB.open('gate-occurrences', 4);
        window.__tkt558Upgrade = request;
        request.onsuccess = () => request.result.close();
      });
      await page.getByText('Scanner storage is not ready. No ticket was checked.').waitFor();
      await release(page, 'mark', finish === 'abort');
      await page.getByRole('heading', { name: finish === 'commit' ? 'Accepted' : 'Operator required', exact: true }).waitFor();
      const events = await page.evaluate(() => window.__tkt558IdbProbe.events.filter(e => e.state === 'ACTUATED'));
      assert.ok(events.some(e => e.event === (finish === 'commit' ? 'complete' : 'abort')));
      assert.equal(await page.getByText('Entry accepted. Admit.', { exact: true }).count(), finish === 'commit' ? 1 : 0);
      check(`B2 real Chrome mark ${finish} is observed through versionchange before an instruction`, true);
    } finally { await context.close(); }
  }

  // B4 a database of an older scanner. With a record it is refused and stays as it was. Without one it upgrades.
  for (const version of [1, 2]) {
    const context = await browser.newContext({ baseURL: BASE });
    const page = await blank(context);
    const old = { occurrenceId: randomUUID(), state: 'QUEUED', qrPayload: fixture().credential, occurredAt: '2026-10-18T12:34:56.123Z', actuated: false };
    try {
      await seedLegacy(page, version, [old]);
      const sent = [];
      page.on('request', request => { if (request.method() === 'POST' && (scanPath(request.url()) || reconcilePath(request.url()))) sent.push(request.url()); });
      await page.addInitScript(token => localStorage.setItem('scanner.device-token', token), token);
      await page.goto('/scanner/');
      const refused = page.getByText('This device has scan records from an older scanner version. They stay on this device and will not sync. Do not clear the browser data. Get an operator.', { exact: true });
      await refused.waitFor();
      assert.equal(await page.getByRole('button', { name: 'Check ticket', exact: true }).isDisabled(), true);
      await page.getByLabel('Ticket credential').fill('while-refused');
      await page.locator('form[aria-label="Ticket scan"]').evaluate(form => form.requestSubmit());
      await page.getByRole('button', { name: 'Retry storage' }).click();
      await refused.waitFor();
      const stored = await page.evaluate(async () => (await indexedDB.databases()).find(db => db.name === 'gate-occurrences').version);
      assert.equal(stored, version);
      assert.deepEqual(await read(page), [old]);
      assert.deepEqual(sent, []);
      check(`B4 v${version} records are refused, stay unchanged and are not sent`, true);
    } finally { await context.close(); }

    const empty = await browser.newContext({ baseURL: BASE });
    const emptyPage = await blank(empty);
    try {
      await seedLegacy(emptyPage, version, []); await pair(emptyPage, token);
      await submit(emptyPage, fixture().credential);
      await emptyPage.getByRole('heading', { name: 'Accepted', exact: true }).waitFor();
      check(`B4 an empty v${version} database upgrades and scans`, true);
    } finally { await empty.close(); }
  }

}
