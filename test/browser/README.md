# Browser submissions

Run `make browser` from the root for changed write forms. This suite is separate from
`make check`. It needs Docker, host Google Chrome, `zbarimg` and the
[historical scanner dependencies](../../docs/testing.md#historical-scanner-browser-prerequisites).

**Before running**, preserve the existing bytes of
`docs/sprints/S-2/evidence/TKT-559-strict-commits.json`, including local edits.
[Scanner timing](lib/scanner-timing.mjs) overwrites that tracked file.
Follow the [preservation procedure](../../docs/testing.md#historical-scanner-browser-prerequisites)
to keep fresh measurements separate and verify restoration.

[The runner](../../scripts/browser.sh) discovers top-level `*.mjs` files here.
Put helpers under [lib](lib/). Use the supplied `BASE` and container IDs.
[Support functions](lib/support.mjs) provide SQL reads and staff provisioning.

| Journey | Example |
|---|---|
| Buyer checkout, QR image and scan | [checkout](checkout.mjs), [French checkout](checkout-fr.mjs) |
| Reservation retries | [Countdown expiry](countdown-expired-reserve.mjs), [expired first response](expired-first-reserve.mjs), [request ownership](reserve-request-ownership.mjs), [spent seat hold](seated-spent-reserve.mjs) |
| Customer recovery | [password reset](reset-password.mjs) |
| Staff authoring and concurrency | [event builder](event-builder.mjs), [channel revisions](channel-revision.mjs), [allocations](slot-allocations.mjs) |
| Order operations | [refund redirect](refund-redirected.mjs), [redelivery](order-resend.mjs) |
| Device storage, entry, exit and sync | [scanner entry point](scanner.mjs), [camera helper](lib/scanner-camera.mjs) |

Submit the rendered control and assert the result. A browser request listener cannot see a
server-side request from Astro. Use the rendered state or a database read for that assertion.
See [browser commands](../../docs/runbooks/browser-forms.md) to iterate on an isolated stack.
