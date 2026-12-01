// TKT-620: a camera detection submits through the real scanner write path.
// The camera journey has its own Chrome, launched with a fake capture device, so the
// shared scanner browser and the timing journey run without it. Chrome supplies the
// media stream and its playback. The detector is a test double: Chrome's native
// BarcodeDetector is not available on every host, and a decoded fake-device frame
// would not be a known credential. The double refuses a construction without the
// qr_code format, and a detect() call on anything other than the playing preview with
// a live capture track. It returns nothing until the test releases the signed fixture
// credential. After that, it returns the credential on every call until the test ends.
// The second case holds one detect() call open. While it is held, the operator pastes
// a credential and submits the rendered form. The test then releases the held call
// with that credential, and the app must not submit it again (TKT-620 R3-1).
import { chromium } from 'playwright-core';
import { assert, pair, scanPath } from './scanner-controls.mjs';

const READY = 'Point the camera at a ticket QR code.';

export async function cameraSubmission({ BASE, token, check, fixture, facts, quarantine }) {
  const browser = await chromium.launch({ channel: 'chrome', args: ['--use-fake-device-for-media-stream'] });
  try {
    const context = await browser.newContext({ baseURL: BASE, permissions: ['camera'] });
    context.setDefaultTimeout(10000);
    context.setDefaultNavigationTimeout(15000);
    await context.addInitScript(() => {
      // detections: detect() calls. delivered: results that carried the credential.
      // hold: the next detect() call stays pending until release(value) settles it.
      const state = window.__tkt620Camera = { credential: null, detections: 0, delivered: 0, errors: [], hold: false, held: null, released: 0 };
      state.release = (value) => {
        const settle = state.held;
        state.held = null;
        state.released += 1;
        settle([{ rawValue: value }]);
      };
      const refuse = (message) => { state.errors.push(message); throw new TypeError(message); };
      window.BarcodeDetector = class {
        constructor(options) {
          if (!Array.isArray(options?.formats) || !options.formats.includes('qr_code')) {
            refuse(`BarcodeDetector constructed without qr_code: ${JSON.stringify(options)}`);
          }
        }
        async detect(source) {
          state.detections += 1;
          const preview = document.querySelector('video[aria-label="Camera preview"]');
          if (!preview || source !== preview) refuse('detect() did not receive the camera preview');
          if (source.paused) refuse('detect() received a preview that is not playing');
          const track = source.srcObject?.getVideoTracks?.()[0];
          if (track?.readyState !== 'live') refuse(`detect() received a preview without a live video track: ${track?.readyState}`);
          if (state.hold) {
            state.hold = false;
            return new Promise(resolve => { state.held = resolve; });
          }
          if (state.credential === null) return [];
          state.delivered += 1;
          return [{ rawValue: state.credential }];
        }
      };
    });
    const page = await context.newPage();
    const posts = [];
    page.on('request', request => { if (scanPath(request.url()) && request.method() === 'POST') posts.push(request); });
    const doubleErrors = () => page.evaluate(() => window.__tkt620Camera.errors);
    // The button is disabled while a scan submits or the camera is active.
    const idle = () => page.waitForFunction(() => {
      const button = [...document.querySelectorAll('button')].find(b => b.textContent === 'Use camera');
      return !!button && !button.disabled;
    });

    await pair(page, token);
    const ticket = fixture();
    await page.getByRole('button', { name: 'Use camera' }).click();
    // A refused construction ends the start with a fallback message, so wait for either outcome.
    await page.waitForFunction(ready => window.__tkt620Camera.errors.length > 0 || document.body.innerText.includes(ready), READY);
    assert.deepEqual(await doubleErrors(), []);
    await page.getByText(READY, { exact: true }).waitFor();
    await page.getByRole('button', { name: 'Stop camera' }).waitFor();
    // Keep a page-side reference to the attached track before detection is released.
    const attached = await page.evaluate(() => {
      const video = document.querySelector('video[aria-label="Camera preview"]');
      const track = video?.srcObject?.getVideoTracks?.()[0];
      window.__tkt620Track = track;
      return { kind: track?.kind, readyState: track?.readyState, playing: !!video && !video.paused };
    });
    assert.deepEqual(attached, { kind: 'video', readyState: 'live', playing: true });
    // The detection loop runs on frames before any value is released. A refused detect()
    // stops the loop, so wait for either outcome.
    await page.waitForFunction(() => window.__tkt620Camera.errors.length > 0 || window.__tkt620Camera.detections >= 2);
    assert.deepEqual(await doubleErrors(), []);
    assert.equal(posts.length, 0);

    const request = page.waitForRequest(r => scanPath(r.url()) && r.method() === 'POST');
    const response = page.waitForResponse(r => scanPath(r.url()) && r.status() === 200);
    await page.evaluate(value => { window.__tkt620Camera.credential = value; }, ticket.credential);
    const posted = (await request).postDataJSON();
    const accepted = await (await response).json();
    await page.getByRole('heading', { name: 'Accepted', exact: true }).waitFor();

    // Checkpoint 1: the detection loop has stopped. The app stops the camera before it
    // submits, so the track has ended by now. The credential is still in view, so a loop
    // that still ran would call detect() on the next frame. Up to 120 frames are allowed
    // for the track to end; when it has ended, no frame is waited for.
    const loop = await page.evaluate(async () => {
      const frame = () => new Promise(resolve => requestAnimationFrame(() => resolve()));
      const state = window.__tkt620Camera;
      for (let i = 0; i < 120 && window.__tkt620Track.readyState !== 'ended'; i += 1) await frame();
      const before = state.detections;
      await frame();
      await frame();
      return { track: window.__tkt620Track.readyState, detectionsInTwoFrames: state.detections - before };
    });
    assert.deepEqual(loop, { track: 'ended', detectionsInTwoFrames: 0 }, 'the detection loop kept running after delivery');
    // Checkpoint 2: the submission has finished. The button is disabled while a scan
    // submits or the camera is active. A second submit chained on the first one's
    // completion starts in the same task, so the button stays disabled until it ends.
    await idle();

    assert.deepEqual(await doubleErrors(), []);
    assert.equal(await page.evaluate(() => window.__tkt620Camera.delivered), 1, 'detector results that carried the credential');
    assert.equal(posts.length, 1, `observed ${posts.length} scan POSTs`);
    assert.equal(await page.getByLabel('Ticket credential').inputValue(), ticket.credential);
    assert.equal(posted.qr_payload, ticket.credential);
    assert.equal(posted.direction, 'entry');
    assert.equal(posts[0].headers()['x-scanner-token'], token);
    assert.deepEqual(facts(ticket.ticket), [{ occurrence_id: posted.occurrence_id, event_type: 'entry', occurred_at: new Date(accepted.scanned_at).toISOString() }]);
    assert.equal(quarantine(ticket.ticket), 0);
    assert.equal(await page.getByRole('button', { name: 'Stop camera' }).count(), 0);

    // A pasted credential supersedes a detection that is still in flight (TKT-620 R2-3, R3-1).
    // The camera runs with one detect() call held. The operator submits the same credential
    // through the rendered form. When that scan has finished, the held call returns it.
    const pasted = fixture();
    await page.evaluate(() => { const state = window.__tkt620Camera; state.credential = null; state.hold = true; });
    await page.getByRole('button', { name: 'Use camera' }).click();
    await page.getByText(READY, { exact: true }).waitFor();
    await page.getByRole('button', { name: 'Stop camera' }).waitFor();
    await page.evaluate(() => {
      window.__tkt620Track = document.querySelector('video[aria-label="Camera preview"]')?.srcObject?.getVideoTracks?.()[0];
    });
    await page.waitForFunction(() => window.__tkt620Camera.errors.length > 0 || window.__tkt620Camera.held !== null);
    assert.deepEqual(await doubleErrors(), []);
    assert.equal(await page.evaluate(() => window.__tkt620Track?.readyState), 'live');

    const pasteRequest = page.waitForRequest(r => scanPath(r.url()) && r.method() === 'POST');
    const pasteResponse = page.waitForResponse(r => scanPath(r.url()) && r.status() === 200);
    await page.getByLabel('Ticket credential').fill(pasted.credential);
    await page.getByRole('form', { name: 'Ticket scan' }).getByRole('button', { name: 'Check ticket', exact: true }).click();
    const pastePosted = (await pasteRequest).postDataJSON();
    const pasteAccepted = await (await pasteResponse).json();
    // The paste scan has finished: the button is disabled while a scan submits.
    await page.waitForFunction(() => {
      const button = [...document.querySelectorAll('button')].find(b => b.textContent === 'Check ticket');
      return !!button && !button.disabled;
    });
    await page.getByRole('heading', { name: 'Accepted', exact: true }).waitFor();

    // The held call returns the pasted credential. A delivered value would stop the camera and
    // start its submit in the same task, so the camera button would stay disabled until that
    // submit ends. A loop that still ran would call detect() on the next frame.
    const detectionsBeforeRelease = await page.evaluate(() => window.__tkt620Camera.detections);
    await page.evaluate(value => window.__tkt620Camera.release(value), pasted.credential);
    await idle();
    const afterRelease = await page.evaluate(async () => {
      const frame = () => new Promise(resolve => requestAnimationFrame(() => resolve()));
      await frame();
      await frame();
      return { track: window.__tkt620Track.readyState, detections: window.__tkt620Camera.detections, released: window.__tkt620Camera.released };
    });

    assert.deepEqual(await doubleErrors(), []);
    assert.deepEqual(afterRelease, { track: 'ended', detections: detectionsBeforeRelease, released: 1 });
    assert.equal(posts.length, 2, `observed ${posts.length - 1} scan POSTs for the pasted credential`);
    assert.equal(pastePosted.qr_payload, pasted.credential);
    assert.equal(pastePosted.direction, 'entry');
    assert.deepEqual(facts(pasted.ticket), [{ occurrence_id: pastePosted.occurrence_id, event_type: 'entry', occurred_at: new Date(pasteAccepted.scanned_at).toISOString() }]);
    assert.equal(quarantine(pasted.ticket), 0);
    assert.equal(await page.getByRole('button', { name: 'Stop camera' }).count(), 0);
    // The paste stopped the camera, so the guidance to point it is gone (TKT-620 R3-3).
    assert.equal(await page.getByText(READY, { exact: true }).count(), 0);
    check('TKT-620 camera-submission', true);
    await context.close();
  } finally {
    await browser.close();
  }
}
