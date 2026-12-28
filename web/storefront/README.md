# Storefront

Astro serves buyer pages under [src/pages](src/pages/). Start with
[middleware](src/middleware.ts) for [origin and session checks](src/lib/gate.ts)
and [page caching](src/lib/page-tier.ts). The browser and the Astro server make different calls.

## Trace checkout

1. [SeatMapPicker](src/components/SeatMapPicker.tsx) reads geometry from Catalog and
   occupancy from Inventory. [HoldPicker](src/components/HoldPicker.tsx) posts the reservation
   to `/api/commerce/reservations` through the gateway.
2. The same component submits payment to **`/checkout`**. The [Astro handler](src/pages/checkout.ts)
   reads the [session](src/lib/session.ts) and forwards to `/api/commerce/orders`.
   It adds the customer assertion for a valid session. An expired session takes the guest path.
   Check [Commerce recovery](../../services/commerce/README.md) before changing retry messages.
3. The [tickets page](<src/pages/[locale]/tickets/[orderRef].astro>) uses the
   [bundle client](src/lib/ticket-api.ts). [Access](../../services/access/README.md)
   supplies validity, including the reason a ticket was voided.

Reserve and Pay share the `inFlight` lock. Keep the same keys for an uncertain retry. A
definitive release or a coded token refusal clears the reservation key. On HTTP 402, check
`isRefundedFailure` before changing the message. A recovered refund and a decline have
different effects on the buyer.

For discovery, trace [Catalog reads](src/lib/api.ts) through the [page data cache](src/lib/cache.ts).
For accounts, follow [customer requests](src/lib/customer-api.ts) and [order claims](src/pages/claim.ts).
Check [localized copy](src/lib/locales.ts) and [display formatting](src/lib/format.ts).
French routes and content keep `fr`. Format French values with `fr-CA` under
[ADR-089](../../docs/adr/ADR-089-quebec-french-typography-and-display-formatting.md).

Run `pnpm test` here. Compare the [component](test/HoldPicker.test.tsx) and
[checkout handler](test/checkout-bridge.test.ts) tests. For a changed write form, extend the
[browser suite](../../test/browser/README.md) and run `make browser` from the root.
