# Commerce

Commerce owns customers, reservations, order totals and the checkout workflow.
[main](cmd/commerce/main.go) wires service clients, workers and operator commands.
Match [OpenAPI](api/openapi.yaml) to `registerRoutes` in [server.go](internal/api/server.go).

## Trace a purchase

1. Start at `reserve` for a public reservation. Check [partner requests](internal/api/partner.go)
   and `staffSale` for other producers. Catalog resolves [prices](internal/api/catalog_pricing.go)
   and [fees](internal/api/catalog_fees.go). [Inventory](../inventory/README.md) decides the hold.
2. Follow `checkout` in the server → `Service.Checkout` in [the checkout service](internal/checkout/service.go). Compare
   [order state](internal/store/store.go) with [Payments](../payments/README.md) operations.
   A missing response can leave a payment unresolved. Check [recovery](internal/recovery/runner.go)
   and [ADR-016](../../docs/adr/ADR-016-checkout-recovery-state-machine.md) before changing retries.
3. For a completed order with missing tickets, inspect `publishOwed`, the
   [outbox drainer](internal/outbox/drainer.go), [event bytes](internal/events/events.go)
   and the [Access consumer](../access/README.md).

## Trace a retry

- Check [reserved checkout keys](internal/store/checkout_keys.go) before adding a client or
  minting a key. Exchange and partner keys share the Payments operation namespace.
- Each caller selects [None, Internal or Payments](internal/peercred/peercred.go). Public
  Inventory holds take no internal token. [exactcall](internal/exactcall/exactcall.go) refuses
  redirects and bounds the body. Its decoder alone cannot detect a missing required field.
- Follow the [operation reader](internal/peerevidence/reader.go) and
  [charge checks](internal/peerevidence/charge.go) before treating a response as proof of
  payment. Check the owner, order and status against the [reader tests](internal/peerevidence/reader_test.go)
  and [ADR-090](../../docs/adr/ADR-090-commerce-peer-calls-named-credential-direct-answer.md).

## Other entry points

| Task | Request and follow-up work |
|---|---|
| Customer login or recovery | [Customer API](internal/api/customer.go), [password reset](internal/api/password_reset.go), [mail worker](internal/mailer/drainer.go) and [Storefront session](../../web/storefront/README.md) |
| Refund | [Refund service](internal/refunds/service.go), [reversal worker](internal/reversal/runner.go), [operator outcome](internal/refundoutcome/service.go) |
| Exchange | [exchange settlement](internal/exchanges/settlement.go), [obligation sweep](internal/reversal/runner.go) and [Access ticket switch](../access/internal/store/exchanges.go) |

Run `go test -count=1 ./...` here. From the root use `SMOKE_PARTS=services-rest make smoke`
for database tests and [checkout smoke](../../smoke/checkout_test.go) for the whole purchase.
See [order recovery](../../docs/runbooks/order-recovery.md) for parked orders and unfinished work.
