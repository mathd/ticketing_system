# Payments

Payments owns provider operations, money facts and settlement. [Commerce](../commerce/README.md)
orchestrates the order. For a disputed outcome, trace the operation and journal separately.

| Question | Read |
|---|---|
| Which adapter ran? | `pspFromEnv` and `pspForKey` in [main](cmd/payments/main.go), then the [port](internal/psp/port.go), [fake](internal/psp/fake.go) or [Stripe test adapter](internal/psp/stripe.go) |
| Who can call it? | [OpenAPI](api/openapi.yaml) and [router](internal/api/server.go). Internal calls use the [Payments credential](../../docs/configuration.md#payments-has-its-own-internal-credential). |
| Did a retry repeat an operation? | Trace `charge` or [provider actions](internal/api/psp.go) through `BindOperation`, `LookupOperation` and `CompleteOperation` in [store.go](internal/store/store.go). A capture goes through `CompleteCapture` in [capture.go](internal/store/capture.go). Check [ADR-032](../../docs/adr/ADR-032-stripe-behind-the-psp-port.md). |
| Which amounts were booked? | Trace [BuildSettlementEntries](internal/store/settlement.go) and [split arithmetic](internal/splits/splits.go) before `CompleteCapture` in [capture.go](internal/store/capture.go). See [ADR-048](../../docs/adr/ADR-048-settlement-ledger.md) §3f. |
| What happened to a partial refund? | [Request](internal/api/partial_refund.go), [failure proof](internal/api/partial_refund_failure_proof.go), [abandonment](internal/api/partial_refund_abandon.go) and [refund legs](internal/store/refund_legs.go) |

## Charge retries

`BindOperation` stores the organizer-scoped provider key from `ChargeKey` once.
[Migration 0008](internal/store/migrations/0008_operation_provider_key.sql) leaves old rows
at NULL so retries keep the original raw key. Never backfill those rows.

`RefuseOperation` records a refused token as `invalid_instrument`. The coded
`invalid_payment_token` response ends that attempt. A
[charge_window_expired](../../docs/runbooks/order-recovery.md#charge-window-expired-tkt-703)
response leaves the outcome uncertain and requires reconciliation. Check all
[outcome readers](../../docs/adr/ADR-032-stripe-behind-the-psp-port.md#payment-outcomes-and-their-readers-tkt-717)
before changing a status. For upgrades or rollbacks, follow the [deployment procedures](../../README.md#quickstart).

## Checks

Run `go test -count=1 ./...` here for the [refusal contract](internal/api/charge_refusal_contract_test.go).
From the root use `SMOKE_PARTS=services-rest make smoke` for [migration 0008](internal/store/migration_0008_smoke_test.go),
[journal](internal/store/journal_smoke_test.go) and [settlement](internal/store/settlement_smoke_test.go)
tests. The separate [end-to-end suite](../../smoke/README.md) checks the populated journal.
For key rotation see [payment operations](../../docs/runbooks/payments.md).
