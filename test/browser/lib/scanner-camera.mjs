// TKT-620: a camera detection submits through the real scanner write path.
// The camera journey has its own Chrome, launched with a fake capture device, so the
// shared scanner browser and the timing journey run without it. Chrome supplies the
// media stream and its playback. The detector is a test double: Chrome's native
// BarcodeDetector is not available on every host, and a decoded fake-device frame
// would not be a known credential. The double returns nothing until the test releases
// the signed fixture credential, and then returns it once.
import { chromium } from 'playwright-core';
import { assert, pair, scanPath } from './scanner-controls.mjs';

export async function cameraSubmission({ BASE, token, check, fixture, facts, quarantine }) {
  const browser = await chromium.launch({ channel: 'chrome', args: ['--use-fake-device-for-media-stream'] });
  try {
    const context = await browser.newContext({ baseURL: BASE, permissions: ['camera'] });
    context.setDefaultTimeout(10000);
    context.setDefaultNavigationTimeout(15000);
    await context.addInitScript(() => {
      const state = window.__tkt620Camera = { pending: null, detections: 0, delivered: 0 };
      window.BarcodeDetector = class {
        async detect() {
          state.detections += 1;
          if (state.pending === null) return [];
          const rawValue = state.pending;
          state.pending = null;
          state.delivered += 1;
          return [{ rawValue }];
        }
      };
    });
    const page = await context.newPage();
    const posts = [];
    page.on('request', request => { if (scanPath(request.url()) && request.method() === 'POST') posts.push(request); });

    await pair(page, token);
    const ticket = fixture();
    await page.getByRole('button', { name: 'Use camera' }).click();
    await page.getByText('Point the camera at a ticket QR code.', { exact: true }).waitFor();
    await page.getByRole('button', { name: 'Stop camera' }).waitFor();
    // Keep a page-side reference to the attached track before detection is released.
    const attached = await page.evaluate(() => {
      const video = document.querySelector('video[aria-label="Camera preview"]');
      const track = video?.srcObject?.getVideoTracks?.()[0];
      window.__tkt620Track = track;
      return { kind: track?.kind, readyState: track?.readyState, playing: !!video && !video.paused };
    });
    assert.deepEqual(attached, { kind: 'video', readyState: 'live', playing: true });
    // The detection loop runs on frames before any value is released.
    await page.waitForFunction(() => window.__tkt620Camera.detections >= 2);
    assert.equal(posts.length, 0);

    const request = page.waitForRequest(r => scanPath(r.url()) && r.method() === 'POST');
    const response = page.waitForResponse(r => scanPath(r.url()) && r.status() === 200);
    await page.evaluate(value => { window.__tkt620Camera.pending = value; }, ticket.credential);
    const posted = (await request).postDataJSON();
    const accepted = await (await response).json();
    await page.getByRole('heading', { name: 'Accepted', exact: true }).waitFor();
    // A second write after the first one completes would land here.
    await page.waitForTimeout(1000);

    assert.equal(await page.getByLabel('Ticket credential').inputValue(), ticket.credential);
    assert.equal(await page.evaluate(() => window.__tkt620Track.readyState), 'ended');
    assert.equal(await page.evaluate(() => window.__tkt620Camera.delivered), 1);
    assert.equal(posts.length, 1, `observed ${posts.length} scan POSTs`);
    assert.equal(posted.qr_payload, ticket.credential);
    assert.equal(posted.direction, 'entry');
    assert.equal(posts[0].headers()['x-scanner-token'], token);
    assert.deepEqual(facts(ticket.ticket), [{ occurrence_id: posted.occurrence_id, event_type: 'entry', occurred_at: new Date(accepted.scanned_at).toISOString() }]);
    assert.equal(quarantine(ticket.ticket), 0);
    assert.equal(await page.getByRole('button', { name: 'Stop camera' }).count(), 0);
    assert.equal(await page.getByRole('button', { name: 'Use camera' }).isDisabled(), false);
    check('TKT-620 camera-submission', true);
    await context.close();
  } finally {
    await browser.close();
  }
}
