// Real-browser submission coverage for the Scanner write path.
// The unit suite controls storage failures. This spec proves that Chrome can
// pair a device and send the rendered form through the gateway.

import { createPrivateKey, randomUUID, sign } from 'node:crypto';
import { chromium } from 'playwright-core';
import { installTransportMutation } from './lib/scanner-mutations.mjs';
import { recovery } from './lib/scanner-recovery.mjs';
import { nativeControls } from './lib/scanner-native.mjs';
import { exitJourneys } from './lib/scanner-exit.mjs';
import { predecessorExit } from './lib/scanner-predecessor.mjs';
import { timedExit, timedEntry } from './lib/scanner-timing.mjs';
import { entryCore } from './lib/scanner-entry-core.mjs';
import { cameraSubmission } from './lib/scanner-camera.mjs';
import { entryReasons } from './lib/scanner-entry-reasons.mjs';
import { mixedReconciliation } from './lib/scanner-mixed.mjs';
import { storageCore } from './lib/scanner-storage-core.mjs';
import { oldReader } from './lib/scanner-old-reader.mjs';
import { syncLifecycle } from './lib/scanner-sync-lifecycle.mjs';
import { ORGANIZER, enrolScanner, resultRecorder, sql } from './lib/support.mjs';

const BASE = process.env.BASE ?? 'http://localhost:18080';
const ACCESS = process.env.ACCESS_CONTAINER;
const PG = process.env.POSTGRES_CONTAINER;
const ACCESS_PORT = process.env.ACCESS_PORT;
const QR_SEED = process.env.ACCESS_QR_PRIVATE_KEY;
const QR_KID = process.env.ACCESS_QR_KID;
const INTERNAL_TOKEN = process.env.INTERNAL_SERVICE_TOKEN;
if (!ACCESS) throw new Error('ACCESS_CONTAINER is unset. Run this spec through ./scripts/browser.sh');
if (!PG || !ACCESS_PORT || !QR_SEED || !QR_KID || !INTERNAL_TOKEN) {
  throw new Error('scanner browser credentials are unset. Run this spec through ./scripts/browser.sh');
}

const recorder = resultRecorder('scanner');
// Names that the TKT-512 journeys must report. The list lives here, outside the helper, so that removing its invocation fails the run.
const requiredSyncLifecycleChecks = [
  'TKT-512 native-focus',
  'TKT-512 visibility-wiring',
  'TKT-512 local-pairing-refresh',
  'TKT-512 shared-access-readback',
  'TKT-512 idb-contention',
];
// Keep these outside the helper so an omitted invocation cannot pass.
const requiredEntryReasonChecks = [
  'TKT-565 readable-matrix',
  'TKT-565 live-access',
  'TKT-565 write-failure',
  'TKT-565 exit-control',
];
const requiredCombinedJourneyChecks = [
  'TKT-566 real-policy-refusals',
  'TKT-566 mixed-reconciliation',
];
// TKT-620. Listed here, outside the camera journey, so an omitted invocation fails the run.
const requiredCameraChecks = ['TKT-620 camera-submission'];
const reportedChecks = new Set();
const check = (...args) => {
  reportedChecks.add(args[0]);
  recorder.check(...args);
  console.log(`${args[1] ? 'PASS' : 'FAIL'} ${args[0]}`);
};
const token = enrolScanner(ACCESS, `browser gate ${Date.now()}`);
const ticketID = randomUUID();
const orderID = randomUUID();
const guestRef = randomUUID();
const buyerID = randomUUID();
const slotID = randomUUID();
const ticketTypeID = randomUUID();
const issuedAt = new Date();
const toBase64URL = (value) => Buffer.from(value).toString('base64url');
const header = toBase64URL(JSON.stringify({ alg: 'EdDSA', kid: QR_KID, typ: 'TKT' }));
const claims = toBase64URL(JSON.stringify({
  v: 1,
  tid: ticketID,
  oid: orderID,
  org: ORGANIZER,
  sid: slotID,
  iat: Math.floor(issuedAt.getTime() / 1000),
}));
const privateKey = createPrivateKey({
  key: Buffer.concat([Buffer.from('302e020100300506032b657004220420', 'hex'), Buffer.from(QR_SEED, 'base64')]),
  format: 'der',
  type: 'pkcs8',
});
const credentialBody = `${header}.${claims}`;
const credential = `${credentialBody}.${sign(null, Buffer.from(credentialBody), privateKey).toString('base64url')}`;

// Seed the ticket row, then use Access's refund route so the voided lifecycle fact
// still goes through appendLifecycle.
sql(
  PG,
  'access',
  `INSERT INTO tickets
     (id, order_id, guest_order_ref, organizer_id, buyer_id, slot_id, ticket_type_id, qr_payload, issued_at)
   VALUES
     ('${ticketID}', '${orderID}', '${guestRef}', '${ORGANIZER}', '${buyerID}', '${slotID}',
      '${ticketTypeID}', '${credential}', '${issuedAt.toISOString()}');
   INSERT INTO slot_re_entry_policies(slot_id,organizer_id,mode,requires_exit) VALUES('${slotID}','${ORGANIZER}','multi',false);`,
);
const refundResponse = await fetch(`http://localhost:${ACCESS_PORT}/internal/orders/${orderID}/refunds`, {
  method: 'POST',
  headers: { 'Content-Type': 'application/json', 'X-Internal-Token': INTERNAL_TOKEN },
  body: JSON.stringify({ organizer_id: ORGANIZER, refund_id: randomUUID(), quantity: 1 }),
});
if (!refundResponse.ok) throw new Error(`Access refund returned ${refundResponse.status}: ${await refundResponse.text()}`);
const lifecycleTypesBeforeRefusal = sql(
  PG,
  'access',
  `SELECT COALESCE(json_agg(row_to_json(lifecycle_events) ORDER BY occurred_at, id), '[]'::json)::text
     FROM lifecycle_events WHERE ticket_id='${ticketID}'`,
);

const browser = await chromium.launch({ channel: 'chrome' });
const newContext=browser.newContext.bind(browser);
browser.newContext=async(...args)=>{const context=await newContext(...args);context.setDefaultTimeout(10000);context.setDefaultNavigationTimeout(15000);return context;};

try {
  const context = await browser.newContext({ baseURL: BASE });
  await installTransportMutation(context);
  const page = await context.newPage();
  const scanRequests = [];
  const reconcileRequests = [];
  page.on('request', (request) => {
    if (request.method() === 'POST' && new URL(request.url()).pathname === '/api/access/scans') {
      scanRequests.push(request);
    }
    if (request.method() === 'POST' && new URL(request.url()).pathname === '/api/access/scans/reconciliations') {
      reconcileRequests.push(request);
    }
  });

  await page.goto('/scanner/', { waitUntil: 'domcontentloaded' });
  await page.fill('#pairing-token', token);
  await page.click('button[type=submit]');
  await page.getByLabel('Ticket credential').waitFor();
  check('an enrolled device can pair through the rendered form', await page.getByLabel('Ticket credential').isVisible());

  const feedResponse = page.waitForResponse((response) =>
    new URL(response.url()).pathname === '/api/access/scans/voided-tickets');
  await page.getByRole('button', { name: 'Refresh revocation list' }).click();
  const pulled = await (await feedResponse).json();
  check('the completed feed lists the voided ticket', pulled.ticket_ids.includes(ticketID));

  await context.setOffline(true);
  await page.getByLabel('Ticket credential').fill(credential);
  const offlineReconcile = page.waitForRequest((request) =>
    request.method() === 'POST' && new URL(request.url()).pathname === '/api/access/scans/reconciliations');
  await page.getByRole('button', { name: 'Check ticket' }).click();
  const offlineRequest = await offlineReconcile;
  await page.getByRole('heading', { name: 'Not valid for entry' }).waitFor();
  check(
    'the browser shows the local refusal and tells staff not to admit',
    (await page.getByRole('alert').innerText()).includes("This ticket is on the device's revocation list. Do not admit."),
  );
  check('a listed ticket makes no live scan request', scanRequests.length === 0, `observed ${scanRequests.length}`);
  await page.waitForFunction(() => document.querySelector('.queue-note')?.textContent?.includes('1 queued offline scan'));
  check('the offline refusal attempted best-effort reconciliation', reconcileRequests.length === 1, `observed ${reconcileRequests.length}`);

  // TKT-315: a failed sync SAYS so, and leaves the queue exactly as it was. The offline
  // best-effort attempt above could not reach anything: that is the "No connection" note.
  await page.getByText(/^Sync failed: No connection\. 1 scan is saved on this device/).waitFor();
  check('an offline sync attempt tells the operator it failed', true);
  const queuedRows = () => page.evaluate(() => new Promise((resolve, reject) => {
    const open = indexedDB.open('gate-occurrences');
    open.onerror = () => reject(open.error);
    open.onsuccess = () => {
      const request = open.result.transaction('occurrences', 'readonly').objectStore('occurrences').getAll();
      request.onerror = () => reject(request.error);
      request.onsuccess = () => {
        open.result.close();
        resolve(request.result.filter((row) => row.state === 'QUEUED'));
      };
    };
  }));
  const rowsBefore = await queuedRows();
  check('one queued occurrence is stored before the failing sync', rowsBefore.length === 1, `observed ${rowsBefore.length}`);

  // Back online, the gateway answers the reconcile POST with a 502 that is not JSON. The online
  // edge syncs by itself, so the response wait is registered BEFORE going online.
  const isReconcile = (url) => new URL(url).pathname === '/api/access/scans/reconciliations';
  const reconcileRoute = (url) => isReconcile(url.href);
  await page.route(reconcileRoute, (route) =>
    route.request().method() === 'POST'
      ? route.fulfill({ status: 502, contentType: 'text/html', body: '<html><body>Bad Gateway</body></html>' })
      : route.continue());
  const failedSync = page.waitForResponse((response) => isReconcile(response.url()) && response.status() === 502);
  await context.setOffline(false);
  await failedSync;
  await page.getByText(/^Sync failed: The server answered but the reply could not be read\. 1 scan is saved on this device and will be sent on the next sync\. Last successful sync this session: none\./).waitFor();
  check('a 502 on sync renders the unreadable note', true);
  check(
    'the queue count still reads one after the failed sync',
    (await page.locator('.queue-note').innerText()).includes('1 queued offline scan'),
  );
  const rowsAfter = await queuedRows();
  check('the failed sync left the stored queue exactly as it was', JSON.stringify(rowsAfter) === JSON.stringify(rowsBefore),
    `before ${JSON.stringify(rowsBefore)} after ${JSON.stringify(rowsAfter)}`);
  await page.unroute(reconcileRoute);

  const syncResponse = page.waitForResponse((response) => isReconcile(response.url()) && response.status() === 200);
  await page.getByRole('button', { name: 'Sync queued scans' }).click();
  await syncResponse;
  await page.getByText(/Synced 1 offline scan/).waitFor();
  check('a successful sync replaces the failure note', (await page.getByText(/^Sync failed:/).count()) === 0);
  const refusal = offlineRequest.postDataJSON().occurrences?.[0];
  if (!refusal) throw new Error('reconciliation did not carry the queued refusal');
  check('reconciliation carries the refusal decision', refusal.local_decision === 'revocation_refused');
  check('the refusal creates no lifecycle quarantine', Number(sql(PG,'access',`SELECT count(*) FROM lifecycle_integrity_quarantine WHERE ticket_id='${ticketID}'`))===0);
  const exactRow = JSON.parse(sql(
    PG,
    'access',
    `SELECT json_build_object(
       'occurrence_id', occurrence_id::text,
       'ticket_id', ticket_id::text,
       'organizer_id', organizer_id::text,
       'occurred_at', to_char(occurred_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
       'decision', decision
     )::text FROM scanner_local_decisions WHERE occurrence_id='${refusal.occurrence_id}'`,
  ));
  check(
    'Access stores exactly the synced refusal row',
    JSON.stringify(exactRow) === JSON.stringify({
      occurrence_id: refusal.occurrence_id,
      ticket_id: ticketID,
      organizer_id: ORGANIZER,
      occurred_at: refusal.occurred_at,
      decision: 'revocation_refused',
    }),
    JSON.stringify(exactRow),
  );
  check(
    'the refusal leaves the full ordered lifecycle unchanged',
    sql(PG, 'access', `SELECT COALESCE(json_agg(row_to_json(lifecycle_events) ORDER BY occurred_at, id), '[]'::json)::text
      FROM lifecycle_events WHERE ticket_id='${ticketID}'`) === lifecycleTypesBeforeRefusal,
  );

  await page.getByLabel('Ticket credential').fill('not-a-ticket');
  const requestPromise = page.waitForRequest((request) =>
    request.method() === 'POST' && new URL(request.url()).pathname === '/api/access/scans');
  await page.getByRole('button', { name: 'Check ticket' }).click();
  const request = await requestPromise;
  await page.getByRole('heading', { name: 'Rejected' }).waitFor();

  const body = request.postDataJSON();
  check('the malformed credential follows the existing scan path', scanRequests.length === 1, `observed ${scanRequests.length}`);
  check('the request carries the paired device token', request.headers()['x-scanner-token'] === token);
  check('the request carries the entered credential', body.qr_payload === 'not-a-ticket');
  check(
    'the request carries a scanner-minted occurrence id',
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(body.occurrence_id),
  );
  check('the request carries a valid occurrence time', !Number.isNaN(Date.parse(body.occurred_at)));
  check('the rejected result is rendered', await page.getByRole('heading', { name: 'Rejected' }).isVisible());
  check(
    'the form is usable after the request finishes',
    !(await page.getByRole('button', { name: 'Check ticket' }).isDisabled()),
  );
  const shared = { browser, BASE, PG, QR_SEED, QR_KID, token, check, ACCESS_PORT, INTERNAL_TOKEN };
  Object.assign(shared, await entryCore(shared));
  await cameraSubmission(shared);
  await entryReasons(shared);
  await mixedReconciliation(shared);
  await syncLifecycle(shared);
  await exitJourneys(shared);
  await timedExit(shared);
  await predecessorExit(shared);
  await timedEntry(shared);
  await storageCore(shared);
  await oldReader(shared);
  await recovery(shared);
  await nativeControls(shared);
} catch (error) {
  check('scanner browser execution', false, error.stack ?? String(error));
  process.exitCode = 1;
} finally {
  await browser.close();
  for (const name of [...requiredSyncLifecycleChecks, ...requiredEntryReasonChecks, ...requiredCombinedJourneyChecks, ...requiredCameraChecks]) {
    if (!reportedChecks.has(name)) check(name, false, 'required check was not reported; its journey did not run to completion');
  }
  if (!recorder.finish()) process.exitCode = 1;
}
